package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/store/migrations"
)

// SQLStore implements Store on top of database/sql.
type SQLStore struct {
	db     *sql.DB
	driver string
	// cells are the home regions this deployment serves (ServeCells); nil checks none.
	cells []string
	// lockPath is the SQLite database file its flocks sit beside; "" on PostgreSQL.
	lockPath      string
	requireSealed atomic.Bool
	users         *userStore
	sessions      *sessionStore
	devices       *deviceStore
	groups        *groupStore
	calendars     *calendarStore
	bookings      *bookingStore
	resources     *resourceStore
	audit         *auditStore
	settings      *settingsStore
	e2ee          *e2eeStore
	wakes         map[string]chan struct{}
	// pgConfig is PostgreSQL's, for ListenWakes' and WithLock's connections outside the pool.
	pgConfig *pgx.ConnConfig
	// hostedTimeoutsDefault is true when PostgreSQL connections already inherit lock_timeout='2s'
	// and statement_timeout='10s' from the DSN or role defaults, avoiding a per-tx set_config RTT.
	hostedTimeoutsDefault bool
	// limitSessions, once set, gives every connection of the pool the limits of limitSession.
	limitSessions *atomic.Bool
	// restore, if set, refuses a database that was restored and not fenced (restore_mark.go).
	restore   *restoreGuard
	keyLimits keyLimits
}

// newSQLStore creates and initializes a SQLStore, running migrations automatically.
func newSQLStore(ctx context.Context, db *sql.DB, driver, lockPath string) (*SQLStore, error) {
	driver = strings.ToLower(driver)
	if driver == "postgresql" {
		driver = "postgres"
	}

	if err := migrations.Run(ctx, db, driver); err != nil {
		return nil, fmt.Errorf("migration failure on driver %s: %w", driver, err)
	}

	s := &SQLStore{
		db:       db,
		driver:   driver,
		lockPath: lockPath,
		wakes:    newWakes(),

		keyLimits: hostedKeyLimits,
	}
	if err := s.ensureOrgs(ctx); err != nil {
		return nil, fmt.Errorf("org setup: %w", err)
	}

	s.users = &userStore{store: s}
	s.sessions = &sessionStore{store: s}
	s.devices = &deviceStore{store: s}
	s.groups = &groupStore{store: s}
	s.calendars = &calendarStore{store: s}
	s.bookings = &bookingStore{c: s.calendars}
	s.resources = &resourceStore{store: s}
	s.audit = &auditStore{store: s}
	s.settings = &settingsStore{store: s}
	s.e2ee = &e2eeStore{store: s}

	return s, nil
}

func (s *SQLStore) Users() UserStore         { return s.users }
func (s *SQLStore) Sessions() SessionStore   { return s.sessions }
func (s *SQLStore) Devices() DeviceStore     { return s.devices }
func (s *SQLStore) Groups() GroupStore       { return s.groups }
func (s *SQLStore) Calendars() CalendarStore { return s.calendars }
func (s *SQLStore) Bookings() BookingStore   { return s.bookings }
func (s *SQLStore) Resources() ResourceStore { return s.resources }
func (s *SQLStore) Audit() AuditStore        { return s.audit }
func (s *SQLStore) Settings() SettingsStore  { return s.settings }
func (s *SQLStore) E2EE() E2EEStore          { return s.e2ee }
func (s *SQLStore) RequireSealed(on bool)    { s.requireSealed.Store(on) }

func (s *SQLStore) Driver() string                 { return s.driver }
func (s *SQLStore) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }
func (s *SQLStore) Close() error                   { return s.db.Close() }

func (s *SQLStore) ResetAfterRestore(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.resetAfterRestore(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLStore) resetAfterRestore(ctx context.Context, tx *sql.Tx) error {
	for _, table := range grantTables {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			return err
		}
	}
	// Account states are as old as the backup too: no app may be told by them that its account ended.
	// What only counts together with the account goes too, but a phone removed before the backup is still told so. The org stays: if KyIdentity reports it deleted, its
	// purge still tells these phones. So does the login's hash: somebody may yet end that login on purpose.
	if _, err := tx.ExecContext(ctx, "UPDATE native_session_tombstones SET "+keepRemovedPhone+"user_id = '', device_id = '', created_at = NULL WHERE user_id <> '' OR device_id <> '' OR created_at IS NOT NULL"); err != nil {
		return err
	}
	for _, q := range []string{
		// Sign-ins of an app that were under way.
		"DELETE FROM native_signin_flows",
		// Messages queued before the backup describe an older calendar: never send them. Finished ones stay:
		// they are how a message is known that was sent already.
		"DELETE FROM scheduling_outbox WHERE status = 'pending'",
		// KyMessages may have a newer state of an open meeting than the backup: it hears of it again with the
		// next change here. A room that was to be closed still is.
		"UPDATE video_meetings SET done_rev = rev, refresh_at = NULL WHERE state = 'open' AND (rev > done_rev OR refresh_at IS NOT NULL)",
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	// The restored database starts a new set of replicas, whose configuration is recorded
	// afresh, and with no rate windows. Spent CAPTCHA salts and KyPost event IDs only ever
	// refuse, so the unexpired ones stay; expired ones go.
	nowMs := time.Now().UnixMilli()
	for _, q := range []string{
		"DELETE FROM server_settings WHERE key = 'replica_config_fingerprint'",
		// As old as the backup, like the account states: who was enabled since would stay out.
		"DELETE FROM sso_ended_subjects WHERE state <> " + strconv.Itoa(subjectFinal),
		"DELETE FROM security_windows",
		"DELETE FROM spent_challenges WHERE expires_at < " + strconv.FormatInt(nowMs, 10),
		"DELETE FROM kypost_replay WHERE expires_at < " + strconv.FormatInt(nowMs, 10),
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	// A restored server does not deposit on its own: a drill copy still holding the pairing would
	// otherwise put its old state at KyRecovery as the newest capsule. The admin turns the schedule
	// back on once this server is the one in service. The key is recoveryclient's schedule setting.
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO server_settings (key, value, updated_at) VALUES ('backup_interval_sec', '0', ?)
ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`), time.Now().UTC()); err != nil {
		return err
	}
	// A capsule's org states are as old as the capsule (tenancy spec, Lifecycle, Restore): every
	// customer org but a tombstone is stale, refused everywhere, until a poll from revision 0
	// answers for it and reaches its end (seen_at). Absent the mode row the install is multi-tenant (Tenancy).
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE orgs SET status = 'stale', revision = 0, seen_at = 0,
pool_ceiling = NULL, pool_expires_at = 0, pool_inflight = FALSE, pool_since = 0
WHERE status <> 'deleted' AND id <> ? AND id <> COALESCE((SELECT value FROM server_settings WHERE key = ?), '')
AND COALESCE((SELECT value FROM server_settings WHERE key = ?), '') <> 'single'`), DefaultOrg, StaffOrgSetting, TenancySetting); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM server_settings WHERE key IN (?, ?)`), OrgsCursorSetting, orgsSyncedSetting); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO server_settings (key, value, updated_at)
SELECT ?, '1', ? WHERE COALESCE((SELECT value FROM server_settings WHERE key = ?), '') <> 'single'
ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`), ErasedPendingSetting, time.Now().UTC(), TenancySetting); err != nil {
		return err
	}
	epoch := crypto.RandomHex(8)
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE calendar_meta SET value = ? WHERE key = 'sync_epoch'`), epoch)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("sync epoch: %d rows updated, want 1", n)
	}
	return s.insertAudit(ctx, tx, AuditRecord{UserID: "system", Action: "system.restore_reset", Resource: "store", Details: "sessions, MFA challenges, device pairings, app passwords revoked; queued scheduling messages and meeting updates dropped; replica record and rate windows cleared; scheduled backups off; customer orgs stale; sync_epoch=" + epoch})
}

// rebind converts '?' placeholders to '$1, $2, ...' for Postgres
func (s *SQLStore) rebind(query string) string {
	if s.driver != "postgres" {
		return query
	}

	var b strings.Builder
	b.Grow(len(query) + 16)
	paramIdx := 1

	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(paramIdx))
			paramIdx++
		} else {
			b.WriteByte(query[i])
		}
	}
	return b.String()
}

// beginTx begins a transaction. Postgres pins READ COMMITTED so each statement after an advisory
// lock sees writes committed before it; a server default of REPEATABLE READ would freeze the
// snapshot first. SQLite takes the default.
func (s *SQLStore) beginTx(ctx context.Context) (*sql.Tx, error) {
	if exportOnly(ctx) {
		return nil, errExportOnlyWrite
	}
	if s.driver != "postgres" {
		return s.db.BeginTx(ctx, nil)
	}
	return s.beginTxOpts(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

// allowLong lets tx, a background job's, run longer than limitSession allows: each statement up to d
// (0 is no end) and no end between them. Lock waits stay bounded.
func (s *SQLStore) allowLong(ctx context.Context, tx *sql.Tx, d time.Duration) error {
	if s.limitSessions == nil || !s.limitSessions.Load() {
		return nil
	}
	_, err := tx.ExecContext(ctx, `SELECT set_config('statement_timeout', $1, true), set_config('idle_in_transaction_session_timeout', '0', true)`,
		strconv.FormatInt(d.Milliseconds(), 10))
	return err
}

// beginTxOpts is beginTx with the caller's options. Every transaction of a request begins here: on a
// hosted server it waits at most 2 s for a lock and 10 s for a statement. TestTransactionsHaveLimits
// lists the few that begin elsewhere, which have the connection's limits (limitSession).
func (s *SQLStore) beginTxOpts(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil || len(s.cells) == 0 || s.hostedTimeoutsDefault {
		return tx, err
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('lock_timeout', '2s', true), set_config('statement_timeout', '10s', true)`); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("set hosted transaction timeouts: %w", err)
	}
	return tx, nil
}

// lockKey holds a Postgres exclusive advisory lock on key until tx ends. SQLite needs nothing:
// its single connection already serializes transactions.
func (s *SQLStore) lockKey(ctx context.Context, tx *sql.Tx, key string) error {
	if s.driver != "postgres" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key)
	return err
}

// lockKeys is lockKey for each of keys, taken in the order given, in one statement.
func (s *SQLStore) lockKeys(ctx context.Context, tx *sql.Tx, keys []string) error {
	if s.driver != "postgres" || len(keys) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(k, 0)) FROM unnest($1::text[]) WITH ORDINALITY AS t(k, n) ORDER BY n`, keys)
	return err
}

// lockKeyShared holds a Postgres shared advisory lock on key until tx ends. Unlimited-org
// writes and strictly non-growing writes (such as unplanned deletes or non-growing updates
// without sponsorship/scheduling) share it concurrently while exclusive org operations (storage
// reports, org purge, bookings, quota-enforced growth, sponsorship transfers) wait for them and
// exclude new ones.
func (s *SQLStore) lockKeyShared(ctx context.Context, tx *sql.Tx, key string) error {
	if s.driver != "postgres" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))`, key)
	return err
}

// errNeedExclusiveOrgLock signals that a write that started under a shared org lock must roll
// back and retry from the beginning under an exclusive org lock (avoiding in-tx lock upgrades
// that could deadlock).
var errNeedExclusiveOrgLock = errors.New("store: retry under exclusive org lock")

// tryLockKey is lockKey without waiting: false if another transaction holds key.
func (s *SQLStore) tryLockKey(ctx context.Context, tx *sql.Tx, key string) bool {
	if s.driver != "postgres" {
		return true
	}
	var ok bool
	return tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, key).Scan(&ok) == nil && ok
}

// totalLock is the install-wide write lock. It is the default org's write lock, so a
// single-tenant install serialises exactly as before, and a write checking the install-wide byte
// cap (OwnerLimits.MaxTotalBytes) takes it before any other org's.
const totalLock = "calendar-total"

// orgLockKey is the advisory key every quota-checked write in org takes first: object writes,
// bookings, feed replacement, purge batches and storage-pool transitions. Orgs never wait on
// each other's writes (C1).
func orgLockKey(org OrgID) string {
	if org == DefaultOrg {
		return totalLock
	}
	return totalLock + ":" + string(org)
}

// lockOrgsOf takes the write lock of every org the query's single column names, in key order
// (the install-wide key sorts first), and returns how many it found. total also takes the
// install-wide key; it must be set on the first call in a transaction. Locks already held are
// taken again at no cost. One taken later in a transaction is out of order: PostgreSQL resolves a
// deadlock across orgs by failing one side (40P01), which only a cross-org invitation can meet;
// the object writes run again whole (retryDeadlock).
func (s *SQLStore) lockOrgsOf(ctx context.Context, tx *sql.Tx, total bool, query string, args ...any) (int, error) {
	if s.driver != "postgres" {
		return 1, nil
	}
	rows, err := tx.QueryContext(ctx, s.rebind(query), args...)
	if err != nil {
		return 0, err
	}
	var keys []string
	for rows.Next() {
		var org OrgID
		if err := rows.Scan(&org); err != nil {
			rows.Close()
			return 0, err
		}
		keys = append(keys, orgLockKey(org))
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	found := len(keys)
	if total {
		keys = append(keys, totalLock)
	}
	slices.Sort(keys)
	for _, k := range slices.Compact(keys) {
		if err := s.lockKey(ctx, tx, k); err != nil {
			return 0, err
		}
	}
	return found, nil
}

// deadlockAttempts bounds how often a write runs whole when PostgreSQL picks it as a deadlock
// victim (40P01). Its transaction was rolled back, so running it again is safe; a write that
// charges a user in another org takes that org's lock after its own, and two such writes in
// opposite directions can meet.
const deadlockAttempts = 3

func retryDeadlock[T any](f func() (T, error)) (T, error) {
	for i := 1; ; i++ {
		v, err := f()
		var pe *pgconn.PgError
		if i < deadlockAttempts && errors.As(err, &pe) && pe.Code == "40P01" {
			continue
		}
		return v, err
	}
}

// lockCalendarOrg takes the write lock of calendarID's org (ErrNotFound: no such calendar).
func (s *SQLStore) lockCalendarOrg(ctx context.Context, tx *sql.Tx, total bool, calendarID string) error {
	n, err := s.lockOrgsOf(ctx, tx, total, `SELECT org_id FROM calendars WHERE id = ?`, calendarID)
	if err == nil && n == 0 {
		err = ErrNotFound
	}
	return err
}

// lockGroupOrg takes the write lock of groupID's org; a group that doesn't exist names none. Whatever takes
// somebody's access away from a group needs it (markGroupMemberRemovedTx), after group-names and before any row.
func (s *SQLStore) lockGroupOrg(ctx context.Context, tx *sql.Tx, groupID string) error {
	_, err := s.lockOrgsOf(ctx, tx, false, `SELECT org_id FROM groups WHERE id = ?`, groupID)
	return err
}

// lockUserOrgs takes the write lock of each named user's org; "" and deleted users name none.
func (s *SQLStore) lockUserOrgs(ctx context.Context, tx *sql.Tx, users ...string) error {
	users = slices.DeleteFunc(slices.Clone(users), func(u string) bool { return u == "" })
	if len(users) == 0 {
		return nil
	}
	_, err := s.lockOrgsOf(ctx, tx, false, `SELECT DISTINCT org_id FROM users WHERE id IN (?`+strings.Repeat(", ?", len(users)-1)+`)`, toAny(users)...)
	return err
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// lockCalendarRow row-locks calendar id until tx ends, as bump does. SQLite needs nothing.
func (s *SQLStore) lockCalendarRow(ctx context.Context, tx *sql.Tx, id string) error {
	if s.driver != "postgres" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `SELECT 1 FROM calendars WHERE id = $1 FOR UPDATE`, id)
	return err
}

// orgTx begins a transaction holding the write lock of every org query names.
func (s *SQLStore) orgTx(ctx context.Context, total bool, query string, args ...any) (*sql.Tx, error) {
	tx, err := s.beginTx(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.lockOrgsOf(ctx, tx, total, query, args...); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// lockedTx begins a transaction already holding the advisory locks on keys, in order. Callers
// holding two take local-admins before user-names.
func (s *SQLStore) lockedTx(ctx context.Context, keys ...string) (*sql.Tx, error) {
	tx, err := s.beginTx(ctx)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		if err := s.lockKey(ctx, tx, key); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
	}
	return tx, nil
}

// ---------------------------------------------------------------------
// User Store
// ---------------------------------------------------------------------

type userStore struct {
	store  *SQLStore
	issuer string // BoundTo's; "" elsewhere
}

func (u *userStore) BoundTo(issuer string) BoundUsers {
	return &userStore{store: u.store, issuer: issuer}
}

func (u *userStore) CreateUser(ctx context.Context, user *User) error {
	return u.createUser(ctx, System, user, newAccount{})
}

func (u *userStore) CreateUserAs(ctx context.Context, actor Actor, user *User) error {
	return u.createUser(ctx, actor, user, newAccount{})
}

func (u *userStore) CreateSSOUser(ctx context.Context, user *User) error {
	if user.SSOProvider == "local" || user.SSOIssuer == "" {
		return errors.New("store: CreateSSOUser needs a bound SSO account")
	}
	return u.createUser(ctx, ssoBinding, user, newAccount{})
}

func (u *userStore) CreateDirectoryUser(ctx context.Context, user *User, at *DirectoryOrder) error {
	actor := System
	if at != nil {
		actor = ssoBinding
	}
	return u.createUser(ctx, actor, user, newAccount{directory: true, at: at})
}

// ssoBinding is the Actor of an account creation by a sign-in or a directory message: no administrator to
// recheck, but the binding must still be the stored one.
var ssoBinding = Actor{system: true, binding: true}

// checkBinding fails with ErrBindingChanged unless the stored signin_bound is binding. The
// caller holds the local-admins lock, which every sign-in save (BindSignIn) takes too.
func checkBinding(ctx context.Context, tx *sql.Tx, rebind func(string) string, binding string) error {
	var stored string
	err := tx.QueryRowContext(ctx, rebind(`SELECT value FROM server_settings WHERE key = 'signin_bound'`)).Scan(&stored)
	if errorsIs(err, sql.ErrNoRows) || err == nil && stored != binding {
		return ErrBindingChanged
	}
	return err
}

func (u *userStore) createUser(ctx context.Context, actor Actor, user *User, by newAccount) error {
	now := time.Now().UTC()
	if user.CreatedAt.IsZero() {
		user.CreatedAt = now
	}
	if user.UpdatedAt.IsZero() {
		user.UpdatedAt = now
	}
	if user.RecoveryCodesHash == "" {
		user.RecoveryCodesHash = "[]"
	}
	if user.OrgID == "" {
		user.OrgID = DefaultOrg
	}

	q := u.store.rebind(`
INSERT INTO users (
    id, username, email, display_name, password_hash, role, status,
    sso_provider, sso_subject, sso_issuer, totp_secret_enc, totp_enabled,
    recovery_codes_hash, push_device_id, must_change_password,
    created_at, updated_at, last_login_at, org_id, ended_by
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
`)
	endedBy := ""
	if user.SSOProvider == "scim" {
		endedBy = endedBySCIM(user.Status)
	}

	var lastLogin sql.NullTime
	if user.LastLoginAt != nil {
		lastLogin = sql.NullTime{Time: *user.LastLoginAt, Valid: true}
	}

	keys := []string{"user-names"}
	if !actor.system || actor.binding {
		keys = []string{"local-admins", "user-names"} // serialised with demotions and sign-in saves
	}
	tx, err := u.store.lockedTx(ctx, keys...)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if actor.binding {
		if err := checkBinding(ctx, tx, u.store.rebind, user.SSOIssuer); err != nil {
			return err
		}
	}
	if user.SSOProvider != "local" {
		var managed int
		if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM server_settings WHERE key='installer.config'").Scan(&managed); err != nil {
			return err
		}
		if managed != 0 {
			return errors.New("managed identities require installer assignment")
		}
	}

	if err := u.checkActor(ctx, tx, actor); err != nil {
		return err
	}
	subject := user.SSOProvider != "local" && user.SSOSubject != ""
	if subject { // before the name: it may be their own account's, and nobody who was removed learns who has it
		if err := u.refuseSubject(ctx, tx, user.SSOProvider, user.SSOIssuer, user.SSOSubject); err != nil {
			return err
		}
		kept, err := u.subjectEnd(ctx, tx, user.SSOIssuer, user.SSOSubject)
		if err != nil {
			return err
		}
		if _, err := by.admit(kept, user); err != nil {
			return err
		}
	}
	if err := u.refuseTwin(ctx, tx, user.ID, user.Username); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, q,
		user.ID, user.Username, user.Email, user.DisplayName, user.PasswordHash,
		user.Role, user.Status, user.SSOProvider, user.SSOSubject, user.SSOIssuer,
		user.TOTPSecretEnc, user.TOTPEnabled, user.RecoveryCodesHash,
		user.PushDeviceID, user.MustChangePassword,
		user.CreatedAt, user.UpdatedAt, lastLogin, user.OrgID, endedBy,
	); err != nil {
		if isUniqueViolation(err) {
			return ErrAlreadyExists
		}
		return err
	}
	// Again after the insert: an erasure that deletes the person's account meanwhile has committed its record
	// first. The account goes on from the order kept, so a late copy of the old end is late for it too, and
	// what was kept without an account goes: the account has the directory's word from here on.
	if subject {
		kept, err := u.subjectEnd(ctx, tx, user.SSOIssuer, user.SSOSubject)
		if err != nil {
			return err
		}
		now, err := by.admit(kept, user)
		if err != nil {
			return err
		}
		if err := u.forgetSubjectEnd(ctx, tx, user.SSOIssuer, user.SSOSubject); err != nil {
			return err
		}
		if now.revision != 0 || now.signed != 0 {
			if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET pause_revision = ?, pause_signed = ? WHERE id = ?`), now.revision, now.signed, user.ID); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// reservedUsername says that no person may be given name: it is what a deleted person's account gets
// (revokeSSOUser), or one whose own name is taken (UpdateHostedProfile). Their bare ID would not do: others can
// see it, so somebody could be given it as a username, and then the deletion could never be applied.
func reservedUsername(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	return strings.HasPrefix(name, "removed:") || strings.HasPrefix(name, "member-usr_")
}

// refuseDeleted is ErrSubjectEnded for the account of somebody the directory deleted that is still here: its
// calendars may not be gone yet, and nobody gives it back. It holds the row, so that no deletion comes between.
func (u *userStore) refuseDeleted(ctx context.Context, tx *sql.Tx, userID string) error {
	q := `SELECT username = 'removed:' || id FROM users WHERE id = ?`
	if u.store.driver == "postgres" {
		q += ` FOR UPDATE`
	}
	var deleted bool
	if err := tx.QueryRowContext(ctx, u.store.rebind(q), userID).Scan(&deleted); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if deleted {
		return ErrSubjectEnded
	}
	return nil
}

// refuseTwin is ErrAlreadyExists when an account other than id holds name in any case, or name is reserved. The
// unique index is case-sensitive; this is what keeps "ann" and "ANN" from both existing.
func (u *userStore) refuseTwin(ctx context.Context, tx *sql.Tx, id, name string) error {
	if reservedUsername(name) {
		return ErrAlreadyExists
	}
	var n int
	if err := tx.QueryRowContext(ctx, u.store.rebind("SELECT COUNT(1) FROM users WHERE LOWER(username) = LOWER(?) AND id <> ?"), name, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrAlreadyExists
	}
	return nil
}

func (u *userStore) scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var user User
	var lastLogin sql.NullTime
	var org OrgState

	err := row.Scan(
		&user.ID, &user.Username, &user.Email, &user.DisplayName, &user.PasswordHash,
		&user.Role, &user.Status, &user.SSOProvider, &user.SSOSubject, &user.SSOIssuer,
		&user.TOTPSecretEnc, &user.TOTPEnabled, &user.RecoveryCodesHash,
		&user.PushDeviceID, &user.MustChangePassword, &user.TOTPLastCounter,
		&user.CreatedAt, &user.UpdatedAt, &lastLogin, &user.OrgID, &org,
	)
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	user.setOrgState(org)
	if lastLogin.Valid {
		user.LastLoginAt = &lastLogin.Time
	}
	return &user, nil
}

func (u *userStore) GetUserByID(ctx context.Context, id string) (*User, error) {
	q := u.store.rebind(`
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, sso_issuer, totp_secret_enc, totp_enabled,
       recovery_codes_hash, push_device_id, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at, org_id, ` + u.store.orgState("users.org_id") + `
FROM users WHERE id = ?
`)
	return u.scanUser(u.store.db.QueryRowContext(ctx, q, id))
}

func (u *userStore) GetUserByUsername(ctx context.Context, username string) (*User, error) {
	q := u.store.rebind(`
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, sso_issuer, totp_secret_enc, totp_enabled,
       recovery_codes_hash, push_device_id, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at, org_id, ` + u.store.orgState("users.org_id") + `
FROM users WHERE LOWER(username) = LOWER(?)
ORDER BY CASE WHEN sso_provider = 'local' THEN 0 ELSE 1 END, CASE WHEN username = ? THEN 0 ELSE 1 END
LIMIT 1
`)
	// Uniqueness is case-sensitive, so an SSO "ADMIN" can sit beside local "admin": the local
	// account wins, then the exact spelling, or password login and init-admin hit the wrong row.
	return u.scanUser(u.store.db.QueryRowContext(ctx, q, username, username))
}

func (u *userStore) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	q := u.store.rebind(`
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, sso_issuer, totp_secret_enc, totp_enabled,
       recovery_codes_hash, push_device_id, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at, org_id, ` + u.store.orgState("users.org_id") + `
FROM users WHERE LOWER(email) = LOWER(?)
`)
	return u.scanUser(u.store.db.QueryRowContext(ctx, q, email))
}

func (u *userStore) GetUserBySSO(ctx context.Context, provider, subject string) (*User, error) {
	q := u.store.rebind(`
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, sso_issuer, totp_secret_enc, totp_enabled,
       recovery_codes_hash, push_device_id, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at, org_id, ` + u.store.orgState("users.org_id") + `
FROM users WHERE sso_provider = ? AND sso_subject = ?
`)
	return u.scanUser(u.store.db.QueryRowContext(ctx, q, provider, subject))
}

func (u *userStore) UpdateUser(ctx context.Context, user *User) error {
	user.UpdatedAt = time.Now().UTC()
	var lastLogin sql.NullTime
	if user.LastLoginAt != nil {
		lastLogin = sql.NullTime{Time: *user.LastLoginAt, Valid: true}
	}

	q := u.store.rebind(`
UPDATE users SET
    username = ?, email = ?, display_name = ?, password_hash = ?,
    role = ?, status = ?, sso_provider = ?, sso_subject = ?,
    totp_secret_enc = ?, totp_enabled = ?, recovery_codes_hash = ?,
    push_device_id = ?, must_change_password = ?, updated_at = ?,
    last_login_at = ?
WHERE id = ? AND NOT EXISTS (SELECT 1 FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = users.id)
`)

	res, err := u.store.db.ExecContext(ctx, q,
		user.Username, user.Email, user.DisplayName, user.PasswordHash,
		user.Role, user.Status, user.SSOProvider, user.SSOSubject,
		user.TOTPSecretEnc, user.TOTPEnabled, user.RecoveryCodesHash,
		user.PushDeviceID, user.MustChangePassword, user.UpdatedAt,
		lastLogin, user.ID,
	)
	if err != nil {
		return err
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteUser keeps shared personal calendars in multi-tenant mode (tenancy spec D16),
// transferring them before deleting the remaining private calendars.
func (u *userStore) DeleteUser(ctx context.Context, id string) error {
	return u.deleteUser(ctx, id, "1 = 1")
}

func (u *userStore) DeleteSCIMUser(ctx context.Context, scope SCIMScope, id string) error {
	clause, args := scope.where()
	return u.deleteUser(ctx, id, clause, args...)
}

// deleteUser deletes the user id if it matches the users clause.
func (u *userStore) deleteUser(ctx context.Context, id, clause string, args ...any) error {
	tx, err := u.store.orgTx(ctx, false, `SELECT org_id FROM users WHERE id = ?`, id)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var org OrgID
	err = tx.QueryRowContext(ctx, u.store.rebind("DELETE FROM users WHERE id = ? AND "+clause+" AND NOT EXISTS (SELECT 1 FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = users.id) RETURNING org_id"), append([]any{id}, args...)...).Scan(&org)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := u.store.forgetAccounts(ctx, tx, `= ?`, id); err != nil {
		return err
	}
	if err := u.transferCalendars(ctx, tx, id); err != nil {
		return err
	}
	if err := u.store.calendars.closeMeetings(ctx, tx, `calendar_id IN (SELECT id FROM calendars WHERE owner_kind = 'user' AND owner_id = ?)`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, u.store.rebind("DELETE FROM calendars WHERE owner_kind = 'user' AND owner_id = ?"), id); err != nil {
		return err
	}
	if err := u.store.markStorageRefresh(ctx, tx, org); err != nil {
		return err
	}
	return tx.Commit()
}

// userFilterColumns maps each filterable field to its column; only these names reach SQL.
var userFilterColumns = map[UserField]string{
	UserFieldUsername:    "username",
	UserFieldEmail:       "email",
	UserFieldDisplayName: "display_name",
}

// likeEscaper escapes LIKE wildcards, so a search for "a_b" matches only that text.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func (u *userStore) ListUsers(ctx context.Context, offset, limit int, filter UserFilter) ([]*User, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	where, args := "WHERE 1 = 1", []any{}
	if col, ok := userFilterColumns[filter.Field]; ok {
		where, args = where+" AND LOWER("+col+") = LOWER(?)", []any{filter.Value}
	} else if filter.Field == UserFieldSearch {
		p := "%" + likeEscaper.Replace(filter.Value) + "%"
		where += ` AND (LOWER(username) LIKE LOWER(?) ESCAPE '\' OR LOWER(email) LIKE LOWER(?) ESCAPE '\' OR LOWER(display_name) LIKE LOWER(?) ESCAPE '\')`
		args = []any{p, p, p}
	}
	if filter.Field == UserFieldSSOSubject {
		where, args = where+" AND sso_subject = ?", []any{filter.Value}
	}
	if filter.SCIM != nil {
		clause, sargs := filter.SCIM.where()
		where, args = where+" AND "+clause, append(args, sargs...)
	}
	if filter.Org != "" {
		where, args = where+" AND org_id = ?", append(args, filter.Org)
	}

	var total int
	if err := u.store.db.QueryRowContext(ctx, u.store.rebind("SELECT COUNT(1) FROM users "+where), args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	listQuery := `
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, sso_issuer, totp_secret_enc, totp_enabled,
       recovery_codes_hash, push_device_id, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at, org_id, ` + u.store.orgState("users.org_id") + `
FROM users
` + where + `
ORDER BY created_at DESC LIMIT ? OFFSET ?`
	rows, err := u.store.db.QueryContext(ctx, u.store.rebind(listQuery), append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var users []*User
	for rows.Next() {
		user, err := u.scanUser(rows)
		if err != nil {
			return nil, 0, err
		}
		users = append(users, user)
	}

	return users, total, rows.Err()
}

func (u *userStore) SCIMUserIDs(ctx context.Context, scope SCIMScope, ids []string) ([]string, error) {
	return u.store.scimUserIDs(ctx, u.store.db, scope, ids)
}

// queryer is a database or a transaction.
type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// scimUserIDs is SCIMUserIDs through q.
func (s *SQLStore) scimUserIDs(ctx context.Context, q queryer, scope SCIMScope, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	in, args := inList(ids)
	clause, sargs := scope.where()
	rows, err := q.QueryContext(ctx, s.rebind("SELECT id FROM users WHERE "+clause+" AND id IN ("+in+")"), append(sargs, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (u *userStore) CountUsers(ctx context.Context) (int, error) {
	var count int
	err := u.store.db.QueryRowContext(ctx, "SELECT COUNT(1) FROM users").Scan(&count)
	return count, err
}

// ---------------------------------------------------------------------
// Session Store
// ---------------------------------------------------------------------

type sessionStore struct {
	store *SQLStore
}

// withPassword serializes credential-derived grants with password replacement.
// Updating the same user row takes a write lock on both supported databases.
func (s *SQLStore) withPassword(ctx context.Context, userID, expectedHash string, apply func(*sql.Tx) error) error {
	return s.withLockedUser(ctx, "id = ? AND password_hash = ? AND status = 'active'", []any{userID, expectedHash}, apply)
}

// withCredentials is withPassword for the credentials c a sign-in checked.
func (s *SQLStore) withCredentials(ctx context.Context, userID string, c Credentials, apply func(*sql.Tx) error) error {
	if c.Binding == "" {
		return s.withPassword(ctx, userID, c.PasswordHash, apply)
	}
	// An SSO session across a save on another server: the binding is rechecked under the lock
	// the save holds, then the row, which must still carry it.
	tx, err := s.lockedTx(ctx, "local-admins")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkBinding(ctx, tx, s.rebind, c.Binding); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE users SET id = id WHERE id = ? AND password_hash = ? AND status = 'active' AND sso_issuer = ?`), userID, c.PasswordHash, c.Binding)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrNotFound
	}
	if err := apply(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// withLockedUser runs apply in a transaction that first write-locks the one user row where
// matches, or returns ErrNotFound.
func (s *SQLStore) withLockedUser(ctx context.Context, where string, args []any, apply func(*sql.Tx) error) error {
	tx, err := s.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, s.rebind("UPDATE users SET id = id WHERE "+where), args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrNotFound
	}
	if err := apply(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateSession also records the sign-in, now, as the user's last_login_at (CreatedAt can be
// older: an SSO session is dated from when the provider last checked the credentials). A session of an SSO login
// whose sid, or whose subject's earlier logins, are fenced is deleted again: ErrSSOSessionEnded. If the fences can't be read and that delete fails too, the
// row stays until it expires, but the caller answers the error and the token never leaves the server.
func (s *sessionStore) CreateSession(ctx context.Context, sess *Session, expected Credentials) error {
	hardExpires := sess.HardExpiresAt.UTC()
	if sess.HardExpiresAt.IsZero() {
		hardExpires = sess.ExpiresAt.UTC()
	}
	expiresAt := sess.ExpiresAt.UTC()
	if expiresAt.After(hardExpires) {
		expiresAt = hardExpires
	}
	sess.ExpiresAt = expiresAt
	sess.HardExpiresAt = hardExpires
	err := s.store.withCredentials(ctx, sess.UserID, expected, func(tx *sql.Tx) error {
		if err := s.refuseRemoved(ctx, tx, sess); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO sessions (token_hash, user_id, user_agent, ip_address, created_at, expires_at, hard_expires_at, sso_sid, sid_hash, unproven, export_only, native, mfa_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`), sess.TokenHash, sess.UserID, "", "", sess.CreatedAt, sess.ExpiresAt, sess.HardExpiresAt, sess.SSOSID, sidHash(sess), sess.Unproven, sess.ExportOnly, sess.Native, nullTime(sess.MFAAt)); err != nil {
			return err
		}
		if sess.Handoff != nil {
			if err := s.insertCalendarHandoff(ctx, tx, sess.TokenHash, sess.Handoff); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, s.store.rebind(`UPDATE users SET last_login_at = ? WHERE id = ?`), time.Now().UTC(), sess.UserID)
		return err
	})
	if err != nil {
		return err
	}
	// The fences are read only after the session committed: EndSSOSession and EndSSOSubject
	// commit their fence before they delete, so under read committed one of the two always sees
	// the other.
	now := time.Now().UTC()
	exports := "" // the prefix of the fences that only an export-only sign-in minds
	if sess.ExportOnly {
		exports = exportFence
	}
	var fenced int
	if err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT
 (SELECT COUNT(1) FROM sso_logouts WHERE ? <> '' AND sid IN (?, ?) AND expires_at > ?) +
 (SELECT COUNT(1) FROM sso_subject_logouts f JOIN users u ON f.issuer IN (u.sso_issuer, CAST(? AS TEXT) || u.sso_issuer) AND u.sso_subject = f.subject
  WHERE u.id = ? AND u.sso_provider <> 'local' AND f.cutoff > ? AND f.expires_at > ?)`), sess.SSOSID, sess.SSOSID, exports+sess.SSOSID, now, exports, sess.UserID, sess.CreatedAt.UTC(), now).Scan(&fenced); err != nil || fenced > 0 {
		_ = s.DeleteSession(ctx, sess.TokenHash)
		if err != nil {
			return err
		}
		return ErrSSOSessionEnded
	}
	return nil
}

// removalFence before an issuer makes a fence that a final removal by the directory leaves (fenceRemoved).
// Its cutoff is compared with when the ID token was issued, not with when the credentials were given: a
// silent sign-in after access was given back is new, however old the provider's session.
const removalFence = "removed "

// removalFenceTTL outlasts every sign-in that was under way: the login cookies live five minutes.
const removalFenceTTL = 24 * time.Hour

// refuseRemoved is ErrSSOSessionEnded for a sign-in whose ID token was issued before the directory removed
// the person, whatever made the account active since. The caller holds the account's row, which a removal
// writes before its fence, so in either order one of the two sees the other.
func (s *sessionStore) refuseRemoved(ctx context.Context, tx *sql.Tx, sess *Session) error {
	var fenced int
	if err := tx.QueryRowContext(ctx, s.store.rebind(`SELECT COUNT(1) FROM sso_subject_logouts f JOIN users u ON f.issuer = CAST(? AS TEXT) || u.sso_issuer AND f.subject = u.sso_subject
 WHERE u.id = ? AND u.sso_provider <> 'local' AND f.cutoff > ? AND f.expires_at > ?`), removalFence, sess.UserID, sess.TokenIssuedAt.UTC(), time.Now().UTC()).Scan(&fenced); err != nil {
		return err
	}
	if fenced > 0 {
		return ErrSSOSessionEnded
	}
	return nil
}

// fenceRemoved keeps, in the removal's own transaction, that sign-ins with a token of issuer's subject from
// no later than at was signed make no session (refuseRemoved). Both times are the provider's, so this
// server's clock plays no part. A token names its second only, so one of the same second is refused too.
func (u *userStore) fenceRemoved(ctx context.Context, tx *sql.Tx, issuer, subject string, at DirectoryOrder) error {
	_, err := tx.ExecContext(ctx, u.store.rebind(putSubjectFence), removalFence+issuer, subject, time.Unix(at.signed()+1, 0).UTC(), time.Now().Add(removalFenceTTL).UTC())
	return err
}

// fenceRemovedUser is fenceRemoved for an account, whose row the caller has written.
func (u *userStore) fenceRemovedUser(ctx context.Context, tx *sql.Tx, userID string, at DirectoryOrder) error {
	var issuer, subject string
	if err := tx.QueryRowContext(ctx, u.store.rebind(`SELECT sso_issuer, sso_subject FROM users WHERE id = ?`), userID).Scan(&issuer, &subject); err != nil {
		return err
	}
	return u.fenceRemoved(ctx, tx, issuer, subject, at)
}

// EndSSOSession commits the fence first, then deletes the sid's sessions (see CreateSession).
// Expired fences are pruned here.
func (s *sessionStore) EndSSOSession(ctx context.Context, sid string, org OrgID, fenceUntil time.Time, how LoginEnd) error {
	if err := s.fenceSID(ctx, sid, fenceUntil); err != nil {
		return err
	}
	return s.end(ctx, how, org, `sso_sid = ?`, []any{sid}, `sid_hash <> '' AND sid_hash = ?`, hashSID(sid))
}

func (s *sessionStore) fenceSID(ctx context.Context, sid string, until time.Time) error {
	if _, err := s.store.db.ExecContext(ctx, s.store.rebind(`DELETE FROM sso_logouts WHERE expires_at <= ?`), time.Now().UTC()); err != nil {
		return err
	}
	_, err := s.store.db.ExecContext(ctx, s.store.rebind(`INSERT INTO sso_logouts (sid, expires_at) VALUES (?, ?) ON CONFLICT (sid) DO UPDATE SET expires_at = excluded.expires_at`), sid, until.UTC())
	return err
}

func (s *sessionStore) SSOSessionUser(ctx context.Context, sid string) (string, error) {
	var id string
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT user_id FROM sessions WHERE sso_sid = ? LIMIT 1`), sid).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// EndSSOSubject commits the subject's cutoff fence first, then deletes its sessions dated before
// it (see CreateSession). The fence never moves back; expired ones are pruned here.
func (s *sessionStore) EndSSOSubject(ctx context.Context, issuer, subject string, org OrgID, cutoff, fenceUntil time.Time, how LoginEnd) error {
	if err := s.fenceSubject(ctx, issuer, subject, cutoff, fenceUntil); err != nil {
		return err
	}
	args := []any{cutoff.UTC(), issuer, subject}
	return s.end(ctx, how, org, subjectSessions, args, `user_id <> '' AND `+subjectSessions, args...) // <> '': the partial index
}

// subjectSessions are the sign-ins, dated before a cutoff, of an issuer's subject.
const subjectSessions = `created_at < ? AND user_id IN (SELECT id FROM users WHERE sso_provider <> 'local' AND sso_issuer = ? AND sso_subject = ?)`

// exportFence before a sid or an issuer makes a fence that only export-only sign-ins mind.
const exportFence = "export "

func (s *sessionStore) EndExportSignIns(ctx context.Context, sid, issuer, subject string, cutoff, fenceUntil time.Time) error {
	where, args := `sso_sid = ?`, []any{sid}
	var err error
	if sid != "" {
		err = s.fenceSID(ctx, exportFence+sid, fenceUntil)
	} else {
		where, args = subjectSessions, []any{cutoff.UTC(), issuer, subject}
		err = s.fenceSubject(ctx, exportFence+issuer, subject, cutoff, fenceUntil)
	}
	if err != nil {
		return err
	}
	return s.end(ctx, endExport, "", `export_only AND `+where, args, `1 = 0`) // no phone exports
}

func (s *sessionStore) fenceSubject(ctx context.Context, issuer, subject string, cutoff, until time.Time) error {
	if err := s.store.pruneSubjectFences(ctx); err != nil {
		return err
	}
	_, err := s.store.db.ExecContext(ctx, s.store.rebind(putSubjectFence), issuer, subject, cutoff.UTC(), until.UTC())
	return err
}

// pruneSubjectFences deletes the expired fences, on its own: inside a transaction that then writes one, two
// at once could wait for each other.
func (s *SQLStore) pruneSubjectFences(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM sso_subject_logouts WHERE expires_at <= ?`), time.Now().UTC())
	return err
}

// putSubjectFence never moves a fence back. Keyed by subject, not user, so it also fences a first login that
// is still provisioning.
const putSubjectFence = `INSERT INTO sso_subject_logouts (issuer, subject, cutoff, expires_at) VALUES (?, ?, ?, ?)
ON CONFLICT (issuer, subject) DO UPDATE SET cutoff = excluded.cutoff, expires_at = excluded.expires_at WHERE sso_subject_logouts.cutoff < excluded.cutoff`

func (u *userStore) CompletePasswordChange(ctx context.Context, userID, oldHash, newHash, ip string) error {
	return u.store.withPassword(ctx, userID, oldHash, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		result, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET password_hash = ?, must_change_password = ?, updated_at = ? WHERE id = ? AND sso_provider = 'local'`), newHash, false, now, userID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrNotFound
		}
		return u.revokePasswordGrants(ctx, tx, userID, "password changed; sessions revoked", "", now)
	})
}

// ResetAdminPassword is the operator recovery path, including disabled local accounts.
func (u *userStore) ResetAdminPassword(ctx context.Context, userID, newHash string) error {
	return u.operatorReset(ctx, System, `UPDATE users SET password_hash = ?, must_change_password = ?, status = 'active', role = 'admin', updated_at = ? WHERE id = ? AND sso_provider = 'local'`, userID, newHash)
}

func (u *userStore) ResetPassword(ctx context.Context, actor Actor, userID, newHash string) error {
	return u.operatorReset(ctx, actor, `UPDATE users SET password_hash = ?, must_change_password = ?, updated_at = ? WHERE id = ? AND sso_provider = 'local'`, userID, newHash)
}

// RenameUser checks for a case twin only when the name changes ignoring case, so a legacy twin
// can still change the case of its own name.
func (u *userStore) RenameUser(ctx context.Context, actor, userID, newName string) error {
	tx, err := u.store.lockedTx(ctx, "user-names")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var from string
	err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT username FROM users WHERE id = ? AND sso_provider = 'local'`), userID).Scan(&from)
	if errorsIs(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if strings.ToLower(from) != strings.ToLower(newName) {
		if err := u.refuseTwin(ctx, tx, userID, newName); err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET username = ?, updated_at = ? WHERE id = ?`), newName, now, userID); err != nil {
		if isUniqueViolation(err) {
			return ErrAlreadyExists
		}
		return err
	}
	if err := u.store.insertAudit(ctx, tx, AuditRecord{UserID: actor, Action: "user.renamed", Resource: userID, CreatedAt: now}); err != nil {
		return err
	}
	return tx.Commit()
}

// operatorReset runs update (hash, flag, time, id) and revokes the user's grants in one
// transaction.
func (u *userStore) operatorReset(ctx context.Context, actor Actor, update, userID, newHash string) error {
	var keys []string
	if !actor.system {
		keys = []string{"local-admins"} // serialised with demotions
	}
	tx, err := u.store.lockedTx(ctx, keys...)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := u.checkActor(ctx, tx, actor); err != nil {
		return err
	}
	now := time.Now().UTC()
	result, err := tx.ExecContext(ctx, u.store.rebind(update), newHash, true, now, userID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrNotFound
	}
	if err := u.revokePasswordGrants(ctx, tx, userID, "operator reset; sessions revoked", "", now); err != nil {
		return err
	}
	return tx.Commit()
}

// grantTables hold everything a credential or a role has handed out. restored_sign_ins after sessions (noteRestored).
var grantTables = []string{"sessions", "restored_sign_ins", "mfa_challenges", "device_pairings", "app_passwords"}

// revokeGrants deletes every session, MFA challenge, device pairing and app password of userID.
func (u *userStore) revokeGrants(ctx context.Context, tx *sql.Tx, userID string) error {
	return u.store.revokeGrants(ctx, tx, userID, time.Time{})
}

// revokeGrants with an until spares what was made after it. KyIdentity's clock said until and this server's
// made created_at, so what was made within a minute after goes too. A challenge has no time and always goes.
func (s *SQLStore) revokeGrants(ctx context.Context, tx *sql.Tx, userID string, until time.Time) error {
	for _, table := range grantTables {
		q, args := "DELETE FROM "+table+" WHERE user_id = ?", []any{userID}
		if !until.IsZero() && table != "mfa_challenges" {
			q, args = q+" AND created_at <= ?", append(args, until.UTC().Add(time.Minute))
		}
		if _, err := tx.ExecContext(ctx, s.rebind(q), args...); err != nil {
			return err
		}
	}
	return nil
}

func (u *userStore) revokePasswordGrants(ctx context.Context, tx *sql.Tx, userID, details, ip string, now time.Time) error {
	if err := u.revokeGrants(ctx, tx, userID); err != nil {
		return err
	}
	return u.store.insertAudit(ctx, tx, AuditRecord{UserID: userID, Action: "auth.password_changed", Resource: "user", Details: details, IPAddress: ip, CreatedAt: now})
}

// where is SCIMScope.Contains as SQL on the users table, with its arguments.
func (s SCIMScope) where() (string, []any) {
	if len(s.Providers) == 0 {
		return "1 = 0", nil
	}
	in, args := inList(s.Providers)
	return "sso_provider <> 'local' AND sso_issuer = ? AND sso_provider IN (" + in + ")", append([]any{s.Issuer}, args...)
}

// inList is "?, ?, ..." for values, with the values as query arguments.
func inList[T ~string](values []T) (string, []any) {
	args := make([]any, len(values))
	for i, v := range values {
		args[i] = string(v)
	}
	return strings.TrimSuffix(strings.Repeat("?, ", len(values)), ", "), args
}

func (u *userStore) BindSignIn(ctx context.Context, actor Actor, b SignInBinding, settings map[string]string) (int, error) {
	disable := b.Disable
	tx, err := u.store.lockedTx(ctx, "local-admins")
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var managed int
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM server_settings WHERE key='installer.config'").Scan(&managed); err != nil {
		return 0, err
	}
	if managed != 0 {
		return 0, errors.New("installer-managed sign-in binding")
	}
	for key := range settings {
		if strings.HasPrefix(key, "installer.") {
			return 0, errors.New("installer-owned setting")
		}
	}

	if err := u.checkActor(ctx, tx, actor); err != nil {
		return 0, err
	}
	n := int64(0)
	if len(disable) > 0 {
		in, args := inList(disable)
		// Rows first, as in changeAccess: the row lock keeps a concurrent sign-in from slipping a grant in after the purge.
		if _, err := tx.ExecContext(ctx, u.store.rebind("UPDATE users SET id = id WHERE sso_provider <> 'local' AND sso_provider IN ("+in+")"), args...); err != nil {
			return 0, err
		}
		for _, table := range grantTables {
			if _, err := tx.ExecContext(ctx, u.store.rebind("DELETE FROM "+table+" WHERE user_id IN (SELECT id FROM users WHERE sso_provider <> 'local' AND sso_provider IN ("+in+"))"), args...); err != nil {
				return 0, err
			}
		}
		live := "status IN ('active', '" + AccountPaused + "') AND sso_provider <> 'local' AND sso_provider IN (" + in + ")"
		// These people are only signed out: nobody ended their accounts, so no app of theirs may ever
		// be told so (NativeAccountEnded), also after a switch back. One disabled before keeps its answer.
		// This stands after the deletion above, whose trigger has just written these sign-ins' tombstones.
		if _, err := tx.ExecContext(ctx, u.store.rebind("UPDATE native_session_tombstones SET "+keepRemovedPhone+"user_id = '', sid_hash = '', device_id = '', created_at = NULL WHERE user_id IN (SELECT id FROM users WHERE "+live+")"), args...); err != nil {
			return 0, err
		}
		res, err := tx.ExecContext(ctx, u.store.rebind("UPDATE users SET status = 'inactive', updated_at = ? WHERE "+live), append([]any{time.Now().UTC()}, args...)...)
		if err != nil {
			return 0, err
		}
		if n, err = res.RowsAffected(); err != nil {
			return 0, err
		}
		if err := u.store.calendars.closeMeetings(ctx, tx, `user_id IN (SELECT id FROM users WHERE sso_provider <> 'local' AND sso_provider IN (`+in+`))`, args...); err != nil {
			return 0, err
		}
	}
	now := time.Now().UTC()
	if b.Stamp != "" && len(b.StampProviders) > 0 {
		in, args := inList(b.StampProviders)
		if _, err := tx.ExecContext(ctx, u.store.rebind("UPDATE users SET sso_issuer = ? WHERE sso_issuer = '' AND sso_provider <> 'local' AND sso_provider IN ("+in+")"), append([]any{b.Stamp}, args...)...); err != nil {
			return 0, err
		}
	}
	for key, val := range settings {
		q := `INSERT INTO server_settings (key, value, updated_at) VALUES (?, ?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`
		args := []any{key, val, now}
		if val == "" {
			q, args = `DELETE FROM server_settings WHERE key = ?`, []any{key}
		}
		if _, err := tx.ExecContext(ctx, u.store.rebind(q), args...); err != nil {
			return 0, err
		}
	}
	if bound, ok := settings["signin_bound"]; ok { // nobody signs in at the provider before any more
		if _, err := tx.ExecContext(ctx, u.store.rebind(`DELETE FROM sso_ended_subjects WHERE issuer <> ?`), bound); err != nil {
			return 0, err
		}
	}
	if err := u.store.wake(ctx, tx, WakeSignIn); err != nil {
		return 0, err
	}
	return int(n), tx.Commit()
}

func (u *userStore) ReattachSSOUser(ctx context.Context, actor Actor, userID, binding string) (string, error) {
	tx, err := u.store.lockedTx(ctx, "local-admins")
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var owned int
	if err = tx.QueryRowContext(ctx, u.store.rebind("SELECT COUNT(*) FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = ?"), userID).Scan(&owned); err != nil {
		return "", err
	}
	if owned != 0 {
		return "", errors.New("installer-owned identity")
	}

	if err := u.checkActor(ctx, tx, actor); err != nil {
		return "", err
	}
	if err := u.refuseDeleted(ctx, tx, userID); err != nil {
		return "", err
	}
	var from string
	err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT sso_issuer FROM users WHERE id = ? AND sso_provider <> 'local'`), userID).Scan(&from)
	if errorsIs(err, sql.ErrNoRows) {
		return "", ErrNotFound
	} else if err != nil {
		return "", err
	}
	// Row first, as in changeAccess: no grant is issued between the purge and the change. Only a
	// row bound elsewhere: one already on binding (a concurrent reattach the IdP then disabled)
	// keeps the status its IdP gave it.
	res, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET sso_issuer = ?, status = 'active', updated_at = ? WHERE id = ? AND sso_provider <> 'local' AND sso_issuer <> ?`), binding, time.Now().UTC(), userID, binding)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", err
	} else if n == 0 {
		return "", ErrAlreadyBound
	}
	if err := u.revokeGrants(ctx, tx, userID); err != nil {
		return "", err
	}
	return from, tx.Commit()
}

func (u *userStore) CountSSOAccounts(ctx context.Context, providers []string) (int, error) {
	if len(providers) == 0 {
		return 0, nil
	}
	in, args := inList(providers)
	var n int
	err := u.store.db.QueryRowContext(ctx, u.store.rebind("SELECT COUNT(1) FROM users WHERE status IN ('active', '"+AccountPaused+"') AND sso_provider <> 'local' AND sso_provider IN ("+in+")"), args...).Scan(&n)
	return n, err
}

func (u *userStore) SetOIDCEmail(ctx context.Context, userID, email, binding string) error {
	tx, issuer, args, err := u.signinTx(ctx, binding)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET email = ?, updated_at = ? WHERE id = ? AND sso_provider = 'oidc'`+issuer), append([]any{email, time.Now().UTC(), userID}, args...)...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// signinTx begins a sign-in's or a directory message's write to an existing account. With binding set it
// holds the local-admins lock, as BindSignIn does, and has checked the stored binding; the
// returned clause and args keep the write to a row that still carries it.
func (u *userStore) signinTx(ctx context.Context, binding string) (*sql.Tx, string, []any, error) {
	if binding == "" {
		tx, err := u.store.beginTx(ctx)
		return tx, "", nil, err
	}
	tx, err := u.store.lockedTx(ctx, "local-admins")
	if err != nil {
		return nil, "", nil, err
	}
	if err := checkBinding(ctx, tx, u.store.rebind, binding); err != nil {
		_ = tx.Rollback()
		return nil, "", nil, err
	}
	return tx, " AND sso_issuer = ?", []any{binding}, nil
}

func (u *userStore) UpdateProfile(ctx context.Context, userID, displayName, email string) error {
	res, err := u.store.db.ExecContext(ctx, u.store.rebind(`UPDATE users SET display_name = ?, email = ?, updated_at = ? WHERE id = ? AND sso_provider = 'local'`), displayName, email, time.Now().UTC(), userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (u *userStore) SetSSORole(ctx context.Context, userID, role, binding string) error {
	tx, issuer, args, err := u.signinTx(ctx, binding)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Row first, as in changeAccess: an app-password issuance holding the row commits before the
	// purge and is purged with the rest.
	res, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET role = ?, updated_at = ? WHERE id = ? AND NOT EXISTS (SELECT 1 FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = users.id) AND status = 'active' AND sso_provider <> 'local'`+issuer), append([]any{role, time.Now().UTC(), userID}, args...)...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	if err := u.revokeGrants(ctx, tx, userID); err != nil {
		return err
	}
	if role != "user" {
		if err := u.store.calendars.closeMeetings(ctx, tx, `user_id = ?`, userID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// lockSSOAccess locks a row of scope in tx and reads its role and status.
func (u *userStore) lockSSOAccess(ctx context.Context, tx *sql.Tx, scope SCIMScope, id string, now time.Time) (role, status string, err error) {
	clause, args := scope.where()
	res, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET updated_at = ? WHERE id = ? AND NOT EXISTS (SELECT 1 FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = users.id) AND `+clause), append([]any{now, id}, args...)...)
	if err != nil {
		return "", "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", "", err
	} else if n == 0 {
		return "", "", ErrNotFound
	}
	err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT role, status FROM users WHERE id = ? AND NOT EXISTS (SELECT 1 FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = users.id)`), id).Scan(&role, &status)
	return role, status, err
}

// endedBySCIM is users.ended_by for what SCIM says of an account: an inactive one the directory never
// gives back, also when the directory had ended it before.
func endedBySCIM(status string) string {
	if status == "inactive" {
		return "final"
	}
	return ""
}

// setSSOAccess writes role and status on a row tx has locked and, when they changed, revokes its grants.
func (u *userStore) setSSOAccess(ctx context.Context, tx *sql.Tx, id, oldRole, oldStatus, role, status string) error {
	if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET role = ?, status = ?, ended_by = ? WHERE id = ?`), role, status, endedBySCIM(status), id); err != nil {
		return err
	}
	if role == oldRole && status == oldStatus {
		return nil
	}
	if err := u.revokeGrants(ctx, tx, id); err != nil {
		return err
	}
	if status != "active" || role != "user" {
		return u.store.calendars.closeMeetings(ctx, tx, `user_id = ?`, id)
	}
	return nil
}

// betweenSCIMWrites runs between UpdateSCIMUser's removal and grant transactions; a test seam.
var betweenSCIMWrites = func() {}

// UpdateSCIMUser writes only the access the request changes relative to what SCIM read
// (expectedRole, expectedStatus), so a request that does not change role or status never
// overwrites a concurrent change. A removal (active to inactive, admin to user) always lands, in
// its own row-first transaction with the revocation. A grant (inactive to active, user to admin)
// lands only with the profile write and only if the stored value still equals what SCIM read;
// otherwise nothing more is written and the result is ErrAccessChanged. A deleted person's account that is
// still here is never changed: ErrSubjectEnded, or nil if the request leaves it inactive.
func (u *userStore) UpdateSCIMUser(ctx context.Context, scope SCIMScope, user *User, expectedRole, expectedStatus string) error {
	user.UpdatedAt = time.Now().UTC()
	tx, err := u.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	role, status, err := u.lockSSOAccess(ctx, tx, scope, user.ID, user.UpdatedAt)
	if err != nil {
		return err
	}
	demote := expectedRole == "admin" && user.Role != "admin"
	deactivate := user.Status == "inactive" && (expectedStatus == "active" || expectedStatus == AccountPaused)
	if demote || deactivate {
		cutRole, cutStatus := role, status
		if demote {
			cutRole = user.Role
		}
		if deactivate {
			cutStatus = user.Status
		}
		if err := u.setSSOAccess(ctx, tx, user.ID, role, status, cutRole, cutStatus); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		betweenSCIMWrites()
		if tx, err = u.store.beginTx(ctx); err != nil {
			return err
		}
		defer tx.Rollback()
		if role, status, err = u.lockSSOAccess(ctx, tx, scope, user.ID, user.UpdatedAt); err != nil {
			return err
		}
	}
	// The account of somebody the directory deleted stays as it is until it is gone.
	if err := u.refuseDeleted(ctx, tx, user.ID); errors.Is(err, ErrSubjectEnded) && user.Status == "inactive" {
		return nil
	} else if err != nil {
		return err
	}
	newRole, newStatus := role, status
	promote := expectedRole != "admin" && user.Role == "admin"
	activate := expectedStatus != "active" && user.Status == "active"
	if promote || activate {
		// A grant needs the whole access SCIM read, as this request's removal left it.
		wantRole, wantStatus := expectedRole, expectedStatus
		if demote {
			wantRole = user.Role
		}
		if deactivate {
			wantStatus = user.Status
		}
		if role != wantRole || status != wantStatus {
			return ErrAccessChanged
		}
		if promote {
			newRole = user.Role
		}
		if activate {
			newStatus = user.Status
		}
	}
	if err := u.setSSOAccess(ctx, tx, user.ID, role, status, newRole, newStatus); err != nil {
		return err
	}
	if reservedUsername(user.Username) {
		return ErrAlreadyExists
	}
	if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET username = ?, email = ?, display_name = ? WHERE id = ?`),
		user.Username, user.Email, user.DisplayName, user.ID); err != nil {
		if isUniqueViolation(err) {
			return ErrAlreadyExists
		}
		return err
	}
	return tx.Commit()
}

func (u *userStore) RevokeSCIMUser(ctx context.Context, scope SCIMScope, id string) error {
	tx, err := u.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	role, status, err := u.lockSSOAccess(ctx, tx, scope, id, time.Now().UTC())
	if err != nil {
		return err
	}
	if err := u.setSSOAccess(ctx, tx, id, role, status, role, "inactive"); err != nil {
		return err
	}
	if status != "active" {
		if err := u.revokeGrants(ctx, tx, id); err != nil {
			return err
		}
		if err := u.store.calendars.closeMeetings(ctx, tx, `user_id = ?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (u *userStore) RevokeSSOUser(ctx context.Context, userID string, deactivate bool) error {
	return u.revokeSSOUser(ctx, userID, deactivate, nil, false, time.Time{})
}

func (u *userStore) EndSSOSignIns(ctx context.Context, userID string, until time.Time) error {
	return u.revokeSSOUser(ctx, userID, false, nil, false, until)
}

func (u *userStore) RevokeErasedSSOUser(ctx context.Context, userID string) error {
	return u.revokeSSOUser(ctx, userID, true, nil, true, time.Time{})
}

func (u *userStore) EndSSOUser(ctx context.Context, userID string, at DirectoryOrder) error {
	return u.revokeSSOUser(ctx, userID, true, &at, false, time.Time{})
}

// revokeSSOUser: at is set for a removal by the directory (EndSSOUser), which deactivates; erased is
// RevokeErasedSSOUser; until is EndSSOSignIns's. A deletion or an erasure frees the username: the directory gives it to the next
// person at once.
func (u *userStore) revokeSSOUser(ctx context.Context, userID string, deactivate bool, at *DirectoryOrder, erased bool, until time.Time) error {
	if at != nil && at.Final {
		if err := u.store.pruneSubjectFences(ctx); err != nil {
			return err
		}
	}
	tx, issuer, issuerArgs, err := u.signinTx(ctx, u.issuer)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var email string
	if erased { // the update takes it away
		q := `SELECT email FROM users WHERE id = ?`
		if u.store.driver == "postgres" {
			q += ` FOR UPDATE` // the person's row first, here and in purgeRest
		}
		if err := tx.QueryRowContext(ctx, u.store.rebind(q), userID).Scan(&email); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
	}
	set, args := "updated_at = ?", []any{time.Now().UTC()}
	where := "id = ? AND sso_provider <> 'local'" + issuer
	switch {
	case at != nil && (at.Deleted || at.Final): // no activation gives it back
		set += ", status = 'inactive', ended_by = 'final', " + recordOrder
		args = append(args, at.Revision, at.Revision, at.signed(), at.signed())
	case at != nil: // what is final stays so
		set += ", status = 'inactive', ended_by = CASE WHEN status = 'inactive' AND ended_by = 'final' THEN 'final' ELSE 'directory' END, " + recordOrder
		args = append(args, at.Revision, at.Revision, at.signed(), at.signed())
	case deactivate:
		set += ", status = 'inactive', ended_by = 'final'"
	}
	switch {
	case erased:
		set += ", username = 'removed:' || id, display_name = '', email = ''"
	case at != nil && at.Deleted: // people still see the name they knew, or the calendar address; never what the person signed in with
		set += ", display_name = CASE WHEN display_name = '' THEN email ELSE display_name END, username = 'removed:' || id"
	}
	args = append(append(args, userID), issuerArgs...)
	if at != nil && !at.Deleted && at.Revision > 0 { // a late delivery from before the activation in force ends nothing
		where += " AND NOT (status = 'active' AND pause_revision > ? AND pause_signed >= ?)"
		args = append(args, at.Revision, at.signed())
		if at.Final { // nor does it take the recorded number back once the account has ended for good
			where += " AND NOT (status = 'inactive' AND ended_by = 'final' AND pause_revision > ?)"
			args = append(args, at.Revision)
		}
	}
	// Row first, as in changeAccess: the row lock keeps a concurrent sign-in from slipping a grant in after the purge.
	res, err := tx.ExecContext(ctx, u.store.rebind("UPDATE users SET "+set+" WHERE "+where), args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrNotFound
	}
	if at != nil && at.Final {
		if err := u.fenceRemovedUser(ctx, tx, userID, *at); err != nil {
			return err
		}
	}
	var apps []string
	if at != nil && !at.Final {
		if apps, err = u.nativeSessions(ctx, tx, userID); err != nil {
			return err
		}
	}
	if err := u.store.revokeGrants(ctx, tx, userID, until); err != nil {
		return err
	}
	// While the account is inactive every app is told so. After an activation these sign-ins have only expired.
	if err := u.store.sessions.markExpired(ctx, tx, apps); err != nil {
		return err
	}
	if deactivate {
		if err := u.store.calendars.closeMeetings(ctx, tx, `user_id = ?`, userID); err != nil {
			return err
		}
	}
	if erased {
		if err := u.forgetMessages(ctx, tx, userID, email); err != nil {
			return err
		}
		// The account may go next, and a sign-in under way would make it anew.
		if _, err := tx.ExecContext(ctx, u.store.rebind(`INSERT INTO sso_ended_subjects (issuer, subject, org_id, state, revision, signed)
SELECT sso_issuer, sso_subject, org_id, ?, 0, 0 FROM users WHERE id = ? AND sso_provider <> 'local' AND sso_subject <> ''
ON CONFLICT (issuer, subject) DO UPDATE SET `+keepSubjectOrg+`, state = excluded.state`), subjectFinal, userID); err != nil {
			return err
		}
	}
	var managed int
	if err = tx.QueryRowContext(ctx, u.store.rebind("SELECT COUNT(*) FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = ?"), userID).Scan(&managed); err != nil {
		return err
	}
	if managed != 0 {
		if err = u.store.insertAudit(ctx, tx, AuditRecord{UserID: userID, Action: "installer.authority_revoked", Resource: userID, Details: "native verified authority removal"}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// forgetMessages deletes the messages an erased person sent or was sent, and what waits in their inbox: they
// name them, and none is delivered any more. A message that names no account is known by its address alone,
// email, and may be somebody else's: one from before the person's account stays, and one queued when another
// account of the organisation had the address, if that is newer or in use. PruneOutbox deletes those later. The rows are locked in the order of their IDs, so that two people who
// wrote to each other can be erased at once.
func (u *userStore) forgetMessages(ctx context.Context, tx *sql.Tx, userID, email string) error {
	lock := ""
	if u.store.driver == "postgres" {
		lock = " FOR UPDATE OF o"
	}
	if _, err := tx.ExecContext(ctx, u.store.rebind(`DELETE FROM scheduling_outbox WHERE id IN (SELECT o.id FROM scheduling_outbox o
 WHERE o.sender_id = ? OR o.recipient_id = ? OR o.recipient_id = '' AND ? <> '' AND LOWER(o.recipient) = LOWER(?) AND EXISTS (SELECT 1 FROM users e
 WHERE e.id = ? AND e.org_id = o.org_id AND e.created_at <= o.created_at AND NOT EXISTS (SELECT 1 FROM users v
 WHERE v.id <> e.id AND v.org_id = e.org_id AND LOWER(v.email) = LOWER(?) AND v.created_at <= o.created_at AND (v.status <> 'inactive' OR v.created_at > e.created_at)))
 ORDER BY o.id`+lock+`)`), userID, userID, email, "mailto:"+email, userID, email); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, u.store.rebind(`DELETE FROM scheduling_inbox WHERE user_id = ?`), userID)
	return err
}

// nativeSessions is the token hashes of userID's native sessions.
func (u *userStore) nativeSessions(ctx context.Context, tx *sql.Tx, userID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, u.store.rebind("SELECT token_hash FROM sessions WHERE user_id = ? AND native"), userID)
	if err != nil {
		return nil, err
	}
	return scanStrings(rows)
}

// scanStrings reads rows of one string each and closes them.
func scanStrings(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// heldByDirectory is an account whose access the directory took and an activation gives back: paused, or
// ended by EndSSOUser. One that anything else made inactive, an erasure under way included, is not.
const heldByDirectory = "(status = '" + AccountPaused + "' OR (status = 'inactive' AND ended_by = 'directory'))"

// recordOrder keeps a directory event's revision and signature (each given twice). The signature never goes
// back, nor does the revision of an account that is held, so a late event can't make way for a late activation.
const recordOrder = "pause_revision = CASE WHEN " + heldByDirectory + " AND pause_revision > ? THEN pause_revision ELSE ? END, pause_signed = CASE WHEN pause_signed > ? THEN pause_signed ELSE ? END"

// PauseSSOUser counts a first delivery if its revision is above the recorded one, or if it was signed
// later: a pause from a replica of KyIdentity whose clock is behind takes effect at once. Within one
// second the revision decides.
func (u *userStore) PauseSSOUser(ctx context.Context, userID string, at DirectoryOrder) error {
	return u.movePause(ctx, userID, "status = 'active'", AccountPaused, at,
		"(pause_revision < ? OR pause_signed < ? OR (pause_revision = ? AND pause_signed = ?))", at.Revision, at.signed(), at.Revision, at.signed())
}

// ResumeSSOUser counts a delivery only if it was signed in a later second than anything recorded, and
// lifts a pause, or gives back an account the directory ended, only if its revision isn't below that
// event's either. The signature stops a late copy of any number; the revision stops an activation from
// before the pause that is signed anew. Below, a pause stands for both.
//
// KyIdentity doesn't send such an activation, as a person's updates go out one at a time and in order:
//   - queueDesiredStateTx drops the unsent ones when it queues the next, and ClaimDueSyncEvents passes over
//     an event while an older one of the person is pending or any attempt is open. So one answered 503 is
//     sent again, or given up, before the pause goes out, and one without an answer holds the pause back
//     until ResumeSyncDelivery, then goes first.
//   - reconcileResourcesTx revives only the current revision; ResyncSystem and RetryProvisioning queue the
//     current state as a new event; applyRestoredStateTx brings back no update that was under way.
//
// A KyIdentity that sends ky_reason must also number events by its database's clock (prepareSyncDeliveryTx),
// so that a current one is above the pause after a restore or a new pairing too. A lift that fails only one
// of the two is ErrOutOfOrder, not dropped: if it is current, KyIdentity sends it again, signed anew, and
// shows it as failed if that never helps.
func (u *userStore) ResumeSSOUser(ctx context.Context, userID string, at DirectoryOrder) error {
	err := u.movePause(ctx, userID, heldByDirectory, "active", at,
		"pause_signed < ? AND (NOT "+heldByDirectory+" OR pause_revision <= ?)", at.signed(), at.Revision)
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	later := at.signed()
	if at.Replay { // its ID was answered before
		later = 0
	}
	var refused int
	if err := u.store.db.QueryRowContext(ctx, u.store.rebind(`SELECT COUNT(*) FROM users WHERE id = ? AND sso_provider <> 'local' AND ? IN ('', sso_issuer) AND (pause_revision < ? OR (`+heldByDirectory+` AND pause_signed < ?))`), userID, u.issuer, at.Revision, later).Scan(&refused); err != nil {
		return err
	}
	if refused > 0 {
		return ErrOutOfOrder
	}
	return ErrNotFound
}

// DirectoryOrder places a directory event among the others about the same person. Every attempt to
// deliver an event is signed anew and has the event's Revision. Replay: its ID was seen before.
type DirectoryOrder struct {
	Revision int64
	Signed   time.Time
	Replay   bool
	Deleted  bool // EndSSOUser: the person was deleted, not only disabled, so their username is free
	// Final: from a directory that never gives back an account it has disabled. So EndSSOUser's end is for good,
	// and an older event signed anew takes no number back, except to end or pause an account in use.
	Final bool
}

// signed is Signed as pause_signed keeps it: whole seconds, 0 when there is none.
func (at DirectoryOrder) signed() int64 { return max(at.Signed.Unix(), 0) }

// movePause changes the status to to where from holds and records at, in one transaction; ErrNotFound if
// at is older than what is recorded, or the account isn't there. order, with its args, says when an event
// counts: one of KyIdentity's replicas may have a clock behind. A replay also needs both, a higher
// revision and a signature no earlier, so neither a late retry nor an exact copy undoes anything newer.
func (u *userStore) movePause(ctx context.Context, userID, from, to string, at DirectoryOrder, order string, args ...any) error {
	if at.Replay {
		order, args = "pause_revision < ? AND pause_signed <= ? AND "+order, append([]any{at.Revision, at.signed()}, args...)
	}
	if at.Final { // only a pause of an active account may take the recorded number back
		newer := "pause_revision <= ?"
		if to == AccountPaused {
			newer = "(status = 'active' OR pause_revision <= ?)"
		}
		order, args = newer+" AND "+order, append([]any{at.Revision}, args...)
	}
	fence := at.Final && to == AccountPaused // SCIM may make the account active meanwhile
	if fence {
		if err := u.store.pruneSubjectFences(ctx); err != nil {
			return err
		}
	}
	tx, issuer, issuerArgs, err := u.signinTx(ctx, u.issuer)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	query := `UPDATE users SET status = CASE WHEN ` + from + ` THEN ? ELSE status END, ended_by = CASE WHEN ` + from + ` THEN '' ELSE ended_by END, ` + recordOrder + `, updated_at = ? WHERE id = ? AND sso_provider <> 'local'` + issuer + ` AND ` + order
	args = slices.Concat([]any{to, at.Revision, at.Revision, at.signed(), at.signed(), time.Now().UTC(), userID}, issuerArgs, args)
	res, err := tx.ExecContext(ctx, u.store.rebind(query), args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	if fence {
		if err := u.fenceRemovedUser(ctx, tx, userID, at); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (u *userStore) UpdateKySignOnProfile(ctx context.Context, userID, displayName, email string, revision int64) error {
	tx, issuer, args, err := u.signinTx(ctx, u.issuer)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET display_name = ?, email = ?, updated_at = ? WHERE id = ? AND sso_provider = 'kysignon' AND username <> 'removed:' || id AND pause_revision <= ?`+issuer), append([]any{displayName, email, time.Now().UTC(), userID, revision}, args...)...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

func (u *userStore) UpdateHostedProfile(ctx context.Context, userID, username, displayName, address string, tokenAt, revision int64) (string, error) {
	if revision == 0 {
		revision = math.MaxInt64
	}
	tx, err := u.store.lockedTx(ctx, "user-names") // two people can't be given one name or address side by side
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	// The write comes before the reads: on SQLite a second process that wrote in between would fail it.
	res, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET display_name = COALESCE(NULLIF(?, ''), display_name), updated_at = ?
 WHERE id = ? AND sso_provider = 'kysignon' AND username <> 'removed:' || id AND pause_revision <= ?`), displayName, time.Now().UTC(), userID, revision)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	if tokenAt != 0 {
		var older, known bool // the directory has spoken since: its own write follows ResumeSSOUser's, so it wins either way
		if err := tx.QueryRowContext(ctx, u.store.rebind(`SELECT pause_signed >= ?, email <> '' FROM users WHERE id = ?`), tokenAt, userID).Scan(&older, &known); err != nil {
			return "", err
		}
		if older {
			username = ""
			if known {
				address = ""
			}
		}
	}
	var taken error
	if username != "" {
		if err := u.refuseTwin(ctx, tx, userID, username); errors.Is(err, ErrAlreadyExists) {
			username, taken = "member-"+userID, err
		} else if err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET username = ? WHERE id = ?`), username, userID); err != nil {
			return "", err
		}
	}
	if address != "" {
		var others int
		if err := tx.QueryRowContext(ctx, u.store.rebind(`SELECT COUNT(*) FROM users WHERE LOWER(email) = LOWER(?) AND id <> ? AND username <> 'removed:' || id`), address, userID).Scan(&others); err != nil {
			return "", err
		}
		if others > 0 {
			address, taken = "", errors.Join(taken, ErrAddressTaken)
		}
	}
	if address != "" {
		if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET email = ? WHERE id = ?`), address, userID); err != nil {
			return "", err
		}
	}
	if err := tx.QueryRowContext(ctx, u.store.rebind(`SELECT email FROM users WHERE id = ?`), userID).Scan(&address); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return address, taken
}

func (u *userStore) SetRole(ctx context.Context, actor Actor, userID, role string) error {
	return u.changeAccess(ctx, actor, userID, func(_, status string) (string, string) { return role, status })
}

// EnableKyIdentityUser restores only a KyIdentity account on the binding the admin verified.
// The binding owner holds signinMu while calling; SCIM and installer authority stay managed.
func (u *userStore) EnableKyIdentityUser(ctx context.Context, actor Actor, userID, binding string) error {
	tx, err := u.store.lockedTx(ctx, "local-admins")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := u.checkActor(ctx, tx, actor); err != nil {
		return err
	}
	if err := u.refuseDeleted(ctx, tx, userID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET status = 'active', updated_at = ?
 WHERE id = ? AND sso_provider = 'kysignon' AND sso_issuer = ? AND status NOT IN ('active', '`+AccountPaused+`')
 AND NOT EXISTS (SELECT 1 FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = users.id)`), time.Now().UTC(), userID, binding)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	if err := u.revokeGrants(ctx, tx, userID); err != nil {
		return err
	}
	if err := u.store.insertAudit(ctx, tx, AuditRecord{UserID: actor.userID, Action: "admin.user_enable", Resource: userID, Details: "binding=" + binding}); err != nil {
		return err
	}
	return tx.Commit()
}

func (u *userStore) SetStatus(ctx context.Context, actor Actor, userID, status string) error {
	return u.changeAccess(ctx, actor, userID, func(role, _ string) (string, string) { return role, status })
}

// checkActor is ErrActorRevoked unless actor is System or an active administrator whose session
// is still live. Run it inside the write's transaction, under local-admins and before touching any
// other row: it locks the actor's users row, then that session row, until commit. Every
// revocation updates the users row first (logout deletes only the session), so one committed
// first refuses the write and one arriving later waits for it. Lock order: advisory keys, actor
// row, actor session, target rows.
func (u *userStore) checkActor(ctx context.Context, tx *sql.Tx, actor Actor) error {
	if actor.system {
		return nil
	}
	now := time.Now().UTC()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE users SET id = id WHERE id = ? AND role = 'admin' AND status = 'active'`, []any{actor.userID}},
		{`UPDATE sessions SET token_hash = token_hash WHERE token_hash = ? AND user_id = ? AND expires_at > ? AND (hard_expires_at IS NULL OR hard_expires_at > ?)`, []any{actor.sessionHash, actor.userID, now, now}},
	} {
		res, err := tx.ExecContext(ctx, u.store.rebind(q.sql), q.args...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrActorRevoked
		}
	}
	return nil
}

// changeAccess applies change to a local account's role and status under the local-admins lock,
// so two admins demoting each other cannot both pass the last-admin check.
func (u *userStore) changeAccess(ctx context.Context, actor Actor, userID string, change func(role, status string) (string, string)) error {
	tx, err := u.store.lockedTx(ctx, "local-admins")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := u.checkActor(ctx, tx, actor); err != nil {
		return err
	}
	var role, status string
	err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT role, status FROM users WHERE id = ? AND sso_provider = 'local'`), userID).Scan(&role, &status)
	if errorsIs(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	wasAdmin := role == "admin" && status == "active"
	role, status = change(role, status)
	if wasAdmin && (role != "admin" || status != "active") {
		var others int
		if err := tx.QueryRowContext(ctx, u.store.rebind(`SELECT COUNT(1) FROM users WHERE role = 'admin' AND status = 'active' AND sso_provider = 'local' AND id <> ?`), userID).Scan(&others); err != nil {
			return err
		}
		if others == 0 {
			return ErrLastAdmin
		}
	}
	// Row first: it blocks withPassword until commit, so no grant is issued between the purge and the change.
	res, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET role = ?, status = ?, updated_at = ? WHERE id = ? AND sso_provider = 'local'`), role, status, time.Now().UTC(), userID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrNotFound
	}
	if err := u.revokeGrants(ctx, tx, userID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *sessionStore) readSession(ctx context.Context, tokenHash string) (*Session, error) {
	q := s.store.rebind(`
SELECT token_hash, user_id, user_agent, ip_address, created_at, expires_at, hard_expires_at, unproven, export_only, native, mfa_at, device_id
FROM sessions WHERE token_hash = ?
`)
	var sess Session
	var hardExpires, mfaAt sql.NullTime
	err := s.store.db.QueryRowContext(ctx, q, tokenHash).Scan(
		&sess.TokenHash, &sess.UserID, &sess.UserAgent, &sess.IPAddress,
		&sess.CreatedAt, &sess.ExpiresAt, &hardExpires, &sess.Unproven, &sess.ExportOnly, &sess.Native, &mfaAt, &sess.DeviceID,
	)
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if hardExpires.Valid {
		sess.HardExpiresAt = hardExpires.Time
	} else {
		sess.HardExpiresAt = sess.ExpiresAt
	}
	if mfaAt.Valid {
		t := mfaAt.Time
		sess.MFAAt = &t
	}
	return &sess, nil
}

func (s *sessionStore) GetSession(ctx context.Context, tokenHash string) (*Session, error) {
	sess, err := s.readSession(ctx, tokenHash)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if !now.Before(sess.ExpiresAt) || !now.Before(sess.HardExpiresAt) {
		deleted, delErr := s.DeleteExpiredSession(ctx, tokenHash, now)
		if delErr != nil {
			return nil, delErr
		}
		if deleted {
			return nil, ErrSessionExpired
		}
		// Another request may have extended expires_at concurrently; reload once.
		sess, err = s.readSession(ctx, tokenHash)
		if err != nil {
			return nil, err
		}
		now = time.Now().UTC()
		if !now.Before(sess.ExpiresAt) || !now.Before(sess.HardExpiresAt) {
			return nil, ErrSessionExpired
		}
	}
	return sess, nil
}

func (s *SQLStore) readSessionWithUser(ctx context.Context, tokenHash string) (*Session, *User, bool, error) {
	q := s.rebind(`
SELECT s.token_hash, s.user_id, s.user_agent, s.ip_address, s.created_at, s.expires_at,
       s.hard_expires_at, s.unproven, s.export_only, s.native, s.mfa_at, s.device_id,
       u.id, u.username, u.email, u.display_name, u.password_hash, u.role, u.status,
       u.sso_provider, u.sso_subject, u.sso_issuer, u.totp_secret_enc, u.totp_enabled,
       u.recovery_codes_hash, u.push_device_id, u.must_change_password,
       u.totp_last_counter, u.created_at, u.updated_at, u.last_login_at, u.org_id, ` + s.orgState("u.org_id") + `,
       EXISTS (SELECT 1 FROM server_settings WHERE key = ?)
FROM sessions s JOIN users u ON u.id = s.user_id
WHERE s.token_hash = ?
`)
	var sess Session
	var user User
	var hardExpires, mfaAt, lastLogin sql.NullTime
	var installerManaged bool
	var org OrgState
	err := s.db.QueryRowContext(ctx, q, InstallerConfigKey, tokenHash).Scan(
		&sess.TokenHash, &sess.UserID, &sess.UserAgent, &sess.IPAddress,
		&sess.CreatedAt, &sess.ExpiresAt, &hardExpires, &sess.Unproven, &sess.ExportOnly, &sess.Native, &mfaAt, &sess.DeviceID,
		&user.ID, &user.Username, &user.Email, &user.DisplayName, &user.PasswordHash,
		&user.Role, &user.Status, &user.SSOProvider, &user.SSOSubject, &user.SSOIssuer,
		&user.TOTPSecretEnc, &user.TOTPEnabled, &user.RecoveryCodesHash, &user.PushDeviceID,
		&user.MustChangePassword, &user.TOTPLastCounter,
		&user.CreatedAt, &user.UpdatedAt, &lastLogin, &user.OrgID, &org,
		&installerManaged,
	)
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, nil, false, ErrNotFound
		}
		return nil, nil, false, err
	}
	if hardExpires.Valid {
		sess.HardExpiresAt = hardExpires.Time
	} else {
		sess.HardExpiresAt = sess.ExpiresAt
	}
	if mfaAt.Valid {
		t := mfaAt.Time
		sess.MFAAt = &t
	}
	user.setOrgState(org)
	if lastLogin.Valid {
		user.LastLoginAt = &lastLogin.Time
	}
	return &sess, &user, installerManaged, nil
}

// GetSessionWithUser loads the session, its user, the org-serving flag, and live installer.config
// presence in one joined query (one atomic snapshot, eliminating separate GetUserByID, post-user
// session recheck, and per-request server_settings queries without caching absence in memory).
func (s *SQLStore) GetSessionWithUser(ctx context.Context, tokenHash string) (*Session, *User, bool, error) {
	sess, user, installerManaged, err := s.readSessionWithUser(ctx, tokenHash)
	if err != nil {
		return nil, nil, false, err
	}
	now := time.Now().UTC()
	if !now.Before(sess.ExpiresAt) || !now.Before(sess.HardExpiresAt) {
		deleted, delErr := s.sessions.DeleteExpiredSession(ctx, tokenHash, now)
		if delErr != nil {
			return nil, nil, false, delErr
		}
		if deleted {
			return nil, nil, false, ErrSessionExpired
		}
		sess, user, installerManaged, err = s.readSessionWithUser(ctx, tokenHash)
		if err != nil {
			return nil, nil, false, err
		}
		now = time.Now().UTC()
		if !now.Before(sess.ExpiresAt) || !now.Before(sess.HardExpiresAt) {
			return nil, nil, false, ErrSessionExpired
		}
	}
	return sess, user, installerManaged, nil
}

func (s *sessionStore) DeleteExpiredSession(ctx context.Context, tokenHash string, now time.Time) (bool, error) {
	nowUTC := now.UTC()
	tx, err := s.store.beginTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.store.rebind(`DELETE FROM sessions WHERE token_hash = ? AND (expires_at <= ? OR (hard_expires_at IS NOT NULL AND hard_expires_at <= ?))`)
	res, err := tx.ExecContext(ctx, q, tokenHash, nowUTC, nowUTC)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if err := s.markExpired(ctx, tx, []string{tokenHash}); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (s *sessionStore) TouchSession(ctx context.Context, tokenHash string, now, newExpires time.Time) error {
	nowUTC := now.UTC()
	expUTC := newExpires.UTC()
	q := s.store.rebind(`
UPDATE sessions
SET expires_at = ?
WHERE token_hash = ?
  AND expires_at > ?
  AND expires_at < ?
  AND hard_expires_at IS NOT NULL
  AND ? <= hard_expires_at
  AND hard_expires_at > ?
`)
	_, err := s.store.db.ExecContext(ctx, q, expUTC, tokenHash, nowUTC, expUTC, expUTC, nowUTC)
	return err
}

func (s *sessionStore) DeleteSession(ctx context.Context, tokenHashes ...string) error {
	if len(tokenHashes) == 0 {
		return nil
	}
	in, args := inList(tokenHashes)
	return s.delete(ctx, "token_hash IN ("+in+")", args...)
}

// delete deletes the sessions that match where and the notes of them (noteRestored), or nothing.
func (s *sessionStore) delete(ctx context.Context, where string, args ...any) error {
	tx, err := s.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, s.store.rebind("DELETE FROM sessions WHERE "+where), args...); err != nil {
		return err
	}
	if err := s.store.forgetRestored(ctx, tx, where, args); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *sessionStore) DeleteUserSessions(ctx context.Context, userID string) error {
	return s.delete(ctx, "user_id = ?", userID)
}

// idleKept is the idle deadline of a web session that the clean-up keeps. ReadRestored doesn't count those.
var idleKept = time.Unix(0, 0).UTC()

func (s *sessionStore) CleanExpiredSessions(ctx context.Context) error {
	now := time.Now().UTC()
	for _, table := range []string{"calendar_handoff", "calendar_initial_key_setup"} {
		if _, err := s.store.db.ExecContext(ctx, s.store.rebind("DELETE FROM "+table+" WHERE expires_ms <= ?"), now.UnixMilli()); err != nil {
			return err
		}
	}
	// Expired native sessions keep their tombstone, marked expired rather than revoked. Only rows this
	// transaction deleted are marked: one a concurrent revoke deleted first stays revoked. expires_at is never past
	// hard_expires_at (CreateSession, TouchSession and sessions_hosted_ceiling), so its index finds them all.
	// A web session that is only idle stays until its last deadline, for noteRestored alone: idleKept in
	// expires_at keeps it over whatever the clock says later, and tells the next clean-up to leave it.
	const over = `COALESCE(hard_expires_at, expires_at) <= ?`
	if err := s.inBatches(ctx, `SELECT token_hash FROM sessions WHERE expires_at <= ? AND (expires_at > ? OR `+over+`) ORDER BY expires_at`, []any{now, idleKept, now}, func(tx *sql.Tx, tokens []string) error {
		in, args := inList(tokens)
		if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM sessions WHERE token_hash IN (`+in+`) AND (native OR export_only OR `+over+`)`), append(args[:len(args):len(args)], now)...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.store.rebind(`UPDATE sessions SET expires_at = ? WHERE token_hash IN (`+in+`)`), append([]any{idleKept}, args...)...); err != nil {
			return err
		}
		return s.markExpired(ctx, tx, tokens)
	}); err != nil {
		return err
	}
	if err := s.inBatches(ctx, `SELECT token_hash FROM restored_sign_ins WHERE expires_at <= ? ORDER BY expires_at`, []any{now}, func(tx *sql.Tx, tokens []string) error {
		in, args := inList(tokens)
		return s.store.forgetRestored(ctx, tx, `token_hash IN (`+in+`)`, args)
	}); err != nil {
		return err
	}
	return s.cleanNativeSignin(ctx, now)
}

// ---------------------------------------------------------------------
// Device Pairing Store
// ---------------------------------------------------------------------

type deviceStore struct {
	store *SQLStore
}

func (d *deviceStore) CreatePairing(ctx context.Context, p *DevicePairing) error {
	now := time.Now().UTC()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	if p.ExpiresAt.IsZero() {
		p.ExpiresAt = now.Add(90 * time.Second) // 90-second ephemeral pairing standard
	}

	q := d.store.rebind(`
INSERT INTO device_pairings (secret, user_id, device_name, platform, push_token, status, created_at, expires_at, authenticated_at, org_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(` + userOrg + `, ?))
`) // user_id has no FK: a pairing for a missing user takes the default org, as before
	_, err := d.store.db.ExecContext(ctx, q,
		p.Secret, p.UserID, p.DeviceName, p.Platform, p.PushToken,
		p.Status, p.CreatedAt, p.ExpiresAt, p.AuthenticatedAt, p.UserID, DefaultOrg,
	)
	return err
}

func (d *deviceStore) GetPairingBySecret(ctx context.Context, secret string) (*DevicePairing, error) {
	q := d.store.rebind(`
SELECT secret, user_id, device_name, platform, push_token, status, created_at, expires_at, authenticated_at
FROM device_pairings WHERE secret = ?
`)
	return d.scanPairing(d.store.db.QueryRowContext(ctx, q, secret))
}

func (d *deviceStore) scanPairing(row interface{ Scan(...any) error }) (*DevicePairing, error) {
	var p DevicePairing
	err := row.Scan(
		&p.Secret, &p.UserID, &p.DeviceName, &p.Platform,
		&p.PushToken, &p.Status, &p.CreatedAt, &p.ExpiresAt, &p.AuthenticatedAt,
	)
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if time.Now().UTC().After(p.ExpiresAt) {
		return nil, ErrPairingExpired
	}
	return &p, nil
}

func (d *deviceStore) ConsumePairing(ctx context.Context, secret, deviceName, platform, pushToken string) error {
	q := d.store.rebind(`
UPDATE device_pairings SET status = 'consumed', device_name = ?, platform = ?, push_token = ?
WHERE secret = ? AND status = 'pending' AND expires_at > ?
`)
	res, err := d.store.db.ExecContext(ctx, q, deviceName, platform, pushToken, secret, time.Now().UTC())
	if err != nil {
		return err
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

func (d *deviceStore) CleanExpiredPairings(ctx context.Context) error {
	q := d.store.rebind("DELETE FROM device_pairings WHERE expires_at < ?")
	_, err := d.store.db.ExecContext(ctx, q, time.Now().UTC())
	return err
}

// ---------------------------------------------------------------------
// Group Store
// ---------------------------------------------------------------------

type groupStore struct {
	store *SQLStore
}

const groupColumns = "id, display_name, external_id, source, created_at, updated_at, org_id"

func scanGroup(row interface{ Scan(...any) error }) (*Group, error) {
	var grp Group
	if err := row.Scan(&grp.ID, &grp.DisplayName, &grp.ExternalID, &grp.Source, &grp.CreatedAt, &grp.UpdatedAt, &grp.OrgID); err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &grp, nil
}

// refuseTwin is ErrAlreadyExists when a group other than id holds name in any case. The unique
// index is case-sensitive; this is what keeps "Team" and "team" from both existing.
func (g *groupStore) refuseTwin(ctx context.Context, tx *sql.Tx, id, name string) error {
	var n int
	if err := tx.QueryRowContext(ctx, g.store.rebind("SELECT COUNT(1) FROM groups WHERE LOWER(display_name) = LOWER(?) AND id <> ? AND deleted_at IS NULL"), name, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrAlreadyExists
	}
	return nil
}

func (g *groupStore) CreateGroup(ctx context.Context, group *Group) error {
	return g.create(ctx, group, func(*sql.Tx) error { return nil })
}

func (g *groupStore) CreateSCIMGroup(ctx context.Context, scope SCIMScope, group *Group) error {
	group.Source = GroupSourceSCIM
	group.Members = slices.Compact(slices.Sorted(slices.Values(group.Members)))
	return g.create(ctx, group, func(tx *sql.Tx) error {
		return g.setSCIMMembers(ctx, tx, scope, group.ID, nil, group.Members)
	})
}

// UpdateSCIMGroup holds the group-names lock and the group row from the read to the commit, so
// SCIM writes to one group apply in turn, each to what the previous one left.
func (g *groupStore) UpdateSCIMGroup(ctx context.Context, scope SCIMScope, id string, change func(*Group) error) (*Group, error) {
	tx, err := g.store.lockedTx(ctx, "group-names")
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := g.store.lockGroupOrg(ctx, tx, id); err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, g.store.rebind("UPDATE groups SET updated_at = ? WHERE id = ? AND source = ? AND deleted_at IS NULL"), time.Now().UTC(), id, GroupSourceSCIM)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if n == 0 {
		return nil, ErrNotFound
	}
	grp, err := scanGroup(tx.QueryRowContext(ctx, g.store.rebind("SELECT "+groupColumns+" FROM groups WHERE id = ?"), id))
	if err != nil {
		return nil, err
	}
	all, err := g.getMembers(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	old, err := g.store.scimUserIDs(ctx, tx, scope, all)
	if err != nil {
		return nil, err
	}
	slices.Sort(old)
	name := grp.DisplayName
	grp.Members = slices.Clone(old)
	if err := change(grp); err != nil {
		return nil, err
	}
	grp.Members = slices.Compact(slices.Sorted(slices.Values(grp.Members)))
	if !strings.EqualFold(name, grp.DisplayName) {
		if err := g.refuseTwin(ctx, tx, id, grp.DisplayName); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, g.store.rebind("UPDATE groups SET display_name = ?, external_id = ? WHERE id = ?"), grp.DisplayName, grp.ExternalID, id); err != nil {
		if isUniqueViolation(err) {
			return nil, ErrAlreadyExists
		}
		return nil, err
	}
	if err := g.setSCIMMembers(ctx, tx, scope, id, old, grp.Members); err != nil {
		return nil, err
	}
	return grp, tx.Commit()
}

// setSCIMMembers moves groupID's in-scope members from old to next in tx, writing only the
// difference; next must all be in scope (ErrInvalidMember).
func (g *groupStore) setSCIMMembers(ctx context.Context, tx *sql.Tx, scope SCIMScope, groupID string, old, next []string) error {
	found, err := g.store.scimUserIDs(ctx, tx, scope, next)
	if err != nil {
		return err
	}
	if len(found) != len(next) {
		return ErrInvalidMember
	}
	now := time.Now().UTC()
	for _, id := range old {
		if !slices.Contains(next, id) {
			if _, err := tx.ExecContext(ctx, g.store.rebind("DELETE FROM group_members WHERE group_id = ? AND user_id = ?"), groupID, id); err != nil {
				return err
			}
			if err := g.store.e2ee.markGroupMemberRemovedTx(ctx, tx, groupID, id); err != nil {
				return err
			}
		}
	}
	for _, id := range next {
		if !slices.Contains(old, id) {
			if _, err := tx.ExecContext(ctx, g.store.rebind("INSERT INTO group_members (group_id, user_id) VALUES (?, ?) ON CONFLICT DO NOTHING"), groupID, id); err != nil {
				return err
			}
			if err := g.store.e2ee.queuePendingGroupMemberTx(ctx, tx, groupID, id, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// create inserts group under the group-names lock and runs then in the same transaction.
func (g *groupStore) create(ctx context.Context, group *Group, then func(*sql.Tx) error) error {
	now := time.Now().UTC()
	if group.CreatedAt.IsZero() {
		group.CreatedAt = now
	}
	if group.UpdatedAt.IsZero() {
		group.UpdatedAt = now
	}
	if group.Source == "" {
		group.Source = GroupSourceLocal
	}
	tx, err := g.store.lockedTx(ctx, "group-names")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := g.refuseTwin(ctx, tx, group.ID, group.DisplayName); err != nil {
		return err
	}
	if group.OrgID == "" {
		group.OrgID = DefaultOrg
	}
	q := g.store.rebind("INSERT INTO groups (" + groupColumns + ") VALUES (?, ?, ?, ?, ?, ?, ?)")
	if _, err := tx.ExecContext(ctx, q, group.ID, group.DisplayName, group.ExternalID, group.Source, group.CreatedAt, group.UpdatedAt, group.OrgID); err != nil {
		if isUniqueViolation(err) {
			return ErrAlreadyExists
		}
		return err
	}
	if err := then(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (g *groupStore) GroupsByExternalID(ctx context.Context, externalID, source string) ([]*Group, error) {
	rows, err := g.store.db.QueryContext(ctx, g.store.rebind("SELECT "+groupColumns+" FROM groups WHERE external_id = ? AND source = ? AND deleted_at IS NULL ORDER BY display_name"), externalID, source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Group
	for rows.Next() {
		grp, err := scanGroup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, grp)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, grp := range out {
		if grp.Members, err = g.getMembers(ctx, g.store.db, grp.ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (g *groupStore) GetGroupByName(ctx context.Context, name string) (*Group, error) {
	grp, err := scanGroup(g.store.db.QueryRowContext(ctx, g.store.rebind("SELECT "+groupColumns+" FROM groups WHERE LOWER(display_name) = LOWER(?) AND deleted_at IS NULL"), name))
	if err != nil {
		return nil, err
	}
	if grp.Members, err = g.getMembers(ctx, g.store.db, grp.ID); err != nil {
		return nil, err
	}
	return grp, nil
}

func (g *groupStore) getMembers(ctx context.Context, q queryer, groupID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, g.store.rebind("SELECT user_id FROM group_members WHERE group_id = ?"), groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var members []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		members = append(members, uid)
	}
	return members, rows.Err()
}

// UpdateGroup writes the name and external ID. The source never changes. The case-twin check
// runs only when the name changes ignoring case, so a legacy group that already shares a folded
// name with another stays updatable.
func (g *groupStore) UpdateGroup(ctx context.Context, group *Group) error {
	group.UpdatedAt = time.Now().UTC()
	tx, err := g.store.lockedTx(ctx, "group-names")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var old string
	if err := tx.QueryRowContext(ctx, g.store.rebind("SELECT display_name FROM groups WHERE id = ? AND deleted_at IS NULL"), group.ID).Scan(&old); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if strings.ToLower(old) != strings.ToLower(group.DisplayName) {
		if err := g.refuseTwin(ctx, tx, group.ID, group.DisplayName); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, g.store.rebind("UPDATE groups SET display_name = ?, external_id = ?, updated_at = ? WHERE id = ?"), group.DisplayName, group.ExternalID, group.UpdatedAt, group.ID); err != nil {
		if isUniqueViolation(err) {
			return ErrAlreadyExists
		}
		return err
	}
	return tx.Commit()
}

func (g *groupStore) DeleteGroup(ctx context.Context, id string) error {
	tx, err := g.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := g.store.lockGroupOrg(ctx, tx, id); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRowContext(ctx, g.store.rebind("SELECT COUNT(1) FROM groups WHERE id = ? AND deleted_at IS NULL"), id).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	// EE6: mark every calendar granted to this group rotate_required and mark existing calendar-group
	// wraps former (never deleting former custody wraps when E2EE key material exists). Keep
	// group_key_holders.former as-is so active members at deletion time remain distinguishable from
	// members removed prior to deletion (normal wrap queries already exclude deleted_at IS NOT NULL).
	if _, err := tx.ExecContext(ctx, g.store.rebind(`UPDATE calendars SET rotate_required = TRUE WHERE id IN (SELECT calendar_id FROM calendar_grants WHERE group_id = ?)`), id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, g.store.rebind(`UPDATE calendar_group_key_holders SET former = TRUE WHERE group_id = ?`), id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, g.store.rebind(`DELETE FROM pending_group_member_shares WHERE group_id = ?`), id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, g.store.rebind(`DELETE FROM pending_calendar_group_shares WHERE group_id = ?`), id); err != nil {
		return err
	}
	var hasE2EE int
	if err := tx.QueryRowContext(ctx, g.store.rebind(`SELECT (SELECT COUNT(1) FROM group_chain_records WHERE group_id = ?) + (SELECT COUNT(1) FROM group_keys WHERE group_id = ?) + (SELECT COUNT(1) FROM calendar_group_key_holders WHERE group_id = ?)`), id, id, id).Scan(&hasE2EE); err != nil {
		return err
	}
	if hasE2EE > 0 {
		// Tombstone the group row so former wraps, group keys and roster chains survive for EE6
		// handover while freeing the group name and clearing active memberships and grants.
		if _, err := tx.ExecContext(ctx, g.store.rebind(`DELETE FROM group_members WHERE group_id = ?`), id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, g.store.rebind(`DELETE FROM calendar_grants WHERE group_id = ?`), id); err != nil {
			return err
		}
		now := time.Now().UTC()
		if _, err := tx.ExecContext(ctx, g.store.rebind(`UPDATE groups SET deleted_at = ?, display_name = ?, external_id = '', rotate_required = TRUE, updated_at = ? WHERE id = ?`), now, "deleted:"+id, now, id); err != nil {
			return err
		}
		return tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, g.store.rebind("DELETE FROM groups WHERE id = ?"), id); err != nil {
		return err
	}
	return tx.Commit()
}

func (g *groupStore) ListGroups(ctx context.Context, offset, limit int, source string) ([]*Group, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	where, args := " WHERE deleted_at IS NULL", []any{}
	if source != "" {
		where, args = " WHERE deleted_at IS NULL AND source = ?", []any{source}
	}

	var count int
	if err := g.store.db.QueryRowContext(ctx, g.store.rebind("SELECT COUNT(1) FROM groups"+where), args...).Scan(&count); err != nil {
		return nil, 0, err
	}

	q := g.store.rebind("SELECT " + groupColumns + " FROM groups" + where + " ORDER BY display_name ASC LIMIT ? OFFSET ?")
	rows, err := g.store.db.QueryContext(ctx, q, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var groups []*Group
	for rows.Next() {
		grp, err := scanGroup(rows)
		if err != nil {
			return nil, 0, err
		}
		groups = append(groups, grp)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	for _, grp := range groups {
		if grp.Members, err = g.getMembers(ctx, g.store.db, grp.ID); err != nil {
			return nil, 0, err
		}
	}

	return groups, count, nil
}

func (g *groupStore) RemoveGroupMember(ctx context.Context, groupID, userID string) error {
	tx, err := g.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := g.store.lockGroupOrg(ctx, tx, groupID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, g.store.rebind("DELETE FROM group_members WHERE group_id = ? AND user_id = ?"), groupID, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if err := g.store.e2ee.markGroupMemberRemovedTx(ctx, tx, groupID, userID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (g *groupStore) GetUserGroups(ctx context.Context, userID string) ([]*Group, error) {
	q := g.store.rebind(`
SELECT g.id, g.display_name, g.external_id, g.source, g.created_at, g.updated_at, g.org_id
FROM groups g
JOIN group_members gm ON g.id = gm.group_id
WHERE gm.user_id = ? AND g.deleted_at IS NULL
ORDER BY g.display_name ASC
`)
	rows, err := g.store.db.QueryContext(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var groups []*Group
	for rows.Next() {
		grp, err := scanGroup(rows)
		if err != nil {
			return nil, err
		}
		groups = append(groups, grp)
	}
	return groups, rows.Err()
}

// ---------------------------------------------------------------------
// Audit Store
// ---------------------------------------------------------------------

type auditStore struct {
	store *SQLStore
}

func (a *auditStore) LogAudit(ctx context.Context, r *AuditRecord) error {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	return a.store.insertAudit(ctx, a.store.db, *r)
}

// insertAudit writes r. It joins the org of the user it names, or is a platform row (org_id
// NULL) when it names none, such as "system" or the installer (tenancy spec, Inventory).
func (s *SQLStore) insertAudit(ctx context.Context, x txQuerier, r AuditRecord) error {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	_, err := x.ExecContext(ctx, s.rebind(`INSERT INTO audit_records (user_id, action, resource, details, ip_address, created_at, org_id)
VALUES (?, ?, ?, ?, ?, ?, `+userOrg+`)`), r.UserID, r.Action, r.Resource, r.Details, r.IPAddress, r.CreatedAt, r.UserID)
	return err
}

// LogPlatformAudit writes r as a platform row (org_id NULL) although it names a user: a staff
// read of one org (tenancy spec, Admin surface), which must outlive that org's purge.
func (a *auditStore) LogPlatformAudit(ctx context.Context, r *AuditRecord) error {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	_, err := a.store.db.ExecContext(ctx, a.store.rebind(`INSERT INTO audit_records (user_id, action, resource, details, ip_address, created_at, org_id)
VALUES (?, ?, ?, ?, ?, ?, NULL)`), r.UserID, r.Action, r.Resource, r.Details, r.IPAddress, r.CreatedAt)
	return err
}

func (a *auditStore) ListAuditRecords(ctx context.Context, offset, limit int) ([]*AuditRecord, int, error) {
	return a.listAudit(ctx, "", nil, offset, limit)
}

// ListOrgAuditRecords is org's rows, or with org "" the platform rows (org_id NULL).
func (a *auditStore) ListOrgAuditRecords(ctx context.Context, org OrgID, offset, limit int) ([]*AuditRecord, int, error) {
	if org == "" {
		return a.listAudit(ctx, "WHERE org_id IS NULL", nil, offset, limit)
	}
	return a.listAudit(ctx, "WHERE org_id = ?", []any{org}, offset, limit)
}

// listAudit is the audit rows matching where (a constant) and args, newest first.
func (a *auditStore) listAudit(ctx context.Context, where string, args []any, offset, limit int) ([]*AuditRecord, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	var count int
	err := a.store.db.QueryRowContext(ctx, a.store.rebind("SELECT COUNT(1) FROM audit_records "+where), args...).Scan(&count)
	if err != nil {
		return nil, 0, err
	}

	q := a.store.rebind(`
SELECT id, user_id, action, resource, details, ip_address, created_at
FROM audit_records ` + where + `
ORDER BY created_at DESC LIMIT ? OFFSET ?
`)
	rows, err := a.store.db.QueryContext(ctx, q, append(slices.Clone(args), limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var records []*AuditRecord
	for rows.Next() {
		var r AuditRecord
		if err := rows.Scan(&r.ID, &r.UserID, &r.Action, &r.Resource, &r.Details, &r.IPAddress, &r.CreatedAt); err != nil {
			return nil, 0, err
		}
		records = append(records, &r)
	}
	return records, count, rows.Err()
}

func (a *auditStore) PruneAudit(ctx context.Context, before time.Time) error {
	// By id, which follows the time closely: the primary key finds the oldest rows, so a batch of a large
	// backlog doesn't read the whole table.
	due := `SELECT id FROM audit_records WHERE created_at < ? ORDER BY id LIMIT ?`
	if a.store.driver == "postgres" {
		due += ` FOR UPDATE SKIP LOCKED`
	}
	q := a.store.rebind(`DELETE FROM audit_records WHERE id IN (` + due + `)`)
	for {
		res, err := a.store.db.ExecContext(ctx, q, before.UTC(), cleanUpBatch)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n < int64(cleanUpBatch) {
			return err
		}
	}
}

// ---------------------------------------------------------------------
// Settings Store
// ---------------------------------------------------------------------

type settingsStore struct {
	store *SQLStore
}

func (s *settingsStore) GetSetting(ctx context.Context, key string) (string, error) {
	q := s.store.rebind("SELECT value FROM server_settings WHERE key = ?")
	var val string
	err := s.store.db.QueryRowContext(ctx, q, key).Scan(&val)
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	return val, nil
}

func (s *settingsStore) SetSetting(ctx context.Context, key, val string) error {
	if strings.HasPrefix(key, "installer.") {
		return errors.New("installer-owned setting")
	}
	now := time.Now().UTC()
	q := s.store.rebind(`INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`)
	if !strings.HasPrefix(key, "signin_") {
		_, err := s.store.db.ExecContext(ctx, q, key, val, now)
		return err
	}
	tx, err := s.store.lockedTx(ctx, "local-admins")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owned int
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM server_settings WHERE key='installer.config'").Scan(&owned); err != nil {
		return err
	}
	if owned != 0 {
		return errors.New("installer-owned sign-in setting")
	}
	if _, err = tx.ExecContext(ctx, q, key, val, now); err != nil {
		return err
	}
	if err = s.store.wake(ctx, tx, WakeSignIn); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *settingsStore) DeleteSetting(ctx context.Context, key string) error {
	if strings.HasPrefix(key, "installer.") {
		return errors.New("installer-owned setting")
	}
	q := s.store.rebind(`DELETE FROM server_settings WHERE key=?`)
	if !strings.HasPrefix(key, "signin_") {
		_, err := s.store.db.ExecContext(ctx, q, key)
		return err
	}
	tx, err := s.store.lockedTx(ctx, "local-admins")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owned int
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM server_settings WHERE key='installer.config'").Scan(&owned); err != nil {
		return err
	}
	if owned != 0 {
		return errors.New("installer-owned sign-in setting")
	}
	if _, err = tx.ExecContext(ctx, q, key); err != nil {
		return err
	}
	if err = s.store.wake(ctx, tx, WakeSignIn); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *settingsStore) GetAllSettings(ctx context.Context) (map[string]string, error) {
	rows, err := s.store.db.QueryContext(ctx, "SELECT key, value FROM server_settings")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	settings := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		settings[k] = v
	}
	return settings, rows.Err()
}

func (s *settingsStore) GetSettings(ctx context.Context, keys ...string) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	q := "SELECT key, value FROM server_settings WHERE key IN (?" + strings.Repeat(", ?", len(keys)-1) + ")"
	rows, err := s.store.db.QueryContext(ctx, s.store.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func (s *settingsStore) SetSettingIfAbsent(ctx context.Context, key, val string) (string, error) {
	if strings.HasPrefix(key, "installer.") || strings.HasPrefix(key, "signin_") {
		return "", errors.New("setting is not write-once")
	}
	// The no-op update makes RETURNING answer the stored row on a conflict.
	q := s.store.rebind(`INSERT INTO server_settings (key, value, updated_at) VALUES (?, ?, ?)
ON CONFLICT (key) DO UPDATE SET value = server_settings.value RETURNING value`)
	var stored string
	err := s.store.db.QueryRowContext(ctx, q, key, val, time.Now().UTC()).Scan(&stored)
	return stored, err
}

func (s *settingsStore) SetSettingAudited(ctx context.Context, key, val string, rec *AuditRecord) error {
	if strings.HasPrefix(key, "installer.") || strings.HasPrefix(key, "signin_") {
		return errors.New("setting is written by its own path")
	}
	tx, err := s.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`), key, val, now); err != nil {
		return err
	}
	r := *rec
	r.CreatedAt = now
	if err := s.store.insertAudit(ctx, tx, r); err != nil {
		return err
	}
	return tx.Commit()
}

func errorsIs(err, target error) bool {
	if err == nil || target == nil {
		return err == target
	}
	return err == target || strings.Contains(err.Error(), target.Error())
}
