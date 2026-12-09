package scheduling

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
)

// Free/busy's time budget covers decoding the inbox, not only expanding it: a request past
// maxFreeBusyTime stops before it decodes another skeleton.
func TestParseInboxStopsAtTheTimeBudget(t *testing.T) {
	var items []store.SchedulingInboxItem
	for i := range 3 {
		uid := fmt.Sprintf("uid-%d", i)
		items = append(items, store.SchedulingInboxItem{ID: uid, Method: "REQUEST", UID: uid, Skeleton: []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\n" +
			"PRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261209T090000Z\r\nDTSTART:20261214T090000Z\r\n" +
			"DTEND:20261214T100000Z\r\nORGANIZER:mailto:a@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")})
	}
	if got, err := parseInbox(items, time.Now()); err != nil || len(got) != 3 || got[0].organizer != "mailto:a@example.com" {
		t.Fatalf("within the budget: %+v, %v", got, err)
	}
	if _, err := parseInbox(items, time.Now().Add(-maxFreeBusyTime-time.Second)); !errors.Is(err, ErrFreeBusyTooBig) {
		t.Fatalf("past the budget: %v", err)
	}
}
