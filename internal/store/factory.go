package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/config"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// Open initializes and returns the configured database store backend.
func Open(ctx context.Context, cfg config.DatabaseConfig) (Store, error) {
	driver := strings.ToLower(cfg.Driver)
	switch driver {
	case "sqlite", "sqlite3", "":
		return openSQLite(ctx, cfg.DSN)
	case "postgres", "postgresql", "pgx":
		return openPostgres(ctx, cfg.DSN, cfg.MaxOpenConns, cfg.MaxIdleConns, cfg.ConnMaxLifetime)
	default:
		return nil, fmt.Errorf("unsupported database driver: %q (supported: sqlite, postgres)", cfg.Driver)
	}
}

func openSQLite(ctx context.Context, dsn string) (Store, error) {
	filePath := dsn
	if idx := strings.Index(dsn, "?"); idx != -1 {
		filePath = dsn[:idx]
	}

	dir := filepath.Dir(filePath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("failed to create sqlite directory %s: %w", dir, err)
		}
	}

	// Each default the DSN does not set itself; foreign keys always, last, so they win: every
	// ON DELETE CASCADE depends on them. secure_delete zeroes freed bytes, so plaintext that sealing
	// replaced or a purge deleted is not left on free pages (CE2).
	for _, p := range []string{"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(NORMAL)", "secure_delete(ON)", "foreign_keys(ON)"} {
		name := p[:strings.Index(p, "(")]
		if name == "foreign_keys" || !strings.Contains(strings.ToLower(dsn), "_pragma="+name) {
			delim := "?"
			if strings.Contains(dsn, "?") {
				delim = "&"
			}
			dsn += delim + "_pragma=" + p
		}
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlite database: %w", err)
	}

	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	var fk int
	if err := db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to ping sqlite database: %w", err)
	}
	if fk != 1 {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite foreign keys are off; every ON DELETE CASCADE depends on them")
	}

	lockPath, err := canonicalPath(filePath)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return newSQLStore(ctx, db, "sqlite", lockPath)
}

// connMaxIdleTime closes a pooled PostgreSQL connection unused this long, so a pool that keeps
// as many idle connections as open ones still shrinks when the load stops.
const connMaxIdleTime = 5 * time.Minute

func openPostgres(ctx context.Context, dsn string, maxOpen, maxIdle int, maxLifetime time.Duration) (Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open postgres database: %w", err)
	}

	if maxOpen <= 0 {
		maxOpen = 25
	}
	if maxIdle <= 0 {
		maxIdle = maxOpen
	}
	if maxLifetime <= 0 {
		maxLifetime = 15 * time.Minute
	}

	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(maxLifetime)
	db.SetConnMaxIdleTime(connMaxIdleTime)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to ping postgres database: %w", err)
	}

	s, err := newSQLStore(ctx, db, "postgres", "")
	if err != nil {
		return nil, err
	}
	s.dsn = dsn
	var lockTimeout, stmtTimeout string
	if err := db.QueryRowContext(ctx, `SELECT current_setting('lock_timeout'), current_setting('statement_timeout')`).Scan(&lockTimeout, &stmtTimeout); err == nil {
		if lockTimeout == "2s" && stmtTimeout == "10s" {
			s.hostedTimeoutsDefault = true
		}
	}
	return s, nil
}
