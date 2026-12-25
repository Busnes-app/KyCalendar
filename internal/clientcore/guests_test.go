package clientcore

import (
	"strings"
	"testing"
)

// An invitation that isn't filed yet shows a time without a zone where the calendar will lay it out.
func TestEventViewReadsTimesInTheViewersZone(t *testing.T) {
	object := []byte(strings.ReplaceAll(`BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//t//EN
BEGIN:VEVENT
UID:u1
DTSTAMP:20261201T000000Z
DTSTART:20261214T090000
DTEND:20261214T100000
END:VEVENT
END:VCALENDAR
`, "\n", "\r\n"))
	for zone, start := range map[string]string{"America/New_York": "2026-12-14T14:00:00Z", "": "2026-12-14T09:00:00Z"} {
		view, err := EventView("u1", zone, object)
		if err != nil || view["series_start"] != start {
			t.Errorf("in %q: %v %v, want %s", zone, view["series_start"], err, start)
		}
	}
}

// Guests are told when a series is over and in which zone it is: by its own start, not by how the text of
// its end looks.
func TestEventViewOfASeriesWithGuests(t *testing.T) {
	for name, c := range map[string]struct {
		start, rule, lastEnd, zone string
		unknown                    bool
	}{
		"all day":            {"DTSTART;VALUE=DATE:20261214", "FREQ=DAILY;COUNT=3", "2026-12-17", "", false},
		"all day, UTC end":   {"DTSTART;VALUE=DATE:20261214", "FREQ=DAILY;UNTIL=20261216T000000Z", "2026-12-17", "", false},
		"in a zone":          {"DTSTART;TZID=America/New_York:20261214T090000", "FREQ=DAILY;COUNT=3", "2026-12-16T14:00:00Z", "America/New_York", false},
		"in UTC, mislabeled": {"DTSTART;TZID=America/New_York:20261214T090000Z", "FREQ=DAILY;COUNT=3", "2026-12-16T09:00:00Z", "", false},
		"in an unknown zone": {"DTSTART;TZID=Mars/Olympus:20261214T090000", "FREQ=DAILY;COUNT=3", "2026-12-16T09:00:00Z", "Mars/Olympus", true},
	} {
		object := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:u1\r\nDTSTAMP:20261201T000000Z\r\n" +
			c.start + "\r\nRRULE:" + c.rule + "\r\nORGANIZER:mailto:a@example.test\r\nATTENDEE:mailto:b@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
		for _, viewer := range []string{"America/New_York", "Pacific/Auckland"} {
			view, err := EventView("u1", viewer, object)
			if err != nil || view["last_end"] != c.lastEnd || view["zone"] != c.zone || (view["unknown_zone"] == true) != c.unknown {
				t.Errorf("%s, seen from %s: last_end %v, zone %v, unknown %v, %v", name, viewer, view["last_end"], view["zone"], view["unknown_zone"], err)
			}
		}
	}
}
