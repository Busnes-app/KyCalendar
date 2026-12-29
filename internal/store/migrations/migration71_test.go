package migrations_test

import (
	"testing"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// Migration 71: a session from before it stays and has no phone writer; one it gets later ends with it.
func TestMigration71PhoneWritersEndWithTheirSession(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()
	if err := migrations.RunUntil(t.Context(), db, cfg.Driver, 70); err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	count := func(q string) (n int) {
		t.Helper()
		if err := db.QueryRowContext(t.Context(), q).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	exec(`INSERT INTO orgs (id, status, revision, enabled) VALUES ('org-a', 'active', 1, TRUE)`)
	exec(`INSERT INTO users (id, username, email, display_name, password_hash, role, status, created_at, updated_at, org_id) VALUES ('u1', 'u1', 'u1@example.test', '', '', 'user', 'active', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 'org-a')`)
	exec(`INSERT INTO sessions (token_hash, user_id, created_at, expires_at, hard_expires_at, native) VALUES ('s1', 'u1', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, TRUE)`)
	if err := migrations.RunUntil(t.Context(), db, cfg.Driver, 71); err != nil {
		t.Fatal(err)
	}
	if s, w := count(`SELECT COUNT(*) FROM sessions`), count(`SELECT COUNT(*) FROM native_phone_writers`); s != 1 || w != 0 {
		t.Fatalf("%d sessions, %d writers after the migration", s, w)
	}
	exec(`INSERT INTO native_phone_writers (session_id, public_key, signer_device, created_ms) VALUES ('s1', 'k', 'd', 1)`)
	exec(`DELETE FROM sessions WHERE token_hash = 's1'`)
	if w := count(`SELECT COUNT(*) FROM native_phone_writers`); w != 0 {
		t.Fatalf("%d writers left after their session", w)
	}
}
