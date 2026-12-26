package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/emersion/go-ical"
)

// inboxBytes is one scheduling_inbox row's bytes.
const inboxBytes = `LENGTH(skeleton) + LENGTH(envelope_record) + COALESCE(LENGTH(sealed), 0) + LENGTH(signed)`

// FoldResealAllowance is how much larger than the delivered inbox item a filed copy may be and
// still be charged to its sender: a client re-seals the content under the calendar key and
// drops METHOD from the skeleton, which changes its size a little, never by more than this.
const FoldResealAllowance = 4096

// ownerUsage counts objects where they are charged, including pending sender reservations.
// Exclude one replaced object, or the whole subscription when excludeName is empty.
func (c *calendarStore) ownerUsage(ctx context.Context, tx *sql.Tx, kind, id, excludeCalendar, excludeName string) (int, int64, error) {
	var n int
	var used int64
	err := tx.QueryRowContext(ctx, c.q(`SELECT objects, bytes FROM owner_usage WHERE owner_kind = ? AND owner_id = ?`), kind, id).Scan(&n, &used)
	if errors.Is(err, sql.ErrNoRows) {
		n, used, err = 0, 0, nil
	} else if err != nil {
		return 0, 0, err
	}
	if excludeCalendar != "" {
		if excludeName != "" {
			var exKind, exID string
			var exBytes int64
			err := tx.QueryRowContext(ctx, c.q(`SELECT CASE WHEN o.invitation_recipient <> '' THEN 'user' ELSE c.owner_kind END,
 CASE WHEN o.invitation_sender <> '' THEN o.invitation_sender WHEN o.invitation_recipient <> '' THEN o.invitation_recipient ELSE c.owner_id END,
 `+oBytes+`
 FROM calendar_objects o JOIN calendars c ON c.id = o.calendar_id
 WHERE o.calendar_id = ? AND o.name = ?`), excludeCalendar, excludeName).Scan(&exKind, &exID, &exBytes)
			if err == nil && exKind == kind && exID == id {
				n--
				used -= exBytes
			} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return 0, 0, err
			}
		} else {
			var exN int
			var exBytes int64
			err := tx.QueryRowContext(ctx, c.q(`SELECT COUNT(*), COALESCE(SUM(`+oBytes+`), 0)
 FROM calendar_objects o JOIN calendars c ON c.id = o.calendar_id
 WHERE o.calendar_id = ?
 AND (CASE WHEN o.invitation_recipient <> '' THEN 'user' ELSE c.owner_kind END) = ?
 AND (CASE WHEN o.invitation_sender <> '' THEN o.invitation_sender WHEN o.invitation_recipient <> '' THEN o.invitation_recipient ELSE c.owner_id END) = ?`),
				excludeCalendar, kind, id).Scan(&exN, &exBytes)
			if err != nil {
				return 0, 0, err
			}
			n -= exN
			used -= exBytes
		}
	}
	if kind == "user" {
		var pending int64
		if err := tx.QueryRowContext(ctx, c.q(`SELECT COALESCE(SUM(LENGTH(body) + COALESCE(LENGTH(sealed), 0) + COALESCE(LENGTH(envelope_record), 0)), 0) FROM scheduling_outbox WHERE status = 'pending' AND sender_id = ?`), id).Scan(&pending); err != nil {
			return 0, 0, err
		}
		// A delivered message waiting in a recipient's scheduling inbox stays the sender's (EE23):
		// the recipient pays nothing for what they haven't filed or answered.
		var inbox int64
		if err := tx.QueryRowContext(ctx, c.q(`SELECT COALESCE(SUM(`+inboxBytes+`), 0) FROM scheduling_inbox WHERE sender_id = ?`), id).Scan(&inbox); err != nil {
			return 0, 0, err
		}
		pending += inbox
		reserved, err := c.reservedBytes(ctx, tx, id, excludeCalendar, excludeName)
		if err != nil {
			return 0, 0, err
		}
		growth, err := c.cancellationGrowthForSender(ctx, tx, id, excludeCalendar, excludeName, nil)
		if err != nil {
			return 0, 0, err
		}
		used += pending + reserved + growth[id]
	}
	return n, used, nil
}

// existingObjectRow holds the fields loaded once per object write so precondition checks,
// planning, v2 sealing, invitation sponsorship, and delta quota checks share a single PK lookup.
type existingObjectRow struct {
	exists              bool
	etag                string
	component           string
	uid                 string
	data                []byte
	sealed              []byte
	partsVersion        int64
	contentSizes        string
	countedBytes        int64
	invitationSender    string
	invitationAttendee  string
	invitationRecipient string
}

// invitationChargeFromRow runs after planning, under the org write locks. Client edits inherit the
// stored sponsorship; only delivery of a pending REQUEST can establish it. Any answer transfers the
// whole copy once, including an answer to one occurrence. Erasing an answer cannot charge back.
func (c *calendarStore) invitationChargeFromRow(ctx context.Context, tx *sql.Tx, o *CalendarObject, prev existingObjectRow) error {
	o.InvitationSender, o.InvitationAttendee, o.InvitationRecipient = "", "", ""
	exists := prev.exists
	var previous []byte
	var previousUID string
	var previousSealed int64
	if exists {
		o.InvitationSender = prev.invitationSender
		o.InvitationAttendee = prev.invitationAttendee
		o.InvitationRecipient = prev.invitationRecipient
		previous = prev.data
		previousUID = prev.uid
		previousSealed = int64(len(prev.sealed))
	}
	if o.DeliveryID != "" {
		var sender, attendee, method string
		err := tx.QueryRowContext(ctx, c.q(`SELECT sender_id, recipient, method FROM scheduling_outbox WHERE id = ? AND status = 'pending'`), o.DeliveryID).Scan(&sender, &attendee, &method)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPreconditionFailed
		}
		if err != nil {
			return err
		}
		if o.InvitationRecipient == "" && method == itip.MethodRequest {
			if o.DeliveryRecipient == "" {
				return errors.New("delivery missing recipient identity")
			}
			o.InvitationSender, o.InvitationAttendee, o.InvitationRecipient = sender, attendee, o.DeliveryRecipient
		}
		// Release the queued reservation in the same transaction as installing its copy. A failure
		// rolls both back; two workers cannot deliver and bill the same reservation twice.
		if _, err := tx.ExecContext(ctx, c.q(`UPDATE scheduling_outbox SET status = 'delivered', attempts = attempts + 1, body = ?, last_error = '' WHERE id = ?`), []byte{}, o.DeliveryID); err != nil {
			return err
		}
	} else if o.FoldInboxID != "" {
		if err := c.foldInbox(ctx, tx, o, exists); err != nil {
			return err
		}
	} else if !exists && o.DeliveryRecipient != "" {
		// No queued delivery: the recipient's own answer (KyPost card) made this copy. It is theirs.
		o.InvitationRecipient = o.DeliveryRecipient
	}

	// Delivery can establish sponsorship but can never prove an attendee's response.
	// A fold that made a new copy has set its own sponsorship; one into an existing copy is an
	// edit like any other, held to the same no-enlarging rule.
	if o.InvitationRecipient == "" || o.DeliveryID != "" || (o.FoldInboxID != "" && !exists) || o.WriterID == "" {
		return nil
	}
	before, err := ical.NewDecoder(bytes.NewReader(previous)).Decode()
	if err != nil {
		return fmt.Errorf("stored invitation: %w", err)
	}
	next, err := ical.NewDecoder(bytes.NewReader(o.Data)).Decode()
	if err != nil {
		return fmt.Errorf("invitation charge: %w", err)
	}

	beforeOrganizer, beforeOK := itip.Organizer(before)
	nextOrganizer, nextOK := itip.Organizer(next)
	identityChanged := o.UID != previousUID || beforeOK != nextOK || beforeOrganizer != nextOrganizer || !sameDeliveryBindings(before, next)
	for _, ev := range next.Children {
		if ev.Name != ical.CompEvent {
			continue
		}
		p := ev.Props.Get(ical.PropOrganizer)
		if p == nil {
			identityChanged = true
			continue
		}
		org, ok := itip.ParseAddress(p.Value)
		if !ok || org != beforeOrganizer {
			identityChanged = true
		}
	}
	// A client may keep the delivered copy at the sender's cost, not enlarge or replace it.
	// Such content belongs to its authenticated writer and must fit that writer's quota.
	if int64(len(o.Data)+len(o.Sealed)) > int64(len(previous))+previousSealed || identityChanged {
		o.InvitationSender = ""
		o.InvitationRecipient = o.WriterID
		o.InvitationAttendee = ""
		return nil
	}
	// Answered copies still protect their charged attendee from another editor's replacement.
	if o.InvitationSender == "" {
		return nil
	}

	var email string
	err = tx.QueryRowContext(ctx, c.q(`SELECT email FROM users u WHERE id = ? AND status = 'active' AND role = 'user'
 AND (SELECT COUNT(*) FROM users v WHERE LOWER(v.email) = LOWER(u.email) AND v.status = 'active' AND v.role = 'user') = 1`), o.WriterID).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	self, ok := itip.ParseAddress("mailto:" + email)
	if !ok {
		return nil
	}
	// The existing pure scheduling rule proves whose own answer changed, including occurrences.
	replies, err := itip.Outgoing(self, before, next, time.Now())
	if err != nil {
		return err
	}
	for _, reply := range replies {
		if reply.Method != itip.MethodReply {
			continue
		}
		for _, ev := range reply.Calendar.Children {
			for _, a := range itip.AttendeesOf(ev) {
				if a.Address == self && a.Status != "NEEDS-ACTION" {
					o.InvitationSender = ""
					o.InvitationRecipient = o.WriterID
					o.InvitationAttendee = string(self)
					return nil
				}
			}
		}
	}
	return nil
}

// Compare delivery markers by UID and semantic occurrence identity, allowing distinct
// events to reorder and ignoring the attendee's ordinary SEQUENCE.
// Preserve relative order for duplicate identities: stale delivery uses their last marker.
type deliveryEventID struct{ uid, recurrence, zone, valueType string }

func deliveryBindings(cal *ical.Calendar) map[deliveryEventID][]string {
	bindings := map[deliveryEventID][]string{}
	for _, ev := range cal.Children {
		if ev.Name != ical.CompEvent {
			continue
		}
		uid, _ := ev.Props.Text(ical.PropUID)
		id := deliveryEventID{uid: uid}
		if rid := ev.Props.Get(ical.PropRecurrenceID); rid != nil {
			if key, ok := calendar.OccurrenceKey(cal, rid); ok {
				id.recurrence = key
			} else {
				id.recurrence = rid.Value
				id.zone = rid.Params.Get(ical.ParamTimezoneID)
				id.valueType = rid.Params.Get(ical.ParamValue)
			}
		}
		binding := "missing:"
		if p := ev.Props.Get("X-KYCALENDAR-ORGANIZER-SEQUENCE"); p != nil {
			binding = "present:" + p.Value
		}
		bindings[id] = append(bindings[id], binding)
	}
	return bindings
}

func sameDeliveryBindings(before, next *ical.Calendar) bool {
	return maps.EqualFunc(deliveryBindings(before), deliveryBindings(next), func(a, b []string) bool { return slices.Equal(a, b) })
}

// foldInbox files the writer's own scheduling-inbox item into the write (E2EE P5). Only the
// account the item was delivered to files it, only into a calendar it owns, and only into an
// object with the item's UID and, but for an answer, its ORGANIZER: nobody files one person's
// invitation as another's event. A new copy of a REQUEST stays the sender's charge, as a delivered
// copy does, until the recipient answers; the item is deleted in the same transaction.
func (c *calendarStore) foldInbox(ctx context.Context, tx *sql.Tx, o *CalendarObject, exists bool) error {
	var user, sender, method, uid string
	var skel []byte
	var delivered int64
	err := tx.QueryRowContext(ctx, c.q(`SELECT user_id, sender_id, method, uid, skeleton, `+inboxBytes+` FROM scheduling_inbox WHERE id = ?`), o.FoldInboxID).Scan(&user, &sender, &method, &uid, &skel, &delivered)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPreconditionFailed
	}
	if err != nil {
		return err
	}
	var ownerKind, ownerID, email string
	if err := tx.QueryRowContext(ctx, c.q(`SELECT c.owner_kind, c.owner_id, u.email FROM calendars c JOIN users u ON u.id = ? WHERE c.id = ?`), user, o.CalendarID).Scan(&ownerKind, &ownerID, &email); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPreconditionFailed
		}
		return err
	}
	if o.WriterID == "" || user != o.WriterID || ownerKind != "user" || ownerID != user || uid != o.UID {
		return ErrPreconditionFailed
	}
	if method != itip.MethodReply { // an answer is filed in the writer's own event and charges nobody
		if by := oneOrganizer(skel); by == "" || by != oneOrganizer(o.Data) {
			return ErrPreconditionFailed
		}
	}
	// The sender pays for the copy only up to what they delivered (plus re-sealing overhead):
	// a recipient can't file a larger object at the sender's cost.
	if !exists && o.InvitationRecipient == "" && method == itip.MethodRequest && sender != "" && sender != user &&
		int64(len(o.Data)+len(o.Sealed)) <= delivered+FoldResealAllowance {
		if a, ok := itip.ParseAddress("mailto:" + email); ok {
			o.InvitationSender, o.InvitationAttendee, o.InvitationRecipient = sender, string(a), user
		}
	}
	_, err = tx.ExecContext(ctx, c.q(`DELETE FROM scheduling_inbox WHERE id = ?`), o.FoldInboxID)
	return err
}

// oneOrganizer is the ORGANIZER every VEVENT of data names, "" when they name none or several.
func oneOrganizer(data []byte) itip.Address {
	cal, err := ical.NewDecoder(bytes.NewReader(data)).Decode()
	if err != nil {
		return ""
	}
	var by itip.Address
	for _, ev := range cal.Children {
		if ev.Name != ical.CompEvent {
			continue
		}
		p := ev.Props.Get(ical.PropOrganizer)
		if p == nil {
			return ""
		}
		a, ok := itip.ParseAddress(p.Value)
		if !ok || (by != "" && a != by) {
			return ""
		}
		by = a
	}
	return by
}
