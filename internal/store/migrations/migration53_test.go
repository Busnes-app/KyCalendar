package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// Migration 53: on PostgreSQL a multi-tenant install's out-of-office rows hold no comments,
// whoever writes them (an older replica included); a single-tenant install keeps them.
func TestMigration53HostedOOONoComments(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("hosted mode is PostgreSQL only")
	}
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 52); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	must := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, bind(cfg.Driver, q), args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	must(`INSERT INTO orgs (id, status, seen_at) VALUES (?, 'active', 0)`, migrations.DefaultOrgID)
	for _, id := range []string{"u1", "u2"} {
		must(`INSERT INTO users (id, username, created_at, updated_at) VALUES (?, ?, ?, ?)`, id, id, now, now)
	}
	const ins = `INSERT INTO kypost_out_of_office (user_id, revision, away, start_at, end_at, all_day, zone, tentative, comment_local, comment_remote)
 VALUES (?, 1, TRUE, 1, 2, FALSE, '', TRUE, 'old', 'old')`
	must(ins, "u1") // written before the migration: kept until the startup scrub
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 53); err != nil {
		t.Fatal(err)
	}
	comments := func(id string) string {
		t.Helper()
		var l, r string
		if err := db.QueryRowContext(ctx, bind(cfg.Driver, `SELECT comment_local, comment_remote FROM kypost_out_of_office WHERE user_id = ?`), id).Scan(&l, &r); err != nil {
			t.Fatal(err)
		}
		return l + "|" + r
	}
	if got := comments("u1"); got != "old|old" {
		t.Fatalf("migration rewrote an existing row: %q", got)
	}
	// Single-tenant: untouched.
	must(`INSERT INTO server_settings (key, value, updated_at) VALUES ('tenancy_mode', 'single', ?)`, now)
	must(`UPDATE kypost_out_of_office SET comment_local = 'kept' WHERE user_id = 'u1'`)
	if got := comments("u1"); got != "kept|old" {
		t.Fatalf("single-tenant comments: %q", got)
	}
	// Multi-tenant: an insert and an update by any binary store empty comments.
	must(`UPDATE server_settings SET value = 'multi' WHERE key = 'tenancy_mode'`)
	must(ins, "u2")
	if got := comments("u2"); got != "|" {
		t.Fatalf("hosted insert stored %q", got)
	}
	must(`UPDATE kypost_out_of_office SET comment_local = 'late', comment_remote = 'late' WHERE user_id = 'u2'`)
	if got := comments("u2"); got != "|" {
		t.Fatalf("hosted update stored %q", got)
	}
}
