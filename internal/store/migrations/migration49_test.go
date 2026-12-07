package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// Migration 49 (E2EE P3) is additive: existing rows at v48 keep their values with defaults,
// revoked_devices and scheduling_inbox enforce uniqueness and cascade from users.
func TestMigration49E2EEV2Sync(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 48); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	exec := func(q string, args ...any) error {
		_, err := db.ExecContext(ctx, bind(cfg.Driver, q), args...)
		return err
	}
	must := func(q string, args ...any) {
		t.Helper()
		if err := exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	must(`INSERT INTO orgs (id, status, seen_at) VALUES (?, 'active', 0)`, migrations.DefaultOrgID)
	must(`INSERT INTO users (id, username, created_at, updated_at) VALUES ('u1', 'alice', ?, ?)`, now, now)
	must(`INSERT INTO groups (id, display_name, created_at, updated_at) VALUES ('g1', 'Team', ?, ?)`, now, now)
	must(`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, created_at) VALUES ('c1', 'user', 'u1', 'default', 'Mine', ?)`, now)

	if err := migrations.RunUntil(ctx, db, cfg.Driver, 49); err != nil {
		t.Fatal(err)
	}
	var rotCal, rotGrp bool
	if err := db.QueryRowContext(ctx, `SELECT rotate_required FROM calendars WHERE id = 'c1'`).Scan(&rotCal); err != nil || rotCal {
		t.Fatalf("calendar rotate_required: %v %v", rotCal, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT rotate_required FROM groups WHERE id = 'g1'`).Scan(&rotGrp); err != nil || rotGrp {
		t.Fatalf("group rotate_required: %v %v", rotGrp, err)
	}
	must(`INSERT INTO revoked_devices (user_id, device_id, revoked_at) VALUES ('u1', 'd1', ?)`, now)
	if err := exec(`INSERT INTO revoked_devices (user_id, device_id, revoked_at) VALUES ('u1', 'd1', ?)`, now); err == nil {
		t.Fatal("duplicate revoked_devices row accepted")
	}
	must(`INSERT INTO scheduling_inbox (id, user_id, sender_id, method, uid, recurrence_id, message_id, skeleton, envelope_record, sealed, provenance, created_at) VALUES ('i1', 'u1', '', 'REQUEST', 'uid-1', '', 'm1', ?, ?, NULL, 'client', ?)`, []byte("skel"), []byte{1}, now)
	if err := exec(`INSERT INTO scheduling_inbox (id, user_id, sender_id, method, uid, recurrence_id, message_id, skeleton, envelope_record, sealed, provenance, created_at) VALUES ('i2', 'u1', '', 'REQUEST', 'uid-1', '', 'm1', ?, ?, NULL, 'client', ?)`, []byte("skel"), []byte{1}, now); err == nil {
		t.Fatal("duplicate (user_id, message_id) accepted in scheduling_inbox")
	}
	must(`DELETE FROM users WHERE id = 'u1'`)
	for _, table := range []string{"revoked_devices", "scheduling_inbox"} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s after user delete: %d rows (%v)", table, n, err)
		}
	}
}
