package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/jackc/pgx/v5"
)

// restoredFenceSetting is the last restore fenced here (RestoredFence).
const restoredFenceSetting = "restored_database"

// RestoredFence names one restore of this database, and when and with which new mark it was fenced.
type RestoredFence struct {
	Restore string    `json:"restore"` // the operator's name for it, such as the backup's label
	Reason  string    `json:"reason"`
	At      time.Time `json:"at"`
	Mark    int64     `json:"mark"`
}

var (
	// ErrOthersConnected is a fence while something else is connected to the database.
	ErrOthersConnected = errors.New("others are connected to this database")
	// ErrFenceUsed refuses the name of an earlier fence: a database fenced for one restore, backed up
	// and restored again carries that name, and what it holds is old again.
	ErrFenceUsed = errors.New("this restore was already fenced, and the database was used after that")
)

var errEmptyDatabase = errors.New("this database is empty: is it the restored one?")

// RestoredReport is what a fence would find and end: counts and times, no names.
type RestoredReport struct {
	Schema, Known int // the database's schema and this version's
	Tenancy       Tenancy
	ReplicaConfig string // config.ReplicaConfigSetting as stored
	LastWrite     string // the last write with a time, to compare with the time of the backup
	Customers     int    // orgs but the staff's and deleted ones
	Ends          []string
	Mark, Bucket  int64          // the restore marks here and in the bucket, 0 for none
	Unmarked      bool           // no mark here, but the bucket has one
	Missing       bool           // a mark here, but the bucket has none of this database
	Last          *RestoredFence // the last fence
	Others        string         // who else is connected, "" for nobody
}

// Behind reports whether the marks show that the database was restored.
func (r RestoredReport) Behind() bool { return r.Unmarked || r.Mark < r.Bucket }

// restoredEnds is what ResetAfterRestore deletes, by what an operator calls the rows. Sign-ins that are over
// and only kept (idleKept) don't count.
var restoredEnds = []struct{ name, from string }{
	{"sign-ins", "sessions WHERE expires_at > 'epoch'"}, {"unfinished second factors", "mfa_challenges"}, {"device pairings", "device_pairings"},
	{"app passwords", "app_passwords"}, {"queued invitations", "scheduling_outbox WHERE status = 'pending'"},
}

// ReadRestored reads the report in one transaction that cannot write, without bringing the schema up to
// date. application names its connection, which tells it from everybody else's.
func ReadRestored(ctx context.Context, cfg config.DatabaseConfig, marks RestoreMarks, cell, application string) (r RestoredReport, err error) {
	pg, err := pgConfig(cfg.DSN)
	if err != nil {
		return r, err
	}
	pg.RuntimeParams["application_name"] = application
	conn, err := pgx.ConnectConfig(ctx, pg)
	if err != nil {
		return r, err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	p, err := newRestoreGuard(marks, cell).position(ctx, conn)
	if err != nil {
		return r, err
	}
	if p.fresh {
		return r, errEmptyDatabase
	}
	r.Mark = p.mark
	if p.id == "" {
		r.Unmarked, err = marks.Any(ctx, p.cell)
	} else {
		r.Bucket, err = marks.Highest(ctx, p.cell, p.id)
		r.Missing = r.Bucket == 0
	}
	if err != nil {
		return r, err
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return r, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	r.Known = migrations.LatestVersion()
	var mode, staff, fence string
	setting := func(key string) string {
		return `COALESCE((SELECT value FROM server_settings WHERE key = '` + key + `'), '')`
	}
	// The audit log may be short or empty. A running server renews the restore mark's row every
	// RestoreMarkInterval, so the settings tell the time also when nobody did anything.
	if err := tx.QueryRow(ctx, `SELECT (SELECT COALESCE(MAX(version), 0) FROM schema_migrations), `+
		setting(TenancySetting)+`, `+setting(StaffOrgSetting)+`, `+setting(StorageCellSetting)+`, `+
		setting(config.ReplicaConfigSetting)+`, `+setting(restoredFenceSetting)+`,
COALESCE(GREATEST((SELECT MAX(created_at) FROM audit_records), (SELECT MAX(updated_at) FROM server_settings))::text, ''),
(SELECT COUNT(*) FROM orgs WHERE status <> 'deleted' AND id <> $1 AND id <> `+setting(StaffOrgSetting)+`)`, string(DefaultOrg)).
		Scan(&r.Schema, &mode, &staff, &r.Tenancy.Cell, &r.ReplicaConfig, &fence, &r.LastWrite, &r.Customers); err != nil {
		return r, err
	}
	r.Tenancy.Multi, r.Tenancy.Staff = mode == "multi", OrgID(staff)
	if r.Last, err = parseFence(fence); err != nil {
		return r, err
	}
	for _, e := range restoredEnds {
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM `+e.from).Scan(&n); err != nil {
			return r, err
		}
		r.Ends = append(r.Ends, fmt.Sprintf("%d %s", n, e.name))
	}
	return r, tx.QueryRow(ctx, othersConnected, application).Scan(&r.Others)
}

func parseFence(v string) (*RestoredFence, error) {
	if v == "" {
		return nil, nil
	}
	var f RestoredFence
	if err := json.Unmarshal([]byte(v), &f); err != nil {
		return nil, fmt.Errorf("server_settings key %q: %w", restoredFenceSetting, err)
	}
	return &f, nil
}

// othersConnected names who else is connected to this database, by role and count. PostgreSQL shows a
// role without rights only its own application names; a hidden one counts as somebody else's.
const othersConnected = `SELECT COALESCE(string_agg(who, ', ' ORDER BY who), '') FROM (
SELECT COALESCE(usename, '?') || ' (' || COUNT(*) || ')' AS who FROM pg_stat_activity
WHERE datname = current_database() AND usesysid IS NOT NULL AND pid <> pg_backend_pid() AND application_name IS DISTINCT FROM $1
GROUP BY usename) AS o`

// FenceRestored makes a restored multi-tenant database safe to serve, in one transaction: what
// ResetAfterRestore ends, new storage report numbers for every org past all earlier ones, and a new
// restore mark above the bucket's. It holds the lock that a starting server waits for, and refuses
// while anybody else is connected: waiting is then asked, with who that is, whether to look again (nil)
// or with which error to end, and told "" once nobody is. Every refusal comes before the schema is brought up to date.
// done is false if this restore was fenced before and nothing used the database since.
func FenceRestored(ctx context.Context, cfg config.DatabaseConfig, marks RestoreMarks, cell, application string, f RestoredFence, waiting func(others string) error) (done bool, err error) {
	pg, err := pgConfig(cfg.DSN)
	if err != nil {
		return false, err
	}
	pg.RuntimeParams["application_name"] = application
	first, err := pgx.ConnectConfig(ctx, pg) // keeps the lock until the end
	if err != nil {
		return false, err
	}
	defer closePGX(first)
	if _, err := first.Exec(ctx, migrations.BootstrapLockSQL); err != nil {
		return false, err
	}
	p, err := newRestoreGuard(marks, cell).position(ctx, first)
	if err != nil {
		return false, err
	}
	if p.fresh {
		return false, errEmptyDatabase
	}
	var bucket int64
	if p.id == "" {
		p.id = crypto.RandomHex(16)
	} else if bucket, err = marks.Highest(ctx, p.cell, p.id); err != nil {
		return false, err
	}
	var record string
	if err := first.QueryRow(ctx, `SELECT COALESCE((SELECT value FROM server_settings WHERE key = $1), '')`, pgx.QueryExecModeExec, restoredFenceSetting).Scan(&record); err != nil {
		return false, err
	}
	last, err := parseFence(record)
	if err != nil {
		return false, err
	}
	if last != nil && last.Restore == f.Restore {
		if p.mark == last.Mark && p.mark == bucket {
			return false, nil
		}
		return false, ErrFenceUsed
	}
	alone := func(look func(others *string) error) error {
		for {
			var others string
			if err := look(&others); err != nil {
				return err
			}
			if err := waiting(others); others == "" || err != nil {
				return err
			}
		}
	}
	if err := alone(func(others *string) error {
		return first.QueryRow(ctx, othersConnected, pgx.QueryExecModeExec, application).Scan(others)
	}); err != nil {
		return false, err
	}

	opened, err := openPostgresAs(migrations.BootstrapLocked(ctx), cfg.DSN, 4, 1, 0, nil, application) // brings the schema up to date
	if err != nil {
		return false, err
	}
	defer opened.Close()
	s := opened.(*SQLStore)
	// One connection for the wait and the fence. PgBouncer looks up the password of every new client in
	// a session of its own in this database, which stays for a while: with a new connection for
	// each look nobody would ever be alone here.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if err := alone(func(others *string) error {
		return conn.QueryRowContext(ctx, othersConnected, application).Scan(others)
	}); err != nil {
		return false, err
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var others string
	if err := tx.QueryRowContext(ctx, othersConnected, application).Scan(&others); err != nil {
		return false, err
	}
	if others != "" {
		return false, fmt.Errorf("%w: %s", ErrOthersConnected, others)
	}
	if err := s.resetAfterRestore(ctx, tx); err != nil {
		return false, err
	}
	orgs, err := s.passStorageSequences(ctx, tx)
	if err != nil {
		return false, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT GREATEST(`+s.dbNow()+`, $1::bigint)`, max(p.mark, bucket)+1).Scan(&f.Mark); err != nil {
		return false, err
	}
	f.At = time.Now().UTC()
	fenced, err := json.Marshal(f)
	if err != nil {
		return false, err
	}
	for key, value := range map[string]string{restoreIDSetting: p.id, restoreMarkSetting: strconv.FormatInt(f.Mark, 10), restoredFenceSetting: string(fenced)} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO server_settings (key, value, updated_at) VALUES ($1, $2, $3)
ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, key, value, f.At); err != nil {
			return false, err
		}
	}
	if err := s.insertAudit(ctx, tx, AuditRecord{UserID: "system", Action: "platform.restore_fenced", Resource: "store",
		Details: string(fenced) + " storage_sequences=" + strconv.FormatInt(orgs, 10)}); err != nil {
		return false, err
	}
	if err := first.Ping(ctx); err != nil { // lost, and the lock with it
		return false, err
	}
	// The bucket before the commit, unlike a server's mark: a fence that ends in between leaves a database
	// below the bucket, which no server starts on, and never one that nothing tells apart.
	if err := marks.Set(ctx, p.cell, p.id, f.Mark); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("not finished, and no server starts before it is: run it again: %w", err)
	}
	return true, nil
}

// passStorageSequences is AdvanceAllStorageSequences in the fence's transaction.
func (s *SQLStore) passStorageSequences(ctx context.Context, tx *sql.Tx) (int64, error) {
	res, err := tx.ExecContext(ctx, `UPDATE orgs SET pool_seq = GREATEST(pool_seq, pool_stale_seq, `+s.dbNow()+` * 1000), `+storageSequencePassed+`
WHERE `+storageCustomers)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// FenceName is a restore's name as an operator may give it: one line that a report can print.
func FenceName(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 200 || strings.ContainsFunc(v, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return "", errors.New("give one line of at most 200 characters")
	}
	return v, nil
}
