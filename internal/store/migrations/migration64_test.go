package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// TestMigration64NamesTheOrgOfEndedSignIns: an ended sign-in whose account is known gets its org, and so
// does every later one; no org deleted before has its phones told to erase.
func TestMigration64NamesTheOrgOfEndedSignIns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 63); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, bind(cfg.Driver, q), args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO orgs (id, status) VALUES ('org-a', 'deleted')`)
	exec(`INSERT INTO users (id, username, created_at, updated_at, org_id) VALUES ('u1', 'alice', ?, ?, 'org-a')`, now, now)
	for tok, user := range map[string]string{"known": "u1", "signed-out": "", "gone": "-"} {
		exec(`INSERT INTO native_session_tombstones (token_hash, expires_at, hard_expires_at, revoked, user_id) VALUES (?, ?, ?, TRUE, ?)`, tok, now, now, user)
	}
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 64); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO sessions (token_hash, user_id, created_at, expires_at, hard_expires_at, native) VALUES ('later', 'u1', ?, ?, ?, TRUE)`, now, now, now)
	exec(`DELETE FROM sessions WHERE token_hash = 'later'`)
	for tok, want := range map[string]string{"known": "org-a", "signed-out": "", "gone": "", "later": "org-a"} {
		var org string
		if err := db.QueryRowContext(ctx, bind(cfg.Driver, `SELECT org_id FROM native_session_tombstones WHERE token_hash = ?`), tok).Scan(&org); err != nil || org != want {
			t.Errorf("%s: org %q (%v), want %q", tok, org, err, want)
		}
	}
	var erase int
	if err := db.QueryRowContext(ctx, `SELECT erase_phones FROM orgs WHERE id = 'org-a'`).Scan(&erase); err != nil || erase != 0 {
		t.Errorf("erase_phones %d (%v), want 0", erase, err)
	}
}
