package clientcore

import (
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// A phone's own key writes only where the account is the one holder there ever was, and in no subscription.
func TestPhoneRefusal(t *testing.T) {
	f := loadFixture(t)
	a := f.unlock(t)
	own := func(change func(*Collection)) *Collection {
		c := *must(a.OpenCollection(f.Tasks))(t)
		change(&c)
		return &c
	}
	onceShared := must(a.OpenCollection(f.Calendar))(t)
	onceShared.granted = false // its chain alone names the other holder
	for name, c := range map[string]struct {
		c    *Collection
		want error
	}{
		"own":               {own(func(*Collection) {}), nil},
		"written as editor": {own(func(c *Collection) { c.Role = "editor" }), RefusedShared},
		"granted":           {own(func(c *Collection) { c.granted = true }), RefusedShared},
		"once shared":       {onceShared, RefusedShared},
		"a subscription": {own(func(c *Collection) {
			c.metadata = must(c.Key.SealCalendarMeta(c.Org, "x", FeedMarker))(t)
		}), RefusedReadOnly},
		"unreadable metadata": {own(func(c *Collection) { c.metadata = []byte("x") }), RefusedFailed},
		"doubted metadata": {own(func(c *Collection) {
			v, _ := contentkey.CalendarMetaVersion(c.metadata)
			c.doubted = map[uint64]bool{v: true}
		}), RefusedFailed},
		"due": {own(func(c *Collection) { c.Due = true }), RefusedDue},
	} {
		if err := c.c.PhoneRefusal(); err != c.want {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

// A phone's own key leaves a meeting and what stays of one to the web, also where the holder made it.
func TestPhoneEntryRefusal(t *testing.T) {
	plain := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nBEGIN:VEVENT\r\nUID:lunch\r\nDTSTAMP:20261201T000000Z\r\n" +
		"DTSTART:20261214T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	with := func(lines string) string { return strings.Replace(plain, "END:VEVENT", lines+"END:VEVENT", 1) }
	organizer := "ORGANIZER:mailto:alice@example.test\r\n"
	for name, c := range map[string]struct {
		skeleton string
		want     error
	}{
		"their own":           {plain, nil},
		"a meeting":           {with(organizer + "ATTENDEE:mailto:bob@example.test\r\n"), RefusedNotYours},
		"the mark of one":     {with(organizer + "STATUS:CANCELLED\r\n"), RefusedNotYours},
		"what doesn't decode": {"BEGIN:", RefusedNotYours},
	} {
		if err := PhoneEntryRefusal(PersonalItem{Skeleton: c.skeleton}); err != c.want {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}
