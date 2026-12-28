package clientcore

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	// The js/wasm CI run has no zone database of its own.
	_ "time/tzdata"

	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/emersion/go-ical"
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
	raw, err := ExpandSkeleton([]byte(skeletonCal), from, to, "America/New_York", "")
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
	tokyo, err := ExpandSkeleton([]byte(skeletonCal), from, to, "Asia/Tokyo", "")
	if err != nil || !strings.Contains(string(tokyo), `"first_date":"2026-12-25","end_date":"2026-12-27"`) {
		t.Fatalf("all-day in Tokyo: %s %v", tokyo, err)
	}
	if strings.Contains(string(raw), "MARKER") {
		t.Error("content leaked into the occurrences")
	}
}

// A date that was called off or that the viewer said no to says so, each date by itself. Nobody else's
// answer counts, and nobody declines a meeting of their own.
func TestExpandSkeletonSaysWhatIsOff(t *testing.T) {
	date := func(head, status, alice string) string {
		return "BEGIN:VEVENT\r\nUID:lunch\r\nDTSTAMP:20261201T000000Z\r\n" + head + status + "ORGANIZER:mailto:bob@example.test\r\n" +
			"ATTENDEE;PARTSTAT=DECLINED:mailto:cleo@example.test\r\nATTENDEE;PARTSTAT=" + alice + ":mailto:Alice@example.test\r\nEND:VEVENT\r\n"
	}
	series := "DTSTART:20261214T090000Z\r\nDURATION:PT1H\r\nRRULE:FREQ=DAILY;COUNT=3\r\n"
	single := "RECURRENCE-ID:20261215T090000Z\r\nDTSTART:20261215T100000Z\r\nDURATION:PT1H\r\n"
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for what, c := range map[string]struct {
		events, self, want string // one letter an occurrence: x cancelled, n declined, b both, - neither
	}{
		"accepted":                {date(series, "", "ACCEPTED"), "mailto:alice@example.test", "---"},
		"not answered":            {date(series, "", "NEEDS-ACTION"), "mailto:alice@example.test", "---"},
		"declined":                {date(series, "", "DECLINED"), "mailto:alice@example.test", "nnn"},
		"declined, self in caps":  {date(series, "", "declined"), "mailto:ALICE@example.test", "nnn"},
		"no address given":        {date(series, "", "DECLINED"), "", "---"},
		"not invited":             {date(series, "", "DECLINED"), "mailto:dan@example.test", "---"},
		"the organizer":           {strings.Replace(date(series, "", "ACCEPTED"), "cleo@", "bob@", 1), "mailto:bob@example.test", "---"},
		"one date declined":       {date(series, "", "ACCEPTED") + date(single, "", "DECLINED"), "mailto:alice@example.test", "-n-"},
		"one date accepted":       {date(series, "", "DECLINED") + date(single, "", "ACCEPTED"), "mailto:alice@example.test", "n-n"},
		"called off":              {date(series, "STATUS:cancelled\r\n", "ACCEPTED"), "", "xxx"},
		"one date called off":     {date(series, "STATUS:CONFIRMED\r\n", "ACCEPTED") + date(single, "STATUS:CANCELLED\r\n", "ACCEPTED"), "", "-x-"},
		"declined and called off": {date(series, "STATUS:CANCELLED\r\n", "DECLINED"), "mailto:alice@example.test", "bbb"},
	} {
		raw, err := ExpandSkeleton([]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\n"+c.events+"END:VCALENDAR\r\n"),
			from, from.AddDate(0, 1, 0), "UTC", itip.Address(c.self))
		var occ []Occurrence
		if err != nil || json.Unmarshal(raw, &occ) != nil {
			t.Errorf("%s: %s, %v", what, raw, err)
			continue
		}
		got := ""
		for _, o := range occ {
			switch {
			case o.Cancelled && o.Declined:
				got += "b"
			case o.Cancelled:
				got += "x"
			case o.Declined:
				got += "n"
			default:
				got += "-"
			}
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", what, got, c.want)
		}
	}
}

// What stays of a meeting that ended is no event in the calendar. One that was called off is.
func TestExpandSkeletonHidesAMark(t *testing.T) {
	mark := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nBEGIN:VEVENT\r\nUID:lunch\r\nSEQUENCE:2\r\nDTSTAMP:20261201T000000Z\r\n" +
		"DTSTART:20261214T090000Z\r\nORGANIZER:mailto:bob@example.test\r\nSTATUS:CANCELLED\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for what, c := range map[string]struct {
		cal   string
		shown bool
	}{"the mark": {mark, false}, "called off": {strings.Replace(mark, "STATUS:", "ATTENDEE:mailto:alice@example.test\r\nSTATUS:", 1), true}} {
		raw, err := ExpandSkeleton([]byte(c.cal), from, from.AddDate(0, 1, 0), "UTC", "")
		if err != nil || (string(raw) != "[]") != c.shown {
			t.Errorf("%s: %s, %v", what, raw, err)
		}
	}
}

func TestExpandSkeletonRefusesBadInput(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for name, call := range map[string]func() ([]byte, error){
		"reversed range": func() ([]byte, error) {
			return ExpandSkeleton([]byte(skeletonCal), from, from.Add(-time.Hour), "UTC", "")
		},
		"empty range": func() ([]byte, error) { return ExpandSkeleton([]byte(skeletonCal), from, from, "UTC", "") },
		"too long": func() ([]byte, error) {
			return ExpandSkeleton([]byte(skeletonCal), from, from.Add(MaxWindow+time.Hour), "UTC", "")
		},
		"unknown zone": func() ([]byte, error) {
			return ExpandSkeleton([]byte(skeletonCal), from, from.Add(time.Hour), "Mars/Olympus", "")
		},
		"empty zone": func() ([]byte, error) { return ExpandSkeleton([]byte(skeletonCal), from, from.Add(time.Hour), "", "") },
		"local zone": func() ([]byte, error) {
			return ExpandSkeleton([]byte(skeletonCal), from, from.Add(time.Hour), "Local", "")
		},
		"bad address": func() ([]byte, error) {
			return ExpandSkeleton([]byte(skeletonCal), from, from.Add(time.Hour), "UTC", "alice@example.test")
		},
		"not a calendar": func() ([]byte, error) { return ExpandSkeleton([]byte("nope"), from, from.Add(time.Hour), "UTC", "") },
		// Under MaxInput, but one parameter over calendar.MaxParamValue: refused before decoding.
		"long parameter": func() ([]byte, error) {
			long := strings.Replace(skeletonCal, "DTSTART;TZID=Europe/London:20261201T100000", "DTSTART;TZID="+strings.Repeat("A", calendar.MaxParamValue+1)+":20261201T100000", 1)
			return ExpandSkeleton([]byte(long), from, from.Add(time.Hour), "UTC", "")
		},
	} {
		if out, err := call(); err == nil {
			t.Errorf("%s: expanded %s", name, out)
		}
	}
	// A rule that would run past the engine's iteration budget shows only its first occurrence,
	// flagged partial, rather than spending the phone's time.
	minutely := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:d\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261201T000000Z\r\nDTEND:20261201T000100Z\r\nRRULE:FREQ=MINUTELY\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	raw, err := ExpandSkeleton([]byte(minutely), from, from.Add(48*time.Hour), "UTC", "")
	var got []Occurrence
	if err != nil || json.Unmarshal(raw, &got) != nil || len(got) != 1 || !got[0].Partial {
		t.Fatalf("runaway rule: %s %v", raw, err)
	}
}

func TestNewEditAndDeleteEvents(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	fields := `{"title":"Standup","location":"Room 1","description":"notes","start":"2026-12-21T09:00:00Z","end":"2026-12-21T09:15:00Z","zone":"Europe/London","repeat":{"freq":"weekly","weekdays":["MO","WE"]}}`
	raw, err := NewEvent([]byte(fields), now)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, want := range []string{"SUMMARY:Standup", "LOCATION:Room 1", "RRULE:FREQ=WEEKLY;BYDAY=MO,WE", "DTSTART;TZID=Europe/London:20261221T090000", "BEGIN:VTIMEZONE", "UID:"} {
		if !strings.Contains(s, want) {
			t.Errorf("new event lacks %q:\n%s", want, s)
		}
	}
	skel, _, err := SplitObject(raw)
	if err != nil || strings.Contains(string(skel), "Standup") {
		t.Fatalf("split: %v, skeleton shows the title: %v", err, strings.Contains(string(skel), "Standup"))
	}

	// Edit every occurrence, then move one.
	edited, err := EditEvent(raw, []byte(`{"fields":`+strings.Replace(fields, "Standup", "Daily standup", 1)+`,"scope":"all"}`), now)
	if err != nil || !strings.Contains(string(edited), "SUMMARY:Daily standup") {
		t.Fatalf("edit all: %v\n%s", err, edited)
	}
	// Occurrence keys are what the expansion reports, not a form picked by hand: for a TZID
	// master that is the UTC instant (Europe/London is UTC+0 in December).
	cal, err := ical.NewDecoder(bytes.NewReader(edited)).Decode()
	if err != nil {
		t.Fatal(err)
	}
	insts, err := calendar.Expand(cal, time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC), time.UTC, 10)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, in := range insts {
		keys = append(keys, in.RecurrenceID)
	}
	if want := []string{"20261221T090000Z", "20261223T090000Z"}; !slices.Equal(keys, want) {
		t.Fatalf("occurrence keys %v, want %v", keys, want)
	}
	moved := strings.NewReplacer("2026-12-21T09:00:00Z", "2026-12-23T10:00:00Z", "2026-12-21T09:15:00Z", "2026-12-23T10:15:00Z").Replace(fields)
	one, err := EditEvent(edited, []byte(`{"fields":`+moved+`,"scope":"this","recurrence_id":"20261223T090000Z"}`), now)
	if err != nil || !strings.Contains(string(one), "RECURRENCE-ID") {
		t.Fatalf("edit one: %v\n%s", err, one)
	}

	// Delete one occurrence; deleting the only occurrence asks for the whole object to go.
	less, err := DeleteOccurrence(raw, "20261221T090000Z", now)
	if err != nil || !strings.Contains(string(less), "EXDATE") {
		t.Fatalf("delete one: %v\n%s", err, less)
	}
	// An object holding a single invited occurrence (no master) goes whole.
	instance := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:inv\r\nDTSTAMP:20261201T000000Z\r\nRECURRENCE-ID:20261221T090000Z\r\nDTSTART:20261221T090000Z\r\nDTEND:20261221T100000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if _, err := DeleteOccurrence([]byte(instance), "20261221T090000Z", now); !errors.Is(err, ErrDeleteWhole) {
		t.Fatalf("deleting the only occurrence: %v", err)
	}
	// A one-off event has no occurrence to remove on its own: the client deletes the object.
	once, _ := NewEvent([]byte(`{"title":"Once","start":"2026-12-21","end":"2026-12-22","all_day":true}`), now)
	if _, err := DeleteOccurrence(once, "20261221", now); err == nil || errors.Is(err, ErrDeleteWhole) {
		t.Fatalf("deleting one occurrence of a one-off event: %v", err)
	}
}

func TestEventInputIsCheckedAtTheBoundary(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	good := `{"title":"T","start":"2026-12-21T09:00:00Z","end":"2026-12-21T10:00:00Z","zone":"UTC"}`
	if _, err := NewEvent([]byte(good), now); err != nil {
		t.Fatal(err)
	}
	for name, fields := range map[string]string{
		"control character": `{"title":"a\u0007b","start":"2026-12-21T09:00:00Z","end":"2026-12-21T10:00:00Z","zone":"UTC"}`,
		"no zone":           `{"title":"T","start":"2026-12-21T09:00:00Z","end":"2026-12-21T10:00:00Z"}`,
		"end before start":  `{"title":"T","start":"2026-12-21T09:00:00Z","end":"2026-12-21T08:00:00Z","zone":"UTC"}`,
		"custom on create":  `{"title":"T","start":"2026-12-21T09:00:00Z","end":"2026-12-21T10:00:00Z","zone":"UTC","repeat":{"freq":"custom"}}`,
		"unknown field":     `{"title":"T","start":"2026-12-21T09:00:00Z","end":"2026-12-21T10:00:00Z","zone":"UTC","x":1}`,
		"trailing data":     good + `{}`,
		"trailing brace":    good + `}`,
		"trailing bracket":  good + ` ]`,
		"title too long":    `{"title":"` + strings.Repeat("a", calendar.MaxEventTitleBytes+1) + `","start":"2026-12-21T09:00:00Z","end":"2026-12-21T10:00:00Z","zone":"UTC"}`,
	} {
		if out, err := NewEvent([]byte(fields), now); err == nil {
			t.Errorf("%s: built %s", name, out)
		}
	}
	raw, _ := NewEvent([]byte(good), now)
	if _, err := EditEvent(raw, []byte(`{"fields":`+good+`,"scope":"some"}`), now); err == nil {
		t.Error("an unknown scope was applied")
	}
	// An object with a parameter over calendar.MaxParamValue is refused before decoding.
	long := []byte(strings.Replace(string(raw), "BEGIN:VEVENT", "BEGIN:VEVENT\r\nX-LONG;X-P="+strings.Repeat("A", calendar.MaxParamValue+1)+":v", 1))
	if _, err := EditEvent(long, []byte(`{"fields":`+good+`}`), now); err == nil {
		t.Error("an object with an over-long parameter was edited")
	}
	if _, err := DeleteOccurrence(long, "20261221T090000Z", now); err == nil || strings.Contains(err.Error(), "no such") {
		t.Errorf("an object with an over-long parameter was decoded: %v", err)
	}
}

func TestNewAndEditTasks(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	fields := `{"title":"MARKER file taxes","notes":"receipts","due":"2026-12-21","priority":1,"tags":["home","money"],"rrule":"FREQ=WEEKLY","reminders":[{"before_min":60}]}`
	raw, err := NewTask([]byte(fields), now)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, want := range []string{"BEGIN:VTODO", "SUMMARY:MARKER file taxes", "DUE;VALUE=DATE:20261221", "RRULE:FREQ=WEEKLY", "PRIORITY:1", "BEGIN:VALARM", "UID:"} {
		if !strings.Contains(s, want) {
			t.Errorf("new task lacks %q:\n%s", want, s)
		}
	}
	if skel, _, err := SplitObject(raw); err != nil || strings.Contains(string(skel), "MARKER") {
		t.Fatalf("split: %v; skeleton shows the title: %v", err, strings.Contains(string(skel), "MARKER"))
	}
	done, err := EditTask(raw, []byte(`{"status":"COMPLETED"}`), "Europe/London", now)
	if err != nil {
		t.Fatal(err)
	}
	// A repeating task advances to its next due date when completed (tasks.Apply).
	if !strings.Contains(string(done), "DUE;VALUE=DATE:20261228") {
		t.Errorf("completing a weekly task did not advance it:\n%s", done)
	}
	renamed, err := EditTask(raw, []byte(`{"title":"Pay"}`), "Europe/London", now)
	if err != nil || !strings.Contains(string(renamed), "SUMMARY:Pay") || !strings.Contains(string(renamed), "RRULE:FREQ=WEEKLY") {
		t.Fatalf("rename kept the rest? %v\n%s", err, renamed)
	}
}

func TestTaskInputIsCheckedAtTheBoundary(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	for name, fields := range map[string]string{
		"empty title":    `{"title":"  "}`,
		"priority 10":    `{"title":"T","priority":10}`,
		"hourly repeat":  `{"title":"T","rrule":"FREQ=HOURLY"}`,
		"bad due":        `{"title":"T","due":"tomorrow"}`,
		"comma tag":      `{"title":"T","tags":["a,b"]}`,
		"bad reminder":   `{"title":"T","reminders":[{"before_min":5,"at":"2026-12-21T09:00:00Z"}]}`,
		"unknown status": `{"title":"T","status":"DONE"}`,
		"unknown field":  `{"title":"T","colour":"red"}`,
		"trailing brace": `{"title":"T"}}`,
	} {
		if out, err := NewTask([]byte(fields), now); err == nil {
			t.Errorf("%s: built %s", name, out)
		}
	}
	raw, _ := NewTask([]byte(`{"title":"T"}`), now)
	for _, zone := range []string{"", "Local", "Mars/Olympus"} {
		if _, err := EditTask(raw, []byte(`{"title":"U"}`), zone, now); err == nil {
			t.Errorf("zone %q was accepted", zone)
		}
	}
}

func TestPlainAddress(t *testing.T) {
	for email, want := range map[string]bool{"kim@example.test": true, "Kim@Example.TEST": true, "j\u00F6rg@example.test": true,
		"\u212Aim@example.test": false, "k\u0130m@example.test": false, "J\u00D6RG@example.test": false, // K and I of their own, and an upper case that isn't A to Z
		"kim@example.test ": false, " kim@example.test": false, "kim": false, "": false} {
		if got := PlainAddress(email); got != want {
			t.Errorf("PlainAddress(%q) = %v", email, got)
		}
	}
}
