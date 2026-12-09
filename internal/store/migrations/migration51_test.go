package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// Migration 51 (E2EE P5) is additive: v50 outbox and inbox rows keep empty kinds, message IDs,
// cells, mail senders and zero key versions.
func TestMigration51E2EEV2Scheduling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 50); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	must := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, bind(cfg.Driver, q), args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	must(`INSERT INTO orgs (id, status, seen_at) VALUES (?, 'active', 0)`, migrations.DefaultOrgID)
	must(`INSERT INTO users (id, username, created_at, updated_at) VALUES ('u1', 'alice', ?, ?)`, now, now)
	must(`INSERT INTO scheduling_outbox (id, dedupe_key, sender_id, method, recipient, body, status, attempts, next_attempt_at, last_error, created_at)
 VALUES ('o1', 'd1', 'u1', 'REQUEST', 'mailto:b@x', ?, 'pending', 0, ?, '', ?)`, []byte("x"), now, now)
	must(`INSERT INTO scheduling_inbox (id, user_id, method, uid, message_id, skeleton, envelope_record, provenance, created_at)
 VALUES ('i1', 'u1', 'REQUEST', 'uid', 'm1', ?, ?, 'client', ?)`, []byte("s"), []byte("r"), now)
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 51); err != nil {
		t.Fatal(err)
	}
	var kind, msg, cell, from string
	var kv, iv int64
	if err := db.QueryRowContext(ctx, `SELECT kind, message_id, cell, key_version FROM scheduling_outbox WHERE id = 'o1'`).Scan(&kind, &msg, &cell, &kv); err != nil ||
		kind != "" || msg != "" || cell != "" || kv != 0 {
		t.Fatalf("outbox defaults: %q %q %q %d %v", kind, msg, cell, kv, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT mail_from, inbox_key_version FROM scheduling_inbox WHERE id = 'i1'`).Scan(&from, &iv); err != nil ||
		from != "" || iv != 0 {
		t.Fatalf("inbox defaults: %q %d %v", from, iv, err)
	}
	// Quota checks sum a sender's inbox items on every write: the index exists (creating it again fails).
	if _, err := db.ExecContext(ctx, `CREATE INDEX scheduling_inbox_sender ON scheduling_inbox(sender_id)`); err == nil {
		t.Fatal("scheduling_inbox has no sender_id index")
	}
}
