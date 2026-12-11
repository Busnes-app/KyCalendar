package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// Migration 54: records hard_expires_at on sessions. Single-tenant installs (SQLite and
// PostgreSQL) keep every session's existing expires_at unchanged; multi-tenant PostgreSQL
// clamps pre-existing sessions to 24 h hard / 8 h idle (1 h for export-only) without extending
// shorter or already-expired rows.
func TestMigration54SessionHardExpires(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)

	runMode := func(t *testing.T, multi bool) {
		t.Helper()
		subCfg := testdb.Config(t)
		db := rawOpen(t, subCfg.Driver, subCfg.DSN)
		defer db.Close()
		if err := migrations.RunUntil(ctx, db, subCfg.Driver, 53); err != nil {
			t.Fatal(err)
		}
		must := func(q string, args ...any) {
			t.Helper()
			if _, err := db.ExecContext(ctx, bind(subCfg.Driver, q), args...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		now := time.Now().UTC().Truncate(time.Second)
		mode := "single"
		if multi {
			mode = "multi"
		}
		must(`INSERT INTO server_settings (key, value, updated_at) VALUES ('tenancy_mode', ?, ?)`, mode, now)
		must(`INSERT INTO orgs (id, status, seen_at) VALUES (?, 'active', 0)`, migrations.DefaultOrgID)
		must(`INSERT INTO users (id, username, created_at, updated_at) VALUES ('u1', 'alice', ?, ?)`, now, now)

		sevenDay := now.Add(7 * 24 * time.Hour)
		fourHour := now.Add(4 * time.Hour)
		halfHour := now.Add(30 * time.Minute)
		expired := now.Add(-time.Hour)

		ins := `INSERT INTO sessions (token_hash, user_id, created_at, expires_at, export_only) VALUES (?, 'u1', ?, ?, ?)`
		must(ins, "long", now, sevenDay, false)
		must(ins, "short", now, fourHour, false)
		must(ins, "exp_long", now, sevenDay, true)
		must(ins, "exp_short", now, halfHour, true)
		must(ins, "past", now.Add(-2*time.Hour), expired, false)

		if err := migrations.RunUntil(ctx, db, subCfg.Driver, 54); err != nil {
			t.Fatal(err)
		}

		readTimes := func(hash string) (exp, hard time.Time) {
			t.Helper()
			if err := db.QueryRowContext(ctx, bind(subCfg.Driver, `SELECT expires_at, hard_expires_at FROM sessions WHERE token_hash = ?`), hash).Scan(&exp, &hard); err != nil {
				t.Fatalf("read %s: %v", hash, err)
			}
			return exp.UTC(), hard.UTC()
		}

		if !multi {
			for hash, want := range map[string]time.Time{
				"long":      sevenDay,
				"short":     fourHour,
				"exp_long":  sevenDay,
				"exp_short": halfHour,
				"past":      expired,
			} {
				exp, hard := readTimes(hash)
				if !exp.Equal(want) || !hard.Equal(want) {
					t.Errorf("single %s: got (%v, %v), want (%v, %v)", hash, exp, hard, want, want)
				}
			}
			return
		}

		// Multi-tenant PostgreSQL: 7d session clamped to <= 8h idle and <= 24h hard.
		after := time.Now().UTC()
		exp, hard := readTimes("long")
		if exp.After(after.Add(8*time.Hour+time.Minute)) || exp.Before(now.Add(7*time.Hour+55*time.Minute)) {
			t.Errorf("multi long expires_at = %v, want ~now+8h", exp)
		}
		if hard.After(after.Add(24*time.Hour+time.Minute)) || hard.Before(now.Add(23*time.Hour+55*time.Minute)) {
			t.Errorf("multi long hard_expires_at = %v, want ~now+24h", hard)
		}
		// Shorter 4h session stays 4h (never loosened).
		exp, hard = readTimes("short")
		if !exp.Equal(fourHour) || !hard.Equal(fourHour) {
			t.Errorf("multi short = (%v, %v), want (%v, %v)", exp, hard, fourHour, fourHour)
		}
		// Export-only sessions capped at 1h, shorter kept.
		exp, hard = readTimes("exp_long")
		if exp.After(after.Add(time.Hour+time.Minute)) || hard.After(after.Add(time.Hour+time.Minute)) {
			t.Errorf("multi exp_long = (%v, %v), want <= now+1h", exp, hard)
		}
		exp, hard = readTimes("exp_short")
		if !exp.Equal(halfHour) || !hard.Equal(halfHour) {
			t.Errorf("multi exp_short = (%v, %v), want (%v, %v)", exp, hard, halfHour, halfHour)
		}
		// Already-expired session stays expired.
		exp, hard = readTimes("past")
		if !exp.Equal(expired) || !hard.Equal(expired) {
			t.Errorf("multi past = (%v, %v), want (%v, %v)", exp, hard, expired, expired)
		}
	}

	t.Run("single", func(t *testing.T) { runMode(t, false) })
	if cfg.Driver == "postgres" {
		t.Run("multi", func(t *testing.T) { runMode(t, true) })
	}
}
