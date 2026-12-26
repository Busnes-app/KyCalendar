package itip

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
)

const (
	annaA = Address("mailto:anna@x.test")
	benA  = Address("mailto:ben@x.test")
	d18   = "20261218T090000"
	d25   = "20261225T090000"
	d01   = "20270101T090000"
)

// weekly is Anna's series every Friday at nine in Berlin, from 11 December, with Ben, changed by old=>new.
func weekly(t *testing.T, edits ...string) *ical.Calendar {
	t.Helper()
	s := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:u\r\nDTSTAMP:20261201T000000Z\r\nSEQUENCE:1\r\n" +
		"DTSTART;TZID=Europe/Berlin:20261211T090000\r\nDTEND;TZID=Europe/Berlin:20261211T100000\r\nRRULE:FREQ=WEEKLY\r\nLOCATION:room\r\n" +
		"ORGANIZER:mailto:anna@x.test\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:anna@x.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:ben@x.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	for _, e := range edits {
		from, to, _ := strings.Cut(e, "=>")
		if !strings.Contains(s, from) {
			t.Fatalf("no %q", from)
		}
		s = strings.Replace(s, from, to, 1)
	}
	cal, err := ical.NewDecoder(strings.NewReader(s)).Decode()
	if err != nil {
		t.Fatal(err)
	}
	return cal
}

// moveTo puts date rid of cal at hour, and drop leaves it out, as the organizer's client does.
func moveTo(t *testing.T, cal *ical.Calendar, rid, start string) *ical.Calendar {
	t.Helper()
	c, err := calendar.Date(cal, rid)
	if err != nil {
		t.Fatal(err)
	}
	if byRecurrence(cal)[rid] == nil {
		cal.Children = append(cal.Children, c)
	}
	c.Props.Get(ical.PropDateTimeStart).Value = start
	c.Props.Get(ical.PropDateTimeEnd).Value = start[:9] + "233000"
	return cal
}

func drop(t *testing.T, cal *ical.Calendar, rid string) *ical.Calendar {
	t.Helper()
	m, _ := calendar.Master(cal)
	p := ical.NewProp(ical.PropExceptionDates)
	p.Value = rid
	p.Params.Set("TZID", "Europe/Berlin")
	m.Props.Add(p)
	for i, c := range cal.Children {
		if recurrenceKey(c) == rid {
			cal.Children = append(cal.Children[:i], cal.Children[i+1:]...)
			break
		}
	}
	return cal
}

func says(t *testing.T, cal *ical.Calendar, want map[string]string) {
	t.Helper()
	for rid, ps := range want {
		if got := AnswerOn(cal, rid, benA); got != ps {
			t.Errorf("%q: %s, want %s", rid, got, ps)
		}
	}
}

func TestDatesMoved(t *testing.T) {
	plain := weekly(t)
	later := moveTo(t, weekly(t), d18, "20261218T140000")
	for name, c := range map[string]struct {
		before, after *ical.Calendar
		also          []string
		series        bool
		dates         map[string]bool
	}{
		"nothing":                     {plain, weekly(t), []string{d18}, false, nil},
		"a date moved":                {plain, later, nil, false, map[string]bool{d18: true}},
		"moved again":                 {later, moveTo(t, weekly(t), d18, "20261219T140000"), nil, false, map[string]bool{d18: true}},
		"back where it was":           {later, moveTo(t, weekly(t), d18, "20261218T090000"), nil, false, map[string]bool{d18: true}},
		"another date moved too":      {later, moveTo(t, moveTo(t, weekly(t), d18, "20261218T140000"), d25, "20261225T110000"), nil, false, map[string]bool{d25: true}},
		"onto another date":           {plain, moveTo(t, weekly(t), d18, "20261225T090000"), []string{d25}, false, map[string]bool{d18: true}},
		"left out":                    {plain, drop(t, weekly(t), d18), []string{d18, d25}, false, map[string]bool{d18: false}},
		"moved, then left out":        {later, drop(t, moveTo(t, weekly(t), d18, "20261218T140000"), d18), nil, false, map[string]bool{d18: false}},
		"back again":                  {drop(t, weekly(t), d18), weekly(t), []string{d18}, true, map[string]bool{d18: true}},
		"the series an hour later":    {later, weekly(t, "20261211T090000=>20261211T093000"), []string{d25}, true, map[string]bool{d18: false, d25: false}},
		"the series longer":           {later, moveTo(t, weekly(t, "20261211T100000=>20261211T110000"), d18, "20261218T140000"), []string{d25}, true, map[string]bool{d25: true}},
		"the series in another place": {later, moveTo(t, weekly(t, "LOCATION:room=>LOCATION:hall"), d18, "20261218T140000"), []string{d25}, true, map[string]bool{d18: true, d25: true}},
		"every day":                   {plain, weekly(t, "WEEKLY=>DAILY"), []string{d25}, true, nil},
		"another title":               {plain, weekly(t, "LOCATION:=>SUMMARY:s\r\nLOCATION:"), []string{d25}, false, nil},
	} {
		if got := SeriesMoved(c.before, c.after); got != c.series {
			t.Errorf("%s: the series: %v", name, got)
		}
		if got := DatesMoved(c.before, c.after, c.also...); !maps.Equal(got, c.dates) {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestAnswersToDates(t *testing.T) {
	cal := moveTo(t, weekly(t), d25, "20261225T140000")
	if err := AnswerDate(cal, d18, benA, "declined"); err != nil {
		t.Fatal(err)
	}
	says(t, cal, map[string]string{"": "NEEDS-ACTION", d18: "DECLINED", d25: "NEEDS-ACTION", d01: "NEEDS-ACTION"})
	if err := AnswerSeries(cal, benA, "ACCEPTED", map[string]bool{d18: true, d25: true}); err != nil {
		t.Fatal(err)
	}
	// Named as his own, the 25th has no answer yet: this is one.
	says(t, cal, map[string]string{"": "ACCEPTED", d18: "DECLINED", d25: "ACCEPTED", d01: "ACCEPTED"})
	if err := AnswerDate(cal, "20261219T090000", benA, "DECLINED"); err == nil {
		t.Fatal("answered for a date that isn't one")
	}
	AskAgain(cal, d25, annaA)
	AskAgain(cal, d01, annaA) // no change of its own
	says(t, cal, map[string]string{"": "ACCEPTED", d18: "DECLINED", d25: "NEEDS-ACTION", d01: "ACCEPTED"})
	if AnswerOn(cal, d25, annaA) != "ACCEPTED" {
		t.Fatal("the organizer was asked")
	}
}

// Ben said yes to the series and no to the 18th; what is left of that after each update.
func TestSeriesCopy(t *testing.T) {
	have := func() *ical.Calendar {
		cal := moveTo(t, weekly(t), d25, "20261225T140000")
		if err := AnswerSeries(cal, benA, "ACCEPTED", nil); err != nil {
			t.Fatal(err)
		}
		if err := AnswerDate(cal, d18, benA, "DECLINED"); err != nil {
			t.Fatal(err)
		}
		return cal
	}
	moved25 := func(edits ...string) *ical.Calendar { return moveTo(t, weekly(t, edits...), d25, "20261225T140000") }
	const no, yes, ask = "DECLINED", "ACCEPTED", "NEEDS-ACTION"
	for name, c := range map[string]struct {
		request *ical.Calendar
		want    map[string]string
		events  int
	}{
		"another title":        {moved25("LOCATION:=>SUMMARY:s\r\nLOCATION:"), map[string]string{"": yes, d18: no, d25: yes, d01: yes}, 3},
		"another date moved":   {moveTo(t, moved25(), d01, "20270101T120000"), map[string]string{"": yes, d18: no, d25: yes, d01: ask}, 4},
		"his date moved":       {moveTo(t, moved25(), d18, "20261218T120000"), map[string]string{"": yes, d18: ask, d25: yes}, 3},
		"the 25th once more":   {moveTo(t, weekly(t), d25, "20261225T150000"), map[string]string{"": yes, d18: no, d25: ask}, 3},
		"the 25th as at first": {weekly(t), map[string]string{"": yes, d18: no, d25: yes}, 2},
		"his date left out":    {drop(t, moved25(), d18), map[string]string{"": yes, d18: ask, d25: yes}, 2},
		"the series moved":     {weekly(t, "T090000=>T093000"), map[string]string{"": ask, d18: ask, d25: ask}, 1},
		"every day":            {weekly(t, "WEEKLY=>DAILY"), map[string]string{"": ask, d18: no, "20261219T090000": ask}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := SeriesCopy(c.request, have(), benA, nil)
			if err != nil {
				t.Fatal(err)
			}
			says(t, got, c.want)
			if n := len(events(got)); n != c.events || !calendar.ShareableSeries(got) {
				t.Errorf("%d events, shareable %v", n, calendar.ShareableSeries(got))
			}
		})
	}
	// The same answer as to the series: only for a date answered on its own does the copy go on saying so.
	same := weekly(t)
	if err := errors.Join(AnswerSeries(same, benA, yes, nil), AnswerDate(same, d18, benA, yes)); err != nil {
		t.Fatal(err)
	}
	for own, want := range map[bool][]string{false: {""}, true: {"", d18}} {
		got, err := SeriesCopy(weekly(t), same, benA, map[string]bool{d18: own})
		if err != nil || !slices.Equal(Dates(got), want) {
			t.Errorf("own %v: %v, %v", own, Dates(got), err)
		}
	}
	first, err := SeriesCopy(moveTo(t, weekly(t, "PARTSTAT=NEEDS-ACTION=>PARTSTAT=ACCEPTED"), d18, "20261218T120000"), nil, benA, nil)
	if err != nil {
		t.Fatal(err)
	}
	says(t, first, map[string]string{"": ask, d18: ask}) // never the organizer's word for it
}
