package calendar

import (
	"slices"
	"time"

	"github.com/emersion/go-ical"
)

// Date is one date of cal's series as it stands: the change made to it, or a copy of the series at its times.
// rid is the value of its RECURRENCE-ID, in the form ShareableSeries asks for. cal isn't changed. A date the
// series doesn't have, or has no more, is ErrNoSuchOccurrence.
func Date(cal *ical.Calendar, rid string) (*ical.Component, error) {
	m, err := Master(cal)
	if err != nil {
		return nil, err
	}
	p := ical.NewProp(ical.PropRecurrenceID)
	p.Params = cloneProps(ical.Props{"": {*m.Props.Get(ical.PropDateTimeStart)}})[""][0].Params
	p.Value = rid
	key, ok := OccurrenceKey(cal, p)
	if !ok {
		return nil, ErrNoSuchOccurrence
	}
	// overrideOf only ever appends a component to the list, never writes to one that is there.
	return overrideOf(&ical.Calendar{Component: &ical.Component{Name: cal.Name, Props: cal.Props, Children: slices.Clip(cal.Children)}}, key)
}

// RecurrenceValue is the value RECURRENCE-ID has for occurrence key (Expand, OccurrenceKey) of cal's series.
func RecurrenceValue(cal *ical.Calendar, key string) (string, error) {
	m, err := Master(cal)
	if err != nil {
		return "", err
	}
	p, _, err := occurrenceProp(m, ical.PropRecurrenceID, key)
	if err != nil {
		return "", err
	}
	return p.Value, nil
}

// SameTimes reports whether a and b are at the same time, in whatever form each is written.
func SameTimes(a, b *ical.Component) bool {
	x, errX := spanOf(a, time.UTC)
	y, errY := spanOf(b, time.UTC)
	return errX == nil && errY == nil && x.allDay == y.allDay && x.floating == y.floating &&
		x.start.Equal(y.start) && x.endAt(x.start).Equal(y.endAt(y.start))
}

// SameStart reports whether a and b start at the same instant, or on the same day if both are all-day, in whatever
// form each is written. A start in a zone nobody here knows is the same as none.
func SameStart(a, b *ical.Component) bool {
	x, errX := spanOf(a, time.UTC)
	y, errY := spanOf(b, time.UTC)
	return errX == nil && errY == nil && !x.unknown && !y.unknown && x.allDay == y.allDay && x.floating == y.floating && x.start.Equal(y.start)
}
