package clientcore

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
	// The js/wasm CI run has no zone database of its own.
	_ "time/tzdata"

	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

const event = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:obj-1\r\nDTSTAMP:20261215T090000Z\r\nDTSTART:20261216T100000Z\r\nDTEND:20261216T103000Z\r\nSUMMARY:MARKER title\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func TestHandoffRoundTrip(t *testing.T) {
	seed, public, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pub, err := xwing.ParsePublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	info, aad, secret := []byte("handoff info"), []byte("bound coordinates"), []byte("fixture")
	sealed, err := xwing.Seal(pub, info, aad, secret)
	if err != nil {
		t.Fatal(err)
	}
	got, err := OpenHandoff(seed, info, aad, sealed)
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("open: %q %v", got, err)
	}
	if _, err := OpenHandoff(seed, info, nil, sealed); err == nil {
		t.Fatal("opened with the wrong coordinates")
	}
	other, _, _ := GenerateKeyPair()
	if _, err := OpenHandoff(other, info, aad, sealed); err == nil {
		t.Fatal("opened with another key")
	}
}

func TestSplitKeepsContentOutOfTheSkeleton(t *testing.T) {
	skel, base, err := SplitObject([]byte(event))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(skel, []byte("MARKER")) || !bytes.Contains(skel, []byte("DTSTART")) {
		t.Fatalf("skeleton %q", skel)
	}
	decoded, err := skeleton.DecodeBase(base)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(decoded.ICal, []byte("MARKER title")) {
		t.Fatal("base does not carry the title")
	}
	if _, _, err := SplitObject([]byte("not a calendar")); err == nil {
		t.Fatal("split a non-calendar")
	}
}

func TestBounded(t *testing.T) {
	if !Bounded(nil, make([]byte, MaxInput)) || Bounded(make([]byte, MaxInput+1)) {
		t.Fatal("bound")
	}
}

// A recurring skeleton with an exception and an override, and an all-day event: what the views
// get back, in the viewer's zone, from the readable parts only.
const skeletonCal = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\n" +
	"BEGIN:VEVENT\r\nUID:weekly\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Europe/London:20261201T100000\r\nDTEND;TZID=Europe/London:20261201T103000\r\nRRULE:FREQ=WEEKLY;COUNT=4\r\nEXDATE;TZID=Europe/London:20261208T100000\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:weekly\r\nDTSTAMP:20261201T000000Z\r\nRECURRENCE-ID;TZID=Europe/London:20261215T100000\r\nDTSTART;TZID=Europe/London:20261215T140000\r\nDTEND;TZID=Europe/London:20261215T150000\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:holiday\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;VALUE=DATE:20261225\r\nDTEND;VALUE=DATE:20261227\r\nEND:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

func TestExpandSkeleton(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)
	raw, err := ExpandSkeleton([]byte(skeletonCal), from, to, "America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	var got []Occurrence
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	ms := func(s string) int64 {
		tm, _ := time.Parse(time.RFC3339, s)
		return tm.UnixMilli()
	}
	want := []Occurrence{
		{UID: "weekly", RecurrenceID: got[0].RecurrenceID, StartMillis: ms("2026-12-01T10:00:00Z"), EndMillis: ms("2026-12-01T10:30:00Z")},
		{UID: "weekly", RecurrenceID: got[1].RecurrenceID, StartMillis: ms("2026-12-15T14:00:00Z"), EndMillis: ms("2026-12-15T15:00:00Z")},
		{UID: "weekly", RecurrenceID: got[2].RecurrenceID, StartMillis: ms("2026-12-22T10:00:00Z"), EndMillis: ms("2026-12-22T10:30:00Z")},
		{UID: "holiday", AllDay: true, FirstDate: "2026-12-25", EndDate: "2026-12-27"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d occurrences: %+v", len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("occurrence %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
	if got[0].RecurrenceID == "" || got[0].RecurrenceID == got[2].RecurrenceID {
		t.Errorf("recurrence IDs don't tell instances apart: %+v", got)
	}
	// All-day dates are the event's own dates for every viewer, east or west of UTC.
	tokyo, err := ExpandSkeleton([]byte(skeletonCal), from, to, "Asia/Tokyo")
	if err != nil || !strings.Contains(string(tokyo), `"first_date":"2026-12-25","end_date":"2026-12-27"`) {
		t.Fatalf("all-day in Tokyo: %s %v", tokyo, err)
	}
	if strings.Contains(string(raw), "MARKER") {
		t.Error("content leaked into the occurrences")
	}
}

func TestExpandSkeletonRefusesBadInput(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for name, call := range map[string]func() ([]byte, error){
		"reversed range": func() ([]byte, error) { return ExpandSkeleton([]byte(skeletonCal), from, from.Add(-time.Hour), "UTC") },
		"empty range":    func() ([]byte, error) { return ExpandSkeleton([]byte(skeletonCal), from, from, "UTC") },
		"too long": func() ([]byte, error) {
			return ExpandSkeleton([]byte(skeletonCal), from, from.Add(MaxWindow+time.Hour), "UTC")
		},
		"unknown zone": func() ([]byte, error) {
			return ExpandSkeleton([]byte(skeletonCal), from, from.Add(time.Hour), "Mars/Olympus")
		},
		"empty zone":     func() ([]byte, error) { return ExpandSkeleton([]byte(skeletonCal), from, from.Add(time.Hour), "") },
		"local zone":     func() ([]byte, error) { return ExpandSkeleton([]byte(skeletonCal), from, from.Add(time.Hour), "Local") },
		"not a calendar": func() ([]byte, error) { return ExpandSkeleton([]byte("nope"), from, from.Add(time.Hour), "UTC") },
		// Under MaxInput, but one parameter over calendar.MaxParamValue: refused before decoding.
		"long parameter": func() ([]byte, error) {
			long := strings.Replace(skeletonCal, "DTSTART;TZID=Europe/London:20261201T100000", "DTSTART;TZID="+strings.Repeat("A", calendar.MaxParamValue+1)+":20261201T100000", 1)
			return ExpandSkeleton([]byte(long), from, from.Add(time.Hour), "UTC")
		},
	} {
		if out, err := call(); err == nil {
			t.Errorf("%s: expanded %s", name, out)
		}
	}
	// A rule that would run past the engine's iteration budget shows only its first occurrence,
	// flagged partial, rather than spending the phone's time.
	minutely := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:d\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261201T000000Z\r\nDTEND:20261201T000100Z\r\nRRULE:FREQ=MINUTELY\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	raw, err := ExpandSkeleton([]byte(minutely), from, from.Add(48*time.Hour), "UTC")
	var got []Occurrence
	if err != nil || json.Unmarshal(raw, &got) != nil || len(got) != 1 || !got[0].Partial {
		t.Fatalf("runaway rule: %s %v", raw, err)
	}
}
