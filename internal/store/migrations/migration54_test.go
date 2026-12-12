package migrations_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// Migration 54: records hard_expires_at on sessions. Single-tenant installs (SQLite and
// PostgreSQL) keep every session's existing expires_at unchanged; multi-tenant PostgreSQL
// clamps pre-existing sessions and post-migration inserts (including legacy inserts without
// hard_expires_at) to 24 h hard / 8 h idle (1 h for export-only) without extending shorter or
// already-expired rows.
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
		fourDay := now.Add(4 * 24 * time.Hour)
		sixDayFourHour := now.Add(6*24*time.Hour + 4*time.Hour)
		fiveDay := now.Add(5 * 24 * time.Hour)
		fourHour := now.Add(4 * time.Hour)
		halfHour := now.Add(30 * time.Minute)
		expired := now.Add(-time.Hour)

		ins := `INSERT INTO sessions (token_hash, user_id, created_at, expires_at, export_only) VALUES (?, 'u1', ?, ?, ?)`
		must(ins, "long", now, sevenDay, false)
		must(ins, "aged_over", now.Add(-3*24*time.Hour), fourDay, false)
		must(ins, "aged_mid", now.Add(-20*time.Hour), sixDayFourHour, false)
		must(ins, "aged_exp", now.Add(-2*time.Hour), fiveDay, true)
		must(ins, "short", now, fourHour, false)
		must(ins, "exp_long", now, sevenDay, true)
		must(ins, "exp_short", now, halfHour, true)
		must(ins, "past", now.Add(-2*time.Hour), expired, false)

		if err := migrations.RunUntil(ctx, db, subCfg.Driver, 54); err != nil {
			t.Fatal(err)
		}

		readTimes := func(hash string) (exp time.Time, hard sql.NullTime) {
			t.Helper()
			if err := db.QueryRowContext(ctx, bind(subCfg.Driver, `SELECT expires_at, hard_expires_at FROM sessions WHERE token_hash = ?`), hash).Scan(&exp, &hard); err != nil {
				t.Fatalf("read %s: %v", hash, err)
			}
			exp = exp.UTC()
			if hard.Valid {
				hard.Time = hard.Time.UTC()
			}
			return exp, hard
		}
		readBoth := func(hash string) (exp, hard time.Time) {
			t.Helper()
			e, h := readTimes(hash)
			if !h.Valid {
				t.Fatalf("%s: hard_expires_at is NULL (expires_at=%v)", hash, e)
			}
			return e, h.Time
		}

		if !multi {
			for hash, want := range map[string]time.Time{
				"long":      sevenDay,
				"aged_over": fourDay,
				"aged_mid":  sixDayFourHour,
				"aged_exp":  fiveDay,
				"short":     fourHour,
				"exp_long":  sevenDay,
				"exp_short": halfHour,
				"past":      expired,
			} {
				exp, hard := readBoth(hash)
				if !exp.Equal(want) || !hard.Equal(want) {
					t.Errorf("single %s: got (%v, %v), want (%v, %v)", hash, exp, hard, want, want)
				}
			}
			// Post-migration legacy insert without hard_expires_at stays untouched in single-tenant mode.
			must(ins, "legacy_single", now, sevenDay, false)
			exp, hardNull := readTimes("legacy_single")
			if !exp.Equal(sevenDay) || hardNull.Valid {
				t.Errorf("single legacy_single: got (%v, %v), want (%v, NULL)", exp, hardNull, sevenDay)
			}
			return
		}

		// Multi-tenant PostgreSQL: 7d session clamped to <= 8h idle and <= 24h hard.
		after := time.Now().UTC()
		exp, hard := readBoth("long")
		if exp.After(after.Add(8*time.Hour+time.Minute)) || exp.Before(now.Add(7*time.Hour+55*time.Minute)) {
			t.Errorf("multi long expires_at = %v, want ~now+8h", exp)
		}
		if hard.After(after.Add(24*time.Hour+time.Minute)) || hard.Before(now.Add(23*time.Hour+55*time.Minute)) {
			t.Errorf("multi long hard_expires_at = %v, want ~now+24h", hard)
		}
		// Three-day-old session (legacy expiry four days away) is already past its 24h cap from issuance.
		wantAgedOver := now.Add(-2 * 24 * time.Hour)
		exp, hard = readBoth("aged_over")
		if !exp.Equal(wantAgedOver) || !hard.Equal(wantAgedOver) || exp.After(now) || hard.After(now) {
			t.Errorf("multi aged_over = (%v, %v), want expired at %v", exp, hard, wantAgedOver)
		}
		// 20-hour-old session keeps only the remaining 4h of its 24h cap (and idle clamped to hard).
		exp, hard = readBoth("aged_mid")
		if !exp.Equal(fourHour) || !hard.Equal(fourHour) {
			t.Errorf("multi aged_mid = (%v, %v), want (%v, %v)", exp, hard, fourHour, fourHour)
		}
		// Two-hour-old export-only session is already past its 1h cap from issuance.
		exp, hard = readBoth("aged_exp")
		if !exp.Equal(expired) || !hard.Equal(expired) || exp.After(now) || hard.After(now) {
			t.Errorf("multi aged_exp = (%v, %v), want expired at %v", exp, hard, expired)
		}
		// Shorter 4h session stays 4h (never loosened).
		exp, hard = readBoth("short")
		if !exp.Equal(fourHour) || !hard.Equal(fourHour) {
			t.Errorf("multi short = (%v, %v), want (%v, %v)", exp, hard, fourHour, fourHour)
		}
		// Export-only sessions capped at 1h, shorter kept.
		exp, hard = readBoth("exp_long")
		if exp.After(after.Add(time.Hour+time.Minute)) || hard.After(after.Add(time.Hour+time.Minute)) {
			t.Errorf("multi exp_long = (%v, %v), want <= now+1h", exp, hard)
		}
		exp, hard = readBoth("exp_short")
		if !exp.Equal(halfHour) || !hard.Equal(halfHour) {
			t.Errorf("multi exp_short = (%v, %v), want (%v, %v)", exp, hard, halfHour, halfHour)
		}
		// Already-expired session stays expired.
		exp, hard = readBoth("past")
		if !exp.Equal(expired) || !hard.Equal(expired) {
			t.Errorf("multi past = (%v, %v), want (%v, %v)", exp, hard, expired, expired)
		}

		// Rolling upgrade: post-migration legacy INSERTs without hard_expires_at are assigned and
		// clamped by the database trigger (8h idle / 24h hard; 1h for export-only), without
		// extending shorter or expired deadlines.
		twelveHour := now.Add(12 * time.Hour)
		beforeInsert := time.Now().UTC()
		must(ins, "legacy_long", now, sevenDay, false)
		must(ins, "legacy_short", now, fourHour, false)
		must(ins, "legacy_mid", now, twelveHour, false)
		must(ins, "legacy_exp_long", now, sevenDay, true)
		must(ins, "legacy_exp_short", now, halfHour, true)
		must(ins, "legacy_past", now.Add(-2*time.Hour), expired, false)
		insFull := `INSERT INTO sessions (token_hash, user_id, created_at, expires_at, hard_expires_at, export_only) VALUES (?, 'u1', ?, ?, ?, ?)`
		must(insFull, "explicit_over", now, sevenDay, sevenDay, false)
		must(insFull, "explicit_exp_over", now, fourHour, fourHour, true)
		must(insFull, "explicit_strict", now, now.Add(2*time.Hour), now.Add(6*time.Hour), false)
		afterInsert := time.Now().UTC()

		for _, hash := range []string{"legacy_long", "explicit_over"} {
			exp, hard = readBoth(hash)
			if exp.After(afterInsert.Add(8*time.Hour+time.Minute)) || exp.Before(beforeInsert.Add(7*time.Hour+55*time.Minute)) {
				t.Errorf("multi %s expires_at = %v, want ~now+8h", hash, exp)
			}
			if hard.After(afterInsert.Add(24*time.Hour+time.Minute)) || hard.Before(beforeInsert.Add(23*time.Hour+55*time.Minute)) {
				t.Errorf("multi %s hard_expires_at = %v, want ~now+24h", hash, hard)
			}
		}
		exp, hard = readBoth("legacy_short")
		if !exp.Equal(fourHour) || !hard.Equal(fourHour) {
			t.Errorf("multi legacy_short = (%v, %v), want (%v, %v)", exp, hard, fourHour, fourHour)
		}
		exp, hard = readBoth("legacy_mid")
		if exp.After(afterInsert.Add(8*time.Hour+time.Minute)) || exp.Before(beforeInsert.Add(7*time.Hour+55*time.Minute)) {
			t.Errorf("multi legacy_mid expires_at = %v, want ~now+8h", exp)
		}
		if !hard.Equal(twelveHour) {
			t.Errorf("multi legacy_mid hard_expires_at = %v, want %v", hard, twelveHour)
		}
		for _, hash := range []string{"legacy_exp_long", "explicit_exp_over"} {
			exp, hard = readBoth(hash)
			if exp.After(afterInsert.Add(time.Hour+time.Minute)) || exp.Before(beforeInsert.Add(55*time.Minute)) {
				t.Errorf("multi %s expires_at = %v, want ~now+1h", hash, exp)
			}
			if hard.After(afterInsert.Add(time.Hour+time.Minute)) || hard.Before(beforeInsert.Add(55*time.Minute)) {
				t.Errorf("multi %s hard_expires_at = %v, want ~now+1h", hash, hard)
			}
		}
		exp, hard = readBoth("legacy_exp_short")
		if !exp.Equal(halfHour) || !hard.Equal(halfHour) {
			t.Errorf("multi legacy_exp_short = (%v, %v), want (%v, %v)", exp, hard, halfHour, halfHour)
		}
		exp, hard = readBoth("legacy_past")
		if !exp.Equal(expired) || !hard.Equal(expired) {
			t.Errorf("multi legacy_past = (%v, %v), want (%v, %v)", exp, hard, expired, expired)
		}
		exp, hard = readBoth("explicit_strict")
		if !exp.Equal(now.Add(2*time.Hour)) || !hard.Equal(now.Add(6*time.Hour)) {
			t.Errorf("multi explicit_strict = (%v, %v), want (+2h, +6h)", exp, hard)
		}
	}

	t.Run("single", func(t *testing.T) { runMode(t, false) })
	if cfg.Driver == "postgres" {
		t.Run("multi", func(t *testing.T) { runMode(t, true) })
	}
}
