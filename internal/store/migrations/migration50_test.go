package migrations_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// Migration 50 (E2EE P4) is additive: existing v49 rows keep their defaults,
// calendar_account_grants enforces valid roles and cascades, pending_calendar_account_shares
// keys per version, and groups.deleted_at defaults to NULL.
func TestMigration50E2EEV2Sharing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 49); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	exec := func(q string, args ...any) error {
		_, err := db.ExecContext(ctx, bind(cfg.Driver, q), args...)
		return err
	}
	must := func(q string, args ...any) {
		t.Helper()
		if err := exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	must(`INSERT INTO orgs (id, status, seen_at) VALUES (?, 'active', 0)`, migrations.DefaultOrgID)
	must(`INSERT INTO users (id, username, created_at, updated_at) VALUES ('u1', 'alice', ?, ?)`, now, now)
	must(`INSERT INTO users (id, username, created_at, updated_at) VALUES ('u2', 'bob', ?, ?)`, now, now)
	must(`INSERT INTO groups (id, display_name, created_at, updated_at) VALUES ('g1', 'Team', ?, ?)`, now, now)
	must(`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, created_at) VALUES ('c1', 'user', 'u1', 'default', 'Mine', ?)`, now)

	if err := migrations.RunUntil(ctx, db, cfg.Driver, 50); err != nil {
		t.Fatal(err)
	}
	var delAt sql.NullTime
	if err := db.QueryRowContext(ctx, `SELECT deleted_at FROM groups WHERE id = 'g1'`).Scan(&delAt); err != nil || delAt.Valid {
		t.Fatalf("groups.deleted_at: %v %v", delAt, err)
	}
	must(`INSERT INTO calendar_account_grants (calendar_id, user_id, role, org_id) VALUES ('c1', 'u2', 'editor', ?)`, migrations.DefaultOrgID)
	if err := exec(`INSERT INTO calendar_account_grants (calendar_id, user_id, role, org_id) VALUES ('c1', 'u1', 'owner', ?)`, migrations.DefaultOrgID); err == nil {
		t.Fatal("invalid role 'owner' accepted in calendar_account_grants")
	}
	must(`INSERT INTO pending_calendar_account_shares (calendar_id, user_id, version, queued_at) VALUES ('c1', 'u2', 1, ?)`, now)
	must(`INSERT INTO pending_calendar_account_shares (calendar_id, user_id, version, queued_at) VALUES ('c1', 'u2', 2, ?)`, now)
	if err := exec(`INSERT INTO pending_calendar_account_shares (calendar_id, user_id, version, queued_at) VALUES ('c1', 'u2', 1, ?)`, now); err == nil {
		t.Fatal("duplicate (calendar_id, user_id, version) accepted in pending_calendar_account_shares")
	}
	must(`DELETE FROM calendars WHERE id = 'c1'`)
	for _, table := range []string{"calendar_account_grants", "pending_calendar_account_shares"} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s after calendar delete: %d rows (%v)", table, n, err)
		}
	}
}
