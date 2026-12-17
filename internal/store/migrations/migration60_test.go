package migrations_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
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
