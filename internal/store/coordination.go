package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sys/unix"
)

// CoordinationStore is what PostgreSQL replicas share beyond the data itself: rate windows,
// spent CAPTCHA salts and KyPost event IDs on database time, and single-owner locks. SQLite
// keeps the first three in process memory and never calls them; its locks are flocks.
type CoordinationStore interface {
	// TakeAttempt counts one hit in key's window and reports whether it is within limit, with
	// the window's generation (its expiry, for ReleaseAttempt) and the time left in it.
	TakeAttempt(ctx context.Context, key string, limit int, window time.Duration) (gen int64, left time.Duration, ok bool, err error)
	// ReleaseAttempt hands one hit back to the window gen, never to a newer one.
	ReleaseAttempt(ctx context.Context, key string, gen int64) error
	// AttemptHits reads key's live window without counting.
	AttemptHits(ctx context.Context, key string) (hits int, left time.Duration, err error)
	// SpendChallenge records a CAPTCHA salt until expiresMs (unix milliseconds) and reports
	// whether it was unspent.
	SpendChallenge(ctx context.Context, salt string, expiresMs int64) (bool, error)
	// RecordReplay records event ID id for window as attempt and reports whether it was new; an
	// expired record is replaced.
	RecordReplay(ctx context.Context, id, attempt string, window time.Duration) (bool, error)
	// ForgetReplay releases id so the sender's retry is accepted.
	ForgetReplay(ctx context.Context, id string) error
	// UndoReplay releases id only if attempt wrote its record: an attempt that failed with an
	// unknown outcome never releases an earlier request's record.
	UndoReplay(ctx context.Context, id, attempt string) error
	// CleanExpired deletes expired windows, salts and event IDs.
	CleanExpired(ctx context.Context) error
	// WithLock runs work as the single holder of name and reports whether it won. work's
	// context ends when ownership can no longer be proven.
	WithLock(ctx context.Context, name string, work func(context.Context) error) (bool, error)
	// Serialized runs work while holding name, waiting for another holder; SQLite runs it.
	Serialized(ctx context.Context, name string, work func(context.Context) error) error
}

// Lock bounds (variables so tests can shorten them). Acquisition is a connection checkout
// plus pg_try_advisory_lock; a probe that does not answer within probeTimeout ends ownership
// at once, without waiting for the driver to give up on the connection.
var (
	lockAcquireTimeout = 2 * time.Second
	lockProbeInterval  = time.Second
	lockProbeTimeout   = time.Second
)

// ProbeBound is the longest a lost lock goes unnoticed: one probe interval plus its timeout.
// A new owner waits longer than this before its first job.
func ProbeBound() time.Duration { return lockProbeInterval + lockProbeTimeout }

// ErrLockAcquire is a lock attempt that could not reach the database in time.
var ErrLockAcquire = errors.New("store: lock acquisition timed out")

type coordinationStore struct{ store *SQLStore }

func (s *SQLStore) Coordination() CoordinationStore { return &coordinationStore{store: s} }

// nowMillis is database time: no replica's clock defines a shared window.
func (c *coordinationStore) nowMillis() string {
	if c.store.driver == "postgres" {
		return "CAST(EXTRACT(EPOCH FROM statement_timestamp()) * 1000 AS BIGINT)"
	}
	return "CAST(unixepoch('subsec') * 1000 AS INTEGER)"
}

func (c *coordinationStore) TakeAttempt(ctx context.Context, key string, limit int, window time.Duration) (int64, time.Duration, bool, error) {
	if key == "" || len(key) > 200 || limit < 1 || window < time.Millisecond || window > 24*time.Hour {
		return 0, 0, false, errors.New("store: invalid security window")
	}
	now := c.nowMillis()
	// A full window is not touched: a refused attempt takes nothing, so it has nothing to hand
	// back, and releases of the admitted ones bring the window back to zero (H7).
	q := `INSERT INTO security_windows (key, hits, expires_at) VALUES (?, 1, ` + now + ` + ?)
ON CONFLICT (key) DO UPDATE SET
hits = CASE WHEN security_windows.expires_at <= ` + now + ` THEN 1 ELSE security_windows.hits + 1 END,
expires_at = CASE WHEN security_windows.expires_at <= ` + now + ` THEN ` + now + ` + ? ELSE security_windows.expires_at END
WHERE security_windows.expires_at <= ` + now + ` OR security_windows.hits < ?
RETURNING expires_at, expires_at - ` + now
	var gen, left int64
	ms := window.Milliseconds()
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(q), key, ms, ms, limit).Scan(&gen, &left)
	if errors.Is(err, sql.ErrNoRows) {
		_, wait, err := c.AttemptHits(ctx, key)
		return 0, wait, false, err
	}
	if err != nil {
		return 0, 0, false, err
	}
	return gen, time.Duration(left) * time.Millisecond, true, nil
}

func (c *coordinationStore) ReleaseAttempt(ctx context.Context, key string, gen int64) error {
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE security_windows SET hits = hits - 1 WHERE key = ? AND expires_at = ? AND hits > 0`), key, gen)
	return err
}

func (c *coordinationStore) AttemptHits(ctx context.Context, key string) (int, time.Duration, error) {
	var hits, left int64
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT hits, expires_at - `+c.nowMillis()+` FROM security_windows WHERE key = ? AND expires_at > `+c.nowMillis()), key).Scan(&hits, &left)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	return int(hits), time.Duration(left) * time.Millisecond, err
}

func (c *coordinationStore) SpendChallenge(ctx context.Context, salt string, expiresMs int64) (bool, error) {
	if salt == "" || len(salt) > 64 {
		return false, errors.New("store: invalid challenge salt")
	}
	res, err := c.store.db.ExecContext(ctx, c.store.rebind(`INSERT INTO spent_challenges (salt, expires_at) VALUES (?, ?) ON CONFLICT (salt) DO NOTHING`), salt, expiresMs)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (c *coordinationStore) RecordReplay(ctx context.Context, id, attempt string, window time.Duration) (bool, error) {
	if id == "" || len(id) > 200 {
		return false, errors.New("store: invalid event ID")
	}
	now := c.nowMillis()
	// Insert, or take over an expired record; a live one stays and nothing is returned.
	var q string
	if c.store.driver == "postgres" {
		// Ephemeral anti-replay window: commit asynchronously in the single-statement implicit
		// transaction so hot E2EE DPoP PUTs do not pay a second synchronous WAL fsync and
		// cross-AZ replication RTT. Placing set_config(..., true) in FROM prevents planner
		// elimination while scoping synchronous_commit=off strictly to this statement.
		q = `INSERT INTO kypost_replay (event_id, expires_at, attempt) SELECT ?, ` + now + ` + ?, ? FROM (SELECT set_config('synchronous_commit', 'off', true)) _
ON CONFLICT (event_id) DO UPDATE SET expires_at = excluded.expires_at, attempt = excluded.attempt WHERE kypost_replay.expires_at <= ` + now + `
RETURNING event_id`
	} else {
		q = `INSERT INTO kypost_replay (event_id, expires_at, attempt) VALUES (?, ` + now + ` + ?, ?)
ON CONFLICT (event_id) DO UPDATE SET expires_at = excluded.expires_at, attempt = excluded.attempt WHERE kypost_replay.expires_at <= ` + now + `
RETURNING event_id`
	}
	var got string
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(q), id, window.Milliseconds(), attempt).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (c *coordinationStore) ForgetReplay(ctx context.Context, id string) error {
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`DELETE FROM kypost_replay WHERE event_id = ?`), id)
	return err
}

func (c *coordinationStore) UndoReplay(ctx context.Context, id, attempt string) error {
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`DELETE FROM kypost_replay WHERE event_id = ? AND attempt = ?`), id, attempt)
	return err
}

const cleanExpiredBatchSize = 5000

func (c *coordinationStore) CleanExpired(ctx context.Context) error {
	now := c.nowMillis()
	for _, t := range []struct{ table, pk string }{
		{"security_windows", "key"},
		{"spent_challenges", "salt"},
		{"kypost_replay", "event_id"},
	} {
		q := fmt.Sprintf("DELETE FROM %s WHERE %s IN (SELECT %s FROM %s WHERE expires_at < %s LIMIT %d)",
			t.table, t.pk, t.pk, t.table, now, cleanExpiredBatchSize)
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			res, err := c.store.db.ExecContext(ctx, q)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil || n < cleanExpiredBatchSize {
				break
			}
		}
	}
	return nil
}

// advisoryKey names a session advisory lock in key space 3, scoped to the schema so tests and
// tenants sharing one PostgreSQL never contend. Transaction locks (lockKey) use another space.
const advisoryKey = `3, hashtext(current_schema() || ':' || $1)`

// WithLock elects one holder of name. PostgreSQL: a session advisory lock on a dedicated pgx
// connection outside the database/sql pool (so elected replicas never lose pool slots; same
// pattern as ListenWakes), closed afterwards; use a direct connection or session pooling, never
// transaction pooling. Taking it is bounded by lockAcquireTimeout. While work runs the connection
// is probed every lockProbeInterval; a probe that fails or does not answer within lockProbeTimeout
// cancels work's context. Release order: cancel, wait for work, stop the probe, close the
// connection. SQLite: a flock beside the database (host-local; a SQLite file is never shared by
// replicas).
func (c *coordinationStore) WithLock(ctx context.Context, name string, work func(context.Context) error) (bool, error) {
	if c.store.driver != "postgres" {
		return withFlock(ctx, c.store.lockPath, name, work)
	}
	acquire, cancelAcquire := context.WithTimeout(ctx, lockAcquireTimeout)
	defer cancelAcquire()
	conn, won, err := c.tryLockPGX(acquire, name)
	if err != nil || !won {
		if err != nil && acquire.Err() != nil && ctx.Err() == nil {
			err = fmt.Errorf("%w: %v", ErrLockAcquire, err)
		}
		return false, err
	}
	owned, cancel := context.WithCancelCause(ctx)
	probeDone := make(chan struct{})
	var late <-chan error // a probe ping still running when the probe stopped
	go func() {
		defer close(probeDone)
		late = probePing(owned, conn.Ping, cancel)
	}()
	defer func() { // also when work panics
		cancel(nil)
		<-probeDone
		if late == nil {
			unlockPGX(conn)
			closePGX(conn)
			return
		}
		// Avoid closing conn concurrently with an in-flight Ping.
		go func() { <-late; closePGX(conn) }()
	}()
	return true, work(owned)
}

// tryLockPGX probes lock availability on the warm pool first so standby election retries open
// zero new PostgreSQL sessions while a leader holds the lock. Only when the lock appears free
// does it dial a dedicated pgx connection outside the pool to hold the session advisory lock
// without pinning a pool slot. Both steps are bounded by ctx.
func (c *coordinationStore) tryLockPGX(ctx context.Context, name string) (*pgx.Conn, bool, error) {
	type result struct {
		conn *pgx.Conn
		won  bool
		err  error
	}
	done := make(chan result, 1)
	go func() {
		// Fast non-allocating probe on the warm pool: CASE WHEN guarantees left-to-right
		// evaluation, so a free lock is immediately released in the same statement (zero
		// lock-leak risk on pooled connections), while a held lock returns false with zero
		// new TCP/PostgreSQL sessions.
		var free bool
		err := c.store.db.QueryRowContext(ctx,
			`SELECT CASE WHEN pg_try_advisory_lock(`+advisoryKey+`) THEN pg_advisory_unlock(`+advisoryKey+`) ELSE false END`,
			name).Scan(&free)
		if err != nil {
			done <- result{err: err}
			return
		}
		if !free {
			done <- result{won: false}
			return
		}

		conn, err := pgx.Connect(ctx, c.store.dsn)
		if err != nil {
			done <- result{err: err}
			return
		}
		var won bool
		err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(`+advisoryKey+`)`, name).Scan(&won)
		done <- result{conn, won, err}
	}()
	select {
	case r := <-done:
		if r.err == nil && !r.won {
			if r.conn != nil {
				closePGX(r.conn)
			}
			return nil, false, nil
		}
		if r.err != nil {
			if r.conn != nil {
				closePGX(r.conn)
			}
			return nil, false, r.err
		}
		return r.conn, true, nil
	case <-ctx.Done():
		go func() { // whatever arrives later is closed to release any lock it acquired
			if r := <-done; r.conn != nil {
				closePGX(r.conn)
			}
		}()
		return nil, false, ctx.Err()
	}
}

// ErrOwnershipLost is the cause of an owned context the probe ended.
var ErrOwnershipLost = errors.New("store: lock ownership lost")

// probe returns the result channel of a ping still running when it stops, or nil: conn must not
// be released before that ping returns.
func probe(owned context.Context, conn *sql.Conn, cancel context.CancelCauseFunc) <-chan error {
	return probePing(owned, conn.PingContext, cancel)
}

// probePing runs pingFn every lockProbeInterval under lockProbeTimeout until owned ends or a
// ping fails, returning the result channel of a ping still running when it stops (or nil).
func probePing(owned context.Context, pingFn func(context.Context) error, cancel context.CancelCauseFunc) <-chan error {
	ticker := time.NewTicker(lockProbeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-owned.Done():
			return nil
		case <-ticker.C:
		}
		ping, stop := context.WithTimeout(owned, lockProbeTimeout)
		res := make(chan error, 1)
		go func() { res <- pingFn(ping) }()
		var err error
		var late <-chan error
		select {
		case err = <-res:
		case <-ping.Done():
			err, late = ping.Err(), res // the ping may still hold conn; res gets its one answer
		}
		stop()
		if err == nil {
			continue
		}
		if owned.Err() == nil {
			cancel(fmt.Errorf("%w: %v", ErrOwnershipLost, err))
		}
		return late
	}
}

// unlockPGX frees conn's session advisory locks on the server before conn closes, so a lock is
// free when WithLock returns; closing alone frees it only once the backend sees the disconnect.
func unlockPGX(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), lockProbeTimeout)
	defer cancel()
	_, _ = conn.Exec(ctx, `SELECT pg_advisory_unlock_all()`)
}

// closePGX closes conn with a bounded timeout so closing a stalled connection never hangs.
func closePGX(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), lockProbeTimeout)
	defer cancel()
	_ = conn.Close(ctx)
}

// discard closes conn's physical connection instead of pooling it: closing the session
// releases every lock it holds, even if an unlock would fail.
func discard(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

func (c *coordinationStore) Serialized(ctx context.Context, name string, work func(context.Context) error) error {
	if c.store.driver != "postgres" {
		return work(ctx)
	}
	conn, err := c.store.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer discard(conn)
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(`+advisoryKey+`)`, name); err != nil {
		return err
	}
	return work(ctx)
}

// withFlock holds an exclusive flock on a persistent file beside the database for name.
// Closing the descriptor (or process exit) releases it; the inode is never unlinked.
func withFlock(ctx context.Context, dbPath, name string, work func(context.Context) error) (bool, error) {
	if dbPath == "" {
		return false, errors.New("store: SQLite locks need a database file")
	}
	path := fmt.Sprintf("%s.%x.lock", dbPath, sha256.Sum256([]byte(name)))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return false, nil
		}
		return false, err
	}
	return true, work(ctx)
}

// WithSQLiteInstance holds the server-instance lock on the SQLite database at path, so a
// second server or migrate-postgres on the same file is refused. CLI deposit, export,
// restore-reset and the user commands share the file without it.
func WithSQLiteInstance(ctx context.Context, path string, work func(context.Context) error) (bool, error) {
	// A first start may come before openSQLite has made the data directory.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	canonical, err := canonicalPath(path)
	if err != nil {
		return false, err
	}
	return withFlock(ctx, canonical, "server-instance", work)
}

func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return abs, nil
}
