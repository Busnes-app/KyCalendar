package clientitip

import (
	"maps"
	"slices"
	"strings"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// A cancellation that came by mail crosses the copy out, or one date of it, and deletes nothing. The copy keeps the
// message with what it changed (skeleton.Message.Marked): the message for one date with that date, the one for
// everything with the series. Taking a mark back empties that list and keeps the message, so the same one or an
// older one marks nothing again.

func cancelled(c *ical.Component) bool {
	p := c.Props.Get(ical.PropStatus)
	return p != nil && strings.EqualFold(p.Value, "CANCELLED")
}

// cross marks c as cancelled and returns what that changed.
func cross(c *ical.Component) skeleton.Mark {
	m := skeleton.Mark{RecurrenceID: ridOf(c)}
	if p := c.Props.Get(ical.PropStatus); p != nil {
		m.Status = p.Value
	}
	c.Props.SetText(ical.PropStatus, "CANCELLED")
	return m
}

// crossAll marks all of cal, whose copy held is the message of. What an earlier one marked stays in the list.
func crossAll(cal *ical.Calendar, held *skeleton.Message) []skeleton.Mark {
	var before, out []skeleton.Mark
	if held != nil {
		before = held.Marked
	}
	for _, c := range events(cal) {
		if !cancelled(c) {
			out = append(out, cross(c))
		} else if i := slices.IndexFunc(before, func(m skeleton.Mark) bool { return m.RecurrenceID == ridOf(c) }); i >= 0 {
			out = append(out, before[i])
		}
	}
	return out
}

// crossDate marks the date key (calendar.Expand) of the series, which gets an entry for it if it has none. before is
// what the message held for it marked.
func crossDate(cal *ical.Calendar, key string, before []skeleton.Mark) ([]skeleton.Mark, error) {
	n := len(cal.Children)
	c, err := calendar.AddOverride(cal, key)
	if err != nil {
		return nil, ErrNoDate
	}
	if cancelled(c) {
		return before, nil
	}
	m := cross(c)
	m.Added = len(cal.Children) > n
	return []skeleton.Mark{m}, nil
}

// uncross takes marks back.
func uncross(cal *ical.Calendar, marks []skeleton.Mark) {
	for _, m := range marks {
		cal.Children = slices.DeleteFunc(cal.Children, func(c *ical.Component) bool {
			if c.Name != ical.CompEvent || ridOf(c) != m.RecurrenceID {
				return false
			}
			if m.Status == "" {
				c.Props.Del(ical.PropStatus)
			} else {
				c.Props.SetText(ical.PropStatus, m.Status)
			}
			return m.Added
		})
	}
}

// inForce is the cancellation by mail whose mark date rid of the copy, or "" for all of it, still has; nil for
// none. Once somebody signed for the event there is none: what they said replaced it.
func inForce(st skeleton.State, rid string) *skeleton.Message {
	for i := range st {
		if st[i].RecurrenceID == "" && st[i].Signed != nil {
			return nil
		}
	}
	for i := range st {
		if u := st[i].Unsigned; st[i].RecurrenceID == rid && u != nil && len(u.Marked) > 0 {
			return u
		}
	}
	return nil
}

// Crossed reports what the holder can take back of the marks that cancellations by mail left on their copy: all of
// it, or else the single dates, as calendar.Expand names them.
func Crossed(cal *ical.Calendar, st skeleton.State) (whole bool, dates []string) {
	if itip.Ended(cal) {
		return inForce(st, "") != nil, nil
	}
	for _, rid := range st.Dates() {
		if key := dateKey(cal, rid); key != "" && inForce(st, rid) != nil {
			dates = append(dates, key)
		}
	}
	return false, dates
}

// takeDates takes the mailed cancellations of single dates out of st, and their marks off cal, before a new version
// of the event replaces it.
func takeDates(cal *ical.Calendar, st skeleton.State) map[string]*skeleton.Message {
	out := map[string]*skeleton.Message{}
	for i := range st {
		if u := st[i].Unsigned; u != nil && st[i].RecurrenceID != "" {
			if cal != nil && !itip.Ended(cal) { // one that is over is replaced as a whole
				uncross(cal, u.Marked)
			}
			out[st[i].RecurrenceID], st[i].Unsigned = u, nil
		}
	}
	return out
}

// putDates puts back those of dates that the new version, sent at pair, isn't newer than, and marks next again
// where nobody had taken that back. A date the series doesn't have any more is forgotten.
func putDates(next *ical.Calendar, st *skeleton.State, dates map[string]*skeleton.Message, pair skeleton.Pair) error {
	for _, rid := range slices.Sorted(maps.Keys(dates)) {
		u, key := dates[rid], dateKey(next, rid)
		if key == "" || pair.After(&u.Pair) {
			continue
		}
		m := *u
		if len(m.Marked) > 0 {
			var err error
			if m.Marked, err = crossDate(next, key, nil); err != nil {
				return err
			}
		}
		st.Instance(rid).Unsigned = &m
	}
	return nil
}

// forgetMarks is st without anything to take back, for a copy that is gone.
func forgetMarks(st skeleton.State) {
	for i := range st {
		if u := st[i].Unsigned; u != nil && u.Marked != nil {
			m := *u
			m.Marked = nil
			st[i].Unsigned = &m
		}
	}
}

// undo is AnswerEdit.Undo on cal, the copy whose state plan has.
func undo(plan *GuestPlan, cal *ical.Calendar, rid string) error {
	u := inForce(plan.State, rid)
	if u == nil {
		return ErrPlan
	}
	if rid != "" && itip.Ended(cal) {
		return ErrEnded // the event is crossed out as a whole
	}
	uncross(cal, u.Marked)
	m := *u
	m.Marked = nil
	plan.State.Instance(rid).Unsigned = &m
	var err error
	plan.Object, err = encodeCal(cal)
	return err
}
