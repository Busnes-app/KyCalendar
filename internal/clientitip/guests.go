package clientitip

import (
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// The organizer's half of an event with guests on a hosted server: one event or a whole series, colleagues
// (Env.Colleagues) and people outside (Env.Outside, outside.go). Everything here is planned before anything is sealed; the caller sends the event
// and the messages in one request.

// MaxGuestText bounds what one guest is sent, unsealed, so that a full guest list fits one request.
const MaxGuestText = 40 << 10

var (
	ErrTooManyGuests = errors.New("clientitip: too many guests")
	ErrTextTooLong   = errors.New("clientitip: the event's text is too long to send to guests")
	// ErrRepeats is a series that repeats, or whose single dates were changed, in a way nobody is invited to
	// (calendar.ShareableSeries).
	ErrRepeats = errors.New("clientitip: this repeating event can't have guests")
	// ErrEnded is a change of a meeting that was called off: it can only be copied or removed.
	ErrEnded = errors.New("clientitip: the event was cancelled")
	// ErrNoGuests is a change of an event that has no guests and had none: an ordinary write.
	// ponytail: a cancellation that failed can't be sent again to the only guest an event had; the server would
	// have to take a write about somebody removed before.
	ErrNoGuests = errors.New("clientitip: the event has no guests")
)

// GuestEdit is one change of the account's own event.
type GuestEdit struct {
	Old []byte // the event as stored; nil for a new one
	New []byte // the event as edited; nil calls the meeting off
	// Guests is everyone invited from now on. The others who were are told that they no longer are.
	Guests  []string
	NotTold []string // left out by the organizer's own choice, removed guests included
	State   skeleton.State
}

// Untold is one person deliberately not told. MessageID names the entry in the delivery states.
type Untold struct{ Address, MessageID string }

// GuestPlan is a change ready to seal and send.
type GuestPlan struct {
	Object   []byte
	State    skeleton.State
	Messages []Message
	NotTold  []Untold
	// Unchanged: nothing in it is new to a guest, so nobody has to be told.
	Unchanged bool
	NotSetUp  []string // told the times only
	// Refused can't be sent to: their security key changed. With any, nothing else is planned.
	Refused []string
	// Mail is what people outside would get that the organizer hasn't approved (Env.Approved). With any,
	// nothing else is planned.
	Mail []MailPreview
}

// PlanGuests plans a change of an event with guests, and says for every guest, before and after it,
// what they are told.
func (e *Env) PlanGuests(ed GuestEdit) (*GuestPlan, error) {
	self, ok := itip.ParseAddress(e.Address)
	if !ok {
		return nil, ErrPlan
	}
	old, err := e.ownEvent(ed.Old, self)
	if err != nil {
		return nil, err
	}
	if old != nil && itip.Shared(old) && itip.Ended(old) {
		return nil, ErrEnded
	}
	var next *ical.Calendar
	if ed.New == nil {
		if old == nil {
			return nil, ErrPlan
		}
		next, _ = decodeCal(ed.Old)
		setText(next, ical.PropStatus, "CANCELLED")
	} else {
		if next, err = e.ownEvent(ed.New, self); err != nil {
			return nil, err
		}
		var want []itip.Address
		for _, g := range ed.Guests {
			a, ok := itip.ParseAddress(normalize(g))
			if !ok {
				return nil, ErrPlan
			}
			if a != self && !slices.Contains(want, a) {
				want = append(want, a)
			}
		}
		if len(want) > itip.MaxGuests {
			return nil, ErrTooManyGuests
		}
		if err := itip.SetAttendees(next, self, want); err != nil {
			return nil, ErrPlan
		}
	}
	if !itip.Shared(next) && (old == nil || !itip.Shared(old)) {
		return nil, ErrNoGuests
	}
	version := max(1, itip.Sequence(next)) // 0 is for not known (skeleton.GuestState.Invited)
	if old != nil {
		version = max(version, itip.Sequence(old)+1)
	}
	setSequence(next, version) // one for the series and all its dates, whichever of them was edited
	seq := uint64(version)
	plan := &GuestPlan{State: ed.State.Clone()}
	askAgain(&plan.State, old, next, seq, self)
	in := plan.State.Instance("") // no date is added from here on: that would move it
	after, err := itip.Guests(next)
	if err != nil {
		return nil, ErrPlan
	}
	var before []itip.Address
	if old != nil {
		before, _ = itip.Guests(old)
	}
	about := slices.Compact(slices.Sorted(slices.Values(slices.Concat(before, after))))
	var notTold []itip.Address
	for _, s := range ed.NotTold {
		a, ok := itip.ParseAddress(normalize(s))
		if !ok || (a != self && !slices.Contains(about, a)) {
			return nil, ErrPlan // it leaves out nobody: whoever was meant would be told
		}
		notTold = append(notTold, a)
	}
	// Whoever was removed and knows it is done with.
	in.Guests = slices.DeleteFunc(in.Guests, func(g skeleton.GuestState) bool {
		n := g.Newest()
		return g.Removed && (n == nil || (n.Cancel && n.Arrived)) && !slices.Contains(about, itip.Address(g.Address))
	})
	for _, a := range about {
		in.Guest(string(a)) // before any is pointed to: adding one moves them
	}
	var tell []guestMessage
	for _, a := range about {
		g := in.Guest(string(a))
		if invited := slices.Contains(after, a); invited == g.Removed {
			if g.Answer != nil {
				g.Earlier, g.Answer = g.Answer, nil // removed, or invited anew
			}
			plan.State.Uninvited(g.Address)
			if g.Removed = !invited; invited {
				g.Versions = nil // starts over: nothing sent before can make an old answer count
			}
		}
		off := g.Removed || ed.New == nil
		// Someone who never heard of the event needs no cancellation.
		if slices.Contains(notTold, a) || (off && g.Newest() == nil) {
			id, err := NewMessageID()
			if err != nil {
				return nil, err
			}
			plan.NotTold = append(plan.NotTold, Untold{g.Address, id})
			continue
		}
		tell = append(tell, guestMessage{g, off})
	}
	if err := e.tell(plan, in, next, tell); err != nil {
		return nil, err
	}
	plan.Object, err = encodeCal(next)
	return plan, err
}

// askAgain puts back to no answer, in next and in st, what a change makes a question again: the series when its
// own times or place changed, a single date when that date did. It forgets the dates that are gone.
func askAgain(st *skeleton.State, old, next *ical.Calendar, seq uint64, self itip.Address) {
	if old == nil || itip.Ended(next) {
		st.Instance("").Moved = seq
		for _, rid := range itip.Dates(next) {
			itip.AskAgain(next, rid, self)
		}
		return
	}
	for rid, there := range itip.DatesMoved(old, next, st.Dates()...) {
		if !there {
			st.DateGone(rid)
			continue
		}
		st.DateMoved(rid, seq)
		itip.AskAgain(next, rid, self)
	}
	if itip.SeriesMoved(old, next) {
		since := max(1, st.Instance("").Moved)
		for _, rid := range itip.Dates(next) {
			// Not moved with the series: until now it went without saying since when that date is what it is.
			if in := st.Instance(rid); in.Moved == 0 {
				in.Moved = since
			}
		}
		st.Instance("").Moved = seq
		itip.AskAgain(next, "", self)
	}
}

// Remind sends guests the event as it is now once more: a message that failed or expired, one that
// was held back, or the details for somebody who had no key. The event itself doesn't change.
func (e *Env) Remind(object []byte, state skeleton.State, to []string) (*GuestPlan, error) {
	self, ok := itip.ParseAddress(e.Address)
	if !ok || len(to) == 0 {
		return nil, ErrPlan
	}
	cal, err := e.ownEvent(object, self)
	if err != nil {
		return nil, err
	}
	if cal == nil {
		return nil, ErrPlan
	}
	if !itip.Shared(cal) {
		return nil, ErrNoGuests
	}
	invited, err := itip.Guests(cal)
	if err != nil {
		return nil, ErrPlan
	}
	plan := &GuestPlan{Object: object, State: state.Clone(), Unchanged: true}
	in := plan.State.Instance("")
	for _, t := range to {
		in.Guest(normalize(t)) // before any is pointed to: adding one moves them
	}
	var tell []guestMessage
	for _, t := range to {
		g := in.Guest(normalize(t))
		if !g.Removed && !slices.Contains(invited, itip.Address(g.Address)) || slices.ContainsFunc(tell, func(m guestMessage) bool { return m.guest.Address == g.Address }) {
			return nil, ErrPlan
		}
		tell = append(tell, guestMessage{g, g.Removed || itip.Ended(cal)})
	}
	return plan, e.tell(plan, in, cal, tell)
}

type guestMessage struct {
	guest  *skeleton.GuestState
	cancel bool
}

// tell seals next for each guest and records it as the version they were sent last. When one can't
// be sent to, plan names them and nothing is sealed.
func (e *Env) tell(plan *GuestPlan, in *skeleton.InstanceState, next *ical.Calendar, to []guestMessage) error {
	addrs := make([]string, len(to))
	for i, m := range to {
		addrs[i] = m.guest.Address
	}
	recipients, err := e.recipients(plan, addrs...)
	if err != nil || len(plan.Refused) > 0 || len(to) == 0 {
		return err
	}
	now := skeleton.NextDTStamp(e.now(), in.Sent)
	pair := skeleton.Pair{Sequence: uint64(itip.Sequence(next)), DTStamp: now}
	uid := uidOf(next)
	mails := map[int]*Message{}
	for i, m := range to {
		if recipients[i].Class != External {
			continue
		}
		method := itip.MethodRequest
		if m.cancel {
			method = itip.MethodCancel
		}
		msg, p, err := e.mail(recipients[i], next, method, m, pair)
		if err != nil {
			return err
		}
		if mails[i] = msg; msg == nil {
			plan.Mail = append(plan.Mail, *p)
		}
	}
	if len(plan.Mail) > 0 {
		return nil
	}
	for i, m := range to {
		method, v := itip.MethodRequest, skeleton.GuestVersion{Sequence: pair.Sequence, Since: in.Moved}
		switch n := m.guest.Newest(); {
		case m.cancel:
			method, v.Since, v.Cancel = itip.MethodCancel, pair.Sequence, true
		case n == nil || n.Cancel:
			v.Since = pair.Sequence // invited (again) with this version: nothing said before is an answer to it
		default:
			v.Since = max(v.Since, n.Since)
		}
		if msg := mails[i]; msg != nil {
			v.MessageID, m.guest.Told = msg.MessageID, skeleton.ToldOutside
			m.guest.Sent(v)
			plan.Messages = append(plan.Messages, *msg)
			continue
		}
		raw, err := encodeCal(e.forGuest(next, method, m.guest.Address, pair))
		if err != nil {
			return err
		}
		sk, base, err := skeleton.SplitV2(raw, skeleton.Signed(e.Account))
		if err != nil {
			return ErrPlan
		}
		content, err := skeleton.EncodeBase(base, 0)
		if err != nil || len(content) > MaxGuestText {
			return ErrTextTooLong
		}
		msg, err := e.envelope(recipients[i], method, uid, "", pair, sk, content, "")
		if err != nil {
			return err
		}
		if v.TimesOnly = msg.Kind == KindSkeletonOnly; v.TimesOnly {
			plan.NotSetUp = append(plan.NotSetUp, m.guest.Address)
		}
		v.MessageID, m.guest.Told = msg.MessageID, skeleton.ToldInside
		m.guest.Sent(v)
		plan.Messages = append(plan.Messages, *msg)
	}
	in.Sent = &pair
	return nil
}

// recipients classifies to, all or none: with anybody in plan.Refused nothing may be sealed.
func (e *Env) recipients(plan *GuestPlan, to ...string) (out []Recipient, err error) {
	if e.Meet != nil && len(to) > 0 {
		if plan.Refused, err = e.Meet(to); err != nil || len(plan.Refused) > 0 {
			return nil, err
		}
	}
	for _, a := range to {
		r := e.Classify(a)
		if r.Class == Refused {
			plan.Refused = append(plan.Refused, r.Address)
		}
		out = append(out, r)
	}
	return out, nil
}

// guestProps are what a guest gets of an event. Anything else is the organizer's own: alarms,
// categories, where an import came from.
var guestProps = map[string]bool{ical.PropUID: true, ical.PropSequence: true, ical.PropDateTimeStart: true, ical.PropDateTimeEnd: true,
	ical.PropDuration: true, ical.PropStatus: true, ical.PropTransparency: true, ical.PropSummary: true, ical.PropDescription: true,
	ical.PropLocation: true, ical.PropURL: true, "CONFERENCE": true, ical.PropOrganizer: true, ical.PropAttendee: true,
	ical.PropRecurrenceRule: true, ical.PropExceptionDates: true, ical.PropRecurrenceID: true}

var guestParams = map[string]bool{ical.ParamParticipationStatus: true, ical.ParamRole: true, ical.ParamRSVP: true,
	ical.ParamCommonName: true, ical.ParamCalendarUserType: true}

var timeParams = map[string]bool{ical.ParamTimezoneID: true, ical.ParamValue: true}

// zoneProps are what a guest gets of a time zone and its rules.
var zoneProps = map[string]bool{ical.PropTimezoneID: true, ical.PropDateTimeStart: true, ical.PropTimezoneOffsetFrom: true,
	ical.PropTimezoneOffsetTo: true, ical.PropRecurrenceRule: true, ical.PropRecurrenceDates: true}

// onlyProps is c without its children and with only the properties in allow, and of their parameters those
// that say how a value is read, and who somebody is.
func onlyProps(c *ical.Component, allow map[string]bool) *ical.Component {
	out := ical.NewComponent(c.Name)
	for name, ps := range c.Props {
		if !allow[name] {
			continue
		}
		params := timeParams
		if name == ical.PropOrganizer || name == ical.PropAttendee {
			params = guestParams
		}
		for _, p := range ps {
			q := ical.Prop{Name: p.Name, Value: p.Value, Params: ical.Params{}}
			for k, vs := range p.Params {
				if params[k] {
					q.Params[k] = slices.Clone(vs)
				}
			}
			out.Props[name] = append(out.Props[name], q)
		}
	}
	return out
}

// onlyGuestProps is cal's event with only guestProps, and the time zones it names.
func onlyGuestProps(cal *ical.Calendar) *ical.Calendar { return onlyProperties(cal, guestProps) }

func onlyProperties(cal *ical.Calendar, allow map[string]bool) *ical.Calendar {
	out := ical.NewCalendar()
	out.Props.SetText(ical.PropVersion, "2.0")
	out.Props.SetText(ical.PropProductID, "-//KyCalendar//Calendar//EN")
	zones := map[string]bool{}
	for _, c := range events(cal) {
		ev := onlyProps(c, allow)
		for _, ps := range ev.Props {
			for _, p := range ps {
				zones[p.Params.Get(ical.ParamTimezoneID)] = true
			}
		}
		out.Children = append(out.Children, ev)
	}
	for _, c := range cal.Children {
		id := c.Props.Get(ical.PropTimezoneID)
		if c.Name != ical.CompTimezone || id == nil || id.Value == "" || !zones[id.Value] {
			continue
		}
		zones[id.Value] = false // once
		z := onlyProps(c, zoneProps)
		for _, rule := range c.Children {
			if rule.Name == ical.CompTimezoneStandard || rule.Name == ical.CompTimezoneDaylight {
				z.Children = append(z.Children, onlyProps(rule, zoneProps))
			}
		}
		out.Children = append(out.Children, z)
	}
	return out
}

// forGuest is the message to address about cal. A CANCEL names only them and carries no text: their
// copy has it, and the others are none of their business any more.
func (e *Env) forGuest(cal *ical.Calendar, method, address string, pair skeleton.Pair) *ical.Calendar {
	out := onlyGuestProps(cal)
	out.Props.SetText(ical.PropMethod, method)
	for _, ev := range events(out) {
		ev.Props.SetDateTime(ical.PropDateTimeStamp, pair.DTStamp)
		if method != itip.MethodCancel {
			continue
		}
		for _, name := range []string{ical.PropSummary, ical.PropDescription, ical.PropLocation, ical.PropURL, "CONFERENCE", ical.PropAttendee} {
			ev.Props.Del(name)
		}
		p := ical.NewProp(ical.PropAttendee)
		p.Value = address
		ev.Props.Set(p)
		if ev.Props.Get(ical.PropOrganizer) == nil { // the last guest is gone, and it is no meeting any more
			p := ical.NewProp(ical.PropOrganizer)
			p.Value = e.Address
			ev.Props.Set(p)
		}
		ev.Props.SetText(ical.PropStatus, "CANCELLED")
	}
	return out
}

// ownEvent decodes one event, with all its dates, that self organizes or that has no organizer; nil for none.
func (e *Env) ownEvent(raw []byte, self itip.Address) (*ical.Calendar, error) {
	if raw == nil {
		return nil, nil
	}
	cal, err := wholeEvent(raw)
	if err != nil {
		return nil, err
	}
	if org, ok := itip.Organizer(cal); ok && org != self {
		return nil, ErrPlan
	}
	return cal, nil
}

// wholeEvent decodes one event with all its dates, the changed ones too: every message carries them all, so a
// lost or late one can't leave anybody with half a series.
func wholeEvent(raw []byte) (*ical.Calendar, error) {
	cal, err := itip.Decode(raw)
	if err != nil {
		return nil, ErrPlan
	}
	n, whole := 0, 0
	for _, c := range cal.Children {
		if c.Name == ical.CompEvent {
			if n++; c.Props.Get(ical.PropRecurrenceID) == nil {
				whole++
			}
		} else if c.Name != ical.CompTimezone {
			return nil, ErrPlan
		}
	}
	if n == 0 || whole > 1 || uidOf(cal) == "" {
		return nil, ErrPlan
	}
	if !calendar.ShareableSeries(cal) {
		return nil, ErrRepeats
	}
	return cal, nil
}

// dateKey is date rid of cal's series as calendar.Expand names it, "" for one the series doesn't have (any more).
func dateKey(cal *ical.Calendar, rid string) string {
	c, err := calendar.Date(cal, rid)
	if err != nil {
		return ""
	}
	key, _ := calendar.OccurrenceKey(cal, c.Props.Get(ical.PropRecurrenceID))
	return key
}

func setText(cal *ical.Calendar, name, value string) {
	for _, ev := range events(cal) {
		ev.Props.SetText(name, value)
	}
}

func setSequence(cal *ical.Calendar, n int) {
	for _, ev := range events(cal) {
		p := ical.NewProp(ical.PropSequence) // SetText would mark the integer VALUE=TEXT
		p.Value = strconv.Itoa(n)
		ev.Props.Set(p)
	}
}

// Settle records in state what the server says became of messages: delivered to the guest's
// calendar, or never going to be.
func Settle(state skeleton.State, delivered, failed []string) skeleton.State {
	out := state.Clone()
	for i := range out {
		for j := range out[i].Guests {
			out[i].Guests[j].Settle(delivered, failed)
		}
	}
	return out
}

// How far behind the event a guest is.
const (
	BehindNever   = "never"   // told nothing
	BehindRemoved = "removed" // doesn't know that they are no longer invited
	BehindTime    = "time"    // doesn't know when or where it is now
	BehindText    = "text"    // knows when and where, not the rest
)

// GuestView is one guest as the organizer sees them.
type GuestView struct {
	Address     string `json:"address"`
	Answer      string `json:"answer,omitempty"`        // PARTSTAT, "" for none yet
	AnswerBy    string `json:"answer_by,omitempty"`     // a skeleton.Answer… source
	AnswerIsOld bool   `json:"answer_is_old,omitempty"` // given to an earlier time or place
	Earlier     string `json:"earlier,omitempty"`       // the last answer that doesn't count
	EarlierBy   string `json:"earlier_by,omitempty"`    //
	MessageID   string `json:"message_id,omitempty"`    // of the last message, for its delivery state
	Delivered   bool   `json:"delivered,omitempty"`     //
	TimesOnly   bool   `json:"times_only,omitempty"`    //
	Removed     bool   `json:"removed,omitempty"`       //
	Told        string `json:"told,omitempty"`          // a skeleton.Told… way, "" for never
	Behind      string `json:"behind,omitempty"`        //
	// Dates are the single dates of a series for which something else is known than Answer.
	Dates []DateAnswer `json:"dates,omitempty"`
}

// DateAnswer is a guest's answer for one date of a series, without one when they are asked again since that date
// was changed.
type DateAnswer struct {
	Date        string `json:"date"` // as calendar.Expand names it
	Answer      string `json:"answer,omitempty"`
	AnswerBy    string `json:"answer_by,omitempty"`
	AnswerIsOld bool   `json:"answer_is_old,omitempty"`
	Earlier     string `json:"earlier,omitempty"`
	EarlierBy   string `json:"earlier_by,omitempty"`
}

// Guests lists the guests of the account's own event. An answer comes from the sealed state: what
// the readable part says is the server's word.
func Guests(object []byte, state skeleton.State) ([]GuestView, error) {
	cal, err := itip.Decode(object)
	if err != nil {
		return nil, ErrPlan
	}
	invited, _ := itip.Guests(cal)
	st := state.Clone()
	in := st.Instance("")
	for _, a := range invited {
		in.Guest(string(a))
	}
	seq := uint64(itip.Sequence(cal))
	moved, dates := in.Moved, map[string]string{} // the last change of any time or place; RECURRENCE-ID to key
	for _, d := range st {
		moved = max(moved, d.Moved)
		if d.RecurrenceID != "" {
			dates[d.RecurrenceID] = dateKey(cal, d.RecurrenceID)
		}
	}
	out := make([]GuestView, 0, len(in.Guests))
	for _, g := range in.Guests {
		v := GuestView{Address: strings.TrimPrefix(g.Address, "mailto:"), Removed: g.Removed, Told: g.Told}
		n, since := g.Newest(), in.Moved
		if n != nil {
			since = max(since, n.Since)
		}
		if g.Answer != nil {
			v.Answer, v.AnswerBy, v.AnswerIsOld = g.Answer.PartStat, g.Answer.By, g.Answer.Sequence < since
		}
		if g.Earlier != nil {
			v.Earlier, v.EarlierBy = g.Earlier.PartStat, g.Earlier.By
		}
		switch {
		case n == nil:
			v.Behind = BehindNever
		case g.Removed && !n.Cancel:
			v.Behind = BehindRemoved
		case g.Removed:
		case n.Sequence < moved:
			v.Behind = BehindTime
		case n.Sequence < seq:
			v.Behind = BehindText
		}
		if n != nil {
			v.MessageID, v.Delivered, v.TimesOnly = n.MessageID, n.Arrived, n.TimesOnly
		}
		for rid, key := range dates {
			counts, earlier, apart := st.AnswerOn(rid, g.Address)
			if key == "" || !apart || g.Removed {
				continue
			}
			d := DateAnswer{Date: key}
			if counts != nil {
				d.Answer, d.AnswerBy, d.AnswerIsOld = counts.PartStat, counts.By, counts == g.Answer && v.AnswerIsOld
			}
			if earlier != nil {
				d.Earlier, d.EarlierBy = earlier.PartStat, earlier.By
			}
			v.Dates = append(v.Dates, d)
		}
		slices.SortFunc(v.Dates, func(a, b DateAnswer) int { return strings.Compare(a.Date, b.Date) })
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b GuestView) int { return strings.Compare(a.Address, b.Address) })
	return out, nil
}
