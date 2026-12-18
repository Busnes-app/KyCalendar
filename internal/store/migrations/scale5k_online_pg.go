package migrations

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	scale5kBackfillBatchSize = 1000
	scale5kOnlineLockName    = "scale5k_online"
	scale5kSwapNoWaitTries   = 15
	scale5kTransientMaxTries = 12
)

type scale5kConcurrentIndex struct {
	name string
	ddl  string
}

var scale5kPostgresIndexes = []scale5kConcurrentIndex{
	{
		name: "idx_scheduling_outbox_pending_sender",
		ddl:  `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_scheduling_outbox_pending_sender ON scheduling_outbox(sender_id) WHERE status = 'pending'`,
	},
	{
		name: "idx_scheduling_outbox_pending_org",
		ddl:  `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_scheduling_outbox_pending_org ON scheduling_outbox(org_id) WHERE status = 'pending'`,
	},
	{
		name: "idx_calendar_objects_org_cal_name",
		ddl:  `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_calendar_objects_org_cal_name ON calendar_objects(org_id, calendar_id, name)`,
	},
	{
		name: "idx_presence_pushes_due",
		ddl:  `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_presence_pushes_due ON presence_pushes(next_attempt_at) WHERE rev > done_rev`,
	},
}

// scale5kUsageAndIndexesPostgresStage1 is the short, lock-safe transactional stage of Migration 60
// on PostgreSQL. It creates the additive shadow tables and append-only dirty logs, and attaches
// non-destructive dirty-marker triggers while keeping the pre-60 org_usage table and triggers intact.
// Non-transactional index builds, bounded-batch backfill, dirty reconciliation, and the brief atomic
// trigger/view swap execute in completeScale5kOnlinePostgres.
func scale5kUsageAndIndexesPostgresStage1() string {
	return `CREATE TABLE IF NOT EXISTS owner_usage (
 owner_kind TEXT NOT NULL,
 owner_id TEXT NOT NULL,
 objects BIGINT NOT NULL DEFAULT 0,
 bytes BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY (owner_kind, owner_id)
);

CREATE TABLE IF NOT EXISTS org_usage_buckets (
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 bucket INTEGER NOT NULL CHECK (bucket >= 0 AND bucket < 64),
 bytes BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY (org_id, bucket)
);

CREATE TABLE IF NOT EXISTS org_usage_backfill_dirty (
 id BIGSERIAL PRIMARY KEY,
 org_id TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_org_usage_backfill_dirty_org ON org_usage_backfill_dirty(org_id, id);

CREATE TABLE IF NOT EXISTS owner_usage_backfill_dirty (
 id BIGSERIAL PRIMARY KEY,
 owner_kind TEXT NOT NULL,
 owner_id TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_owner_usage_backfill_dirty_owner ON owner_usage_backfill_dirty(owner_kind, owner_id, id);

CREATE OR REPLACE FUNCTION org_usage_backfill_mark_cal_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 INSERT INTO org_usage_backfill_dirty (org_id) VALUES (OLD.org_id);
 INSERT INTO owner_usage_backfill_dirty (owner_kind, owner_id) VALUES (OLD.owner_kind, OLD.owner_id);
 INSERT INTO owner_usage_backfill_dirty (owner_kind, owner_id)
 SELECT DISTINCT
  CASE WHEN o.invitation_recipient <> '' THEN 'user' ELSE OLD.owner_kind END,
  CASE WHEN o.invitation_sender <> '' THEN o.invitation_sender WHEN o.invitation_recipient <> '' THEN o.invitation_recipient ELSE OLD.owner_id END
 FROM calendar_objects o
 WHERE o.calendar_id = OLD.id AND (o.invitation_sender <> '' OR o.invitation_recipient <> '');
 RETURN OLD;
END $$;
DROP TRIGGER IF EXISTS org_usage_backfill_dirty_cal_delete ON calendars;
CREATE TRIGGER org_usage_backfill_dirty_cal_delete BEFORE DELETE ON calendars
FOR EACH ROW EXECUTE FUNCTION org_usage_backfill_mark_cal_delete();

CREATE OR REPLACE FUNCTION org_usage_backfill_mark_cal_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.owner_kind <> NEW.owner_kind OR OLD.owner_id <> NEW.owner_id THEN
  INSERT INTO owner_usage_backfill_dirty (owner_kind, owner_id) VALUES (OLD.owner_kind, OLD.owner_id);
  INSERT INTO owner_usage_backfill_dirty (owner_kind, owner_id) VALUES (NEW.owner_kind, NEW.owner_id);
 END IF;
 RETURN NULL;
END $$;
DROP TRIGGER IF EXISTS org_usage_backfill_dirty_cal_update ON calendars;
CREATE TRIGGER org_usage_backfill_dirty_cal_update AFTER UPDATE OF owner_kind, owner_id ON calendars
FOR EACH ROW EXECUTE FUNCTION org_usage_backfill_mark_cal_update();

CREATE OR REPLACE FUNCTION org_usage_backfill_mark_object() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
 c_kind TEXT;
 c_id TEXT;
 old_kind TEXT;
 old_id TEXT;
 new_kind TEXT;
 new_id TEXT;
BEGIN
 IF TG_OP = 'INSERT' THEN
  INSERT INTO org_usage_backfill_dirty (org_id) VALUES (NEW.org_id);
  SELECT owner_kind, owner_id INTO c_kind, c_id FROM calendars WHERE id = NEW.calendar_id;
  IF FOUND THEN
   new_kind := CASE WHEN NEW.invitation_recipient <> '' THEN 'user' ELSE c_kind END;
   new_id := CASE WHEN NEW.invitation_sender <> '' THEN NEW.invitation_sender WHEN NEW.invitation_recipient <> '' THEN NEW.invitation_recipient ELSE c_id END;
   INSERT INTO owner_usage_backfill_dirty (owner_kind, owner_id) VALUES (new_kind, new_id);
  END IF;
 ELSIF TG_OP = 'UPDATE' THEN
  INSERT INTO org_usage_backfill_dirty (org_id) VALUES (NEW.org_id);
  IF OLD.org_id <> NEW.org_id THEN
   INSERT INTO org_usage_backfill_dirty (org_id) VALUES (OLD.org_id);
  END IF;
  SELECT owner_kind, owner_id INTO c_kind, c_id FROM calendars WHERE id = NEW.calendar_id;
  IF FOUND THEN
   old_kind := CASE WHEN OLD.invitation_recipient <> '' THEN 'user' ELSE c_kind END;
   old_id := CASE WHEN OLD.invitation_sender <> '' THEN OLD.invitation_sender WHEN OLD.invitation_recipient <> '' THEN OLD.invitation_recipient ELSE c_id END;
   new_kind := CASE WHEN NEW.invitation_recipient <> '' THEN 'user' ELSE c_kind END;
   new_id := CASE WHEN NEW.invitation_sender <> '' THEN NEW.invitation_sender WHEN NEW.invitation_recipient <> '' THEN NEW.invitation_recipient ELSE c_id END;
   INSERT INTO owner_usage_backfill_dirty (owner_kind, owner_id) VALUES (old_kind, old_id);
   IF new_kind <> old_kind OR new_id <> old_id THEN
    INSERT INTO owner_usage_backfill_dirty (owner_kind, owner_id) VALUES (new_kind, new_id);
   END IF;
  END IF;
 ELSE
  INSERT INTO org_usage_backfill_dirty (org_id) VALUES (OLD.org_id);
  SELECT owner_kind, owner_id INTO c_kind, c_id FROM calendars WHERE id = OLD.calendar_id;
  IF FOUND THEN
   old_kind := CASE WHEN OLD.invitation_recipient <> '' THEN 'user' ELSE c_kind END;
   old_id := CASE WHEN OLD.invitation_sender <> '' THEN OLD.invitation_sender WHEN OLD.invitation_recipient <> '' THEN OLD.invitation_recipient ELSE c_id END;
   INSERT INTO owner_usage_backfill_dirty (owner_kind, owner_id) VALUES (old_kind, old_id);
  ELSIF OLD.invitation_recipient <> '' THEN
   old_id := CASE WHEN OLD.invitation_sender <> '' THEN OLD.invitation_sender ELSE OLD.invitation_recipient END;
   INSERT INTO owner_usage_backfill_dirty (owner_kind, owner_id) VALUES ('user', old_id);
  END IF;
 END IF;
 RETURN NULL;
END $$;
DROP TRIGGER IF EXISTS org_usage_backfill_dirty_track ON calendar_objects;
CREATE TRIGGER org_usage_backfill_dirty_track AFTER INSERT OR UPDATE OF data, sealed, plain_size, invitation_sender, invitation_recipient OR DELETE ON calendar_objects
FOR EACH ROW EXECUTE FUNCTION org_usage_backfill_mark_object();`
}

// isPGTransientRetryable reports PostgreSQL lock timeout (55P03), deadlock (40P01), or
// serialization failure (40001).
func isPGTransientRetryable(err error) bool {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return false
	}
	return pe.Code == "55P03" || pe.Code == "40P01" || pe.Code == "40001"
}

func retryPGTransient(ctx context.Context, maxTries int, fn func(attempt int) error) error {
	wait := 25 * time.Millisecond
	var lastErr error
	for attempt := 0; attempt < maxTries; attempt++ {
		if err := fn(attempt); err == nil {
			return nil
		} else if !isPGTransientRetryable(err) {
			return err
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		if wait < 500*time.Millisecond {
			wait = min(wait*2, 500*time.Millisecond)
		}
	}
	return lastErr
}

// withSchemaAdvisoryLock polls pg_try_advisory_lock on a dedicated discarded connection so
// waiting replicas never hold an open vxid that could deadlock CREATE INDEX CONCURRENTLY.
func withSchemaAdvisoryLock(ctx context.Context, db *sql.DB, name string, work func() error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer conn.Raw(func(any) error { return driver.ErrBadConn })

	wait := 20 * time.Millisecond
	for {
		var acquired bool
		if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(3, hashtext(current_schema() || ':' || $1))`, name).Scan(&acquired); err != nil {
			return fmt.Errorf("%s lock: %w", name, err)
		}
		if acquired {
			return work()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s lock: %w", name, ctx.Err())
		case <-time.After(wait):
		}
		if wait < 200*time.Millisecond {
			wait = min(wait*2, 200*time.Millisecond)
		}
	}
}

type scale5kOnlineState struct {
	orgUsageRelKind  string
	validIndexCount  int
	dirtyTablesExist bool
}

func (s scale5kOnlineState) complete() bool {
	return s.orgUsageRelKind == "v" && s.validIndexCount == len(scale5kPostgresIndexes) && !s.dirtyTablesExist
}

func queryScale5kOnlineState(ctx context.Context, q execer) (scale5kOnlineState, error) {
	var st scale5kOnlineState
	err := q.QueryRowContext(ctx, `SELECT
 COALESCE((SELECT c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = current_schema() AND c.relname = 'org_usage'), ''),
 (SELECT COUNT(*) FROM pg_index i
  JOIN pg_class c ON c.oid = i.indexrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = current_schema()
    AND i.indisvalid
    AND c.relname IN (
      'idx_scheduling_outbox_pending_sender',
      'idx_scheduling_outbox_pending_org',
      'idx_calendar_objects_org_cal_name',
      'idx_presence_pushes_due'
    )),
 EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = current_schema()
    AND c.relname IN ('org_usage_backfill_dirty', 'owner_usage_backfill_dirty'))`).
		Scan(&st.orgUsageRelKind, &st.validIndexCount, &st.dirtyTablesExist)
	return st, err
}

// completeScale5kOnlinePostgres runs the non-transactional online phase of Migration 60 on
// PostgreSQL: concurrent index builds, bounded-batch shadow backfill, dirty reconciliation, and
// the brief atomic trigger/view swap. Idempotent and safe under concurrent live writes and
// concurrent replica startup.
func completeScale5kOnlinePostgres(ctx context.Context, db *sql.DB) error {
	st, err := queryScale5kOnlineState(ctx, db)
	if err != nil {
		return fmt.Errorf("migration 60 online state: %w", err)
	}
	if st.complete() {
		return nil
	}
	return withSchemaAdvisoryLock(ctx, db, scale5kOnlineLockName, func() error {
		st, err := queryScale5kOnlineState(ctx, db)
		if err != nil {
			return fmt.Errorf("migration 60 online state: %w", err)
		}
		if st.complete() {
			return nil
		}
		if st.validIndexCount < len(scale5kPostgresIndexes) {
			if err := ensureScale5kIndexesConcurrently(ctx, db); err != nil {
				return err
			}
		}
		if st.orgUsageRelKind != "v" {
			if err := backfillScale5kOnline(ctx, db); err != nil {
				return err
			}
			if err := swapScale5kAtomically(ctx, db); err != nil {
				return err
			}
		} else if st.dirtyTablesExist {
			if err := cleanupScale5kDirtyObjects(ctx, db); err != nil {
				return err
			}
		}
		return nil
	})
}

func indexValidState(ctx context.Context, q execer, name string) (exists, valid bool, err error) {
	var isValid bool
	err = q.QueryRowContext(ctx, `SELECT i.indisvalid
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = current_schema() AND c.relname = $1`, name).Scan(&isValid)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, isValid, nil
}

func ensureScale5kIndexesConcurrently(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("migration 60 index conn: %w", err)
	}
	defer conn.Close()
	defer conn.Raw(func(any) error { return driver.ErrBadConn })

	// Bound lock waits to 5s, and disable statement_timeout on this discarded connection so large
	// online index builds do not trip a hosted 10s statement_timeout.
	if _, err := conn.ExecContext(ctx, `SET lock_timeout = '5s'; SET statement_timeout = '0';`); err != nil {
		return fmt.Errorf("migration 60 index timeouts: %w", err)
	}

	for _, idx := range scale5kPostgresIndexes {
		err := retryPGTransient(ctx, scale5kTransientMaxTries, func(int) error {
			exists, valid, err := indexValidState(ctx, conn, idx.name)
			if err != nil {
				return err
			}
			if exists && valid {
				return nil
			}
			if exists && !valid {
				if _, err := conn.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+idx.name); err != nil {
					return err
				}
			}
			if _, err := conn.ExecContext(ctx, idx.ddl); err != nil {
				return err
			}
			exists, valid, err = indexValidState(ctx, conn, idx.name)
			if err != nil {
				return err
			}
			if !exists || !valid {
				return &pgconn.PgError{Code: "55P03", Message: "index " + idx.name + " not valid after concurrent build"}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("migration 60 concurrent index %s: %w", idx.name, err)
		}
	}
	return nil
}

func backfillScale5kOnline(ctx context.Context, db *sql.DB) error {
	// Reset shadow tables cleanly so restarts after a mid-backfill crash never double-count.
	// Dirty logs are intentionally preserved so concurrent writes committed before the scan are
	// never dropped.
	if err := retryPGTransient(ctx, scale5kTransientMaxTries, func(int) error {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM owner_usage;
DELETE FROM org_usage_buckets;
INSERT INTO org_usage_buckets (org_id, bucket, bytes)
SELECT org_id, 0, 0 FROM org_usage
ON CONFLICT (org_id, bucket) DO NOTHING;`); err != nil {
			return err
		}
		return tx.Commit()
	}); err != nil {
		return fmt.Errorf("migration 60 backfill reset: %w", err)
	}

	oBytes := ObjectBytes("o")
	bBucket := bucketExpr("b.calendar_id", true)
	batchQuery := `WITH batch AS (
 SELECT o.calendar_id, o.name, o.org_id,
        CASE WHEN o.invitation_recipient <> '' THEN 'user' ELSE c.owner_kind END AS owner_kind,
        CASE WHEN o.invitation_sender <> '' THEN o.invitation_sender
             WHEN o.invitation_recipient <> '' THEN o.invitation_recipient
             ELSE c.owner_id END AS owner_id,
        ` + oBytes + ` AS obj_bytes
 FROM calendar_objects o
 JOIN calendars c ON c.id = o.calendar_id
 WHERE ($1 = FALSE OR (o.calendar_id, o.name) > ($2, $3))
 ORDER BY o.calendar_id, o.name
 LIMIT ` + strconv.Itoa(scale5kBackfillBatchSize) + `
),
ins_owner AS (
 INSERT INTO owner_usage (owner_kind, owner_id, objects, bytes)
 SELECT owner_kind, owner_id, COUNT(*), COALESCE(SUM(obj_bytes), 0)
 FROM batch
 GROUP BY owner_kind, owner_id
 ON CONFLICT (owner_kind, owner_id) DO UPDATE
 SET objects = owner_usage.objects + EXCLUDED.objects,
     bytes = owner_usage.bytes + EXCLUDED.bytes
),
ins_org AS (
 INSERT INTO org_usage_buckets (org_id, bucket, bytes)
 SELECT b.org_id, ` + bBucket + `, COALESCE(SUM(b.obj_bytes), 0)
 FROM batch b
 WHERE EXISTS (SELECT 1 FROM org_usage u WHERE u.org_id = b.org_id)
 GROUP BY b.org_id, ` + bBucket + `
 ON CONFLICT (org_id, bucket) DO UPDATE
 SET bytes = org_usage_buckets.bytes + EXCLUDED.bytes
)
SELECT COUNT(*),
       COALESCE((SELECT calendar_id FROM batch ORDER BY calendar_id DESC, name DESC LIMIT 1), ''),
       COALESCE((SELECT name FROM batch ORDER BY calendar_id DESC, name DESC LIMIT 1), '')
FROM batch`

	hasCursor := false
	lastCal, lastName := "", ""
	for {
		var count int
		var nextCal, nextName string
		err := retryPGTransient(ctx, scale5kTransientMaxTries, func(int) error {
			tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, batchQuery, hasCursor, lastCal, lastName).Scan(&count, &nextCal, &nextName); err != nil {
				return err
			}
			return tx.Commit()
		})
		if err != nil {
			return fmt.Errorf("migration 60 backfill batch: %w", err)
		}
		if count < scale5kBackfillBatchSize {
			break
		}
		hasCursor = true
		lastCal, lastName = nextCal, nextName
	}

	// Drain accumulated dirty orgs and owners online in short transactions (up to 2 passes so
	// sustained write load still advances promptly to the final atomic swap).
	for range 2 {
		orgs, err := listDirtyOrgs(ctx, db, 1000)
		if err != nil {
			return fmt.Errorf("migration 60 list dirty orgs: %w", err)
		}
		for _, orgID := range orgs {
			if err := reconcileDirtyOrgOnline(ctx, db, orgID); err != nil {
				return fmt.Errorf("migration 60 reconcile dirty org %s: %w", orgID, err)
			}
		}
		owners, err := listDirtyOwners(ctx, db, 1000)
		if err != nil {
			return fmt.Errorf("migration 60 list dirty owners: %w", err)
		}
		for _, ow := range owners {
			if err := reconcileDirtyOwnerOnline(ctx, db, ow.kind, ow.id); err != nil {
				return fmt.Errorf("migration 60 reconcile dirty owner %s/%s: %w", ow.kind, ow.id, err)
			}
		}
		if len(orgs) == 0 && len(owners) == 0 {
			break
		}
	}
	return nil
}

type dirtyOwner struct {
	kind string
	id   string
}

func listDirtyOrgs(ctx context.Context, db *sql.DB, limit int) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT org_id FROM org_usage_backfill_dirty ORDER BY org_id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var orgID string
		if err := rows.Scan(&orgID); err != nil {
			return nil, err
		}
		out = append(out, orgID)
	}
	return out, rows.Err()
}

func listDirtyOwners(ctx context.Context, db *sql.DB, limit int) ([]dirtyOwner, error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT owner_kind, owner_id FROM owner_usage_backfill_dirty ORDER BY owner_kind, owner_id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dirtyOwner
	for rows.Next() {
		var d dirtyOwner
		if err := rows.Scan(&d.kind, &d.id); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func formatInt64CSV(ids []int64) string {
	var b strings.Builder
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(id, 10))
	}
	return b.String()
}

func orgAdvisoryKey(orgID string) string {
	if orgID == DefaultOrgID {
		return "calendar-total"
	}
	return "calendar-total:" + orgID
}

func reconcileOrgBucketsTx(ctx context.Context, tx *sql.Tx, orgID string) error {
	oBytes := ObjectBytes("o")
	oBucket := bucketExpr("o.calendar_id", true)
	if _, err := tx.ExecContext(ctx, `DELETE FROM org_usage_buckets WHERE org_id = $1`, orgID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO org_usage_buckets (org_id, bucket, bytes)
SELECT org_id, 0, 0 FROM org_usage WHERE org_id = $1`, orgID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO org_usage_buckets (org_id, bucket, bytes)
SELECT o.org_id, `+oBucket+`, COALESCE(SUM(`+oBytes+`), 0)
FROM calendar_objects o
WHERE o.org_id = $1 AND EXISTS (SELECT 1 FROM org_usage u WHERE u.org_id = o.org_id)
GROUP BY o.org_id, `+oBucket+`
ON CONFLICT (org_id, bucket) DO UPDATE SET bytes = org_usage_buckets.bytes + EXCLUDED.bytes`, orgID)
	return err
}

func reconcileDirtyOrgOnline(ctx context.Context, db *sql.DB, orgID string) error {
	return retryPGTransient(ctx, scale5kTransientMaxTries, func(int) error {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, orgAdvisoryKey(orgID)); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM org_usage_backfill_dirty WHERE org_id = $1`, orgID)
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(ids) == 0 {
			return tx.Commit()
		}
		if err := reconcileOrgBucketsTx(ctx, tx, orgID); err != nil {
			return err
		}
		// Delete only the exact committed dirty IDs snapshotted before reconciliation so any
		// concurrent write committing after our snapshot retains its dirty row for Step 2c.
		if _, err := tx.ExecContext(ctx, `DELETE FROM org_usage_backfill_dirty WHERE id = ANY(string_to_array($1, ',')::bigint[])`, formatInt64CSV(ids)); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func reconcileOwnerUsageTx(ctx context.Context, tx *sql.Tx, ownerKind, ownerID string) error {
	oBytes := ObjectBytes("o")
	var cnt, tot int64
	err := tx.QueryRowContext(ctx, `WITH cand AS (
 SELECT o.calendar_id, o.name
 FROM calendar_objects o
 JOIN calendars c ON c.id = o.calendar_id
 WHERE c.owner_kind = $1 AND c.owner_id = $2
 UNION
 SELECT o.calendar_id, o.name
 FROM calendar_objects o
 WHERE $1 = 'user' AND o.invitation_sender = $2 AND o.invitation_recipient <> ''
 UNION
 SELECT o.calendar_id, o.name
 FROM calendar_objects o
 JOIN users u ON u.id = $2
 WHERE $1 = 'user' AND o.org_id = u.org_id AND (o.invitation_recipient = $2 OR o.invitation_sender = $2)
)
SELECT COUNT(*), COALESCE(SUM(`+oBytes+`), 0)
FROM cand
JOIN calendar_objects o ON o.calendar_id = cand.calendar_id AND o.name = cand.name
JOIN calendars c ON c.id = o.calendar_id
WHERE (CASE WHEN o.invitation_recipient <> '' THEN 'user' ELSE c.owner_kind END) = $1
  AND (CASE WHEN o.invitation_sender <> '' THEN o.invitation_sender
            WHEN o.invitation_recipient <> '' THEN o.invitation_recipient
            ELSE c.owner_id END) = $2`, ownerKind, ownerID).Scan(&cnt, &tot)
	if err != nil {
		return err
	}
	if cnt == 0 {
		_, err = tx.ExecContext(ctx, `DELETE FROM owner_usage WHERE owner_kind = $1 AND owner_id = $2`, ownerKind, ownerID)
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO owner_usage (owner_kind, owner_id, objects, bytes)
VALUES ($1, $2, $3, $4)
ON CONFLICT (owner_kind, owner_id) DO UPDATE SET objects = EXCLUDED.objects, bytes = EXCLUDED.bytes`, ownerKind, ownerID, cnt, tot)
	return err
}

func reconcileDirtyOwnerOnline(ctx context.Context, db *sql.DB, ownerKind, ownerID string) error {
	return retryPGTransient(ctx, scale5kTransientMaxTries, func(int) error {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM owner_usage_backfill_dirty WHERE owner_kind = $1 AND owner_id = $2`, ownerKind, ownerID)
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(ids) == 0 {
			return tx.Commit()
		}
		if err := reconcileOwnerUsageTx(ctx, tx, ownerKind, ownerID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM owner_usage_backfill_dirty WHERE id = ANY(string_to_array($1, ',')::bigint[])`, formatInt64CSV(ids)); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func swapScale5kAtomically(ctx context.Context, db *sql.DB) error {
	wait := 10 * time.Millisecond
	var lastErr error
	const maxSwapTries = scale5kSwapNoWaitTries + scale5kTransientMaxTries
	for attempt := 0; attempt < maxSwapTries; attempt++ {
		noWait := attempt < scale5kSwapNoWaitTries
		err := trySwapScale5kOnce(ctx, db, noWait)
		if err == nil {
			return nil
		}
		if !isPGTransientRetryable(err) {
			return fmt.Errorf("migration 60 atomic swap: %w", err)
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		if noWait {
			if wait < 30*time.Millisecond {
				wait += 5 * time.Millisecond
			}
		} else if wait < 500*time.Millisecond {
			wait = min(wait*2, 500*time.Millisecond)
		}
	}
	return fmt.Errorf("migration 60 atomic swap: %w", lastErr)
}

func trySwapScale5kOnce(ctx context.Context, db *sql.DB, noWait bool) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
		return err
	}

	// Acquire locks in canonical write order (calendars -> calendar_objects -> org_usage).
	// Early attempts use NOWAIT so the swap never queues behind live traffic or deadlocks;
	// later attempts fall back to the 2s bounded lock_timeout for guaranteed forward progress
	// under continuous saturation.
	suffix := ""
	if noWait {
		suffix = " NOWAIT"
	}
	for _, stmt := range []string{
		`LOCK TABLE calendars IN SHARE ROW EXCLUSIVE MODE` + suffix,
		`LOCK TABLE calendar_objects IN SHARE ROW EXCLUSIVE MODE` + suffix,
		`LOCK TABLE org_usage IN ACCESS EXCLUSIVE MODE` + suffix,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}

	// Re-check inside the locked transaction in case another path already completed the swap.
	var relKind string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = current_schema() AND c.relname = 'org_usage'), '')`).Scan(&relKind); err != nil {
		return err
	}
	if relKind == "v" {
		return tx.Commit()
	}

	// Seed any newly created orgs before reconciling remaining dirty deltas.
	if _, err := tx.ExecContext(ctx, `INSERT INTO org_usage_buckets (org_id, bucket, bytes)
SELECT org_id, 0, 0 FROM org_usage
ON CONFLICT (org_id, bucket) DO NOTHING`); err != nil {
		return err
	}

	// Reconcile any final dirty orgs written after Step 2b finished.
	dirtyOrgRows, err := tx.QueryContext(ctx, `SELECT DISTINCT org_id FROM org_usage_backfill_dirty`)
	if err != nil {
		return err
	}
	var dirtyOrgs []string
	for dirtyOrgRows.Next() {
		var orgID string
		if err := dirtyOrgRows.Scan(&orgID); err != nil {
			dirtyOrgRows.Close()
			return err
		}
		dirtyOrgs = append(dirtyOrgs, orgID)
	}
	if err := dirtyOrgRows.Close(); err != nil {
		return err
	}
	for _, orgID := range dirtyOrgs {
		if err := reconcileOrgBucketsTx(ctx, tx, orgID); err != nil {
			return err
		}
	}

	// Reconcile any final dirty owners written after Step 2b finished.
	dirtyOwnerRows, err := tx.QueryContext(ctx, `SELECT DISTINCT owner_kind, owner_id FROM owner_usage_backfill_dirty`)
	if err != nil {
		return err
	}
	var dirtyOwners []dirtyOwner
	for dirtyOwnerRows.Next() {
		var d dirtyOwner
		if err := dirtyOwnerRows.Scan(&d.kind, &d.id); err != nil {
			dirtyOwnerRows.Close()
			return err
		}
		dirtyOwners = append(dirtyOwners, d)
	}
	if err := dirtyOwnerRows.Close(); err != nil {
		return err
	}
	for _, ow := range dirtyOwners {
		if err := reconcileOwnerUsageTx(ctx, tx, ow.kind, ow.id); err != nil {
			return err
		}
	}

	// Swap triggers, drop temporary dirty tracking objects, and atomically replace org_usage
	// base table with the sharded view.
	swapDDL := `DROP TRIGGER IF EXISTS org_usage_backfill_dirty_cal_delete ON calendars;
DROP TRIGGER IF EXISTS org_usage_backfill_dirty_cal_update ON calendars;
DROP TRIGGER IF EXISTS org_usage_backfill_dirty_track ON calendar_objects;
DROP TRIGGER IF EXISTS org_usage_track ON calendar_objects;
DROP FUNCTION IF EXISTS org_usage_track();
DROP TABLE IF EXISTS org_usage_backfill_dirty;
DROP TABLE IF EXISTS owner_usage_backfill_dirty;
DROP FUNCTION IF EXISTS org_usage_backfill_mark_object();
DROP FUNCTION IF EXISTS org_usage_backfill_mark_cal_delete();
DROP FUNCTION IF EXISTS org_usage_backfill_mark_cal_update();
DROP VIEW calendar_usage;
DROP TABLE org_usage;
CREATE VIEW org_usage AS SELECT org_id, CAST(COALESCE(SUM(bytes), 0) AS BIGINT) AS bytes FROM org_usage_buckets GROUP BY org_id;
CREATE VIEW calendar_usage AS SELECT 1 AS id, CAST(COALESCE(SUM(bytes), 0) AS BIGINT) AS bytes FROM org_usage_buckets;
` + scale5kPostgresFinalTriggers()
	if _, err := tx.ExecContext(ctx, swapDDL); err != nil {
		return err
	}
	return tx.Commit()
}

func cleanupScale5kDirtyObjects(ctx context.Context, db *sql.DB) error {
	return retryPGTransient(ctx, scale5kTransientMaxTries, func(int) error {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS org_usage_backfill_dirty;
DROP TABLE IF EXISTS owner_usage_backfill_dirty;
DROP FUNCTION IF EXISTS org_usage_backfill_mark_object();
DROP FUNCTION IF EXISTS org_usage_backfill_mark_cal_delete();
DROP FUNCTION IF EXISTS org_usage_backfill_mark_cal_update();`); err != nil {
			return err
		}
		return tx.Commit()
	})
}
