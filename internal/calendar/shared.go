package calendar

import (
	"time"

	"github.com/emersion/go-ical"
	"github.com/teambition/rrule-go"
)

// maxSharedDays bounds one date of a series that others are invited to.
const maxSharedDays = 31

// Shareable reports whether others can be invited to master, the one event of an object: it happens once, or
// repeats by one rule, at most once a day and with dates of at most maxSharedDays. So what one sender puts into
// somebody else's calendar stays few entries, however the rule is written. RDATE could name thousands.
func Shareable(master *ical.Component) bool {
	if len(master.Props[ical.PropRecurrenceDates]) > 0 {
		return false
	}
	rules := master.Props[ical.PropRecurrenceRule]
	if len(rules) == 0 {
		return true
	}
	opt, err := master.Props.RecurrenceRule()
	if len(rules) > 1 || err != nil || opt == nil || len(opt.Byhour) > 1 || len(opt.Byminute) > 1 || len(opt.Bysecond) > 1 {
		return false
	}
	switch opt.Freq {
	case rrule.YEARLY, rrule.MONTHLY, rrule.WEEKLY, rrule.DAILY:
	default:
		return false
	}
	s, err := spanOf(master, time.UTC)
	return err == nil && s.endAt(s.start).Sub(s.start) <= maxSharedDays*24*time.Hour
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
