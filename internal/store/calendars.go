package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/sealedexport"
	"github.com/Busnes-app/kycalendar/internal/store/migrations"
)

var (
	objBytes = migrations.ObjectBytes("calendar_objects")
	oBytes   = migrations.ObjectBytes("o")
)

// objectETag is the SHA-256 of data, then sealed for a sealed row.
func objectETag(data, sealed []byte) string {
	h := sha256.New()
	h.Write(data)
	if sealed != nil {
		h.Write([]byte{0})
		h.Write(sealed)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// sealedWrite holds the columns written to calendar_objects for a format v2 or plaintext write.
type sealedWrite struct {
	data      []byte
	sealed    []byte
	version   int64
	plainSize sql.NullInt64
	rawSizes  string
}

func (w sealedWrite) counted() int64 {
	if w.plainSize.Valid {
		return w.plainSize.Int64
	}
	return int64(len(w.data))
}

func (w sealedWrite) sizesJSON() string {
	if w.rawSizes != "" {
		return w.rawSizes
	}
	return "{}"
}

type calendarStore struct{ store *SQLStore }

func (c *calendarStore) q(query string) string { return c.store.rebind(query) }

func isUniqueViolation(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique") || strings.Contains(msg, "duplicate key")
}

// lockOwner serializes quota-checked writes per owner for the rest of tx. A transaction-scoped
// advisory lock also covers an owner with no calendar rows yet, which row locks cannot. SQLite
// needs nothing: its single connection already serializes transactions.
func (c *calendarStore) lockOwner(ctx context.Context, tx *sql.Tx, ownerKind, ownerID string) error {
	return c.store.lockKey(ctx, tx, "calendar-owner:"+ownerKind+":"+ownerID)
}

// ownerOrg is the org a new calendar joins: its user's, else the default org, which a
// multi-tenant install lacks (a group calendar there comes from a suite group).
func (c *calendarStore) ownerOrg(ctx context.Context, tx *sql.Tx, cal *Calendar) (OrgID, error) {
	org := DefaultOrg
	if cal.OwnerKind != "user" {
		return org, nil
	}
	err := tx.QueryRowContext(ctx, c.q(`SELECT org_id FROM users WHERE id = ?`), cal.OwnerID).Scan(&org)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultOrg, nil
	}
	return org, err
}

// userOrg and calendarOrg are a new row's org_id, from its sender's or its calendar's row.
const (
	userOrg     = `(SELECT org_id FROM users WHERE id = ?)`
	calendarOrg = `(SELECT org_id FROM calendars WHERE id = ?)`
)

func (c *calendarStore) CreateCalendar(ctx context.Context, cal *Calendar, maxPerOwner int) error {
	cal.CreatedAt = time.Now().UTC()
	tx, err := c.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if maxPerOwner > 0 {
		if err := c.lockOwner(ctx, tx, cal.OwnerKind, cal.OwnerID); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, c.q(`SELECT COUNT(*) FROM calendars WHERE owner_kind = ? AND owner_id = ?`), cal.OwnerKind, cal.OwnerID).Scan(&n); err != nil {
			return err
		}
		if n >= maxPerOwner {
			return countQuota(QuotaCalendarCap, "calendars", maxPerOwner, n, 1)
		}
	}
	if len(cal.Components) == 0 {
		cal.Components = []string{"VEVENT"} // the column default
	}
	org, err := c.ownerOrg(ctx, tx, cal)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, c.q(`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, color, description, components, created_at, org_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`), cal.ID, cal.OwnerKind, cal.OwnerID, cal.Slug, cal.Name, cal.Color, cal.Description, strings.Join(cal.Components, ","), cal.CreatedAt, org)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrAlreadyExists
		}
		return err
	}
	return tx.Commit()
}

const calendarCols = `id, owner_kind, owner_id, slug, name, color, description, components, seq, created_at, org_id, sealed_metadata, rotate_required,
(SELECT COUNT(*) FROM calendar_subscriptions s WHERE s.calendar_id = calendars.id),
(SELECT COUNT(*) FROM suite_group_calendars a WHERE a.calendar_id = calendars.id AND a.archived)`

func scanCalendar(row interface{ Scan(...any) error }) (*Calendar, error) {
	var cal Calendar
	var subscribed, archived int
	var comps string
	err := row.Scan(&cal.ID, &cal.OwnerKind, &cal.OwnerID, &cal.Slug, &cal.Name, &cal.Color, &cal.Description, &comps, &cal.Seq, &cal.CreatedAt, &cal.OrgID, &cal.SealedMetadata, &cal.RotateRequired, &subscribed, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	cal.Subscribed = subscribed > 0
	cal.Archived = archived > 0
	cal.Components = strings.Split(comps, ",")
	return &cal, err
}

// refuseReadOnly is ErrReadOnly when calendarID mirrors an ICS link or is an archived suite
// group's calendar. Every event write checks it inside its transaction, so no path (web, CalDAV,
// scheduling, agent) can edit either.
func (c *calendarStore) refuseReadOnly(ctx context.Context, tx *sql.Tx, calendarID string) error {
	var n int
	if err := tx.QueryRowContext(ctx, c.q(`SELECT (SELECT COUNT(*) FROM calendar_subscriptions WHERE calendar_id = ?)
+ (SELECT COUNT(*) FROM suite_group_calendars WHERE calendar_id = ? AND archived)`), calendarID, calendarID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrReadOnly
	}
	return nil
}

func (c *calendarStore) GetCalendarBySlug(ctx context.Context, ownerKind, ownerID, slug string) (*Calendar, error) {
	return scanCalendar(c.store.db.QueryRowContext(ctx, c.q(`SELECT `+calendarCols+` FROM calendars
WHERE owner_kind = ? AND owner_id = ? AND slug = ?`), ownerKind, ownerID, slug))
}

func (c *calendarStore) queryCalendars(ctx context.Context, query string, args ...any) ([]*Calendar, error) {
	return c.queryCalendarsOn(ctx, c.store.db, query, args...)
}

func (c *calendarStore) queryCalendarsOn(ctx context.Context, q dbConn, query string, args ...any) ([]*Calendar, error) {
	rows, err := q.QueryContext(ctx, c.q(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Calendar
	for rows.Next() {
		cal, err := scanCalendar(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, cal)
	}
	return out, rows.Err()
}

func (c *calendarStore) ListCalendarsByOwner(ctx context.Context, ownerKind, ownerID string) ([]*Calendar, error) {
	return c.queryCalendars(ctx, `SELECT `+calendarCols+` FROM calendars WHERE owner_kind = ? AND owner_id = ? ORDER BY created_at, id`, ownerKind, ownerID)
}

func (c *calendarStore) ListCalendarsByKind(ctx context.Context, ownerKind string) ([]*Calendar, error) {
	return c.queryCalendars(ctx, `SELECT `+calendarCols+` FROM calendars WHERE owner_kind = ? ORDER BY name, id`, ownerKind)
}

func (c *calendarStore) GetCalendarByID(ctx context.Context, id string) (*Calendar, error) {
	return scanCalendar(c.store.db.QueryRowContext(ctx, c.q(`SELECT `+calendarCols+` FROM calendars WHERE id = ?`), id))
}

func (c *calendarStore) DeleteCalendar(ctx context.Context, id string) error {
	tx, err := c.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.touchPresence(ctx, tx, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, c.q(`DELETE FROM calendars WHERE id = ?`), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if err := c.closeMeetings(ctx, tx, `calendar_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

const grantSelect = `SELECT g.calendar_id, g.group_id, gr.display_name, g.role FROM calendar_grants g JOIN groups gr ON gr.id = g.group_id `

func (c *calendarStore) queryGrants(ctx context.Context, rest string, args ...any) ([]CalendarGrant, error) {
	rows, err := c.store.db.QueryContext(ctx, c.q(grantSelect+rest), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CalendarGrant
	for rows.Next() {
		var g CalendarGrant
		if err := rows.Scan(&g.CalendarID, &g.GroupID, &g.GroupName, &g.Role); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (c *calendarStore) ListGrants(ctx context.Context, calendarID string) ([]CalendarGrant, error) {
	return c.queryGrants(ctx, `WHERE g.calendar_id = ? ORDER BY gr.display_name, g.group_id`, calendarID)
}

func (c *calendarStore) UserGrants(ctx context.Context, userID string) ([]CalendarGrant, error) {
	return c.queryGrants(ctx, `JOIN group_members m ON m.group_id = g.group_id WHERE m.user_id = ? ORDER BY g.calendar_id, g.group_id`, userID)
}

func (c *calendarStore) DeleteGrant(ctx context.Context, calendarID, groupID string) error {
	tx, err := c.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, c.q(`DELETE FROM calendar_grants WHERE calendar_id = ? AND group_id = ?`), calendarID, groupID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if err := c.store.e2ee.markCalendarGroupRevokedTx(ctx, tx, calendarID, groupID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (c *calendarStore) UpdateCalendar(ctx context.Context, id string, name, description, color *string) error {
	res, err := c.store.db.ExecContext(ctx, c.q(`UPDATE calendars SET
name = COALESCE(?, name), description = COALESCE(?, description), color = COALESCE(?, color) WHERE id = ?`),
		name, description, color, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

const objectCols = `calendar_id, name, component, uid, etag, data, first_start, last_end, modified_at, invitation_sender, invitation_attendee, invitation_recipient`

// readCols are objectCols and the sealed parts, for reads that merge (content.go).
const readCols = objectCols + `, sealed, parts_version`

func scanObject(row interface{ Scan(...any) error }) (*CalendarObject, error) {
	var o CalendarObject
	var last sql.NullInt64
	err := row.Scan(&o.CalendarID, &o.Name, &o.Component, &o.UID, &o.ETag, &o.Data, &o.FirstStart, &last, &o.ModifiedAt, &o.InvitationSender, &o.InvitationAttendee, &o.InvitationRecipient, &o.Sealed, &o.PartsVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if last.Valid {
		o.LastEnd = &last.Int64
	}
	return &o, err
}

func (c *calendarStore) queryObjects(ctx context.Context, query string, args ...any) ([]*CalendarObject, error) {
	return c.queryObjectsOn(ctx, c.store.db, query, args...)
}

func (c *calendarStore) queryObjectsOn(ctx context.Context, q dbConn, query string, args ...any) ([]*CalendarObject, error) {
	rows, err := q.QueryContext(ctx, c.q(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*CalendarObject
	for rows.Next() {
		o, err := scanObject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *calendarStore) getObject(ctx context.Context, where string, args ...any) (*CalendarObject, error) {
	return scanObject(c.store.db.QueryRowContext(ctx, c.q(`SELECT `+readCols+` FROM calendar_objects WHERE `+where), args...))
}

func (c *calendarStore) GetObject(ctx context.Context, calendarID, name string) (*CalendarObject, error) {
	return c.getObject(ctx, `calendar_id = ? AND name = ?`, calendarID, name)
}

func (c *calendarStore) GetObjectByUID(ctx context.Context, calendarID, uid string) (*CalendarObject, error) {
	return c.getObject(ctx, `calendar_id = ? AND uid = ?`, calendarID, uid)
}

func (c *calendarStore) HeldSkeletons(ctx context.Context, calendarIDs, uids []string) ([]*CalendarObject, error) {
	var out []*CalendarObject
	in := func(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }
	for len(uids) > 0 && len(calendarIDs) > 0 {
		chunk := uids[:min(len(uids), 500)]
		uids = uids[len(chunk):]
		args := make([]any, 0, len(calendarIDs)+len(chunk))
		for _, id := range calendarIDs {
			args = append(args, id)
		}
		for _, u := range chunk {
			args = append(args, u)
		}
		rows, err := c.store.db.QueryContext(ctx, c.q(`SELECT uid, data FROM calendar_objects WHERE component = 'VEVENT' AND calendar_id IN (`+
			in(len(calendarIDs))+`) AND uid IN (`+in(len(chunk))+`)`), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var o CalendarObject
			if err := rows.Scan(&o.UID, &o.Data); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, &o)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (c *calendarStore) ListObjects(ctx context.Context, calendarID string) ([]*CalendarObject, error) {
	return c.queryObjects(ctx, `SELECT `+readCols+` FROM calendar_objects WHERE calendar_id = ? ORDER BY name`, calendarID)
}

// ListObjectsInRange is a superset of the component's objects overlapping [start, end): last_end
// equal to start keeps a zero-length event at start (RFC 4791 §9.9); callers apply the exact overlap.
func (c *calendarStore) ListObjectsInRange(ctx context.Context, calendarID, component string, start, end int64) ([]*CalendarObject, error) {
	return c.queryObjects(ctx, `SELECT `+readCols+` FROM calendar_objects
WHERE calendar_id = ? AND component = ? AND first_start < ? AND (last_end IS NULL OR last_end >= ?) ORDER BY name`, calendarID, component, end, start)
}

// bump advances the calendar sequence and logs one change, inside tx.
func (c *calendarStore) bump(ctx context.Context, tx *sql.Tx, calendarID, name string, deleted bool) error {
	var seq int64
	if err := tx.QueryRowContext(ctx, c.q(`UPDATE calendars SET seq = seq + 1 WHERE id = ? RETURNING seq`), calendarID).Scan(&seq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	flag := 0
	if deleted {
		flag = 1
	}
	_, err := tx.ExecContext(ctx, c.q(`INSERT INTO calendar_changes (calendar_id, seq, name, deleted, changed_at) VALUES (?, ?, ?, ?, ?)`),
		calendarID, seq, name, flag, time.Now().UTC())
	return err
}

func (c *calendarStore) currentETag(ctx context.Context, tx *sql.Tx, calendarID, name string) (string, bool, error) {
	var etag string
	err := tx.QueryRowContext(ctx, c.q(`SELECT etag FROM calendar_objects WHERE calendar_id = ? AND name = ?`), calendarID, name).Scan(&etag)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return etag, err == nil, err
}

func (c *calendarStore) PutObject(ctx context.Context, o *CalendarObject, ifMatch string, ifNoneMatch bool, lim OwnerLimits) (bool, error) {
	return c.PutObjectPlanned(ctx, o, ifMatch, ifNoneMatch, lim, nil)
}

func (c *calendarStore) PutObjectPlanned(ctx context.Context, o *CalendarObject, ifMatch string, ifNoneMatch bool, lim OwnerLimits, plan Planner) (bool, error) {
	uid := o.UID
	return retryDeadlock(func() (bool, error) {
		o.UID = uid // an attempt may fill it from the row it read
		return c.putObjectPlanned(ctx, o, ifMatch, ifNoneMatch, lim, plan, nil, false)
	})
}

// beforeObjectWrite, when set by a test, runs in an object write between its reads and its write.
var beforeObjectWrite func()

func (c *calendarStore) putObjectPlanned(ctx context.Context, o *CalendarObject, ifMatch string, ifNoneMatch bool, lim OwnerLimits, plan Planner, tx *sql.Tx, forceV2 bool) (bool, error) {
	if len(o.Name) > sealedexport.MaxObjectNameBytes || len(o.UID) > sealedexport.MaxObjectUIDBytes {
		return false, ErrObjectTooLarge
	}
	o.ModifiedAt = time.Now().UTC()

	ownTx := tx == nil
	if ownTx {
		var err error
		tx, err = c.store.beginTx(ctx)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
	}

	// The org's write lock first, so sponsorship transfers and every quota check see one
	// committed state of the org (and of the install, under its byte cap).
	if err := c.store.lockCalendarOrg(ctx, tx, lim.MaxTotalBytes > 0, o.CalendarID); err != nil {
		return false, err
	}
	installLimits := lim
	lim, guard, err := c.orgLimits(ctx, tx, o.CalendarID, lim)
	if err != nil {
		return false, err
	}
	limited := lim.MaxObjects > 0 || lim.MaxBytes > 0
	var ownerKind, ownerID string
	if limited {
		err := tx.QueryRowContext(ctx, c.q(`SELECT owner_kind, owner_id FROM calendars WHERE id = ?`), o.CalendarID).Scan(&ownerKind, &ownerID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrNotFound
		} else if err != nil {
			return false, err
		}
		// Owner lock before the calendar row lock in bump: one order for every quota-checked writer.
		if err := c.lockOwner(ctx, tx, ownerKind, ownerID); err != nil {
			return false, err
		}
	}

	// bump first: its row lock serializes writers per calendar, so the checks below are race-free.
	if err := c.bump(ctx, tx, o.CalendarID, o.Name, false); err != nil {
		return false, err
	}
	if err := c.refuseReadOnly(ctx, tx, o.CalendarID); err != nil {
		return false, err
	}
	etag, exists, err := c.currentETag(ctx, tx, o.CalendarID, o.Name)
	if err != nil {
		return false, err
	}
	if (ifNoneMatch && exists) || (ifMatch != "" && (!exists || (ifMatch != "*" && etag != ifMatch))) {
		return false, ErrPreconditionFailed
	}
	rows, err := c.runPlan(ctx, tx, o, exists, plan)
	if err != nil {
		return false, err
	}
	book, err := c.settleResources(ctx, tx, o, rows)
	if err != nil {
		return false, err
	}
	existingSealed := false
	if exists && !(forceV2 || c.store.requireSealed.Load() || o.SkeletonOnly || len(o.Sealed) > 0) {
		var prevSealed []byte
		err := tx.QueryRowContext(ctx, c.q(`SELECT sealed FROM calendar_objects WHERE calendar_id = ? AND name = ?`),
			o.CalendarID, o.Name).Scan(&prevSealed)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		existingSealed = len(prevSealed) > 0
	}
	var stored sealedWrite
	if forceV2 || c.store.requireSealed.Load() || o.SkeletonOnly || len(o.Sealed) > 0 || existingSealed {
		stored, err = c.sealV2ForWrite(ctx, tx, o)
	} else {
		stored = sealedWrite{data: o.Data}
	}
	if err != nil {
		return false, err
	}
	var other string
	err = tx.QueryRowContext(ctx, c.q(`SELECT name FROM calendar_objects WHERE calendar_id = ? AND uid = ? AND name <> ?`),
		o.CalendarID, o.UID, o.Name).Scan(&other)
	if err == nil {
		return false, ErrUIDConflict
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err := c.invitationCharge(ctx, tx, o, exists); err != nil {
		return false, err
	}
	reserve, err := c.cancellationReserve(ctx, tx, o, rows)
	if err != nil {
		return false, err
	}
	// Every user this write charges, from here to the queue, under their org's lock: an
	// invitation copy is charged to a sender who may sit in another org.
	charged := []string{o.InvitationSender, o.InvitationRecipient}
	if ownerKind == "user" {
		charged = append(charged, ownerID)
	}
	if reserve != nil {
		charged = append(charged, reserve.sender)
	}
	for _, m := range rows {
		charged = append(charged, m.SenderID)
	}
	if err := c.store.lockUserOrgs(ctx, tx, charged...); err != nil {
		return false, err
	}
	kind, id := ownerKind, ownerID
	if o.InvitationRecipient != "" {
		kind, id = "user", o.InvitationRecipient
	}
	if o.InvitationSender != "" {
		kind, id = "user", o.InvitationSender
	}
	var reserved int64
	if reserve != nil {
		reserved = reserve.bytes
	}
	var senders []string
	ownerMaxBytes := lim.MaxBytes
	if kind == "user" {
		senders = append(senders, id)
		ownerMaxBytes, err = c.senderByteLimit(ctx, tx, id, installLimits.MaxBytes)
		if err != nil {
			return false, err
		}
	}
	if reserve != nil {
		senders = append(senders, reserve.sender)
	}
	if reserve != nil && (kind != "user" || id != reserve.sender) {
		maxBytes, err := c.senderByteLimit(ctx, tx, reserve.sender, installLimits.MaxBytes)
		if err != nil {
			return false, err
		}
		if maxBytes > 0 {
			_, used, err := c.ownerUsage(ctx, tx, "user", reserve.sender, o.CalendarID, o.Name)
			if err != nil {
				return false, err
			}
			if used+reserved > maxBytes {
				return false, byteQuota(QuotaCancellationReservation, maxBytes, used, reserved)
			}
		}
	}

	// Owner and total quota errors return directly here (the removed refuse/quota loop was only
	// the legacy KCP1 worker-patch fallback; multi-tenant storage-pool refresh is handled by
	// storage_pool.go/org_quotas.go and RetryStorageRefresh).
	if limited {
		var ownerReserve int64
		if reserve != nil && kind == "user" && id == reserve.sender {
			ownerReserve = reserved
		}
		n, used, err := c.ownerUsage(ctx, tx, kind, id, o.CalendarID, o.Name)
		if err != nil {
			return false, err
		}
		if lim.MaxObjects > 0 && n+1 > lim.MaxObjects {
			return false, countQuota(QuotaUserCap, "objects", lim.MaxObjects, n, 1)
		} else if ownerMaxBytes > 0 && used+stored.counted()+ownerReserve > ownerMaxBytes {
			reason := QuotaUserCap
			if used+stored.counted() <= ownerMaxBytes {
				reason = QuotaCancellationReservation
			}
			return false, byteQuota(reason, ownerMaxBytes, used, stored.counted()+ownerReserve)
		}
	}

	if lim.MaxTotalBytes > 0 {
		// calendar_usage is kept by triggers in each writing transaction (migration 12). Pending
		// outbox bodies share the cap: they sit in the same database and the same capsule.
		var used int64
		err := tx.QueryRowContext(ctx, c.q(`SELECT bytes - COALESCE((SELECT `+objBytes+` FROM calendar_objects WHERE calendar_id = ? AND name = ?), 0)
+ `+pendingOutboxBytes+` FROM calendar_usage WHERE id = 1`), o.CalendarID, o.Name).Scan(&used)
		if err != nil {
			return false, err
		}

		var othersReserved int64
		if err := tx.QueryRowContext(ctx, c.q(`SELECT COALESCE(SUM(bytes),0) FROM cancellation_reservations WHERE NOT(calendar_id=? AND name=?)`), o.CalendarID, o.Name).Scan(&othersReserved); err != nil {
			return false, err
		}
		growth, err := c.cancellationGrowth(ctx, tx, o.CalendarID, o.Name, nil)
		if err != nil {
			return false, err
		}
		usedWithReservations := used + othersReserved + sumGrowth(growth)
		if usedWithReservations+stored.counted()+reserved > lim.MaxTotalBytes {
			reason := QuotaInstanceCap
			if used+stored.counted() <= lim.MaxTotalBytes {
				reason = QuotaCancellationReservation
			}
			return false, byteQuota(reason, lim.MaxTotalBytes, usedWithReservations, stored.counted()+reserved)
		}
	}
	if beforeObjectWrite != nil {
		beforeObjectWrite()
	}
	o.ETag = objectETag(stored.data, stored.sealed)
	o.PartsVersion = stored.version

	_, err = tx.ExecContext(ctx, c.q(`INSERT INTO calendar_objects (`+objectCols+`, sealed, parts_version, plain_size, content_sizes, alarm_bytes, org_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, `+calendarOrg+`)
ON CONFLICT (calendar_id, name) DO UPDATE SET component = excluded.component, uid = excluded.uid, etag = excluded.etag, data = excluded.data,
first_start = excluded.first_start, last_end = excluded.last_end, modified_at = excluded.modified_at, invitation_sender = excluded.invitation_sender, invitation_attendee = excluded.invitation_attendee, invitation_recipient = excluded.invitation_recipient,
sealed = excluded.sealed, parts_version = excluded.parts_version, plain_size = excluded.plain_size, content_sizes = excluded.content_sizes, alarm_bytes = excluded.alarm_bytes`),
		o.CalendarID, o.Name, o.Component, o.UID, o.ETag, stored.data, o.FirstStart, o.LastEnd, o.ModifiedAt, o.InvitationSender, o.InvitationAttendee, o.InvitationRecipient,
		stored.sealed, stored.version, stored.plainSize, stored.sizesJSON(), 0, o.CalendarID)
	if err != nil {
		if isUniqueViolation(err) {
			return false, ErrUIDConflict
		}
		return false, err
	}
	if book != nil {
		if err := book(); err != nil {
			return false, err
		}
	}
	if err := c.writeCancellationReserve(ctx, tx, o, reserve); err != nil {
		return false, err
	}
	if len(rows) > 0 || (o.Component != "VTODO" && (o.InvitationSender != "" || reserve != nil)) {
		if err := c.queue(ctx, tx, rows, installLimits, senders...); err != nil {
			return false, err
		}
	}
	if err := c.touchMeeting(ctx, tx, o.CalendarID, o.Name, o.WriterID, o.Meeting, false); err != nil {
		return false, err
	}
	if w := o.WorkerKey; w != nil {
		if len(w.Wrapped) == 0 || !partsUnder(o.Sealed, w.ID, w.Version) {
			return false, ErrInvalidParts
		}
		// A server-written part is sealed to the calendar's newest key version: a rotation
		// since it was sealed refuses it, and the next sync seals again.
		var newest int64
		if err := tx.QueryRowContext(ctx, c.q(`SELECT COALESCE(MAX(version), 0) FROM calendar_keys WHERE calendar_id = ?`), o.CalendarID).Scan(&newest); err != nil {
			return false, err
		}
		if uint64(newest) != w.Version {
			return false, ErrRotateRequired
		}
		if _, err := tx.ExecContext(ctx, c.q(`INSERT INTO worker_keys (id, calendar_id, wrapped, created_at, key_version) VALUES (?, ?, ?, ?, ?)`),
			w.ID, o.CalendarID, w.Wrapped, time.Now().UTC(), int64(w.Version)); err != nil {
			return false, err
		}
	}
	if err := c.touchPresence(ctx, tx, o.CalendarID); err != nil {
		return false, err
	}
	if err := guard.check(ctx, c, tx); err != nil {
		return false, err
	}
	if ownTx {
		return !exists, tx.Commit()
	}
	return !exists, nil
}

func (c *calendarStore) DeleteObject(ctx context.Context, calendarID, name, ifMatch string) error {
	return c.DeleteObjectPlanned(ctx, calendarID, name, ifMatch, OwnerLimits{}, nil)
}

func (c *calendarStore) DeleteObjectPlanned(ctx context.Context, calendarID, name, ifMatch string, lim OwnerLimits, plan Planner) error {
	_, err := retryDeadlock(func() (struct{}, error) {
		return struct{}{}, c.deleteObjectPlanned(ctx, calendarID, name, ifMatch, lim, plan, nil)
	})
	return err
}

func (c *calendarStore) deleteObjectPlanned(ctx context.Context, calendarID, name, ifMatch string, lim OwnerLimits, plan Planner, tx *sql.Tx) error {
	ownTx := tx == nil
	if ownTx {
		var err error
		tx, err = c.store.beginTx(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback()
	}
	if err := c.store.lockCalendarOrg(ctx, tx, false, calendarID); err != nil {
		return err
	}
	_, guard, err := c.orgLimits(ctx, tx, calendarID, lim)
	if err != nil {
		return err
	}
	if err := c.bump(ctx, tx, calendarID, name, true); err != nil {
		return err
	}
	if err := c.refuseReadOnly(ctx, tx, calendarID); err != nil {
		return err
	}
	etag, exists, err := c.currentETag(ctx, tx, calendarID, name)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	if ifMatch != "" && ifMatch != "*" && etag != ifMatch {
		return ErrPreconditionFailed
	}
	var rows []*OutboxMessage
	if plan != nil {
		var previous []byte
		if err := tx.QueryRowContext(ctx, c.q(`SELECT data FROM calendar_objects WHERE calendar_id = ? AND name = ?`), calendarID, name).Scan(&previous); err != nil {
			return err
		}
		if _, rows, err = plan(previous); err != nil {
			return err
		}
		senders := make([]string, 0, len(rows))
		for _, m := range rows {
			senders = append(senders, m.SenderID)
		}
		if err := c.store.lockUserOrgs(ctx, tx, senders...); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, c.q(`DELETE FROM calendar_objects WHERE calendar_id = ? AND name = ?`), calendarID, name); err != nil {
		return err
	}
	if len(rows) > 0 {
		if err := c.queue(ctx, tx, rows, lim); err != nil {
			return err
		}
	}
	if err := c.touchMeeting(ctx, tx, calendarID, name, "", nil, true); err != nil {
		return err
	}
	if err := c.touchPresence(ctx, tx, calendarID); err != nil {
		return err
	}
	if err := guard.check(ctx, c, tx); err != nil {
		return err
	}
	if ownTx {
		return tx.Commit()
	}
	return nil
}

func (c *calendarStore) ChangesSince(ctx context.Context, calendarID string, seq int64) ([]CalendarChange, error) {
	var minSeq int64
	if err := c.store.db.QueryRowContext(ctx, c.q(`SELECT min_sync_seq FROM calendars WHERE id = ?`), calendarID).Scan(&minSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if seq < minSeq {
		return nil, ErrSyncTokenExpired
	}
	rows, err := c.store.db.QueryContext(ctx, c.q(`SELECT seq, name, deleted FROM calendar_changes
WHERE calendar_id = ? AND seq > ? ORDER BY seq`), calendarID, seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CalendarChange
	for rows.Next() {
		var ch CalendarChange
		var deleted int
		if err := rows.Scan(&ch.Seq, &ch.Name, &deleted); err != nil {
			return nil, err
		}
		ch.Deleted = deleted == 1
		out = append(out, ch)
	}
	return out, rows.Err()
}

func (c *calendarStore) PruneChanges(ctx context.Context, before time.Time) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, c.q(`UPDATE calendars SET min_sync_seq = (
SELECT MAX(seq) FROM calendar_changes WHERE calendar_changes.calendar_id = calendars.id AND changed_at < ?)
WHERE EXISTS (SELECT 1 FROM calendar_changes WHERE calendar_changes.calendar_id = calendars.id AND changed_at < ?)`),
		before.UTC(), before.UTC())
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.q(`DELETE FROM calendar_changes WHERE changed_at < ?`), before.UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *calendarStore) SyncEpoch(ctx context.Context) (string, error) {
	var v string
	err := c.store.db.QueryRowContext(ctx, c.q(`SELECT value FROM calendar_meta WHERE key = 'sync_epoch'`)).Scan(&v)
	return v, err
}
