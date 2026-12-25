package itip

import (
	"strings"

	"github.com/emersion/go-ical"
)

// MaxGuests is how many people one event may have besides its organizer on a hosted server
// (owner, 2026-12-23).
const MaxGuests = 25

// Guests is every attendee of cal's events but its organizer, sorted, whatever their
// SCHEDULE-AGENT. With ErrInvalid the list lacks an attendee that is no calendar address, or one is
// listed twice in an event: nobody can say whether that person was told.
func Guests(cal *ical.Calendar) ([]Address, error) {
	org, _ := Organizer(cal)
	set := map[Address]bool{}
	var err error
	for _, c := range events(cal) {
		if atts := c.Props[ical.PropAttendee]; len(addressSet(c)) != len(atts) {
			err = ErrInvalid
		}
		for a := range addressSet(c) {
			set[a] = true
		}
	}
	return sorted(set, org), err
}

// OneList reports whether every single date changed in cal has the series' organizer and guests: there is one
// guest list for all dates.
func OneList(cal *ical.Calendar) bool {
	evs := events(cal)
	for _, c := range evs[min(1, len(evs)):] {
		a, okA := propAddress(evs[0].Props.Get(ical.PropOrganizer))
		b, okB := propAddress(c.Props.Get(ical.PropOrganizer))
		if a != b || okA != okB || !equalSet(addressSet(evs[0]), addressSet(c)) {
			return false
		}
	}
	return true
}

// Ended reports whether every event of cal is cancelled.
func Ended(cal *ical.Calendar) bool {
	evs := events(cal)
	for _, c := range evs {
		if !strings.EqualFold(propText(c.Props.Get(ical.PropStatus)), "CANCELLED") {
			return false
		}
	}
	return len(evs) > 0
}

// Mark reports whether cal is a mark: what stays in place of an ended or removed meeting, so an old
// message can't bring it back. It is a cancelled event with its organizer and nobody else.
func Mark(cal *ical.Calendar) bool {
	for _, c := range events(cal) {
		if len(c.Props[ical.PropAttendee]) > 0 || c.Props.Get(ical.PropOrganizer) == nil {
			return false
		}
	}
	return Ended(cal)
}

// Shared reports whether cal is a meeting or the mark of one: an event other people are told about,
// which only a write that also says who was told may change.
func Shared(cal *ical.Calendar) bool {
	for _, c := range events(cal) {
		if len(c.Props[ical.PropAttendee]) > 0 {
			return true
		}
	}
	return Mark(cal)
}

// Answer is self's PARTSTAT on a single event, NEEDS-ACTION when it isn't listed.
func Answer(cal *ical.Calendar, self Address) string {
	return cmpOr(partstatOf(cal, self)[""], "NEEDS-ACTION")
}

// Sequence is the highest SEQUENCE among cal's events.
func Sequence(cal *ical.Calendar) int {
	top := 0
	for _, c := range events(cal) {
		top = max(top, sequence(c))
	}
	return top
}
