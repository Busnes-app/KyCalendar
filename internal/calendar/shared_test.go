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

// leftOut is one EXDATE with n values.
func leftOut(n int) string {
	return "EXDATE:" + strings.TrimSuffix(strings.Repeat("20270101T090000Z,", n), ",") + "\r\n"
}

func TestShareable(t *testing.T) {
	for lines, want := range map[string]bool{
		"SUMMARY:once":     true,
		"RRULE:FREQ=DAILY": true,
		"RRULE:FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,TH":                   true,
		"RRULE:FREQ=MONTHLY;BYDAY=2TH;COUNT=6":                       true,
		"RRULE:FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=8;WKST=SU": true,
		"RRULE:FREQ=YEARLY;BYHOUR=9\r\nEXDATE:20271210T090000Z":      true,
		"RRULE:FREQ=HOURLY":                     false,
		"RRULE:FREQ=MINUTELY;COUNT=2":           false,
		"rrule:freq=secondly":                   false,
		"RRULE:FREQ=DAILY;BYHOUR=9,15":          false,
		"RRULE:FREQ=DAILY;BYMINUTE=0,1,2":       false,
		"RRULE:FREQ=DAILY;BYSECOND=0,1":         false,
		"RRULE:FREQ=DAILY\r\nRRULE:FREQ=WEEKLY": false,
		"RRULE:FREQ=NEVER":                      false,
		"RDATE:20261211T090000Z":                false,
		"DTSTART:20261201T000000Z\r\nDTEND:20261208T000000Z\r\nRRULE:FREQ=DAILY":        true,
		"DTSTART:20261201T000000Z\r\nDTEND:20261208T000001Z\r\nRRULE:FREQ=DAILY":        false,
		"DTSTART;VALUE=DATE:20261201\r\nDTEND;VALUE=DATE:20261208\r\nRRULE:FREQ=WEEKLY": true,
		"DTSTART;VALUE=DATE:20261201\r\nDTEND;VALUE=DATE:20261209\r\nRRULE:FREQ=WEEKLY": false,
		// Seven days on the clock, an hour more because summer time ends in them.
		"DTSTART;TZID=Europe/Berlin:20261022T100000\r\nDTEND;TZID=Europe/Berlin:20261029T100000\r\nRRULE:FREQ=WEEKLY": true,
		"DTSTART:20261201T000000Z\r\nDURATION:P1000D\r\nRRULE:FREQ=WEEKLY":                                            false,
		"DTSTART;VALUE=DATE:20261201\r\nDTEND;VALUE=DATE:20301201\r\nRRULE:FREQ=MONTHLY":                              false,
		"DTSTART:20261201T000000Z\r\nDTEND:20301201T000000Z":                                                          true, // one entry, however long

		// Its times can be read, also when it happens once.
		"DTSTART;X-A=1:tomorrow":                             false,
		"DTSTART:18000101T000000Z":                           false,
		"DTSTART:99990101T000000Z":                           false,
		"DTSTART:89991201T000000Z\r\nDTEND:90020101T000000Z": false,

		// Each part of the rule once, whatever case it is written in.
		"RRULE:FREQ=DAILY;UNTIL=20261212T090000Z;UNTIL=20271212T090000Z": false,
		"RRULE:FREQ=DAILY;UNTIL=20261212T090000Z;until=20271212T090000Z": false,
		"RRULE:FREQ=DAILY;FREQ=WEEKLY":                                   false,
		"RRULE:FREQ=DAILY;COUNT=2;UNTIL=20261212T090000Z":                false,
		"RRULE:FREQ=DAILY;COUNT=2;Until=20261212T090000Z":                false,
		"RRULE:FREQ=DAILY;COUNT=20000":                                   true,
		"RRULE:FREQ=DAILY;COUNT=20001":                                   false,
		"RRULE:FREQ=DAILY;COUNT=0":                                       false,
		"RRULE:FREQ=DAILY;COUNT=-1":                                      false,
		"RRULE:FREQ=DAILY;INTERVAL=0":                                    false,
		"RRULE:FREQ=DAILY;INTERVAL=-1":                                   false,
		"RRULE:FREQ=YEARLY;BYEASTER=0":                                   false,
		"RRULE:FREQ=DAILY;DTSTART=20261210T090000Z":                      false,

		// The first date is one of the rule's, so no rule searches for one that never comes.
		"DTSTART:20261209T090000Z\r\nRRULE:FREQ=DAILY;INTERVAL=7;BYDAY=TU":            false,
		"RRULE:FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,WE":                                    false,
		"RRULE:FREQ=MONTHLY;BYDAY=-1FR;COUNT=6":                                       false,
		"RRULE:FREQ=DAILY;BYHOUR=10":                                                  false,
		"RRULE:FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=30":                                   false,
		"RRULE:FREQ=MONTHLY;BYDAY=6MO":                                                false,
		"RRULE:FREQ=DAILY;UNTIL=20261210T090000Z":                                     true,
		"RRULE:FREQ=DAILY;UNTIL=20261210T085959Z":                                     false,
		"DTSTART;VALUE=DATE:20261210\r\nRRULE:FREQ=DAILY;UNTIL=20261210":              true,
		"DTSTART;VALUE=DATE:20261210\r\nRRULE:FREQ=DAILY;UNTIL=20261210T000000Z":      true,
		"DTSTART;VALUE=DATE:20261210\r\nRRULE:FREQ=DAILY;UNTIL=20261209T235959Z":      false,
		"DTSTART;TZID=America/New_York:20261210T200000\r\nRRULE:FREQ=WEEKLY;BYDAY=TH": true, // a Friday in UTC
		"DTSTART:20261210T090000\r\nRRULE:FREQ=DAILY;UNTIL=20261212T090000":           true,
		"DTSTART:20261210T090000\r\nRRULE:FREQ=DAILY;UNTIL=20261212T090000Z":          false, // another end in every zone

		"RRULE:FREQ=DAILY\r\n" + leftOut(500):                true,
		"RRULE:FREQ=DAILY\r\n" + leftOut(501):                false,
		"RRULE:FREQ=DAILY\r\n" + leftOut(250) + leftOut(251): false,
		leftOut(501): false,
	} {
		if got := Shareable(sharedEvent(t, lines).Children[0]); got != want {
			t.Errorf("%q: %v", lines, got)
		}
	}
}

// Every part of a message is read by somebody else: one without a start has no times.
func TestShareableNeedsAStart(t *testing.T) {
	ev := sharedEvent(t, "SUMMARY:once").Children[0]
	delete(ev.Props, ical.PropDateTimeStart)
	if Shareable(ev) {
		t.Error("an event without DTSTART")
	}
}

// What Shareable takes is stepped through at once, so nobody waits for a rule that has no more dates.
func TestShareableRulesAreQuick(t *testing.T) {
	for _, rule := range []string{"FREQ=DAILY;INTERVAL=7;BYDAY=TH", "FREQ=DAILY;INTERVAL=13;BYDAY=TH;BYMONTH=12;BYMONTHDAY=10", "FREQ=MONTHLY;INTERVAL=11;BYDAY=TH;BYMONTHDAY=10",
		"FREQ=YEARLY;INTERVAL=7;BYDAY=TH;BYMONTH=12;BYMONTHDAY=10", "FREQ=WEEKLY;INTERVAL=53;BYMONTH=12", "FREQ=DAILY;INTERVAL=146097"} {
		ev := sharedEvent(t, "RRULE:"+rule+";UNTIL=20900101T000000Z").Children[0]
		begun := time.Now()
		if !Shareable(ev) {
			t.Errorf("%s is refused", rule)
		} else if _, ok := LastEnd(ev, time.UTC); !ok {
			t.Errorf("%s has no last date", rule)
		}
		if took := time.Since(begun); took > 200*time.Millisecond {
			t.Errorf("%s took %v", rule, took)
		}
	}
}

// A whole-day series ends on the same date for everybody, however its end is written, and is found on it.
func TestLastEndOfWholeDays(t *testing.T) {
	for _, until := range []string{"20261203", "20261203T000000Z", "20261203T235959Z"} {
		ev := sharedEvent(t, "DTSTART;VALUE=DATE:20261201\r\nRRULE:FREQ=DAILY;UNTIL="+until).Children[0]
		for _, zone := range []string{"America/New_York", "UTC", "Pacific/Auckland"} {
			loc, err := time.LoadLocation(zone)
			if err != nil {
				t.Fatal(err)
			}
			if end, ok := LastEnd(ev, loc); !ok || end.In(loc).Format("2006-01-02T15:04") != "2026-12-04T00:00" {
				t.Errorf("%s in %s: %v %v", until, zone, end, ok)
			}
		}
		o, err := Inspect(&ical.Calendar{Component: &ical.Component{Name: ical.CompCalendar, Children: []*ical.Component{ev}}})
		if last := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC).Unix(); err != nil || (o.LastEnd != nil && *o.LastEnd < last) {
			t.Errorf("%s: indexed as %+v, %v, before its last day is over", until, o, err)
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
