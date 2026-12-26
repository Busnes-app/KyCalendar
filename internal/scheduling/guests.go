package scheduling

import (
	"fmt"
	"slices"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/itip"
)

// GuestMessage is one message of a GuestWrite: what it says it is, and the event it carries. Calendar is
// nil for mail to somebody outside: it is sealed to KyPost, which reads and checks it.
type GuestMessage struct {
	To       itip.Address
	Method   string
	Calendar *ical.Calendar
}

// GuestWrite is one change of a hosted event with guests, with everything its writer says about who
// is told (E2EE EE8). The server reads times, people and answers, never a title: the client plans the
// messages, and Check finds the guest it forgot.
type GuestWrite struct {
	Self       itip.Address   // the writer
	Prev, Next *ical.Calendar // Prev is nil for a new event
	Messages   []GuestMessage
	NotTold    []itip.Address // left out by the writer's own choice
	Filed      string         // the method of the message from the writer's scheduling inbox it files, "" for none
	Unchanged  bool           // the organizer says that nothing changed for the guests
}

// GuestRefusal is why a GuestWrite is refused, and which people it is about.
type GuestRefusal struct {
	Code, Msg string
	Guests    []itip.Address
}

func (e *GuestRefusal) Error() string { return e.Msg }

func refuse(code, msg string, about ...itip.Address) error {
	return &GuestRefusal{Code: code, Msg: msg, Guests: about}
}

// Check checks w and returns the people it adds to the writer's own event.
//
// The organizer accounts for every guest, before and after the change, removed ones included: an
// invitation, a cancellation, or NotTold. Only a save that changes nothing a guest can see (an answer
// filed, a message sent again) may leave people out, and it says so (Unchanged), because a title or a
// text can change without anything the server reads. Anyone else changes only their own copy, and
// tells the organizer their answer or says that they don't.
func (w GuestWrite) Check() (added []itip.Address, err error) {
	if err := whole(w.Next); err != nil {
		return nil, err
	}
	if !itip.Shared(w.Next) && (w.Prev == nil || !itip.Shared(w.Prev)) {
		return nil, refuse("no_guests", "The event has no guests: save it as an ordinary event")
	}
	after, err := itip.Guests(w.Next)
	if err != nil {
		return nil, refuse("bad_guest", "A guest is listed twice or has no address")
	}
	organizer, ok := itip.Organizer(w.Next)
	if w.Prev != nil {
		if before, had := itip.Organizer(w.Prev); had {
			if (ok && before != organizer) || (!ok && before != w.Self) {
				return nil, refuse("not_organizer", "Only the organizer can change whose event this is")
			}
			organizer, ok = before, true
		}
		if eventUID(w.Prev) != eventUID(w.Next) {
			return nil, refuse("bad_event", "An event with guests keeps its UID")
		}
	}
	if !ok {
		return nil, refuse("not_organizer", "An event with guests names its organizer")
	}
	seen := map[itip.Address]bool{}
	for _, a := range w.NotTold {
		if seen[a] {
			return nil, refuse("guest_twice", "A guest is accounted for twice", a)
		}
		seen[a] = true
	}
	for _, m := range w.Messages {
		if seen[m.To] {
			return nil, refuse("guest_twice", "A guest is accounted for twice", m.To)
		}
		seen[m.To] = true
		if m.Calendar == nil {
			continue
		}
		if m.Method != itip.MethodReply { // checkAnswer reads an answer
			if err := whole(m.Calendar); err != nil {
				return nil, err
			}
		}
		if eventUID(m.Calendar) != eventUID(w.Next) {
			return nil, refuse("bad_message", "A message is about another event", m.To)
		}
	}
	if organizer != w.Self {
		return nil, w.checkAnswer(organizer)
	}
	return w.checkOrganizer(after, seen)
}

func (w GuestWrite) checkOrganizer(after []itip.Address, told map[itip.Address]bool) ([]itip.Address, error) {
	if len(after) > itip.MaxGuests {
		return nil, refuse("too_many_guests", fmt.Sprintf("An event can have at most %d guests", itip.MaxGuests))
	}
	var before []itip.Address
	if w.Prev != nil {
		before, _ = itip.Guests(w.Prev) // an unreadable line there names nobody to tell
	}
	invited := func(a itip.Address) bool { return slices.Contains(after, a) && !itip.Ended(w.Next) }
	for _, m := range w.Messages {
		want := itip.MethodCancel
		if invited(m.To) {
			want = itip.MethodRequest
		}
		// A cancellation to someone long removed is one sent again; a new event has nobody to cancel.
		if m.Method != want || m.To == w.Self || (want == itip.MethodCancel && w.Prev == nil) {
			return nil, refuse("bad_message", "A message doesn't fit the guest list", m.To)
		}
		if want == itip.MethodRequest && m.Calendar != nil && (itip.Sequence(m.Calendar) != itip.Sequence(w.Next) || itip.Significant(w.Next, m.Calendar)) {
			return nil, refuse("bad_message", "An invitation isn't for the event as saved", m.To)
		}
	}
	for _, a := range w.NotTold {
		if !slices.Contains(after, a) && !slices.Contains(before, a) {
			return nil, refuse("bad_guest", "Not a guest of this event", a)
		}
	}
	if !w.Unchanged || w.Prev == nil || itip.Sequence(w.Prev) != itip.Sequence(w.Next) || !slices.Equal(before, after) || itip.Significant(w.Prev, w.Next) {
		var missing []itip.Address
		for _, a := range slices.Compact(slices.Sorted(slices.Values(slices.Concat(before, after)))) {
			if !told[a] {
				missing = append(missing, a)
			}
		}
		if len(missing) > 0 {
			return nil, refuse("guest_missing", "Say for every guest whether they are told", missing...)
		}
	}
	return slices.DeleteFunc(after, func(a itip.Address) bool { return slices.Contains(before, a) }), nil
}

// checkAnswer checks a write to a copy of organizer's event: at most one REPLY, theirs alone, to the event
// or to one date of it, that says what the copy says there. Any other date whose answer changed has the one to
// the event. Removing the event (its mark), or calling a copy off that its organizer didn't, answers DECLINED.
func (w GuestWrite) checkAnswer(organizer itip.Address) error {
	answered := w.answered()
	if len(w.NotTold) > 0 && w.NotTold[0] != organizer {
		return refuse("bad_guest", "Only the organizer is told your answer", w.NotTold[0])
	}
	if len(w.Messages)+len(w.NotTold) > 1 {
		return refuse("bad_message", "One answer goes to the organizer alone", organizer)
	}
	for _, m := range w.Messages {
		if m.Method != itip.MethodReply || m.To != organizer {
			return refuse("not_organizer", "Only the organizer can invite people or cancel", m.To)
		}
		if m.Calendar == nil {
			return nil // the organizer is outside; KyPost reads the answer
		}
		from, err := itip.Guests(m.Calendar)
		dates := itip.Dates(m.Calendar)
		if err != nil || len(from) != 1 || from[0] != w.Self || len(dates) != 1 {
			return refuse("bad_message", "The answer sent isn't the answer saved", m.To)
		}
		said := itip.ReplyAnswer(m.Calendar.Events()[0].Component, w.Self)
		if said != w.answerOn(dates[0]) {
			return refuse("bad_message", "The answer sent isn't the answer saved", m.To)
		}
		for _, rid := range answered {
			if rid != dates[0] && (dates[0] != "" || w.answerOn(rid) != said) {
				return refuse("guest_missing", "Say whether the organizer is told your answer", organizer)
			}
		}
		return nil
	}
	if len(w.NotTold) == 0 && len(answered) > 0 {
		return refuse("guest_missing", "Say whether the organizer is told your answer", organizer)
	}
	return nil
}

// calledOff reports a copy that ends because its organizer called the event off.
func (w GuestWrite) calledOff() bool {
	return itip.Ended(w.Next) && (w.Filed == itip.MethodCancel || (w.Prev != nil && itip.Ended(w.Prev)))
}

// answerOn is the writer's answer to date rid as w saves it: no, when the writer calls the event off.
func (w GuestWrite) answerOn(rid string) string {
	if itip.Ended(w.Next) && !w.calledOff() {
		return "DECLINED"
	}
	return itip.AnswerOn(w.Next, rid, w.Self)
}

// answered are the dates (itip.Dates) w gives the writer's answer to, or changes it on. A copy that is new and
// not from the inbox is a file's, and nobody waits for it.
func (w GuestWrite) answered() []string {
	if (w.Prev == nil && w.Filed == "") || w.calledOff() {
		return nil
	}
	dates := itip.Dates(w.Next)
	if w.Prev != nil {
		dates = slices.Compact(slices.Sorted(slices.Values(slices.Concat(dates, itip.Dates(w.Prev)))))
	}
	return slices.DeleteFunc(dates, func(rid string) bool {
		is, was := w.answerOn(rid), "NEEDS-ACTION"
		if w.Prev != nil {
			was = itip.AnswerOn(w.Prev, rid, w.Self)
		}
		return is == "NEEDS-ACTION" || is == was
	})
}

// whole refuses what isn't one event with all its dates: a series goes out whole, by one rule
// (calendar.Shareable) and with the single dates changed in it, and has one guest list.
func whole(cal *ical.Calendar) error {
	events := 0
	for _, c := range cal.Children {
		switch {
		case c.Name == ical.CompTimezone:
		case c.Name != ical.CompEvent:
			return refuse("bad_event", "Only an event has guests")
		case c.Props.Get(ical.PropRecurrenceID) == nil:
			events++
		}
	}
	switch {
	case events != 1:
		return refuse("bad_event", "One event at a time")
	case !calendar.ShareableSeries(cal):
		return refuse("event_repeats", "An event with guests repeats by one rule, at most once a day and from its first date on, with dates of up to 7 days and at most 500 left out")
	case !itip.OneList(cal):
		return refuse("bad_guest", "All dates of an event have the same guests")
	}
	return nil
}

func eventUID(cal *ical.Calendar) string {
	for _, c := range cal.Children {
		if p := c.Props.Get(ical.PropUID); c.Name == ical.CompEvent && p != nil {
			return p.Value
		}
	}
	return ""
}
