package migrations_test

import (
	"testing"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// Migration 68: no org's export is allowed until KyIdentity says so again, which the next poll asks
// for from the start: an org it answered before the column existed is not listed again by itself.
func TestMigration68AsksForEveryOrgAgain(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	db := rawOpen(t, cfg.Driver, cfg.DSN)
	defer db.Close()
	if err := migrations.RunUntil(t.Context(), db, cfg.Driver, 67); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO orgs (id, status, revision, enabled) VALUES ('org-unpaid', 'suspended', 7, TRUE)`,
		`INSERT INTO server_settings (key, value, updated_at) VALUES ('tenancy_orgs_since', '7', CURRENT_TIMESTAMP), ('other', 'kept', CURRENT_TIMESTAMP)`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrations.RunUntil(t.Context(), db, cfg.Driver, 68); err != nil {
		t.Fatal(err)
	}
	var export, cursors, others int
	if err := db.QueryRowContext(t.Context(), `SELECT export_revision, (SELECT COUNT(*) FROM server_settings WHERE key = 'tenancy_orgs_since'),
(SELECT COUNT(*) FROM server_settings WHERE key = 'other') FROM orgs WHERE id = 'org-unpaid'`).Scan(&export, &cursors, &others); err != nil {
		t.Fatal(err)
	}
	if export != 0 || cursors != 0 || others != 1 {
		t.Errorf("export of revision %d, cursors %d, other settings %d", export, cursors, others)
	}
}
