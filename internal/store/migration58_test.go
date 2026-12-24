package store_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// Migration 58 leaves every existing session unbound, so a native session from before it must
// bind with a device proof before it can write (design §5.1), and it can still be bound once.
func TestMigration58LeavesExistingSessionsUnbound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	u := &store.User{ID: "usr_n", Username: "n", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "n"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*store.Session{
		{TokenHash: "native", UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour), Native: true},
		{TokenHash: "browser", UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
	} {
		if err := st.Sessions().CreateSession(ctx, s, u.Credentials()); err != nil {
			t.Fatal(err)
		}
	}
	_ = st.Close()
	driver := map[string]string{"sqlite": "sqlite", "postgres": "pgx"}[cfg.Driver]
	raw, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	back := []string{"ALTER TABLE sessions DROP COLUMN device_id", "DELETE FROM schema_migrations WHERE version = 58"}
	if cfg.Driver == "sqlite" { // the trigger of migration 65 reads the column
		back = append([]string{"DROP TRIGGER native_session_tombstone"}, back...)
	}
	for _, q := range back {
		if _, err := raw.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	_ = raw.Close()
	st, err = store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, tok := range []string{"native", "browser"} {
		if s, err := st.Sessions().GetSession(ctx, tok); err != nil || s.DeviceID != "" {
			t.Fatalf("%s session after migration 58: %+v (%v)", tok, s, err)
		}
	}
	if err := st.Sessions().BindNativeSessionDevice(ctx, "native", "d1"); err != nil {
		t.Fatalf("an upgraded native session could not bind: %v", err)
	}
	if err := st.Sessions().BindNativeSessionDevice(ctx, "browser", "d1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an upgraded browser session was bound: %v", err)
	}
}
