package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
	"github.com/Busnes-app/kycalendar/internal/store/migrations"
)

var (
	objBytes = migrations.ObjectBytes("calendar_objects")
	oBytes   = migrations.ObjectBytes("o")
)

// objectETag is the SHA-256 of data, then sealed for a sealed row.
func objectETag(data, sealed []byte) string {
	h := sha256.New()
	h.Write(data)
	if sealed != nil {
		h.Write([]byte{0})
		h.Write(sealed)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// sealedWrite holds the columns written to calendar_objects for a format v2 or plaintext write.
type sealedWrite struct {
	data      []byte
	sealed    []byte
	version   int64
	plainSize sql.NullInt64
	rawSizes  string
}

func (w sealedWrite) counted() int64 {
	if w.plainSize.Valid {
		return w.plainSize.Int64
	}
	return int64(len(w.data))
}

func (w sealedWrite) sizesJSON() string {
	if w.rawSizes != "" {
		return w.rawSizes
	}
	return "{}"
}

type calendarStore struct{ store *SQLStore }

func (c *calendarStore) q(query string) string { return c.store.rebind(query) }

func isUniqueViolation(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique") || strings.Contains(msg, "duplicate key")
}

// lockOwner serializes quota-checked writes per owner for the rest of tx. A transaction-scoped
// advisory lock also covers an owner with no calendar rows yet, which row locks cannot. SQLite
// needs nothing: its single connection already serializes transactions.
func (c *calendarStore) lockOwner(ctx context.Context, tx *sql.Tx, ownerKind, ownerID string) error {
	return c.store.lockKey(ctx, tx, "calendar-owner:"+ownerKind+":"+ownerID)
}

// ownerOrg is the org a new calendar joins: its user's, else the default org, which a
// multi-tenant install lacks (a group calendar there comes from a suite group).
func (c *calendarStore) ownerOrg(ctx context.Context, tx *sql.Tx, cal *Calendar) (OrgID, error) {
	org := DefaultOrg
	if cal.OwnerKind != "user" {
		return org, nil
	}
	err := tx.QueryRowContext(ctx, c.q(`SELECT org_id FROM users WHERE id = ?`), cal.OwnerID).Scan(&org)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultOrg, nil
	}
	return org, err
}

// userOrg and calendarOrg are a new row's org_id, from its sender's or its calendar's row.
const (
	userOrg     = `(SELECT org_id FROM users WHERE id = ?)`
	calendarOrg = `(SELECT org_id FROM calendars WHERE id = ?)`
)

func (c *calendarStore) CreateCalendar(ctx context.Context, cal *Calendar, maxPerOwner int) error {
	cal.CreatedAt = time.Now().UTC()
	tx, err := c.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if maxPerOwner > 0 {
		if err := c.lockOwner(ctx, tx, cal.OwnerKind, cal.OwnerID); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, c.q(`SELECT COUNT(*) FROM calendars WHERE owner_kind = ? AND owner_id = ?`), cal.OwnerKind, cal.OwnerID).Scan(&n); err != nil {
			return err
		}
		if n >= maxPerOwner {
			return countQuota(QuotaCalendarCap, "calendars", maxPerOwner, n, 1)
		}
	}
	if len(cal.Components) == 0 {
		cal.Components = []string{"VEVENT"} // the column default
	}
	org, err := c.ownerOrg(ctx, tx, cal)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, c.q(`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, color, description, components, created_at, org_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`), cal.ID, cal.OwnerKind, cal.OwnerID, cal.Slug, cal.Name, cal.Color, cal.Description, strings.Join(cal.Components, ","), cal.CreatedAt, org)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrAlreadyExists
		}
		return err
	}
	return tx.Commit()
}

const calendarCols = `id, owner_kind, owner_id, slug, name, color, description, components, seq, created_at, org_id, sealed_metadata, rotate_required,
(SELECT COUNT(*) FROM calendar_subscriptions s WHERE s.calendar_id = calendars.id),
(SELECT COUNT(*) FROM suite_group_calendars a WHERE a.calendar_id = calendars.id AND a.archived)`

func scanCalendar(row interface{ Scan(...any) error }) (*Calendar, error) {
	var cal Calendar
	var subscribed, archived int
	var comps string
	err := row.Scan(&cal.ID, &cal.OwnerKind, &cal.OwnerID, &cal.Slug, &cal.Name, &cal.Color, &cal.Description, &comps, &cal.Seq, &cal.CreatedAt, &cal.OrgID, &cal.SealedMetadata, &cal.RotateRequired, &subscribed, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	cal.Subscribed = subscribed > 0
	cal.Archived = archived > 0
	cal.Components = strings.Split(comps, ",")
	return &cal, err
}

// refuseReadOnly is ErrReadOnly when calendarID mirrors an ICS link or is an archived suite
// group's calendar. Every event write checks it inside its transaction, so no path (web, CalDAV,
// scheduling, agent) can edit either.
func (c *calendarStore) refuseReadOnly(ctx context.Context, tx *sql.Tx, calendarID string) error {
	var n int
	if err := tx.QueryRowContext(ctx, c.q(`SELECT (SELECT COUNT(*) FROM calendar_subscriptions WHERE calendar_id = ?)
+ (SELECT COUNT(*) FROM suite_group_calendars WHERE calendar_id = ? AND archived)`), calendarID, calendarID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrReadOnly
	}
	return nil
}

func (c *calendarStore) GetCalendarBySlug(ctx context.Context, ownerKind, ownerID, slug string) (*Calendar, error) {
	return scanCalendar(c.store.db.QueryRowContext(ctx, c.q(`SELECT `+calendarCols+` FROM calendars
WHERE owner_kind = ? AND owner_id = ? AND slug = ?`), ownerKind, ownerID, slug))
}

func (c *calendarStore) queryCalendars(ctx context.Context, query string, args ...any) ([]*Calendar, error) {
	return c.queryCalendarsOn(ctx, c.store.db, query, args...)
}

func (c *calendarStore) queryCalendarsOn(ctx context.Context, q dbConn, query string, args ...any) ([]*Calendar, error) {
	rows, err := q.QueryContext(ctx, c.q(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Calendar
	for rows.Next() {
		cal, err := scanCalendar(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, cal)
	}
	return out, rows.Err()
}

func (c *calendarStore) ListCalendarsByOwner(ctx context.Context, ownerKind, ownerID string) ([]*Calendar, error) {
	return c.queryCalendars(ctx, `SELECT `+calendarCols+` FROM calendars WHERE owner_kind = ? AND owner_id = ? ORDER BY created_at, id`, ownerKind, ownerID)
}

func (c *calendarStore) ListCalendarsByKind(ctx context.Context, ownerKind string) ([]*Calendar, error) {
	return c.queryCalendars(ctx, `SELECT `+calendarCols+` FROM calendars WHERE owner_kind = ? ORDER BY name, id`, ownerKind)
}

func (c *calendarStore) GetCalendarByID(ctx context.Context, id string) (*Calendar, error) {
	return scanCalendar(c.store.db.QueryRowContext(ctx, c.q(`SELECT `+calendarCols+` FROM calendars WHERE id = ?`), id))
}

func (c *calendarStore) DeleteCalendar(ctx context.Context, id string) error {
	none := func(*sql.Tx) error { return nil }
	return c.deleteCalendar(ctx, id, none, none)
}

func (c *calendarStore) DeleteOwnedCalendar(ctx context.Context, ownerID, id string) error {
	return c.deleteCalendar(ctx, id, func(tx *sql.Tx) error { return c.ownedBy(ctx, tx, ownerID, id) }, func(*sql.Tx) error { return nil })
}

func (c *calendarStore) DeleteSubscribedCalendar(ctx context.Context, ownerID, id string, claim Claim) error {
	return c.deleteCalendar(ctx, id, func(tx *sql.Tx) error { return c.ownedBy(ctx, tx, ownerID, id) },
		func(tx *sql.Tx) error { return c.holdClaim(ctx, tx, id, claim) })
}

// deleteCalendar deletes calendar id if owned and held allow it: owned runs before any calendar row is
// taken, held right before the deletion, after the presence rows that every deletion takes first.
func (c *calendarStore) deleteCalendar(ctx context.Context, id string, owned, held func(*sql.Tx) error) error {
	tx, err := c.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := owned(tx); err != nil {
		return err
	}
	if err := c.touchPresence(ctx, tx, id); err != nil {
		return err
	}
	if err := held(tx); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, c.q(`DELETE FROM calendars WHERE id = ?`), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if err := c.closeMeetings(ctx, tx, `calendar_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

const grantSelect = `SELECT g.calendar_id, g.group_id, gr.display_name, g.role FROM calendar_grants g JOIN groups gr ON gr.id = g.group_id `

func (c *calendarStore) queryGrants(ctx context.Context, db queryer, rest string, args ...any) ([]CalendarGrant, error) {
	rows, err := db.QueryContext(ctx, c.q(grantSelect+rest), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CalendarGrant
	for rows.Next() {
		var g CalendarGrant
		if err := rows.Scan(&g.CalendarID, &g.GroupID, &g.GroupName, &g.Role); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (c *calendarStore) ListGrants(ctx context.Context, calendarID string) ([]CalendarGrant, error) {
	return c.queryGrants(ctx, c.store.db, `WHERE g.calendar_id = ? ORDER BY gr.display_name, g.group_id`, calendarID)
}

// WriterCheck decides inside a write's own transaction whether UserID may still write to CalendarID:
// under the org's lock, which every signed change of a grant or a roster takes alone, and an erasure
// that hands a calendar over. What the caller decided before the write may be out of date by then, of
// an owner too. nil is a write that no role decides, such as the server's own.
type WriterCheck struct {
	UserID, CalendarID string
	// Allow gets the calendar's owner and UserID's own grants, as stored now.
	Allow func(ownerKind, ownerID string, grants []CalendarGrant, accounts []CalendarAccountGrant) error
}

// ask runs the check in tx, which holds org's lock.
func (w *WriterCheck) ask(ctx context.Context, s *SQLStore, tx *sql.Tx, org OrgID) error {
	if w == nil {
		return nil
	}
	var ownerKind, ownerID string
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT owner_kind, owner_id FROM calendars WHERE id = ?`), w.CalendarID).Scan(&ownerKind, &ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	grants, err := s.calendars.userGrants(ctx, tx, w.UserID)
	if err != nil {
		return err
	}
	accounts, err := s.e2ee.userAccountGrants(ctx, tx, org, w.UserID)
	if err != nil {
		return err
	}
	return w.Allow(ownerKind, ownerID, grants, accounts)
}

func (c *calendarStore) UserGrants(ctx context.Context, userID string) ([]CalendarGrant, error) {
	return c.userGrants(ctx, c.store.db, userID)
}

func (c *calendarStore) userGrants(ctx context.Context, db queryer, userID string) ([]CalendarGrant, error) {
	return c.queryGrants(ctx, db, `JOIN group_members m ON m.group_id = g.group_id WHERE m.user_id = ? ORDER BY g.calendar_id, g.group_id`, userID)
}

func (c *calendarStore) DeleteGrant(ctx context.Context, calendarID, groupID string) error {
	tx, err := c.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.store.lockGroupOrg(ctx, tx, groupID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, c.q(`DELETE FROM calendar_grants WHERE calendar_id = ? AND group_id = ?`), calendarID, groupID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if err := c.store.e2ee.markCalendarGroupRevokedTx(ctx, tx, calendarID, groupID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (c *calendarStore) UpdateCalendar(ctx context.Context, id string, name, description, color *string) error {
	res, err := c.store.db.ExecContext(ctx, c.q(`UPDATE calendars SET
name = COALESCE(?, name), description = COALESCE(?, description), color = COALESCE(?, color) WHERE id = ?`),
		name, description, color, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

const objectCols = `calendar_id, name, component, uid, etag, data, first_start, last_end, modified_at, invitation_sender, invitation_attendee, invitation_recipient`

// readCols are objectCols and the sealed parts, for reads that merge (content.go).
const readCols = objectCols + `, sealed, parts_version`

func scanObject(row interface{ Scan(...any) error }) (*CalendarObject, error) {
	var o CalendarObject
	var last sql.NullInt64
	err := row.Scan(&o.CalendarID, &o.Name, &o.Component, &o.UID, &o.ETag, &o.Data, &o.FirstStart, &last, &o.ModifiedAt, &o.InvitationSender, &o.InvitationAttendee, &o.InvitationRecipient, &o.Sealed, &o.PartsVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if last.Valid {
		o.LastEnd = &last.Int64
	}
	return &o, err
}

func (c *calendarStore) queryObjects(ctx context.Context, query string, args ...any) ([]*CalendarObject, error) {
	return c.queryObjectsOn(ctx, c.store.db, query, args...)
}

func (c *calendarStore) queryObjectsOn(ctx context.Context, q dbConn, query string, args ...any) ([]*CalendarObject, error) {
	rows, err := q.QueryContext(ctx, c.q(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*CalendarObject
	for rows.Next() {
		o, err := scanObject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *calendarStore) getObject(ctx context.Context, where string, args ...any) (*CalendarObject, error) {
	return scanObject(c.store.db.QueryRowContext(ctx, c.q(`SELECT `+readCols+` FROM calendar_objects WHERE `+where), args...))
}

func (c *calendarStore) GetObject(ctx context.Context, calendarID, name string) (*CalendarObject, error) {
	return c.getObject(ctx, `calendar_id = ? AND name = ?`, calendarID, name)
}

func (c *calendarStore) GetObjectByUID(ctx context.Context, calendarID, uid string) (*CalendarObject, error) {
	return c.getObject(ctx, `calendar_id = ? AND uid = ?`, calendarID, uid)
}

func (c *calendarStore) HeldSkeletons(ctx context.Context, calendarIDs, uids []string) ([]*CalendarObject, error) {
	var out []*CalendarObject
	in := func(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }
	for len(uids) > 0 && len(calendarIDs) > 0 {
		chunk := uids[:min(len(uids), 500)]
		uids = uids[len(chunk):]
		args := make([]any, 0, len(calendarIDs)+len(chunk))
		for _, id := range calendarIDs {
			args = append(args, id)
		}
		for _, u := range chunk {
			args = append(args, u)
		}
		rows, err := c.store.db.QueryContext(ctx, c.q(`SELECT uid, data FROM calendar_objects WHERE component = 'VEVENT' AND calendar_id IN (`+
			in(len(calendarIDs))+`) AND uid IN (`+in(len(chunk))+`)`), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var o CalendarObject
			if err := rows.Scan(&o.UID, &o.Data); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, &o)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (c *calendarStore) ListObjects(ctx context.Context, calendarID string) ([]*CalendarObject, error) {
	return c.queryObjects(ctx, `SELECT `+readCols+` FROM calendar_objects WHERE calendar_id = ? ORDER BY name`, calendarID)
}

// ListObjectsInRange is a superset of the component's objects overlapping [start, end): last_end
// equal to start keeps a zero-length event at start (RFC 4791 §9.9); callers apply the exact overlap.
func (c *calendarStore) ListObjectsInRange(ctx context.Context, calendarID, component string, start, end int64) ([]*CalendarObject, error) {
	return c.queryObjects(ctx, `SELECT `+readCols+` FROM calendar_objects
WHERE calendar_id = ? AND component = ? AND first_start < ? AND (last_end IS NULL OR last_end >= ?) ORDER BY name`, calendarID, component, end, start)
}

// bump advances the calendar sequence, logs one change, and returns the post-lock rotate_required
// flag inside tx.
func (c *calendarStore) bump(ctx context.Context, tx *sql.Tx, calendarID, name string, deleted bool) (bool, error) {
	var seq int64
	var rotateRequired bool
	if err := tx.QueryRowContext(ctx, c.q(`UPDATE calendars SET seq = seq + 1 WHERE id = ? RETURNING seq, rotate_required`), calendarID).Scan(&seq, &rotateRequired); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrNotFound
		}
		return false, err
	}
	flag := 0
	if deleted {
		flag = 1
	}
	_, err := tx.ExecContext(ctx, c.q(`INSERT INTO calendar_changes (calendar_id, seq, name, deleted, changed_at) VALUES (?, ?, ?, ?, ?)`),
		calendarID, seq, name, flag, time.Now().UTC())
	return rotateRequired, err
}

func (c *calendarStore) loadExistingObject(ctx context.Context, tx *sql.Tx, calendarID, name string) (existingObjectRow, error) {
	var row existingObjectRow
	err := tx.QueryRowContext(ctx, c.q(`SELECT etag, component, uid, data, sealed, parts_version, content_sizes, `+objBytes+`, invitation_sender, invitation_attendee, invitation_recipient FROM calendar_objects WHERE calendar_id = ? AND name = ?`),
		calendarID, name).Scan(&row.etag, &row.component, &row.uid, &row.data, &row.sealed, &row.partsVersion, &row.contentSizes, &row.countedBytes, &row.invitationSender, &row.invitationAttendee, &row.invitationRecipient)
	if errors.Is(err, sql.ErrNoRows) {
		return existingObjectRow{}, nil
	}
	if err != nil {
		return existingObjectRow{}, err
	}
	row.exists = true
	return row, nil
}

// putOpts configures optional E2EE/org-scoping and lock-mode controls for putObjectPlanned and
// deleteObjectPlanned.
type putOpts struct {
	forceV2            bool
	expectOrg          OrgID
	expectPartsVersion *int64
	exclusiveOrg       bool
	countMessages      bool // the messages count against their sender's byte limit, as SubmitSealedOutbox's do
	refuseGuests       bool // delete: ErrEventHasGuests for a meeting or its mark, a booking aside
	serverParts        bool // the parts are the server's own, checked by the caller (storedOrOwnParts)
	writer             *WriterCheck
	phone              *PhoneWriteAuth // the request came with a phone writer's proof: beside writer, only what checkPhoneWriter and checkPhoneEntry allow
}

// sharedEvent reports whether data is a meeting or the mark of one. What doesn't decode is treated
// as one: a write that can't say what it changes is refused.
func sharedEvent(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	cal, err := ical.NewDecoder(bytes.NewReader(data)).Decode()
	return err != nil || itip.Shared(cal)
}

// bookedEvent reports whether sealed is what a booking page stored: its base came with the visitor. The
// host takes it away like an event of their own: nobody was invited, and the manage page tells the
// visitor. A client that only says so of its own meeting leaves its own guests untold.
func bookedEvent(sealed []byte) bool {
	parts, err := contentkey.DecodePartsV2(sealed)
	return err == nil && slices.ContainsFunc(parts, func(p contentkey.PartV2) bool {
		return p.Kind == contentkey.PartBase && p.Ref == contentkey.RefWorker && p.Provenance == "booking"
	})
}

// retryObjectWrite runs f, retrying under an exclusive org lock if a shared-lock attempt saw
// quota/pool-enforced growth or sponsorship/scheduling state, and retrying on PostgreSQL deadlock 40P01.
func retryObjectWrite[T any](f func(exclusiveOrg bool) (T, error)) (T, error) {
	exclusive := false
	for {
		v, err := retryDeadlock(func() (T, error) {
			return f(exclusive)
		})
		if errors.Is(err, errNeedExclusiveOrgLock) && !exclusive {
			exclusive = true
			continue
		}
		return v, err
	}
}

func (c *calendarStore) PutObject(ctx context.Context, o *CalendarObject, ifMatch string, ifNoneMatch bool, lim OwnerLimits) (bool, error) {
	return c.PutObjectPlanned(ctx, o, ifMatch, ifNoneMatch, lim, nil)
}

func (c *calendarStore) PutObjectPlanned(ctx context.Context, o *CalendarObject, ifMatch string, ifNoneMatch bool, lim OwnerLimits, plan Planner) (bool, error) {
	uid := o.UID
	return retryObjectWrite(func(exclusiveOrg bool) (bool, error) {
		o.UID = uid // an attempt may fill it from the row it read
		return c.putObjectPlanned(ctx, o, ifMatch, ifNoneMatch, lim, plan, nil, putOpts{exclusiveOrg: exclusiveOrg})
	})
}

// beforeObjectWrite, when set by a test, runs in an object write between its reads and its write.
var beforeObjectWrite func()

func (c *calendarStore) putObjectPlanned(ctx context.Context, o *CalendarObject, ifMatch string, ifNoneMatch bool, lim OwnerLimits, plan Planner, tx *sql.Tx, opts putOpts) (bool, error) {
	if len(o.Name) > sealedexport.MaxObjectNameBytes || len(o.UID) > sealedexport.MaxObjectUIDBytes {
		return false, ErrObjectTooLarge
	}
	o.ModifiedAt = time.Now().UTC()

	ownTx := tx == nil
	if ownTx {
		var err error
		tx, err = c.store.beginTx(ctx)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
	}

	var calOrg OrgID
	var ownerKind, ownerID string
	var rawQuotas, mode, staff string
	var since, seq, sent, expires, reportUsed, stale, now int64
	var ceiling sql.NullInt64
	var inflight bool
	var estPrevBytes int64
	var err error
	prevBytesSubquery := `COALESCE((SELECT ` + objBytes + ` FROM calendar_objects WHERE calendar_id = calendars.id AND name = ?), -1)`
	policyCols := `o.quotas_json,
COALESCE((SELECT value FROM server_settings WHERE key='tenancy_mode'), ''),
COALESCE((SELECT value FROM server_settings WHERE key='tenancy_staff_org'), ''),
o.pool_since, o.pool_seq, o.pool_sent_at, o.pool_ceiling, o.pool_expires_at, o.pool_inflight, o.pool_report_used, o.pool_stale_seq, ` + c.store.dbNow() + `, ` + prevBytesSubquery
	if opts.expectOrg != "" {
		gate := c.store.orgServes("calendars.org_id")
		if c.store.e2ee.export {
			gate = "EXISTS (SELECT 1 FROM orgs WHERE orgs.id = calendars.org_id)"
		}
		var orgActive bool
		err = tx.QueryRowContext(ctx, c.q(`SELECT calendars.org_id, calendars.owner_kind, calendars.owner_id, `+gate+`, `+policyCols+`
FROM calendars JOIN orgs o ON o.id = calendars.org_id WHERE calendars.id = ?`), o.Name, o.CalendarID).
			Scan(&calOrg, &ownerKind, &ownerID, &orgActive, &rawQuotas, &mode, &staff, &since, &seq, &sent, &ceiling, &expires, &inflight, &reportUsed, &stale, &now, &estPrevBytes)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (calOrg != opts.expectOrg || !orgActive)) {
			return false, ErrNotFound
		}
	} else {
		err = tx.QueryRowContext(ctx, c.q(`SELECT calendars.org_id, calendars.owner_kind, calendars.owner_id, `+policyCols+`
FROM calendars JOIN orgs o ON o.id = calendars.org_id WHERE calendars.id = ?`), o.Name, o.CalendarID).
			Scan(&calOrg, &ownerKind, &ownerID, &rawQuotas, &mode, &staff, &since, &seq, &sent, &ceiling, &expires, &inflight, &reportUsed, &stale, &now, &estPrevBytes)
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrNotFound
		}
	}
	if err != nil {
		return false, err
	}

	estNewBytes := int64(len(o.Data) + len(o.Sealed))
	// SkeletonOnly over an existing sealed row preserves prevSealed, so treat it as potentially
	// growing when choosing the initial lock mode; the post-seal check below enforces the exact delta.
	estGrows := estPrevBytes < 0 || estNewBytes > estPrevBytes || (o.SkeletonOnly && len(o.Sealed) == 0)
	prePool, _ := orgPoolBudget(mode, staff, calOrg, since, seq, sent, expires, reportUsed, stale, now, ceiling, inflight)
	hasOrgLimit := parseOrgQuotas(rawQuotas).MaxBytes != nil || prePool != nil

	// Acquire org lock first: exclusive for any quota/pool-enforced growth, install-wide cap, or
	// sponsorship/scheduling/delivery write so aggregate org usage is serialized before reading
	// g.before; shared only for unlimited orgs and strictly non-growing writes without
	// sponsorship/scheduling (still excluding exclusive org operations such as storage reports,
	// purges, bookings, and growing quota-enforced writes).
	needExcl := !ownTx || opts.exclusiveOrg || lim.MaxTotalBytes > 0 || plan != nil || o.DeliveryID != "" || o.FoldInboxID != "" || o.DeliveryRecipient != "" || (hasOrgLimit && estGrows)
	if ownTx {
		if lim.MaxTotalBytes > 0 {
			keys := []string{totalLock, orgLockKey(calOrg)}
			slices.Sort(keys)
			for _, k := range slices.Compact(keys) {
				if err := c.store.lockKey(ctx, tx, k); err != nil {
					return false, err
				}
			}
		} else if needExcl {
			if err := c.store.lockKey(ctx, tx, orgLockKey(calOrg)); err != nil {
				return false, err
			}
		} else {
			if err := c.store.lockKeyShared(ctx, tx, orgLockKey(calOrg)); err != nil {
				return false, err
			}
		}
	}

	if err := opts.writer.ask(ctx, c.store, tx, calOrg); err != nil {
		return false, err
	}
	if opts.phone != nil {
		if err := c.checkPhoneWriter(ctx, tx, calOrg, *opts.phone, o.CalendarID); err != nil {
			return false, err
		}
	}

	installLimits := lim
	lim, guard, err := c.orgLimitsForOrg(ctx, tx, calOrg, lim)
	if err != nil {
		return false, err
	}
	if !needExcl && guard != nil && estGrows {
		return false, errNeedExclusiveOrgLock
	}

	limited := lim.MaxObjects > 0 || lim.MaxBytes > 0
	if limited {
		// Owner lock before the calendar row lock in bump: one order for every quota-checked writer.
		if err := c.lockOwner(ctx, tx, ownerKind, ownerID); err != nil {
			return false, err
		}
	}

	// bump first: its row lock serializes writers per calendar, so the checks below are race-free.
	rotReq, err := c.bump(ctx, tx, o.CalendarID, o.Name, false)
	if err != nil {
		return false, err
	}
	if err := c.refuseReadOnly(ctx, tx, o.CalendarID); err != nil {
		return false, err
	}
	prev, err := c.loadExistingObject(ctx, tx, o.CalendarID, o.Name)
	if err != nil {
		return false, err
	}
	exists := prev.exists
	if opts.expectPartsVersion != nil {
		if !exists {
			if *opts.expectPartsVersion != 0 {
				return false, ErrPreconditionFailed
			}
		} else if prev.partsVersion != *opts.expectPartsVersion {
			return false, ErrPreconditionFailed
		}
	}
	if (ifNoneMatch && exists) || (ifMatch != "" && (!exists || (ifMatch != "*" && prev.etag != ifMatch))) {
		return false, ErrPreconditionFailed
	}
	if o.RefuseGuests && sharedEvent(prev.data) {
		return false, ErrEventHasGuests
	}
	if opts.phone != nil {
		if err := c.checkPhoneEntry(ctx, tx, o.CalendarID, o.Name, prev); err != nil {
			return false, err
		}
	}
	if opts.forceV2 {
		if len(o.Sealed) == 0 && !o.SkeletonOnly {
			return false, ErrPlaintextRefused
		}
		if len(o.Sealed) > 0 && !contentkey.IsPartsV2(o.Sealed) {
			return false, ErrInvalidParts
		}
	}
	var rows []*OutboxMessage
	if plan != nil {
		var prevData []byte
		if exists {
			prevData = prev.data
		}
		data, planned, err := plan(prevData)
		if err != nil {
			return false, err
		}
		if data != nil {
			o.Data = data
		}
		rows = planned
	}
	book, err := c.settleResources(ctx, tx, o, rows)
	if err != nil {
		return false, err
	}
	existingSealed := exists && len(prev.sealed) > 0
	var stored sealedWrite
	if opts.forceV2 || c.store.requireSealed.Load() || o.SkeletonOnly || len(o.Sealed) > 0 || existingSealed {
		var maxKeyVer int64
		if len(o.Sealed) > 0 {
			if err := tx.QueryRowContext(ctx, c.q(`SELECT COALESCE(MAX(version), 0) FROM calendar_keys WHERE calendar_id = ?`), o.CalendarID).Scan(&maxKeyVer); err != nil {
				return false, err
			}
		}
		stored, err = c.sealV2ForWriteFromRow(ctx, tx, o, prev, rotReq, maxKeyVer, opts.serverParts)
	} else {
		stored = sealedWrite{data: o.Data}
	}
	if err != nil {
		return false, err
	}
	var other string
	err = tx.QueryRowContext(ctx, c.q(`SELECT name FROM calendar_objects WHERE calendar_id = ? AND uid = ? AND name <> ?`),
		o.CalendarID, o.UID, o.Name).Scan(&other)
	if err == nil {
		return false, ErrUIDConflict
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err := c.invitationChargeFromRow(ctx, tx, o, prev); err != nil {
		return false, err
	}
	var reserve *cancellationReservation
	var hadPrevReserve bool
	if o.Component != "VTODO" || (exists && prev.component != "VTODO") || len(rows) > 0 {
		reserve, hadPrevReserve, err = c.cancellationReserve(ctx, tx, o, rows)
		if err != nil {
			return false, err
		}
	}
	delta := stored.counted() - prev.countedBytes
	hasCrossUserOrSched := o.InvitationSender != "" || o.InvitationRecipient != "" || reserve != nil || len(rows) > 0
	if !needExcl && (hasCrossUserOrSched || hadPrevReserve || prev.invitationSender != "" || (guard != nil && delta > 0)) {
		return false, errNeedExclusiveOrgLock
	}
	// Every user this write charges, from here to the queue, under their org's lock: an
	// invitation copy is charged to a sender who may sit in another org. Ordinary personal
	// calendar writes without invitations or scheduling already hold their owner's org lock.
	if hasCrossUserOrSched {
		charged := []string{o.InvitationSender, o.InvitationRecipient}
		if ownerKind == "user" {
			charged = append(charged, ownerID)
		}
		if reserve != nil {
			charged = append(charged, reserve.sender)
		}
		for _, m := range rows {
			charged = append(charged, m.SenderID)
		}
		if err := c.store.lockUserOrgs(ctx, tx, charged...); err != nil {
			return false, err
		}
	}
	kind, id := ownerKind, ownerID
	if o.InvitationRecipient != "" {
		kind, id = "user", o.InvitationRecipient
	}
	if o.InvitationSender != "" {
		kind, id = "user", o.InvitationSender
	}
	var reserved int64
	if reserve != nil {
		reserved = reserve.bytes
	}
	var senders []string
	ownerMaxBytes := lim.MaxBytes
	if kind == "user" {
		senders = append(senders, id)
		if kind != ownerKind || id != ownerID {
			ownerMaxBytes, err = c.senderByteLimit(ctx, tx, id, installLimits.MaxBytes)
			if err != nil {
				return false, err
			}
		}
	}
	if reserve != nil {
		senders = append(senders, reserve.sender)
	}
	if reserve != nil && (kind != "user" || id != reserve.sender) {
		maxBytes, err := c.senderByteLimit(ctx, tx, reserve.sender, installLimits.MaxBytes)
		if err != nil {
			return false, err
		}
		if maxBytes > 0 {
			_, used, err := c.ownerUsage(ctx, tx, "user", reserve.sender, o.CalendarID, o.Name)
			if err != nil {
				return false, err
			}
			if used+reserved > maxBytes {
				return false, byteQuota(QuotaCancellationReservation, maxBytes, used, reserved)
			}
		}
	}

	// Owner and total quota errors return directly here (the removed refuse/quota loop was only
	// the legacy KCP1 worker-patch fallback; multi-tenant storage-pool refresh is handled by
	// storage_pool.go/org_quotas.go and RetryStorageRefresh).
	if limited {
		var ownerReserve int64
		if reserve != nil && kind == "user" && id == reserve.sender {
			ownerReserve = reserved
		}
		n, used, err := c.ownerUsage(ctx, tx, kind, id, o.CalendarID, o.Name)
		if err != nil {
			return false, err
		}
		for _, m := range rows {
			if opts.countMessages && kind == "user" && m.SenderID == id {
				used += int64(len(m.Body) + len(m.Sealed) + len(m.EnvelopeRecord))
			}
		}
		if lim.MaxObjects > 0 && n+1 > lim.MaxObjects {
			return false, countQuota(QuotaUserCap, "objects", lim.MaxObjects, n, 1)
		} else if ownerMaxBytes > 0 && used+stored.counted()+ownerReserve > ownerMaxBytes {
			reason := QuotaUserCap
			if used+stored.counted() <= ownerMaxBytes {
				reason = QuotaCancellationReservation
			}
			return false, byteQuota(reason, ownerMaxBytes, used, stored.counted()+ownerReserve)
		}
	}

	if lim.MaxTotalBytes > 0 {
		// calendar_usage is kept by triggers in each writing transaction (migration 12/46/60). Pending
		// outbox bodies share the cap: they sit in the same database and the same capsule.
		var used int64
		err := tx.QueryRowContext(ctx, c.q(`SELECT bytes - ? + `+pendingOutboxBytes+` FROM calendar_usage WHERE id = 1`), prev.countedBytes).Scan(&used)
		if err != nil {
			return false, err
		}

		var othersReserved int64
		if err := tx.QueryRowContext(ctx, c.q(`SELECT COALESCE(SUM(bytes),0) FROM cancellation_reservations WHERE NOT(calendar_id=? AND name=?)`), o.CalendarID, o.Name).Scan(&othersReserved); err != nil {
			return false, err
		}
		growth, err := c.cancellationGrowth(ctx, tx, o.CalendarID, o.Name, nil)
		if err != nil {
			return false, err
		}
		usedWithReservations := used + othersReserved + sumGrowth(growth)
		if usedWithReservations+stored.counted()+reserved > lim.MaxTotalBytes {
			reason := QuotaInstanceCap
			if used+stored.counted() <= lim.MaxTotalBytes {
				reason = QuotaCancellationReservation
			}
			return false, byteQuota(reason, lim.MaxTotalBytes, usedWithReservations, stored.counted()+reserved)
		}
	}
	if beforeObjectWrite != nil {
		beforeObjectWrite()
	}
	o.ETag = objectETag(stored.data, stored.sealed)
	o.PartsVersion = stored.version

	_, err = tx.ExecContext(ctx, c.q(`INSERT INTO calendar_objects (`+objectCols+`, sealed, parts_version, plain_size, content_sizes, alarm_bytes, org_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (calendar_id, name) DO UPDATE SET component = excluded.component, uid = excluded.uid, etag = excluded.etag, data = excluded.data,
first_start = excluded.first_start, last_end = excluded.last_end, modified_at = excluded.modified_at, invitation_sender = excluded.invitation_sender, invitation_attendee = excluded.invitation_attendee, invitation_recipient = excluded.invitation_recipient,
sealed = excluded.sealed, parts_version = excluded.parts_version, plain_size = excluded.plain_size, content_sizes = excluded.content_sizes, alarm_bytes = excluded.alarm_bytes`),
		o.CalendarID, o.Name, o.Component, o.UID, o.ETag, stored.data, o.FirstStart, o.LastEnd, o.ModifiedAt, o.InvitationSender, o.InvitationAttendee, o.InvitationRecipient,
		stored.sealed, stored.version, stored.plainSize, stored.sizesJSON(), 0, calOrg)
	if err != nil {
		if isUniqueViolation(err) {
			return false, ErrUIDConflict
		}
		return false, err
	}
	if book != nil {
		if err := book(); err != nil {
			return false, err
		}
	}
	if reserve != nil || hadPrevReserve {
		if err := c.writeCancellationReserve(ctx, tx, o, reserve); err != nil {
			return false, err
		}
	}
	if len(rows) > 0 || (o.Component != "VTODO" && (o.InvitationSender != "" || reserve != nil)) {
		if err := c.queue(ctx, tx, rows, installLimits, senders...); err != nil {
			return false, err
		}
	}
	touchesEvent := o.Component != "VTODO" || (exists && prev.component != "VTODO") || o.Meeting != nil
	if touchesEvent {
		if err := c.touchMeeting(ctx, tx, o.CalendarID, o.Name, o.WriterID, o.Meeting, false); err != nil {
			return false, err
		}
	}
	if w := o.WorkerKey; w != nil {
		if len(w.Wrapped) == 0 || !partsUnder(o.Sealed, w.ID, w.Version) {
			return false, ErrInvalidParts
		}
		// A server-written part is sealed to the calendar's newest key version: a rotation
		// since it was sealed refuses it, and the next sync seals again.
		var newest int64
		if err := tx.QueryRowContext(ctx, c.q(`SELECT COALESCE(MAX(version), 0) FROM calendar_keys WHERE calendar_id = ?`), o.CalendarID).Scan(&newest); err != nil {
			return false, err
		}
		if uint64(newest) != w.Version {
			return false, ErrRotateRequired
		}
		if _, err := tx.ExecContext(ctx, c.q(`INSERT INTO worker_keys (id, calendar_id, wrapped, created_at, key_version) VALUES (?, ?, ?, ?, ?)`),
			w.ID, o.CalendarID, w.Wrapped, time.Now().UTC(), int64(w.Version)); err != nil {
			return false, err
		}
	}
	if touchesEvent {
		if err := c.touchPresence(ctx, tx, o.CalendarID); err != nil {
			return false, err
		}
	}
	exactDelta := needExcl && len(rows) == 0 && reserve == nil && !hadPrevReserve && o.FoldInboxID == "" && o.DeliveryID == "" && o.InvitationSender == "" && prev.invitationSender == ""
	if err := guard.checkDelta(ctx, c, tx, delta, exactDelta); err != nil {
		return false, err
	}
	if ownTx {
		return !exists, tx.Commit()
	}
	return !exists, nil
}

func (c *calendarStore) DeleteObject(ctx context.Context, calendarID, name, ifMatch string) error {
	return c.DeleteObjectPlanned(ctx, calendarID, name, ifMatch, OwnerLimits{}, nil)
}

func (c *calendarStore) DeleteObjectPlanned(ctx context.Context, calendarID, name, ifMatch string, lim OwnerLimits, plan Planner) error {
	_, err := retryObjectWrite(func(exclusiveOrg bool) (struct{}, error) {
		return struct{}{}, c.deleteObjectPlanned(ctx, calendarID, name, ifMatch, lim, plan, nil, putOpts{exclusiveOrg: exclusiveOrg})
	})
	return err
}

func (c *calendarStore) deleteObjectPlanned(ctx context.Context, calendarID, name, ifMatch string, lim OwnerLimits, plan Planner, tx *sql.Tx, opts putOpts) error {
	ownTx := tx == nil
	if ownTx {
		var err error
		tx, err = c.store.beginTx(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback()
	}
	var calOrg OrgID
	var err error
	if opts.expectOrg != "" {
		gate := c.store.orgServes("calendars.org_id")
		if c.store.e2ee.export {
			gate = "EXISTS (SELECT 1 FROM orgs WHERE orgs.id = calendars.org_id)"
		}
		var orgActive bool
		err = tx.QueryRowContext(ctx, c.q(`SELECT org_id, `+gate+` FROM calendars WHERE id = ?`), calendarID).Scan(&calOrg, &orgActive)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (calOrg != opts.expectOrg || !orgActive)) {
			return ErrNotFound
		}
	} else {
		err = tx.QueryRowContext(ctx, c.q(`SELECT org_id FROM calendars WHERE id = ?`), calendarID).Scan(&calOrg)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
	}
	if err != nil {
		return err
	}
	needExcl := !ownTx || opts.exclusiveOrg || plan != nil
	if ownTx {
		if needExcl {
			if err := c.store.lockKey(ctx, tx, orgLockKey(calOrg)); err != nil {
				return err
			}
		} else {
			if err := c.store.lockKeyShared(ctx, tx, orgLockKey(calOrg)); err != nil {
				return err
			}
		}
	}
	if err := opts.writer.ask(ctx, c.store, tx, calOrg); err != nil {
		return err
	}
	if opts.phone != nil {
		if err := c.checkPhoneWriter(ctx, tx, calOrg, *opts.phone, calendarID); err != nil {
			return err
		}
	}
	_, guard, err := c.orgLimitsForOrg(ctx, tx, calOrg, lim)
	if err != nil {
		return err
	}
	if _, err := c.bump(ctx, tx, calendarID, name, true); err != nil {
		return err
	}
	if err := c.refuseReadOnly(ctx, tx, calendarID); err != nil {
		return err
	}
	prev, err := c.loadExistingObject(ctx, tx, calendarID, name)
	if err != nil {
		return err
	}
	if !prev.exists {
		return ErrNotFound
	}
	if opts.expectPartsVersion != nil && prev.partsVersion != *opts.expectPartsVersion {
		return ErrPreconditionFailed
	}
	if ifMatch != "" && ifMatch != "*" && prev.etag != ifMatch {
		return ErrPreconditionFailed
	}
	if opts.refuseGuests && sharedEvent(prev.data) && !bookedEvent(prev.sealed) {
		return ErrEventHasGuests
	}
	if opts.phone != nil {
		if err := c.checkPhoneEntry(ctx, tx, calendarID, name, prev); err != nil {
			return err
		}
	}
	var rows []*OutboxMessage
	if plan != nil {
		if _, rows, err = plan(prev.data); err != nil {
			return err
		}
		senders := make([]string, 0, len(rows))
		for _, m := range rows {
			senders = append(senders, m.SenderID)
		}
		if err := c.store.lockUserOrgs(ctx, tx, senders...); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, c.q(`DELETE FROM calendar_objects WHERE calendar_id = ? AND name = ?`), calendarID, name); err != nil {
		return err
	}
	if len(rows) > 0 {
		if err := c.queue(ctx, tx, rows, lim); err != nil {
			return err
		}
	}
	if prev.component != "VTODO" {
		if err := c.touchMeeting(ctx, tx, calendarID, name, "", nil, true); err != nil {
			return err
		}
		if err := c.touchPresence(ctx, tx, calendarID); err != nil {
			return err
		}
	}
	exactDelta := needExcl && len(rows) == 0 && prev.component == "VTODO" && prev.invitationSender == ""
	if err := guard.checkDelta(ctx, c, tx, -prev.countedBytes, exactDelta); err != nil {
		return err
	}
	if ownTx {
		return tx.Commit()
	}
	return nil
}

func (c *calendarStore) ChangesSince(ctx context.Context, calendarID string, seq int64) ([]CalendarChange, error) {
	var minSeq int64
	if err := c.store.db.QueryRowContext(ctx, c.q(`SELECT min_sync_seq FROM calendars WHERE id = ?`), calendarID).Scan(&minSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if seq < minSeq {
		return nil, ErrSyncTokenExpired
	}
	rows, err := c.store.db.QueryContext(ctx, c.q(`SELECT seq, name, deleted FROM calendar_changes
WHERE calendar_id = ? AND seq > ? ORDER BY seq`), calendarID, seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CalendarChange
	for rows.Next() {
		var ch CalendarChange
		var deleted int
		if err := rows.Scan(&ch.Seq, &ch.Name, &deleted); err != nil {
			return nil, err
		}
		ch.Deleted = deleted == 1
		out = append(out, ch)
	}
	return out, rows.Err()
}

func (c *calendarStore) PruneChanges(ctx context.Context, before time.Time) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.store.allowLong(ctx, tx, 10*time.Minute); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, c.q(`UPDATE calendars SET min_sync_seq = (
SELECT MAX(seq) FROM calendar_changes WHERE calendar_changes.calendar_id = calendars.id AND changed_at < ?)
WHERE EXISTS (SELECT 1 FROM calendar_changes WHERE calendar_changes.calendar_id = calendars.id AND changed_at < ?)`),
		before.UTC(), before.UTC())
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.q(`DELETE FROM calendar_changes WHERE changed_at < ?`), before.UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *calendarStore) SyncEpoch(ctx context.Context) (string, error) {
	var v string
	err := c.store.db.QueryRowContext(ctx, c.q(`SELECT value FROM calendar_meta WHERE key = 'sync_epoch'`)).Scan(&v)
	return v, err
}
