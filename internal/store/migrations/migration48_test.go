package migrations_test

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func h32(c byte) []byte { return bytes.Repeat([]byte{c}, 32) }

// v1Rows reads migration 38 and 43's key rows through their own columns.
func v1Rows(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out bytes.Buffer
	for _, q := range []string{
		`SELECT calendar_id, version, user_id, wrapped_seed, former FROM calendar_key_holders ORDER BY calendar_id, version, user_id`,
		`SELECT user_id, slot_id, kind, wrapped, public_key, account_wrap, account_key_version FROM key_slots ORDER BY user_id, slot_id`,
		`SELECT user_id, key_version, sealed_seed FROM account_previous_keys ORDER BY user_id, key_version`,
		`SELECT calendar_id, user_id FROM pending_key_shares ORDER BY calendar_id, user_id`,
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&out, "%v\n", vals)
		}
		rows.Close()
	}
	return out.String()
}

// Migration 48 (E2EE spec EE4) is additive: an install at 47 upgrades with its v1 key rows as
// they were and the new columns empty. Each new table holds what EE4 says, refuses what Chain
// core item 2's compare-and-set refuses, and cascades from its parent.
func TestMigration48E2EEV2(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()
	if err := migrations.RunUntil(ctx, db, cfg.Driver, 47); err != nil {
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
	must(`INSERT INTO users (id, username, created_at, updated_at) VALUES ('u2', 'bob', ?, ?)`, now, now)
	must(`INSERT INTO groups (id, display_name, created_at, updated_at) VALUES ('g1', 'Team', ?, ?)`, now, now)
	must(`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, created_at) VALUES ('c1', 'user', 'u1', 'default', 'Mine', ?)`, now)
	must(`INSERT INTO calendar_keys (calendar_id, version, public_key) VALUES ('c1', 1, ?)`, []byte{1})
	must(`INSERT INTO calendar_key_holders (calendar_id, version, user_id, wrapped_seed) VALUES ('c1', 1, 'u1', ?)`, []byte{2})
	must(`INSERT INTO key_slots (user_id, slot_id, kind, wrapped, created_at, public_key, account_wrap) VALUES ('u1', 's1', 'device', ?, ?, ?, ?)`, []byte{3}, now, []byte{4}, []byte{5})
	must(`INSERT INTO account_previous_keys (user_id, key_version, sealed_seed) VALUES ('u1', 1, ?)`, []byte{6})
	must(`INSERT INTO pending_key_shares (calendar_id, user_id, queued_at) VALUES ('c1', 'u2', ?)`, now)
	before := v1Rows(t, db)

	if err := migrations.RunUntil(ctx, db, cfg.Driver, 48); err != nil {
		t.Fatal(err)
	}
	if got := v1Rows(t, db); got != before {
		t.Errorf("v1 rows changed:\n%s\nwere\n%s", got, before)
	}
	var unset int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM calendar_key_holders h JOIN key_slots k ON k.user_id = h.user_id
JOIN account_previous_keys p ON p.user_id = h.user_id
WHERE h.wrapper_id IS NULL AND h.wrapper_device IS NULL AND h.wrap_record IS NULL AND k.account_wrap_record IS NULL AND p.record IS NULL`).Scan(&unset); err != nil || unset != 1 {
		t.Errorf("new columns on v1 rows: %d unset (%v)", unset, err)
	}
	// A v1 holder row is still written as before.
	must(`INSERT INTO calendar_key_holders (calendar_id, version, user_id, wrapped_seed) VALUES ('c1', 1, 'u2', ?)`, []byte{7})

	org := migrations.DefaultOrgID
	ok := []struct {
		name, sql string
		args      []any
	}{
		{"org root #1", `INSERT INTO org_root_records (org_id, chain, seq, hash, record, created_at) VALUES (?, 'org-root', 1, ?, ?, ?)`, []any{org, h32(1), []byte{1}, now}},
		{"grant #1", `INSERT INTO calendar_chain_records (calendar_id, chain, seq, hash, record, created_at) VALUES ('c1', 'grant', 1, ?, ?, ?)`, []any{h32(2), []byte{1}, now}},
		{"calendar #1 beside grant #1", `INSERT INTO calendar_chain_records (calendar_id, chain, seq, hash, record, created_at) VALUES ('c1', 'calendar', 1, ?, ?, ?)`, []any{h32(3), []byte{1}, now}},
		{"roster #1", `INSERT INTO group_chain_records (group_id, chain, seq, hash, record, created_at) VALUES ('g1', 'roster', 1, ?, ?, ?)`, []any{h32(4), []byte{1}, now}},
		{"device #1", `INSERT INTO account_chain_records (user_id, chain, seq, hash, record, created_at) VALUES ('u1', 'device', 1, ?, ?, ?)`, []any{h32(5), []byte{1}, now}},
		{"pins #1", `INSERT INTO account_chain_records (user_id, chain, seq, hash, record, sealed, account_key_version, created_at) VALUES ('u1', 'pins', 1, ?, ?, ?, 2, ?)`, []any{h32(6), []byte{1}, []byte{9}, now}},
		{"calendar key v2", `INSERT INTO calendar_keys (calendar_id, version, public_key) VALUES ('c1', 2, ?)`, []any{[]byte{1}}},
		{"group key", `INSERT INTO group_keys (group_id, version, public_key) VALUES ('g1', 1, ?)`, []any{[]byte{1}}},
		{"group key holder", `INSERT INTO group_key_holders (group_id, version, user_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record) VALUES ('g1', 1, 'u2', ?, 'u1', 'd1', ?)`, []any{[]byte{1}, []byte{2}}},
		{"calendar group holder", `INSERT INTO calendar_group_key_holders (calendar_id, version, group_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record) VALUES ('c1', 1, 'g1', ?, 'u1', 'd1', ?)`, []any{[]byte{1}, []byte{2}}},
		{"group-member share, two versions", `INSERT INTO pending_group_member_shares (group_id, user_id, version, queued_at) VALUES ('g1', 'u2', 1, ?), ('g1', 'u2', 2, ?)`, []any{now, now}},
		{"calendar-group share, two versions", `INSERT INTO pending_calendar_group_shares (calendar_id, group_id, version, queued_at) VALUES ('c1', 'g1', 1, ?), ('c1', 'g1', 2, ?)`, []any{now, now}},
	}
	for _, c := range ok {
		if err := exec(c.sql, c.args...); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	refused := []struct {
		name, sql string
		args      []any
	}{
		// Chain core item 2: one record per sequence, so of two concurrent appends one commits.
		{"a second org root #1", `INSERT INTO org_root_records (org_id, chain, seq, hash, record, created_at) VALUES (?, 'org-root', 1, ?, ?, ?)`, []any{org, h32(11), []byte{2}, now}},
		{"a second grant #1", `INSERT INTO calendar_chain_records (calendar_id, chain, seq, hash, record, created_at) VALUES ('c1', 'grant', 1, ?, ?, ?)`, []any{h32(12), []byte{2}, now}},
		{"a second roster #1", `INSERT INTO group_chain_records (group_id, chain, seq, hash, record, created_at) VALUES ('g1', 'roster', 1, ?, ?, ?)`, []any{h32(13), []byte{2}, now}},
		{"a second device #1", `INSERT INTO account_chain_records (user_id, chain, seq, hash, record, created_at) VALUES ('u1', 'device', 1, ?, ?, ?)`, []any{h32(14), []byte{2}, now}},
		// A record is stored once in its chain.
		{"one record at two sequences", `INSERT INTO calendar_chain_records (calendar_id, chain, seq, hash, record, created_at) VALUES ('c1', 'grant', 2, ?, ?, ?)`, []any{h32(2), []byte{1}, now}},
		{"a short hash", `INSERT INTO group_chain_records (group_id, chain, seq, hash, record, created_at) VALUES ('g1', 'roster', 2, ?, ?, ?)`, []any{h32(4)[:31], []byte{1}, now}},
		{"sequence 0", `INSERT INTO group_chain_records (group_id, chain, seq, hash, record, created_at) VALUES ('g1', 'roster', 0, ?, ?, ?)`, []any{h32(15), []byte{1}, now}},
		{"a chain kind in another's table", `INSERT INTO calendar_chain_records (calendar_id, chain, seq, hash, record, created_at) VALUES ('c1', 'roster', 1, ?, ?, ?)`, []any{h32(16), []byte{1}, now}},
		{"an org root in a group's table", `INSERT INTO group_chain_records (group_id, chain, seq, hash, record, created_at) VALUES ('g1', 'org-root', 1, ?, ?, ?)`, []any{h32(17), []byte{1}, now}},
		// Launch trust: a pins delta keeps its sealed payload and the account key version that opens it.
		{"pins without its payload", `INSERT INTO account_chain_records (user_id, chain, seq, hash, record, account_key_version, created_at) VALUES ('u1', 'pins', 2, ?, ?, 2, ?)`, []any{h32(18), []byte{1}, now}},
		{"pins without its key version", `INSERT INTO account_chain_records (user_id, chain, seq, hash, record, sealed, created_at) VALUES ('u1', 'pins', 2, ?, ?, ?, ?)`, []any{h32(19), []byte{1}, []byte{9}, now}},
		{"only a payload on a bundle", `INSERT INTO account_chain_records (user_id, chain, seq, hash, record, sealed, created_at) VALUES ('u1', 'bundle', 1, ?, ?, ?, ?)`, []any{h32(21), []byte{1}, []byte{9}, now}},
		{"only a key version on a device record", `INSERT INTO account_chain_records (user_id, chain, seq, hash, record, account_key_version, created_at) VALUES ('u1', 'device', 2, ?, ?, 1, ?)`, []any{h32(22), []byte{1}, now}},
		{"a payload on a bundle", `INSERT INTO account_chain_records (user_id, chain, seq, hash, record, sealed, account_key_version, created_at) VALUES ('u1', 'bundle', 1, ?, ?, ?, 1, ?)`, []any{h32(20), []byte{1}, []byte{9}, now}},
		// EE4(2): a v2 wrap keeps its signed record.
		{"a group holder without its record", `INSERT INTO group_key_holders (group_id, version, user_id, wrapped_seed, wrapper_id, wrapper_device) VALUES ('g1', 1, 'u1', ?, 'u1', 'd1')`, []any{[]byte{1}}},
		{"a member's wrap of a group key version that doesn't exist", `INSERT INTO group_key_holders (group_id, version, user_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record) VALUES ('g1', 9, 'u1', ?, 'u1', 'd1', ?)`, []any{[]byte{1}, []byte{2}}},
		{"a group's wrap of a calendar key version that doesn't exist", `INSERT INTO calendar_group_key_holders (calendar_id, version, group_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record) VALUES ('c1', 9, 'g1', ?, 'u1', 'd1', ?)`, []any{[]byte{1}, []byte{2}}},
		{"a calendar group holder without its record", `INSERT INTO calendar_group_key_holders (calendar_id, version, group_id, wrapped_seed, wrapper_id, wrapper_device) VALUES ('c1', 2, 'g1', ?, 'u1', 'd1')`, []any{[]byte{1}}},
	}
	for _, c := range refused {
		if err := exec(c.sql, c.args...); err == nil {
			t.Errorf("%s was stored", c.name)
		}
	}

	count := func(table string) int {
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	must(`DELETE FROM calendars WHERE id = 'c1'`)
	must(`DELETE FROM groups WHERE id = 'g1'`)
	must(`DELETE FROM users WHERE id = 'u1'`)
	for _, table := range []string{"calendar_chain_records", "calendar_group_key_holders", "pending_calendar_group_shares",
		"group_chain_records", "group_keys", "group_key_holders", "pending_group_member_shares", "account_chain_records"} {
		if n := count(table); n != 0 {
			t.Errorf("%s keeps %d rows after its parent's delete", table, n)
		}
	}
	if n := count("org_root_records"); n != 1 {
		t.Errorf("org_root_records: %d rows, want the org's", n)
	}
}
