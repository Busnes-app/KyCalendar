package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// purgeBatchRows and purgeBatchBytes bound one object batch of a purge. Each batch holds
// the org's write lock, so the org's own writers wait at most one batch (tenancy spec D12);
// other orgs never wait.
var purgeBatchRows, purgeBatchBytes = 500, int64(4 << 20)

// ErrNotPurgeable refuses a purge of an org that is not deleted, or of the staff or default org.
var ErrNotPurgeable = errors.New("org is not deleted, or is the staff or default org")

// purgeTables are the tables keyed by org_id that the final purge transaction empties (the
// org-owned ones, and org_root_records, whose parent is the org row the purge keeps); every
// other row of the org cascades from them or from its calendars, deleted before
// (TestPurgeLeavesNothingOfTheOrg).
var purgeTables = []string{"groups", "scheduling_outbox", "invitation_byte_budget", "device_pairings", "users", "audit_records", "org_root_records", "sso_ended_subjects"}

// orgs.erase_phones: whether a deleted org's phones are told to erase their copy (NativeAccountEnded).
// 0 is no: the org isn't deleted, or an operator deleted it here (TombstoneOrg) and KyIdentity has not
// reported it. Only KyIdentity's own answer raises it (ApplyOrgs), also after an operator's deletion.
const (
	erasePhonesOncePurging = 1 // KyIdentity reported it deleted; its purge has not begun, or an operator's runs
	erasePhonesNow         = 2 // set with the audit row of the purge's start, before anything is deleted, or at its end
)

// OrgToPurge is a deleted org whose data is not purged yet.
type OrgToPurge struct {
	ID       OrgID
	Revision int64 // the last one KyIdentity listed it with
	// Confirm: only KyIdentity's answer deleted it and nothing has been deleted yet, so that answer is
	// asked for once more (a KyIdentity restored to before the deletion takes it back).
	Confirm bool
}

// OrgsToPurge lists the deleted orgs whose data is not purged yet.
func (s *SQLStore) OrgsToPurge(ctx context.Context) ([]OrgToPurge, error) {
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT id, revision, erase_phones = ? FROM orgs WHERE status = 'deleted' AND purged_at IS NULL ORDER BY id`), erasePhonesOncePurging)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrgToPurge
	for rows.Next() {
		var o OrgToPurge
		if err := rows.Scan(&o.ID, &o.Revision, &o.Confirm); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// TombstoneOrg marks a stale org deleted, for an operator who confirmed in KyIdentity that it
// is gone (kycalendar purge-org). A poll never purges on absence; only this or KyIdentity's
// own deleted answer does.
func (s *SQLStore) TombstoneOrg(ctx context.Context, staff, org OrgID) error {
	if org == staff || org == DefaultOrg {
		return ErrNotPurgeable
	}
	tx, err := s.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE orgs SET status = 'deleted' WHERE id = ? AND status IN ('stale', 'deleted')`), org)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotPurgeable
	}
	if err := s.calendars.closeMeetings(ctx, tx, `user_id IN (SELECT id FROM users WHERE org_id = ?)`, org); err != nil {
		return err
	}
	return tx.Commit()
}

// PurgedPhonesErase says of a purged org whether its phones are told to erase their copy: only when
// KyIdentity reported it deleted before the purge's last transaction. Otherwise they hear that their
// sign-in has ended. The answer is final; before the purge has finished there is none (ErrNotFound).
func (s *SQLStore) PurgedPhonesErase(ctx context.Context, org OrgID) (erase bool, err error) {
	err = s.db.QueryRowContext(ctx, s.rebind(`SELECT erase_phones = ? FROM orgs WHERE id = ? AND purged_at IS NOT NULL`), erasePhonesNow, org).Scan(&erase)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return erase, err
}

func (s *SQLStore) orgHasUnclosedMeetings(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, org OrgID) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM video_meetings m JOIN users u ON u.id = m.user_id WHERE u.org_id = ? AND m.state <> 'closed'`), org).Scan(&n)
	return n > 0, err
}

// PurgeOrg deletes every row of a deleted org (tenancy spec, Lifecycle, Deleted) and keeps its
// orgs row as a tombstone. The platform audit row comes first: if it cannot be written, nothing
// is deleted. Objects go in batches, then each empty calendar, then the rest in one
// transaction that sets purged_at. A purge cut short anywhere resumes from what is left.
func (s *SQLStore) PurgeOrg(ctx context.Context, staff, org OrgID) error {
	if org == staff || org == DefaultOrg {
		return ErrNotPurgeable
	}
	return s.purgeOrg(ctx, org)
}

func (s *SQLStore) purgeOrg(ctx context.Context, org OrgID) error {
	var status string
	var purged sql.NullInt64
	if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT status, purged_at FROM orgs WHERE id = ?`), org).Scan(&status, &purged); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if purged.Valid {
		return nil
	}
	if status != "deleted" {
		return ErrNotPurgeable
	}
	if hasOpen, err := s.orgHasUnclosedMeetings(ctx, s.db, org); err != nil {
		return err
	} else if hasOpen {
		return ErrUnclosedMeetings
	}
	if err := s.startPurge(ctx, org); err != nil {
		return err
	}
	objects := 0
	for {
		n, err := s.purgeObjectBatch(ctx, org)
		if err != nil {
			return err
		}
		if n == 0 {
			break
		}
		objects += n
	}
	cals, err := s.purgeCalendars(ctx, org)
	if err != nil {
		return err
	}
	return s.purgeRest(ctx, org, objects, cals)
}

// startPurge records that org's purge begins: one start row per org, however often a failing purge is
// retried, and with it that the phones of an org KyIdentity deleted are told from now on. Without it
// nothing is deleted and no phone is told.
func (s *SQLStore) startPurge(ctx context.Context, org OrgID) error {
	tx, err := s.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The row lock lets one purge at a time look for the start row.
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE orgs SET erase_phones = CASE WHEN erase_phones = ? THEN ? ELSE erase_phones END WHERE id = ? AND status = 'deleted'`),
		erasePhonesOncePurging, erasePhonesNow, org); err != nil {
		return err
	}
	var started int
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM audit_records WHERE action = 'platform.org_purge_started' AND resource = ?`), "org:"+string(org)).Scan(&started); err != nil {
		return err
	}
	if started == 0 {
		if err := s.insertAudit(ctx, tx, AuditRecord{Action: "platform.org_purge_started", Resource: "org:" + string(org)}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// purgeObjectBatch deletes up to purgeBatchRows of org's objects, stopping past purgeBatchBytes;
// the usage triggers follow in the same transaction.
func (s *SQLStore) purgeObjectBatch(ctx context.Context, org OrgID) (int, error) {
	tx, err := s.lockedTx(ctx, orgLockKey(org))
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, s.rebind(`SELECT calendar_id, name, `+objBytes+` FROM calendar_objects WHERE org_id = ? ORDER BY calendar_id, name LIMIT ?`), org, purgeBatchRows)
	if err != nil {
		return 0, err
	}
	type key struct{ cal, name string }
	var batch []key
	var bytes int64
	for (len(batch) == 0 || bytes < purgeBatchBytes) && rows.Next() {
		var k key
		var n int64
		if err := rows.Scan(&k.cal, &k.name, &n); err != nil {
			rows.Close()
			return 0, err
		}
		batch, bytes = append(batch, k), bytes+n
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	for _, k := range batch {
		if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM calendar_objects WHERE calendar_id = ? AND name = ?`), k.cal, k.name); err != nil {
			return 0, err
		}
	}
	return len(batch), tx.Commit()
}

// purgeCalendars deletes org's empty calendars one transaction each: a calendar's change log
// and grants go with it.
func (s *SQLStore) purgeCalendars(ctx context.Context, org OrgID) (int, error) {
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT id FROM calendars WHERE org_id = ? ORDER BY id`), org)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM calendars WHERE id = ? AND org_id = ?`), id, org); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// purgeRest sets purged_at, deletes the org's remaining rows, its usage row and its accounts'
// logout fences, and writes platform.org_deleted with the row counts, in one transaction.
func (s *SQLStore) purgeRest(ctx context.Context, org OrgID, objects, cals int) error {
	tx, err := s.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Claim the finish first: a concurrent purge (the worker beside purge-org) that finished
	// already leaves nothing to do, and this row lock holds the other back until commit. KyIdentity may
	// have reported the org deleted since an operator's purge began: its word counts up to here
	// (startPurge). After purged_at it changes nothing: no row says any more whose phones they were.
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE orgs SET purged_at = ?, pool_ceiling = NULL,
pool_expires_at = 0, pool_inflight = FALSE, pool_since = 0, erase_phones = CASE WHEN erase_phones = ? THEN ? ELSE erase_phones END WHERE id = ? AND purged_at IS NULL`),
		time.Now().Unix(), erasePhonesOncePurging, erasePhonesNow, org)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	if hasOpen, err := s.orgHasUnclosedMeetings(ctx, tx, org); err != nil {
		return err
	} else if hasOpen {
		return ErrUnclosedMeetings
	}
	if s.driver == "postgres" { // the people's rows first, as an erasure does (revokeSSOUser)
		rows, err := tx.QueryContext(ctx, `SELECT id FROM users WHERE org_id = $1 ORDER BY id FOR UPDATE`, org)
		if err != nil {
			return err
		}
		if _, err := scanStrings(rows); err != nil {
			return err
		}
	}
	counts := []string{fmt.Sprintf("calendar_objects=%d calendars=%d", objects, cals)}
	// sso_subject_logouts is platform-wide: the org's users are its only map to the org.
	res, err = tx.ExecContext(ctx, s.rebind(`DELETE FROM sso_subject_logouts WHERE EXISTS (SELECT 1 FROM users u
WHERE u.org_id = ? AND u.sso_issuer = sso_subject_logouts.issuer AND u.sso_subject = sso_subject_logouts.subject)`), org)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	counts = append(counts, fmt.Sprintf("sso_subject_logouts=%d", n))
	// So with what is kept of the org's people under no org or another one; purgeTables has the rest.
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM sso_ended_subjects WHERE org_id <> ? AND EXISTS (SELECT 1 FROM users u
WHERE u.org_id = ? AND u.sso_issuer = sso_ended_subjects.issuer AND u.sso_subject = sso_ended_subjects.subject)`), org, org); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM owner_usage WHERE owner_kind = 'user' AND owner_id IN (SELECT id FROM users WHERE org_id = ?)`), org); err != nil {
		return err
	}
	// Every ended sign-in of the org forgets whose it was. If its phones are told to erase, org_erased
	// keeps that answer, and of its times only the day of the purge stays: the sweeper drops the row
	// NativeTombstoneTTL after that day. Otherwise the sign-ins stay revoked, but for someone disabled
	// before (forgetAccounts), and that somebody removed the phone is told for as long.
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM sessions WHERE user_id IN (SELECT id FROM users WHERE org_id = ?)`), org); err != nil {
		return err
	}
	dayEnd := endOfToday()
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE native_session_tombstones SET user_id = '', org_id = '', sid_hash = '', device_id = '', created_at = NULL, org_erased = TRUE, revoked = TRUE, expires_at = ?, hard_expires_at = ?
WHERE org_id = ? AND EXISTS (SELECT 1 FROM orgs WHERE id = ? AND erase_phones = ?)`), dayEnd, dayEnd, org, org, erasePhonesNow); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE native_session_tombstones SET `+removedByHand+keepLonger+`, org_id = '', sid_hash = '', device_id = '', created_at = NULL,
 user_id = CASE WHEN EXISTS (SELECT 1 FROM users u WHERE u.id = native_session_tombstones.user_id AND u.status <> 'inactive') THEN '' ELSE user_id END
WHERE org_id = ?`), dayEnd, dayEnd, org); err != nil {
		return err
	}
	if err := s.forgetAccounts(ctx, tx, `IN (SELECT id FROM users WHERE org_id = ?)`, org); err != nil {
		return err
	}
	for _, table := range purgeTables {
		res, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM `+table+` WHERE org_id = ?`), org)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			counts = append(counts, fmt.Sprintf("%s=%d", table, n))
		}
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM org_usage_buckets WHERE org_id = ?`), org); err != nil {
		return err
	}
	if err := s.insertAudit(ctx, tx, AuditRecord{Action: "platform.org_deleted", Resource: "org:" + string(org), Details: strings.Join(counts, " ")}); err != nil {
		return err
	}
	return tx.Commit()
}
