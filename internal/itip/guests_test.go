package itip

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func guestCal(t *testing.T, lines ...string) string {
	t.Helper()
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//T//T//EN\r\nBEGIN:VEVENT\r\nUID:u\r\nDTSTAMP:20261201T090000Z\r\nDTSTART:20261214T090000Z\r\n" +
		strings.Join(lines, "\r\n") + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

func TestGuestsAndMarks(t *testing.T) {
	org, bob, carol := "ORGANIZER:mailto:alice@example.com", "ATTENDEE:mailto:Bob@example.com", "ATTENDEE;SCHEDULE-AGENT=NONE:mailto:carol@example.com"
	for _, c := range []struct {
		name         string
		lines        []string
		guests       []Address
		bad          bool
		shared, mark bool
	}{
		{name: "own event", lines: []string{"SEQUENCE:1"}},
		{name: "own cancelled event", lines: []string{"STATUS:CANCELLED"}},
		{name: "organizer alone, not cancelled", lines: []string{org}},
		{name: "guests, sorted, organizer left out", lines: []string{org, carol, bob, "ATTENDEE:mailto:alice@example.com"},
			guests: []Address{"mailto:bob@example.com", "mailto:carol@example.com"}, shared: true},
		{name: "a folded, lower-case line", lines: []string{org, "atten\r\n dee:mailto:bob@example.com"}, guests: []Address{"mailto:bob@example.com"}, shared: true},
		{name: "guests of nobody", lines: []string{bob}, guests: []Address{"mailto:bob@example.com"}, shared: true},
		{name: "cancelled with guests", lines: []string{org, bob, "STATUS:CANCELLED"}, guests: []Address{"mailto:bob@example.com"}, shared: true},
		{name: "a mark", lines: []string{org, "STATUS:cancelled"}, shared: true, mark: true},
		{name: "one guest twice", lines: []string{org, bob, "ATTENDEE:mailto:bob@example.com"}, guests: []Address{"mailto:bob@example.com"}, bad: true, shared: true},
		{name: "a guest without an address", lines: []string{org, "ATTENDEE:urn:uuid:1"}, bad: true, shared: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			cal, err := Decode([]byte(guestCal(t, c.lines...)))
			if err != nil {
				t.Fatal(err)
			}
			got, err := Guests(cal)
			if c.bad != errors.Is(err, ErrInvalid) || !slices.Equal(got, c.guests) {
				t.Fatalf("guests %v, %v", got, err)
			}
			if Shared(cal) != c.shared || Mark(cal) != c.mark {
				t.Fatalf("shared %t, mark %t", Shared(cal), Mark(cal))
			}
		})
	}
}
