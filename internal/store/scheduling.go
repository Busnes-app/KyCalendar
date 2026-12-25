package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// OutboxMessage is one queued iTIP message for one recipient.
type OutboxMessage struct {
	// CountInviteBytes and NewInvitee are transient planner inputs: an internal REQUEST copy,
	// and a REQUEST to someone not on the meeting before (each recipient counts once against
	// InviteLimit).
	CountInviteBytes bool
	NewInvitee       bool
	// MustBeNew refuses the write (ErrMessageIDUsed) when DedupeKey was queued before.
	MustBeNew   bool
	ID          string
	DedupeKey   string // unique: queueing the same message again is a no-op
	SenderID    string // the user the message speaks for
	Method      string
	Recipient   string // calendar user address; internal or external is decided at delivery
	RecipientID string // the account a client-sealed message was checked for; "" for others, and in rows from before migration 63
	Body        []byte
	Status      string // pending, delivered, failed, expired, OutboxWithMail or OutboxNotTold
	Attempts    int
	NextAttempt time.Time
	LastError   string
	CreatedAt   time.Time
	// Format v2 sealed outbox fields (EE1, EE8, EE10): required in hosted mode unless SkeletonOnly.
	Sealed         []byte
	EnvelopeRecord []byte
	SkeletonOnly   bool
	ExpiresAt      *time.Time
	// Kind is a client-sealed row's kind (OutboxEnvelope, OutboxReply, OutboxKyPost); "" for a
	// server-planned plaintext row. MessageID is the client's random message ID (EE8), Cell and
	// KeyVersion the KyPost sending key a KyPost row is sealed to (EE10), Class what the organizer's
	// browser showed for its recipient.
	Kind       string
	MessageID  string
	Cell       string
	KeyVersion uint64
	Class      string
	// EventUID is the event that mail about an event with guests tells of. Queueing it drops the sender's
	// older mail about that event to the same recipient that is still pending here (OutboxSuperseded).
	EventUID string
}

// OutboxSuperseded is the failure of mail that a newer one about the same event replaced before it left:
// KyPost orders mail by its arrival, so an older one must not come after a newer.
const OutboxSuperseded = "superseded"

// Kinds of client-sealed outbox rows (E2EE P5).
const (
	OutboxEnvelope = "envelope" // an envelope (sealed, or skeleton-only) to an internal account
	OutboxReply    = "reply"    // a signed REPLY to an internal organizer, with its COMMENT sidecar
	OutboxKyPost   = "kypost"   // iMIP sealed to KyPost's pinned sending key for an outside address
	// OutboxBooking is a booker's mail payload, bind(UID, name, note, manage link), sealed in the
	// visitor's browser to KyPost's sending key (EE14). Body is the event's skeleton.
	OutboxBooking = "booking"
)

// OutboxNotTold is the status of a row that carries no message: its sender chose not to tell this
// recipient about a change. It is never delivered and stays readable like a message's outcome.
const OutboxNotTold = "not_told"

// OutboxWithMail is the status of mail that KyPost has and still tries to send. Its content is gone
// here; MailOutbox lists it until KyPost says what became of it.
const OutboxWithMail = "with_mail"

// OutboxState is what became of one message, for its sender.
type OutboxState struct {
	MessageID, Recipient, Method, Kind string
	Status                             string // as OutboxMessage.Status
	Reason                             string // the worker's fixed code for the last failure
	Digest                             string // OutboxMessage.digest of a message about an event with guests
}

// digest is everything a client's message says and to whom. Its row keeps it when the content is
// cleared; it can't be used to guess the content, because the signature in the record is part of it.
func (m *OutboxMessage) digest() string {
	h := sha256.New()
	for _, b := range [][]byte{[]byte(m.Method), []byte(m.Recipient), m.Body, m.Sealed, m.EnvelopeRecord} {
		_ = binary.Write(h, binary.BigEndian, uint64(len(b)))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// pendingOutboxBytes is a scalar subquery: the bytes of every pending message. Every instance-cap
// check adds it, so queued bodies and stored objects share MaxTotalBytes.
const pendingOutboxBytes = `(SELECT COALESCE(SUM(LENGTH(body) + COALESCE(LENGTH(sealed), 0) + COALESCE(LENGTH(envelope_record), 0)), 0) FROM scheduling_outbox WHERE status = 'pending')`

// Planner runs inside an object write's transaction with the object's previous bytes (nil when
// it is new). Returned data, when non-nil, replaces what is stored (on a delete it is ignored);
// returned rows are queued in the same transaction, so a message exists exactly when its write does.
type Planner func(previous []byte) (data []byte, rows []*OutboxMessage, err error)

// queue inserts rows in the write's transaction. Pending bodies count against lim: one sender's
// against MaxBytes, and every pending body plus every stored object against MaxTotalBytes, so
// a meeting with many attendees cannot fill the disk or the backup capsule. Over either limit
// the whole write is refused (ErrQuotaExceeded).
func (c *calendarStore) queue(ctx context.Context, tx *sql.Tx, rows []*OutboxMessage, lim OwnerLimits, senders ...string) error {
	if len(rows) == 0 {
		if len(senders) == 0 && lim.MaxTotalBytes <= 0 {
			return nil
		}
		return c.checkCancellationGrowth(ctx, tx, lim, nil, senders...)
	}

	now := time.Now().UTC()
	var inviteBytes, adding int64
	var notTold int
	var fresh []*OutboxMessage
	seen, invitees := map[string]bool{}, map[string]bool{}
	// The senders' org write locks serialize their producers. Resolve dedupe and reserve quotas before
	// inserting bodies: a refused large fan-out must not allocate its bytes in SQL/WAL.
	keys := make([]string, 0, len(rows))
	for _, m := range rows {
		if c.store.requireSealed.Load() {
			if err := validateHostedOutbox(m); err != nil {
				return err
			}
		}
		keys = append(keys, m.DedupeKey)
	}
	queued, err := c.queuedKeys(ctx, tx, keys)
	if err != nil {
		return err
	}
	for _, m := range rows {
		if queued[m.DedupeKey] && m.MustBeNew {
			return ErrMessageIDUsed
		}
		if queued[m.DedupeKey] || seen[m.DedupeKey] {
			continue
		}
		seen[m.DedupeKey] = true
		fresh = append(fresh, m)
		sz := int64(len(m.Body) + len(m.Sealed) + len(m.EnvelopeRecord))
		adding += sz
		if m.CountInviteBytes {
			inviteBytes += sz
		}
		if m.Status == OutboxNotTold {
			notTold++
		}
		if m.NewInvitee {
			invitees[m.Recipient] = true
		}
	}

	if err := c.admitInvitees(ctx, tx, rows[0].SenderID, len(invitees)); err != nil {
		return err
	}
	if err := c.admitNotTold(ctx, tx, rows[0].SenderID, notTold); err != nil {
		return err
	}
	if err := c.admitInviteBytes(ctx, tx, rows[0].SenderID, inviteBytes, now); err != nil {
		return err
	}
	if lim.MaxTotalBytes > 0 {
		var used int64
		if err := tx.QueryRowContext(ctx, c.q(`SELECT (SELECT bytes FROM calendar_usage WHERE id = 1) + `+pendingOutboxBytes+` + `+cancellationReserveBytes)).Scan(&used); err != nil {
			return err
		}
		if used+adding > lim.MaxTotalBytes {
			return byteQuota(QuotaSchedulingReservation, lim.MaxTotalBytes, used, adding)
		}
	}

	for _, m := range rows {
		senders = append(senders, m.SenderID)
	}
	if err := c.checkCancellationGrowth(ctx, tx, lim, fresh, senders...); err != nil {
		return err
	}

	for _, m := range fresh {
		if m.EventUID == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, c.q(`UPDATE scheduling_outbox SET status = 'failed', last_error = ?, body = ?, sealed = NULL, envelope_record = NULL
WHERE sender_id = ? AND status = 'pending' AND kind = ? AND recipient = ? AND event_uid = ?`), OutboxSuperseded, []byte{}, m.SenderID, m.Kind, m.Recipient, m.EventUID); err != nil {
			return err
		}
	}
	// Several rows a statement: the sender's org waits on this transaction, and a meeting has a row
	// for each guest.
	for chunk := range slices.Chunk(fresh, outboxInsertRows) {
		args := make([]any, 0, len(chunk)*21)
		for _, m := range chunk {
			digest := ""
			if m.MustBeNew {
				digest = m.digest()
			}
			args = append(args, m.ID, m.DedupeKey, m.SenderID, m.Method, m.Recipient, m.Body, m.Sealed, m.EnvelopeRecord, utcPtr(m.ExpiresAt),
				m.Kind, m.MessageID, m.Cell, int64(m.KeyVersion), cmp.Or(m.Status, "pending"), now, now, digest, m.RecipientID, m.Class, m.EventUID, m.SenderID)
		}
		row := `(?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,?,'',?,?,?,?,?,` + userOrg + `)`
		if _, err := tx.ExecContext(ctx, c.q(`INSERT INTO scheduling_outbox
 (id,dedupe_key,sender_id,method,recipient,body,sealed,envelope_record,expires_at,kind,message_id,cell,key_version,status,attempts,next_attempt_at,last_error,created_at,digest,recipient_id,class,event_uid,org_id)
 VALUES `+strings.TrimSuffix(strings.Repeat(row+",", len(chunk)), ",")+` ON CONFLICT (dedupe_key) DO NOTHING`), args...); err != nil {
			return err
		}
	}
	if len(fresh) > 0 {
		return c.store.wake(ctx, tx, WakeOutbox)
	}

	return nil
}

// outboxInsertRows is how many outbox rows one INSERT holds, well under either database's limit on
// parameters.
const outboxInsertRows = 50

// queuedKeys is which of keys are already on an outbox row, whatever became of it.
func (c *calendarStore) queuedKeys(ctx context.Context, tx *sql.Tx, keys []string) (map[string]bool, error) {
	out := map[string]bool{}
	for chunk := range slices.Chunk(keys, 500) {
		in, args := inList(chunk)
		rows, err := tx.QueryContext(ctx, c.q(`SELECT dedupe_key FROM scheduling_outbox WHERE dedupe_key IN (`+in+`)`), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				rows.Close()
				return nil, err
			}
			out[k] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// validateHostedOutbox enforces EE1/EE3/EE8/EE10 on outbox rows in hosted mode: every row must
// carry sealed ciphertext (with any readable skeleton passing EE3's allowlist) or be an explicit
// skeleton-only message whose skeleton passes ValidateV2. An OutboxNotTold row carries nothing.
func validateHostedOutbox(m *OutboxMessage) error {
	if m.Status == OutboxNotTold {
		if len(m.Body)+len(m.Sealed)+len(m.EnvelopeRecord) != 0 {
			return ErrPlaintextRefused
		}
		return nil
	}
	if len(m.Sealed) == 0 {
		if !m.SkeletonOnly {
			return ErrPlaintextRefused
		}
		if len(m.Body) == 0 || skeleton.ValidateV2(m.Body) != nil {
			return ErrInvalidSkeleton
		}
		return nil
	}
	if len(m.Body) > 0 && skeleton.ValidateV2(m.Body) != nil {
		return ErrInvalidSkeleton
	}
	return nil
}

func (c *calendarStore) DueOutbox(ctx context.Context, now time.Time, limit int) ([]*OutboxMessage, error) {
	utcNow := now.UTC()
	rows, err := c.store.db.QueryContext(ctx, c.q(`SELECT id, dedupe_key, sender_id, method, recipient, body, sealed, envelope_record, expires_at, kind, message_id, cell, key_version, status, attempts, next_attempt_at, last_error, created_at, recipient_id, class
FROM scheduling_outbox WHERE status = 'pending' AND next_attempt_at <= ? AND (expires_at IS NULL OR expires_at > ?) AND `+c.store.orgServes("scheduling_outbox.org_id")+` AND `+c.store.unpaused("scheduling_outbox.sender_id")+` ORDER BY created_at, id LIMIT ?`), utcNow, utcNow, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*OutboxMessage
	for rows.Next() {
		var m OutboxMessage
		var exp sql.NullTime
		var kv int64
		if err := rows.Scan(&m.ID, &m.DedupeKey, &m.SenderID, &m.Method, &m.Recipient, &m.Body, &m.Sealed, &m.EnvelopeRecord, &exp,
			&m.Kind, &m.MessageID, &m.Cell, &kv, &m.Status, &m.Attempts, &m.NextAttempt, &m.LastError, &m.CreatedAt, &m.RecipientID, &m.Class); err != nil {
			return nil, err
		}
		m.KeyVersion = uint64(kv)
		if exp.Valid {
			t := exp.Time
			m.ExpiresAt = &t
		}
		out = append(out, &m)
	}
	return out, rows.Err()
}

// MailOutbox lists up to limit messages that KyPost has (OutboxWithMail) and that are due to be asked
// about, those of one sender together: only what the question needs.
func (c *calendarStore) MailOutbox(ctx context.Context, now time.Time, limit int) ([]*OutboxMessage, error) {
	rows, err := c.store.db.QueryContext(ctx, c.q(`SELECT id, sender_id, message_id, expires_at FROM scheduling_outbox
WHERE status = 'with_mail' AND next_attempt_at <= ? AND `+c.store.orgServes("scheduling_outbox.org_id")+` AND `+c.store.unpaused("scheduling_outbox.sender_id")+`
ORDER BY sender_id, id LIMIT ?`), now.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*OutboxMessage
	for rows.Next() {
		var m OutboxMessage
		var exp sql.NullTime
		if err := rows.Scan(&m.ID, &m.SenderID, &m.MessageID, &exp); err != nil {
			return nil, err
		}
		m.ExpiresAt = &exp.Time
		out = append(out, &m)
	}
	return out, rows.Err()
}

func (c *calendarStore) FinishOutbox(ctx context.Context, id, status string, next time.Time, lastError string) error {
	// A finished message keeps its dedupe key and outcome, never its body or sealed payload (EE10).
	res, err := c.store.db.ExecContext(ctx, c.q(`UPDATE scheduling_outbox SET status = ?, attempts = attempts + 1, next_attempt_at = ?, last_error = ?,
body = CASE WHEN ? = 'pending' THEN body ELSE ? END,
sealed = CASE WHEN ? = 'pending' THEN sealed ELSE NULL END,
envelope_record = CASE WHEN ? = 'pending' THEN envelope_record ELSE NULL END
WHERE id = ? AND status IN ('pending', 'with_mail')`), status, next.UTC(), lastError, status, []byte{}, status, status, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ExpireOutbox wipes every pending payload whose expiry has passed (EE10: 24 hours at most),
// whatever its org's state: a suspended org's or a paused delivery's payload goes too. It keeps
// the row's dedupe key and outcome ("expired") and returns how many it wiped.
func (c *calendarStore) ExpireOutbox(ctx context.Context, now time.Time) (int64, error) {
	res, err := c.store.db.ExecContext(ctx, c.q(`UPDATE scheduling_outbox SET status = 'expired', body = ?, sealed = NULL, envelope_record = NULL
WHERE status = 'pending' AND expires_at IS NOT NULL AND expires_at <= ?`), []byte{}, now.UTC())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func (c *calendarStore) PruneOutbox(ctx context.Context, before time.Time) error {
	if _, err := c.ExpireOutbox(ctx, time.Now()); err != nil {
		return err
	}
	_, err := c.store.db.ExecContext(ctx, c.q(`DELETE FROM scheduling_outbox WHERE status <> 'pending' AND created_at < ?`), before.UTC())
	return err
}

func (c *calendarStore) PruneInboxMail(ctx context.Context, before time.Time) error {
	_, err := c.store.db.ExecContext(ctx, c.q(`DELETE FROM scheduling_inbox WHERE mail_from <> '' AND created_at < ?`), before.UTC())
	return err
}

func (u *userStore) CalendarUser(ctx context.Context, org OrgID, email string) (*User, error) {
	return u.emailOwner(ctx, email, `AND (org_id = ? OR EXISTS (SELECT 1 FROM server_settings WHERE key = '`+TenancySetting+`' AND value = 'single'))`, org)
}

func (u *userStore) StoredBytes(ctx context.Context, ids []string) (map[string]int64, error) {
	out := map[string]int64{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := u.store.db.QueryContext(ctx, u.store.rebind(`SELECT c.owner_id, COALESCE(SUM(`+oBytes+`), 0)
FROM calendars c JOIN calendar_objects o ON o.calendar_id = c.id
WHERE c.owner_kind = 'user' AND c.owner_id IN (?`+strings.Repeat(", ?", len(ids)-1)+`) GROUP BY c.owner_id`), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

func (u *userStore) EmailOwner(ctx context.Context, email string) (*User, error) {
	return u.emailOwner(ctx, email, "")
}

// emailOwner is EmailOwner with the extra condition and, a constant, and its arguments.
func (u *userStore) emailOwner(ctx context.Context, email, and string, args ...any) (*User, error) {
	rows, err := u.store.db.QueryContext(ctx, u.store.rebind(`SELECT id FROM users
WHERE LOWER(email) = LOWER(?) AND email <> '' AND role = 'user' AND status = 'active' `+and+` LIMIT 2`), append([]any{email}, args...)...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(ids) != 1 {
		return nil, ErrNotFound
	}
	return u.GetUserByID(ctx, ids[0])
}

// nullString is s, or NULL for "".
func nullString(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }
