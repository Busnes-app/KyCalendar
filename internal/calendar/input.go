package calendar

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Text bounds for an event's title, location and description, shared by every client boundary.
const (
	MaxEventTitleBytes       = 1000
	MaxEventLocationBytes    = 1000
	MaxEventDescriptionBytes = 65536
)

// ErrBadEvent wraps every reason ParseEventInput refuses an edit.
var ErrBadEvent = errors.New("bad event")

// RepeatFields is a repeat preset as a client sends it: freq "", "daily", "weekly", "monthly",
// "yearly" or "custom", and for weekly the weekday codes MO..SU.
type RepeatFields struct {
	Freq     string   `json:"freq"`
	Weekdays []string `json:"weekdays,omitempty"`
}

// EventFields is one event edit as a client sends it: the REST event body and the Android
// editor share this shape. Times are RFC 3339 in Zone, or dates for an all-day event.
type EventFields struct {
	Title       string       `json:"title"`
	Location    string       `json:"location"`
	Description string       `json:"description"`
	Start       string       `json:"start"`
	End         string       `json:"end"`
	AllDay      bool         `json:"all_day"`
	Zone        string       `json:"zone"`
	Repeat      RepeatFields `json:"repeat"`
}

// CheckText bounds an event's text and refuses control characters other than newline and tab.
func CheckText(title, location, description string) error {
	if len(title) > MaxEventTitleBytes || len(location) > MaxEventLocationBytes || len(description) > MaxEventDescriptionBytes {
		return fmt.Errorf("%w: text too long", ErrBadEvent)
	}
	for _, text := range []string{title, location, description} {
		if strings.ContainsFunc(text, func(c rune) bool { return unicode.IsControl(c) && c != '\n' && c != '\t' }) {
			return fmt.Errorf("%w: text contains control characters", ErrBadEvent)
		}
	}
	return nil
}

// YearsInRange reports whether every time falls in the years 1900 to 9000.
func YearsInRange(ts ...time.Time) bool {
	for _, t := range ts {
		if y := t.Year(); y < 1900 || y > 9000 {
			return false
		}
	}
	return true
}

// ParseEventInput validates an edit at a client boundary. allowCustom is true for edits, where
// "custom" keeps the stored rule.
func ParseEventInput(b EventFields, allowCustom bool) (EventInput, error) {
	in := EventInput{Title: b.Title, Location: b.Location, Description: b.Description, AllDay: b.AllDay}
	if err := CheckText(b.Title, b.Location, b.Description); err != nil {
		return in, err
	}
	if b.AllDay {
		s, err1 := time.Parse(time.DateOnly, b.Start)
		e, err2 := time.Parse(time.DateOnly, b.End)
		if err1 != nil || err2 != nil || !e.After(s) {
			return in, fmt.Errorf("%w: all-day start and end must be dates, end after start", ErrBadEvent)
		}
		if !YearsInRange(s, e) {
			return in, fmt.Errorf("%w: years must be 1900 to 9000", ErrBadEvent)
		}
		in.Start, in.End = s, e
	} else {
		if b.Zone == "" || b.Zone == "Local" {
			return in, fmt.Errorf("%w: zone must be an IANA time zone", ErrBadEvent)
		}
		loc, err := time.LoadLocation(b.Zone)
		if err != nil {
			return in, fmt.Errorf("%w: zone must be an IANA time zone", ErrBadEvent)
		}
		s, err1 := time.Parse(time.RFC3339, b.Start)
		e, err2 := time.Parse(time.RFC3339, b.End)
		if err1 != nil || err2 != nil || e.Before(s) {
			return in, fmt.Errorf("%w: start and end must be RFC 3339, end not before start", ErrBadEvent)
		}
		if !YearsInRange(s, e) {
			return in, fmt.Errorf("%w: years must be 1900 to 9000", ErrBadEvent)
		}
		in.Start, in.End, in.Zone = s, e, loc
	}
	switch b.Repeat.Freq {
	case "", "daily", "monthly", "yearly":
		if len(b.Repeat.Weekdays) > 0 {
			return in, fmt.Errorf("%w: weekdays only apply to weekly", ErrBadEvent)
		}
	case "weekly":
		for _, code := range b.Repeat.Weekdays {
			i := slices.Index(weekdayCodes, code)
			if i < 0 || slices.Contains(in.Repeat.Weekdays, time.Weekday(i)) {
				return in, fmt.Errorf("%w: weekdays must be distinct MO..SU", ErrBadEvent)
			}
			in.Repeat.Weekdays = append(in.Repeat.Weekdays, time.Weekday(i))
		}
	case "custom":
		if !allowCustom {
			return in, fmt.Errorf("%w: custom repeat cannot be created here", ErrBadEvent)
		}
	default:
		return in, fmt.Errorf("%w: unknown repeat", ErrBadEvent)
	}
	in.Repeat.Freq = b.Repeat.Freq
	return in, nil
}
