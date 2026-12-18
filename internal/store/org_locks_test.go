package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// orgWorld is a PostgreSQL store with orgs org-0 … org-(n-1), each with owners users, every
// owner holding one calendar (cal_<org>_<i>).
func orgWorld(t testing.TB, orgs, users int, quotas string) *SQLStore {
	t.Helper()
	ctx := context.Background()
	st, err := openPostgres(ctx, pgTarget(t), 64, 64, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := st.(*SQLStore)
	var mirrored []MirroredOrg
	for o := range orgs {
		mirrored = append(mirrored, MirroredOrg{ID: OrgID(fmt.Sprintf("org-%d", o)), Status: "active", Revision: 1, Enabled: true, Quotas: quotas})
	}
	if err := s.ApplyOrgs(ctx, "org-staff", mirrored, 1); err != nil {
		t.Fatal(err)
	}
	for o := range orgs {
		for i := range users {
			id := fmt.Sprintf("%d_%d", o, i)
			u := &User{ID: "usr_" + id, Username: "u" + id, Email: "u" + id + "@example.com", Role: "user", Status: "active", SSOProvider: "local", OrgID: OrgID(fmt.Sprintf("org-%d", o))}
			if err := s.Users().CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
			if err := s.Calendars().CreateCalendar(ctx, &Calendar{ID: "cal_" + id, OwnerKind: "user", OwnerID: u.ID, Slug: "default", Name: "C"}, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	return s
}

// setObjectWriteHook runs f inside every object write, after its reads, until the test ends.
func setObjectWriteHook(t testing.TB, f func()) {
	old := beforeObjectWrite
	beforeObjectWrite = f
	t.Cleanup(func() { beforeObjectWrite = old })
}

// C1: unlimited-org writes and shrinking/deleting writes by different users in the same org share
// the org lock concurrently, while quota/pool-enforced growing writes serialize per org under the
// exclusive org lock regardless of remaining headroom — never blocking other orgs.
func TestOrgWritesDoNotWaitOnOtherOrgs(t *testing.T) {
	s := orgWorld(t, 2, 2, `{}`)
	ctx := context.Background()
	held, release := make(chan struct{}), make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	defer free() // a failed check must not leave the held write blocking the schema's cleanup
	var first atomic.Bool
	setObjectWriteHook(t, func() {
		if first.CompareAndSwap(false, true) {
			close(held)
			<-release
		}
	})
	done := make(chan error, 1)
	go func() { done <- putN(ctx, s, "cal_0_0", "held", 400) }()
	<-held

	quick, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := putN(quick, s, "cal_1_0", "other-org", 200); err != nil {
		t.Fatalf("an org-1 write waited on an org-0 write: %v", err)
	}
	// With unlimited org quota, a different user in org-0 proceeds concurrently.
	if err := putN(quick, s, "cal_0_1", "same-org", 400); err != nil {
		t.Fatalf("a second org-0 user waited on an unrelated user in an unlimited org: %v", err)
	}
	free()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Even with generous max_bytes far above 16 MiB (64 MiB), growing writes in the same org
	// serialize under the exclusive org lock while other orgs still run in parallel.
	if _, err := s.db.ExecContext(ctx, `UPDATE orgs SET quotas_json = '{"max_bytes":67108864}' WHERE id = 'org-0'`); err != nil {
		t.Fatal(err)
	}
	held2, release2 := make(chan struct{}), make(chan struct{})
	free2 := sync.OnceFunc(func() { close(release2) })
	defer free2()
	var quotaFirst atomic.Bool
	setObjectWriteHook(t, func() {
		if quotaFirst.CompareAndSwap(false, true) {
			close(held2)
			<-release2
		}
	})
	done2 := make(chan error, 1)
	go func() { done2 <- putN(ctx, s, "cal_0_0", "held-quota", 200) }()
	<-held2
	if err := putN(quick, s, "cal_1_0", "other-org-during-quota", 200); err != nil {
		t.Fatalf("an org-1 write waited on a quota-enforced org-0 write: %v", err)
	}
	short, cancel2 := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel2()
	if err := putN(short, s, "cal_0_1", "same-org-quota", 200); err == nil {
		t.Fatal("a second growing quota-enforced org-0 write did not wait for the first")
	}
	free2()
	if err := <-done2; err != nil {
		t.Fatal(err)
	}
	// Shrinking writes in the same quota-enforced org do not serialize on each other.
	held3, release3 := make(chan struct{}), make(chan struct{})
	free3 := sync.OnceFunc(func() { close(release3) })
	defer free3()
	var shrinkFirst atomic.Bool
	setObjectWriteHook(t, func() {
		if shrinkFirst.CompareAndSwap(false, true) {
			close(held3)
			<-release3
		}
	})
	done3 := make(chan error, 1)
	go func() { done3 <- putN(ctx, s, "cal_0_0", "held", 200) }()
	<-held3
	if err := putN(quick, s, "cal_0_1", "same-org", 200); err != nil {
		t.Fatalf("a shrinking org-0 write waited on another shrinking org-0 write: %v", err)
	}
	free3()
	if err := <-done3; err != nil {
		t.Fatal(err)
	}
	// The install-wide byte cap still serialises across orgs: a capped write waits for its lock.
	tx, err := s.lockedTx(ctx, totalLock)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	capped, cancel3 := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel3()
	if _, err := s.Calendars().PutObject(capped, object("cal_1_1", "capped", 200), "", false, OwnerLimits{MaxTotalBytes: 1 << 20}); err == nil {
		t.Fatal("a write under the install-wide cap did not wait for its lock")
	}
}

func TestHostedObjectWriteTimesOutWaitingForOrg(t *testing.T) {
	s := orgWorld(t, 2, 1, `{}`)
	if err := s.ServeCells([]string{"us-east-2"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	tx, err := s.lockedTx(ctx, orgLockKey("org-0"))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	var pgErr *pgconn.PgError
	if err := putN(ctx, s, "cal_0_0", "blocked", 200); !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("blocked write: %v, want PostgreSQL lock timeout (55P03)", err)
	}
	if err := putN(ctx, s, "cal_1_0", "other-org", 200); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Calendars().GetObject(ctx, "cal_0_0", "blocked"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("timed-out write left an object: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := putN(ctx, s, "cal_0_0", "blocked", 200); err != nil {
		t.Fatalf("retry after releasing lock: %v", err)
	}
}

func TestHostedTransactionTimeoutsAreLocal(t *testing.T) {
	s := orgWorld(t, 0, 0, `{}`)
	s.db.SetMaxOpenConns(1)
	ctx := context.Background()
	const query = `SELECT current_setting('lock_timeout'), current_setting('statement_timeout')`
	var lock, statement, defaultLock, defaultStatement string
	if err := s.db.QueryRowContext(ctx, query).Scan(&defaultLock, &defaultStatement); err != nil {
		t.Fatal(err)
	}
	check := func(wantLock, wantStatement string) {
		t.Helper()
		tx, err := s.beginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := tx.QueryRowContext(ctx, query).Scan(&lock, &statement); err != nil {
			t.Fatal(err)
		}
		if lock != wantLock || statement != wantStatement {
			t.Fatalf("transaction timeouts = %s, %s; want %s, %s", lock, statement, wantLock, wantStatement)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	check(defaultLock, defaultStatement)
	if err := s.ServeCells([]string{"us-east-2"}); err != nil {
		t.Fatal(err)
	}
	check("2s", "10s")
	if err := s.db.QueryRowContext(ctx, query).Scan(&lock, &statement); err != nil {
		t.Fatal(err)
	}
	if lock != defaultLock || statement != defaultStatement {
		t.Fatalf("timeouts leaked onto the pooled connection: %s, %s", lock, statement)
	}
}

// Concurrent writes by different owners of one org (no shared owner lock or calendar row) never
// take the org over max_bytes. The org_usage row each write updates, and the check after it,
// hold this on their own; the test pins it against a change to either.
func TestConcurrentOrgWritesKeepMaxBytes(t *testing.T) {
	const writers, size, limit = 12, 1000, 3500
	s := orgWorld(t, 1, writers, fmt.Sprintf(`{"max_bytes":%d}`, limit))
	ctx := context.Background()
	setObjectWriteHook(t, func() { time.Sleep(20 * time.Millisecond) })
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			err := putN(ctx, s, fmt.Sprintf("cal_0_%d", i), "e", size)
			if err == nil {
				ok.Add(1)
			} else if !errors.Is(err, ErrQuotaExceeded) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	tx, err := s.beginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	used, err := s.calendars.orgUsed(ctx, tx, "org-0")
	if err != nil {
		t.Fatal(err)
	}
	if ok.Load() != limit/size || used > limit {
		t.Fatalf("%d writes committed, org at %d bytes of %d", ok.Load(), used, limit)
	}
}

// TestConcurrentOrgWritesOutsideOldHeadroomKeepMaxBytes starts with 32 MiB remaining headroom
// (well outside the removed 16 MiB threshold) and launches 40 concurrent 1 MiB writers across
// independent owners and independent calendars in the same org. Aggregate committed usage must
// never exceed max_bytes by even 1 byte.
func TestConcurrentOrgWritesOutsideOldHeadroomKeepMaxBytes(t *testing.T) {
	const (
		writers    = 40
		writeSize  = 1 << 20 // 1 MiB
		limitBytes = 32 << 20
	)
	s := orgWorld(t, 1, writers, fmt.Sprintf(`{"max_bytes":%d}`, limitBytes))
	ctx := context.Background()
	start := make(chan struct{})
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := range writers {
		cal := fmt.Sprintf("cal_0_%d", i)
		wg.Go(func() {
			<-start
			err := putN(ctx, s, cal, "big", writeSize)
			if err == nil {
				ok.Add(1)
			} else if !errors.Is(err, ErrQuotaExceeded) {
				t.Errorf("cal %s: unexpected err %v", cal, err)
			}
		})
	}
	close(start)
	wg.Wait()

	tx, err := s.beginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	used, err := s.calendars.orgUsed(ctx, tx, "org-0")
	if err != nil {
		t.Fatal(err)
	}
	if used > limitBytes {
		t.Fatalf("aggregate org usage %d exceeded max_bytes %d (%d writes committed)", used, limitBytes, ok.Load())
	}
	if ok.Load() != limitBytes/writeSize || used != limitBytes {
		t.Fatalf("committed %d writes (%d bytes), want exactly %d writes (%d bytes)", ok.Load(), used, limitBytes/writeSize, limitBytes)
	}
	if err := checkUsage(ctx, s.db); err != nil {
		t.Fatalf("checkUsage: %v", err)
	}
}

// TestConcurrentOrgWritesOutsideOldHeadroomKeepPoolCeiling verifies the same aggregate ceiling
// invariant against storage-pool pool_ceiling (32 MiB ceiling, no static max_bytes, 40 x 1 MiB
// concurrent writers on independent owners and calendars).
func TestConcurrentOrgWritesOutsideOldHeadroomKeepPoolCeiling(t *testing.T) {
	const (
		writers    = 40
		writeSize  = 1 << 20 // 1 MiB
		limitBytes = 32 << 20
	)
	s := orgWorld(t, 1, writers, `{}`)
	ctx := context.Background()
	if err := s.Settings().SetSetting(ctx, TenancySetting, "multi"); err != nil {
		t.Fatal(err)
	}
	rep, err := s.BeginStorageReport(ctx, "org-0", limitBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyStorageGrant(ctx, "org-0", rep.Seq, limitBytes, StorageGrantTTL); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := range writers {
		cal := fmt.Sprintf("cal_0_%d", i)
		wg.Go(func() {
			<-start
			err := putN(ctx, s, cal, "big-pool", writeSize)
			if err == nil {
				ok.Add(1)
			} else if !errors.Is(err, ErrQuotaExceeded) {
				t.Errorf("cal %s: unexpected err %v", cal, err)
			}
		})
	}
	close(start)
	wg.Wait()

	tx, err := s.beginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	used, err := s.calendars.orgUsed(ctx, tx, "org-0")
	if err != nil {
		t.Fatal(err)
	}
	if used > limitBytes {
		t.Fatalf("aggregate org usage %d exceeded pool_ceiling %d (%d writes committed)", used, limitBytes, ok.Load())
	}
	if ok.Load() != limitBytes/writeSize || used != limitBytes {
		t.Fatalf("committed %d writes (%d bytes), want exactly %d writes (%d bytes)", ok.Load(), used, limitBytes/writeSize, limitBytes)
	}
	if err := checkUsage(ctx, s.db); err != nil {
		t.Fatalf("checkUsage: %v", err)
	}
}

// A single-tenant install keeps its one install-wide key.
func TestDefaultOrgKeepsTheInstallLock(t *testing.T) {
	if k := orgLockKey(DefaultOrg); k != "calendar-total" {
		t.Fatalf("default org key %q", k)
	}
	if k := orgLockKey("org-a"); k != "calendar-total:org-a" {
		t.Fatalf("org key %q", k)
	}
}

func putN(ctx context.Context, s *SQLStore, cal, name string, n int) error {
	_, err := s.Calendars().PutObject(ctx, object(cal, name, n), "", false, installLimits)
	return err
}

// BenchmarkOrgWriteContention runs 16 writers, each on its own calendar, spread over 1, 2 or 8
// orgs; each write holds its lock 5 ms (the hook stands in for planning and sealing). Under one
// global lock writes/s stays flat whatever the org count; per org it grows with it.
func BenchmarkOrgWriteContention(b *testing.B) {
	for _, orgs := range []int{1, 2, 8} {
		b.Run(fmt.Sprintf("orgs=%d", orgs), func(b *testing.B) {
			const writers = 16
			s := orgWorld(b, orgs, writers/orgs, `{}`)
			setObjectWriteHook(b, func() { time.Sleep(5 * time.Millisecond) })
			ctx := context.Background()
			var next atomic.Int64
			var wg sync.WaitGroup
			b.ResetTimer()
			start := time.Now()
			for w := range writers {
				cal := fmt.Sprintf("cal_%d_%d", w%orgs, w/orgs)
				wg.Go(func() {
					for n := next.Add(1); n <= int64(b.N); n = next.Add(1) {
						if err := putN(ctx, s, cal, fmt.Sprint(n%50), 300); err != nil {
							b.Error(err)
							return
						}
					}
				})
			}
			wg.Wait()
			b.ReportMetric(float64(b.N)/time.Since(start).Seconds(), "writes/s")
		})
	}
}
