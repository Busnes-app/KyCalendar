package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// The restore mark tells a multi-tenant PostgreSQL database that its own backup brought back from the
// one that was running: sessions that ended work in it again and sent invitations are queued again. The
// mark is a number, the database's clock in seconds, that only goes up. It reaches the bucket after its
// commit here, so a database below the bucket's mark has lost commits. The bucket keeps it under the
// database's own random name, which a restored database still has. FirstRestoreMark goes to the bucket before the
// database takes its name, so a named database without a mark in the bucket is refused too.
const (
	restoreIDSetting   = "restore_id"
	restoreMarkSetting = "restore_mark"
)

// FirstRestoreMark comes with a database's name. Alone in the bucket it says nothing: a start that ended
// before the database had the name leaves it there.
const FirstRestoreMark = 1

// RestoreMarkInterval is how often the elected server raises the mark. A restore that goes back less
// than this may stay unnoticed, so the operator runs fence-restored-database after every one.
const RestoreMarkInterval = 4 * time.Minute

// restoreAskTimeout bounds one question to the bucket; restoreAskPause is how long a failed answer
// stands for the connections that wait for the same one.
const (
	restoreAskTimeout = 10 * time.Second
	restoreAskPause   = 2 * time.Second
)

// RestoreMarks keeps the marks outside the database (backup.RestoreMarks). cell is the install's
// storage cell and id the database's name. An error is an ErrRestoreMarks if asking again may help.
type RestoreMarks interface {
	// Highest is the highest mark of the database named id, 0 without one.
	Highest(ctx context.Context, cell, id string) (int64, error)
	// Any reports whether there is a mark of any database but a FirstRestoreMark.
	Any(ctx context.Context, cell string) (bool, error)
	Set(ctx context.Context, cell, id string, mark int64) error
}

// ErrRestoreMarks is no answer from the bucket: later there may be one, so a starting server waits for it.
// A refusal, or something that is no mark, is another error and ends the start.
var ErrRestoreMarks = errors.New("the object storage did not answer for the restore mark")

// RestoredError refuses a database that was restored and not fenced (FenceRestored), or whose mark is
// missing in the bucket (Bucket 0): then nothing tells whether it was.
type RestoredError struct{ Database, Bucket int64 }

func (e RestoredError) Error() string {
	const stop = "this database was restored from a backup and is not safe to use: "
	const run = "; stop every KyCalendar server and run fence-restored-database (docs/RESTORE.md)"
	if e.Database == 0 {
		return stop + "it has no restore mark, and the object storage has one" + run
	}
	if e.Bucket == 0 {
		return "this database's restore mark is missing in the object storage: that is the wrong bucket or prefix (KYCALENDAR_S3_*), or the mark was deleted. " +
			"With the right ones, nothing tells whether this database was restored" + run
	}
	return stop + "its last mark is from " + markTime(e.Database) + ", the object storage's from " + markTime(e.Bucket) + run
}

func markTime(mark int64) string { return time.Unix(mark, 0).UTC().Format(time.RFC3339) }

// restorePosition is what one connection says about its database.
type restorePosition struct {
	cell, id string
	mark     int64
	run      string // the database and this run of its server; a restore or a failover changes it
	fresh    bool   // it has no tables, so nothing in it can be from before
}

// restoreGuard compares the database's mark with the bucket's. The bucket is always read before the
// mark it is compared with: a mark that is in it was committed before, so a database that lost nothing
// is never below it, however many servers raise it.
type restoreGuard struct {
	marks RestoreMarks
	cell  string // until the database records its own (StorageCellSetting)
	// seen is the highest mark this process knows to be committed.
	seen atomic.Int64
	// checked is the last run that was compared with the bucket, empty the last one found without
	// tables: one that has them later in the same run, and no mark yet, is new.
	checked, empty atomic.Pointer[string]
	// turn is held while one connection asks the bucket for all that wait.
	turn     chan struct{}
	failed   error
	failedAt time.Time

	once    sync.Once
	refused chan struct{} // closed by the first refusal, which is then in refusal
	refusal RestoredError
}

func newRestoreGuard(marks RestoreMarks, cell string) *restoreGuard {
	return &restoreGuard{marks: marks, cell: cell, turn: make(chan struct{}, 1), refused: make(chan struct{})}
}

func (g *restoreGuard) refuse(database, bucket int64) error {
	err := RestoredError{database, bucket}
	g.once.Do(func() { g.refusal = err; close(g.refused) })
	return err
}

func (g *restoreGuard) isEmpty(p restorePosition) bool {
	empty := g.empty.Load()
	return p.id == "" && empty != nil && *empty == p.run
}

// sees raises seen to mark.
func (g *restoreGuard) sees(mark int64) {
	for {
		old := g.seen.Load()
		if mark <= old || g.seen.CompareAndSwap(old, mark) {
			return
		}
	}
}

// restoreRun names the database and this run of its server.
const restoreRun = `(SELECT oid::text FROM pg_database WHERE datname = current_database()) || ' ' || pg_postmaster_start_time()::text`

func (g *restoreGuard) position(ctx context.Context, c *pgx.Conn) (p restorePosition, err error) {
	get := func(key string) string {
		return `COALESCE((SELECT value FROM server_settings WHERE key = '` + key + `'), '')`
	}
	var mark string
	err = c.QueryRow(ctx, `SELECT `+get(StorageCellSetting)+`, `+get(restoreIDSetting)+`, `+get(restoreMarkSetting)+`, `+restoreRun,
		pgx.QueryExecModeExec).Scan(&p.cell, &p.id, &mark, &p.run)
	if pg := (*pgconn.PgError)(nil); errors.As(err, &pg) && pg.Code == "42P01" {
		p.fresh = true
		err = c.QueryRow(ctx, `SELECT `+restoreRun, pgx.QueryExecModeExec).Scan(&p.run)
	}
	if err != nil {
		return p, fmt.Errorf("read the restore mark: %w", err)
	}
	if p.cell == "" {
		p.cell = g.cell
	}
	if mark != "" {
		if p.mark, err = strconv.ParseInt(mark, 10, 64); err != nil {
			return p, fmt.Errorf("read the restore mark: %w", err)
		}
	}
	return p, nil
}

// compare reads the bucket, then with read the position again, and refuses a database below the
// bucket, or with a name that the bucket has no mark of. One without a name is older than every mark, so any mark
// in the bucket refuses it.
func (g *restoreGuard) compare(ctx context.Context, p restorePosition, read func(context.Context) (restorePosition, error)) (restorePosition, int64, error) {
	for {
		var bucket int64
		var marked bool
		var err error
		if p.id == "" {
			marked, err = g.marks.Any(ctx, p.cell)
		} else {
			bucket, err = g.marks.Highest(ctx, p.cell, p.id)
		}
		if err != nil {
			return p, 0, err
		}
		id := p.id
		if p, err = read(ctx); err != nil {
			return p, 0, err
		}
		switch {
		case p.id != id: // another server has just made the first mark
		case marked || p.mark < bucket || id != "" && bucket == 0:
			return p, bucket, g.refuse(p.mark, bucket)
		default:
			g.sees(p.mark)
			return p, bucket, nil
		}
	}
}

// check refuses a new connection to a restored database before anything uses it. PostgreSQL ends every
// connection to be restored, so none can miss it. The mark alone doesn't tell, as another server may
// have raised it since this one last looked: the first connection to another run of the database server
// asks the bucket, and all that open meanwhile wait for its answer. Every other one costs a statement.
//
// ponytail: a dump loaded into a running database keeps its connections; the elected server finds it at
// its next raise and the others when a connection retires. Hosted databases aren't restored that way.
func (g *restoreGuard) check(ctx context.Context, c *pgx.Conn) error {
	seen := g.seen.Load() // before the query: what was seen by now was committed by now
	p, err := g.position(ctx, c)
	if err != nil {
		return err
	}
	if p.fresh {
		g.empty.Store(&p.run)
		return nil
	}
	if p.mark < seen {
		return g.refuse(p.mark, seen)
	}
	known := func() bool { run := g.checked.Load(); return run != nil && *run == p.run }
	if known() || g.isEmpty(p) {
		return nil
	}
	select {
	case g.turn <- struct{}{}:
		defer func() { <-g.turn }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if known() {
		return nil
	}
	if g.failed != nil && time.Since(g.failedAt) < restoreAskPause {
		return g.failed
	}
	asking, cancel := context.WithTimeout(ctx, restoreAskTimeout)
	defer cancel()
	_, _, err = g.compare(asking, p, func(ctx context.Context) (restorePosition, error) { return g.position(ctx, c) })
	if ctx.Err() == nil { // a caller that gave up says nothing about the bucket
		g.failed, g.failedAt = err, time.Now()
	}
	if err == nil {
		g.checked.Store(&p.run)
	}
	return err
}

// RestoreRefused is closed when a connection or RaiseRestoreMark found that this database was restored;
// RestoreRefusal is then why. It never closes without a guard.
func (s *SQLStore) RestoreRefused() <-chan struct{} {
	if s.restore == nil {
		return nil
	}
	return s.restore.refused
}

func (s *SQLStore) RestoreRefusal() error {
	select {
	case <-s.RestoreRefused():
		return s.restore.refusal
	default:
		return nil
	}
}

// RaiseRestoreMark compares the marks and raises them, here first and then in the bucket; the first
// call gives a database its name and first mark. It does nothing without a guard (single-tenant). A
// write that reaches the bucket late lowers nothing: the highest mark counts. No connection is held while the
// bucket answers.
func (s *SQLStore) RaiseRestoreMark(ctx context.Context) error {
	g := s.restore
	if g == nil {
		return nil
	}
	read := func(ctx context.Context) (p restorePosition, err error) {
		conn, err := s.db.Conn(ctx)
		if err != nil {
			return p, err
		}
		defer conn.Close()
		err = conn.Raw(func(c any) error {
			p, err = g.position(ctx, c.(*stdlib.Conn).Conn())
			return err
		})
		return p, err
	}
	set := func(cell, id string, mark int64) error {
		writing, cancel := context.WithTimeout(ctx, restoreAskTimeout)
		defer cancel()
		return g.marks.Set(writing, cell, id, mark)
	}
	p, err := read(ctx)
	if err != nil {
		return err
	}
	bucket := int64(0)
	if !g.isEmpty(p) {
		asking, cancel := context.WithTimeout(ctx, restoreAskTimeout)
		defer cancel()
		if p, bucket, err = g.compare(asking, p, read); err != nil {
			return err // not raised: that could lift a restored database over the bucket
		}
	}
	if p.id == "" {
		id := crypto.RandomHex(16)
		if err := set(p.cell, id, FirstRestoreMark); err != nil {
			return err
		}
		// Both rows or neither: of two first servers, the second finds the first one's.
		if _, err := s.db.ExecContext(ctx, `INSERT INTO server_settings (key, value, updated_at) VALUES ('`+restoreIDSetting+`', $1, now()), ('`+restoreMarkSetting+`', $2, now()) ON CONFLICT (key) DO NOTHING`, id, strconv.Itoa(FirstRestoreMark)); err != nil {
			return err
		}
		if p, err = read(ctx); err != nil {
			return err
		}
	}
	// A database below the bucket is not raised, in the same statement. One ahead of its clock, which
	// was set back, still goes up, by one.
	var mark int64
	err = s.db.QueryRowContext(ctx, `UPDATE server_settings SET value = GREATEST(`+s.dbNow()+`, value::bigint + 1)::text, updated_at = now()
WHERE key = '`+restoreMarkSetting+`' AND value::bigint >= $1 RETURNING value::bigint`, max(bucket, p.mark)).Scan(&mark)
	if errors.Is(err, sql.ErrNoRows) {
		now, err := read(ctx)
		if err != nil {
			return err
		}
		return g.refuse(now.mark, max(bucket, p.mark))
	}
	if err != nil {
		return err
	}
	g.sees(mark)
	return set(p.cell, p.id, mark)
}
