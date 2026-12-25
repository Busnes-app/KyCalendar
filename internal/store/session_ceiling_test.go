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

func TestSessionStoreHardExpiryTouchAndCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now().UTC().Truncate(time.Second)
	admin := &store.User{
		ID:           "usr_admin",
		Username:     "admin",
		PasswordHash: "hash-admin",
		Role:         "admin",
		Status:       "active",
		SSOProvider:  "local",
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	target := &store.User{
		ID:           "usr_bob",
		Username:     "bob",
		PasswordHash: "hash-bob",
		Role:         "user",
		Status:       "active",
		SSOProvider:  "local",
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	for _, u := range []*store.User{admin, target} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser %s: %v", u.ID, err)
		}
	}

	// 1. TouchSession advances expires_at up to hard_expires_at, never past it, never backward.
	sess := &store.Session{
		TokenHash:     "tok_slide",
		UserID:        admin.ID,
		CreatedAt:     now,
		ExpiresAt:     now.Add(2 * time.Hour),
		HardExpiresAt: now.Add(5 * time.Hour),
	}
	if err := st.Sessions().CreateSession(ctx, sess, admin.Credentials()); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := st.Sessions().TouchSession(ctx, sess.TokenHash, now, now.Add(4*time.Hour)); err != nil {
		t.Fatalf("TouchSession forward: %v", err)
	}
	got, err := st.Sessions().GetSession(ctx, sess.TokenHash)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if !got.ExpiresAt.Equal(now.Add(4 * time.Hour)) {
		t.Fatalf("ExpiresAt after forward touch = %v, want +4h", got.ExpiresAt)
	}
	// Moving backward is ignored.
	if err := st.Sessions().TouchSession(ctx, sess.TokenHash, now, now.Add(3*time.Hour)); err != nil {
		t.Fatalf("TouchSession backward: %v", err)
	}
	got, err = st.Sessions().GetSession(ctx, sess.TokenHash)
	if err != nil || !got.ExpiresAt.Equal(now.Add(4*time.Hour)) {
		t.Fatalf("backward touch changed ExpiresAt to %v (err=%v)", got, err)
	}
	// Exceeding hard_expires_at is refused by the SQL guard.
	if err := st.Sessions().TouchSession(ctx, sess.TokenHash, now, now.Add(6*time.Hour)); err != nil {
		t.Fatalf("TouchSession past hard: %v", err)
	}
	got, err = st.Sessions().GetSession(ctx, sess.TokenHash)
	if err != nil || !got.ExpiresAt.Equal(now.Add(4*time.Hour)) {
		t.Fatalf("touch past hard_expires_at moved ExpiresAt to %v (err=%v)", got, err)
	}
	// Sliding exactly to hard_expires_at succeeds.
	if err := st.Sessions().TouchSession(ctx, sess.TokenHash, now, now.Add(5*time.Hour)); err != nil {
		t.Fatalf("TouchSession to hard: %v", err)
	}
	got, err = st.Sessions().GetSession(ctx, sess.TokenHash)
	if err != nil || !got.ExpiresAt.Equal(now.Add(5*time.Hour)) {
		t.Fatalf("touch to hard_expires_at = %v (err=%v)", got, err)
	}

	// 2. GetSession and checkActor enforce hard_expires_at even if expires_at is in the future.
	driver := "sqlite"
	ph := "?"
	if cfg.Driver == "postgres" {
		driver = "pgx"
	}
	raw, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	qInsert := `INSERT INTO sessions (token_hash, user_id, created_at, expires_at, hard_expires_at) VALUES (?, ?, ?, ?, ?)`
	if cfg.Driver == "postgres" {
		qInsert = `INSERT INTO sessions (token_hash, user_id, created_at, expires_at, hard_expires_at) VALUES ($1, $2, $3, $4, $5)`
	}
	if _, err := raw.ExecContext(ctx, qInsert, "tok_hard_dead", admin.ID, now.Add(-2*time.Hour), now.Add(time.Hour), now.Add(-time.Second)); err != nil {
		t.Fatalf("seed tok_hard_dead: %v", err)
	}
	if _, err := raw.ExecContext(ctx, qInsert, "tok_hard_clean", admin.ID, now.Add(-2*time.Hour), now.Add(time.Hour), now.Add(-time.Second)); err != nil {
		t.Fatalf("seed tok_hard_clean: %v", err)
	}
	if _, err := raw.ExecContext(ctx, qInsert, "tok_null_hard", admin.ID, now, now.Add(time.Hour), nil); err != nil {
		t.Fatalf("seed tok_null_hard: %v", err)
	}
	_ = ph

	// checkActor must refuse an admin whose session is past hard_expires_at.
	if err := st.Users().SetStatus(ctx, store.AdminActor(admin.ID, "tok_hard_dead"), target.ID, "inactive"); !errors.Is(err, store.ErrActorRevoked) {
		t.Fatalf("checkActor with hard-expired session: got %v, want ErrActorRevoked", err)
	}
	// GetSession must reject and delete tok_hard_dead.
	if _, err := st.Sessions().GetSession(ctx, "tok_hard_dead"); !errors.Is(err, store.ErrSessionExpired) {
		t.Fatalf("GetSession hard-expired: got %v, want ErrSessionExpired", err)
	}
	// TouchSession must not extend a row with NULL hard_expires_at.
	if err := st.Sessions().TouchSession(ctx, "tok_null_hard", now, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("TouchSession null hard: %v", err)
	}
	gotNull, err := st.Sessions().GetSession(ctx, "tok_null_hard")
	if err != nil || !gotNull.ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("NULL hard_expires_at session slid to %v (err=%v)", gotNull, err)
	}
	// CleanExpiredSessions goes by expires_at, which nothing here puts past hard_expires_at. A row that is so
	// all the same waits for it, and is refused until then.
	if err := st.Sessions().CleanExpiredSessions(ctx); err != nil {
		t.Fatalf("CleanExpiredSessions: %v", err)
	}
	if _, err := st.Sessions().GetSession(ctx, "tok_hard_clean"); !errors.Is(err, store.ErrSessionExpired) {
		t.Fatalf("GetSession hard-expired after the clean-up: got %v, want ErrSessionExpired", err)
	}

	// 3. DeleteExpiredSession leaves a live (concurrently extended) session intact and deletes only expired ones.
	deleted, err := st.Sessions().DeleteExpiredSession(ctx, sess.TokenHash, now.Add(2*time.Hour))
	if err != nil || deleted {
		t.Fatalf("DeleteExpiredSession on live extended row: deleted=%v err=%v, want false/nil", deleted, err)
	}
	if _, err := st.Sessions().GetSession(ctx, sess.TokenHash); err != nil {
		t.Fatalf("live extended row was deleted: %v", err)
	}
	deleted, err = st.Sessions().DeleteExpiredSession(ctx, sess.TokenHash, now.Add(5*time.Hour))
	if err != nil || !deleted {
		t.Fatalf("DeleteExpiredSession at exact expiry: deleted=%v err=%v, want true/nil", deleted, err)
	}
	if _, err := st.Sessions().GetSession(ctx, sess.TokenHash); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired row still present after DeleteExpiredSession: %v", err)
	}
}
