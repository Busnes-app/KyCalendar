package migrations_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// TestMigration65KnowsOnlyLaterEnds: a sign-in that ended before the migration gets nothing that a logout or
// a removed phone is looked up by; one that was live then and ends later keeps its phone and when it began.
func TestMigration65KnowsOnlyLaterEnds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 64); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, bind(cfg.Driver, q), args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO orgs (id, status) VALUES ('org-a', 'active')`)
	exec(`INSERT INTO users (id, username, created_at, updated_at, org_id) VALUES ('u1', 'alice', ?, ?, 'org-a')`, now, now)
	for _, tok := range []string{"ended", "live"} {
		exec(`INSERT INTO sessions (token_hash, user_id, created_at, expires_at, hard_expires_at, native, sso_sid, device_id) VALUES (?, 'u1', ?, ?, ?, TRUE, 'sid', 'phone')`, tok, now, now, now)
	}
	exec(`DELETE FROM sessions WHERE token_hash = 'ended'`)
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 65); err != nil {
		t.Fatal(err)
	}
	exec(`DELETE FROM sessions WHERE token_hash = 'live'`)
	for tok, want := range map[string]string{"ended": "", "live": "phone"} {
		var user, sid, device string
		var byHand bool
		var began sql.NullTime
		if err := db.QueryRowContext(ctx, bind(cfg.Driver, `SELECT user_id, sid_hash, device_id, by_hand, created_at FROM native_session_tombstones WHERE token_hash = ?`), tok).Scan(&user, &sid, &device, &byHand, &began); err != nil ||
			user != "u1" || sid != "" || device != want || byHand || began.Valid != (tok == "live") || began.Valid && !began.Time.Equal(now) {
			t.Errorf("%s: %q %q %q %v %v (%v)", tok, user, sid, device, byHand, began, err)
		}
	}
}
