package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"github.com/google/uuid"

	"github.com/Busnes-app/kycalendar/internal/booking"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// Hosted booking pages (E2EE spec EE14). The visitor's browser (internal/clientbooking) seals the
// name, note, event content, booker copy and booker mail before anything is sent; the server
// stores ciphertext, the visitor's email and the times, and builds only the event's skeleton:
//   - hold: the sealed hold and event parts under a worker key wrapped to the host calendar's
//     newest key version, the booker copy, the access token's hash and the mail payload;
//   - confirm: the parts move into the event unchanged, under the hold's version, UID and
//     calendar, and the mail payload goes to the outbox for KyPost;
//   - reschedule: a skeleton-only move, with a new mail payload from the manage page;
//   - cancel: the event goes, with a cancel payload from the manage page.
//
// A request never carries the copy key or the manage link: both stay in the browser.

// maxSealedHoldBody bounds a hosted hold request: two part lists, a wrap, a copy and a mail.
const maxSealedHoldBody = 3*contentkey.MaxBookingParts + 32<<10

// bookingSealTarget is the host calendar a hosted hold seals to: the type's calendar, the owner's
// own sealed event calendar in their org, with its newest key version and public key.
func (s *Server) bookingSealTarget(ctx context.Context, h *bookingHost) (*store.Calendar, store.OrgID, uint64, []byte, *apiError) {
	notSetUp := &apiError{status: http.StatusConflict, msg: "This booking page is not set up to take bookings", code: "not_set_up"}
	c, err := s.store.Calendars().GetCalendarByID(ctx, h.t.CalendarID)
	if err != nil || c.OwnerKind != "user" || c.OwnerID != h.owner.ID || c.Subscribed || !c.Holds(ical.CompEvent) {
		return nil, "", 0, nil, notSetUp
	}
	org, version, pub, err := s.store.Calendars().SubscriptionSealTarget(ctx, c.ID)
	if err != nil || org != store.OrgOf(h.owner) || version == 0 || version > 1<<31 {
		return nil, "", 0, nil, notSetUp
	}
	return c, org, version, pub, nil
}

// sealedPage is what a hosted booking page gives the browser to seal to.
func (s *Server) sealedPage(ctx context.Context, h *bookingHost) (*booking.Seal, *apiError) {
	c, org, version, pub, apiErr := s.bookingSealTarget(ctx, h)
	if apiErr != nil {
		return nil, apiErr
	}
	cell, err := s.store.OrgCell(ctx, org)
	if err != nil || cell == "" {
		return nil, &apiError{status: http.StatusServiceUnavailable, msg: "This booking page is unavailable right now", code: "unavailable"}
	}
	seq, head, err := s.store.E2EE().ChainHead(ctx, org, "calendar", c.ID)
	if err != nil {
		return nil, &apiError{status: http.StatusServiceUnavailable, msg: "This booking page is unavailable right now", code: "unavailable"}
	}
	return &booking.Seal{Org: string(org), Cell: cell, CalendarID: c.ID, KeyVersion: version, PublicKey: pub,
		ChainSeq: seq, ChainHead: head, TypeID: h.t.ID, Title: h.t.Title, Organizer: h.org.Email(), Zone: h.t.Zone,
		ManagePrefix: s.appURL("/book/m#")}, nil
}

func lowerHex(v string, n int) bool {
	return len(v) == n && strings.Trim(v, "0123456789abcdef") == ""
}

// sealedHold reads a hosted hold request into a booking, refusing a body with plaintext fields
// (name, note) or anything malformed. The store checks the ciphertext's shape again.
func (s *Server) sealedHold(w http.ResponseWriter, r *http.Request, h *bookingHost) (*store.Booking, itip.Address, time.Time, bool) {
	var req booking.SealedHold
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSealedHoldBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "A booking here is sealed in your browser; reload the page", "code": "plaintext_refused"})
		return nil, "", time.Time{}, false
	}
	addr, ok := parseEmail(req.Email)
	if !ok || addr == h.org {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Give your own email address, such as name@example.com", "code": "invalid"})
		return nil, "", time.Time{}, false
	}
	start, err := time.Parse(time.RFC3339, req.Start)
	if err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Choose a time", "code": "invalid"})
		return nil, "", time.Time{}, false
	}
	if !lowerHex(req.UID, 32) || !lowerHex(req.AccessHash, 64) || !lowerHex(req.WorkerID, 32) || req.KeyVersion == 0 ||
		req.KeyVersion > 1<<31 || req.MailKeyVersion == 0 || req.MailKeyVersion > 1<<53 {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "The booking was not sealed correctly; reload the page", "code": "plaintext_refused"})
		return nil, "", time.Time{}, false
	}
	return &store.Booking{ID: req.UID, UID: req.UID, TypeID: h.t.ID, UserID: h.owner.ID, Email: addr.Email(),
		EmailHash: crypto.SHA256Hex([]byte(addr.Email())), ManageHash: req.AccessHash, CalendarID: h.t.CalendarID,
		KeyVersion: req.KeyVersion, WorkerID: req.WorkerID, WrappedSeed: req.WorkerWrap, SealedHold: req.Hold,
		SealedParts: req.Parts, SealedCopy: req.Copy, SealedMail: req.Mail, MailKeyVersion: req.MailKeyVersion}, addr, start, true
}

// bookingSkeleton is the readable skeleton of booking b's event at slot, built by the server
// from what it already holds: UID, type, title, host, booker address and times. Name, note
// and manage link are only in the sealed base.
func (s *Server) bookingSkeleton(h *bookingHost, b *store.Booking, slot booking.Interval, now time.Time) ([]byte, *ical.Calendar, error) {
	cal, err := booking.Event(b.UID, h.t.ID, h.t.Title, h.org.Email(), b.Email, "", "", "", h.rules.Zone, slot, now)
	if err != nil {
		return nil, nil, err
	}
	var raw bytes.Buffer
	if err := ical.NewEncoder(&raw).Encode(cal); err != nil {
		return nil, nil, err
	}
	return skeletonOf(raw.Bytes())
}

func skeletonOf(raw []byte) ([]byte, *ical.Calendar, error) {
	skel, _, err := skeleton.SplitV2(raw, "booking")
	if err != nil {
		return nil, nil, err
	}
	cal, err := ical.NewDecoder(bytes.NewReader(skel)).Decode()
	return skel, cal, err
}

// bookingMail plans the booker's mail payload into the outbox with the write it belongs to.
// The row carries the event's skeleton and the payload exactly as the browser sealed it.
func (s *Server) bookingMail(ctx context.Context, h *bookingHost, b *store.Booking, method string, skel, sealed []byte, keyVersion uint64, now time.Time) (store.Planner, error) {
	cell, err := s.store.OrgCell(ctx, store.OrgOf(h.owner))
	if err != nil || cell == "" {
		return nil, errors.New("no cell")
	}
	msgID := crypto.RandomHex(16) // a contract message ID: base64url characters, 16 random bytes
	exp := now.Add(contentkey.KyPostMailTTL)
	row := &store.OutboxMessage{ID: uuid.NewString(), DedupeKey: "booking:" + b.UID + ":" + msgID, SenderID: h.owner.ID,
		Method: method, Recipient: "mailto:" + b.Email, Body: skel, Sealed: sealed, Kind: store.OutboxBooking,
		MessageID: msgID, Cell: cell, KeyVersion: keyVersion, ExpiresAt: &exp}
	return func([]byte) ([]byte, []*store.OutboxMessage, error) { return nil, []*store.OutboxMessage{row}, nil }, nil
}

// confirmSealed confirms hold b: its parts move into the event unchanged (the store checks
// they are the hold's), and its mail payload is queued for KyPost in the same transaction.
func (s *Server) confirmSealed(w http.ResponseWriter, r *http.Request, b *store.Booking, h *bookingHost) {
	ctx := context.WithoutCancel(r.Context())
	now := time.Now()
	slot := booking.Interval{Start: time.Unix(b.Start, 0), End: time.Unix(b.End, 0)}
	c, err := s.store.Calendars().GetCalendarByID(ctx, b.CalendarID)
	if err != nil || c.OwnerKind != "user" || c.OwnerID != h.owner.ID || c.Subscribed || !c.Holds(ical.CompEvent) {
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "This booking page is not set up to take bookings", "code": "not_set_up"})
		return
	}
	skel, cal, err := s.bookingSkeleton(h, b, slot, now)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to build the booking")
		return
	}
	o, err := scheduling.Prepare(c.ID, b.UID+".ics", cal, skel)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to build the booking")
		return
	}
	o.WriterID, o.Sealed = h.owner.ID, b.SealedParts
	plan, err := s.bookingMail(ctx, h, b, itip.MethodRequest, skel, b.SealedMail, b.MailKeyVersion, now)
	if err != nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "The booking cannot be saved right now; try again later", "code": "unavailable"})
		return
	}
	from, to := h.checkSpan(slot)
	err = store.RetryStorageRefresh(ctx, func() error {
		attempt := *o
		return s.store.Bookings().Confirm(ctx, b.ID, now.Unix(), from, to, h.heldCheck(now, slot), &attempt, b.ManageHash, s.objectLimits(), plan)
	})
	s.confirmed(w, ctx, b, h, err)
}

// sealedMail is a manage page's new mail payload for a reschedule or cancel.
func sealedMail(req *linkBody) bool {
	return len(req.Mail) > 0 && len(req.Mail) <= contentkey.MaxBookingMail && req.MailKeyVersion > 0 && req.MailKeyVersion <= 1<<53
}

// rescheduleSealed moves booking b's event to slot by its skeleton alone: the sealed parts stay
// as they are, and the manage page's new mail payload is queued with the write.
func (s *Server) rescheduleSealed(w http.ResponseWriter, r *http.Request, req *linkBody, b *store.Booking, h *bookingHost, o *store.CalendarObject, start time.Time) {
	if !sealedMail(req) {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "The change was not sealed correctly; reload the page", "code": "plaintext_refused"})
		return
	}
	cal, err := ical.NewDecoder(bytes.NewReader(o.Data)).Decode()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load the booking")
		return
	}
	now := time.Now()
	slot := booking.Interval{Start: start, End: start.Add(h.rules.Duration)}
	if err := booking.Move(cal, slot, h.rules.Zone, now); err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to move the booking")
		return
	}
	var raw bytes.Buffer
	if err := ical.NewEncoder(&raw).Encode(cal); err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to move the booking")
		return
	}
	skel, moved, err := skeletonOf(raw.Bytes())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to move the booking")
		return
	}
	ctx := context.WithoutCancel(r.Context())
	no, err := scheduling.Prepare(o.CalendarID, o.Name, moved, skel)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to move the booking")
		return
	}
	no.WriterID, no.SkeletonOnly = h.owner.ID, true
	b.Email = strings.TrimPrefix(attendeeOf(moved, h.org), "mailto:")
	plan, err := s.bookingMail(ctx, h, b, itip.MethodRequest, skel, req.Mail, req.MailKeyVersion, now)
	if err != nil || b.Email == "" {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "The booking cannot be saved right now; try again later", "code": "unavailable"})
		return
	}
	from, to := h.checkSpan(slot)
	err = store.RetryStorageRefresh(ctx, func() error {
		attempt := *no
		return s.store.Bookings().Reschedule(ctx, b.ID, slot.Start.Unix(), slot.End.Unix(), now.Unix(), from, to, h.offeredCheck(now, start), &attempt, o.ETag, s.objectLimits(), plan)
	})
	if s.bookingWriteFailed(w, err, b.ID) {
		return
	}
	b.Start, b.End = slot.Start.Unix(), slot.End.Unix()
	s.writeJSON(w, http.StatusOK, s.bookingView(h, b, "confirmed"))
}

// cancelSealed deletes booking b's event and queues the manage page's cancel payload with it.
func (s *Server) cancelSealed(w http.ResponseWriter, r *http.Request, req *linkBody, b *store.Booking, h *bookingHost, o *store.CalendarObject) {
	if !sealedMail(req) {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "The change was not sealed correctly; reload the page", "code": "plaintext_refused"})
		return
	}
	cal, err := ical.NewDecoder(bytes.NewReader(o.Data)).Decode()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load the booking")
		return
	}
	ctx := context.WithoutCancel(r.Context())
	b.Email = strings.TrimPrefix(attendeeOf(cal, h.org), "mailto:")
	plan, err := s.bookingMail(ctx, h, b, itip.MethodCancel, o.Data, req.Mail, req.MailKeyVersion, time.Now())
	if err != nil || b.Email == "" {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "The booking cannot be cancelled right now; try again later", "code": "unavailable"})
		return
	}
	err = store.RetryStorageRefresh(ctx, func() error {
		return s.store.Bookings().Cancel(ctx, b.ID, s.objectLimits(), plan)
	})
	if s.bookingWriteFailed(w, err, b.ID) {
		return
	}
	s.writeJSON(w, http.StatusOK, s.bookingView(h, b, "cancelled"))
}

// attendeeOf is the booker's address in a booking's skeleton: its one attendee who isn't the
// host. The row forgot the email at confirmation; the event keeps it, as today.
func attendeeOf(cal *ical.Calendar, host itip.Address) string {
	for _, c := range cal.Children {
		if c.Name != ical.CompEvent {
			continue
		}
		for _, p := range c.Props[ical.PropAttendee] {
			if a, ok := itip.ParseAddress(p.Value); ok && a != host {
				return string(a)
			}
		}
	}
	return ""
}
