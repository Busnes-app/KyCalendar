package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
)

// TenancySetting records the install's mode at first start. Every install is single-tenant
// until multi-tenant mode ships (docs/superpowers/specs/2026-11-20-tenancy-design.md, D1).
const TenancySetting = "tenancy_mode"

// ensureOrgs gives a single-tenant install its default org, the org's usage row and the
// recorded mode, idempotently and race-free across replicas. Migration 37 already made them for
// an install that had users; a fresh database gets them here, before its first admin. Copy
// targets (snapshots) clear every table before copying, so the rows never collide.
func (s *SQLStore) ensureOrgs(ctx context.Context) error {
	tx, err := s.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO orgs (id, status) VALUES (?, 'active') ON CONFLICT (id) DO NOTHING`, []any{migrations.DefaultOrgID}},
		{`INSERT INTO org_usage_buckets (org_id, bucket, bytes) VALUES (?, 0, 0) ON CONFLICT (org_id, bucket) DO NOTHING`, []any{migrations.DefaultOrgID}},
		{`INSERT INTO server_settings (key, value, updated_at) VALUES (?, 'single', ?) ON CONFLICT (key) DO NOTHING`, []any{TenancySetting, time.Now().UTC()}},
	} {
		if _, err := tx.ExecContext(ctx, s.rebind(q.sql), q.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// StaffOrgSetting records a multi-tenant install's staff org (tenancy spec D7): only its accounts
// may be administrators.
const StaffOrgSetting = "tenancy_staff_org"

// StorageCellSetting records, at a multi-tenant install's first start, the cell that scopes its
// object storage keys (tenancy spec, Cells): one of KY_CELLS, fixed so that adding or reordering
// cells never moves its backups.
const StorageCellSetting = "tenancy_storage_cell"

// Tenancy is an install's mode. Anything but a recorded "single" is multi-tenant, so a lost
// row fails closed; ensureOrgs writes it back at the next open.
type Tenancy struct {
	Multi bool
	Staff OrgID  // multi-tenant only; empty means no account is an administrator
	Cell  string // multi-tenant only: StorageCellSetting, empty until recorded
}

// ErrTenancyChanged is a start whose tenancy settings differ from the ones recorded at the
// install's first start (tenancy spec D1).
var ErrTenancyChanged = errors.New("tenancy settings differ from the ones this database recorded at its first start")

// RecordTenancy is D1 at a server start: in one transaction it reads the mode ensureOrgs keeps,
// and in multi-tenant mode records it with the staff org and the storage cell (the first of
// cells) where absent, then refuses another mode, staff org, or cells without the recorded
// storage cell. A database recorded single may turn multi only while it has no account: every
// single-tenant install has its first admin from its first start. The staff org's mirror row is
// written active and enabled, as only configuration ever writes it.
func (s *SQLStore) RecordTenancy(ctx context.Context, multi bool, staff OrgID, cells []string) error {
	tx, err := s.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	get := func(key string) (string, error) {
		var v string
		err := tx.QueryRowContext(ctx, s.rebind(`SELECT COALESCE((SELECT value FROM server_settings WHERE key = ?), '')`), key).Scan(&v)
		return v, err
	}
	set := func(key, value string, replace bool) error {
		q := `INSERT INTO server_settings (key, value, updated_at) VALUES (?, ?, ?) ON CONFLICT (key) DO NOTHING`
		if replace {
			q = `INSERT INTO server_settings (key, value, updated_at) VALUES (?, ?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`
		}
		_, err := tx.ExecContext(ctx, s.rebind(q), key, value, time.Now().UTC())
		return err
	}
	mode, err := get(TenancySetting)
	if err != nil {
		return err
	}
	if !multi {
		if mode != "single" {
			return fmt.Errorf("%w: it is multi-tenant (KYCALENDAR_TENANCY=multi)", ErrTenancyChanged)
		}
		return nil
	}
	if mode == "single" {
		var users int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&users); err != nil {
			return err
		}
		if users > 0 {
			return fmt.Errorf("%w: it is a single-tenant install with accounts; KYCALENDAR_TENANCY cannot change", ErrTenancyChanged)
		}
	}
	if err := set(TenancySetting, "multi", true); err != nil {
		return err
	}
	for key, want := range map[string]string{StaffOrgSetting: string(staff), StorageCellSetting: cells[0]} {
		if err := set(key, want, false); err != nil {
			return err
		}
	}
	if got, err := get(StaffOrgSetting); err != nil {
		return err
	} else if got != string(staff) {
		return fmt.Errorf("%w: KYCALENDAR_STAFF_ORG_ID differs from the staff org recorded at the first start", ErrTenancyChanged)
	}
	if got, err := get(StorageCellSetting); err != nil {
		return err
	} else if !slices.Contains(cells, got) {
		return fmt.Errorf("%w: KY_CELLS must still list %s, the cell this install's object storage keys are under", ErrTenancyChanged, got)
	}
	for _, q := range []string{
		`INSERT INTO orgs (id, status, enabled) VALUES (?, 'active', TRUE) ON CONFLICT (id) DO UPDATE SET status = 'active', enabled = TRUE`,
		`INSERT INTO org_usage_buckets (org_id, bucket, bytes) VALUES (?, 0, 0) ON CONFLICT (org_id, bucket) DO NOTHING`,
	} {
		if _, err := tx.ExecContext(ctx, s.rebind(q), staff); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLStore) Tenancy(ctx context.Context) (Tenancy, error) {
	v, err := s.Settings().GetSettings(ctx, TenancySetting, StaffOrgSetting, StorageCellSetting)
	if err != nil {
		return Tenancy{}, err
	}
	if v[TenancySetting] == "single" {
		return Tenancy{}, nil
	}
	return Tenancy{Multi: true, Staff: OrgID(v[StaffOrgSetting]), Cell: v[StorageCellSetting]}, nil
}

func (s *SQLStore) OrgServes(ctx context.Context, id OrgID) (bool, error) {
	st, err := s.OrgState(ctx, id)
	return st == OrgServing, err
}

// OrgState reads org id's state in one statement (orgState).
func (s *SQLStore) OrgState(ctx context.Context, id OrgID) (OrgState, error) {
	var st OrgState
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT `+s.orgState("?")), id, id, id, id).Scan(&st) // orgState names col four times
	return st, err
}

// OrgExportable reports whether org id is mirrored as one that may still export (orgExportable), with an
// answer at most OrgFresh old (OrgServing): the only state in which an export_only sign-in is
// admitted (tenancy spec, Export). Such an answer grown older, or a restore's first poll not yet
// answered, is OrgUnknown; anything else is OrgStopped.
func (s *SQLStore) OrgExportable(ctx context.Context, id OrgID) (OrgState, error) {
	var st OrgState
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT CASE
WHEN `+s.orgExportable("?", s.fresh())+` THEN 1
WHEN `+s.orgExportable("?")+` OR EXISTS (SELECT 1 FROM orgs WHERE id = ? AND status = 'stale') THEN 2
ELSE 0 END`), id, id, id).Scan(&st)
	return st, err
}

// OrgLeaving reports whether org id is mirrored as due for deletion.
func (s *SQLStore) OrgLeaving(ctx context.Context, id OrgID) (bool, error) {
	var leaving bool
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT EXISTS (SELECT 1 FROM orgs WHERE id = ? AND status = 'deletion_scheduled')`), id).Scan(&leaving)
	return leaving, err
}

// orgExportable is a SQL condition: the org whose ID is col is enabled and either due for deletion or
// suspended while the answer mirrored now allows the export, and every condition in and holds. col and and are code, never input.
func (s *SQLStore) orgExportable(col string, and ...string) string {
	where := "orgs.id = " + col + " AND orgs.enabled AND (orgs.status = 'deletion_scheduled' OR orgs.status = 'suspended' AND orgs.export_revision = orgs.revision AND orgs.revision > 0)"
	for _, c := range and {
		where += " AND " + c
	}
	return "EXISTS (SELECT 1 FROM orgs WHERE " + where + s.inCell() + ")"
}

// ServingOrgs lists the orgs that serve now (orgServes), by ID: those whose suite groups the
// poll reconciles in multi-tenant mode.
func (s *SQLStore) ServingOrgs(ctx context.Context) ([]OrgID, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT o.id FROM orgs o WHERE `+s.orgServes("o.id")+` ORDER BY o.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrgID
	for rows.Next() {
		var id OrgID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// MirroredOrgView is one org as staff see it: the mirror row and its stored object bytes.
type MirroredOrgView struct {
	ID       OrgID  `json:"id"`
	Status   string `json:"status"`
	Revision int64  `json:"revision"`
	Enabled  bool   `json:"enabled"`
	Quotas   string `json:"quotas"`  // a JSON object, as KyIdentity sent it
	SeenAt   int64  `json:"seen_at"` // unix seconds of the last poll that reached the end of the listing, 0 before the first
	Bytes    int64  `json:"bytes"`
}

func (s *SQLStore) ListMirroredOrgs(ctx context.Context) ([]MirroredOrgView, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT o.id, o.status, o.revision, o.enabled, o.quotas_json, o.seen_at, COALESCE(u.bytes, 0)
FROM orgs o LEFT JOIN org_usage u ON u.org_id = o.id ORDER BY o.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MirroredOrgView{}
	for rows.Next() {
		var v MirroredOrgView
		if err := rows.Scan(&v.ID, &v.Status, &v.Revision, &v.Enabled, &v.Quotas, &v.SeenAt, &v.Bytes); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// OrgsCursorSetting is the /api/suite/orgs revision the next mirror poll starts after.
const OrgsCursorSetting = "tenancy_orgs_since"

// orgsSyncedSetting is when a mirror poll last reached the end of the listing, by the database's clock.
const orgsSyncedSetting = "tenancy_orgs_synced_at"

// OrgsSyncLateAfter is several missed polls (one a minute), long before OrgFresh runs out.
const OrgsSyncLateAfter = 5 * time.Minute

// OrgsSyncLate reports whether no server of this deployment has finished a mirror poll for
// OrgsSyncLateAfter, or none ever has. A time further ahead than orgMaxAhead proves none.
func (s *SQLStore) OrgsSyncLate(ctx context.Context) (bool, error) {
	var at string
	var now int64
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT value, `+s.dbNow()+` FROM server_settings WHERE key = ?`), orgsSyncedSetting).Scan(&at, &now)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	synced, err := strconv.ParseInt(at, 10, 64)
	return synced < now-int64(OrgsSyncLateAfter.Seconds()) || synced > now+int64(orgMaxAhead.Seconds()), err
}

// ErasedPendingSetting is set by ResetAfterRestore in multi-tenant mode: the next mirror poll
// first deletes every account KyIdentity lists as erased (/api/suite/erased from 0), and only
// then answers for any org, so a restore cannot bring an erased person back. A poll that doesn't get through
// leaves here how far it came.
const ErasedPendingSetting = "tenancy_erased_pending"

// ErasedPositionSetting is how far the routine read of /api/suite/erased has come (api.SyncErased). A restored
// one only makes it read more: ErasedPendingSetting has the whole list applied first.
const ErasedPositionSetting = "tenancy_erased_position"

// ErasedRetrySetting is when that read may run again after it failed.
const ErasedRetrySetting = "tenancy_erased_retry"

// MirroredOrg is one org as KyIdentity's /api/suite/orgs lists it to this app.
type MirroredOrg struct {
	ID       OrgID
	Status   string // active, suspended, deletion_scheduled or deleted
	Revision int64
	Enabled  bool
	Quotas   string // a JSON object
	// Export admits export-only sign-ins while the org is suspended.
	Export bool
	// HomeRegion is the org's cell (tenancy spec, Cells); "" from a KyIdentity without them.
	HomeRegion string
}

// orgPortion is about how many orgs one transaction of ApplyOrgs writes: a listing of every org is written in
// portions, so a poll that is cut off keeps the ones it wrote and the next one goes on behind them.
const orgPortion = 200

// ApplyOrgs writes one mirror poll (tenancy spec D6) in portions, each in one transaction with the
// cursor behind it. A row moves only forward in revision, a tombstone never serves again, and the
// staff and default orgs come from configuration, so a poll never touches them. A new org gets its
// usage row here, and a deleted org loses its sessions. A listing that reached the end (no orgs, or
// a cursor at its last revision) vouches for every org, so its last portion stamps them all seen
// (orgServes). Before that, an org keeps the age it had, and a new one is OrgUnknown.
func (s *SQLStore) ApplyOrgs(ctx context.Context, staff OrgID, orgs []MirroredOrg, next int64) error {
	end := len(orgs) == 0 || next >= orgs[len(orgs)-1].Revision
	for {
		n := min(orgPortion, len(orgs))
		// The cursor can't stand inside a revision that several orgs share.
		for n < len(orgs) && orgs[n].Revision == orgs[n-1].Revision {
			n++
		}
		if n == len(orgs) {
			return s.applyPortion(ctx, staff, orgs, next, end)
		}
		if err := s.applyPortion(ctx, staff, orgs[:n], orgs[n-1].Revision, false); err != nil {
			return err
		}
		orgs = orgs[n:]
	}
}

func (s *SQLStore) applyPortion(ctx context.Context, staff OrgID, orgs []MirroredOrg, cursor int64, end bool) error {
	tx, err := s.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// One statement writes a row only once and takes so many values. An org that changed while its listing was
	// read is in it twice, so the second state starts the next batch.
	batch := make([]MirroredOrg, 0, orgPortion)
	in := make(map[OrgID]bool, orgPortion)
	for _, o := range orgs {
		if o.ID == staff || o.ID == DefaultOrg {
			continue
		}
		if in[o.ID] || len(batch) == orgPortion {
			if err := s.writeOrgs(ctx, tx, batch); err != nil {
				return err
			}
			batch = batch[:0]
			clear(in)
		}
		batch, in[o.ID] = append(batch, o), true
	}
	if err := s.writeOrgs(ctx, tx, batch); err != nil {
		return err
	}
	now := time.Now().UTC()
	// Forward only: another server's poll may be further on already.
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO server_settings (key, value, updated_at) VALUES (?, ?, ?)
ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
WHERE CAST(server_settings.value AS BIGINT) < CAST(excluded.value AS BIGINT)`), OrgsCursorSetting, strconv.FormatInt(cursor, 10), now); err != nil {
		return err
	}
	if end {
		if _, err := tx.ExecContext(ctx, `UPDATE orgs SET seen_at = `+s.dbNow()+` WHERE status <> 'deleted'`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO server_settings (key, value, updated_at) VALUES (?, CAST(`+s.dbNow()+` AS TEXT), ?)
ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`), orgsSyncedSetting, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// writeOrgs writes orgs, none of them twice, with one statement for all of them wherever an org needs none of
// its own.
func (s *SQLStore) writeOrgs(ctx context.Context, tx *sql.Tx, orgs []MirroredOrg) error {
	if len(orgs) == 0 {
		return nil
	}
	ids := make([]any, len(orgs))
	row := make([]any, 0, 7*len(orgs))
	for i, o := range orgs {
		ids[i] = o.ID
		var export int64 // the revision that allows it, so an answer an older server writes takes it back
		if o.Export {
			export = o.Revision
		}
		row = append(row, o.ID, o.Status, o.Revision, o.Enabled, o.Quotas, o.HomeRegion, export)
	}
	list := `(?` + strings.Repeat(", ?", len(ids)-1) + `)`
	// which returns those of orgs whose row meets cond.
	which := func(cond string, args ...any) (map[OrgID]bool, error) {
		rows, err := tx.QueryContext(ctx, s.rebind(`SELECT orgs.id FROM orgs WHERE orgs.id IN `+list+` AND `+cond), append(slices.Clone(ids), args...)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[OrgID]bool{}
		for rows.Next() {
			var id OrgID
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			out[id] = true
		}
		return out, rows.Err()
	}
	before, err := which(s.active())
	if err != nil {
		return err
	}
	// home_region follows KyIdentity: an org moved to another cell stops serving here (C5).
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO orgs (id, status, revision, enabled, quotas_json, pool_since, home_region, export_revision) VALUES `+
		strings.Repeat(`, (?, ?, ?, ?, ?, `+s.dbNow()+`, ?, ?)`, len(orgs))[2:]+`
ON CONFLICT (id) DO UPDATE SET status = excluded.status, revision = excluded.revision, enabled = excluded.enabled, quotas_json = excluded.quotas_json, home_region = excluded.home_region, export_revision = excluded.export_revision,
 pool_refresh = orgs.pool_refresh OR orgs.revision < excluded.revision
WHERE orgs.revision <= excluded.revision AND orgs.status <> 'deleted'`), row...); err != nil {
		return err
	}
	// A deleted org gets none: its purge takes the row, and no listing brings it back.
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO org_usage_buckets (org_id, bucket, bytes)
SELECT id, 0, 0 FROM orgs WHERE id IN `+list+` AND status <> 'deleted' ON CONFLICT (org_id, bucket) DO NOTHING`), ids...); err != nil {
		return err
	}
	after, err := which(s.active())
	if err != nil {
		return err
	}
	var active, deleted []any
	for _, o := range orgs {
		// An org that stops serving is refused everywhere and keeps its sessions, so a resume
		// needs no new sign-in (tenancy spec, Lifecycle).
		if before[o.ID] && !after[o.ID] {
			if err := s.insertAudit(ctx, tx, AuditRecord{Action: "platform.org_stopped", Resource: "org:" + string(o.ID), Details: "status=" + o.Status + " enabled=" + strconv.FormatBool(o.Enabled)}); err != nil {
				return err
			}
		}
		switch o.Status {
		case "active":
			active = append(active, o.ID)
		case "deleted":
			deleted = append(deleted, o.ID)
		}
	}
	members := func(ids []any, status string) string {
		return `user_id IN (SELECT u.id FROM users u JOIN orgs o ON o.id = u.org_id WHERE u.org_id IN (?` + strings.Repeat(", ?", len(ids)-1) + `) AND o.status = '` + status + `')`
	}
	if len(active) != 0 {
		// An export ends when the org serves again, also if it stops once more before the session is used.
		if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM sessions WHERE export_only AND `+members(active, "active")), active...); err != nil {
			return err
		}
	}
	if len(deleted) == 0 {
		return nil
	}
	// KyIdentity's own word, the only deletion phones are told of, also if an operator deleted the
	// org here first (TombstoneOrg). Its revision is where the purge asks for the word again.
	untold, err := which(`orgs.status = 'deleted' AND orgs.erase_phones <> ? AND orgs.purged_at IS NULL`, erasePhonesNow)
	if err != nil {
		return err
	}
	for _, o := range orgs {
		if o.Status != "deleted" || !untold[o.ID] {
			continue
		}
		if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE orgs SET erase_phones = ?, revision = ? WHERE id = ? AND status = 'deleted' AND erase_phones <> ? AND purged_at IS NULL`), erasePhonesOncePurging, o.Revision, o.ID, erasePhonesNow); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM sessions WHERE `+members(deleted, "deleted")), deleted...); err != nil {
		return err
	}
	if err := s.forgetRestored(ctx, tx, members(deleted, "deleted"), deleted); err != nil {
		return err
	}
	return s.calendars.closeMeetings(ctx, tx, members(deleted, "deleted"), deleted...)
}

// OrgFresh is how long a customer org serves on its last poll answer: 24 hours in every suite
// app (owner decision, 2026-12-22). Past it, with KyIdentity unreachable, every customer org is
// OrgUnknown until a poll reaches the end of the listing (tenancy spec, Suite answers). The default
// and staff orgs come from configuration and never age.
const OrgFresh = 24 * time.Hour

// OrgState is what this deployment knows of an org (tenancy spec D6, Suite answers).
type OrgState int

const (
	// OrgStopped: KyIdentity's last answer does not serve the org here (not active, not
	// enabled, another cell, or no row), however old that answer is. A request gets 403
	// org_not_active and keeps its session.
	OrgStopped OrgState = iota
	// OrgServing: orgServes.
	OrgServing
	// OrgUnknown: the last answer serves but is older than OrgFresh, or a restore's first poll
	// has not answered yet (status 'stale'). Nothing is decided: a request gets 503 and keeps
	// its session, and workers wait as for OrgStopped.
	OrgUnknown
	// OrgDeleted: a tombstone. Sessions end.
	OrgDeleted
)

// orgMaxAhead is how far ahead of the database's clock an answer's time may read, for a clock that
// stepped back a little. Further ahead it proves nothing: it would stretch OrgFresh by as much.
const orgMaxAhead = 5 * time.Minute

// fresh is a SQL condition on the orgs row in scope: a customer org's last answer is at most
// OrgFresh old, and at most orgMaxAhead ahead, by the database's clock.
func (s *SQLStore) fresh() string {
	return "orgs.seen_at BETWEEN " + s.dbNow() + " - " + strconv.Itoa(int(OrgFresh.Seconds())) + " AND " + s.dbNow() + " + " + strconv.Itoa(int(orgMaxAhead.Seconds()))
}

// orgServes is a SQL condition: the org whose ID is col is active and enabled in the mirror
// (tenancy spec D6), and a customer org's answer is at most OrgFresh old by the database's clock.
// col is code, never input. Workers pick only such rows, so a suspended org's work stays queued
// and never fills a batch.
func (s *SQLStore) orgServes(col string) string {
	return "EXISTS (SELECT 1 FROM orgs WHERE orgs.id = " + col + " AND orgs.status = 'active' AND orgs.enabled AND (" +
		s.fresh() + " OR orgs.id = '" + string(DefaultOrg) +
		"' OR orgs.id = (SELECT value FROM server_settings WHERE key = '" + StaffOrgSetting + "'))" + s.inCell() + ")"
}

// orgState is a SQL expression, the OrgState of the org whose ID is col: OrgServing by
// orgServes, OrgUnknown when only the answer's age (orgActive) or a restore stands in the way,
// OrgDeleted for a tombstone.
// col is code, never input.
func (s *SQLStore) orgState(col string) string {
	return "CASE WHEN " + s.orgServes(col) + " THEN 1 WHEN " + s.orgActive(col) +
		" OR EXISTS (SELECT 1 FROM orgs WHERE orgs.id = " + col + " AND orgs.status = 'stale') THEN 2" +
		" WHEN EXISTS (SELECT 1 FROM orgs WHERE orgs.id = " + col + " AND orgs.status = 'deleted') THEN 3 ELSE 0 END"
}

// orgActive is orgServes without the age bound: whether KyIdentity's last answer serves. writeOrgs
// compares it before and after a write, so an org already stale that turns suspended, or that
// moves to another cell, is still audited as stopped.
func (s *SQLStore) orgActive(col string) string {
	return "EXISTS (SELECT 1 FROM orgs WHERE orgs.id = " + col + " AND " + s.active() + ")"
}

// active is orgActive's condition on the orgs row in scope.
func (s *SQLStore) active() string { return "orgs.status = 'active' AND orgs.enabled" + s.inCell() }

// unpaused is a SQL condition: the user whose ID is col is not AccountPaused. A worker that acts
// for one person picks only such rows, so the work waits as for an org that does not serve.
// col is code, never input.
func (s *SQLStore) unpaused(col string) string {
	return "NOT EXISTS (SELECT 1 FROM users p WHERE p.id = " + col + " AND p.status = '" + AccountPaused + "')"
}

// inCell is a SQL condition on the orgs row in scope (tenancy spec, Cells, C5): with cells set,
// only the staff org and orgs whose home_region is one of them serve here, so two deployments
// never both accept one org. The cells are validated slugs, never input.
func (s *SQLStore) inCell() string {
	if len(s.cells) == 0 {
		return ""
	}
	return " AND (orgs.home_region IN ('" + strings.Join(s.cells, "', '") + "') OR orgs.id = (SELECT value FROM server_settings WHERE key = '" + StaffOrgSetting + "'))"
}

// cellSlug is KyIdentity's home region slug (C1), ^[a-z][a-z0-9-]{1,31}$.
var cellSlug = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

func (s *SQLStore) ServeCells(cells []string) error {
	for _, c := range cells {
		if !cellSlug.MatchString(c) {
			return fmt.Errorf("cell %q is not a home region slug", c)
		}
	}
	s.cells = slices.Clone(cells)
	if s.limitSessions != nil {
		s.limitSessions.Store(len(cells) != 0)
	}
	return nil
}

// dbNow is the database's clock in Unix seconds, so no replica's clock decides an org's age.
func (s *SQLStore) dbNow() string {
	if s.driver == "postgres" {
		return "CAST(EXTRACT(EPOCH FROM statement_timestamp()) AS BIGINT)"
	}
	return "CAST(unixepoch() AS INTEGER)"
}

// OrgID names an org. Build one only from an authenticated principal (OrgOf) or, on a
// single-tenant path, DefaultOrg: never from a request.
type OrgID string

// PeerOrg is the org_id a KyPost or KyMessages body carries for u (tenancy spec D10): u's org in
// multi-tenant mode, none in single-tenant mode, so those bodies stay as they were.
func PeerOrg(ctx context.Context, st Store, u *User) (string, error) {
	ten, err := st.Tenancy(ctx)
	if err != nil || !ten.Multi {
		return "", err
	}
	return string(OrgOf(u)), nil
}

// DefaultOrg is the one org of a single-tenant install.
const DefaultOrg OrgID = migrations.DefaultOrgID

// OrgOf is u's org.
func OrgOf(u *User) OrgID { return u.OrgID }

// OrgStore reaches one org's rows. A row of another org answers exactly as a missing one
// (ErrNotFound), so a cross-org ID reveals nothing. Tenancy PR 2 moves the org-owned methods
// here area by area; these are users, groups, memberships, grants and suite groups.
type OrgStore interface {
	GetUser(ctx context.Context, id string) (*User, error)
	// GetGroup returns the group with its member IDs.
	GetGroup(ctx context.Context, id string) (*Group, error)
	// AddGroupMember is ErrNotFound unless the group and the user are both in this org.
	AddGroupMember(ctx context.Context, groupID, userID string) error
	// SetGrant creates or replaces one group's role; ErrNotFound unless the calendar is a
	// group calendar and the group exists, both in this org.
	SetGrant(ctx context.Context, g CalendarGrant) error
	// ReconcileSuiteGroup makes g's group calendar and members here match KyIdentity's suite
	// group list in one transaction; members are this org's accounts in scope. See
	// suite_groups.go.
	ReconcileSuiteGroup(ctx context.Context, scope SCIMScope, g SuiteGroup) (SuiteGroupChange, error)
	// ListCalendars is every calendar in this org, its members' and its group calendars, owner
	// by owner (export-org).
	ListCalendars(ctx context.Context) ([]*Calendar, error)
}

type orgStore struct {
	s  *SQLStore
	id OrgID
}

func (s *SQLStore) Org(id OrgID) OrgStore { return orgStore{s: s, id: id} }

func (o orgStore) ListCalendars(ctx context.Context) ([]*Calendar, error) {
	return o.s.calendars.queryCalendars(ctx, `SELECT `+calendarCols+` FROM calendars WHERE org_id = ? ORDER BY owner_kind, owner_id, created_at, id`, o.id)
}

func (o orgStore) GetUser(ctx context.Context, id string) (*User, error) {
	return o.s.users.scanUser(o.s.db.QueryRowContext(ctx, o.s.rebind(`
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, sso_issuer, totp_secret_enc, totp_enabled,
       recovery_codes_hash, push_device_id, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at, org_id, `+o.s.orgState("users.org_id")+`
FROM users WHERE id = ? AND org_id = ?`), id, o.id))
}

func (o orgStore) GetGroup(ctx context.Context, id string) (*Group, error) {
	grp, err := scanGroup(o.s.db.QueryRowContext(ctx, o.s.rebind("SELECT "+groupColumns+" FROM groups WHERE id = ? AND org_id = ? AND deleted_at IS NULL"), id, o.id))
	if err != nil {
		return nil, err
	}
	if grp.Members, err = o.s.groups.getMembers(ctx, o.s.db, grp.ID); err != nil {
		return nil, err
	}
	return grp, nil
}

func (o orgStore) AddGroupMember(ctx context.Context, groupID, userID string) error {
	tx, err := o.s.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := o.bothInOrg(ctx, tx, "groups", groupID, "users", userID); err != nil {
		return err
	}
	var alive int
	if err := tx.QueryRowContext(ctx, o.s.rebind("SELECT COUNT(1) FROM groups WHERE id = ? AND deleted_at IS NULL"), groupID).Scan(&alive); err != nil {
		return err
	}
	if alive != 1 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, o.s.rebind("INSERT INTO group_members (group_id, user_id, org_id) VALUES (?, ?, ?) ON CONFLICT DO NOTHING"), groupID, userID, o.id); err != nil {
		return err
	}
	if err := o.s.e2ee.queuePendingGroupMemberTx(ctx, tx, groupID, userID, time.Now().UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

func (o orgStore) SetGrant(ctx context.Context, g CalendarGrant) error {
	tx, err := o.s.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := o.bothInOrg(ctx, tx, "calendars", g.CalendarID, "groups", g.GroupID); err != nil {
		return err
	}
	var alive int
	if err := tx.QueryRowContext(ctx, o.s.rebind("SELECT COUNT(1) FROM groups WHERE id = ? AND deleted_at IS NULL"), g.GroupID).Scan(&alive); err != nil {
		return err
	}
	if alive != 1 {
		return ErrNotFound
	}
	var groupCal int
	if err := tx.QueryRowContext(ctx, o.s.rebind(`SELECT COUNT(*) FROM calendars WHERE id = ? AND owner_kind = 'group'`), g.CalendarID).Scan(&groupCal); err != nil {
		return err
	}
	if groupCal != 1 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, o.s.rebind(`INSERT INTO calendar_grants (calendar_id, group_id, role, org_id) VALUES (?, ?, ?, ?)
ON CONFLICT (calendar_id, group_id) DO UPDATE SET role = excluded.role`), g.CalendarID, g.GroupID, g.Role, o.id); err != nil {
		return err
	}
	if err := o.s.e2ee.queuePendingCalendarGroupTx(ctx, tx, g.CalendarID, g.GroupID, time.Now().UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

// bothInOrg is ErrNotFound unless row a of table ta and row b of table tb are both this org's.
// The tables are this file's constants, never input.
func (o orgStore) bothInOrg(ctx context.Context, tx *sql.Tx, ta, a, tb, b string) error {
	var n int
	if err := tx.QueryRowContext(ctx, o.s.rebind("SELECT (SELECT COUNT(*) FROM "+ta+" WHERE id = ? AND org_id = ?) + (SELECT COUNT(*) FROM "+tb+" WHERE id = ? AND org_id = ?)"), a, o.id, b, o.id).Scan(&n); err != nil {
		return err
	}
	if n != 2 {
		return ErrNotFound
	}
	return nil
}

func (o orgStore) ReconcileSuiteGroup(ctx context.Context, scope SCIMScope, g SuiteGroup) (SuiteGroupChange, error) {
	return o.s.groups.reconcileSuiteGroup(ctx, o.id, scope, g)
}

// OrgCell is org id's home region as KyIdentity last reported it: "" for the default or staff
// org, or a KyIdentity without cells.
func (s *SQLStore) OrgCell(ctx context.Context, id OrgID) (string, error) {
	var cell sql.NullString
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT home_region FROM orgs WHERE id = ?`), id).Scan(&cell)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return cell.String, err
}
