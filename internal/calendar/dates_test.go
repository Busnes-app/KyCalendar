package calendar

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
)

const berlinWeekly = "DTSTART;TZID=Europe/Berlin:20261211T090000\r\nDTEND;TZID=Europe/Berlin:20261211T100000\r\nRRULE:FREQ=WEEKLY\r\n"

// withDates is a series with one more VEVENT for each of changes.
func withDates(t *testing.T, series string, changes ...string) *ical.Calendar {
	t.Helper()
	cal := sharedEvent(t, series)
	for _, c := range changes {
		cal.Children = append(cal.Children, sharedEvent(t, c).Children...)
	}
	return cal
}

func TestShareableSeries(t *testing.T) {
	moved := func(rid string) string {
		return rid + "\r\nDTSTART;TZID=Europe/Berlin:20261218T140000\r\nDTEND;TZID=Europe/Berlin:20261218T150000"
	}
	good := "RECURRENCE-ID;TZID=Europe/Berlin:20261218T090000"
	for name, c := range map[string]struct {
		series  string
		changes []string
		want    bool
	}{
		"a date moved":              {berlinWeekly, []string{moved(good)}, true},
		"after the clock change":    {berlinWeekly, []string{moved("RECURRENCE-ID;TZID=Europe/Berlin:20270402T090000")}, true},
		"the first date":            {berlinWeekly, []string{moved("RECURRENCE-ID;TZID=Europe/Berlin:20261211T090000")}, true},
		"a day":                     {"DTSTART;VALUE=DATE:20261211\r\nRRULE:FREQ=DAILY", []string{"RECURRENCE-ID;VALUE=DATE:20261212\r\nDTSTART;VALUE=DATE:20261220"}, true},
		"named in another form":     {berlinWeekly, []string{moved("RECURRENCE-ID:20261218T080000Z")}, false},
		"twice":                     {berlinWeekly, []string{moved(good), moved(good)}, false},
		"no date of it":             {berlinWeekly, []string{moved("RECURRENCE-ID;TZID=Europe/Berlin:20261219T090000")}, false},
		"after its end":             {strings.TrimSpace(berlinWeekly) + ";COUNT=2", []string{moved("RECURRENCE-ID;TZID=Europe/Berlin:20261225T090000")}, false},
		"left out":                  {berlinWeekly + "EXDATE;TZID=Europe/Berlin:20261218T090000", []string{moved(good)}, false},
		"repeats itself":            {berlinWeekly, []string{moved(good) + "\r\nRRULE:FREQ=DAILY"}, false},
		"eight days long":           {berlinWeekly, []string{good + "\r\nDTSTART:20261218T090000Z\r\nDTEND:20261226T090001Z"}, false},
		"of an event that is alone": {"SUMMARY:once", []string{"RECURRENCE-ID:20261210T090000Z\r\nDTSTART:20261210T100000Z"}, false},
	} {
		if got := ShareableSeries(withDates(t, c.series, c.changes...)); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	two := withDates(t, berlinWeekly, berlinWeekly)
	if ShareableSeries(two) {
		t.Error("two series in one object")
	}
	alone := sharedEvent(t, moved(good))
	if ShareableSeries(alone) {
		t.Error("a date without its series")
	}
	if !ShareableSeries(sharedEvent(t, berlinWeekly)) {
		t.Error("the series as it is")
	}
}

func TestDate(t *testing.T) {
	cal := withDates(t, berlinWeekly+"SUMMARY:s\r\nEXDATE;TZID=Europe/Berlin:20261225T090000",
		"RECURRENCE-ID;TZID=Europe/Berlin:20261218T090000\r\nDTSTART:20261218T130000Z\r\nDTEND:20261218T140000Z")
	n := len(cal.Children)
	at := func(rid, start string) *ical.Component {
		t.Helper()
		c, err := Date(cal, rid)
		if err != nil {
			t.Fatal(err)
		}
		if s, _, _, _ := SeriesTimes(c, time.UTC); s.Format("20060102T1504Z") != start {
			t.Fatalf("%s starts %s", rid, s)
		}
		return c
	}
	first, moved := at("20261211T090000", "20261211T0800Z"), at("20261218T090000", "20261218T1300Z")
	at("20270402T090000", "20270402T0700Z") // summer time
	if len(cal.Children) != n || first.Props.Get(ical.PropRecurrenceRule) != nil {
		t.Fatal("asking for a date changed the series, or gave all of it")
	}
	for _, rid := range []string{"20261225T090000", "20261212T090000", "20261218T080000Z", "20261218", "", "x"} {
		if _, err := Date(cal, rid); !errors.Is(err, ErrNoSuchOccurrence) && rid != "20261218T080000Z" {
			t.Errorf("%q: %v", rid, err)
		}
	}
	if v, err := RecurrenceValue(cal, "20261218T080000Z"); err != nil || v != "20261218T090000" {
		t.Fatal(v, err)
	}
	same := cloneComp(moved)
	setRaw(same, ical.PropDateTimeStart, "20261218T140000")
	same.Props.Get(ical.PropDateTimeStart).Params.Set("TZID", "Europe/Berlin")
	if !SameTimes(moved, same) || SameTimes(moved, first) {
		t.Fatal("times compared by how they are written")
	}
	same.Props.Get(ical.PropDateTimeStart).Params.Del("TZID")
	if SameTimes(moved, same) {
		t.Fatal("a time without a zone is another one")
	}
}

func TestSameStart(t *testing.T) {
	at := func(start string) *ical.Component {
		return sharedEvent(t, start).Children[0]
	}
	const utc, zoned = "DTSTART:20261210T090000Z", "DTSTART;TZID=Europe/Berlin:20261210T100000"
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{utc, zoned, true}, {utc, utc, true}, {utc, "DTSTART:20261210T090100Z", false},
		{"DTSTART;VALUE=DATE:20261210", "DTSTART;VALUE=DATE:20261210", true}, {"DTSTART;VALUE=DATE:20261210", "DTSTART;VALUE=DATE:20261211", false},
		{"DTSTART;VALUE=DATE:20261210", "DTSTART:20261210T000000Z", false}, {"DTSTART:20261210T090000", utc, false},
		{"DTSTART;TZID=Our Office:20261210T090000", utc, false},
	} {
		if got := SameStart(at(c.a), at(c.b)); got != c.same {
			t.Errorf("%s and %s: %v", c.a, c.b, got)
		}
	}
}
