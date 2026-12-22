package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// OrgQuotas are one org's quotas from /api/suite/orgs (tenancy spec D11). A nil field falls back
// to the install setting: the key is absent, or not a positive integer (a boolean for
// BookingPages).
type OrgQuotas struct {
	MaxBytes        *int64 // the org's total: stored objects, pending messages, reservations
	MaxBytesPerUser *int64 // replaces KY_CALENDAR_MAX_BYTES_PER_USER for the org's owners
	BookingPages    *bool
}

func parseOrgQuotas(raw string) OrgQuotas {
	var keys map[string]json.RawMessage
	_ = json.Unmarshal([]byte(raw), &keys)
	var q OrgQuotas
	for name, dst := range map[string]**int64{"max_bytes": &q.MaxBytes, "max_bytes_per_user": &q.MaxBytesPerUser} {
		var n *int64
		if json.Unmarshal(keys[name], &n) == nil && n != nil && *n > 0 {
			*dst = n
		}
	}
	var b *bool
	if json.Unmarshal(keys["booking_pages"], &b) == nil {
		q.BookingPages = b
	}
	return q
}

// OrgQuotas reads org's quotas from the mirror.
func (s *SQLStore) OrgQuotas(ctx context.Context, org OrgID) (OrgQuotas, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT quotas_json FROM orgs WHERE id = ?`), org).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return OrgQuotas{}, ErrNotFound
	}
	return parseOrgQuotas(raw), err
}

// orgGuard is the org's usage before a write that max_bytes bounds: the write is refused if it
// leaves the org over max_bytes and larger than before, so a lower quota never deletes data and
// a write that shrinks the org always passes.
type orgGuard struct {
	org               OrgID
	max, before       int64
	pool              *int64 // nil exempts single/staff/default orgs and the initial bounded grace
	reported, ceiling int64
	hold              error // why pool is below ceiling for now: refreshing, or not answered for a day
}

// orgLimits applies the quotas of calendarID's org to a write, under the org's write lock:
// max_bytes_per_user replaces a per-owner byte cap, and max_bytes gives a guard to check before
// commit.
func (c *calendarStore) orgLimits(ctx context.Context, tx *sql.Tx, calendarID string, lim OwnerLimits) (OwnerLimits, *orgGuard, error) {
	var org OrgID
	if err := tx.QueryRowContext(ctx, c.q(`SELECT org_id FROM calendars WHERE id = ?`), calendarID).Scan(&org); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return lim, nil, ErrNotFound
		}
		return lim, nil, err
	}
	return c.orgLimitsForOrg(ctx, tx, org, lim)
}

// orgPoolBudget is how far a customer org may grow now: up to the last ceiling KyIdentity gave,
// for a day after the report it answered (storageGrantOutage), unless that report is dated in the
// future (storageMaxAhead). hold says why it is less than that
// ceiling for now.
func orgPoolBudget(mode, staff string, org OrgID, since, seq, sent, expires, used, stale, now int64, ceiling sql.NullInt64, inflight bool) (pool *int64, hold error) {
	if mode != "single" && org != DefaultOrg && string(org) != staff {
		budget := int64(0)
		if ceiling.Valid {
			switch {
			case inflight && stale > 0: // KyIdentity holds a newer grant this store never saw: no growth
			case expires+storageGrantOutage <= now || expires > now+StorageGrantTTL+storageMaxAhead:
				hold = ErrStorageGrantUnanswered
			case inflight && sent > now-storageAnswerWait: // also one dated ahead: the clock stepped back since
				budget = min(ceiling.Int64, used) // used includes the report's flight reservation
				hold = ErrStorageGrantRefreshing
			default: // answered, or its answer never came: KyIdentity may have released the rest
				budget = ceiling.Int64
			}
			pool = &budget
		} else if seq != 0 || since <= now-StorageGrantTTL || since > now {
			pool = &budget // no first grace, or a withdrawn grant: shrinking only
		}
	}
	return pool, hold
}

func (c *calendarStore) orgLimitsForOrg(ctx context.Context, tx *sql.Tx, org OrgID, lim OwnerLimits) (OwnerLimits, *orgGuard, error) {
	var raw, mode, staff string
	var since, seq, sent, expires, used, stale, now int64
	var ceiling sql.NullInt64
	var inflight bool
	err := tx.QueryRowContext(ctx, c.q(`SELECT o.quotas_json,
COALESCE((SELECT value FROM server_settings WHERE key='tenancy_mode'), ''),
COALESCE((SELECT value FROM server_settings WHERE key='tenancy_staff_org'), ''),
o.pool_since,o.pool_seq,o.pool_sent_at,o.pool_ceiling,o.pool_expires_at,o.pool_inflight,o.pool_report_used,o.pool_stale_seq,`+c.store.dbNow()+`
FROM orgs o WHERE o.id = ?`), org).
		Scan(&raw, &mode, &staff, &since, &seq, &sent, &ceiling, &expires, &inflight, &used, &stale, &now)
	if errors.Is(err, sql.ErrNoRows) {
		return lim, nil, ErrNotFound
	} else if err != nil {
		return lim, nil, err
	}
	q := parseOrgQuotas(raw)
	if q.MaxBytesPerUser != nil {
		lim.MaxBytes = *q.MaxBytesPerUser
	}
	pool, hold := orgPoolBudget(mode, staff, org, since, seq, sent, expires, used, stale, now, ceiling, inflight)
	if q.MaxBytes == nil && pool == nil {
		return lim, nil, nil
	}
	before, err := c.orgUsed(ctx, tx, org)
	guard := &orgGuard{org: org, before: before, pool: pool, reported: used, ceiling: ceiling.Int64, hold: hold}
	if q.MaxBytes != nil {
		guard.max = *q.MaxBytes
	}
	return lim, guard, err
}

// senderByteLimit applies the sender's own org quota to the install's per-user limit (0: none).
func (c *calendarStore) senderByteLimit(ctx context.Context, tx *sql.Tx, sender string, fallback int64) (int64, error) {
	var raw string
	err := tx.QueryRowContext(ctx, c.q(`SELECT o.quotas_json FROM users u JOIN orgs o ON o.id=u.org_id WHERE u.id=?`), sender).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return fallback, nil
	} else if err != nil {
		return 0, err
	}
	if q := parseOrgQuotas(raw); q.MaxBytesPerUser != nil {
		return *q.MaxBytesPerUser, nil
	}
	return fallback, nil
}

// storageShrinkMinBytes is the minimum freed-byte floor (paired with 25% of the granted
// headroom) required before a shrinking write marks pool_refresh=TRUE and wakes storage refresh.
// Variable so tests can adjust it alongside storageFlightBytes.
var storageShrinkMinBytes int64 = 4 << 20

func (g *orgGuard) check(ctx context.Context, c *calendarStore, tx *sql.Tx) error {
	return g.checkDelta(ctx, c, tx, 0, false)
}

func (g *orgGuard) checkDelta(ctx context.Context, c *calendarStore, tx *sql.Tx, delta int64, exactDelta bool) error {
	if g == nil {
		return nil
	}
	var after int64
	if exactDelta {
		after = g.before + delta
	} else {
		var err error
		after, err = c.orgUsed(ctx, tx, g.org)
		if err != nil {
			return err
		}
	}
	if after > g.before {
		if g.max > 0 && after > g.max {
			return byteQuota(QuotaOrgPool, g.max, g.before, after-g.before)
		}
		if g.pool != nil && after > *g.pool {
			err := byteQuota(QuotaOrgPool, *g.pool, g.before, after-g.before)
			if g.hold != ErrStorageGrantRefreshing || after <= g.ceiling {
				err.cause = g.hold
			}
			return err
		}
	}
	// Signal after half the granted headroom is consumed, or when freed bytes are material
	// (at least max(25% of grant, storageShrinkMinBytes)) so tiny edits never cause a refresh storm.
	grant := max(g.ceiling-g.reported, 0)
	shrinkThreshold := max((grant+3)/4, storageShrinkMinBytes)
	materialShrink := after < g.before && g.reported-after >= shrinkThreshold
	halfGrantConsumed := after > g.before && after-g.reported >= (grant+1)/2
	if g.pool != nil && (materialShrink || halfGrantConsumed) {
		if _, err := tx.ExecContext(ctx, c.q(`UPDATE orgs SET pool_refresh=TRUE WHERE id=?`), g.org); err != nil {
			return err
		}
		return c.store.wake(ctx, tx, WakeStorage)
	}
	return nil
}

// orgUsed counts what max_bytes bounds, as ownerUsage does for one owner: the org's stored
// objects (org_usage), its pending outbox bodies, its senders' unfiled scheduling-inbox messages, the reservations on its calendars and its
// senders' pending cancellation growth. A missing org_usage row is an error, never zero.
func (c *calendarStore) orgUsed(ctx context.Context, tx *sql.Tx, org OrgID) (int64, error) {
	used, err := c.orgsUsed(ctx, tx, []OrgID{org})
	return used[org], err
}

// orgsUsed is orgUsed for each of orgs, in a fixed number of statements however many there are.
func (c *calendarStore) orgsUsed(ctx context.Context, tx *sql.Tx, orgs []OrgID) (map[OrgID]int64, error) {
	used := make(map[OrgID]int64, len(orgs))
	if len(orgs) == 0 {
		return used, nil
	}
	in, args := inList(orgs)
	rows, err := tx.QueryContext(ctx, c.q(`SELECT u.org_id, u.bytes
 + (SELECT COALESCE(SUM(LENGTH(body) + COALESCE(LENGTH(sealed), 0) + COALESCE(LENGTH(envelope_record), 0)), 0) FROM scheduling_outbox WHERE status = 'pending' AND org_id = u.org_id)
 + (SELECT COALESCE(SUM(r.bytes), 0) FROM cancellation_reservations r JOIN calendars c ON c.id = r.calendar_id WHERE c.org_id = u.org_id)
 + (SELECT COALESCE(SUM(`+inboxBytes+`), 0) FROM scheduling_inbox i JOIN users s ON s.id = i.sender_id WHERE s.org_id = u.org_id)
 FROM org_usage u WHERE u.org_id IN (`+in+`)`), args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var org OrgID
		var n int64
		if err := rows.Scan(&org, &n); err != nil {
			rows.Close()
			return nil, err
		}
		used[org] = n
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, org := range orgs {
		if _, ok := used[org]; !ok {
			return nil, fmt.Errorf("store: org %s has no usage row", org)
		}
	}
	growth, err := c.cancellationGrowthOfOrgs(ctx, tx, orgs)
	if err != nil {
		return nil, err
	}
	for org, g := range growth {
		used[org] += g
	}
	return used, nil
}
