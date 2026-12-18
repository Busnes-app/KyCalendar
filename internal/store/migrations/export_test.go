package migrations

import (
	"context"
	"database/sql"
)

// RunUntil migrates db up to and including version, so an upgrade test can start from an
// older schema.
func RunUntil(ctx context.Context, db *sql.DB, driver string, version int) error {
	if _, err := db.ExecContext(ctx, initTable(driver)); err != nil {
		return err
	}
	for _, m := range registry {
		if m.Version > version {
			break
		}
		if err := apply(ctx, db, driver, m, false); err != nil {
			return err
		}
	}
	if driver == "postgres" && version >= 60 {
		return completeScale5kOnlinePostgres(ctx, db)
	}
	return nil
}

// RunMigration60Stage1Only applies only the transactional Stage 1 of Migration 60 on PostgreSQL,
// without executing completeScale5kOnlinePostgres, so crash-recovery tests can inspect and mutate
// the intermediate state before restarting store.Open.
func RunMigration60Stage1Only(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, initTable("postgres")); err != nil {
		return err
	}
	for _, m := range registry {
		if m.Version != 60 {
			continue
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if err := apply(ctx, tx, "postgres", m, false); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit()
	}
	return nil
}
