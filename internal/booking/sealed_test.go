package booking

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
)

// What a booking page makes passes, as it is made, moved, called off or given a room; anything a
// stranger could put beside it doesn't.
func TestPlain(t *testing.T) {
	berlin := zone(t, "Europe/Berlin")
	now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	slot := Interval{Start: now.Add(24 * time.Hour), End: now.Add(25 * time.Hour)}
	written := func(change func(cal *ical.Calendar, ev *ical.Component)) []byte {
		t.Helper()
		cal, err := Event("u1", "type-1", "Intro call", "host@example.test", "vera@example.test", "Vera", "See https://example.test", "https://cal.example.test/book/m#x", berlin, slot, now)
		if err != nil {
			t.Fatal(err)
		}
		change(cal, eventIn(cal))
		var b bytes.Buffer
		if err := ical.NewEncoder(&b).Encode(cal); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	read := func(raw []byte) *ical.Calendar { // as it is opened
		t.Helper()
		cal, err := ical.NewDecoder(bytes.NewReader(raw)).Decode()
		if err != nil {
			t.Fatal(err)
		}
		return cal
	}
	set := func(name, value string) func(*ical.Calendar, *ical.Component) {
		return func(_ *ical.Calendar, ev *ical.Component) { setRaw(ev, name, value) }
	}
	param := func(prop, name, value string) func(*ical.Calendar, *ical.Component) {
		return func(_ *ical.Calendar, ev *ical.Component) { ev.Props.Get(prop).Params.Set(name, value) }
	}
	child := func(name string) func(*ical.Calendar, *ical.Component) {
		return func(cal *ical.Calendar, ev *ical.Component) {
			c := ical.NewComponent(name)
			setRaw(c, ical.PropUID, "u2")
			setRaw(c, ical.PropDateTimeStamp, "20261201T000000Z")
			setRaw(c, ical.PropDateTimeStart, "20261214T090000Z")
			cal.Children = append(cal.Children, c)
		}
	}
	room := func(cal *ical.Calendar, _ *ical.Component) {
		calendar.SetConference(cal, "https://meet.example.test/x")
	}
	for name, c := range map[string]struct {
		change      func(*ical.Calendar, *ical.Component)
		room, plain bool
	}{
		"as it is made": {func(*ical.Calendar, *ical.Component) {}, false, true},
		"moved": {func(cal *ical.Calendar, _ *ical.Component) {
			if err := Move(cal, Interval{Start: slot.Start.AddDate(0, 6, 0), End: slot.End.AddDate(0, 6, 0)}, berlin, now); err != nil {
				t.Fatal(err)
			}
		}, false, true},
		"called off":                 {set(ical.PropStatus, "CANCELLED"), false, true},
		"with the server's room":     {room, true, true},
		"with a room of its own":     {room, false, false},
		"repeated":                   {set(ical.PropRecurrenceRule, "FREQ=DAILY"), false, false},
		"on more days":               {set(ical.PropRecurrenceDates, "20270101T090000Z"), false, false},
		"with a day taken out":       {set(ical.PropExceptionDates, "20270101T090000Z"), false, false},
		"one changed occurrence":     {set(ical.PropRecurrenceID, "20270101T090000Z"), false, false},
		"with a file":                {set(ical.PropAttach, "https://example.test/file"), false, false},
		"with a link":                {set(ical.PropURL, "https://example.test"), false, false},
		"with a place":               {set(ical.PropLocation, "Here"), false, false},
		"with a property of its own": {set("X-OTHER", "1"), false, false},
		"with a linked title":        {param(ical.PropSummary, ical.ParamAltRep, "https://example.test"), false, false},
		"with a linked guest":        {param(ical.PropAttendee, ical.ParamDir, "https://example.test"), false, false},
		"with a linked calendar":     {func(cal *ical.Calendar, _ *ical.Component) { cal.Props.SetText("X-WR-CALNAME", "Other") }, false, false},
		"as an invitation":           {func(cal *ical.Calendar, _ *ical.Component) { cal.Props.SetText(ical.PropMethod, "REQUEST") }, false, false},
		"with a third person": {func(_ *ical.Calendar, ev *ical.Component) {
			p := ical.NewProp(ical.PropAttendee)
			p.Value = "mailto:eve@example.test"
			ev.Props.Add(p)
		}, false, false},
		"with an alarm": {func(_ *ical.Calendar, ev *ical.Component) {
			a := ical.NewComponent(ical.CompAlarm)
			setRaw(a, ical.PropAction, "DISPLAY")
			setRaw(a, ical.PropTrigger, "-PT5M")
			ev.Children = append(ev.Children, a)
		}, false, false},
		"with two titles in one":       {set(ical.PropSummary, "One,Two"), false, false},
		"with two descriptions in one": {set(ical.PropDescription, "One,Two"), false, false},
		"with a title that isn't text": {set(ical.PropSummary, `One\`), false, false},
		"with text on more lines":      {set(ical.PropDescription, `One\nTwo\, three`+"\tand"), false, true},
		"without a description":        {func(_ *ical.Calendar, ev *ical.Component) { ev.Props.Del(ical.PropDescription) }, false, true},
		"with a second event":          {child(ical.CompEvent), false, false},
		"with a task":                  {child(ical.CompToDo), false, false},
		"with a journal":               {child(ical.CompJournal), false, false},
		"with nothing": {func(cal *ical.Calendar, _ *ical.Component) {
			child(ical.CompToDo)(cal, nil)
			cal.Children = cal.Children[len(cal.Children)-1:]
		}, false, false},
	} {
		if cal := read(written(c.change)); Plain(cal, c.room) != c.plain {
			t.Errorf("%s: plain %v, want %v", name, !c.plain, c.plain)
		}
	}
	// What the encoder would never write, and the decoder reads all the same.
	raw := string(written(func(cal *ical.Calendar, ev *ical.Component) { ev.Props.SetText(ical.PropSummary, "Intro call") }))
	for name, c := range map[string][2]string{
		"in the title":          {"SUMMARY:Intro", "SUMMARY:Intro\rURL:https://example.test/x\rX:"},
		"in the description":    {"DESCRIPTION:Booked", "DESCRIPTION:Booked\rATTACH:https://example.test/x\rX:"},
		"in the visitor's name": {"CN=Vera", "CN=Ve\rra"},
		"in the calendar":       {"VERSION:2.0", "VERSION:2.0\rX"},
		"in a time zone":        {"TZID:Europe/Berlin", "TZID:Europe\r/Berlin"},
		"in a zone's rule":      {"TZOFFSETTO:+0100", "TZOFFSETTO:+0100\r"},
		"that ends text":        {"SUMMARY:Intro", "SUMMARY:Intro\x00"},
		"that deletes":          {"SUMMARY:Intro", "SUMMARY:Intro\x7f"},
	} {
		changed := strings.Replace(raw, c[0], c[1], 1)
		if changed == raw {
			t.Fatalf("%s: nothing to change in\n%s", name, raw)
		}
		if Plain(read([]byte(changed)), false) {
			t.Errorf("a control character %s: plain", name)
		}
	}
}
