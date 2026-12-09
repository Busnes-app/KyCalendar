package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// StorageGrantTTL is KyIdentity's maximum grant lifetime, in seconds. Database time is
// used both when snapshotting the report and checking writes; receipt never extends it.
const StorageGrantTTL int64 = 900
const (
	maxStorageReportBytes int64 = 1 << 53
	baseStorageDemand     int64 = 64 << 20
	// Seconds. With the one-minute mirror poll, a healthy worker reconciles even an
	// unmarked usage change within eleven minutes and starts renewals before expiry.
	storageReconcileAge = 10 * 60
	storageRenewalLead  = 2 * 60
)

// storageFlightBytes bounds the growth a report reserves for its own round trip (a var for tests).
var storageFlightBytes int64 = 16 << 20

var ErrStorageSequence = errors.New("storage report sequence requires operator recovery")
var ErrStorageGrant = errors.New("invalid storage grant")

// ErrStorageGrantRefreshing is returned when a write is momentarily blocked by an in-flight
// storage-pool report snapshot (pool_inflight) even though the org holds an unexpired grant
// whose ceiling would admit the write. It wraps ErrQuotaExceeded so callers that do not
// retry still fail closed with 507.
var ErrStorageGrantRefreshing = fmt.Errorf("storage grant refresh in flight: %w", ErrQuotaExceeded)

// storageRefreshWaits bounds how long live write boundaries wait for an in-flight KyIdentity
// storage-pool grant refresh to commit (~1.575s total).
var storageRefreshWaits = []time.Duration{
	25 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	200 * time.Millisecond,
	400 * time.Millisecond,
	400 * time.Millisecond,
	400 * time.Millisecond,
}

// RetryStorageRefresh runs fn and, if it fails with ErrStorageGrantRefreshing, retries with
// bounded backoff while respecting ctx. Callers must invoke it outside any DB transaction so
// ApplyStorageGrant can acquire the org's write lock and commit between attempts.
func RetryStorageRefresh(ctx context.Context, fn func() error) error {
	err := fn()
	for _, wait := range storageRefreshWaits {
		if !errors.Is(err, ErrStorageGrantRefreshing) {
			return err
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		err = fn()
	}
	return err
}

// StorageReport is an immutable usage snapshot, owned by this product rather than its
// transport. An ambiguous request is retried with this same sequence, bytes and send time.
type StorageReport struct {
	Org                               OrgID
	Seq, UsedBytes, WantBytes, SentAt int64
}

const storageCustomers = `orgs.id <> '` + string(DefaultOrg) + `'
AND orgs.id <> COALESCE((SELECT value FROM server_settings WHERE key = 'tenancy_staff_org'), '')
AND COALESCE((SELECT value FROM server_settings WHERE key = 'tenancy_mode'), '') <> 'single'`
const storageCustomer = `orgs.id = ? AND ` + storageCustomers

// StorageDemand is a customer due for a report and its baseline demand before recent growth.
type StorageDemand struct {
	Org       OrgID
	WantBytes int64
}

// StorageReportOrgs lists only customers that need an accounting snapshot. The early pass
// handles durable changes and retries; the mirror pass also checks the lease and demand.
func (s *SQLStore) StorageReportOrgs(ctx context.Context, early bool) ([]StorageDemand, error) {
	want := `CASE WHEN status='active' AND enabled THEN ` + strconv.FormatInt(baseStorageDemand, 10) + ` ELSE 0 END`
	now := s.dbNow()
	due := `pool_refresh OR pool_inflight`
	if !early {
		due += ` OR pool_ceiling IS NULL OR pool_expires_at <= ` + now + ` + ` + strconv.Itoa(storageRenewalLead) + `
 OR pool_sent_at <= ` + now + ` - ` + strconv.Itoa(storageReconcileAge) + ` OR pool_sent_at > ` + now + `
 OR pool_report_want <> (` + want + `) OR pool_ceiling - pool_report_used < pool_report_want`
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, `+want+` FROM orgs WHERE `+storageCustomers+s.inCell()+`
 AND status <> 'deleted' AND pool_stale_seq=0 AND (`+due+`) ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StorageDemand
	for rows.Next() {
		var d StorageDemand
		if err := rows.Scan(&d.Org, &d.WantBytes); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// BeginStorageReport snapshots orgUsed and allocates a sequence under the org's write lock.
// KyIdentity replaces the old reservation on receipt with used_bytes plus new headroom, which
// may be none. Invariant: orgUsed never passes what KyIdentity holds. While the request is
// ambiguous, writes may not exceed its used_bytes, so the report reserves a flight allowance
// inside the unexpired old grant (orgUsed + flight): growth during the round trip fits both the
// old and any new ceiling, instead of being refused while the grant renews.
// No SQL lock is held across a network request. Retries return the exact frozen report.
func (s *SQLStore) BeginStorageReport(ctx context.Context, org OrgID, want int64) (StorageReport, error) {
	if want < 0 || want > maxStorageReportBytes {
		return StorageReport{}, ErrStorageGrant
	}
	tx, err := s.lockedTx(ctx, orgLockKey(org))
	if err != nil {
		return StorageReport{}, err
	}
	defer tx.Rollback()
	r, err := s.beginStorageReport(ctx, tx, org, want)
	if err != nil {
		return r, err
	}
	return r, tx.Commit()
}

// storageChunk bounds how many orgs one batched report transaction locks, so a batch holds no
// org's write lock for long.
const storageChunk = 25

// StorageBegun is one org's outcome in BeginStorageReports: a report, or ErrNotFound,
// ErrStorageSequence or ErrStorageGrant as BeginStorageReport returns them.
type StorageBegun struct {
	Report StorageReport
	Err    error
}

// BeginStorageReports is BeginStorageReport for each due org, storageChunk orgs to a
// transaction, each org under its write lock taken in key order (as lockOrgsOf does). Per-org
// refusals are in the results; any other error rolls back that chunk and ends the call.
func (s *SQLStore) BeginStorageReports(ctx context.Context, due []StorageDemand) ([]StorageBegun, error) {
	due = slices.Clone(due)
	slices.SortFunc(due, func(a, b StorageDemand) int { return strings.Compare(orgLockKey(a.Org), orgLockKey(b.Org)) })
	out := make([]StorageBegun, len(due))
	for i, d := range due {
		out[i].Report.Org = d.Org
		if d.WantBytes < 0 || d.WantBytes > maxStorageReportBytes {
			out[i].Err = ErrStorageGrant
		}
	}
	for start := 0; start < len(due); start += storageChunk {
		err := s.storageChunk(ctx, out[start:min(start+storageChunk, len(due))], func(tx *sql.Tx, i int) error {
			b := &out[start+i]
			b.Report, b.Err = s.beginStorageReport(ctx, tx, b.Report.Org, due[start+i].WantBytes)
			return b.Err
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// storageChunk runs step for each org of chunk not already refused, in one transaction, each
// after taking that org's write lock. step's error ends the chunk unless it is a per-org
// refusal (ErrNotFound, ErrStorageSequence, ErrStorageGrant), returned before any write.
func (s *SQLStore) storageChunk(ctx context.Context, chunk []StorageBegun, step func(tx *sql.Tx, i int) error) error {
	tx, err := s.lockedTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i := range chunk {
		b := &chunk[i]
		if b.Err != nil {
			continue
		}
		if err := s.lockKey(ctx, tx, orgLockKey(b.Report.Org)); err != nil {
			return err
		}
		if err := step(tx, i); err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrStorageSequence) && !errors.Is(err, ErrStorageGrant) {
			return err
		}
	}
	return tx.Commit()
}

// beginStorageReport is BeginStorageReport's work inside tx, which holds org's write lock.
func (s *SQLStore) beginStorageReport(ctx context.Context, tx *sql.Tx, org OrgID, want int64) (StorageReport, error) {
	r := StorageReport{Org: org}
	var inflight bool
	var stale, expires, revision, now int64
	var active bool
	var ceiling sql.NullInt64
	// now is the snapshot's database time, read with the row under the org's lock: never later
	// than the usage below, so a grant counted from it expires no later than it should.
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT pool_seq,pool_report_used,pool_report_want,pool_sent_at,pool_inflight,pool_stale_seq,pool_ceiling,pool_expires_at,revision,status='active' AND enabled,`+s.dbNow()+`
FROM orgs WHERE `+storageCustomer+s.inCell()+` AND status<>'deleted'`), org).Scan(&r.Seq, &r.UsedBytes, &r.WantBytes, &r.SentAt, &inflight, &stale, &ceiling, &expires, &revision, &active, &now)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	if stale > 0 {
		return r, ErrStorageSequence
	}
	if inflight {
		return r, nil
	}
	if r.Seq == math.MaxInt64 {
		return r, ErrStorageSequence
	}
	previousUsed := r.UsedBytes
	r.UsedBytes, err = s.calendars.orgUsed(ctx, tx, org)
	if err != nil {
		return r, err
	}
	if r.UsedBytes < 0 || r.UsedBytes > maxStorageReportBytes {
		return r, ErrStorageGrant
	}
	r.Seq++
	if !active {
		want = 0
	} else if want > 0 {
		want = min(max(want, 2*max(r.UsedBytes-previousUsed, 0)), maxStorageReportBytes)
	}
	r.WantBytes = want
	r.SentAt = now
	if want > 0 && ceiling.Valid && expires > r.SentAt && ceiling.Int64 > r.UsedBytes {
		r.UsedBytes += min(ceiling.Int64-r.UsedBytes, storageFlightBytes)
	}
	err = tx.QueryRowContext(ctx, s.rebind(`UPDATE orgs SET pool_seq=?,pool_report_used=?,pool_report_want=?,pool_sent_at=?,pool_inflight=TRUE,pool_refresh=(revision<>?)
WHERE `+storageCustomer+s.inCell()+` AND status<>'deleted' RETURNING pool_seq`), r.Seq, r.UsedBytes, r.WantBytes, r.SentAt, revision, org).Scan(&r.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// ApplyStorageGrant accepts only the outstanding report's sequence. Replays and old
// replies change nothing. The adapter calls it only for a verified "ok" answer.
func (s *SQLStore) ApplyStorageGrant(ctx context.Context, org OrgID, seq, ceiling, ttl int64) error {
	if seq <= 0 || ceiling < 0 || ttl <= 0 || ttl > StorageGrantTTL {
		return ErrStorageGrant
	}
	tx, err := s.lockedTx(ctx, orgLockKey(org))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.applyStorageGrant(ctx, tx, StorageGrant{Org: org, Seq: seq, Ceiling: ceiling, TTL: ttl}); err != nil {
		return err
	}
	return tx.Commit()
}

// StorageGrant is one verified "ok" answer for ApplyStorageGrants.
type StorageGrant struct {
	Org               OrgID
	Seq, Ceiling, TTL int64
}

// ApplyStorageGrants is ApplyStorageGrant for each answer, storageChunk orgs to a transaction,
// locks in key order. An invalid answer leaves its org's report outstanding and is returned
// (the first one) after the others are applied; any other error ends the call.
func (s *SQLStore) ApplyStorageGrants(ctx context.Context, grants []StorageGrant) error {
	grants = slices.Clone(grants)
	slices.SortFunc(grants, func(a, b StorageGrant) int { return strings.Compare(orgLockKey(a.Org), orgLockKey(b.Org)) })
	out := make([]StorageBegun, len(grants))
	for i, g := range grants {
		out[i].Report.Org = g.Org
		if g.Seq <= 0 || g.Ceiling < 0 || g.TTL <= 0 || g.TTL > StorageGrantTTL {
			out[i].Err = ErrStorageGrant
		}
	}
	for start := 0; start < len(grants); start += storageChunk {
		err := s.storageChunk(ctx, out[start:min(start+storageChunk, len(grants))], func(tx *sql.Tx, i int) error {
			out[start+i].Err = s.applyStorageGrant(ctx, tx, grants[start+i])
			return out[start+i].Err
		})
		if err != nil {
			return err
		}
	}
	for _, b := range out {
		if b.Err != nil && !errors.Is(b.Err, ErrNotFound) {
			return fmt.Errorf("org %s: %w", b.Report.Org, b.Err)
		}
	}
	return nil
}

// applyStorageGrant is ApplyStorageGrant's work inside tx, which holds g.Org's write lock.
func (s *SQLStore) applyStorageGrant(ctx context.Context, tx *sql.Tx, g StorageGrant) error {
	var current, applied, used, want, sent, stale int64
	var inflight bool
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT pool_seq,pool_applied_seq,pool_report_used,pool_report_want,pool_sent_at,pool_stale_seq,pool_inflight FROM orgs WHERE `+storageCustomer), g.Org).Scan(&current, &applied, &used, &want, &sent, &stale, &inflight)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if g.Seq != current || g.Seq <= applied || stale > 0 || !inflight {
		return nil
	}
	if g.Ceiling < used || g.Ceiling-used > want {
		return ErrStorageGrant
	}
	_, err = tx.ExecContext(ctx, s.rebind(`UPDATE orgs SET pool_applied_seq=?,pool_ceiling=?,pool_expires_at=?,pool_inflight=FALSE WHERE id=?`), g.Seq, g.Ceiling, sent+g.TTL, g.Org)
	return err
}

// StaleStorageReport fences an outstanding stale answer until an operator advances
// the sequence. It never jumps to KyIdentity's number automatically, including after restore.
func (s *SQLStore) StaleStorageReport(ctx context.Context, org OrgID, seq, remoteSeq int64) error {
	if seq <= 0 || remoteSeq < seq {
		return ErrStorageGrant
	}
	tx, err := s.lockedTx(ctx, orgLockKey(org))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, s.rebind(`UPDATE orgs SET pool_refresh=FALSE,pool_stale_seq=CASE WHEN pool_stale_seq<? THEN ? ELSE pool_stale_seq END
WHERE `+storageCustomer+` AND pool_seq=? AND pool_applied_seq<? AND pool_inflight`), remoteSeq, remoteSeq, org, seq, seq)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// AdvanceStorageSequence is the operator's restore recovery, not a poller action. It
// releases the frozen report and every old grant; the next request uses a higher sequence.
func (s *SQLStore) AdvanceStorageSequence(ctx context.Context, org OrgID, past int64) error {
	if past < 0 || past == math.MaxInt64 {
		return ErrStorageSequence
	}
	tx, err := s.lockedTx(ctx, orgLockKey(org))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE orgs SET pool_seq=?,pool_stale_seq=0,pool_inflight=FALSE,pool_ceiling=NULL,pool_expires_at=0,pool_since=0,pool_refresh=TRUE
WHERE `+storageCustomer+` AND pool_seq<=? AND pool_stale_seq<=?`), past, org, past, past)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrStorageSequence
	}
	if err := s.wake(ctx, tx, WakeStorage); err != nil {
		return err
	}
	if err := s.insertAudit(ctx, tx, AuditRecord{Action: "platform.storage_sequence_advanced", Resource: "org:" + string(org), Details: "past=" + strconv.FormatInt(past, 10)}); err != nil {
		return err
	}
	return tx.Commit()
}

// ForgetStorageGrant applies unknown_org for the outstanding report. An older reply
// cannot revoke a newer grant, and a revoked grant never re-enters initial grace.
func (s *SQLStore) ForgetStorageGrant(ctx context.Context, org OrgID, seq int64) error {
	if seq <= 0 {
		return ErrStorageGrant
	}
	tx, err := s.lockedTx(ctx, orgLockKey(org))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, s.rebind(`UPDATE orgs SET pool_ceiling=NULL,pool_expires_at=0,pool_since=0,pool_inflight=FALSE,pool_refresh=FALSE,pool_applied_seq=?
 WHERE `+storageCustomer+` AND pool_seq=? AND pool_applied_seq<? AND pool_inflight`), seq, org, seq, seq)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// MarkStorageRefresh makes a committed lifecycle byte change visible to the elected worker.
func (s *SQLStore) MarkStorageRefresh(ctx context.Context, org OrgID) error {
	return s.markStorageRefresh(ctx, s.db, org)
}
func (s *SQLStore) markStorageRefresh(ctx context.Context, db txQuerier, org OrgID) error {
	res, err := db.ExecContext(ctx, s.rebind(`UPDATE orgs SET pool_refresh=TRUE WHERE `+storageCustomer+` AND status<>'deleted'`), org)
	if err != nil {
		return err
	}
	return s.wakeIf(ctx, db, res, WakeStorage)
}
