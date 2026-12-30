package store

import (
	"context"
	"database/sql"
	"errors"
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
	if _, err := tx.ExecContext(ctx, c.q(`INSERT INTO calendar_subscriptions
(calendar_id, url_sealed, url_host, etag, last_modified, refreshed_at, checked_at, next_check_at, failures, error)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`), sub.CalendarID, sub.URLSealed, sub.URLHost, sub.ETag, sub.LastModified,
		utcPtr(sub.RefreshedAt), utcPtr(sub.CheckedAt), sub.NextCheckAt.UTC(), sub.Failures, sub.Error); err != nil {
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
s.refreshed_at, s.checked_at, s.next_check_at, s.failures, s.error, s.feed_mark
FROM calendar_subscriptions s JOIN calendars c ON c.id = s.calendar_id `

func scanSubscription(row interface{ Scan(...any) error }) (*Subscription, error) {
	var s Subscription
	var refreshed, checked sql.NullTime
	err := row.Scan(&s.CalendarID, &s.OwnerID, &s.URLSealed, &s.URLHost, &s.ETag, &s.LastModified,
		&refreshed, &checked, &s.NextCheckAt, &s.Failures, &s.Error, &s.FeedMark)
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
	order := `s.next_check_at`
	if len(c.store.cells) > 0 {
		order = `ROW_NUMBER() OVER (PARTITION BY c.org_id ORDER BY s.next_check_at, s.calendar_id), s.next_check_at, s.calendar_id`
	}
	rows, err := c.store.db.QueryContext(ctx, c.q(subscriptionSelect+`WHERE s.next_check_at <= ? AND `+c.store.ownerServed()+` ORDER BY `+order+` LIMIT ?`), now.UTC(), limit)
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

// updateSubscription runs an update of calendarID's subscription while ownerID owns it and is served.
func (c *calendarStore) updateSubscription(ctx context.Context, ownerID, calendarID, query string, args ...any) error {
	tx, err := c.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.holdOwner(ctx, tx, ownerID, calendarID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, c.q(query), args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

func (c *calendarStore) SetSubscriptionSource(ctx context.Context, ownerID, calendarID, urlSealed, urlHost string) error {
	return c.updateSubscription(ctx, ownerID, calendarID, `UPDATE calendar_subscriptions SET url_sealed = ?, url_host = ?,
etag = '', last_modified = '', failures = 0, error = '' WHERE calendar_id = ?`, urlSealed, urlHost, calendarID)
}

func (c *calendarStore) ClaimSubscriptionCheck(ctx context.Context, calendarID string, now, notAfter time.Time) (bool, error) {
	res, err := c.store.db.ExecContext(ctx, c.q(`UPDATE calendar_subscriptions SET checked_at = ?
WHERE calendar_id = ? AND (checked_at IS NULL OR checked_at <= ?)`), now.UTC(), calendarID, notAfter.UTC())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (c *calendarStore) RecordSubscriptionCheck(ctx context.Context, s *Subscription) error {
	return c.updateSubscription(ctx, s.OwnerID, s.CalendarID, `UPDATE calendar_subscriptions SET etag = ?, last_modified = ?,
refreshed_at = ?, checked_at = ?, next_check_at = ?, failures = ?, error = ? WHERE calendar_id = ?`,
		s.ETag, s.LastModified, utcPtr(s.RefreshedAt), utcPtr(s.CheckedAt), s.NextCheckAt.UTC(), s.Failures, s.Error, s.CalendarID)
}

// MaxSealedSubscription bounds one subscribed calendar on a hosted server, counted as the org's
// storage grant charges it (migrations.ObjectBytes: skeleton plus sealed parts). A refresh is one
// write, so it must fit the room an org gets at a renewal (baseStorageDemand, 64 MiB) and leave some
// of it for the org's other writes until the next try: a larger one could be refused as "full" for good.
const MaxSealedSubscription = 48 << 20

func (c *calendarStore) ReplaceSubscriptionObjects(ctx context.Context, ownerID, calendarID string, objs []*CalendarObject, lim OwnerLimits, feedKey []byte) error {
	return c.replaceSubscription(ctx, ownerID, calendarID, objs, lim, nil, "")
}

func (c *calendarStore) ReplaceSealedSubscription(ctx context.Context, ownerID, calendarID string, objs []*CalendarObject, lim OwnerLimits, worker WorkerWrap, mark string) error {
	return c.replaceSubscription(ctx, ownerID, calendarID, objs, lim, &worker, mark)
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

// underWorker reports whether every part of objs is a base under worker (a hosted refresh).
func underWorker(objs []*CalendarObject, worker *WorkerWrap) bool {
	for _, o := range objs {
		parts, err := contentkey.DecodePartsV2(o.Sealed)
		if err != nil {
			return false
		}
		for _, p := range parts {
			if p.Ref != contentkey.RefWorker || p.WorkerKey != worker.ID || p.KeyVersion != worker.Version || p.Provenance != "feed" {
				return false
			}
		}
	}
	return true
}

func (c *calendarStore) replaceSubscription(ctx context.Context, ownerID, calendarID string, objs []*CalendarObject, lim OwnerLimits, worker *WorkerWrap, mark string) error {
	now := time.Now().UTC()
	hosted := c.store.requireSealed.Load()
	var newBytes int64
	if worker != nil && (len(worker.Wrapped) == 0 || !underWorker(objs, worker)) {
		return ErrInvalidParts
	}
	for _, o := range objs {
		o.CalendarID, o.ModifiedAt = calendarID, now
		if hosted || worker != nil || len(o.Sealed) > 0 {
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
	if worker != nil && newBytes > MaxSealedSubscription {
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
	if c.store.driver == "postgres" {
		// Whoever deletes the calendar takes its row first, then its keys: a refresh does too.
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM calendars WHERE id = $1 FOR UPDATE`, calendarID); err != nil {
			return err
		}
	}
	var subscribed bool
	if err := tx.QueryRowContext(ctx, c.q(`SELECT EXISTS (SELECT 1 FROM calendar_subscriptions WHERE calendar_id = ?)`), calendarID).Scan(&subscribed); err != nil {
		return err
	}
	if !subscribed {
		return ErrNotFound
	}
	if worker != nil {
		// A rotation since the seal: the caller seals again to the new version (EE9(5)).
		var newest int64
		if err := tx.QueryRowContext(ctx, c.q(`SELECT COALESCE(MAX(version), 0) FROM calendar_keys WHERE calendar_id = ?`), calendarID).Scan(&newest); err != nil {
			return err
		}
		if uint64(newest) != worker.Version {
			return ErrRotateRequired
		}
		if _, err := tx.ExecContext(ctx, c.q(`DELETE FROM worker_keys WHERE calendar_id = ?`), calendarID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, c.q(`INSERT INTO worker_keys (id, calendar_id, wrapped, created_at, key_version) VALUES (?, ?, ?, ?, ?)`),
			worker.ID, calendarID, worker.Wrapped, now, int64(worker.Version)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, c.q(`UPDATE calendar_subscriptions SET feed_mark = ? WHERE calendar_id = ?`), mark, calendarID); err != nil {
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
		if lim.MaxObjects > 0 && n+len(objs) > lim.MaxObjects {
			return countQuota(QuotaUserCap, "objects", lim.MaxObjects, n, len(objs))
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

	type row struct {
		etag    string
		sealed  []byte
		version int64
	}
	current := map[string]row{}
	rows, err := tx.QueryContext(ctx, c.q(`SELECT name, etag, sealed, parts_version FROM calendar_objects WHERE calendar_id = ?`), calendarID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		var r row
		if err := rows.Scan(&name, &r.etag, &r.sealed, &r.version); err != nil {
			rows.Close()
			return err
		}
		current[name] = r
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, o := range objs {
		cur, exists := current[o.Name]
		delete(current, o.Name)
		if !hosted && worker == nil && len(o.Sealed) == 0 && exists && cur.etag == o.ETag && cur.sealed == nil {
			continue
		}
		if _, err := c.bump(ctx, tx, calendarID, o.Name, false); err != nil {
			return err
		}
		var w sealedWrite
		if hosted || worker != nil || len(o.Sealed) > 0 {
			w, err = c.sealV2ForWrite(ctx, tx, o)
			if err != nil {
				return err
			}
			o.ETag = objectETag(w.data, w.sealed)
		} else {
			w = sealedWrite{data: o.Data, version: cur.version}
		}
		_, err := tx.ExecContext(ctx, c.q(`INSERT INTO calendar_objects (`+objectCols+`, sealed, parts_version, plain_size, content_sizes, alarm_bytes, org_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, `+calendarOrg+`)
ON CONFLICT (calendar_id, name) DO UPDATE SET component = excluded.component, uid = excluded.uid, etag = excluded.etag, data = excluded.data,
first_start = excluded.first_start, last_end = excluded.last_end, modified_at = excluded.modified_at,
sealed = excluded.sealed, parts_version = excluded.parts_version, plain_size = excluded.plain_size, content_sizes = excluded.content_sizes, alarm_bytes = excluded.alarm_bytes`),
			o.CalendarID, o.Name, o.Component, o.UID, o.ETag, w.data, o.FirstStart, o.LastEnd, o.ModifiedAt, "", "", "",
			w.sealed, w.version, w.plainSize, w.sizesJSON(), 0, o.CalendarID)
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
	if err := guard.check(ctx, c, tx); err != nil {
		return err
	}
	return tx.Commit()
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
	if _, err := tx.ExecContext(ctx, c.q(`INSERT INTO calendar_subscriptions
(calendar_id, url_sealed, url_host, etag, last_modified, refreshed_at, checked_at, next_check_at, failures, error)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`), sub.CalendarID, sub.URLSealed, sub.URLHost, sub.ETag, sub.LastModified,
		utcPtr(sub.RefreshedAt), utcPtr(sub.CheckedAt), sub.NextCheckAt.UTC(), sub.Failures, sub.Error); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *calendarStore) DetachSubscription(ctx context.Context, ownerID, calendarID string) error {
	tx, err := c.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.ownedBy(ctx, tx, ownerID, calendarID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.q(`DELETE FROM calendar_subscriptions WHERE calendar_id = ?`), calendarID); err != nil {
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
