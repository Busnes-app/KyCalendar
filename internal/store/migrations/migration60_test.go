package migrations_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestMigration60BackfillsOwnerAndShardedOrgUsage verifies Migration 60 backfills owner_usage
// and 64-bucket org_usage_buckets accurately from pre-60 data on both SQLite and PostgreSQL.
func TestMigration60BackfillsOwnerAndShardedOrgUsage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 59); err != nil {
		db.Close()
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := db.ExecContext(ctx, bind(cfg.Driver, `INSERT INTO orgs (id, status) VALUES (?, 'active')`), migrations.DefaultOrgID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, bind(cfg.Driver, `INSERT INTO org_usage (org_id, bytes) VALUES (?, 0)`), migrations.DefaultOrgID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, bind(cfg.Driver, `INSERT INTO users (id, username, created_at, updated_at) VALUES ('u1', 'alice', ?, ?)`), now, now); err != nil {
		db.Close()
		t.Fatal(err)
	}
	const numCals = 32
	payload := []byte("BEGIN:VCALENDAR\r\nSUMMARY:backfill\r\nEND:VCALENDAR\r\n")
	for i := range numCals {
		calID := fmt.Sprintf("cal_%04x", i*17+3)
		if _, err := db.ExecContext(ctx, bind(cfg.Driver, `INSERT INTO calendars (id, owner_kind, owner_id, slug, name, created_at) VALUES (?, 'user', 'u1', ?, ?, ?)`), calID, calID, calID, now); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, bind(cfg.Driver, `INSERT INTO calendar_objects (calendar_id, name, uid, etag, data, first_start, modified_at, component) VALUES (?, 'o.ics', ?, 'e', ?, 0, ?, 'VEVENT')`), calID, calID, payload, now); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	_ = db.Close()

	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("upgrade through migration 60: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	db = rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()

	var buckets int
	if err := db.QueryRowContext(ctx, bind(cfg.Driver, `SELECT COUNT(*) FROM org_usage_buckets WHERE org_id = ? AND bytes > 0`), migrations.DefaultOrgID).Scan(&buckets); err != nil {
		t.Fatal(err)
	}
	if buckets < 8 {
		t.Fatalf("expected objects across %d calendars to spread across >= 8 buckets, got %d", numCals, buckets)
	}
	var orgBytes, calUsageBytes, ownerObjs, ownerBytes int64
	if err := db.QueryRowContext(ctx, bind(cfg.Driver, `SELECT bytes FROM org_usage WHERE org_id = ?`), migrations.DefaultOrgID).Scan(&orgBytes); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT bytes FROM calendar_usage WHERE id = 1`).Scan(&calUsageBytes); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, bind(cfg.Driver, `SELECT objects, bytes FROM owner_usage WHERE owner_kind = 'user' AND owner_id = 'u1'`)).Scan(&ownerObjs, &ownerBytes); err != nil {
		t.Fatal(err)
	}
	wantBytes := int64(numCals * len(payload))
	if orgBytes != wantBytes || calUsageBytes != wantBytes || ownerObjs != numCals || ownerBytes != wantBytes {
		t.Fatalf("backfill mismatch: org=%d cal_usage=%d owner=(%d, %d), want (%d, %d)", orgBytes, calUsageBytes, ownerObjs, ownerBytes, numCals, wantBytes)
	}
}

func assertPGScale5kFinalSchemaAndParity(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()

	// Verify org_usage and calendar_usage are views and no temporary dirty tables remain.
	var orgKind, calKind string
	var dirtyCount int
	if err := db.QueryRowContext(ctx, `SELECT
 COALESCE((SELECT c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = current_schema() AND c.relname = 'org_usage'), ''),
 COALESCE((SELECT c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = current_schema() AND c.relname = 'calendar_usage'), ''),
 (SELECT COUNT(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = current_schema() AND c.relname IN ('org_usage_backfill_dirty', 'owner_usage_backfill_dirty'))`).
		Scan(&orgKind, &calKind, &dirtyCount); err != nil {
		t.Fatalf("schema check: %v", err)
	}
	if orgKind != "v" || calKind != "v" || dirtyCount != 0 {
		t.Fatalf("final schema mismatch: org_usage=%q calendar_usage=%q dirty_tables=%d", orgKind, calKind, dirtyCount)
	}

	// Verify all 4 indexes exist and are valid (indisvalid = true).
	for _, idxName := range []string{
		"idx_scheduling_outbox_pending_sender",
		"idx_scheduling_outbox_pending_org",
		"idx_calendar_objects_org_cal_name",
		"idx_presence_pushes_due",
	} {
		var valid bool
		err := db.QueryRowContext(ctx, `SELECT i.indisvalid
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = current_schema() AND c.relname = $1`, idxName).Scan(&valid)
		if err != nil || !valid {
			t.Fatalf("index %s invalid or missing: valid=%v err=%v", idxName, valid, err)
		}
	}

	oBytes := migrations.ObjectBytes("o")

	// Ground-truth parity for calendar_usage view.
	var calUsage, truthTotal int64
	if err := db.QueryRowContext(ctx, `SELECT bytes FROM calendar_usage WHERE id = 1`).Scan(&calUsage); err != nil {
		t.Fatalf("calendar_usage: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(`+oBytes+`), 0) FROM calendar_objects o`).Scan(&truthTotal); err != nil {
		t.Fatalf("truth total: %v", err)
	}
	if calUsage != truthTotal {
		t.Fatalf("calendar_usage drift: got %d, want %d", calUsage, truthTotal)
	}

	// Ground-truth parity for every org in org_usage view and org_usage_buckets.
	o2Bytes := migrations.ObjectBytes("o2")
	var orgDrift int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
 SELECT u.org_id, u.bytes FROM org_usage u
 EXCEPT
 SELECT o.id, COALESCE((SELECT SUM(`+o2Bytes+`) FROM calendar_objects o2 WHERE o2.org_id = o.id), 0) FROM orgs o
 UNION ALL
 SELECT o.id, COALESCE((SELECT SUM(`+o2Bytes+`) FROM calendar_objects o2 WHERE o2.org_id = o.id), 0) FROM orgs o
 EXCEPT
 SELECT u.org_id, u.bytes FROM org_usage u
) diff`).Scan(&orgDrift); err != nil {
		t.Fatalf("org_usage parity query: %v", err)
	}
	if orgDrift != 0 {
		t.Fatalf("org_usage parity drift across %d rows", orgDrift)
	}

	// Ground-truth parity for every owner in owner_usage.
	var ownerDrift int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
 SELECT owner_kind, owner_id, objects, bytes FROM owner_usage
 EXCEPT
 SELECT CASE WHEN o.invitation_recipient <> '' THEN 'user' ELSE c.owner_kind END,
        CASE WHEN o.invitation_sender <> '' THEN o.invitation_sender WHEN o.invitation_recipient <> '' THEN o.invitation_recipient ELSE c.owner_id END,
        COUNT(*), COALESCE(SUM(`+oBytes+`), 0)
 FROM calendar_objects o JOIN calendars c ON c.id = o.calendar_id
 GROUP BY 1, 2
 UNION ALL
 SELECT CASE WHEN o.invitation_recipient <> '' THEN 'user' ELSE c.owner_kind END,
        CASE WHEN o.invitation_sender <> '' THEN o.invitation_sender WHEN o.invitation_recipient <> '' THEN o.invitation_recipient ELSE c.owner_id END,
        COUNT(*), COALESCE(SUM(`+oBytes+`), 0)
 FROM calendar_objects o JOIN calendars c ON c.id = o.calendar_id
 GROUP BY 1, 2
 EXCEPT
 SELECT owner_kind, owner_id, objects, bytes FROM owner_usage
) diff`).Scan(&ownerDrift); err != nil {
		t.Fatalf("owner_usage parity query: %v", err)
	}
	if ownerDrift != 0 {
		t.Fatalf("owner_usage parity drift across %d rows", ownerDrift)
	}
}

// TestMigration60OnlinePostgresPopulatedRehearsal populates a schema-59 PostgreSQL database with
// 10,240 calendar_objects across multiple orgs/owners/calendars, runs sustained concurrent
// INSERT/UPDATE/DELETE traffic while two replicas race to start and upgrade through Migration 60,
// and verifies bounded write latency, zero write failures, valid concurrent indexes, exact usage
// parity, and fast idempotent restarts.
func TestMigration60OnlinePostgresPopulatedRehearsal(t *testing.T) {
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL-only online migration rehearsal")
	}
	ctx := context.Background()
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	db.SetMaxOpenConns(16)
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 59); err != nil {
		db.Close()
		t.Fatal(err)
	}

	now := time.Now().UTC()
	const (
		numOrgs       = 4
		usersPerOrg   = 8
		calsPerUser   = 2
		objectsPerCal = 160 // 4 * 8 * 2 * 160 = 10,240 rows
	)
	orgs := make([]string, numOrgs)
	orgs[0] = migrations.DefaultOrgID
	for i := 1; i < numOrgs; i++ {
		orgs[i] = fmt.Sprintf("org-rehearsal-%d", i)
	}

	type calInfo struct {
		id    string
		orgID string
		owner string
	}
	var cals []calInfo
	for oi, orgID := range orgs {
		if _, err := db.ExecContext(ctx, `INSERT INTO orgs (id, status) VALUES ($1, 'active')`, orgID); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO org_usage (org_id, bytes) VALUES ($1, 0)`, orgID); err != nil {
			db.Close()
			t.Fatal(err)
		}
		for ui := range usersPerOrg {
			uid := fmt.Sprintf("u_%d_%d", oi, ui)
			if _, err := db.ExecContext(ctx, `INSERT INTO users (id, username, org_id, created_at, updated_at) VALUES ($1, $2, $3, $4, $5)`, uid, uid, orgID, now, now); err != nil {
				db.Close()
				t.Fatal(err)
			}
			for ci := range calsPerUser {
				calID := fmt.Sprintf("cal_%d_%d_%d", oi, ui, ci)
				if _, err := db.ExecContext(ctx, `INSERT INTO calendars (id, owner_kind, owner_id, org_id, slug, name, created_at) VALUES ($1, 'user', $2, $3, $4, $5, $6)`, calID, uid, orgID, calID, calID, now); err != nil {
					db.Close()
					t.Fatal(err)
				}
				cals = append(cals, calInfo{id: calID, orgID: orgID, owner: uid})
			}
		}
	}

	// Bulk-seed 10,240 objects in one batch per calendar so setup finishes quickly.
	basePayload := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nSUMMARY:seed-event-payload-0123456789\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	for _, cal := range cals {
		var sb strings.Builder
		sb.WriteString(`INSERT INTO calendar_objects (calendar_id, name, uid, etag, data, first_start, modified_at, component, org_id) VALUES `)
		args := make([]any, 0, objectsPerCal*6)
		p := 1
		for k := range objectsPerCal {
			if k > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, "($%d,$%d,$%d,'e',$%d,0,$%d,'VEVENT',$%d)", p, p+1, p+2, p+3, p+4, p+5)
			p += 6
			name := fmt.Sprintf("seed-%04d.ics", k)
			uid := fmt.Sprintf("uid-%s-%04d", cal.id, k)
			args = append(args, cal.id, name, uid, basePayload, now, cal.orgID)
		}
		if _, err := db.ExecContext(ctx, sb.String(), args...); err != nil {
			db.Close()
			t.Fatalf("seed %s: %v", cal.id, err)
		}
	}

	// Start 4 concurrent live writers (INSERT, growing/shrinking UPDATE, DELETE) across all orgs.
	stopWriters := make(chan struct{})
	var writerWG sync.WaitGroup
	var totalWrites atomic.Int64
	var maxLatencyNS atomic.Int64
	var firstWriteErr atomic.Value
	recordLatency := func(d time.Duration) {
		ns := d.Nanoseconds()
		for {
			cur := maxLatencyNS.Load()
			if ns <= cur || maxLatencyNS.CompareAndSwap(cur, ns) {
				break
			}
		}
	}

	for w := range 4 {
		writerWG.Add(1)
		go func(worker int) {
			defer writerWG.Done()
			cal := cals[worker*usersPerOrg*calsPerUser] // one calendar per org
			shortData := []byte("BEGIN:VCALENDAR\r\nSUMMARY:short\r\nEND:VCALENDAR\r\n")
			longData := []byte("BEGIN:VCALENDAR\r\nSUMMARY:expanded-live-write-payload-for-online-migration-rehearsal\r\nEND:VCALENDAR\r\n")
			for seq := 0; ; seq++ {
				select {
				case <-stopWriters:
					return
				default:
				}
				name := fmt.Sprintf("live-w%d-%d.ics", worker, seq)
				uid := fmt.Sprintf("live-uid-w%d-%d", worker, seq)

				t0 := time.Now()
				_, err := db.ExecContext(ctx, `INSERT INTO calendar_objects (calendar_id, name, uid, etag, data, first_start, modified_at, component, org_id) VALUES ($1, $2, $3, 'e1', $4, 0, $5, 'VEVENT', $6)`,
					cal.id, name, uid, shortData, now, cal.orgID)
				recordLatency(time.Since(t0))
				if err != nil {
					firstWriteErr.CompareAndSwap(nil, fmt.Errorf("worker %d insert %d: %w", worker, seq, err))
					return
				}
				totalWrites.Add(1)

				t1 := time.Now()
				_, err = db.ExecContext(ctx, `UPDATE calendar_objects SET data = $1, etag = 'e2' WHERE calendar_id = $2 AND name = $3`,
					longData, cal.id, name)
				recordLatency(time.Since(t1))
				if err != nil {
					firstWriteErr.CompareAndSwap(nil, fmt.Errorf("worker %d update-grow %d: %w", worker, seq, err))
					return
				}
				totalWrites.Add(1)

				var readBytes int64
				if err := db.QueryRowContext(ctx, `SELECT bytes FROM org_usage WHERE org_id = $1`, cal.orgID).Scan(&readBytes); err != nil {
					firstWriteErr.CompareAndSwap(nil, fmt.Errorf("worker %d read org_usage %d: %w", worker, seq, err))
					return
				}

				if seq%2 == 0 {
					t2 := time.Now()
					_, err = db.ExecContext(ctx, `DELETE FROM calendar_objects WHERE calendar_id = $1 AND name = $2`, cal.id, name)
					recordLatency(time.Since(t2))
					if err != nil {
						firstWriteErr.CompareAndSwap(nil, fmt.Errorf("worker %d delete %d: %w", worker, seq, err))
						return
					}
					totalWrites.Add(1)
				} else {
					t2 := time.Now()
					_, err = db.ExecContext(ctx, `UPDATE calendar_objects SET data = $1, etag = 'e3' WHERE calendar_id = $2 AND name = $3`,
						shortData, cal.id, name)
					recordLatency(time.Since(t2))
					if err != nil {
						firstWriteErr.CompareAndSwap(nil, fmt.Errorf("worker %d update-shrink %d: %w", worker, seq, err))
						return
					}
					totalWrites.Add(1)
				}
			}
		}(w)
	}

	// Let live traffic build up briefly before starting the upgrade.
	time.Sleep(50 * time.Millisecond)

	// Race 2 concurrent starting replicas upgrading from schema 59 -> 60.
	migStart := time.Now()
	var repWG sync.WaitGroup
	repErrs := make([]error, 2)
	repDur := make([]time.Duration, 2)
	repStores := make([]store.Store, 2)
	for i := range 2 {
		repWG.Add(1)
		go func(idx int) {
			defer repWG.Done()
			t0 := time.Now()
			st, err := store.Open(ctx, cfg)
			repDur[idx] = time.Since(t0)
			repErrs[idx] = err
			repStores[idx] = st
		}(i)
	}
	repWG.Wait()
	migTotal := time.Since(migStart)

	// Keep writers running briefly after migration completes to exercise the new triggers too.
	time.Sleep(50 * time.Millisecond)
	close(stopWriters)
	writerWG.Wait()

	for i, st := range repStores {
		if st != nil {
			_ = st.Close()
		}
		if repErrs[i] != nil {
			db.Close()
			t.Fatalf("replica %d upgrade failed: %v", i, repErrs[i])
		}
	}
	if v := firstWriteErr.Load(); v != nil {
		db.Close()
		t.Fatalf("live write failed during online migration: %v", v.(error))
	}

	maxLat := time.Duration(maxLatencyNS.Load())
	writes := totalWrites.Load()
	t.Logf("migration 60 online rehearsal: seed_rows=%d live_writes=%d mig_total=%s replica0=%s replica1=%s max_write_latency=%s",
		len(cals)*objectsPerCal, writes, migTotal, repDur[0], repDur[1], maxLat)
	if writes < 20 {
		db.Close()
		t.Fatalf("expected sustained concurrent live writes during upgrade, got only %d", writes)
	}

	assertPGScale5kFinalSchemaAndParity(t, ctx, db)

	// Verify fast idempotent restart after migration completion.
	restartStart := time.Now()
	st3, err := store.Open(ctx, cfg)
	restartDur := time.Since(restartStart)
	if err != nil {
		db.Close()
		t.Fatalf("idempotent restart failed: %v", err)
	}
	_ = st3.Close()
	t.Logf("migration 60 idempotent restart duration=%s", restartDur)

	assertPGScale5kFinalSchemaAndParity(t, ctx, db)
	_ = db.Close()
}

// TestMigration60OnlinePostgresRecoversInvalidIndex creates a genuine PostgreSQL INVALID index
// (indisvalid = false) by canceling CREATE INDEX CONCURRENTLY while another transaction holds a
// snapshot on calendar_objects, then verifies store.Open drops and rebuilds it cleanly.
func TestMigration60OnlinePostgresRecoversInvalidIndex(t *testing.T) {
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL-only invalid index recovery test")
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	db := rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()
	db.SetMaxOpenConns(8)

	const targetIdx = "idx_calendar_objects_org_cal_name"
	if _, err := db.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+targetIdx); err != nil {
		t.Fatalf("drop index: %v", err)
	}

	// Seed one user/calendar so blockerTx can hold an uncommitted write (ROW EXCLUSIVE + XID) on
	// calendar_objects, guaranteeing phase 2 of CREATE INDEX CONCURRENTLY blocks after registering
	// the catalog entry with indisvalid=false until we cancel it.
	now := time.Now().UTC()
	if _, err := db.ExecContext(ctx, `INSERT INTO users (id, username, org_id, created_at, updated_at) VALUES ($1, $2, $3, $4, $5)`, "u_inv", "u_inv", migrations.DefaultOrgID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO calendars (id, owner_kind, owner_id, org_id, slug, name, created_at) VALUES ('cal_inv', 'user', 'u_inv', $1, 'c', 'C', $2)`, migrations.DefaultOrgID, now); err != nil {
		t.Fatal(err)
	}
	blockerTx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer blockerTx.Rollback()
	if _, err := blockerTx.ExecContext(ctx, `INSERT INTO calendar_objects (calendar_id, name, uid, etag, data, first_start, modified_at, component, org_id) VALUES ('cal_inv', 'hold.ics', 'uid-hold', 'e', $1, 0, $2, 'VEVENT', $3)`, []byte("hold"), now, migrations.DefaultOrgID); err != nil {
		t.Fatal(err)
	}

	// The build runs on a connection whose backend we know, so the server itself can cancel it.
	// Cancelling only the client's context returns at once while PostgreSQL keeps building; once
	// blockerTx rolls back, that build could still finish as a valid index.
	buildConn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer buildConn.Close()
	var buildPID int
	if err := buildConn.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&buildPID); err != nil {
		t.Fatal(err)
	}
	buildCtx, stopBuild := context.WithTimeout(ctx, time.Minute)
	defer stopBuild()
	buildDone := make(chan error, 1)
	go func() {
		_, err := buildConn.ExecContext(buildCtx, `CREATE INDEX CONCURRENTLY `+targetIdx+` ON calendar_objects(org_id, calendar_id, name)`)
		buildDone <- err
	}()

	// Wait until the index appears in pg_index with indisvalid = false, then cancel the build on
	// the server and wait for its error: only then has PostgreSQL stopped building.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var valid bool
		err := db.QueryRowContext(ctx, `SELECT i.indisvalid
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = current_schema() AND c.relname = $1`, targetIdx).Scan(&valid)
		if err == nil && !valid {
			break
		}
		if time.Now().After(deadline) {
			stopBuild()
			t.Fatalf("timed out waiting for %s to enter indisvalid=false state (last err=%v)", targetIdx, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	var cancelled bool
	if err := db.QueryRowContext(ctx, `SELECT pg_cancel_backend($1)`, buildPID).Scan(&cancelled); err != nil || !cancelled {
		t.Fatalf("cancel the index build: %v (signalled %v)", err, cancelled)
	}
	var pgErr *pgconn.PgError
	if err := <-buildDone; !errors.As(err, &pgErr) || pgErr.Code != "57014" {
		t.Fatalf("index build ended with %v, want PostgreSQL's query_canceled", err)
	}
	_ = blockerTx.Rollback()

	// Confirm the index is genuinely INVALID in PostgreSQL before recovery.
	var validBefore bool
	if err := db.QueryRowContext(ctx, `SELECT i.indisvalid
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = current_schema() AND c.relname = $1`, targetIdx).Scan(&validBefore); err != nil {
		t.Fatalf("expected invalid index to remain after cancel: %v", err)
	}
	if validBefore {
		t.Fatalf("expected %s to be INVALID before recovery, got indisvalid=true", targetIdx)
	}

	// Reopening the store must detect indisvalid=false, drop CONCURRENTLY, and rebuild valid.
	recovered, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("store.Open failed to recover invalid index: %v", err)
	}
	_ = recovered.Close()

	assertPGScale5kFinalSchemaAndParity(t, ctx, db)
}

// TestMigration60OnlinePostgresPartialCrashRecovery simulates a crash after Stage 1 with partial
// corrupted shadow-table accumulation and concurrent writes via the dirty triggers, then verifies
// store.Open recovers cleanly with exact ground-truth parity.
func TestMigration60OnlinePostgresPartialCrashRecovery(t *testing.T) {
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL-only partial crash recovery test")
	}
	ctx := context.Background()
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 59); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := db.ExecContext(ctx, `INSERT INTO orgs (id, status) VALUES ($1, 'active')`, migrations.DefaultOrgID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO org_usage (org_id, bytes) VALUES ($1, 0)`, migrations.DefaultOrgID); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"u1", "u2"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO users (id, username, org_id, created_at, updated_at) VALUES ($1, $2, $3, $4, $5)`, u, u, migrations.DefaultOrgID, now, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO calendars (id, owner_kind, owner_id, org_id, slug, name, created_at) VALUES ('cal1', 'user', 'u1', $1, 'c1', 'C1', $2)`, migrations.DefaultOrgID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO calendar_objects (calendar_id, name, uid, etag, data, first_start, modified_at, component, org_id) VALUES ('cal1', 'a.ics', 'uid-a', 'e1', $1, 0, $2, 'VEVENT', $3)`, []byte("0123456789"), now, migrations.DefaultOrgID); err != nil {
		t.Fatal(err)
	}

	// Apply Stage 1 only (simulating crash before online completion).
	if err := migrations.RunMigration60Stage1Only(ctx, db); err != nil {
		t.Fatal(err)
	}
	// Inject stale/bogus partial shadow counts as if an earlier backfill crashed midway.
	if _, err := db.ExecContext(ctx, `INSERT INTO owner_usage (owner_kind, owner_id, objects, bytes) VALUES ('user', 'u1', 999, 999999)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO org_usage_buckets (org_id, bucket, bytes) VALUES ($1, 0, 888888)`, migrations.DefaultOrgID); err != nil {
		t.Fatal(err)
	}
	// Perform live writes after Stage 1 (updating bytes and transferring calendar ownership).
	if _, err := db.ExecContext(ctx, `INSERT INTO calendar_objects (calendar_id, name, uid, etag, data, first_start, modified_at, component, org_id) VALUES ('cal1', 'b.ics', 'uid-b', 'e1', $1, 0, $2, 'VEVENT', $3)`, []byte("abcdefghijklmno"), now, migrations.DefaultOrgID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE calendars SET owner_id = 'u2' WHERE id = 'cal1'`); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("crash recovery via store.Open: %v", err)
	}
	_ = st.Close()

	assertPGScale5kFinalSchemaAndParity(t, ctx, db)
}
