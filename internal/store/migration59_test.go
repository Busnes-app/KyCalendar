package store_test

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// Migration 59 drops the rate windows keyed on a raw client address (issue #344) and keeps
// every other window.
func TestMigration59DropsRawAddressWindows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	driver := map[string]string{"sqlite": "sqlite", "postgres": "pgx"}[cfg.Driver]
	raw, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	q := func(s string) string {
		if driver == "pgx" {
			return "INSERT INTO security_windows (key, hits, expires_at) VALUES ($1, 1, $2)"
		}
		return s
	}
	later := time.Now().Add(time.Hour).UnixMilli()
	for _, k := range []string{"ip:login:203.0.113.9", "ip:password-change:2001:db8::/64", "acct:login:usr_a@203.0.113.9", "acct:freebusy:usr_a", "acct:office:login"} {
		if _, err := raw.ExecContext(ctx, q("INSERT INTO security_windows (key, hits, expires_at) VALUES (?, 1, ?)"), k, later); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := raw.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = 59"); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	st, err = store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	raw, err = sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	rows, err := raw.QueryContext(ctx, "SELECT key FROM security_windows ORDER BY key")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var left []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		left = append(left, k)
	}
	if want := []string{"acct:freebusy:usr_a", "acct:office:login"}; !slices.Equal(left, want) {
		t.Fatalf("windows after migration 59: %v, want %v", left, want)
	}
}
