package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
)

const (
	// maxGuestEntries is how many people one change may account for: a full guest list exchanged for
	// another one.
	maxGuestEntries = 2 * itip.MaxGuests
	// maxGuestMessage is the sealed size of one message: 40 KB of text, and room for the event's other
	// properties and the sealing. A full guest list then fits e2eeMaxBody.
	maxGuestMessage = 44 << 10
	maxOutboxStates = 200
)

// e2eePutGuestsRequest is one change of an event with guests: the event as an ordinary write takes
// it, the messages about it, and the people its writer leaves out on purpose.
type e2eePutGuestsRequest struct {
	Skeleton           string              `json:"skeleton"`
	Sealed             []byte              `json:"sealed"`
	ExpectPartsVersion *int64              `json:"expect_parts_version,omitempty"`
	FoldInboxID        string              `json:"fold_inbox_id,omitempty"`
	Messages           []e2eeOutboxRequest `json:"messages,omitempty"`
	NotTold            []e2eeNotTold       `json:"not_told,omitempty"`
	GuestsUnchanged    bool                `json:"guests_unchanged,omitempty"` // the organizer's word: nothing in it is new to a guest
}

type e2eeNotTold struct {
	Recipient string `json:"recipient"`
	MessageID string `json:"message_id"` // names the entry in the delivery states, like a message's
}

// handleE2EEPutGuests stores an event with guests together with everything that tells them, in one
// transaction (EE8). Only the owner of a personal calendar does this: the organizer in their own
// calendar, or a guest answering in their own copy; someone the calendar is shared with can't sign
// for either. The checks run on the version If-Match names, before the write transaction, which then
// takes no other version. The same request again changes nothing and sends nothing.
func (s *Server) handleE2EEPutGuests(w http.ResponseWriter, r *http.Request) {
	user := sessionUser(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	org, name := store.OrgOf(user), r.PathValue("name")
	cal, role, err := s.resolveE2EECalendarRole(r.Context(), org, user, r.PathValue("id"))
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	if !role.CanRead() {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found", "code": "not_found"})
		return
	}
	organizes := func(c *store.Calendar, r access.Role) bool {
		return c.OwnerKind == "user" && c.OwnerID == user.ID && access.CanEditEvents(c, r)
	}
	if !organizes(cal, role) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Guests belong to an event in your own calendar", "code": "not_organizer"})
		return
	}
	ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))
	create := strings.TrimSpace(r.Header.Get("If-None-Match")) == "*"
	if create == (ifMatch != "") || ifMatch == "*" {
		s.writeJSON(w, http.StatusPreconditionRequired, map[string]string{"error": "Give the event's ETag in If-Match, or If-None-Match: * for a new one", "code": "precondition_required"})
		return
	}
	var req e2eePutGuestsRequest
	if !decodeE2EEJSON(w, r, &req) {
		return
	}
	obj, next := s.sealedObject(w, cal.ID, name, user, &e2eePutObjectRequest{Skeleton: req.Skeleton, Sealed: req.Sealed, FoldInboxID: req.FoldInboxID})
	if obj == nil {
		return
	}
	obj.Writer = writerCheck(user, cal, organizes)
	self, _ := itip.ParseAddress("mailto:" + user.Email)
	write := scheduling.GuestWrite{Self: self, Next: next, Unchanged: req.GuestsUnchanged}
	msgs, err := guestRows(user, &req, &write, time.Now().UTC())
	if err != nil {
		s.writeGuestError(w, err)
		return
	}
	prev, err := s.store.E2EE().GetSealedObject(r.Context(), org, cal.ID, name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.writeE2EEStoreError(w, err)
		return
	}
	var created bool
	if stored := err == nil; stored == create || (stored && prev.ETag != ifMatch) {
		// Not the version this change was made from: a conflict, unless it is this very request again.
		var same bool
		if same, err = s.store.E2EE().GuestObjectStored(r.Context(), org, obj, msgs); err == nil && !same {
			err = store.ErrPreconditionFailed
		}
	} else {
		if stored {
			if write.Prev, _, err = skeleton.ParseAndValidateV2(prev.Data); err != nil {
				s.writeE2EEStoreError(w, store.ErrInvalidSkeleton)
				return
			}
		}
		if obj.FoldInboxID != "" {
			// An item's method never changes, and the write refuses one that is gone by then.
			if write.Filed, err = s.store.E2EE().InboxMethod(r.Context(), user.ID, obj.FoldInboxID); err != nil {
				s.writeE2EEStoreError(w, err)
				return
			}
		}
		if err := s.checkGuests(r.Context(), org, user, &req, write, msgs); err != nil {
			s.writeGuestError(w, err)
			return
		}
		err = store.RetryStorageRefresh(r.Context(), func() error {
			var perr error
			created, perr = s.store.E2EE().PutGuestObject(r.Context(), org, obj, ifMatch, req.ExpectPartsVersion, msgs, s.objectLimits())
			return perr
		})
	}
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	w.Header().Set("ETag", obj.ETag)
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	s.writeJSON(w, status, map[string]any{"name": obj.Name, "uid": obj.UID, "etag": obj.ETag, "parts_version": obj.PartsVersion})
}

// guestRows makes an outbox row for everyone req accounts for, in req's order (messages, then
// NotTold), and gives write what Check needs. The rows still lack what envelopeMessage checks.
func guestRows(user *store.User, req *e2eePutGuestsRequest, write *scheduling.GuestWrite, now time.Time) ([]*store.OutboxMessage, error) {
	if len(req.Messages)+len(req.NotTold) > maxGuestEntries {
		return nil, outboxRefused("too_many_guests", "Too many people in one change")
	}
	exp := now.Add(store.E2EEOutboxTTL)
	rows := make([]*store.OutboxMessage, 0, len(req.Messages)+len(req.NotTold))
	ids := map[string]bool{}
	row := func(recipient, id string) (*store.OutboxMessage, itip.Address, error) {
		to, ok := itip.ParseAddress(strings.TrimSpace(recipient))
		if !ok {
			return nil, "", outboxRefused("bad_recipient", "The recipient is not a calendar address")
		}
		if !contentkey.ValidKyPostMessageID(id) || ids[id] {
			return nil, "", outboxRefused("bad_message_id", "Every message needs its own random ID: 22 to 64 base64url characters")
		}
		ids[id] = true
		m := &store.OutboxMessage{ID: "out_" + uuid.NewString(), DedupeKey: store.OutboxKey(user.ID, id), SenderID: user.ID,
			Recipient: string(to), MessageID: id, NextAttempt: now}
		rows = append(rows, m)
		return m, to, nil
	}
	for i := range req.Messages {
		q := &req.Messages[i]
		q.Method = strings.ToUpper(strings.TrimSpace(q.Method))
		if q.DedupeKey != "" || (q.RecurrenceID != "" && (q.Method != itip.MethodReply || q.KyPost != nil)) {
			return nil, outboxRefused("bad_message", "Only an answer is about a single date")
		}
		if len(q.Sealed) > maxGuestMessage {
			return nil, outboxRefused("text_too_long", "The event's text is too long to send to guests")
		}
		m, to, err := row(q.Recipient, q.MessageID)
		if err != nil {
			return nil, err
		}
		if q.KyPost != nil {
			if _, err := mailMessage(q, m); err != nil {
				return nil, err
			}
			m.EventUID = skeletonUID(write.Next)
			write.Messages = append(write.Messages, scheduling.GuestMessage{To: to, Method: q.Method})
			continue
		}
		cal, _, err := skeleton.ParseAndValidateV2([]byte(q.Skeleton))
		if err != nil {
			return nil, outboxRefused("plaintext_refused", "Skeleton failed EE3 allowlist validation")
		}
		if skeletonRID(cal) != q.RecurrenceID {
			return nil, outboxRefused("bad_message", "The message is about another date than it says")
		}
		m.Method, m.Body, m.Sealed, m.EnvelopeRecord, m.ExpiresAt = q.Method, []byte(q.Skeleton), q.Sealed, q.EnvelopeRecord, &exp
		write.Messages = append(write.Messages, scheduling.GuestMessage{To: to, Method: q.Method, Calendar: cal})
	}
	for _, n := range req.NotTold {
		m, to, err := row(n.Recipient, n.MessageID)
		if err != nil {
			return nil, err
		}
		m.Status, m.Body = store.OutboxNotTold, []byte{} // nothing to send
		write.NotTold = append(write.NotTold, to)
	}
	return rows, nil
}

// errInvitationsOff: KYCALENDAR_INVITATIONS lets no invitation out.
var errInvitationsOff = &scheduling.GuestRefusal{Code: "invitations_unavailable", Msg: "Inviting people isn't available yet"}

// errAddressChanged: the account's keys name it by another address than it has now. Everything it signs
// about a guest or a shared calendar would go out under an address that isn't theirs any more, and be
// refused by who gets it.
var errAddressChanged = &scheduling.GuestRefusal{Code: "address_changed", Msg: "Your address isn't the one your calendar keys were made for"}

// errOwnerAddressChanged says the same to a manager, of the calendar's owner.
var errOwnerAddressChanged = &scheduling.GuestRefusal{Code: "owner_address_changed", Msg: "The owner's address isn't the one their calendar keys were made for"}

// addressHolds refuses, with errAddressChanged, what goes out in user's name to an event's people: on saving an
// event with guests, on an answer, and again when either is delivered (scheduling.Scheduler.AddressHolds); and
// before anyone gets more access to a calendar of theirs (refuseNewShare). An account without keys has signed
// nothing, and its server-made answers name the address it has.
func (s *Server) addressHolds(ctx context.Context, user *store.User) error {
	acct, err := s.verifiedAccountChains(ctx, store.OrgOf(user), user.ID)
	if err != nil || acct == nil || acct.bundles == nil {
		return err
	}
	if head, ok := acct.bundles.Head(); ok && !strings.EqualFold(string(head.Field("email")), user.Email) {
		return errAddressChanged
	}
	return nil
}

// checkGuests is everything a change must meet before it is stored: who is told (GuestWrite.Check),
// whom this server lets people invite, and that each message is what its signed record says.
func (s *Server) checkGuests(ctx context.Context, org store.OrgID, user *store.User, req *e2eePutGuestsRequest, write scheduling.GuestWrite, rows []*store.OutboxMessage) error {
	if err := s.addressHolds(ctx, user); err != nil {
		return err
	}
	added, err := write.Check()
	if err != nil {
		return err
	}
	// With invitations off no REQUEST goes out, to a guest of before either: they are known by address,
	// and the message goes to the account that has the address now. A file's copy of somebody's event
	// counts like a new guest: nothing with guests appears, nor takes the place of an
	// ordinary event or of a mark. What an organizer sent can still be filed: their invitation, or their
	// cancellation as a called-off event. A mark moves with its calendar.
	filed := write.Filed == itip.MethodRequest || (write.Filed == itip.MethodCancel && itip.Ended(write.Next))
	invites := slices.ContainsFunc(write.Messages, func(m scheduling.GuestMessage) bool { return m.Method == itip.MethodRequest })
	fromFile := (write.Prev == nil || !itip.Shared(write.Prev) || itip.Mark(write.Prev)) && !itip.Mark(write.Next) && !filed
	if !s.config.Tenancy.Invites() && (len(added) > 0 || fromFile || invites) {
		return errInvitationsOff
	}
	if err := s.mayInvite(ctx, org, added); err != nil {
		return err
	}
	var gone, inside, outside []itip.Address // gone: guests of before whose address no account here has any more
	mailAnybody := s.config.Tenancy.Invitations == config.InvitationsOutside
	var before []itip.Address
	if write.Prev != nil {
		before, _ = itip.Guests(write.Prev)
	}
	for i := range req.Messages {
		if rows[i].Kind == store.OutboxKyPost {
			// Only here, not with the message's form: a change already stored is answered as it was,
			// also when it comes again after its messages' time.
			if err := mailInTime(rows[i], time.Now()); err != nil {
				return err
			}
			to := write.Messages[i].To
			var refused *e2eeOutboxError
			if err := s.outsideOrg(ctx, org, to); errors.As(err, &refused) {
				inside = append(inside, to)
			} else if err != nil {
				return err
			}
			// Unless anybody may get mail, only a guest of before does, and only to be called off.
			if !mailAnybody && (rows[i].Method != itip.MethodCancel || !slices.Contains(before, to)) {
				outside = append(outside, to)
			}
			rows[i].NewInvitee = rows[i].Method == itip.MethodRequest && slices.Contains(added, to)
			continue
		}
		if err := s.envelopeMessage(ctx, org, user, &req.Messages[i], rows[i]); err != nil {
			var refused *e2eeOutboxError
			if errors.As(err, &refused) && refused.code == "unknown_recipient" {
				gone = append(gone, write.Messages[i].To)
				continue
			}
			return err
		}
		if rows[i].Method == itip.MethodRequest {
			rows[i].CountInviteBytes = true
			// Counted by address: one that moved to another account counts as told before. That is at
			// most one per moved address, and no sender can move one.
			rows[i].NewInvitee = slices.Contains(added, write.Messages[i].To)
		}
	}
	if len(inside) > 0 {
		return &scheduling.GuestRefusal{Code: "guest_inside", Msg: "These people are in your organization: they are invited without mail", Guests: inside}
	}
	if len(outside) > 0 {
		return guestOutside(outside)
	}
	if len(gone) > 0 {
		return &scheduling.GuestRefusal{Code: "unknown_recipient", Msg: "Nobody in your organization has this address any more", Guests: gone}
	}
	return nil
}

func guestOutside(guests []itip.Address) error {
	return &scheduling.GuestRefusal{Code: "guest_outside", Msg: "Only people in your organization can be invited", Guests: guests}
}

// mayInvite is the one rule for whom an event's organizer may add: active members of their own
// organization, and with InvitationsOutside everybody. Whether an address is on Krotri and may get
// ordinary mail is KyPost's to say, when it sends.
func (s *Server) mayInvite(ctx context.Context, org store.OrgID, guests []itip.Address) error {
	if s.config.Tenancy.Invitations == config.InvitationsOutside {
		return nil
	}
	var outside []itip.Address
	for _, a := range guests {
		u, err := s.store.Users().CalendarUser(ctx, org, a.Email())
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err != nil || store.OrgOf(u) != org {
			outside = append(outside, a)
		}
	}
	if len(outside) > 0 {
		return guestOutside(outside)
	}
	return nil
}

func (s *Server) writeGuestError(w http.ResponseWriter, err error) {
	var g *scheduling.GuestRefusal
	if !errors.As(err, &g) {
		s.writeOutboxError(w, err)
		return
	}
	status := http.StatusUnprocessableEntity
	if g.Code == "not_organizer" || g.Code == "invitations_unavailable" || g.Code == "address_changed" || g.Code == "owner_address_changed" {
		status = http.StatusForbidden
	}
	guests := make([]string, len(g.Guests))
	for i, a := range g.Guests {
		guests[i] = a.Email()
	}
	s.writeJSON(w, status, map[string]any{"error": g.Msg, "code": g.Code, "guests": guests})
}

// handleE2EEOutboxStates tells a sender what became of their own messages, and whom they chose not to
// tell. "delivered" is delivered to the account's calendar, not read. An ID that isn't the caller's
// is left out, whether or not someone else used it.
func (s *Server) handleE2EEOutboxStates(w http.ResponseWriter, r *http.Request) {
	user := sessionUser(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	var req struct {
		MessageIDs []string `json:"message_ids"`
	}
	if !decodeE2EEJSON(w, r, &req) {
		return
	}
	if len(req.MessageIDs) == 0 || len(req.MessageIDs) > maxOutboxStates {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Give 1 to 200 message IDs", "code": "bad_body"})
		return
	}
	states, err := s.store.E2EE().OutboxStates(r.Context(), user.ID, req.MessageIDs)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	type view struct {
		MessageID string `json:"message_id"`
		Recipient string `json:"recipient"`
		Method    string `json:"method,omitempty"`
		State     string `json:"state"`
		Reason    string `json:"reason,omitempty"`
	}
	out := make([]view, len(states))
	for i, m := range states {
		out[i] = view{MessageID: m.MessageID, Recipient: m.Recipient, Method: m.Method, State: m.Status, Reason: m.Reason}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"states": out})
}
