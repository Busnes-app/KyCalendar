package scheduling

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// FreeBusyType classifies a busy period.
type FreeBusyType string

const (
	FreeBusy          FreeBusyType = "BUSY"
	FreeBusyTentative FreeBusyType = "BUSY-TENTATIVE"
)

// FreeBusyPeriod is one busy span in [Start, End).
type FreeBusyPeriod struct {
	Start, End time.Time
	Type       FreeBusyType
}

// Free/busy expansion bounds per request.
const (
	MaxFreeBusyPeople    = 50
	MaxFreeBusyRange     = 62 * 24 * time.Hour
	maxFreeBusyInstances = 5000
	maxFreeBusyTime      = 2 * time.Second
	// maxFreeBusySkeleton bounds an inbox skeleton free/busy reads: times, organizer and
	// attendees fit well within it, and a larger one counts once a client files it.
	maxFreeBusySkeleton = 64 << 10
)

// ErrFreeBusyTooBig is returned when a free/busy request exceeds expansion bounds.
var ErrFreeBusyTooBig = errors.New("scheduling: free-busy range too large: ask for a shorter one")

// PersonalBusy is u's busy times in [start, end) from their personal, non-subscribed event
// calendars and from the invitations in their scheduling inbox that no device has filed yet
// (E2EE EE23: free/busy works before any of the account's devices is online), bounded by
// maxFreeBusyInstances and maxFreeBusyTime (ErrFreeBusyTooBig past it).
//
// On a hosted server u's own answer decides how a meeting of someone else counts (countAnswer), and a
// meeting u removed blocks nothing, whatever newer invitation to it waits in the inbox.
func PersonalBusy(ctx context.Context, st store.Store, u *store.User, hosted bool, start, end, begun time.Time) ([]FreeBusyPeriod, error) {
	own, err := st.Calendars().ListCalendarsByOwner(ctx, ownerUser, u.ID)
	if err != nil {
		return nil, err
	}
	var cals []*store.Calendar
	for _, c := range own {
		if !c.Subscribed && c.Holds(ical.CompEvent) {
			cals = append(cals, c)
		}
	}
	// A copy is bound to its organizer (EE8). stored is, per UID the inbox names, each organizer
	// of a copy the account holds, whatever its time, with that copy's newest (SEQUENCE, DTSTAMP).
	uids, err := st.E2EE().InboxUIDs(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	stored := map[string]map[string]msgPair{}
	removed := map[uidOrganizer]bool{}
	self, _ := emailAddress(u)
	if !hosted {
		self = ""
	}
	if len(uids) > 0 && len(cals) > 0 {
		ids := make([]string, len(cals))
		for i, c := range cals {
			ids[i] = c.ID
		}
		held, err := st.Calendars().HeldSkeletons(ctx, ids, uids)
		if err != nil {
			return nil, err
		}
		for _, o := range held {
			if time.Since(begun) > maxFreeBusyTime {
				return nil, ErrFreeBusyTooBig
			}
			cal, err := ical.NewDecoder(bytes.NewReader(o.Data)).Decode()
			if err != nil {
				continue // busyIn reports a stored object that doesn't parse
			}
			org := OrganizerOf(cal)
			if hosted && itip.Mark(cal) {
				removed[uidOrganizer{o.UID, org}] = true
			}
			if stored[o.UID] == nil {
				stored[o.UID] = map[string]msgPair{}
			}
			if p, cur := pairOf(cal), stored[o.UID]; !holds(stored, o.UID, org) || cur[org].less(p) {
				cur[org] = p
			}
		}
	}
	// Mail is a new invitation until the account files it, as plaintext mail stays pending: it is
	// read only for a meeting the account holds, and below counts only from that copy's organizer,
	// so an outside sender can't mark anyone busy or make free/busy read what it sends.
	mailUIDs := make([]string, 0, len(stored))
	for uid := range stored {
		mailUIDs = append(mailUIDs, uid)
	}
	inbox, err := st.E2EE().InboxSkeletons(ctx, u.ID, mailUIDs, maxFreeBusySkeleton)
	if err != nil {
		return nil, err
	}
	parsed, err := parseInbox(inbox, begun)
	if err != nil {
		return nil, err
	}
	latest := latestInbox(parsed)
	// Only a message from the stored copy's ORGANIZER supersedes it, and a copy at least as new as
	// the latest message already has it (filed).
	for k, in := range latest {
		if p, ok := stored[k.uid][k.organizer]; ok && !p.less(in.pair) {
			in.filed = true
		}
	}
	keep := func(o *store.CalendarObject, cal *ical.Calendar) bool {
		org := OrganizerOf(cal)
		in, ok := latest[uidOrganizer{o.UID, org}]
		return !ok || org == "" || !pairOf(cal).less(in.pair)
	}
	out, err := busyIn(ctx, st, cals, start, end, begun, self, keep)
	if err != nil {
		return nil, err
	}
	for _, p := range parsed {
		if time.Since(begun) > maxFreeBusyTime {
			return nil, ErrFreeBusyTooBig
		}
		it, cal, org := p.item, p.cal, p.organizer
		if it.Method != "REQUEST" {
			continue
		}
		if _, ok := stored[it.UID]; org == "" || !mailFromOrganizer(it, org) || (ok && !holds(stored, it.UID, org)) {
			continue // no single ORGANIZER, or another organizer's message for a stored copy's UID
		}
		in := latest[uidOrganizer{it.UID, org}]
		if in != nil && (in.filed || in.cancel || (it.RecurrenceID == "" && in.item != it.ID)) {
			continue // filed, cancelled, or superseded by a later message for the series
		}
		if removed[uidOrganizer{it.UID, org}] {
			continue // it asks again; the time is free until u says yes
		}
		if hosted && whole(cal) != nil {
			continue // no browser of u's opens it, and its dates could be more than can be counted
		}
		countAnswer(cal, self, false)
		if out, err = appendBusy(out, cal, start, end); err != nil {
			return nil, err
		}
	}
	sortBusy(out)
	return out, nil
}

// msgPair is an iTIP message's (SEQUENCE, DTSTAMP): RFC 5546's order.
type msgPair struct {
	seq   int
	stamp string // UTC basic format, so it orders as a string
}

func (a msgPair) less(b msgPair) bool { return a.seq < b.seq || (a.seq == b.seq && a.stamp < b.stamp) }

// pairOf is the highest (SEQUENCE, DTSTAMP) among cal's events.
func pairOf(cal *ical.Calendar) msgPair {
	var p msgPair
	for _, ev := range cal.Children {
		if ev.Name != ical.CompEvent {
			continue
		}
		q := msgPair{}
		if v := ev.Props.Get(ical.PropSequence); v != nil {
			q.seq, _ = strconv.Atoi(v.Value)
		}
		if v := ev.Props.Get(ical.PropDateTimeStamp); v != nil {
			q.stamp = v.Value
		}
		if p.less(q) {
			p = q
		}
	}
	return p
}

// uidOrganizer keys an inbox message by the event it is for: a UID and its ORGANIZER.
type uidOrganizer struct{ uid, organizer string }

// OrganizerOf is cal's one ORGANIZER across its VEVENTs, normalized for account lookup: "" for
// none or more than one, which a client refuses (EE8), so such a message counts for nothing.
func OrganizerOf(cal *ical.Calendar) string {
	org := ""
	for _, ev := range cal.Children {
		if ev.Name != ical.CompEvent {
			continue
		}
		p := ev.Props.Get(ical.PropOrganizer)
		if p == nil {
			return ""
		}
		a, ok := itip.ParseAddress(p.Value)
		if !ok || (org != "" && string(a) != org) {
			return ""
		}
		org = string(a)
	}
	return org
}

// mailFromOrganizer reports whether an inbox item may speak for organizer: always for a client
// envelope (its sender was bound to ORGANIZER at submit), and for mail only when the mail's
// DKIM-aligned sender is that organizer: only an organizer speaks for their meeting.
func mailFromOrganizer(it store.SchedulingInboxItem, organizer string) bool {
	if it.MailFrom == "" {
		return true
	}
	a, ok := itip.ParseAddress("mailto:" + it.MailFrom)
	return ok && string(a) == organizer
}

// parsedItem is an inbox REQUEST or CANCEL with its skeleton decoded once, and its ORGANIZER.
type parsedItem struct {
	item      store.SchedulingInboxItem
	cal       *ical.Calendar
	organizer string
}

// parseInbox decodes each REQUEST and CANCEL skeleton once for free/busy. Other methods count
// for nothing there, and a skeleton that doesn't parse (stored ones are validated) adds nothing.
func parseInbox(items []store.SchedulingInboxItem, begun time.Time) ([]parsedItem, error) {
	out := make([]parsedItem, 0, len(items))
	for _, it := range items {
		if time.Since(begun) > maxFreeBusyTime {
			return nil, ErrFreeBusyTooBig
		}
		if it.Method != "REQUEST" && it.Method != "CANCEL" {
			continue
		}
		cal, err := ical.NewDecoder(bytes.NewReader(it.Skeleton)).Decode()
		if err != nil {
			continue
		}
		out = append(out, parsedItem{item: it, cal: cal, organizer: OrganizerOf(cal)})
	}
	return out, nil
}

// holds reports whether stored has a copy of uid from organizer.
func holds(stored map[string]map[string]msgPair, uid, organizer string) bool {
	_, ok := stored[uid][organizer]
	return ok
}

// inboxLatest is the newest whole-series message for one UID and organizer in a scheduling inbox.
type inboxLatest struct {
	item   string
	pair   msgPair
	cancel bool
	filed  bool
}

// latestInbox is, per UID and ORGANIZER, the inbox's newest whole-series REQUEST or CANCEL.
func latestInbox(items []parsedItem) map[uidOrganizer]*inboxLatest {
	out := map[uidOrganizer]*inboxLatest{}
	for _, pi := range items {
		it := pi.item
		if it.RecurrenceID != "" || (it.Method != "REQUEST" && it.Method != "CANCEL") {
			continue
		}
		k := uidOrganizer{it.UID, pi.organizer}
		if k.organizer == "" || !mailFromOrganizer(it, k.organizer) {
			continue
		}
		p := pairOf(pi.cal)
		if cur, ok := out[k]; ok && !cur.pair.less(p) {
			continue
		}
		out[k] = &inboxLatest{item: it.ID, pair: p, cancel: it.Method == "CANCEL"}
	}
	return out
}

// busyIn is the busy periods of cals' events in [start, end) that keep (nil: all) admits,
// unsorted: at most maxFreeBusyInstances in all and maxFreeBusyTime from begun, else
// ErrFreeBusyTooBig.
func busyIn(ctx context.Context, st store.Store, cals []*store.Calendar, start, end, begun time.Time, self itip.Address, keep func(*store.CalendarObject, *ical.Calendar) bool) ([]FreeBusyPeriod, error) {
	var out []FreeBusyPeriod
	for _, c := range cals {
		objs, err := st.Calendars().ListObjectsInRange(ctx, c.ID, ical.CompEvent, start.Unix(), end.Unix())
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			if time.Since(begun) > maxFreeBusyTime {
				return nil, ErrFreeBusyTooBig
			}
			cal, err := ical.NewDecoder(bytes.NewReader(o.Data)).Decode()
			if err != nil {
				return nil, fmt.Errorf("stored object %s/%s does not parse: %w", c.ID, o.Name, err)
			}
			if keep != nil && !keep(o, cal) {
				continue
			}
			countAnswer(cal, self, true)
			if out, err = appendBusy(out, cal, start, end); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// countAnswer rewrites cal, for free/busy only, by self's answer to each event somebody else
// organizes: a declined one leaves the time free, and one without a yes is tentative. Only self's own
// stored copy holds an answer: a message still in the inbox is tentative, whatever answer its sender
// wrote into it, and also if it calls itself cancelled: only a cancellation does that, and an item one
// follows isn't counted. What its sender says about the time (TRANSP:TRANSPARENT) counts only once
// there is an answer. An empty self changes nothing.
func countAnswer(cal *ical.Calendar, self itip.Address, own bool) {
	if org := OrganizerOf(cal); self == "" || org == "" || org == string(self) {
		return
	}
	for _, ev := range cal.Children {
		if ev.Name != ical.CompEvent {
			continue
		}
		answers := []string{""}
		if own {
			answers = nil
			for _, a := range itip.AttendeesOf(ev) {
				if a.Address == self {
					answers = append(answers, a.Status)
				}
			}
		}
		for _, answer := range answers {
			switch st := ev.Props.Get(ical.PropStatus); {
			case answer == "DECLINED":
				ev.Props.SetText(ical.PropTransparency, "TRANSPARENT")
			case answer != "ACCEPTED" && (!own || st == nil || !strings.EqualFold(st.Value, "CANCELLED")):
				ev.Props.SetText(ical.PropStatus, "TENTATIVE")
				if answer != "TENTATIVE" {
					ev.Props.SetText(ical.PropTransparency, "OPAQUE")
				}
			}
		}
	}
}

// appendBusy adds cal's busy periods in [start, end) to out, within maxFreeBusyInstances.
func appendBusy(out []FreeBusyPeriod, cal *ical.Calendar, start, end time.Time) ([]FreeBusyPeriod, error) {
	busy, err := calendar.BusyTimes(cal, start, end, time.UTC, maxFreeBusyInstances-len(out))
	if errors.Is(err, calendar.ErrTooManyInstances) {
		return nil, ErrFreeBusyTooBig
	}
	if err != nil {
		return nil, err
	}
	for _, bt := range busy {
		typ := FreeBusy
		if bt.Tentative {
			typ = FreeBusyTentative
		}
		out = append(out, FreeBusyPeriod{Start: bt.Start, End: bt.End, Type: typ})
	}
	return out, nil
}

// sortBusy orders periods by start, then end, then type.
func sortBusy(out []FreeBusyPeriod) {
	slices.SortFunc(out, func(a, b FreeBusyPeriod) int {
		return cmp.Or(a.Start.Compare(b.Start), a.End.Compare(b.End), cmp.Compare(a.Type, b.Type))
	})
}
