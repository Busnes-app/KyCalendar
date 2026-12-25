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
	// How long past its expiry a grant KyIdentity did not renew is still spent, up to its ceiling:
	// growing writes outlast an outage as long as sessions do, OrgFresh after the answered report
	// was sent (owner decision, 2026-12-22). Any answer replaces the grant at once.
	storageGrantOutage = int64(OrgFresh/time.Second) - StorageGrantTTL
	// How far ahead of the database's clock an answered report may be dated, as for the org's own
	// answer: further, its 24 hours would have no end.
	storageMaxAhead = int64(orgMaxAhead / time.Second)
	// How long a report may wait for its answer before it counts as unanswered. Longer than the
	// request can take (the guarded client's 20 s).
	storageAnswerWait = 30
)

// storageFlightBytes bounds the growth a report reserves for its own round trip (a var for tests).
var storageFlightBytes int64 = 16 << 20

var ErrStorageSequence = errors.New("storage report sequence requires operator recovery")
var ErrStorageGrant = errors.New("invalid storage grant")

// ErrStorageGrantRefreshing is returned when a write is momentarily blocked by an in-flight
// storage-pool report snapshot (pool_inflight) even though the org holds a grant
// whose ceiling would admit the write. It wraps ErrQuotaExceeded so callers that do not
// retry still fail closed with 507.
var ErrStorageGrantRefreshing = fmt.Errorf("storage grant refresh in flight: %w", ErrQuotaExceeded)

// ErrStorageGrantUnanswered refuses growth once KyIdentity has answered no report for a day: an
// outage, not a full pool, so it is answered 503. It wraps ErrQuotaExceeded like the above.
var ErrStorageGrantUnanswered = fmt.Errorf("storage grant not renewed for a day: %w", ErrQuotaExceeded)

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
// may be none. While the request is under way, writes may not exceed its used_bytes, so the report
// reserves a flight allowance inside the old grant (orgUsed + flight): growth during the round trip
// fits both the old and any new ceiling, instead of being refused while the grant renews. A report
// not answered within storageAnswerWait frees the old ceiling again: orgUsed may then pass what
// KyIdentity holds, by the old grant's headroom at most, until a report is answered.
// No SQL lock is held across a network request. Retries return the exact frozen report.
func (s *SQLStore) BeginStorageReport(ctx context.Context, org OrgID, want int64) (StorageReport, error) {
	out, err := s.BeginStorageReports(ctx, []StorageDemand{{Org: org, WantBytes: want}})
	if err != nil {
		return StorageReport{Org: org}, err
	}
	return out[0].Report, out[0].Err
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
// transaction that takes their write locks in key order (as lockOrgsOf does), then reads, counts
// and records the chunk in a fixed number of statements, however many orgs it holds. Per-org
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
		end := min(start+storageChunk, len(due))
		if err := s.beginStorageChunk(ctx, out[start:end], due[start:end]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// storageChunkTx begins a transaction holding the write lock of each org of chunk not already
// refused, taken in one statement in chunk's (key) order, and returns those orgs.
func (s *SQLStore) storageChunkTx(ctx context.Context, chunk []StorageBegun) (*sql.Tx, []OrgID, error) {
	var orgs []OrgID
	var keys []string
	for _, b := range chunk {
		if b.Err == nil {
			orgs = append(orgs, b.Report.Org)
			keys = append(keys, orgLockKey(b.Report.Org))
		}
	}
	if len(orgs) == 0 {
		return nil, nil, nil
	}
	tx, err := s.lockedTx(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err := s.lockKeys(ctx, tx, slices.Compact(keys)); err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}
	return tx, orgs, nil
}

// poolRow is an org's storage-pool state as a report or grant reads it under the org's lock.
type poolRow struct {
	seq, applied, used, want, sent, stale, expires, revision, now int64
	inflight, active                                              bool
	ceiling                                                       sql.NullInt64
}

// beginStorageChunk is BeginStorageReports for one chunk, in one transaction. Each org's work is
// what BeginStorageReport did alone; an org named twice gets the first one's outcome, as a
// second report finds the first in flight.
func (s *SQLStore) beginStorageChunk(ctx context.Context, chunk []StorageBegun, due []StorageDemand) error {
	tx, orgs, err := s.storageChunkTx(ctx, chunk)
	if tx == nil {
		return err
	}
	defer tx.Rollback()
	in, args := inList(orgs)
	// now is the snapshot's database time, read with the row under the org's lock: never later
	// than the usage below, so a grant counted from it expires no later than it should.
	rows, err := tx.QueryContext(ctx, s.rebind(`SELECT id,pool_seq,pool_report_used,pool_report_want,pool_sent_at,pool_inflight,pool_stale_seq,pool_ceiling,pool_expires_at,revision,status='active' AND enabled,`+s.dbNow()+`
FROM orgs WHERE orgs.id IN (`+in+`) AND `+storageCustomers+s.inCell()+` AND status<>'deleted'`), args...)
	if err != nil {
		return err
	}
	state := map[OrgID]poolRow{}
	for rows.Next() {
		var org OrgID
		var r poolRow
		if err := rows.Scan(&org, &r.seq, &r.used, &r.want, &r.sent, &r.inflight, &r.stale, &r.ceiling, &r.expires, &r.revision, &r.active, &r.now); err != nil {
			rows.Close()
			return err
		}
		state[org] = r
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	first := map[OrgID]int{}
	var count []OrgID
	for i := range chunk {
		b := &chunk[i]
		if b.Err != nil {
			continue
		}
		if _, dup := first[b.Report.Org]; dup {
			continue
		}
		first[b.Report.Org] = i
		r, ok := state[b.Report.Org]
		if !ok {
			b.Err = ErrNotFound
			continue
		}
		b.Report = StorageReport{Org: b.Report.Org, Seq: r.seq, UsedBytes: r.used, WantBytes: r.want, SentAt: r.sent}
		switch {
		case r.stale > 0, !r.inflight && r.seq == math.MaxInt64:
			b.Err = ErrStorageSequence
		case !r.inflight:
			count = append(count, b.Report.Org)
		}
	}
	used, err := s.calendars.orgsUsed(ctx, tx, count)
	if err != nil {
		return err
	}
	var values []string
	var vargs []any
	var updated []int
	for _, org := range count {
		i := first[org]
		b, r := &chunk[i], state[org]
		n := used[org]
		if n < 0 || n > maxStorageReportBytes {
			b.Err = ErrStorageGrant
			continue
		}
		want := due[i].WantBytes
		if !r.active {
			want = 0
		} else if want > 0 {
			want = min(max(want, 2*max(n-r.used, 0)), maxStorageReportBytes)
		}
		b.Report.Seq++
		b.Report.UsedBytes = n
		b.Report.WantBytes = want
		b.Report.SentAt = r.now
		if want > 0 && r.ceiling.Valid && r.expires+storageGrantOutage > r.now && r.ceiling.Int64 > n {
			b.Report.UsedBytes += min(r.ceiling.Int64-n, storageFlightBytes)
		}
		values = append(values, `SELECT CAST(? AS TEXT) AS org, CAST(? AS BIGINT) AS seq, CAST(? AS BIGINT) AS used, CAST(? AS BIGINT) AS want, CAST(? AS BIGINT) AS sent, CAST(? AS BIGINT) AS rev`)
		vargs = append(vargs, string(org), b.Report.Seq, b.Report.UsedBytes, b.Report.WantBytes, b.Report.SentAt, r.revision)
		updated = append(updated, i)
	}
	if len(updated) > 0 {
		rows, err := tx.QueryContext(ctx, s.rebind(`UPDATE orgs SET pool_seq=v.seq,pool_report_used=v.used,pool_report_want=v.want,pool_sent_at=v.sent,pool_inflight=TRUE,pool_refresh=(orgs.revision<>v.rev)
FROM (`+strings.Join(values, " UNION ALL ")+`) v WHERE orgs.id=v.org AND `+storageCustomers+s.inCell()+` AND status<>'deleted' RETURNING id`), vargs...)
		if err != nil {
			return err
		}
		written := map[OrgID]bool{}
		for rows.Next() {
			var org OrgID
			if err := rows.Scan(&org); err != nil {
				rows.Close()
				return err
			}
			written[org] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, i := range updated {
			if !written[chunk[i].Report.Org] {
				chunk[i].Err = ErrNotFound
			}
		}
	}
	for i := range chunk {
		if j, ok := first[chunk[i].Report.Org]; ok && j != i && chunk[i].Err == nil {
			chunk[i] = chunk[j]
		}
	}
	return tx.Commit()
}

// ApplyStorageGrant accepts only the outstanding report's sequence. Replays and old
// replies change nothing. The adapter calls it only for a verified "ok" answer.
func (s *SQLStore) ApplyStorageGrant(ctx context.Context, org OrgID, seq, ceiling, ttl int64) error {
	out, err := s.applyStorageGrants(ctx, []StorageGrant{{Org: org, Seq: seq, Ceiling: ceiling, TTL: ttl}})
	if err != nil {
		return err
	}
	return out[0].Err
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
	out, err := s.applyStorageGrants(ctx, grants)
	if err != nil {
		return err
	}
	for _, b := range out {
		if b.Err != nil && !errors.Is(b.Err, ErrNotFound) {
			return fmt.Errorf("org %s: %w", b.Report.Org, b.Err)
		}
	}
	return nil
}

// applyStorageGrants applies grants a chunk at a time, each chunk in a fixed number of
// statements, and returns each answer's outcome (ErrNotFound, ErrStorageGrant or nil).
func (s *SQLStore) applyStorageGrants(ctx context.Context, grants []StorageGrant) ([]StorageBegun, error) {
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
		end := min(start+storageChunk, len(grants))
		if err := s.applyStorageChunk(ctx, out[start:end], grants[start:end]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// applyStorageChunk is applyStorageGrants for one chunk, in one transaction. Each answer is
// checked as ApplyStorageGrant did alone; once one is applied, a later one for the same org finds
// no report outstanding and changes nothing.
func (s *SQLStore) applyStorageChunk(ctx context.Context, chunk []StorageBegun, grants []StorageGrant) error {
	tx, orgs, err := s.storageChunkTx(ctx, chunk)
	if tx == nil {
		return err
	}
	defer tx.Rollback()
	in, args := inList(orgs)
	rows, err := tx.QueryContext(ctx, s.rebind(`SELECT id,pool_seq,pool_applied_seq,pool_report_used,pool_report_want,pool_sent_at,pool_stale_seq,pool_inflight,`+s.dbNow()+` FROM orgs WHERE orgs.id IN (`+in+`) AND `+storageCustomers), args...)
	if err != nil {
		return err
	}
	state := map[OrgID]poolRow{}
	for rows.Next() {
		var org OrgID
		var r poolRow
		if err := rows.Scan(&org, &r.seq, &r.applied, &r.used, &r.want, &r.sent, &r.stale, &r.inflight, &r.now); err != nil {
			rows.Close()
			return err
		}
		state[org] = r
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	applied := map[OrgID]bool{}
	var values []string
	var vargs []any
	for i, g := range grants {
		b := &chunk[i]
		if b.Err != nil {
			continue
		}
		r, ok := state[g.Org]
		if !ok {
			b.Err = ErrNotFound
			continue
		}
		if applied[g.Org] || g.Seq != r.seq || g.Seq <= r.applied || r.stale > 0 || !r.inflight {
			continue
		}
		if g.Ceiling < r.used || g.Ceiling-r.used > r.want {
			b.Err = ErrStorageGrant
			continue
		}
		applied[g.Org] = true
		late := 0 // an answer to an old snapshot: usage may have grown since, so report again at once
		if r.sent <= r.now-storageAnswerWait {
			late = 1
		}
		values = append(values, `SELECT CAST(? AS TEXT) AS org, CAST(? AS BIGINT) AS seq, CAST(? AS BIGINT) AS ceiling, CAST(? AS BIGINT) AS expires, CAST(? AS BIGINT) AS late`)
		vargs = append(vargs, string(g.Org), g.Seq, g.Ceiling, r.sent+g.TTL, late)
	}
	if len(values) > 0 {
		if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE orgs SET pool_applied_seq=v.seq,pool_ceiling=v.ceiling,pool_expires_at=v.expires,pool_inflight=FALSE,pool_refresh=(orgs.pool_refresh OR v.late=1)
FROM (`+strings.Join(values, " UNION ALL ")+`) v WHERE orgs.id=v.org`), vargs...); err != nil {
			return err
		}
	}
	return tx.Commit()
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

// storageSequencePassed releases the frozen report and every old grant, beside a new pool_seq.
const storageSequencePassed = `pool_stale_seq=0,pool_inflight=FALSE,pool_ceiling=NULL,pool_expires_at=0,pool_since=0,pool_refresh=TRUE`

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
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE orgs SET pool_seq=?,`+storageSequencePassed+`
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

// AdvanceAllStorageSequences is AdvanceStorageSequence for every customer org, for a database restored
// from a backup: each goes past the current time in milliseconds, which is beyond any sequence counted
// up from there, or past its own number where that is larger. It returns how many orgs it advanced;
// after an error the rest is left as it was, and the call may be repeated. As above, it is only the
// operator's: with an older server still running, both would report as the newest.
func (s *SQLStore) AdvanceAllStorageSequences(ctx context.Context) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,pool_seq,pool_stale_seq,`+s.dbNow()+`*1000 FROM orgs WHERE `+storageCustomers+` ORDER BY id`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type step struct {
		org  OrgID
		past int64
	}
	var steps []step
	for rows.Next() {
		var org OrgID
		var seq, stale, now int64
		if err := rows.Scan(&org, &seq, &stale, &now); err != nil {
			return 0, err
		}
		steps = append(steps, step{org, max(seq, stale, now)})
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	rows.Close() // SQLite has one connection
	for i, v := range steps {
		if err := s.AdvanceStorageSequence(ctx, v.org, v.past); err != nil {
			return i, fmt.Errorf("org %s: %w", v.org, err)
		}
	}
	return len(steps), nil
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
