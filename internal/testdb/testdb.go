// Package testdb hands tests an isolated database configuration.
//
// Default backend is a throwaway SQLite file. Set KY_TEST_POSTGRES_DSN to run
// the same tests against a real Postgres instance; each caller gets its own
// schema, dropped on cleanup.
package testdb

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/store/migrations"
)

// Config returns a database config pointing at an isolated, empty database.
func Config(t *testing.T) config.DatabaseConfig {
	t.Helper()

	dsn := os.Getenv("KY_TEST_POSTGRES_DSN")
	if dsn == "" {
		return config.DatabaseConfig{
			Driver: "sqlite",
			DSN:    filepath.Join(t.TempDir(), "test.db"),
		}
	}
	return postgresConfig(t, dsn)
}

func postgresConfig(t *testing.T, dsn string) config.DatabaseConfig {
	t.Helper()

	// The "pgx" driver is registered by the store package, which every caller imports.
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("testdb: open postgres: %v", err)
	}
	admin.SetMaxOpenConns(1)
	admin.SetMaxIdleConns(0)

	schema := "t_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(context.Background(), "CREATE SCHEMA "+schema); err != nil {
		_ = admin.Close()
		t.Fatalf("testdb: create schema %s: %v", schema, err)
	}

	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close()
	})

	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}

	return config.DatabaseConfig{
		Driver:       "postgres",
		DSN:          dsn + sep + "search_path=" + schema,
		MaxIdleConns: 1,
	}
}

// pgCloneMu serializes CREATE DATABASE ... TEMPLATE calls against pgTemplate: PostgreSQL
// refuses concurrent clones of the same template database with SQLSTATE 55006.
var pgCloneMu sync.Mutex

// pgTemplateCreated tracks whether pgTemplate was invoked in this test binary so DropTemplate
// does not create a template database only to immediately drop it.
var pgTemplateCreated atomic.Bool

// Seeded returns Migrated(t) with SQLite already seeded at its path, ready for store.Open
// without re-running migrations on either backend.
func Seeded(t *testing.T) config.DatabaseConfig {
	t.Helper()
	cfg := Migrated(t)
	if cfg.Driver == "sqlite" {
		SeedSQLite(t, cfg.DSN)
	}
	return cfg
}

// Migrated is Config for a store opened at once. On PostgreSQL it is a database of its own,
// cloned from one every migration ran on (made once per process; DropTemplate removes it), and
// dropped on cleanup: under -race migrating a fresh schema takes about half a second, a clone
// a few tens of milliseconds. It needs the CREATEDB privilege. On SQLite it is Config; seed it
// with SeedSQLite once its path is final.
func Migrated(t *testing.T) config.DatabaseConfig {
	t.Helper()
	dsn := os.Getenv("KY_TEST_POSTGRES_DSN")
	if dsn == "" {
		return Config(t)
	}
	tmpl, err := pgTemplate()
	if err != nil {
		t.Fatalf("testdb: migrated PostgreSQL template: %v", err)
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("testdb: open postgres: %v", err)
	}
	admin.SetMaxOpenConns(1)
	admin.SetMaxIdleConns(0)
	name := "t_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx := context.Background()
	// WAL_LOG (the default since 15) copies block by block; FILE_COPY would checkpoint per test.
	pgCloneMu.Lock()
	_, err = admin.ExecContext(ctx, "CREATE DATABASE "+name+" TEMPLATE "+tmpl+" STRATEGY WAL_LOG")
	pgCloneMu.Unlock()
	if err != nil {
		_ = admin.Close()
		t.Fatalf("testdb: clone %s: %v", tmpl, err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)")
		_ = admin.Close()
	})
	clone, err := withDatabase(dsn, name)
	if err != nil {
		t.Fatal(err)
	}
	// Each copy its own sync epoch, as a fresh migration gives.
	db, err := sql.Open("pgx", clone)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `UPDATE calendar_meta SET value = substr(md5(random()::text), 1, 16) WHERE key = 'sync_epoch'`); err != nil {
		t.Fatalf("testdb: clone %s: %v", name, err)
	}
	return config.DatabaseConfig{Driver: "postgres", DSN: clone, MaxIdleConns: 1}
}

// pgTemplate is the name of a database every migration ran on, made once per test process.
var pgTemplate = sync.OnceValues(func() (string, error) {
	pgTemplateCreated.Store(true)
	dsn := os.Getenv("KY_TEST_POSTGRES_DSN")
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		return "", err
	}
	defer admin.Close()
	name := "kycal_tmpl_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx := context.Background()
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		return "", err
	}
	tdsn, err := withDatabase(dsn, name)
	if err != nil {
		return "", err
	}
	db, err := sql.Open("pgx", tdsn)
	if err != nil {
		return "", err
	}
	err = migrations.Run(ctx, db, "postgres")
	// A clone needs the template without connections.
	if cerr := db.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_, _ = admin.ExecContext(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		return "", err
	}
	return name, nil
})

// DropTemplate drops Migrated's template, if this process made one. Call it from TestMain after
// m.Run; a run killed before then leaves a kycal_tmpl_* database behind.
func DropTemplate() {
	if !pgTemplateCreated.Load() {
		return
	}
	dsn := os.Getenv("KY_TEST_POSTGRES_DSN")
	if dsn == "" {
		return
	}
	name, err := pgTemplate()
	if err != nil {
		return
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		return
	}
	defer admin.Close()
	_, _ = admin.ExecContext(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)")
}

// withDatabase is the URL dsn naming database name instead.
func withDatabase(dsn, name string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return "", errors.New("testdb: KY_TEST_POSTGRES_DSN must be a postgres:// URL")
	}
	u.Path = "/" + name
	return u.String(), nil
}

// migratedSQLite is the bytes of a SQLite database every migration ran on, made once per test
// process. Under -race the pure-Go SQLite takes about half a second for the migrations, most of
// a short test's time; copying the result takes none.
var migratedSQLite = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "kycal-testdb-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "template.db")
	db, err := sql.Open("sqlite", config.SQLiteDSN(path))
	if err != nil {
		return nil, err
	}
	err = migrations.Run(context.Background(), db, "sqlite")
	if err == nil {
		// One self-contained file: no WAL left beside it.
		_, err = db.Exec(`PRAGMA journal_mode=DELETE`)
	}
	if cerr := db.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

// SeedSQLite writes, at the database path of the SQLite dsn, a database every migration already
// ran on, with a sync epoch of its own, so a store opened on it skips them. A dsn that is not a
// file path (PostgreSQL), or a file that already exists, is left alone. It is for tests that
// open the store at once; Config still hands out an empty database for migration tests.
func SeedSQLite(t testing.TB, dsn string) {
	t.Helper()
	path, _, _ := strings.Cut(dsn, "?")
	if strings.HasPrefix(path, "postgres") || path == "" {
		return
	}
	tmpl, err := migratedSQLite()
	if err != nil {
		t.Fatalf("testdb: migrated SQLite template: %v", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return
	}
	if err != nil {
		t.Fatalf("testdb: seed %s: %v", path, err)
	}
	_, err = f.Write(tmpl)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatalf("testdb: seed %s: %v", path, err)
	}
	db, err := sql.Open("sqlite", path+"?_pragma=synchronous(OFF)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE calendar_meta SET value = lower(hex(randomblob(8))) WHERE key = 'sync_epoch'`); err != nil {
		t.Fatalf("testdb: seed %s: %v", path, err)
	}
}

// CalendarKey gives a calendar the first version of a key, as a browser's create does, so that a store
// takes entries sealed under it.
func CalendarKey(t testing.TB, cfg config.DatabaseConfig, calendarID string) {
	t.Helper()
	db, err := sql.Open(map[string]string{"sqlite": "sqlite", "postgres": "pgx"}[cfg.Driver], cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(context.Background(), `INSERT INTO calendar_keys (calendar_id, version, public_key) VALUES ($1, 1, $2)`, calendarID, []byte{1}); err != nil {
		t.Fatalf("testdb: calendar key: %v", err)
	}
}
