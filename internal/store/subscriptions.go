package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"time"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

func (c *calendarStore) CreateSubscribedCalendar(ctx context.Context, cal *Calendar, sub *Subscription, maxCalendars, maxSubscriptions int) error {
	cal.CreatedAt = time.Now().UTC()
	cal.Subscribed = true
	tx, err := c.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.lockOwner(ctx, tx, cal.OwnerKind, cal.OwnerID); err != nil {
		return err
	}
	var cals, subs int
	err = tx.QueryRowContext(ctx, c.q(`SELECT COUNT(*), COUNT(s.calendar_id) FROM calendars c
LEFT JOIN calendar_subscriptions s ON s.calendar_id = c.id WHERE c.owner_kind = ? AND c.owner_id = ?`), cal.OwnerKind, cal.OwnerID).Scan(&cals, &subs)
	if err != nil {
		return err
	}
	if (maxCalendars > 0 && cals >= maxCalendars) || (maxSubscriptions > 0 && subs >= maxSubscriptions) {
		return ErrQuotaExceeded
	}
	org, err := c.ownerOrg(ctx, tx, cal)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.q(`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, color, description, created_at, org_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`), cal.ID, cal.OwnerKind, cal.OwnerID, cal.Slug, cal.Name, cal.Color, cal.Description, cal.CreatedAt, org); err != nil {
		if isUniqueViolation(err) {
			return ErrAlreadyExists
		}
		return err
	}
	cal.Components = []string{"VEVENT"} // the column default: a feed mirrors events only
	sub.CalendarID, sub.OwnerID = cal.ID, cal.OwnerID
	if err := tx.QueryRowContext(ctx, c.q(`INSERT INTO calendar_subscriptions
(calendar_id, url_sealed, url_host, etag, last_modified, refreshed_at, checked_at, next_check_at, failures, error, claimed_until)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING `+c.claimText()), sub.CalendarID, sub.URLSealed, sub.URLHost, sub.ETag, sub.LastModified,
		utcPtr(sub.RefreshedAt), utcPtr(sub.CheckedAt), sub.NextCheckAt.UTC(), sub.Failures, sub.Error, utcPtr(sub.ClaimedUntil)).Scan(&sub.Claim); err != nil {
		return err
	}
	return tx.Commit()
}

func utcPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC()
}

const subscriptionSelect = `SELECT s.calendar_id, c.owner_id, s.url_sealed, s.url_host, s.etag, s.last_modified,
s.refreshed_at, s.checked_at, s.next_check_at, s.failures, s.error, s.feed_mark, c.org_id
FROM calendar_subscriptions s JOIN calendars c ON c.id = s.calendar_id `

func scanSubscription(row interface{ Scan(...any) error }) (*Subscription, error) {
	var s Subscription
	var refreshed, checked sql.NullTime
	err := row.Scan(&s.CalendarID, &s.OwnerID, &s.URLSealed, &s.URLHost, &s.ETag, &s.LastModified,
		&refreshed, &checked, &s.NextCheckAt, &s.Failures, &s.Error, &s.FeedMark, &s.OrgID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if refreshed.Valid {
		s.RefreshedAt = &refreshed.Time
	}
	if checked.Valid {
		s.CheckedAt = &checked.Time
	}
	return &s, err
}

func (c *calendarStore) GetSubscription(ctx context.Context, calendarID string) (*Subscription, error) {
	return scanSubscription(c.store.db.QueryRowContext(ctx, c.q(subscriptionSelect+`WHERE s.calendar_id = ?`), calendarID))
}

func (c *calendarStore) DueSubscriptions(ctx context.Context, now time.Time, limit int) ([]*Subscription, error) {
	turns := `c.owner_id`
	if len(c.store.cells) > 0 {
		turns = `c.org_id`
	}
	rows, err := c.store.db.QueryContext(ctx, c.q(subscriptionSelect+`WHERE `+claimable+` AND `+c.store.ownerServed()+`
ORDER BY ROW_NUMBER() OVER (PARTITION BY `+turns+` ORDER BY s.next_check_at, s.calendar_id), s.next_check_at, s.calendar_id LIMIT ?`), now.UTC(), now.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Subscription
	for rows.Next() {
		s, err := scanSubscription(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ownerServed is a SQL condition on the calendars row c: its org serves and its owner, always a person
// for a subscribed calendar, is active and no administrator, who has no calendars: not paused, disabled or
// removed.
func (s *SQLStore) ownerServed() string {
	return s.orgServes("c.org_id") + ` AND EXISTS (SELECT 1 FROM users p WHERE p.id = c.owner_id AND p.status = 'active' AND p.role <> 'admin')`
}

func (c *calendarStore) SubscriptionPaused(ctx context.Context, calendarID string) (bool, error) {
	return c.ownerPaused(ctx, c.store.db, calendarID)
}

func (c *calendarStore) ownerPaused(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, calendarID string) (paused bool, err error) {
	err = q.QueryRowContext(ctx, c.q(`SELECT EXISTS (SELECT 1 FROM calendars c WHERE c.id = ? AND NOT (`+c.store.ownerServed()+`))`), calendarID).Scan(&paused)
	return paused, err
}

// ownedBy is ErrNotFound unless calendarID is ownerID's own, and keeps ownerID from being stopped or
// erased until tx ends. An erasure deletes the account before it hands calendars over, so it comes wholly
// before the caller's write or after it. Take it after the advisory locks and before any calendar row, as
// an erasure does. SQLite's single connection needs no lock.
func (c *calendarStore) ownedBy(ctx context.Context, tx *sql.Tx, ownerID, calendarID string) error {
	if c.store.driver == "postgres" {
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM users WHERE id = $1 FOR SHARE`, ownerID); err != nil {
			return err
		}
	}
	// A statement of its own: it sees what the lock waited for.
	var owned bool
	err := tx.QueryRowContext(ctx, c.q(`SELECT EXISTS (SELECT 1 FROM calendars WHERE id = ? AND owner_kind = 'user' AND owner_id = ?)`), calendarID, ownerID).Scan(&owned)
	if err == nil && !owned {
		return ErrNotFound
	}
	return err
}

// holdOwner is ownedBy, and ErrOwnerPaused unless the owner is served.
func (c *calendarStore) holdOwner(ctx context.Context, tx *sql.Tx, ownerID, calendarID string) error {
	if err := c.ownedBy(ctx, tx, ownerID, calendarID); err != nil {
		return err
	}
	paused, err := c.ownerPaused(ctx, tx, calendarID)
	if err == nil && paused {
		return ErrOwnerPaused
	}
	return err
}

// SubscriptionClaim is how long a server that stopped during a check keeps others from the subscription.
const SubscriptionClaim = 2 * time.Minute

// claimable is a condition on the calendar_subscriptions row s: due, and no server checks it. It takes the
// time twice.
const claimable = `s.next_check_at <= ? AND (s.claimed_until IS NULL OR s.claimed_until <= ?)`

func (c *calendarStore) ClaimDueSubscription(ctx context.Context, calendarID string, now time.Time) (Claim, error) {
	return c.claim(ctx, `UPDATE calendar_subscriptions AS s SET claimed_until = ? WHERE s.calendar_id = ? AND `+claimable,
		now.Add(SubscriptionClaim).UTC(), calendarID, now.UTC(), now.UTC())
}

func (c *calendarStore) ClaimSubscriptionCheck(ctx context.Context, calendarID string, now, notAfter time.Time) (Claim, error) {
	return c.claim(ctx, `UPDATE calendar_subscriptions SET checked_at = ?, claimed_until = ?
WHERE calendar_id = ? AND (checked_at IS NULL OR checked_at <= ?) AND (claimed_until IS NULL OR claimed_until <= ?)`,
		now.UTC(), now.Add(SubscriptionClaim).UTC(), calendarID, notAfter.UTC(), now.UTC())
}

func (c *calendarStore) ClaimSubscription(ctx context.Context, calendarID string, now time.Time) (Claim, error) {
	return c.claim(ctx, `UPDATE calendar_subscriptions SET claimed_until = ? WHERE calendar_id = ? AND (claimed_until IS NULL OR claimed_until <= ?)`,
		now.Add(SubscriptionClaim).UTC(), calendarID, now.UTC())
}

func (c *calendarStore) ReleaseSubscription(ctx context.Context, calendarID string, claim Claim) error {
	_, err := c.store.db.ExecContext(ctx, c.q(`UPDATE calendar_subscriptions SET claimed_until = NULL WHERE calendar_id = ? AND `+c.claimIs()), calendarID, claim)
	return err
}

func (c *calendarStore) claim(ctx context.Context, query string, args ...any) (claim Claim, err error) {
	err = c.store.db.QueryRowContext(ctx, c.q(query+` RETURNING `+c.claimText()), args...).Scan(&claim)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return claim, err
}

// claimText is a subscription's Claim: claimed_until as text, exact, and the same in every session.
func (c *calendarStore) claimText() string {
	if c.store.driver == "postgres" {
		// Whole microseconds, which is what PostgreSQL keeps: a time's own text depends on the session's settings.
		return `COALESCE(CAST(CAST(EXTRACT(EPOCH FROM claimed_until) * 1000000 AS BIGINT) AS TEXT), '')`
	}
	return `COALESCE(CAST(claimed_until AS TEXT), '')`
}

// claimIs is a condition on a calendar_subscriptions row: its Claim is the one given, "" for none. It belongs
// in the write itself, so that nobody claims the subscription in between.
func (c *calendarStore) claimIs() string { return c.claimText() + ` = ?` }

// holdClaim keeps the subscription from being claimed until tx ends: ErrClaimLost if its Claim isn't claim,
// ErrNotFound without a subscription. Take it after the calendar's row, as whoever deletes that does.
func (c *calendarStore) holdClaim(ctx context.Context, tx *sql.Tx, calendarID string, claim Claim) error {
	if c.store.driver == "postgres" {
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM calendars WHERE id = $1 FOR UPDATE`, calendarID); err != nil {
			return err
		}
	}
	// A write, though it changes nothing: it keeps the row.
	res, err := tx.ExecContext(ctx, c.q(`UPDATE calendar_subscriptions SET claimed_until = claimed_until WHERE calendar_id = ? AND `+c.claimIs()), calendarID, claim)
	if err != nil {
		return err
	}
	return c.claimed(ctx, tx, calendarID, res)
}

// claimed is nil if a write under claimIs changed calendarID's subscription, else ErrNotFound without one and
// ErrClaimLost with one.
func (c *calendarStore) claimed(ctx context.Context, tx *sql.Tx, calendarID string, res sql.Result) error {
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return err
	}
	var subscribed bool
	if err := tx.QueryRowContext(ctx, c.q(`SELECT EXISTS (SELECT 1 FROM calendar_subscriptions WHERE calendar_id = ?)`), calendarID).Scan(&subscribed); err != nil {
		return err
	}
	if !subscribed {
		return ErrNotFound
	}
	return ErrClaimLost
}

func (c *calendarStore) RecordSubscriptionCheck(ctx context.Context, s *Subscription) error {
	tx, err := c.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.holdOwner(ctx, tx, s.OwnerID, s.CalendarID); err != nil {
		return err
	}
	if err := c.recordOutcome(ctx, tx, s, s.Claim); err != nil {
		return err
	}
	return tx.Commit()
}

// recordOutcome stores s's validators, times and failure, and ends claim.
func (c *calendarStore) recordOutcome(ctx context.Context, tx *sql.Tx, s *Subscription, claim Claim) error {
	res, err := tx.ExecContext(ctx, c.q(`UPDATE calendar_subscriptions SET etag = ?, last_modified = ?,
refreshed_at = ?, checked_at = ?, next_check_at = ?, failures = ?, error = ?, claimed_until = NULL WHERE calendar_id = ? AND `+c.claimIs()),
		s.ETag, s.LastModified, utcPtr(s.RefreshedAt), utcPtr(s.CheckedAt), s.NextCheckAt.UTC(), s.Failures, s.Error, s.CalendarID, claim)
	if err != nil {
		return err
	}
	return c.claimed(ctx, tx, s.CalendarID, res)
}

// MaxSealedSubscription bounds one subscribed calendar on a hosted server, counted as the org's
// storage grant charges it (migrations.ObjectBytes: skeleton plus sealed parts). A refresh is one
// write, so it must fit the room an org gets at a renewal (baseStorageDemand, 64 MiB) and leave some
// of it for the org's other writes until the next try: a larger one could be refused as "full" for good.
const MaxSealedSubscription = 48 << 20

func (c *calendarStore) ReplaceSubscriptionObjects(ctx context.Context, ownerID, calendarID string, objs []*CalendarObject, lim OwnerLimits, claim Claim, link *Subscription) error {
	return c.replaceSubscription(ctx, ownerID, calendarID, objs, lim, nil, claim, link)
}

func (c *calendarStore) ReplaceSealedSubscription(ctx context.Context, ownerID, calendarID string, f SealedFeed, lim OwnerLimits) error {
	return c.replaceSubscription(ctx, ownerID, calendarID, f.Objects, lim, &f, f.Claim, f.Link)
}

func (c *calendarStore) SubscriptionMarks(ctx context.Context, calendarID string) (map[string]string, error) {
	rows, err := c.store.db.QueryContext(ctx, c.q(`SELECT name, feed_mark FROM calendar_objects WHERE calendar_id = ? AND feed_mark <> ''`), calendarID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	marks := map[string]string{}
	for rows.Next() {
		var name, mark string
		if err := rows.Scan(&name, &mark); err != nil {
			return nil, err
		}
		marks[name] = mark
	}
	return marks, rows.Err()
}

// partsUnder reports whether sealed names worker key id at version in at least one part.
func partsUnder(sealed []byte, id string, version uint64) bool {
	parts, err := contentkey.DecodePartsV2(sealed)
	if err != nil {
		return false
	}
	for _, p := range parts {
		if p.Ref == contentkey.RefWorker && p.WorkerKey == id && p.KeyVersion == version {
			return true
		}
	}
	return false
}

// feedWorkerKey is the worker key every part of sealed is under at version, as a hosted refresh stores an
// entry; "" if it is anything else.
func feedWorkerKey(sealed []byte, version uint64) string {
	parts, err := contentkey.DecodePartsV2(sealed)
	if err != nil || len(parts) == 0 {
		return ""
	}
	for _, p := range parts {
		if p.Ref != contentkey.RefWorker || p.WorkerKey != parts[0].WorkerKey || p.KeyVersion != version || p.Provenance != "feed" {
			return ""
		}
	}
	return parts[0].WorkerKey
}

// replaceSubscription makes objs, and what a hosted refresh f keeps, the calendar's whole content, and link,
// if there is one, what it mirrors. claim is the caller's.
func (c *calendarStore) replaceSubscription(ctx context.Context, ownerID, calendarID string, objs []*CalendarObject, lim OwnerLimits, f *SealedFeed, claim Claim, link *Subscription) error {
	now := time.Now().UTC()
	hosted := c.store.requireSealed.Load()
	var newBytes int64
	kept := map[string]string{} // marks by name
	if f != nil {
		if len(f.Worker.Wrapped) == 0 {
			return ErrInvalidParts
		}
		maps.Copy(kept, f.Marks)
		for _, o := range objs {
			if key := feedWorkerKey(o.Sealed, f.Worker.Version); key == "" || key != f.Worker.ID {
				return ErrInvalidParts
			}
			delete(kept, o.Name)
		}
	}
	for _, o := range objs {
		o.CalendarID, o.ModifiedAt = calendarID, now
		if hosted || f != nil || len(o.Sealed) > 0 {
			if len(o.Sealed) == 0 {
				return ErrPlaintextRefused
			}
			if !contentkey.IsPartsV2(o.Sealed) {
				return ErrInvalidParts
			}
			parts, err := contentkey.DecodePartsV2(o.Sealed)
			if err != nil || len(parts) == 0 {
				return ErrInvalidParts
			}
			ovs, err := skeleton.OverridesV2(o.Data)
			if err != nil {
				return ErrInvalidSkeleton
			}
			bound, err := skeleton.BoundV2(o.Data, ovs, partBoundsV2(parts))
			if err != nil || bound > calendar.MaxObjectSize {
				return ErrObjectTooLarge
			}
			newBytes += int64(len(o.Data) + len(o.Sealed))
		} else {
			newBytes += int64(len(o.Data))
		}
	}
	if f != nil && newBytes > MaxSealedSubscription {
		return ErrSubscriptionTooLarge
	}

	tx, err := c.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The same lock order as PutObject: org, owner, then the calendar row in bump. holdOwner's comes before that.
	if err := c.store.lockCalendarOrg(ctx, tx, lim.MaxTotalBytes > 0, calendarID); err != nil {
		return err
	}
	if err := c.lockOwner(ctx, tx, "user", ownerID); err != nil {
		return err
	}
	if err := c.holdOwner(ctx, tx, ownerID, calendarID); err != nil {
		return err
	}
	// The calendar's row comes before its keys, as for whoever deletes it.
	if err := c.holdClaim(ctx, tx, calendarID, claim); err != nil {
		return err
	}
	if f != nil {
		// A rotation since the seal: the caller seals again to the new version (EE9(5)).
		var newest int64
		if err := tx.QueryRowContext(ctx, c.q(`SELECT COALESCE(MAX(version), 0) FROM calendar_keys WHERE calendar_id = ?`), calendarID).Scan(&newest); err != nil {
			return err
		}
		if uint64(newest) != f.Worker.Version {
			return ErrRotateRequired
		}
	}

	type row struct {
		etag    string
		sealed  bool
		version int64
	}
	current := map[string]row{}
	keys := map[string]bool{} // the kept entries' worker keys
	found := 0
	rows, err := tx.QueryContext(ctx, c.q(`SELECT name, etag, sealed, parts_version, feed_mark, `+objBytes+` FROM calendar_objects WHERE calendar_id = ?`), calendarID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, stored string
		var r row
		var sealed []byte
		var size int64
		if err := rows.Scan(&name, &r.etag, &sealed, &r.version, &stored, &size); err != nil {
			return err
		}
		if mark, ok := kept[name]; ok {
			key := feedWorkerKey(sealed, f.Worker.Version)
			if mark == "" || stored != mark {
				return ErrSubscriptionChanged
			}
			keys[key] = true // "" is no stored key, so replaceWorkerKeys refuses it
			found++
			newBytes += size
			continue
		}
		r.sealed = sealed != nil
		current[name] = r
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if found != len(kept) {
		return ErrSubscriptionChanged
	}
	if f != nil {
		if newBytes > MaxSealedSubscription {
			return ErrSubscriptionTooLarge
		}
		if err := c.replaceWorkerKeys(ctx, tx, calendarID, keys, f, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, c.q(`UPDATE calendar_subscriptions SET feed_mark = ? WHERE calendar_id = ?`), f.Mark, calendarID); err != nil {
			return err
		}
	}
	lim, guard, err := c.orgLimits(ctx, tx, calendarID, lim)
	if err != nil {
		return err
	}

	if lim.MaxObjects > 0 || lim.MaxBytes > 0 {
		// The owner's other calendars plus the new content; this calendar's current objects do not count.
		n, used, err := c.ownerUsage(ctx, tx, "user", ownerID, calendarID, "")
		if err != nil {
			return err
		}
		if have := len(objs) + len(kept); lim.MaxObjects > 0 && n+have > lim.MaxObjects {
			return countQuota(QuotaUserCap, "objects", lim.MaxObjects, n, have)
		}
		if lim.MaxBytes > 0 && used+newBytes > lim.MaxBytes {
			return byteQuota(QuotaUserCap, lim.MaxBytes, used, newBytes)
		}
	}
	if lim.MaxTotalBytes > 0 {
		var used int64
		err := tx.QueryRowContext(ctx, c.q(`SELECT bytes - COALESCE((SELECT SUM(`+objBytes+`) FROM calendar_objects WHERE calendar_id = ?), 0)
+ `+pendingOutboxBytes+` + `+cancellationReserveBytes+` FROM calendar_usage WHERE id = 1`), calendarID).Scan(&used)
		if err != nil {
			return err
		}
		growth, err := c.cancellationGrowth(ctx, tx, calendarID, "", nil)
		if err != nil {
			return err
		}
		if used+newBytes+sumGrowth(growth) > lim.MaxTotalBytes {
			reason := QuotaInstanceCap
			if used+newBytes <= lim.MaxTotalBytes {
				reason = QuotaCancellationReservation
			}
			return byteQuota(reason, lim.MaxTotalBytes, used+sumGrowth(growth), newBytes)
		}
	}

	for _, o := range objs {
		if len(o.Name) > sealedexport.MaxObjectNameBytes || len(o.UID) > sealedexport.MaxObjectUIDBytes {
			return ErrObjectTooLarge
		}
		o.ETag = objectETag(o.Data, o.Sealed)
	}

	for _, o := range objs {
		cur, exists := current[o.Name]
		delete(current, o.Name)
		if !hosted && f == nil && len(o.Sealed) == 0 && exists && cur.etag == o.ETag && !cur.sealed {
			continue
		}
		if _, err := c.bump(ctx, tx, calendarID, o.Name, false); err != nil {
			return err
		}
		var w sealedWrite
		if hosted || f != nil || len(o.Sealed) > 0 {
			w, err = c.sealV2ForWrite(ctx, tx, o)
			if err != nil {
				return err
			}
			o.ETag = objectETag(w.data, w.sealed)
		} else {
			w = sealedWrite{data: o.Data, version: cur.version}
		}
		mark := ""
		if f != nil {
			mark = f.Marks[o.Name]
		}
		_, err := tx.ExecContext(ctx, c.q(`INSERT INTO calendar_objects (`+objectCols+`, sealed, parts_version, plain_size, content_sizes, alarm_bytes, feed_mark, org_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, `+calendarOrg+`)
ON CONFLICT (calendar_id, name) DO UPDATE SET component = excluded.component, uid = excluded.uid, etag = excluded.etag, data = excluded.data,
first_start = excluded.first_start, last_end = excluded.last_end, modified_at = excluded.modified_at,
sealed = excluded.sealed, parts_version = excluded.parts_version, plain_size = excluded.plain_size, content_sizes = excluded.content_sizes, alarm_bytes = excluded.alarm_bytes,
feed_mark = excluded.feed_mark`),
			o.CalendarID, o.Name, o.Component, o.UID, o.ETag, w.data, o.FirstStart, o.LastEnd, o.ModifiedAt, "", "", "",
			w.sealed, w.version, w.plainSize, w.sizesJSON(), 0, mark, o.CalendarID)
		if err != nil {
			return err
		}
	}
	for name := range current {
		if _, err := c.bump(ctx, tx, calendarID, name, true); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, c.q(`DELETE FROM calendar_objects WHERE calendar_id = ? AND name = ?`), calendarID, name); err != nil {
			return err
		}
	}
	if link != nil {
		if _, err := tx.ExecContext(ctx, c.q(`UPDATE calendar_subscriptions SET url_sealed = ?, url_host = ? WHERE calendar_id = ?`), link.URLSealed, link.URLHost, calendarID); err != nil {
			return err
		}
		if err := c.recordOutcome(ctx, tx, link, claim); err != nil {
			return err
		}
	}
	if err := guard.check(ctx, c, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// replaceWorkerKeys leaves calendarID the worker keys in kept, and f's if an entry is under it.
func (c *calendarStore) replaceWorkerKeys(ctx context.Context, tx *sql.Tx, calendarID string, kept map[string]bool, f *SealedFeed, now time.Time) error {
	rows, err := tx.QueryContext(ctx, c.q(`SELECT id FROM worker_keys WHERE calendar_id = ?`), calendarID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var gone []string
	there := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if kept[id] {
			there++
		} else {
			gone = append(gone, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if there != len(kept) {
		return ErrSubscriptionChanged // an entry nobody could open
	}
	if there == 0 {
		if _, err := tx.ExecContext(ctx, c.q(`DELETE FROM worker_keys WHERE calendar_id = ?`), calendarID); err != nil {
			return err
		}
		gone = nil
	}
	for _, id := range gone {
		if _, err := tx.ExecContext(ctx, c.q(`DELETE FROM worker_keys WHERE calendar_id = ? AND id = ?`), calendarID, id); err != nil {
			return err
		}
	}
	if len(f.Objects) == 0 {
		return nil
	}
	_, err = tx.ExecContext(ctx, c.q(`INSERT INTO worker_keys (id, calendar_id, wrapped, created_at, key_version) VALUES (?, ?, ?, ?, ?)`),
		f.Worker.ID, calendarID, f.Worker.Wrapped, now, int64(f.Worker.Version))
	return err
}

func (c *calendarStore) AttachSubscription(ctx context.Context, org OrgID, ownerID, calendarID string, sub *Subscription, maxSubscriptions int) error {
	tx, err := c.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.lockOwner(ctx, tx, "user", ownerID); err != nil {
		return err
	}
	if err := c.ownedBy(ctx, tx, ownerID, calendarID); err != nil {
		return err
	}
	// The caller's own personal calendar, client-created (sealed name, a key), empty, unsubscribed.
	var ok bool
	err = tx.QueryRowContext(ctx, c.q(`SELECT COUNT(*) = 1 FROM calendars c WHERE c.id = ? AND c.org_id = ? AND c.owner_kind = 'user' AND c.owner_id = ?
AND c.sealed_metadata IS NOT NULL AND EXISTS (SELECT 1 FROM calendar_keys k WHERE k.calendar_id = c.id)
AND NOT EXISTS (SELECT 1 FROM calendar_subscriptions s WHERE s.calendar_id = c.id)
AND NOT EXISTS (SELECT 1 FROM calendar_objects o WHERE o.calendar_id = c.id)`), calendarID, org, ownerID).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	if maxSubscriptions > 0 {
		var n int
		if err := tx.QueryRowContext(ctx, c.q(`SELECT COUNT(*) FROM calendar_subscriptions s JOIN calendars c ON c.id = s.calendar_id
WHERE c.owner_kind = 'user' AND c.owner_id = ?`), ownerID).Scan(&n); err != nil {
			return err
		}
		if n >= maxSubscriptions {
			return ErrQuotaExceeded
		}
	}
	sub.CalendarID, sub.OwnerID = calendarID, ownerID
	if err := tx.QueryRowContext(ctx, c.q(`INSERT INTO calendar_subscriptions
(calendar_id, url_sealed, url_host, etag, last_modified, refreshed_at, checked_at, next_check_at, failures, error, claimed_until)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING `+c.claimText()), sub.CalendarID, sub.URLSealed, sub.URLHost, sub.ETag, sub.LastModified,
		utcPtr(sub.RefreshedAt), utcPtr(sub.CheckedAt), sub.NextCheckAt.UTC(), sub.Failures, sub.Error, utcPtr(sub.ClaimedUntil)).Scan(&sub.Claim); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *calendarStore) DetachSubscription(ctx context.Context, ownerID, calendarID string, claim Claim) error {
	tx, err := c.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.ownedBy(ctx, tx, ownerID, calendarID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.q(`DELETE FROM calendar_subscriptions WHERE calendar_id = ? AND `+c.claimIs()), calendarID, claim); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *calendarStore) SubscriptionSealTarget(ctx context.Context, calendarID string) (OrgID, uint64, []byte, error) {
	var org OrgID
	var version int64
	var pub []byte
	err := c.store.db.QueryRowContext(ctx, c.q(`SELECT c.org_id, k.version, k.public_key FROM calendars c
JOIN calendar_keys k ON k.calendar_id = c.id WHERE c.id = ? ORDER BY k.version DESC LIMIT 1`), calendarID).Scan(&org, &version, &pub)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil, ErrNotFound
	}
	return org, uint64(version), pub, err
}

func (c *calendarStore) WorkerWraps(ctx context.Context, calendarID string, ids []string) (map[string]WorkerWrap, error) {
	return c.workerWrapsOn(ctx, c.store.db, calendarID, ids)
}

func (c *calendarStore) workerWrapsOn(ctx context.Context, q dbConn, calendarID string, ids []string) (map[string]WorkerWrap, error) {
	out := map[string]WorkerWrap{}
	for _, id := range ids {
		if _, seen := out[id]; seen {
			continue
		}
		var w WorkerWrap
		var v int64
		err := q.QueryRowContext(ctx, c.q(`SELECT id, key_version, wrapped FROM worker_keys WHERE calendar_id = ? AND id = ?`), calendarID, id).Scan(&w.ID, &v, &w.Wrapped)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		w.Version = uint64(v)
		out[id] = w
	}
	return out, nil
}
