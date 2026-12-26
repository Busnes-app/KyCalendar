package itip

import (
	"maps"
	"slices"
	"strings"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
)

// Single dates of a series with guests, on a hosted server. A date is named by the value of its RECURRENCE-ID,
// "" for the series, and calendar.Date says what it is: the change made to it, or the series at that date.

// Dates are the dates cal's events are about, sorted: "" for the series, and the RECURRENCE-ID of each single one.
func Dates(cal *ical.Calendar) []string {
	return slices.Sorted(maps.Keys(byRecurrence(cal)))
}

// AnswerOn is self's PARTSTAT on date rid, NEEDS-ACTION when it isn't listed or the date is gone.
func AnswerOn(cal *ical.Calendar, rid string, self Address) string {
	if rid == "" {
		return Answer(cal, self)
	}
	c, err := calendar.Date(cal, rid)
	if err != nil {
		return "NEEDS-ACTION"
	}
	return AnswerOf(c, self)
}

// AnswerOf is self's PARTSTAT in one event, NEEDS-ACTION when it isn't listed.
func AnswerOf(c *ical.Component, self Address) string {
	for _, a := range AttendeesOf(c) {
		if a.Address == self {
			return a.Status
		}
	}
	return "NEEDS-ACTION"
}

// SeriesMoved reports a change after which nobody's answer to the series counts any more: its times, how it
// repeats, its status or its place, or a date that was left out and is back. A date left out asks nobody.
func SeriesMoved(before, after *ical.Calendar) bool {
	o, errO := calendar.Master(before)
	n, errN := calendar.Master(after)
	if errO != nil || errN != nil {
		return true
	}
	for _, name := range significant {
		if name != ical.PropExceptionDates && !propsEqual(o, n, name) {
			return true
		}
	}
	out := leftOut(n)
	for date := range leftOut(o) {
		if !out[date] {
			return true
		}
	}
	return false
}

func leftOut(c *ical.Component) map[string]bool {
	out := map[string]bool{}
	for _, p := range c.Props[ical.PropExceptionDates] {
		for _, v := range strings.Split(p.Value, ",") {
			out[p.Params.Get(ical.ParamTimezoneID)+":"+v] = true
		}
	}
	return out
}

// sameDate reports whether an answer to o is one to n: the same time, place and status.
func sameDate(o, n *ical.Component) bool {
	return calendar.SameTimes(o, n) && propsEqual(o, n, ical.PropLocation) &&
		strings.EqualFold(cmpOr(propText(o.Props.Get(ical.PropStatus)), "CONFIRMED"), cmpOr(propText(n.Props.Get(ical.PropStatus)), "CONFIRMED"))
}

// changedDates are the dates cal says something of its own about.
func changedDates(cal *ical.Calendar) map[string]bool {
	out := map[string]bool{}
	for k := range byRecurrence(cal) {
		if k != "" {
			out[k] = true
		}
	}
	return out
}

// DatesMoved is what became of single dates between before and after, those either says something about and
// those in also: true for one at another time or place, whose answers no longer count, false for one that is
// gone. A date that is what it was isn't in it.
func DatesMoved(before, after *ical.Calendar, also ...string) map[string]bool {
	dates := changedDates(before)
	maps.Copy(dates, changedDates(after))
	for _, rid := range also {
		dates[rid] = true
	}
	out := map[string]bool{}
	for rid := range dates {
		if rid == "" {
			continue
		}
		n, err := calendar.Date(after, rid)
		if err != nil {
			out[rid] = false
		} else if o, err := calendar.Date(before, rid); err != nil || !sameDate(o, n) {
			out[rid] = true
		}
	}
	return out
}

// AskAgain puts every attendee but self back to NEEDS-ACTION on date rid, or on the series and none of its
// changed dates for "". A date without a change of its own has nobody listed, and stays that way.
func AskAgain(cal *ical.Calendar, rid string, self Address) {
	c := byRecurrence(cal)[rid]
	if c == nil {
		return
	}
	atts := c.Props[ical.PropAttendee]
	for i := range atts {
		if a, ok := ParseAddress(atts[i].Value); ok && a != self {
			atts[i].Params.Set(ical.ParamParticipationStatus, "NEEDS-ACTION")
		}
	}
}

// AnswerSeries records self's answer to the series: on it and on its changed dates but those in own, the ones
// self answered on their own.
func AnswerSeries(cal *ical.Calendar, self Address, partstat string, own map[string]bool) error {
	kept := map[string]string{}
	for rid := range changedDates(cal) {
		if ps := AnswerOn(cal, rid, self); own[rid] && ps != "NEEDS-ACTION" {
			kept[rid] = ps
		}
	}
	if err := SetPartstat(cal, "", self, partstat); err != nil {
		return err
	}
	for rid, ps := range kept {
		if err := SetPartstat(cal, rid, self, ps); err != nil {
			return err
		}
	}
	return nil
}

// AnswerDate records self's answer to date rid of the series, which gets a change of its own to hold it.
func AnswerDate(cal *ical.Calendar, rid string, self Address, partstat string) error {
	c, err := calendar.Date(cal, rid)
	if err != nil {
		return err
	}
	if rid = recurrenceKey(c); byRecurrence(cal)[rid] == nil {
		cal.Children = append(cal.Children, c)
	}
	return SetPartstat(cal, rid, self, partstat)
}

// SeriesCopy is AttendeeCopy for a series: self's answer is kept date by date. The one to the series stays
// unless SeriesMoved; one to a date stays while that date is what it was, also where only self's copy says
// something about it. A date that is new or changed asks again. own are the dates self answered on their own: the
// copy goes on saying so where the answer is the one to the series, too.
func SeriesCopy(request, existing *ical.Calendar, self Address, own map[string]bool) (*ical.Calendar, error) {
	out, err := clone(request)
	if err != nil {
		return nil, err
	}
	out.Props.Del(ical.PropMethod)
	for rid, c := range byRecurrence(out) {
		status := "NEEDS-ACTION"
		var had *ical.Component
		if existing != nil && rid == "" {
			if had, _ = calendar.Master(existing); !SeriesMoved(existing, request) {
				status = Answer(existing, self)
			}
		} else if existing != nil {
			if had, _ = calendar.Date(existing, rid); had != nil && sameDate(had, c) {
				status = AnswerOf(had, self)
			}
		}
		setAnswer(c, self, status)
		if had != nil {
			for _, child := range had.Children {
				if child.Name == ical.CompAlarm {
					c.Children = append(c.Children, child)
				}
			}
		}
	}
	if existing == nil {
		return out, nil
	}
	for rid := range changedDates(existing) {
		if byRecurrence(out)[rid] != nil {
			continue
		}
		had, err := calendar.Date(existing, rid)
		if err != nil {
			return nil, err
		}
		c, err := calendar.Date(out, rid)
		if err != nil || !sameDate(had, c) {
			continue // gone, or no longer the date that was answered
		}
		ps := AnswerOf(had, self)
		if ps == AnswerOf(c, self) && !own[rid] {
			continue
		}
		setAnswer(c, self, ps)
		out.Children = append(out.Children, c)
	}
	return out, nil
}

// Record sets a's answer on date rid of the organizer's event, or on the series and none of its changed dates for
// "", as the organizer knows it. A date without a change of its own has nobody listed, and stays that way.
func Record(cal *ical.Calendar, rid string, a Address, partstat string) {
	if c := byRecurrence(cal)[rid]; c != nil {
		setAnswer(c, a, partstat)
	}
}

func setAnswer(c *ical.Component, self Address, partstat string) {
	atts := c.Props[ical.PropAttendee]
	for i := range atts {
		if a, ok := ParseAddress(atts[i].Value); ok && a == self {
			atts[i].Params.Set(ical.ParamParticipationStatus, partstat)
		}
	}
}
