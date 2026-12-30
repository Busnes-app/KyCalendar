package migrations_test

import (
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// Migration 71: records from before it, and those an older server still writes, have an empty signer, which
// the store fills in when it first counts them.
func TestMigration71LeavesSignersEmpty(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()
	if err := migrations.RunUntil(t.Context(), db, cfg.Driver, 70); err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	// 32 and 1 bytes, the same in both databases.
	const hash, record = `CAST('0123456789abcdef0123456789abcde%s' AS BLOB)`, `CAST('r' AS BLOB)`
	blob := func(q string) string {
		if cfg.Driver == "sqlite" {
			return q
		}
		return strings.ReplaceAll(q, "BLOB", "BYTEA")
	}
	write := func(seq string) {
		t.Helper()
		h := strings.ReplaceAll(hash, "%s", seq)
		exec(blob(`INSERT INTO group_chain_records (group_id, chain, seq, hash, record, created_at) VALUES ('g1', 'roster', ` + seq + `, ` + h + `, ` + record + `, CURRENT_TIMESTAMP)`))
		exec(blob(`INSERT INTO calendar_chain_records (calendar_id, chain, seq, hash, record, created_at) VALUES ('c1', 'grant', ` + seq + `, ` + h + `, ` + record + `, CURRENT_TIMESTAMP)`))
	}
	exec(`INSERT INTO orgs (id, status, seen_at) VALUES ('` + string(migrations.DefaultOrgID) + `', 'active', 0)`)
	exec(`INSERT INTO groups (id, display_name, created_at, updated_at) VALUES ('g1', 'G', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`)
	exec(`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, created_at) VALUES ('c1', 'group', 'c1', 'group', '', CURRENT_TIMESTAMP)`)
	write("1")
	if err := migrations.RunUntil(t.Context(), db, cfg.Driver, 71); err != nil {
		t.Fatal(err)
	}
	write("2")
	for _, table := range []string{"group_chain_records", "calendar_chain_records"} {
		var n int
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+table+` WHERE signer = ''`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 2 {
			t.Errorf("%s: %d records without a signer, want 2", table, n)
		}
	}
}
