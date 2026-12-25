package scheduling

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
)

// fullInbox is a store that holds only one account's scheduling inbox.
type fullInbox struct {
	store.Store
	store.E2EEStore
	items []store.SchedulingInboxItem
	read  int
}

func (f *fullInbox) E2EE() store.E2EEStore { return f }
func (f *fullInbox) InboxUIDs(context.Context, string) ([]string, error) {
	return []string{f.items[0].UID}, nil
}
func (f *fullInbox) InboxSkeletons(_ context.Context, _ string, _ []string, _ int, each func(store.SchedulingInboxItem) bool) error {
	for f.read = 0; f.read < len(f.items) && each(f.items[f.read]); f.read++ {
	}
	return nil
}

// What waits in the inbox has its own bounds: past its time only the newest few messages are read, and one
// whose dates don't fit any more is left out while a later one that fits still counts.
func TestReadInboxStaysWithinItsBounds(t *testing.T) {
	item := func(uid, rule string) store.SchedulingInboxItem {
		return store.SchedulingInboxItem{ID: uid, Method: "REQUEST", UID: uid, Skeleton: []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\n" +
			"PRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261209T090000Z\r\nDTSTART:20261214T090000Z\r\n" +
			"DTEND:20261214T100000Z\r\n" + rule + "ORGANIZER:mailto:a@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")}
	}
	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	count := func(items []store.SchedulingInboxItem, deadline time.Time) (read, periods int) {
		t.Helper()
		f := &fullInbox{items: items}
		latest, _, err := readInbox(t.Context(), f, &store.User{ID: "u"}, nil, true, "mailto:u@example.com", start, start.AddDate(0, 0, 50), deadline)
		if err != nil {
			t.Fatal(err)
		}
		for _, in := range latest {
			periods += len(in.busy)
		}
		return f.read, periods
	}
	var once, daily []store.SchedulingInboxItem
	for i := range minInboxItems + 10 {
		once = append(once, item(fmt.Sprintf("uid-%d", i), ""))
		daily = append(daily, item(fmt.Sprintf("uid-%d", i), "RRULE:FREQ=DAILY\r\n"))
	}
	if read, n := count(once, time.Now().Add(time.Minute)); read != len(once) || n != len(once) {
		t.Errorf("in time: %d read, %d periods", read, n)
	}
	if read, n := count(once, time.Now().Add(-time.Second)); read != minInboxItems || n != minInboxItems {
		t.Errorf("too late: %d read, %d periods, want %d", read, n, minInboxItems)
	}
	daily = append(daily, item("uid-few", "RRULE:FREQ=DAILY;COUNT=40\r\n"), item("uid-last", ""))
	daily[0] = item("uid-0", "") // so 19 series of 50 dates leave room for 49 more periods, not for 50
	if read, n := count(daily, time.Now().Add(time.Minute)); read != len(daily) || n != 1+19*50+40+1 {
		t.Errorf("full: %d read, %d periods", read, n)
	}
}
