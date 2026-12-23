package migrations_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// An account SCIM created and something ended before migration 62 is not the directory's to give back.
// KyIdentity's own stay open to it: disabled and enabled once more, they come back.
func TestMigration62KeepsWhatSCIMEnded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 61); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, bind(cfg.Driver, query), args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO orgs (id, status, seen_at) VALUES (?, 'active', 0)", migrations.DefaultOrgID)
	want := map[string]string{"scim inactive": "final", "scim active": "", "kysignon inactive": "", "local inactive": ""}
	for id := range want {
		provider, status, _ := strings.Cut(id, " ")
		exec("INSERT INTO users (id, username, sso_provider, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)", id, id, provider, status, now, now)
	}
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 62); err != nil {
		t.Fatal(err)
	}
	for id, mark := range want {
		var got string
		if err := db.QueryRowContext(ctx, bind(cfg.Driver, "SELECT ended_by FROM users WHERE id = ?"), id).Scan(&got); err != nil || got != mark {
			t.Errorf("%s: %q, %v, want %q", id, got, err, mark)
		}
	}
}
