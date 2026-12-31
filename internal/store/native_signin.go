package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Busnes-app/kycalendar/internal/crypto"
)

// Native Android sign-in (Calendar Android design C-1, the Wave 3 Chat pattern).

// maxNativeFlows caps pending flows across the cell. Tests lower it with SetMaxNativeFlowsForTest.
var maxNativeFlows = 10000

// SetMaxNativeFlowsForTest sets the cap and returns a function restoring it.
func SetMaxNativeFlowsForTest(n int) (restore func()) {
	old := maxNativeFlows
	maxNativeFlows = n
	return func() { maxNativeFlows = old }
}

// ErrNativeFlowQuota refuses a native flow over a pending-flow limit.
var ErrNativeFlowQuota = errors.New("native sign-in quota exceeded")

const (
	// NativeFlowTTL covers KyIdentity's 5-minute login, its 10-minute keyring handoff, the
	// 60 s code and binding and a margin.
	NativeFlowTTL = 18 * time.Minute
	// NativeSessionTTL and NativeSessionIdleTTL are a native session's hard and idle caps.
	NativeSessionTTL     = 30 * 24 * time.Hour
	NativeSessionIdleTTL = 14 * 24 * time.Hour
	// NativeTombstoneTTL keeps a native session's tombstone past its hard cap, so the app can
	// tell a revoked session from an expired one.
	NativeTombstoneTTL = 100 * 24 * time.Hour

	// NativeFlowMinEvictAge protects a flow from eviction while its sign-in is likely live.
	NativeFlowMinEvictAge = 60 * time.Second
	nativeFlowColumns     = "state_hash, nonce, code_challenge, keyring_pk_hash, fresh, created_ms, expires_ms"
)

// NativeFlow is one pending native authorization. StateHash is SHA-256 of the state the app
// holds; KeyringPKHash is SHA-256 of its ephemeral keyring public key. Nothing about the
// caller's address is stored: per-address quotas live in each replica's memory (hosted IP
// privacy), so this table enforces only the cell-wide cap.
type NativeFlow struct {
	StateHash, Nonce, CodeChallenge, KeyringPKHash string
	// Fresh flows asked KyIdentity for prompt=login, max_age=0 and MFA.
	Fresh                bool
	CreatedAt, ExpiresAt time.Time
}

// CreateNativeFlow stores f. At the cell-wide cap, and only then, it asks prefer for candidates
// (the caller's over-represented flows, most crowded first) and evicts the first that still exists and is at least
// NativeFlowMinEvictAge old, and returns its hash. With none to evict, a caller still within its
// fair share (underFair) is admitted above the cap, up to twice it; anyone else is refused with
// ErrNativeFlowQuota. A flow no caller names is never evicted, so a flood can't push out a
// sign-in waiting on MFA.
func (s *sessionStore) CreateNativeFlow(ctx context.Context, f *NativeFlow, now time.Time, prefer func() []string, underFair bool) (evicted string, err error) {
	tx, err := s.store.beginTx(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	// One admission at a time across the cell, so concurrent starts can't both take the last
	// place or both pick one victim. SQLite already serializes writers.
	if s.store.driver == "postgres" {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(3, hashtext(current_schema() || ':native-signin-flows'))`); err != nil {
			return "", err
		}
	}
	nowMs := now.UTC().UnixMilli()
	if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM native_signin_flows WHERE expires_ms <= ?`), nowMs); err != nil {
		return "", err
	}
	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM native_signin_flows`).Scan(&total); err != nil {
		return "", err
	}
	if total >= maxNativeFlows {
		oldEnough := now.Add(-NativeFlowMinEvictAge).UTC().UnixMilli()
		var candidates []string
		if prefer != nil {
			candidates = prefer()
		}
		for _, hash := range candidates {
			res, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM native_signin_flows WHERE state_hash = ? AND created_ms <= ?`), hash, oldEnough)
			if err != nil {
				return "", err
			}
			if n, err := res.RowsAffected(); err != nil {
				return "", err
			} else if n == 1 {
				evicted = hash
				break
			}
		}
		if evicted == "" && (!underFair || total >= 2*maxNativeFlows) {
			return "", ErrNativeFlowQuota
		}
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO native_signin_flows (`+nativeFlowColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?)`),
		f.StateHash, f.Nonce, f.CodeChallenge, f.KeyringPKHash, f.Fresh, f.CreatedAt.UTC().UnixMilli(), f.ExpiresAt.UTC().UnixMilli()); err != nil {
		return "", err
	}
	return evicted, tx.Commit()
}

// ConsumeNativeFlow deletes and returns the live flow for stateHash: it is single-use.
func (s *sessionStore) ConsumeNativeFlow(ctx context.Context, stateHash string, now time.Time) (*NativeFlow, error) {
	var f NativeFlow
	var created, expires int64
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`DELETE FROM native_signin_flows WHERE state_hash = ? AND expires_ms > ?
RETURNING `+nativeFlowColumns), stateHash, now.UTC().UnixMilli()).Scan(
		&f.StateHash, &f.Nonce, &f.CodeChallenge, &f.KeyringPKHash, &f.Fresh, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	f.CreatedAt, f.ExpiresAt = time.UnixMilli(created).UTC(), time.UnixMilli(expires).UTC()
	return &f, nil
}

// NativeSessionEnd says why a native token no longer finds a session.
type NativeSessionEnd int

const (
	// NativeSessionUnknown: no tombstone; the token never named a native session, or its
	// tombstone aged out.
	NativeSessionUnknown NativeSessionEnd = iota
	// NativeSessionRevoked: the session was deleted while still live (sign-out, back-channel
	// logout for a reason, a changed role, a restore, another sign-in provider). The app keeps its copy.
	NativeSessionRevoked
	// NativeSessionExpired: the session reached its idle or hard cap.
	NativeSessionExpired
	// NativeAccountEnded: however the session ended, its account is disabled or removed now, or its
	// organisation is gone for good: KyIdentity reported it deleted and its purge has begun. This and
	// NativeSignedOutByHand may make an app erase its copy, nothing else.
	NativeAccountEnded
	// NativeSignedOutByHand: the person or an administrator ended this login on purpose (EndByHand) or
	// removed the phone, before the session ended or after. So a lost phone is told.
	NativeSignedOutByHand
	// NativeEndUnknown: the account is disabled, but its organisation's state is OrgUnknown, so what
	// this server holds about it may be old; or KyIdentity reported the organisation deleted and its
	// purge has not begun. The caller answers unavailable, so the app keeps its token and asks again.
	NativeEndUnknown
)

// NativeSessionEnded reads the tombstone the delete trigger left for tokenHash. NativeAccountEnded
// goes by the organisation's purge, however old the last poll is, and by the account's state now: gone or
// inactive. It is NativeEndUnknown for an inactive one whose org's state is unknown, and while the purge of
// an org KyIdentity deleted has yet to begin: an app told now that its session ended would never ask again.
// Else a sign-in ended by hand is NativeSignedOutByHand, however its session ended first. Else the session
// was revoked, unless an expiry path deleted it, and it stays so after the old deadline passes.
func (s *sessionStore) NativeSessionEnded(ctx context.Context, tokenHash string, now time.Time) (NativeSessionEnd, error) {
	var revoked, orgErased, byHand bool
	var user string
	var status sql.NullString
	var org sql.NullInt64
	var erase int
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT t.revoked, t.user_id, u.status, CASE WHEN u.id IS NOT NULL THEN `+s.store.orgState("u.org_id")+` END,
 t.org_erased, COALESCE((SELECT g.erase_phones FROM orgs g WHERE g.id = t.org_id), 0),
 t.by_hand OR EXISTS (SELECT 1 FROM revoked_devices d WHERE d.user_id = t.user_id AND d.device_id = t.device_id)
FROM native_session_tombstones t LEFT JOIN users u ON u.id = t.user_id WHERE t.token_hash = ?`), tokenHash).Scan(&revoked, &user, &status, &org, &orgErased, &erase, &byHand)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return NativeSessionUnknown, nil
	case err != nil:
		return NativeSessionUnknown, err
	case orgErased, erase == erasePhonesNow, user != "" && !status.Valid:
		return NativeAccountEnded, nil
	case byHand && status.String != "inactive": // an ended account is told as such, once that is certain
		return NativeSignedOutByHand, nil
	case erase == erasePhonesOncePurging && status.String != "inactive", status.String == "inactive" && OrgState(org.Int64) == OrgUnknown:
		return NativeEndUnknown, nil
	case status.String == "inactive":
		return NativeAccountEnded, nil
	case !revoked:
		return NativeSessionExpired, nil
	}
	return NativeSessionRevoked, nil
}

// keepRemovedPhone goes first in the SET of every statement that clears a tombstone's user_id or device_id
// but keeps its answer: that somebody removed the phone, and when, is known only through both. So the answer
// stays for NativeTombstoneTTL from the removal at least. The purge sets the time itself (removedByHand).
const (
	removedByHand    = `by_hand = by_hand OR EXISTS (SELECT 1 FROM revoked_devices d WHERE d.user_id = native_session_tombstones.user_id AND d.device_id = native_session_tombstones.device_id), `
	keepRemovedPhone = removedByHand + `hard_expires_at = COALESCE((SELECT d.revoked_at FROM revoked_devices d WHERE d.user_id = native_session_tombstones.user_id AND d.device_id = native_session_tombstones.device_id
 AND d.revoked_at > native_session_tombstones.hard_expires_at), hard_expires_at), `
)

// forgetAccounts takes the IDs of the deleted accounts that match who off the tombstones of their sign-ins and
// leaves "-", which is no account's: they still say that the account is gone, whatever else they said, and name
// nobody. They say so for NativeTombstoneTTL from the end of this day at least.
func (s *SQLStore) forgetAccounts(ctx context.Context, tx *sql.Tx, who string, arg any) error {
	dayEnd := endOfToday()
	_, err := tx.ExecContext(ctx, s.rebind(`UPDATE native_session_tombstones SET user_id = '-', sid_hash = '', device_id = '', created_at = NULL, `+keepLonger+`
WHERE user_id <> '' AND user_id `+who), dayEnd, dayEnd, arg) // <> '': the partial index
	return err
}

// endOfToday stands in for a time that would say when somebody was deleted.
func endOfToday() time.Time { return time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour) }

// keepLonger starts a tombstone's NativeTombstoneTTL again at the time given twice, and never moves it back.
const keepLonger = `hard_expires_at = CASE WHEN hard_expires_at < ? THEN ? ELSE hard_expires_at END`

// LoginEnd is what a provider's logout tells the native tokens of the login it ends.
type LoginEnd int

const (
	EndRevoked LoginEnd = iota // NativeSessionRevoked
	EndExpired                 // NativeSessionExpired
	EndByHand                  // NativeSignedOutByHand
	// EndRestored is EndExpired for a login that ended only because the provider was restored: it notes the web
	// sign-ins whose browsers keep their calendar key (SignInRestored). Any other end takes the note away.
	EndRestored
	endExport // EndExpired for export-only sign-ins, which keep no key: the notes of ordinary ones stay
)

// webSignIn is a browser's ordinary session, the only kind whose browser holds a calendar key.
const webSignIn = `NOT native AND NOT export_only`

// end ends the sessions that match where: deleted, or with EndExpired an app's and an export's put past their
// deadline. A web one always goes at once, so that no EndRestored after another end finds it. where also
// has to fit restored_sign_ins, but for endExport. EndByHand
// also counts for the sign-ins that had ended before, the tombstones that match earlier: a lost phone's may
// have expired; only org's, if it is not "". Nothing takes it back. However the login ends, those tombstones
// are kept for NativeTombstoneTTL from now at least: another logout may follow, and the phone has to ask. So is
// the tombstone to be of a sign-in that ran out before EndExpired and is not swept yet.
func (s *sessionStore) end(ctx context.Context, how LoginEnd, org OrgID, where string, args []any, earlier string, earlierArgs ...any) error {
	tx, err := s.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC()
	keep := `UPDATE native_session_tombstones SET ` + keepLonger
	if how == EndRestored {
		if err := s.noteRestored(ctx, tx, where, args, now); err != nil {
			return err
		}
	}
	switch how {
	case EndExpired, EndRestored, endExport:
		if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM sessions WHERE `+where+` AND `+webSignIn), args...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.store.rebind(`UPDATE sessions SET expires_at = ?, `+keepLonger+` WHERE `+where), append([]any{now.Add(-time.Hour), now, now}, args...)...); err != nil {
			return err
		}
	case EndByHand:
		keep += `, by_hand = TRUE`
		rows, err := tx.QueryContext(ctx, s.store.rebind(`DELETE FROM sessions WHERE `+where+` RETURNING token_hash`), args...)
		if err != nil {
			return err
		}
		tokens, err := scanStrings(rows)
		if err != nil {
			return err
		}
		for _, t := range tokens { // also a session from before sid_hash
			if _, err := tx.ExecContext(ctx, s.store.rebind(keep+` WHERE token_hash = ?`), now, now, t); err != nil {
				return err
			}
		}
	default:
		if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM sessions WHERE `+where), args...); err != nil {
			return err
		}
	}
	if how != EndRestored && how != endExport {
		if err := s.store.forgetRestored(ctx, tx, where, args); err != nil {
			return err
		}
	}
	endedArgs := append(append([]any{now, now}, earlierArgs...), string(org), string(org))
	if _, err := tx.ExecContext(ctx, s.store.rebind(keep+` WHERE `+earlier+` AND (? = '' OR org_id = ?)`), endedArgs...); err != nil {
		return err
	}
	return tx.Commit()
}

// noteRestored notes the web sign-ins that match where, before they end, until their last deadline. One that is
// only idle counts too: nobody could use it while this server was stopped for the restore, and the clean-up keeps
// it for this (CleanExpiredSessions). Without a last deadline its idle one is the last. PostgreSQL locks the sessions first: a stricter
// end beside this one either deleted them before, or waits and then finds the notes (forgetRestored).
func (s *sessionStore) noteRestored(ctx context.Context, tx *sql.Tx, where string, args []any, now time.Time) error {
	q := `INSERT INTO restored_sign_ins (token_hash, user_id, sso_sid, created_at, expires_at)
SELECT token_hash, user_id, sso_sid, created_at, COALESCE(hard_expires_at, expires_at) FROM sessions
WHERE ` + where + ` AND ` + webSignIn + ` AND COALESCE(hard_expires_at, expires_at) > ?`
	if s.store.driver == "postgres" {
		q += ` FOR UPDATE`
	}
	_, err := tx.ExecContext(ctx, s.store.rebind(q+` ON CONFLICT DO NOTHING`), append(args[:len(args):len(args)], now)...)
	return err
}

// forgetRestored takes the notes that match where away, so that those browsers lose their key. Always after
// the statement that ends the sessions, in the same transaction (noteRestored).
func (s *SQLStore) forgetRestored(ctx context.Context, tx *sql.Tx, where string, args []any) error {
	_, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM restored_sign_ins WHERE `+where), args...)
	return err
}

func (s *sessionStore) SignInRestored(ctx context.Context, tokenHash string, now time.Time) (bool, error) {
	var n int
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT COUNT(1) FROM restored_sign_ins n JOIN users u ON u.id = n.user_id JOIN orgs o ON o.id = u.org_id
WHERE n.token_hash = ? AND n.expires_at > ? AND u.status <> 'inactive' AND o.status <> 'deleted'`), tokenHash, now.UTC()).Scan(&n)
	return n > 0, err
}

// sidHash is what sess's tombstone keeps of its login's sid; "" for a session that leaves none.
func sidHash(sess *Session) string {
	if !sess.Native {
		return ""
	}
	return hashSID(sess.SSOSID)
}

func hashSID(sid string) string {
	if sid == "" {
		return ""
	}
	return crypto.SHA256Hex([]byte(sid))
}

// markExpired records that tokens' sessions ended by expiry, not revocation.
func (s *sessionStore) markExpired(ctx context.Context, ex interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, tokens []string) error {
	if len(tokens) == 0 {
		return nil
	}
	in, args := inList(tokens)
	_, err := ex.ExecContext(ctx, s.store.rebind(`UPDATE native_session_tombstones SET revoked = FALSE WHERE token_hash IN (`+in+`)`), args...)
	return err
}

// cleanUpBatch is how many rows one transaction of the clean-up jobs removes.
var cleanUpBatch = 1000

// inBatches removes the rows whose token hashes due selects, cleanUpBatch in a transaction, so that a large
// backlog neither runs into a statement's time limit nor starts again from the beginning. A row that another
// transaction holds is left for the next day: PostgreSQL reads each one again under its lock, so what a
// request has just renewed stays.
func (s *sessionStore) inBatches(ctx context.Context, due string, args []any, remove func(tx *sql.Tx, tokens []string) error) error {
	due = s.store.rebind(due + ` LIMIT ?`)
	if s.store.driver == "postgres" {
		due += ` FOR UPDATE SKIP LOCKED`
	}
	batch := func() (int, error) {
		tx, err := s.store.beginTx(ctx)
		if err != nil {
			return 0, err
		}
		defer func() { _ = tx.Rollback() }()
		rows, err := tx.QueryContext(ctx, due, append(args[:len(args):len(args)], cleanUpBatch)...)
		if err != nil {
			return 0, err
		}
		tokens, err := scanStrings(rows)
		if err != nil || len(tokens) == 0 {
			return 0, err
		}
		if err := remove(tx, tokens); err != nil {
			return 0, err
		}
		return len(tokens), tx.Commit()
	}
	for {
		if n, err := batch(); err != nil || n < cleanUpBatch {
			return err
		}
	}
}

// cleanNativeSignin drops pending flows past their time, and the tombstones a phone has had NativeTombstoneTTL
// to ask about: since the sign-in's own end, the last logout (end), the removal of the phone and the last
// change to a disabled account, and never while its deleted organisation's purge waits or runs: only its last
// step gives them an answer of their own.
func (s *sessionStore) cleanNativeSignin(ctx context.Context, now time.Time) error {
	if _, err := s.store.db.ExecContext(ctx, s.store.rebind(`DELETE FROM native_signin_flows WHERE expires_ms <= ?`), now.UnixMilli()); err != nil {
		return err
	}
	before := now.Add(-NativeTombstoneTTL)
	return s.inBatches(ctx, `SELECT token_hash FROM native_session_tombstones WHERE hard_expires_at <= ?
 AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = native_session_tombstones.user_id AND u.status = 'inactive' AND u.updated_at > ?)
 AND NOT EXISTS (SELECT 1 FROM revoked_devices d WHERE d.user_id = native_session_tombstones.user_id AND d.device_id = native_session_tombstones.device_id AND d.revoked_at > ?)
 AND NOT EXISTS (SELECT 1 FROM orgs g WHERE g.id = native_session_tombstones.org_id AND g.erase_phones <> 0)`, []any{before, before, before}, func(tx *sql.Tx, tokens []string) error {
		in, args := inList(tokens)
		_, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM native_session_tombstones WHERE token_hash IN (`+in+`)`), args...)
		return err
	})
}

func nullTime(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: t.UTC(), Valid: true}
}

func (s *sessionStore) BindNativeSessionDevice(ctx context.Context, tokenHash, deviceID string) error {
	if deviceID == "" {
		return ErrNotFound
	}
	res, err := s.store.db.ExecContext(ctx, s.store.rebind(`UPDATE sessions SET device_id = ? WHERE token_hash = ? AND native AND device_id = ''`), deviceID, tokenHash)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrNotFound
	}
	return nil
}
