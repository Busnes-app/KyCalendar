package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func TestMigration55PreservesLegacySlot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 54); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, bind(cfg.Driver, query), args...); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	exec("INSERT INTO orgs (id, status, seen_at) VALUES (?, 'active', 0)", migrations.DefaultOrgID)
	exec("INSERT INTO users (id, username, created_at, updated_at) VALUES ('member', 'member', ?, ?)", now, now)
	exec(`INSERT INTO key_slots (user_id, slot_id, kind, wrapped, params, created_at, last_used_at, public_key, account_wrap, account_key_version, account_wrap_record)
VALUES ('member', 'old', 'recovery', ?, 'params', ?, ?, ?, ?, 7, ?)`, []byte("wrapped"), now, now, []byte("public"), []byte("wrap"), []byte("record"))
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 55); err != nil {
		t.Fatal(err)
	}
	var count int
	query := bind(cfg.Driver, `SELECT COUNT(*) FROM key_slots WHERE user_id = 'member' AND slot_id = 'old' AND kind = 'recovery'
AND wrapped = ? AND params = 'params' AND created_at = ? AND last_used_at = ? AND public_key = ? AND account_wrap = ?
AND account_key_version = 7 AND account_wrap_record = ?`)
	if err := db.QueryRowContext(ctx, query, []byte("wrapped"), now, now, []byte("public"), []byte("wrap"), []byte("record")).Scan(&count); err != nil || count != 1 {
		t.Fatalf("legacy slot after migration: matches=%d err=%v", count, err)
	}
	exec(`INSERT INTO key_slots (user_id, slot_id, kind, wrapped, created_at) VALUES ('member', 'keyring', 'keyring', ?, ?)`, []byte("envelope"), now)
	exec("DELETE FROM users WHERE id = 'member'")
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM key_slots").Scan(&count); err != nil || count != 0 {
		t.Fatalf("slot deletion cascade: remaining=%d err=%v", count, err)
	}
}
