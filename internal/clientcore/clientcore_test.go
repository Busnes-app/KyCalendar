package clientcore

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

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
