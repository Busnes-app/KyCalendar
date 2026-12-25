package calendar

import (
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
)

func sharedEvent(t *testing.T, lines string) *ical.Calendar {
	t.Helper()
	if !strings.Contains(lines, "DTSTART") {
		lines = "DTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\n" + lines
	}
	cal, err := ical.NewDecoder(strings.NewReader("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:u\r\nDTSTAMP:20261201T000000Z\r\n" +
		strings.TrimSuffix(lines, "\r\n") + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")).Decode()
	if err != nil {
		t.Fatal(err)
	}
	return cal
}

func TestShareable(t *testing.T) {
	for lines, want := range map[string]bool{
		"SUMMARY:once":     true,
		"RRULE:FREQ=DAILY": true,
		"RRULE:FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,WE":                                       true,
		"RRULE:FREQ=MONTHLY;BYDAY=-1FR;COUNT=6":                                          true,
		"RRULE:FREQ=YEARLY;BYHOUR=9\r\nEXDATE:20271210T090000Z":                          true,
		"RRULE:FREQ=HOURLY":                                                              false,
		"RRULE:FREQ=MINUTELY;COUNT=2":                                                    false,
		"rrule:freq=secondly":                                                            false,
		"RRULE:FREQ=DAILY;BYHOUR=9,15":                                                   false,
		"RRULE:FREQ=DAILY;BYMINUTE=0,1,2":                                                false,
		"RRULE:FREQ=DAILY;BYSECOND=0,1":                                                  false,
		"RRULE:FREQ=DAILY\r\nRRULE:FREQ=WEEKLY":                                          false,
		"RRULE:FREQ=NEVER":                                                               false,
		"RDATE:20261211T090000Z":                                                         false,
		"DTSTART:20261201T000000Z\r\nDTEND:20270101T000000Z\r\nRRULE:FREQ=DAILY":         true,
		"DTSTART:20261201T000000Z\r\nDTEND:20270101T000001Z\r\nRRULE:FREQ=DAILY":         false,
		"DTSTART:20261201T000000Z\r\nDURATION:P1000D\r\nRRULE:FREQ=WEEKLY":               false,
		"DTSTART;VALUE=DATE:20261201\r\nDTEND;VALUE=DATE:20301201\r\nRRULE:FREQ=MONTHLY": false,
		"DTSTART:20261201T000000Z\r\nDTEND:20301201T000000Z":                             true, // one entry, however long
	} {
		if got := Shareable(sharedEvent(t, lines).Children[0]); got != want {
			t.Errorf("%q: %v", lines, got)
		}
	}
}

func TestLastEnd(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// Without a zone it is a time of the calendar that shows it.
	floating := sharedEvent(t, "DTSTART:20261201T090000\r\nDTEND:20261201T100000\r\nRRULE:FREQ=DAILY;COUNT=2").Children[0]
	if end, ok := LastEnd(floating, ny); !ok || end.UTC().Format(time.RFC3339) != "2026-12-02T15:00:00Z" {
		t.Errorf("a time without a zone in New York: %v %v", end, ok)
	}
	for lines, want := range map[string]string{
		"SUMMARY:once":                                            "2026-12-10T10:00:00Z",
		"RRULE:FREQ=DAILY;COUNT=3":                                "2026-12-12T10:00:00Z",
		"RRULE:FREQ=WEEKLY;UNTIL=20261231T000000Z":                "2026-12-24T10:00:00Z",
		"RRULE:FREQ=DAILY":                                        "",
		"RRULE:FREQ=DAILY;COUNT=30000":                            "", // more than is worth counting
		"DTSTART;VALUE=DATE:20261201\r\nRRULE:FREQ=DAILY;COUNT=2": "2026-12-03T00:00:00Z",
		"DTSTART;TZID=Europe/Berlin:20270327T100000\r\nDTEND;TZID=Europe/Berlin:20270327T110000\r\nRRULE:FREQ=DAILY;COUNT=2": "2027-03-28T09:00:00Z",
	} {
		got := ""
		if end, ok := LastEnd(sharedEvent(t, lines).Children[0], time.UTC); ok {
			got = end.UTC().Format(time.RFC3339)
		}
		if got != want {
			t.Errorf("%q: %q, want %q", lines, got, want)
		}
	}
}
