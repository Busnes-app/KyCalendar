package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// heldIssuance is a session issuance caught mid-transaction on Postgres: it holds the user
// row (as withPassword does) and has inserted its session, not yet committed.
func heldIssuance(t *testing.T, dsn, userID string) (*sql.DB, *sql.Tx) {
	t.Helper()
	raw, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	for _, q := range []string{
		`UPDATE users SET id = id WHERE id = $1`,
		`INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES ('held_tok', $1, now(), now() + interval '1 hour')`,
	} {
		if _, err := tx.Exec(q, userID); err != nil {
			t.Fatal(err)
		}
	}
	return raw, tx
}

// waitForRowLock returns once some backend waits on a row lock.
func waitForRowLock(t *testing.T, raw *sql.DB) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		var n int
		if err := raw.QueryRow(`SELECT COUNT(1) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND wait_event IN ('transactionid', 'tuple')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the purge never waited on the user row")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A login's role change locks the row before revoking: an issuance that checked its session
// before the purge and commits during it loses its session to the purge.
func TestSSORoleChangeWaitsForAnIssuanceInFlight(t *testing.T) {
	s, _ := davInternalServer(t)
	if s.config.Database.Driver != "postgres" {
		t.Skip("postgres only: SQLite's single connection serialises the two")
	}
	ctx := context.Background()
	boundTo(t, s, kyBinding)
	createUsers(t, s, &store.User{ID: "usr_eve", Username: "eve", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "sub-e", SSOIssuer: kyBinding})
	raw, held := heldIssuance(t, s.config.Database.DSN, "usr_eve")
	done := make(chan error, 1)
	go func() {
		_, err := s.upsertSSOUser(ctx, &sso.IdentityClaims{Subject: "sub-e", Provider: "kysignon", Roles: []string{access.AdminAppRole}}, kyBinding)
		done <- err
	}()
	waitForRowLock(t, raw)
	if err := held.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.Sessions().GetSession(ctx, "held_tok"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an everyday session outlived the promotion: %v", err)
	}
}

// SCIM's role or status change locks the row before revoking, like a login's.
func TestSCIMAccessChangeWaitsForAnIssuanceInFlight(t *testing.T) {
	s, _ := davInternalServer(t)
	if s.config.Database.Driver != "postgres" {
		t.Skip("postgres only: SQLite's single connection serialises the two")
	}
	ctx := context.Background()
	if err := s.store.Settings().SetSetting(ctx, sso.KeyBound, kyBinding); err != nil {
		t.Fatal(err)
	}
	createUsers(t, s, &store.User{ID: "usr_dan", Username: "dan", Role: "user", Status: "active", SSOProvider: "scim", SSOSubject: "d1", SSOIssuer: kyBinding})
	raw, held := heldIssuance(t, s.config.Database.DSN, "usr_dan")
	done := make(chan int, 1)
	go func() {
		done <- scimCall(t, s, "PATCH", "/scim/v2/Users/usr_dan", map[string]any{
			"schemas":    []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"},
			"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
		}).Code
	}()
	waitForRowLock(t, raw)
	if err := held.Commit(); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != http.StatusOK {
		t.Fatalf("deactivation: %d", code)
	}
	if _, err := s.store.Sessions().GetSession(ctx, "held_tok"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a session outlived the deactivation: %v", err)
	}
}
