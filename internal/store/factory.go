package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// Open initializes and returns the configured database store backend.
func Open(ctx context.Context, cfg config.DatabaseConfig) (Store, error) {
	return open(ctx, cfg, nil)
}

// OpenGuarded is Open for a multi-tenant install: every connection refuses a database that was restored
// and not fenced (RestoredError, restore_mark.go). cell is the first of KY_CELLS.
func OpenGuarded(ctx context.Context, cfg config.DatabaseConfig, marks RestoreMarks, cell string) (Store, error) {
	return open(ctx, cfg, newRestoreGuard(marks, cell))
}

func open(ctx context.Context, cfg config.DatabaseConfig, guard *restoreGuard) (Store, error) {
	driver := strings.ToLower(cfg.Driver)
	switch driver {
	case "sqlite", "sqlite3", "":
		if guard != nil {
			return nil, errors.New("only PostgreSQL has a restore mark")
		}
		return openSQLite(ctx, cfg.DSN)
	case "postgres", "postgresql", "pgx":
		return openPostgresAs(ctx, cfg.DSN, cfg.MaxOpenConns, cfg.MaxIdleConns, cfg.ConnMaxLifetime, guard, "")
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

// pgConnectTimeout bounds each PostgreSQL dial unless the DSN sets connect_timeout. database/sql
// opens connections for waiting callers in one background goroutine with no deadline of its own:
// one dial a router accepts and never answers would hold every slot behind it until TCP gives up,
// about two minutes.
const pgConnectTimeout = 5 * time.Second

// pgExpiresKey keys a pooled connection's own end of life in its pgconn CustomData.
const pgExpiresKey = "kycalendar.expires_at"

// pgLimitedKey marks a connection that has limitSession's limits.
const pgLimitedKey = "kycalendar.limited"

// limitSession gives a hosted server's connection an end to every wait for a lock (5 s), statement
// (60 s) and idle transaction (30 s). It asks after connecting: a pooler such as PgBouncer drops
// limits given as connection parameters. It only shortens what the role or the address set. It needs
// session pooling, as this server's advisory locks do.
func limitSession(ctx context.Context, c *pgx.Conn) error {
	_, err := c.Exec(ctx, `SELECT set_config(l.name, l.ms::text, false) FROM (VALUES
	('lock_timeout', 5000), ('statement_timeout', 60000), ('idle_in_transaction_session_timeout', 30000)) AS l(name, ms)
JOIN pg_settings s ON s.name = l.name WHERE s.setting::bigint = 0 OR s.setting::bigint > l.ms`)
	if err != nil {
		return fmt.Errorf("the database or its pooler does not take the session's time limits: %w", err)
	}
	return nil
}

// pgConfig parses a PostgreSQL DSN for the pool and for the connections outside it (ListenWakes,
// WithLock), with pgConnectTimeout unless the DSN or PGCONNECT_TIMEOUT sets a nonzero one.
func pgConfig(dsn string) (*pgx.ConnConfig, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = pgConnectTimeout
	}
	return cfg, nil
}

// openPGPool opens the pool. Each connection retires at its own time between 80% and 100% of
// lifetime, so connections a burst opened together are not all reopened together: one past its
// time is dropped the next time it is taken (ResetSession), and the pool's own lifetime limit
// closes any left idle.
// Once limit is set, a new connection takes limitSession's limits, and one from before is closed
// instead of being used again.
// guard, if any, is asked before anything else uses a new connection.
func openPGPool(cfg *pgx.ConnConfig, maxOpen, maxIdle int, lifetime time.Duration, limit *atomic.Bool, guard *restoreGuard) *sql.DB {
	db := stdlib.OpenDB(*cfg,
		stdlib.OptionAfterConnect(func(ctx context.Context, c *pgx.Conn) (err error) {
			defer func() {
				if err != nil { // pgx leaves the connection open
					closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
					defer cancel()
					_ = c.Close(closing)
				}
			}()
			c.PgConn().CustomData()[pgExpiresKey] = time.Now().Add(lifetime - rand.N(lifetime/5+1))
			if guard != nil {
				if err = guard.check(ctx, c); err != nil {
					return err
				}
			}
			if !limit.Load() {
				return nil
			}
			c.PgConn().CustomData()[pgLimitedKey] = true
			return limitSession(ctx, c)
		}),
		stdlib.OptionResetSession(func(_ context.Context, c *pgx.Conn) error {
			if at, ok := c.PgConn().CustomData()[pgExpiresKey].(time.Time); ok && time.Now().After(at) {
				return driver.ErrBadConn
			}
			if limit.Load() && c.PgConn().CustomData()[pgLimitedKey] == nil {
				return driver.ErrBadConn
			}
			return nil
		}),
	)
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(lifetime)
	db.SetConnMaxIdleTime(connMaxIdleTime)
	return db
}

func openPostgres(ctx context.Context, dsn string, maxOpen, maxIdle int, maxLifetime time.Duration) (Store, error) {
	return openPostgresAs(ctx, dsn, maxOpen, maxIdle, maxLifetime, nil, "")
}

// openPostgresAs is openPostgres with a guard, if any, and with every connection named application,
// if any (pg_stat_activity).
func openPostgresAs(ctx context.Context, dsn string, maxOpen, maxIdle int, maxLifetime time.Duration, guard *restoreGuard, application string) (Store, error) {
	cfg, err := pgConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open postgres database: %w", err)
	}
	if application != "" {
		cfg.RuntimeParams["application_name"] = application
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
	limit := new(atomic.Bool)
	db := openPGPool(cfg, maxOpen, maxIdle, maxLifetime, limit, guard)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to ping postgres database: %w", err)
	}

	s, err := newSQLStore(ctx, db, "postgres", "")
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	s.pgConfig, s.limitSessions, s.restore = cfg, limit, guard
	var lockTimeout, stmtTimeout string
	if err := db.QueryRowContext(ctx, `SELECT current_setting('lock_timeout'), current_setting('statement_timeout')`).Scan(&lockTimeout, &stmtTimeout); err == nil {
		if lockTimeout == "2s" && stmtTimeout == "10s" {
			s.hostedTimeoutsDefault = true
		}
	}
	return s, nil
}
