package calendar

import (
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"github.com/teambition/rrule-go"
)

// What others can be invited to: maxSharedDays bounds one date of a series, maxSharedLeftOut the dates left
// out of it.
const (
	maxSharedDays    = 7
	maxSharedLeftOut = 500
)

// sharedRuleParts are the parts of an RRULE (RFC 5545 3.3.10) that Shareable reads.
var sharedRuleParts = []string{"FREQ", "INTERVAL", "COUNT", "UNTIL", "WKST", "BYSETPOS", "BYMONTH", "BYMONTHDAY", "BYYEARDAY",
	"BYWEEKNO", "BYDAY", "BYHOUR", "BYMINUTE", "BYSECOND"}

// Shareable reports whether others can be invited to master, the one event of an object: it happens once, or
// repeats by one rule, at most once a day, with dates of at most maxSharedDays, the first of them its DTSTART.
// So what one sender puts into somebody else's calendar stays few entries, however the rule is written, says the
// same to everybody who reads it, and is stepped through without a search. RDATE could name thousands.
func Shareable(master *ical.Component) bool {
	s, err := spanOf(master, time.UTC)
	if err != nil || !YearsInRange(s.start, s.endAt(s.start)) || len(master.Props[ical.PropRecurrenceDates]) > 0 {
		return false
	}
	leftOut := 0
	for _, p := range master.Props[ical.PropExceptionDates] {
		leftOut += 1 + strings.Count(p.Value, ",")
	}
	if leftOut > maxSharedLeftOut {
		return false
	}
	rules := master.Props[ical.PropRecurrenceRule]
	if len(rules) == 0 {
		return true
	}
	if len(rules) > 1 || s.endAt(s.start).After(s.start.AddDate(0, 0, maxSharedDays)) {
		return false
	}
	// A part written twice could mean one thing here and another to a guest's program.
	parts := map[string]string{}
	for _, part := range strings.Split(strings.ToUpper(rules[0].Value), ";") {
		k, v, _ := strings.Cut(part, "=")
		if _, twice := parts[k]; twice || !slices.Contains(sharedRuleParts, k) {
			return false
		}
		parts[k] = v
	}
	opt, err := master.Props.RecurrenceRule()
	if err != nil || opt == nil || len(opt.Byhour) > 1 || len(opt.Byminute) > 1 || len(opt.Bysecond) > 1 {
		return false
	}
	_, counted := parts["COUNT"]
	_, stepped := parts["INTERVAL"]
	until, ends := parts["UNTIL"]
	switch {
	case opt.Freq != rrule.YEARLY && opt.Freq != rrule.MONTHLY && opt.Freq != rrule.WEEKLY && opt.Freq != rrule.DAILY,
		counted && (ends || opt.Count < 1 || opt.Count > maxLastEndOccurrences),
		stepped && opt.Interval < 1,
		s.floating && strings.HasSuffix(until, "Z"): // it would end on another date in each zone
		return false
	}
	if u, ok := zonedUntil(rules[0], s.start.Location(), s.allDay); ok {
		opt.Until = u
	}
	return SafeRule(opt, s.start) && (!ends || !opt.Until.Before(s.start)) && startsOn(*opt, s.start)
}

// ShareableSeries reports whether others can be invited to cal's event: Shareable's, with single dates of it
// changed. Each change names another date of the series, in the form its start is written in, so everybody finds
// it by the same RECURRENCE-ID, and doesn't repeat or last longer than any other date.
func ShareableSeries(cal *ical.Calendar) bool {
	var masters int
	changed := map[string]bool{}
	var first, last time.Time
	m, err := Master(cal)
	if err != nil || !Shareable(m) {
		return false
	}
	for _, c := range cal.Children {
		if c.Name != ical.CompEvent {
			continue
		}
		rid := c.Props.Get(ical.PropRecurrenceID)
		if rid == nil {
			masters++
			continue
		}
		key, ok := OccurrenceKey(cal, rid)
		if !ok || changed[key] || len(c.Props[ical.PropRecurrenceID]) > 1 {
			return false
		}
		changed[key] = true
		want, at, err := occurrenceProp(m, ical.PropRecurrenceID, key)
		if err != nil || want.Value != rid.Value || want.Params.Get(ical.ParamTimezoneID) != rid.Params.Get(ical.ParamTimezoneID) || isDate(want) != isDate(rid) {
			return false
		}
		s, err := spanOf(c, time.UTC)
		if err != nil || !YearsInRange(s.start, s.endAt(s.start)) || s.endAt(s.start).After(s.start.AddDate(0, 0, maxSharedDays)) {
			return false
		}
		for _, name := range []string{ical.PropRecurrenceRule, ical.PropRecurrenceDates, ical.PropExceptionDates} {
			if len(c.Props[name]) > 0 {
				return false
			}
		}
		if first.IsZero() || at.Before(first) {
			first = at
		}
		if at.After(last) {
			last = at
		}
	}
	if masters != 1 || len(changed) == 0 {
		return masters == 1
	}
	if m.Props.Get(ical.PropRecurrenceRule) == nil {
		return false
	}
	// One walk over the series as it repeats, whatever the number of changes.
	got, err := Expand(&ical.Calendar{Component: &ical.Component{Name: ical.CompCalendar, Children: []*ical.Component{m}}},
		first, last.Add(time.Second), time.UTC, maxLastEndOccurrences)
	if err != nil {
		return false
	}
	for _, in := range got {
		delete(changed, in.RecurrenceID)
	}
	return len(changed) == 0
}

// startsOn reports whether start is a date of the rule itself. Every period is looked at, not every
// opt.Interval-th: start lies in the first one, and a later date ends the search.
func startsOn(opt rrule.ROption, start time.Time) bool {
	opt.Dtstart, opt.Until, opt.Interval, opt.Count = start, start, 1, 0
	rule, err := rrule.NewRRule(opt)
	if err != nil {
		return false
	}
	first, ok := rule.Iterator()()
	return ok && first.Equal(start)
}

// LastEnd is when the last date of master, one that Shareable takes, ends; false for one that goes on without
// end, or further than is worth counting. A deleted last date still counts, and days and times without a zone
// are read in loc.
func LastEnd(master *ical.Component, loc *time.Location) (time.Time, bool) {
	s, err := spanOf(master, loc)
	if err != nil {
		return time.Time{}, false
	}
	last := s.start
	if master.Props.Get(ical.PropRecurrenceRule) != nil {
		budget, ok := maxLastEndOccurrences, false
		if last, ok = ruleLast(master, s.start, &budget); !ok || last.IsZero() {
			return time.Time{}, false
		}
	}
	return s.endAt(last), true
}

// maxLastEndOccurrences is more than fifty years of one date a day.
const maxLastEndOccurrences = 20000
