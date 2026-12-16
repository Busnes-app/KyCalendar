package tasks

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/teambition/rrule-go"

	"github.com/Busnes-app/kycalendar/internal/calendar"
)

// Bounds of a task change as a client sends it (design: docs/superpowers/specs/2026-11-15-tasks-design.md).
const (
	MaxTags       = 20
	MaxTagBytes   = 64
	MaxReminders  = 10
	MaxRRuleBytes = 200
	MaxLengthMin  = 24 * 60
)

// ErrBadBody wraps every refusal of Body.Patch; the message after it is for the user.
var ErrBadBody = errors.New("bad task")

// BodyReminder is a VALARM as a client sends it: before_min minutes before the due time (start
// without one), or at.
type BodyReminder struct {
	BeforeMin *int   `json:"before_min,omitempty"`
	At        string `json:"at,omitempty"`
}

// Body is a task create or change as a client sends it (the web Tasks API and the hosted
// browser share it); an absent field keeps the stored value, an empty one removes it.
type Body struct {
	Title          *string         `json:"title"`
	Notes          *string         `json:"notes"`
	Status         *string         `json:"status"`
	Priority       *int            `json:"priority"`
	Due            *string         `json:"due"`
	Start          *string         `json:"start"`
	Zone           *string         `json:"zone"`
	DurationMin    *int            `json:"duration_min"`
	EstimateMin    *int            `json:"estimate_min"`
	Tags           *[]string       `json:"tags"`
	Parent         *string         `json:"parent"`
	RRule          *string         `json:"rrule"`
	FromCompletion *bool           `json:"repeat_from_completion"`
	Habit          *bool           `json:"habit"`
	Reminders      *[]BodyReminder `json:"reminders"`
}

func bad(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrBadBody, fmt.Sprintf(format, args...))
}

// Message is the user-facing text of a Patch refusal.
func Message(err error) string { return strings.TrimPrefix(err.Error(), ErrBadBody.Error()+": ") }

func cleanText(s string, max int, lines bool) bool {
	return len(s) <= max && utf8.ValidString(s) && !strings.ContainsFunc(s, func(c rune) bool {
		return unicode.IsControl(c) && !(lines && (c == '\n' || c == '\t'))
	})
}

// BodyMoment reads "YYYY-MM-DD" (a day) or RFC 3339; "" is the zero Moment, which removes.
func BodyMoment(s string) (Moment, bool) {
	if s == "" {
		return Moment{}, true
	}
	if d, err := time.Parse(time.DateOnly, s); err == nil {
		return Moment{T: d, AllDay: true}, calendar.YearsInRange(d)
	}
	t, err := time.Parse(time.RFC3339, s)
	return Moment{T: t}, err == nil && calendar.YearsInRange(t)
}

// Patch validates b into a Patch. A zone is an IANA name; "Local" is refused.
func (b Body) Patch() (Patch, error) {
	var p Patch
	if b.Title != nil {
		title := strings.TrimSpace(*b.Title)
		if title == "" || !cleanText(title, calendar.MaxEventTitleBytes, false) {
			return p, bad("A title is 1 to %d bytes without control characters", calendar.MaxEventTitleBytes)
		}
		p.Title = &title
	}
	if b.Notes != nil {
		if !cleanText(*b.Notes, calendar.MaxEventDescriptionBytes, true) {
			return p, bad("Notes are at most %d bytes without control characters", calendar.MaxEventDescriptionBytes)
		}
		p.Notes = b.Notes
	}
	if b.Status != nil {
		switch *b.Status {
		case NeedsAction, InProcess, Completed, Cancelled:
			p.Status = b.Status
		default:
			return p, bad("status must be NEEDS-ACTION, IN-PROCESS, COMPLETED or CANCELLED")
		}
	}
	if b.Priority != nil {
		if *b.Priority < 0 || *b.Priority > 9 {
			return p, bad("priority must be 0 to 9")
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
		mo, ok := BodyMoment(*m.in)
		if !ok {
			return p, bad("Dates are YYYY-MM-DD or RFC 3339, years 1900 to 9000")
		}
		*m.out = &mo
	}
	if b.Zone != nil && *b.Zone != "" {
		loc, err := time.LoadLocation(*b.Zone)
		if *b.Zone == "Local" || err != nil {
			return p, bad("zone must be an IANA time zone")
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
			return p, bad("Lengths are 0 to 1440 minutes")
		}
		v := time.Duration(*d.in) * time.Minute
		*d.out = &v
	}
	if b.Tags != nil {
		if len(*b.Tags) > MaxTags {
			return p, bad("A task has at most %d tags", MaxTags)
		}
		var tags []string
		for _, tag := range *b.Tags {
			tag = strings.TrimSpace(tag)
			if tag == "" || strings.Contains(tag, ",") || !cleanText(tag, MaxTagBytes, false) {
				return p, bad("A tag is 1 to %d bytes without commas or control characters", MaxTagBytes)
			}
			if !slices.Contains(tags, tag) {
				tags = append(tags, tag)
			}
		}
		p.Tags = &tags
	}
	if b.Parent != nil {
		if len(*b.Parent) > 255 || !cleanText(*b.Parent, 255, false) {
			return p, bad("parent must be a task's UID")
		}
		p.Parent = b.Parent
	}
	if b.RRule != nil {
		if r := *b.RRule; r != "" {
			if len(r) > MaxRRuleBytes || !cleanText(r, MaxRRuleBytes, false) {
				return p, bad("The repeat rule is too long")
			}
			opt, err := rrule.StrToROption(r)
			if err != nil || opt.Freq > rrule.DAILY {
				return p, bad("The repeat rule must be an RFC 5545 RRULE, daily to yearly")
			}
		}
		p.RRule = b.RRule
	}
	p.FromCompletion, p.Habit = b.FromCompletion, b.Habit
	if b.Reminders != nil {
		if len(*b.Reminders) > MaxReminders {
			return p, bad("A task has at most %d reminders", MaxReminders)
		}
		rs := []Reminder{}
		for _, r := range *b.Reminders {
			switch {
			case r.BeforeMin != nil && r.At == "" && *r.BeforeMin >= -MaxLengthMin*31 && *r.BeforeMin <= MaxLengthMin*31:
				rs = append(rs, Reminder{Before: time.Duration(*r.BeforeMin) * time.Minute})
			case r.BeforeMin == nil && r.At != "":
				at, err := time.Parse(time.RFC3339, r.At)
				if err != nil || !calendar.YearsInRange(at) {
					return p, bad("A reminder's at is RFC 3339")
				}
				rs = append(rs, Reminder{At: at})
			default:
				return p, bad("A reminder is before_min (within 31 days) or at")
			}
		}
		p.Reminders = &rs
	}
	return p, nil
}
