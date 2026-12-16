package tasks

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/teambition/rrule-go"

	"github.com/Busnes-app/kycalendar/internal/calendar"
)

// Task bounds, checked at every client boundary: the REST API and the Android client core.
const (
	MaxTags       = 20
	MaxTagBytes   = 64
	MaxReminders  = 10
	MaxRRuleBytes = 200
	MaxLengthMin  = 24 * 60
)

// InputError is a refused task edit; its message is safe to show the person who sent it.
type InputError string

func (e InputError) Error() string { return string(e) }

// ReminderFields is a VALARM as a client sends it: before_min minutes before the due time (start
// without one), or at.
type ReminderFields struct {
	BeforeMin *int   `json:"before_min,omitempty"`
	At        string `json:"at,omitempty"`
}

// Fields is a task create or edit as a client sends it; an absent field keeps the stored value,
// an empty one removes it. The REST task body and the Android editor share this shape.
type Fields struct {
	Title          *string           `json:"title"`
	Notes          *string           `json:"notes"`
	Status         *string           `json:"status"`
	Priority       *int              `json:"priority"`
	Due            *string           `json:"due"`
	Start          *string           `json:"start"`
	Zone           *string           `json:"zone"`
	DurationMin    *int              `json:"duration_min"`
	EstimateMin    *int              `json:"estimate_min"`
	Tags           *[]string         `json:"tags"`
	Parent         *string           `json:"parent"`
	RRule          *string           `json:"rrule"`
	FromCompletion *bool             `json:"repeat_from_completion"`
	Habit          *bool             `json:"habit"`
	Reminders      *[]ReminderFields `json:"reminders"`
}

// CleanText reports whether s is at most max bytes of valid UTF-8 with no control characters
// (newline and tab allowed when lines is true).
func CleanText(s string, max int, lines bool) bool {
	return len(s) <= max && utf8.ValidString(s) && !strings.ContainsFunc(s, func(c rune) bool {
		return unicode.IsControl(c) && !(lines && (c == '\n' || c == '\t'))
	})
}

// ParseMoment reads "YYYY-MM-DD" (a day) or RFC 3339; "" is the zero Moment, which removes.
func ParseMoment(s string) (Moment, bool) {
	if s == "" {
		return Moment{}, true
	}
	if d, err := time.Parse(time.DateOnly, s); err == nil {
		return Moment{T: d, AllDay: true}, calendar.YearsInRange(d)
	}
	t, err := time.Parse(time.RFC3339, s)
	return Moment{T: t}, err == nil && calendar.YearsInRange(t)
}

// ZoneNamed is the IANA zone name, default UTC; "Local" is refused.
func ZoneNamed(name string) (*time.Location, bool) {
	if name == "" {
		return time.UTC, true
	}
	if name == "Local" {
		return nil, false
	}
	loc, err := time.LoadLocation(name)
	return loc, err == nil
}

// ParsePatch validates a client's task fields into a Patch. A refusal is an InputError.
func ParsePatch(b Fields) (Patch, error) {
	var p Patch
	if b.Title != nil {
		title := strings.TrimSpace(*b.Title)
		if title == "" || !CleanText(title, calendar.MaxEventTitleBytes, false) {
			return p, InputError(fmt.Sprintf("A title is 1 to %d bytes without control characters", calendar.MaxEventTitleBytes))
		}
		p.Title = &title
	}
	if b.Notes != nil {
		if !CleanText(*b.Notes, calendar.MaxEventDescriptionBytes, true) {
			return p, InputError(fmt.Sprintf("Notes are at most %d bytes without control characters", calendar.MaxEventDescriptionBytes))
		}
		p.Notes = b.Notes
	}
	if b.Status != nil {
		switch *b.Status {
		case NeedsAction, InProcess, Completed, Cancelled:
			p.Status = b.Status
		default:
			return p, InputError("status must be NEEDS-ACTION, IN-PROCESS, COMPLETED or CANCELLED")
		}
	}
	if b.Priority != nil {
		if *b.Priority < 0 || *b.Priority > 9 {
			return p, InputError("priority must be 0 to 9")
		}
		p.Priority = b.Priority
	}
	for _, m := range []struct {
		in  *string
		out **Moment
	}{{b.Due, &p.Due}, {b.Start, &p.Start}} {
		if m.in == nil {
			continue
		}
		mo, ok := ParseMoment(*m.in)
		if !ok {
			return p, InputError("Dates are YYYY-MM-DD or RFC 3339, years 1900 to 9000")
		}
		*m.out = &mo
	}
	if b.Zone != nil && *b.Zone != "" {
		loc, ok := ZoneNamed(*b.Zone)
		if !ok {
			return p, InputError("zone must be an IANA time zone")
		}
		p.Zone = loc
	}
	for _, d := range []struct {
		in  *int
		out **time.Duration
	}{{b.DurationMin, &p.Duration}, {b.EstimateMin, &p.Estimate}} {
		if d.in == nil {
			continue
		}
		if *d.in < 0 || *d.in > MaxLengthMin {
			return p, InputError("Lengths are 0 to 1440 minutes")
		}
		v := time.Duration(*d.in) * time.Minute
		*d.out = &v
	}
	if b.Tags != nil {
		if len(*b.Tags) > MaxTags {
			return p, InputError(fmt.Sprintf("A task has at most %d tags", MaxTags))
		}
		var tags []string
		for _, tag := range *b.Tags {
			tag = strings.TrimSpace(tag)
			if tag == "" || strings.Contains(tag, ",") || !CleanText(tag, MaxTagBytes, false) {
				return p, InputError(fmt.Sprintf("A tag is 1 to %d bytes without commas or control characters", MaxTagBytes))
			}
			if !slices.Contains(tags, tag) {
				tags = append(tags, tag)
			}
		}
		p.Tags = &tags
	}
	if b.Parent != nil {
		if len(*b.Parent) > 255 || !CleanText(*b.Parent, 255, false) {
			return p, InputError("parent must be a task's UID")
		}
		p.Parent = b.Parent
	}
	if b.RRule != nil {
		if r := *b.RRule; r != "" {
			if len(r) > MaxRRuleBytes || !CleanText(r, MaxRRuleBytes, false) {
				return p, InputError("The repeat rule is too long")
			}
			opt, err := rrule.StrToROption(r)
			if err != nil || opt.Freq > rrule.DAILY {
				return p, InputError("The repeat rule must be an RFC 5545 RRULE, daily to yearly")
			}
		}
		p.RRule = b.RRule
	}
	p.FromCompletion, p.Habit = b.FromCompletion, b.Habit
	if b.Reminders != nil {
		if len(*b.Reminders) > MaxReminders {
			return p, InputError(fmt.Sprintf("A task has at most %d reminders", MaxReminders))
		}
		rs := []Reminder{}
		for _, r := range *b.Reminders {
			switch {
			case r.BeforeMin != nil && r.At == "" && *r.BeforeMin >= -MaxLengthMin*31 && *r.BeforeMin <= MaxLengthMin*31:
				rs = append(rs, Reminder{Before: time.Duration(*r.BeforeMin) * time.Minute})
			case r.BeforeMin == nil && r.At != "":
				at, err := time.Parse(time.RFC3339, r.At)
				if err != nil || !calendar.YearsInRange(at) {
					return p, InputError("A reminder's at is RFC 3339")
				}
				rs = append(rs, Reminder{At: at})
			default:
				return p, InputError("A reminder is before_min (within 31 days) or at")
			}
		}
		p.Reminders = &rs
	}
	return p, nil
}
