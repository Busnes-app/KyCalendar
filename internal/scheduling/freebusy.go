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

// Free/busy bounds. What waits in the inbox, which others write, has its own, well under those of the stored
// meetings, so it can't use up what those need.
const (
	MaxFreeBusyPeople    = 50
	MaxFreeBusyRange     = 62 * 24 * time.Hour
	maxFreeBusyInstances = 5000            // a person's stored meetings
	maxFreeBusyTime      = 2 * time.Second // the stored meetings of a request's people
	maxInboxInstances    = 1000            // what waits in a person's inbox
	maxInboxTime         = 500 * time.Millisecond
	// minInboxItems of the newest messages are read however little time is left: at most a few
	// milliseconds, and an inbox with only a few is never cut short on a busy server.
	minInboxItems = 20
	// maxFreeBusySkeleton bounds an inbox skeleton free/busy reads: times, organizer and
	// attendees fit well within it, and a larger one counts once a client files it.
	maxFreeBusySkeleton = 64 << 10
)

// FreeBusyBudget is the time one request has for the free/busy of all its people.
type FreeBusyBudget struct {
	people        int // still to come
	stored, inbox time.Duration
}

// NewFreeBusyBudget is the budget for a request that asks PersonalBusy about people accounts.
func NewFreeBusyBudget(people int) *FreeBusyBudget {
	return &FreeBusyBudget{people: people, stored: maxFreeBusyTime, inbox: maxInboxTime}
}

// ErrFreeBusyTooBig is returned when a free/busy request exceeds expansion bounds.
var ErrFreeBusyTooBig = errors.New("scheduling: free-busy range too large: ask for a shorter one")

// PersonalBusy is u's busy times in [start, end) from their personal, non-subscribed event
// calendars and from the invitations in their scheduling inbox that no device has filed yet
// (E2EE EE23: free/busy works before any of the account's devices is online), within b. Only the
// stored meetings can be too many (ErrFreeBusyTooBig): a message in the inbox that can't be counted,
// or for which there is no room or time, is left out and changes nothing.
//
// On a hosted server u's own answer decides how a meeting of someone else counts (countAnswer), and a
// meeting u removed blocks nothing, whatever newer invitation to it waits in the inbox.
func PersonalBusy(ctx context.Context, st store.Store, u *store.User, hosted bool, start, end time.Time, b *FreeBusyBudget) ([]FreeBusyPeriod, error) {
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
	self, _ := emailAddress(u)
	if !hosted {
		self = ""
	}
	begun := time.Now()
	share := b.inbox / time.Duration(max(b.people, 1)) // what one person leaves is there for the next ones
	b.people--
	latest, dates, err := readInbox(ctx, st, u, cals, hosted, self, start, end, begun.Add(share))
	if err != nil {
		return nil, err
	}
	b.inbox -= time.Since(begun)

	// Only a counted message from the stored copy's ORGANIZER that is newer than the copy supersedes it.
	keep := func(o *store.CalendarObject, cal *ical.Calendar) bool {
		org := OrganizerOf(cal)
		in, ok := latest[uidOrganizer{o.UID, org}]
		return !ok || org == "" || !pairOf(cal).less(in.pair)
	}
	begun = time.Now()
	out, err := busyIn(ctx, st, cals, start, end, begun.Add(b.stored), self, keep)
	b.stored -= time.Since(begun)
	if err != nil {
		return nil, err
	}
	for _, in := range latest {
		out = append(out, in.busy...)
	}
	for _, d := range dates {
		if in := latest[d.of]; in == nil || (!in.filed && !in.cancel) {
			out = append(out, d.busy...)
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

// inboxLatest is the newest whole-series message for one UID and organizer in a scheduling inbox that counts,
// with the busy times it asks for.
type inboxLatest struct {
	pair   msgPair
	cancel bool
	filed  bool // the account holds a copy at least as new
	busy   []FreeBusyPeriod
}

// inboxDate is an invitation to a single date of a series.
type inboxDate struct {
	of   uidOrganizer
	busy []FreeBusyPeriod
}

// heldCopy is what the account holds of one organizer's event: the newest message filed, and whether the
// account removed it.
type heldCopy struct {
	pair    msgPair
	removed bool
}

// readInbox is what counts of u's scheduling inbox: per UID and ORGANIZER the newest whole-series REQUEST or
// CANCEL, and the REQUESTs for single dates. It reads the newest messages first, each once, until deadline
// (minInboxItems at least), and adds at most maxInboxInstances periods. A message is left out as if it hadn't
// come, so the one before it or the stored copy goes on counting, when it doesn't parse, has no single
// ORGANIZER or comes from another one than the copy the account holds (EE8), when no browser of a hosted
// server opens it (whole), and when its times can't be read or don't fit.
func readInbox(ctx context.Context, st store.Store, u *store.User, cals []*store.Calendar, hosted bool, self itip.Address, start, end, deadline time.Time) (map[uidOrganizer]*inboxLatest, []inboxDate, error) {
	uids, err := st.E2EE().InboxUIDs(ctx, u.ID)
	if err != nil || len(uids) == 0 {
		return nil, nil, err
	}
	// The copies the account holds for the inbox's UIDs, whatever their time.
	held := map[string][][]byte{}
	if len(cals) > 0 {
		ids := make([]string, len(cals))
		for i, c := range cals {
			ids[i] = c.ID
		}
		objs, err := st.Calendars().HeldSkeletons(ctx, ids, uids)
		if err != nil {
			return nil, nil, err
		}
		for _, o := range objs {
			held[o.UID] = append(held[o.UID], o.Data)
		}
	}
	// Mail is a new invitation until the account files it, as plaintext mail stays pending: it is
	// read only for a meeting the account holds, and below counts only from that copy's organizer,
	// so an outside sender can't mark anyone busy or make free/busy read what it sends.
	mailUIDs := make([]string, 0, len(held))
	for uid := range held {
		mailUIDs = append(mailUIDs, uid)
	}
	copies := map[string]map[string]heldCopy{} // per UID and organizer, decoded when a message needs it
	latest := map[uidOrganizer]*inboxLatest{}
	var dates []inboxDate
	read, room := 0, maxInboxInstances
	err = st.E2EE().InboxSkeletons(ctx, u.ID, mailUIDs, maxFreeBusySkeleton, func(it store.SchedulingInboxItem) bool {
		if read++; read > minInboxItems && time.Now().After(deadline) {
			return false
		}
		cal, err := ical.NewDecoder(bytes.NewReader(it.Skeleton)).Decode()
		if err != nil {
			return true
		}
		org := OrganizerOf(cal)
		if org == "" || !mailFromOrganizer(it, org) {
			return true
		}
		if copies[it.UID] == nil {
			copies[it.UID] = heldCopies(held[it.UID])
		}
		have, holds := copies[it.UID][org]
		if !holds && len(copies[it.UID]) > 0 {
			return true
		}
		k, date, cancel := uidOrganizer{it.UID, org}, it.RecurrenceID != "", it.Method == "CANCEL"
		in, cur := &inboxLatest{pair: pairOf(cal), cancel: cancel}, latest[k]
		switch {
		case !cancel && hosted && whole(cal) != nil:
			return true
		case date:
			if cancel || have.removed {
				return true
			}
			cur = nil
		case cur != nil && !cur.pair.less(in.pair):
			return true
		default:
			in.filed = holds && !have.pair.less(in.pair)
		}
		free := room
		if cur != nil {
			free += len(cur.busy) // in takes its place
		}
		if !cancel && !in.filed && !have.removed { // a removed one asks again; the time is free until u says yes
			countAnswer(cal, self, false)
			if in.busy, err = busyOf(cal, start, end, free); err != nil {
				return true
			}
		}
		room = free - len(in.busy)
		if date {
			dates = append(dates, inboxDate{of: k, busy: in.busy})
		} else {
			latest[k] = in
		}
		return true
	})
	return latest, dates, err
}

// heldCopies is what the account holds of one UID, by organizer.
func heldCopies(objects [][]byte) map[string]heldCopy {
	out := map[string]heldCopy{}
	for _, data := range objects {
		cal, err := ical.NewDecoder(bytes.NewReader(data)).Decode()
		if err != nil {
			continue // busyIn reports a stored object that doesn't parse
		}
		org := OrganizerOf(cal)
		c, p := out[org], pairOf(cal)
		if c.pair.less(p) {
			c.pair = p
		}
		c.removed = c.removed || itip.Mark(cal)
		out[org] = c
	}
	return out
}

// busyIn is the busy periods of cals' events in [start, end) that keep (nil: all) admits,
// unsorted: at most maxFreeBusyInstances in all and until deadline, else
// ErrFreeBusyTooBig.
func busyIn(ctx context.Context, st store.Store, cals []*store.Calendar, start, end, deadline time.Time, self itip.Address, keep func(*store.CalendarObject, *ical.Calendar) bool) ([]FreeBusyPeriod, error) {
	var out []FreeBusyPeriod
	for _, c := range cals {
		objs, err := st.Calendars().ListObjectsInRange(ctx, c.ID, ical.CompEvent, start.Unix(), end.Unix())
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			if time.Now().After(deadline) {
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
			busy, err := busyOf(cal, start, end, maxFreeBusyInstances-len(out))
			if errors.Is(err, calendar.ErrTooManyInstances) {
				return nil, ErrFreeBusyTooBig
			}
			if err != nil {
				return nil, err
			}
			out = append(out, busy...)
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

// busyOf is cal's busy periods in [start, end), at most limit (calendar.ErrTooManyInstances).
func busyOf(cal *ical.Calendar, start, end time.Time, limit int) ([]FreeBusyPeriod, error) {
	busy, err := calendar.BusyTimes(cal, start, end, time.UTC, limit)
	if err != nil {
		return nil, err
	}
	out := make([]FreeBusyPeriod, len(busy))
	for i, bt := range busy {
		out[i] = FreeBusyPeriod{Start: bt.Start, End: bt.End, Type: FreeBusy}
		if bt.Tentative {
			out[i].Type = FreeBusyTentative
		}
	}
	return out, nil
}

// sortBusy orders periods by start, then end, then type.
func sortBusy(out []FreeBusyPeriod) {
	slices.SortFunc(out, func(a, b FreeBusyPeriod) int {
		return cmp.Or(a.Start.Compare(b.Start), a.End.Compare(b.End), cmp.Compare(a.Type, b.Type))
	})
}
