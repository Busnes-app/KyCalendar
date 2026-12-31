package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func markedDB(t *testing.T) config.DatabaseConfig {
	t.Helper()
	if os.Getenv("KY_TEST_POSTGRES_DSN") == "" {
		t.Skip("PostgreSQL only: set KY_TEST_POSTGRES_DSN")
	}
	return testdb.Migrated(t)
}

// guarded opens cfg as a multi-tenant server does, and raises the mark.
func guarded(t *testing.T, cfg config.DatabaseConfig, marks store.RestoreMarks) store.Store {
	t.Helper()
	st, err := store.OpenGuarded(t.Context(), cfg, marks, "cell-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.RaiseRestoreMark(t.Context()); err != nil {
		t.Fatal(err)
	}
	return st
}

// used is a multi-tenant database with one customer that ran, marked and closed.
func used(t *testing.T, marks store.RestoreMarks) config.DatabaseConfig {
	t.Helper()
	cfg := markedDB(t)
	st := guarded(t, cfg, marks)
	if err := st.RecordTenancy(t.Context(), true, "org-staff", []string{"cell-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyOrgs(t.Context(), "org-staff", []store.MirroredOrg{{ID: "org-a", Status: "active", Revision: 1, Enabled: true, Quotas: `{}`, HomeRegion: "cell-1"}}, 1); err != nil {
		t.Fatal(err)
	}
	st.Close()
	return cfg
}

func setting(t *testing.T, cfg config.DatabaseConfig, key string) string {
	t.Helper()
	var v string
	query(t, cfg, `SELECT COALESCE((SELECT value FROM server_settings WHERE key = '`+key+`'), '')`, &v)
	return v
}

func query(t *testing.T, cfg config.DatabaseConfig, q string, into ...any) {
	t.Helper()
	db, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if len(into) == 0 {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := db.QueryRow(q).Scan(into...); err != nil {
		t.Fatal(err)
	}
}

func refused(t *testing.T, err error) {
	t.Helper()
	if r := (store.RestoredError{}); !errors.As(err, &r) {
		t.Fatalf("got %v, want a RestoredError", err)
	}
}

// The mark goes up here and in the bucket, also when the database's clock was set back, and a server
// that starts on a database that lost nothing is not refused.
func TestRestoreMarkGoesUp(t *testing.T) {
	t.Parallel()
	cfg, marks := markedDB(t), testdb.NewMarks()
	st := guarded(t, cfg, marks)
	id, first := setting(t, cfg, "restore_id"), setting(t, cfg, "restore_mark")
	if at := marks.All()["cell-1/"+id]; id == "" || fmt.Sprint(at) != first || time.Since(time.Unix(at, 0)).Abs() > time.Minute {
		t.Fatalf("first mark %q of %q, bucket %v", first, id, marks.All())
	}
	ahead := time.Now().Add(time.Hour).Unix()
	query(t, cfg, fmt.Sprintf(`UPDATE server_settings SET value = '%d' WHERE key = 'restore_mark'`, ahead))
	if err := st.RaiseRestoreMark(t.Context()); err != nil {
		t.Fatal(err)
	}
	if at := marks.All(); len(at) != 1 || at["cell-1/"+id] != ahead+1 {
		t.Fatalf("bucket %v, want %d", at, ahead+1)
	}
	guarded(t, cfg, marks)
	if err := st.RestoreRefusal(); err != nil {
		t.Fatal(err)
	}
}

// Two servers that start at once on a new database give it one name, and both go on.
func TestTwoFirstServersAgreeOnTheRestoreMark(t *testing.T) {
	t.Parallel()
	cfg, marks := markedDB(t), testdb.NewMarks()
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Go(func() {
			st, err := store.OpenGuarded(t.Context(), cfg, marks, "cell-1")
			if err == nil {
				defer st.Close()
				err = st.RaiseRestoreMark(t.Context())
			}
			errs[i] = err
		})
	}
	wg.Wait()
	id, above := setting(t, cfg, "restore_id"), 0
	for _, mark := range marks.All() { // the others' first marks stay
		if mark > store.FirstRestoreMark {
			above++
		}
	}
	if err := errors.Join(errs...); err != nil || above != 1 || fmt.Sprint(marks.All()["cell-1/"+id]) != setting(t, cfg, "restore_mark") {
		t.Fatalf("%v, marks %v", err, marks.All())
	}
}

// A start that ends after its first mark reached the bucket, and before the database had its name, shuts nobody
// out; the next one names the database.
func TestAStartThatEndedAfterTheFirstMark(t *testing.T) {
	t.Parallel()
	cfg, marks := markedDB(t), testdb.NewMarks()
	query(t, cfg, `CREATE FUNCTION no() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE EXCEPTION ''no''; END'`)
	query(t, cfg, `CREATE TRIGGER no BEFORE INSERT ON server_settings FOR EACH ROW WHEN (NEW.key = 'restore_id') EXECUTE FUNCTION no()`)
	st, err := store.OpenGuarded(t.Context(), cfg, marks, "cell-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RaiseRestoreMark(t.Context()); err == nil || len(marks.All()) != 1 || setting(t, cfg, "restore_id") != "" {
		t.Fatalf("%v, marks %v, want the first mark in the bucket only", err, marks.All())
	}
	st.Close()
	query(t, cfg, `DROP TRIGGER no ON server_settings`)
	guarded(t, cfg, marks)
}

// A named database without a mark in the bucket is refused, with what to look at: the marks were deleted, or
// this is another bucket or prefix. A server that runs finds it at its next raise. The fence writes a new mark.
func TestAMissingMarkIsRefused(t *testing.T) {
	t.Parallel()
	marks := testdb.NewMarks()
	cfg := used(t, marks)
	st := guarded(t, cfg, marks)
	before := setting(t, cfg, "restore_mark")
	marks.Clear()
	refused(t, st.RaiseRestoreMark(t.Context()))
	st.Close()
	_, err := store.OpenGuarded(t.Context(), cfg, marks, "cell-1")
	refused(t, err)
	if !strings.Contains(err.Error(), "KYCALENDAR_S3_") || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("doesn't say what is wrong: %v", err)
	}
	if len(marks.All()) != 0 || setting(t, cfg, "restore_mark") != before {
		t.Fatal("a refused start wrote a mark")
	}
	if r, err := store.ReadRestored(t.Context(), cfg, marks, "cell-1", fenceApp); err != nil || !r.Missing {
		t.Fatalf("report: %+v %v", r, err)
	}
	if done, err := fence(t, cfg, marks, "r1"); err != nil || !done {
		t.Fatal(done, err)
	}
	guarded(t, cfg, marks)
}

// RaiseRestoreMark waits for the bucket without a connection of the pool: requests need them meanwhile.
func TestRaisingTheMarkHoldsNoConnection(t *testing.T) {
	t.Parallel()
	marks := &busyMarks{Marks: testdb.NewMarks()}
	st := guarded(t, markedDB(t), marks)
	db, _ := store.DBForTest(st)
	db.SetMaxOpenConns(1)
	marks.during = func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err := st.Settings().GetSetting(ctx, "restore_id")
		return err
	}
	if err := st.RaiseRestoreMark(t.Context()); err != nil || marks.calls != 2 {
		t.Fatalf("%v after %d questions", err, marks.calls)
	}
}

// busyMarks does something while the bucket is asked.
type busyMarks struct {
	*testdb.Marks
	during func() error
	calls  int
}

func (b *busyMarks) wait() error {
	if b.during == nil {
		return nil
	}
	b.calls++
	return b.during()
}

func (b *busyMarks) Highest(ctx context.Context, cell, id string) (int64, error) {
	if err := b.wait(); err != nil {
		return 0, err
	}
	return b.Marks.Highest(ctx, cell, id)
}

func (b *busyMarks) Set(ctx context.Context, cell, id string, mark int64) error {
	if err := b.wait(); err != nil {
		return err
	}
	return b.Marks.Set(ctx, cell, id, mark)
}

// A database with less than the bucket's mark was restored: no server opens it, and a server that was
// running notices at its next connection and says so, also when it hasn't raised the mark since.
func TestARestoredDatabaseIsRefused(t *testing.T) {
	t.Parallel()
	marks := testdb.NewMarks()
	cfg := used(t, marks)
	restore := testdb.Backup(t, cfg)
	idle, err := store.OpenGuarded(t.Context(), cfg, marks, "cell-1")
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	running := guarded(t, cfg, marks) // raises the mark, which the idle one doesn't know
	restore()
	for name, st := range map[string]store.Store{"the server that raises the mark": running, "another server": idle} {
		refused(t, testdb.UntilConnected(func() error {
			_, err := st.Settings().GetSetting(t.Context(), "restore_id")
			return err
		}))
		select {
		case <-st.RestoreRefused():
			refused(t, st.RestoreRefusal())
		default:
			t.Fatalf("%s goes on", name)
		}
		if err := st.RaiseRestoreMark(t.Context()); err == nil {
			t.Fatalf("%s raised the mark", name)
		}
	}
	if _, err := store.OpenGuarded(t.Context(), cfg, marks, "cell-1"); err == nil || !strings.Contains(err.Error(), "fence-restored-database") {
		t.Fatalf("a start on a restored database: %v", err)
	}
}

// The raise itself finds a restore that no new connection has shown: the mark of a database that a dump
// was loaded into is below the bucket's, and stays there.
func TestRaisingTheMarkRefusesARestoredDatabase(t *testing.T) {
	t.Parallel()
	marks := testdb.NewMarks()
	cfg := used(t, marks)
	st := guarded(t, cfg, marks)
	query(t, cfg, `UPDATE server_settings SET value = '100' WHERE key = 'restore_mark'`)
	refused(t, st.RaiseRestoreMark(t.Context()))
	if v := setting(t, cfg, "restore_mark"); v != "100" || st.RestoreRefusal() == nil {
		t.Fatalf("mark %s, refusal %v", v, st.RestoreRefusal())
	}
}

// Without a restart too, a new connection that finds less than this server has seen is refused, and
// the bucket isn't needed for that.
func TestANewConnectionFindsALowerMark(t *testing.T) {
	t.Parallel()
	marks := testdb.NewMarks()
	cfg := used(t, marks)
	st := guarded(t, cfg, marks)
	marks.Fail(errors.New("down"))
	query(t, cfg, `UPDATE server_settings SET value = '100' WHERE key = 'restore_mark'`)
	query(t, cfg, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()`)
	refused(t, testdb.UntilConnected(func() error {
		_, err := st.Settings().GetSetting(t.Context(), "restore_id")
		return err
	}))
}

// A database from before the first mark has no name. Beside a bucket with marks it was restored; beside
// an empty one it is an install that has just been updated.
func TestADatabaseWithoutAMark(t *testing.T) {
	t.Parallel()
	marks := testdb.NewMarks()
	cfg := markedDB(t)
	if err := marks.Set(t.Context(), "cell-1", "older", 5); err != nil {
		t.Fatal(err)
	}
	_, err := store.OpenGuarded(t.Context(), cfg, marks, "cell-1")
	refused(t, err)
	st, err := store.OpenGuarded(t.Context(), cfg, marks, "cell-2")
	if err != nil {
		t.Fatalf("another cell's mark counted: %v", err)
	}
	st.Close()
	guarded(t, cfg, testdb.NewMarks())
}

// An empty database is new, whatever the bucket holds: it gets its tables and a mark of its own.
func TestANewDatabaseBesideAnOldBucket(t *testing.T) {
	t.Parallel()
	markedDB(t)
	marks := testdb.NewMarks()
	if err := marks.Set(t.Context(), "cell-1", "older", 5); err != nil {
		t.Fatal(err)
	}
	guarded(t, testdb.Config(t), marks)
	if len(marks.All()) != 2 {
		t.Fatalf("marks %v", marks.All())
	}
}

// Without an answer from the bucket a server doesn't start, and a running one goes on: it asks only
// about another database, and all its connections together ask once.
func TestRestoreMarkWithoutTheBucket(t *testing.T) {
	t.Parallel()
	marks := testdb.NewMarks()
	cfg := used(t, marks)
	cfg.MaxOpenConns, cfg.MaxIdleConns = 4, 1
	st := guarded(t, cfg, marks)
	asked, down := marks.Asked(), errors.New("bucket down")
	marks.Fail(down)
	if _, err := store.OpenGuarded(t.Context(), cfg, marks, "cell-1"); !errors.Is(err, down) {
		t.Fatalf("a start without the bucket: %v", err)
	}
	asked++
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := st.Settings().GetSetting(context.Background(), "restore_id"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := marks.Asked(); n != asked {
		t.Errorf("new connections to the same database asked %d times", n-asked)
	}
	before := setting(t, cfg, "restore_mark")
	if err := st.RaiseRestoreMark(t.Context()); !errors.Is(err, down) || st.RestoreRefusal() != nil {
		t.Fatalf("raise: %v, refusal %v", err, st.RestoreRefusal())
	}
	if after := setting(t, cfg, "restore_mark"); after != before {
		t.Fatal("raised without an answer")
	}
}

// Stores of single-tenant installs have no mark.
func TestNoRestoreMarkWithoutAGuard(t *testing.T) {
	t.Parallel()
	st, err := store.Open(t.Context(), testdb.Seeded(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.RaiseRestoreMark(t.Context()); err != nil || st.RestoreRefused() != nil || st.RestoreRefusal() != nil {
		t.Fatal(err)
	}
	if _, err := st.Settings().GetSetting(t.Context(), "restore_id"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("named: %v", err)
	}
}

const fenceApp = "kycalendar-fence-test"

func others(who string) error {
	if who == "" {
		return nil
	}
	return store.ErrOthersConnected
}

func fence(t *testing.T, cfg config.DatabaseConfig, marks store.RestoreMarks, name string) (bool, error) {
	t.Helper()
	return store.FenceRestored(t.Context(), cfg, marks, "cell-1", fenceApp, store.RestoredFence{Restore: name, Reason: "test"}, others)
}

// The fence ends what a restore brought back, passes every earlier storage report and lifts the mark
// over the bucket's, so that servers start again. The report before it changes nothing.
func TestFenceRestoredDatabase(t *testing.T) {
	t.Parallel()
	marks := testdb.NewMarks()
	cfg := used(t, marks)
	query(t, cfg, `UPDATE orgs SET pool_seq = 7, pool_stale_seq = 9, pool_inflight = TRUE WHERE id = 'org-a'`)
	query(t, cfg, `INSERT INTO security_windows (key, hits, expires_at) VALUES ('w', 1, 9000000000000)`)
	// One organization's numbers ran ahead of the clock.
	const ahead = int64(9_000_000_000_000_000)
	query(t, cfg, `INSERT INTO orgs (id, status, revision, enabled, pool_seq, pool_stale_seq) VALUES ('org-b', 'active', 1, TRUE, 5, 9000000000000000)`)
	// Two sign-ins, one of them idle for too long and only kept.
	st := guarded(t, cfg, marks)
	u, now := &store.User{ID: "u", Username: "u", Role: "user", Status: "active", OrgID: "org-a"}, time.Now().UTC()
	if err := st.Users().CreateUser(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	for token, idle := range map[string]time.Duration{"live": time.Hour, "idle": -time.Hour} {
		if err := st.Sessions().CreateSession(t.Context(), &store.Session{TokenHash: token, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(idle), HardExpiresAt: now.Add(9 * time.Hour)}, u.Credentials()); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Sessions().CleanExpiredSessions(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n, err := store.RowCountForTest(st, "sessions", "TRUE"); err != nil || n != 2 {
		t.Fatalf("%d sessions (%v), want both", n, err)
	}
	st.Close()
	restore := testdb.Backup(t, cfg)
	id := setting(t, cfg, "restore_id")
	if err := marks.Set(t.Context(), "cell-1", id, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	restore()

	audit := func() (n int) {
		query(t, cfg, `SELECT COUNT(*) FROM audit_records WHERE action IN ('platform.restore_fenced', 'system.restore_reset')`, &n)
		return n
	}
	before := setting(t, cfg, "restore_mark")
	// Without any audit record the settings still date the last write; a newer record wins.
	query(t, cfg, `DELETE FROM audit_records`)
	query(t, cfg, `UPDATE server_settings SET updated_at = '2020-01-01Z'`)
	query(t, cfg, `UPDATE server_settings SET updated_at = '2020-01-02Z' WHERE key = 'restore_mark'`)
	for _, year := range []string{"2020", "2021"} {
		if r, err := store.ReadRestored(t.Context(), cfg, marks, "cell-1", fenceApp); err != nil || !strings.HasPrefix(r.LastWrite, year+"-01-0") {
			t.Fatalf("last write %q (%v), want %s", r.LastWrite, err, year)
		}
		query(t, cfg, `INSERT INTO audit_records (action, created_at) VALUES ('t.newer', '2021-01-03Z')`)
	}
	r, err := store.ReadRestored(t.Context(), cfg, marks, "cell-1", fenceApp)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Behind() || r.Customers != 2 || r.Schema != r.Known || r.Others != "" || r.Last != nil || r.Tenancy != (store.Tenancy{Multi: true, Staff: "org-staff", Cell: "cell-1"}) || len(r.Ends) == 0 {
		t.Fatalf("report %+v", r)
	}
	if r.Ends[0] != "1 sign-ins" {
		t.Fatalf("the report counts %q, want the live sign-in", r.Ends[0])
	}
	if setting(t, cfg, "restore_mark") != before || audit() != 0 {
		t.Fatal("the report changed the database")
	}

	if done, err := fence(t, cfg, marks, "r1"); err != nil || !done {
		t.Fatalf("fence: %t %v", done, err)
	}
	var seq, stale int64
	var inflight, orgStale bool
	var windows int
	query(t, cfg, `SELECT pool_seq, pool_stale_seq, pool_inflight, status = 'stale', (SELECT COUNT(*) FROM security_windows) FROM orgs WHERE id = 'org-a'`, &seq, &stale, &inflight, &orgStale, &windows)
	if time.Since(time.UnixMilli(seq)).Abs() > time.Minute || stale != 0 || inflight || !orgStale || windows != 0 || audit() != 2 {
		t.Fatalf("after the fence: seq %d stale %d inflight %t org stale %t windows %d audit %d", seq, stale, inflight, orgStale, windows, audit())
	}
	var past int64
	if query(t, cfg, `SELECT pool_seq FROM orgs WHERE id = 'org-b'`, &past); past < ahead {
		t.Fatalf("org-b reports from %d, below %d", past, ahead)
	}
	if setting(t, cfg, "restore_id") != id || fmt.Sprint(marks.All()["cell-1/"+id]) != setting(t, cfg, "restore_mark") {
		t.Fatalf("marks %v, here %s", marks.All(), setting(t, cfg, "restore_mark"))
	}
	// The same command again, before a server used the database, is done already.
	if done, err := fence(t, cfg, marks, "r1"); err != nil || done || audit() != 2 {
		t.Fatalf("again: %t %v", done, err)
	}
	// After that the name stands for an earlier restore: this may be a later one of a newer backup.
	guarded(t, cfg, marks).Close()
	if done, err := fence(t, cfg, marks, "r1"); !errors.Is(err, store.ErrFenceUsed) || done {
		t.Fatalf("used since: %t %v", done, err)
	}
	if done, err := fence(t, cfg, marks, "r2"); err != nil || !done {
		t.Fatalf("the next restore: %t %v", done, err)
	}
}

// A database that was fenced, backed up at once and restored later carries the fence's name and mark;
// the bucket's higher mark tells it from one that is fenced.
func TestABackupOfAFencedDatabaseIsNotFenced(t *testing.T) {
	t.Parallel()
	marks := testdb.NewMarks()
	cfg := used(t, marks)
	if done, err := fence(t, cfg, marks, "r1"); err != nil || !done {
		t.Fatal(done, err)
	}
	restore := testdb.Backup(t, cfg)
	guarded(t, cfg, marks).Close()
	restore()
	if done, err := fence(t, cfg, marks, "r1"); !errors.Is(err, store.ErrFenceUsed) || done {
		t.Fatalf("%t %v", done, err)
	}
}

// While a server or anything else is connected the fence changes nothing, not even an older schema, which that
// server still uses. Nor does any other refusal.
func TestFenceRefusesWhileOthersAreConnected(t *testing.T) {
	t.Parallel()
	marks := testdb.NewMarks()
	cfg := used(t, marks)
	mark := setting(t, cfg, "restore_mark")
	st, err := store.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	var latest int
	schema := func() (n int) {
		query(t, cfg, `SELECT MAX(version) FROM schema_migrations`, &n)
		return n
	}
	latest = schema()
	query(t, cfg, `DELETE FROM schema_migrations WHERE version = `+fmt.Sprint(latest))
	older := schema()
	if done, err := fence(t, cfg, marks, "r1"); !errors.Is(err, store.ErrOthersConnected) || done {
		t.Fatalf("%t %v", done, err)
	}
	r, err := store.ReadRestored(t.Context(), cfg, marks, "cell-1", fenceApp)
	if err != nil || r.Others == "" {
		t.Fatalf("report: %q %v", r.Others, err)
	}
	st.Close()
	marks.Fail(errors.New("down"))
	if _, err := fence(t, cfg, marks, "r1"); err == nil {
		t.Fatal("fenced without the bucket")
	}
	marks.Fail(nil)
	record, _ := json.Marshal(store.RestoredFence{Restore: "r1", Mark: 1})
	query(t, cfg, `INSERT INTO server_settings (key, value, updated_at) VALUES ('restored_database', '`+string(record)+`', now())`)
	if _, err := fence(t, cfg, marks, "r1"); !errors.Is(err, store.ErrFenceUsed) {
		t.Fatalf("used before: %v", err)
	}
	if setting(t, cfg, "restore_mark") != mark || setting(t, cfg, "restored_database") != string(record) || older >= latest || schema() != older {
		t.Fatalf("changed: schema %d, was %d", schema(), older)
	}
}

// The fence is one transaction. Its mark reaches the bucket before the commit: one that ends in between leaves
// a database that no server starts on, and the same command finishes it.
func TestFenceAndTheBucket(t *testing.T) {
	t.Parallel()
	marks := testdb.NewMarks()
	cfg := used(t, marks)
	if done, err := store.FenceRestored(t.Context(), cfg, putFails{marks}, "cell-1", fenceApp, store.RestoredFence{Restore: "r1", Reason: "test"}, others); err == nil || done || setting(t, cfg, "restored_database") != "" {
		t.Fatalf("fenced without a mark in the bucket: %t %v", done, err)
	}
	resets := func() (n int) {
		query(t, cfg, `SELECT COUNT(*) FROM audit_records WHERE action = 'system.restore_reset'`, &n)
		return n
	}
	query(t, cfg, `CREATE FUNCTION no() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE EXCEPTION ''no''; END'`)
	for _, at := range []struct {
		trigger string
		starts  bool
	}{
		{`CREATE TRIGGER no BEFORE UPDATE OF pool_seq ON orgs FOR EACH ROW EXECUTE FUNCTION no()`, true},
		{`CREATE CONSTRAINT TRIGGER no AFTER UPDATE OF pool_seq ON orgs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION no()`, false}, // the commit itself
	} {
		query(t, cfg, at.trigger)
		if done, err := fence(t, cfg, marks, "r1"); err == nil || done || resets() != 0 || setting(t, cfg, "restored_database") != "" {
			t.Fatalf("half a fence: %t %v, %d resets", done, err, resets())
		}
		st, err := store.OpenGuarded(t.Context(), cfg, marks, "cell-1")
		if err == nil {
			st.Close()
		}
		if (err == nil) != at.starts {
			t.Fatalf("a start after %s: %v", at.trigger, err)
		}
		query(t, cfg, `DROP TRIGGER no ON orgs`)
	}
	if done, err := fence(t, cfg, marks, "r1"); err != nil || !done {
		t.Fatal(done, err)
	}
	guarded(t, cfg, marks)
}

type putFails struct{ store.RestoreMarks }

func (putFails) Set(context.Context, string, string, int64) error { return errors.New("down") }

func TestFenceName(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"", "  ", "a\nb", "a\x7f", strings.Repeat("a", 201)} {
		if _, err := store.FenceName(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if v, err := store.FenceName(" 20261224-010203F "); err != nil || v != "20261224-010203F" {
		t.Error(v, err)
	}
}
