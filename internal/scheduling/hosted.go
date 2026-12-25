package scheduling

import (
	"context"
	"errors"

	"github.com/emersion/go-ical"
	"github.com/google/uuid"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// Server-side scheduling paths in hosted mode (E2EE EE8, EE15): the server writes skeletons
// only, with no summary, comment or message text, and clients label them.

// RespondSkeleton is the KyPost RSVP card's answer in hosted mode: a skeleton-only REPLY with
// u's PARTSTAT and no comment, unsigned, which the organizer's client shows as "answered from
// mail". An organizer in u's org gets it in their scheduling inbox; one outside gets the
// skeleton-only REPLY through KyPost. messageID is KyPost's event ID, so a retry files nothing
// twice. u's own copy is sealed: their client records the answer when it next syncs.
func (s *Scheduler) RespondSkeleton(ctx context.Context, u *store.User, uid, recurrenceID, partstat string, invite *ical.Calendar, messageID string) error {
	switch partstat {
	case "ACCEPTED", "TENTATIVE", "DECLINED":
	default:
		return itip.ErrBadPartstat
	}
	reply, organizer, err := s.skeletonReply(ctx, u, uid, recurrenceID, partstat, invite)
	if err != nil {
		return err
	}
	return s.fileReply(ctx, u, organizer, uid, recurrenceID, reply, messageID, true)
}

// skeletonReply builds u's skeleton-only REPLY to invite: the invitation's readable properties
// (the VEVENT of recurrenceID; for "" the series alone, or every date of an invitation to single ones), u as the only ATTENDEE with partstat, a fresh
// DTSTAMP, METHOD:REPLY. It passes EE3's allowlist or is refused.
func (s *Scheduler) skeletonReply(ctx context.Context, u *store.User, uid, recurrenceID, partstat string, invite *ical.Calendar) ([]byte, itip.Address, error) {
	if err := s.addressHolds(ctx, u); err != nil {
		return nil, "", err
	}
	self, ok, err := Address(ctx, s.Store, u)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "", errPermanent{"no_address"}
	}
	if invite == nil {
		return nil, "", itip.ErrInvalid
	}
	method, iuid, err := itip.Validate(invite)
	organizer, _ := itip.Organizer(invite)
	if err != nil || method != itip.MethodRequest || iuid != uid || organizer == self || !invited(invite, self) {
		return nil, "", itip.ErrInvalid
	}
	out := ical.NewCalendar()
	out.Props.SetText(ical.PropVersion, "2.0")
	out.Props.SetText(ical.PropProductID, "-//Busnes//KyCalendar//EN")
	out.Props.SetText(ical.PropMethod, itip.MethodReply)
	now := s.now().UTC()
	_, err = calendar.Master(invite)
	series := err == nil
	for _, ev := range invite.Children {
		if ev.Name != ical.CompEvent {
			continue
		}
		rid := ""
		if p := ev.Props.Get(ical.PropRecurrenceID); p != nil {
			rid = p.Value
		}
		if recurrenceID != "" && rid != recurrenceID || recurrenceID == "" && rid != "" && series {
			continue
		}
		c := ical.NewComponent(ical.CompEvent)
		for _, name := range replyProps {
			if props := ev.Props[name]; len(props) > 0 {
				c.Props[name] = props
			}
		}
		c.Props.SetDateTime(ical.PropDateTimeStamp, now)
		att := ical.NewProp(ical.PropAttendee)
		att.Value = string(self)
		att.Params.Set("PARTSTAT", partstat)
		c.Props.Add(att)
		out.Children = append(out.Children, c)
	}
	if len(out.Children) == 0 {
		return nil, "", itip.ErrInvalid
	}
	raw, err := encodeCal(out)
	if err != nil || skeleton.ValidateV2(raw) != nil {
		return nil, "", itip.ErrInvalid
	}
	return raw, organizer, nil
}

// replyProps are the only properties of an invitation a server-written answer repeats; the rest
// (RRULE lists, X- properties) are the inviter's to size, and the answer is charged to the invitee.
var replyProps = []string{ical.PropUID, ical.PropRecurrenceID, ical.PropSequence, ical.PropDateTimeStart,
	ical.PropDateTimeEnd, ical.PropDuration, ical.PropOrganizer}

// fileReply puts u's skeleton-only REPLY in the organizer's scheduling inbox when the organizer
// is in u's org, or, when external is set, queues it for KyPost to an organizer outside.
func (s *Scheduler) fileReply(ctx context.Context, u *store.User, organizer itip.Address, uid, rid string, reply []byte, messageID string, external bool) error {
	org := store.OrgOf(u)
	ou, err := s.Store.Users().CalendarUser(ctx, org, organizer.Email())
	if err == nil {
		if store.OrgOf(ou) != org {
			return itip.ErrInvalid
		}
		return s.Store.E2EE().PutSchedulingInbox(ctx, org, &store.SchedulingInboxItem{ID: "inb_" + uuid.NewString(), UserID: ou.ID,
			SenderID: u.ID, Method: itip.MethodReply, UID: uid, RecurrenceID: rid, MessageID: messageID, Skeleton: reply, Provenance: "mail"})
	}
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if !external {
		return nil
	}
	exp := s.now().UTC().Add(store.E2EEOutboxTTL)
	return s.Store.E2EE().SubmitSealedOutbox(ctx, org, &store.OutboxMessage{ID: "out_" + uuid.NewString(),
		DedupeKey: u.ID + "/" + messageID, SenderID: u.ID, Method: itip.MethodReply, Recipient: string(organizer),
		Body: reply, SkeletonOnly: true, ExpiresAt: &exp, NextAttempt: s.now().UTC()}, s.Limits)
}

// autoTentativeSealed answers a delivered envelope REQUEST TENTATIVE for a recipient whose
// out-of-office period with automatic answers runs: a skeleton-only REPLY to the organizer's
// scheduling inbox, with no server-written comment (EE8).
func (s *Scheduler) autoTentativeSealed(ctx context.Context, recipient *store.User, item *store.SchedulingInboxItem) {
	if item.Method != itip.MethodRequest || item.RecurrenceID != "" || !s.autoTentativeDue(ctx, recipient) {
		return
	}
	invite, err := itip.Decode(item.Skeleton)
	if err != nil {
		return
	}
	reply, organizer, err := s.skeletonReply(ctx, recipient, item.UID, "", "TENTATIVE", invite)
	if err != nil {
		return
	}
	_ = s.fileReply(ctx, recipient, organizer, item.UID, "", reply, "ooo-"+item.MessageID, false) // best effort
}

// outOfOfficeSkeleton is the hosted out-of-office event: times, TRANSP:OPAQUE and the
// out-of-office marker, no summary; clients label it.
func outOfOfficeSkeleton(cal *ical.Calendar) {
	for _, ev := range cal.Children {
		ev.Props.Del(ical.PropSummary)
		ev.Props.Del("X-MICROSOFT-CDO-BUSYSTATUS")
	}
}

// writeSkeleton writes a server-made, skeleton-only object (hosted mode): it passes EE3's
// allowlist, carries no sealed part, and is stored as skeleton-only.
func (s *Scheduler) writeSkeleton(ctx context.Context, c *store.Calendar, name string, cal *ical.Calendar, ifMatch string, create bool, writer string) error {
	raw, err := encodeCal(cal)
	if err != nil {
		return err
	}
	if skeleton.ValidateV2(raw) != nil {
		return errPermanent{"not_a_skeleton"}
	}
	o, err := Prepare(c.ID, name, cal, raw)
	if err != nil {
		return err
	}
	o.SkeletonOnly, o.WriterID = true, writer
	return store.RetryStorageRefresh(ctx, func() error {
		attempt := *o
		_, err := s.Store.Calendars().PutObjectPlanned(ctx, &attempt, ifMatch, create, s.Limits, nil)
		return err
	})
}
