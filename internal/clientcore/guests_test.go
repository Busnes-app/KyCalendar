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
