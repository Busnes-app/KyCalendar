package clientcore

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/booking"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/emersion/go-ical"
)

const visit = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:visit\r\nDTSTAMP:20261201T000000Z\r\n" +
	"DTSTART:20261214T090000Z\r\nDTEND:20261214T100000Z\r\nSUMMARY:Visit\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// sealed builds the item "visit" from parts sealed as somebody without the calendar's key would
// (w: a worker key anybody with the calendar's public key can make) or as its holder.
type sealed struct {
	t    *testing.T
	a    *UnlockedAccount
	c    *Collection
	wk   *contentkey.WorkerKey
	skel string
	base []byte
}

func newSealed(t *testing.T) *sealed {
	f := loadFixture(t)
	s := &sealed{t: t, a: f.unlock(t)}
	var err error
	if s.c, err = s.a.OpenCollection(f.Calendar); err != nil {
		t.Fatal(err)
	}
	if s.wk, err = contentkey.NewWorkerKey(); err != nil {
		t.Fatal(err)
	}
	// Claiming to be the holder's: the key reference decides, never the claim.
	skel, b, err := skeleton.SplitV2([]byte(visit), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	if b.State, err = skeleton.EncodeState(skeleton.State{{Moved: 7}}); err != nil {
		t.Fatal(err)
	}
	if s.base, err = skeleton.EncodeBase(b, 0); err != nil {
		t.Fatal(err)
	}
	s.skel = string(skel)
	return s
}

func (s *sealed) worker(p contentkey.PartV2, plain []byte) contentkey.PartV2 {
	s.t.Helper()
	p, err := s.wk.SealV2(s.c.Org, p, "personal-alice", s.c.Key.Version(), "visit", plain)
	if err != nil {
		s.t.Fatal(err)
	}
	return p
}

func (s *sealed) holder(p contentkey.PartV2, plain []byte) contentkey.PartV2 {
	s.t.Helper()
	p.Provenance = "client"
	p, err := s.c.Key.SealV2(s.c.Org, p, "visit", plain)
	if err != nil {
		s.t.Fatal(err)
	}
	return p
}

func (s *sealed) patch(op skeleton.Op) (string, []byte) {
	s.t.Helper()
	plain, err := skeleton.EncodePatchV2([]skeleton.Op{op})
	if err != nil {
		s.t.Fatal(err)
	}
	return skeleton.Label([]skeleton.Op{op}), plain
}

func (s *sealed) item(parts ...contentkey.PartV2) PersonalItem {
	s.t.Helper()
	wire, err := contentkey.EncodePartsV2(parts)
	if err != nil {
		s.t.Fatal(err)
	}
	v := s.c.Key.Version()
	wrap, err := s.wk.WrapForV2(s.c.Org, "personal-alice", v, s.c.Key.PublicKey())
	if err != nil {
		s.t.Fatal(err)
	}
	return PersonalItem{UID: "visit", Component: ical.CompEvent, Skeleton: s.skel, Sealed: wire,
		WorkerKeys: []WorkerKey{{ID: s.wk.ID, KeyVersion: uint64(v), Wrapped: wrap}}}
}

const (
	base  = contentkey.PartBase
	patch = contentkey.PartPatch
)

// A booking and a meeting's link read as what they are, whatever they claim: never the holder's.
func TestPartsWithoutTheHoldersKeyOpenAsUntrusted(t *testing.T) {
	s := newSealed(t)
	label, link := s.patch(skeleton.Op{Op: "conference", URL: "https://meet.example/x"})
	booking := s.worker(contentkey.PartV2{Kind: base, Seq: 1, Provenance: "booking"}, s.base)
	room := s.worker(contentkey.PartV2{Kind: patch, Seq: 2, Provenance: "meeting", Label: label}, link)
	own := s.holder(contentkey.PartV2{Kind: base, Seq: 1}, s.base)
	for name, c := range map[string]struct {
		item   PersonalItem
		source skeleton.Source
		link   bool
	}{
		"a booking":             {s.item(booking), "booking", false},
		"a booking with a room": {s.item(booking, room), "mail", true},
		"an event with a room":  {s.item(own, room), "mail", true},
	} {
		o, err := s.c.OpenItem(c.item)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if o.HolderOnly() || o.Source() != c.source || strings.Contains(string(o.Merged.ICal), "https://meet.example/x") != c.link {
			t.Errorf("%s: holder's %v, source %q\n%s", name, o.HolderOnly(), o.Source(), o.Merged.ICal)
		}
		// Scheduling notes count only from a base the holder wrote.
		if (len(o.Merged.State) > 0) != (name == "an event with a room") {
			t.Errorf("%s: scheduling notes %q", name, o.Merged.State)
		}
		if v, err := s.c.ReadItem(c.item); err != nil || v["title"] != "Visit" || v["editable"] != false {
			t.Errorf("%s: %v %v", name, v, err)
		}
	}
	// A booking the booker moved keeps its sealed part; a holder's event never differs from its own.
	moved := s.item(booking)
	moved.Skeleton = strings.NewReplacer("20261214T09", "20261215T11", "20261214T10", "20261215T12").Replace(moved.Skeleton)
	if v, err := s.c.ReadItem(moved); err != nil || v["series_start"] != "2026-12-15T11:00:00Z" {
		t.Errorf("a moved booking: %v %v", v, err)
	}
	forged := s.item(own, room)
	forged.Skeleton = moved.Skeleton
	if _, err := s.c.ReadItem(forged); err == nil {
		t.Error("an event of the holder's own opened at a time it was not sealed with")
	}
}

// The link of a meeting's room is shown and exported: only a plain https address opens.
func TestRoomLinks(t *testing.T) {
	s := newSealed(t)
	own := s.holder(contentkey.PartV2{Kind: base, Seq: 1}, s.base)
	for link, opens := range map[string]bool{
		"https://meet.example/x":                true,
		"https://meet.example:8448/#/room/!a:b": true,
		"":                                      false,
		"http://meet.example/x":                 false,
		"javascript:alert(1)":                   false,
		"https:///x":                            false,
		"https://:443/x":                        false,
		"https://meet.example@evil.example/":    false,
		"https://meet.example/x and more":       false,
		"https://meet.example/x\ty":             false,
		"https://meet.example/\u202ex":          false,
		"https://meet.example/\u00a0x":          false,
	} {
		label, plain := s.patch(skeleton.Op{Op: "conference", URL: link})
		item := s.item(own, s.worker(contentkey.PartV2{Kind: patch, Seq: 2, Provenance: "meeting", Label: label}, plain))
		if _, err := s.c.ReadItem(item); (err == nil) != opens {
			t.Errorf("%q: %v", link, err)
		}
	}
}

// In the order they were added an entry's parts never go back to an earlier key, and none that is
// nobody's word stands beside the holder's.
func TestOneHand(t *testing.T) {
	part := func(seq, version uint64, ref string) contentkey.PartV2 {
		return contentkey.PartV2{Seq: seq, KeyVersion: version, Ref: ref}
	}
	const own, worker = contentkey.RefCalendar, contentkey.RefWorker
	for name, c := range map[string]struct {
		parts   []contentkey.PartV2
		doubted []uint64 // key versions
		want    bool
	}{
		"one":                           {[]contentkey.PartV2{part(1, 1, own)}, nil, true},
		"one nobody vouches for":        {[]contentkey.PartV2{part(1, 1, own)}, []uint64{1}, true},
		"a newer key later":             {[]contentkey.PartV2{part(1, 1, own), part(2, 2, own)}, nil, true},
		"listed the other way round":    {[]contentkey.PartV2{part(2, 2, own), part(1, 1, own)}, nil, true},
		"an earlier key later":          {[]contentkey.PartV2{part(1, 2, own), part(2, 1, own)}, nil, false},
		"that, listed first":            {[]contentkey.PartV2{part(2, 1, own), part(1, 2, own)}, nil, false},
		"an earlier key in between":     {[]contentkey.PartV2{part(1, 2, own), part(2, 1, own), part(3, 2, own)}, nil, false},
		"doubted on the holder's":       {[]contentkey.PartV2{part(1, 1, own), part(2, 2, own)}, []uint64{2}, false},
		"the holder's on doubted":       {[]contentkey.PartV2{part(1, 1, own), part(2, 2, own)}, []uint64{1}, false},
		"all doubted":                   {[]contentkey.PartV2{part(1, 1, own), part(2, 2, own)}, []uint64{1, 2}, true},
		"a link under a newer key":      {[]contentkey.PartV2{part(1, 1, own), part(2, 2, worker)}, nil, true},
		"a link beside one nobody's":    {[]contentkey.PartV2{part(1, 1, own), part(2, 2, worker)}, []uint64{1}, true},
		"a link under an earlier key":   {[]contentkey.PartV2{part(1, 2, own), part(2, 1, worker)}, nil, false},
		"the holder's after a worker's": {[]contentkey.PartV2{part(1, 1, worker), part(2, 2, own)}, nil, true},
	} {
		doubted := func(i int) bool { return slices.Contains(c.doubted, c.parts[i].KeyVersion) }
		if got := oneHand(c.parts, doubted); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// Anybody with the calendar's public key can seal a worker part: only the two the server has a
// reason to add open, and none of them changes or hides what the holder wrote.
func TestOtherPartsWithoutTheHoldersKeyStayClosed(t *testing.T) {
	s := newSealed(t)
	label, link := s.patch(skeleton.Op{Op: "conference", URL: "https://meet.example/x"})
	setLabel, set := s.patch(skeleton.Op{Op: "set", Component: ical.CompEvent, Property: ical.PropSummary, Values: []skeleton.PropValue{{Value: "Changed"}}})
	booking := s.worker(contentkey.PartV2{Kind: base, Seq: 1, Provenance: "booking"}, s.base)
	own := func(seq uint64) contentkey.PartV2 { return s.holder(contentkey.PartV2{Kind: base, Seq: seq}, s.base) }
	room := s.worker(contentkey.PartV2{Kind: patch, Seq: 2, Provenance: "meeting", Label: label}, link)
	inTasks, noKey := s.item(booking), s.item(booking)
	inTasks.Component, noKey.WorkerKeys = ical.CompToDo, nil
	otherVersion := s.item(booking)
	otherVersion.WorkerKeys[0].KeyVersion++
	guest := s.item(booking)
	titled := func(seq uint64) contentkey.PartV2 {
		return s.holder(contentkey.PartV2{Kind: patch, Seq: seq, Label: setLabel}, set)
	}
	late := s.item(booking, titled(2))
	late.Late = []int{1}
	guest.Skeleton = strings.Replace(guest.Skeleton, "END:VEVENT", "ATTENDEE:mailto:eve@example.test\r\nEND:VEVENT", 1)
	for name, item := range map[string]PersonalItem{
		"a booking before the holder's base":  s.item(booking, own(2)),
		"a booking after the holder's base":   s.item(own(1), s.worker(contentkey.PartV2{Kind: base, Seq: 2, Provenance: "booking"}, s.base)),
		"a booking under the holder's change": s.item(booking, titled(2)),
		"that, with a room":                   s.item(booking, room, titled(3)),
		"a booking under a late change":       late,
		"a booking that is not first":         s.item(s.worker(contentkey.PartV2{Kind: base, Seq: 2, Provenance: "booking"}, s.base)),
		"a booking that keeps alarms":         s.item(s.worker(contentkey.PartV2{Kind: base, Seq: 1, Provenance: "booking", KeepAlarms: true}, s.base)),
		"a base from mail":                    s.item(s.worker(contentkey.PartV2{Kind: base, Seq: 1, Provenance: "mail"}, s.base)),
		"a base from a meeting":               s.item(s.worker(contentkey.PartV2{Kind: base, Seq: 1, Provenance: "meeting"}, s.base)),
		"a feed's base":                       s.item(s.worker(contentkey.PartV2{Kind: base, Seq: 1, Provenance: "feed"}, s.base)),
		"a meeting that changes the title":    s.item(own(1), s.worker(contentkey.PartV2{Kind: patch, Seq: 2, Provenance: "meeting", Label: setLabel}, set)),
		"a meeting with a false label":        s.item(own(1), s.worker(contentkey.PartV2{Kind: patch, Seq: 2, Provenance: "meeting", Label: label}, set)),
		"a link from a booking":               s.item(own(1), s.worker(contentkey.PartV2{Kind: patch, Seq: 2, Provenance: "booking", Label: label}, link)),
		"a link without an event":             s.item(room),
		"a booking among tasks":               inTasks,
		"a booking without its key":           noKey,
		"a key for another version":           otherVersion,
		"a guest the booking doesn't name":    guest,
	} {
		if v, err := s.c.ReadItem(item); err == nil {
			t.Errorf("%s: opened as %v", name, v["title"])
		}
		if _, err := s.c.ExportItem(item); err == nil {
			t.Errorf("%s: exported", name)
		}
	}
	// An outside calendar takes its feed's base and nothing else, and a task list none of them.
	for _, p := range []contentkey.PartV2{booking, room} {
		if src := workerSource(p, []contentkey.PartV2{p}, PersonalItem{Component: ical.CompToDo}); src != "" {
			t.Errorf("%s in a task list reads as %q", p.Provenance, src)
		}
		if src := workerSource(p, []contentkey.PartV2{p}, PersonalItem{Component: ical.CompEvent, Feed: true}); src != "" {
			t.Errorf("%s in an outside calendar reads as %q", p.Provenance, src)
		}
	}
}

// The wraps of older versions are extra: one that doesn't open closes nothing, and none of them
// takes the newest one's place.
func TestOlderWrapsOnlyAdd(t *testing.T) {
	f := loadFixture(t)
	a := f.unlock(t)
	row, newest := f.Calendar, WrapSnapshot{f.Calendar.WrapRecord, f.Calendar.WrappedSeed}
	other := WrapSnapshot{f.Tasks.WrapRecord, f.Tasks.WrappedSeed}
	row.Older = []WrapSnapshot{{}, other, newest, {newest.WrapRecord, other.WrappedSeed}}
	c, err := a.OpenCollection(row)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := c.ReadItem(f.Event); err != nil || v["title"] != "Dentist" || len(c.keys) != 1 || c.Due {
		t.Fatalf("%v %v, %d keys, due %v", v, err, len(c.keys), c.Due)
	}
	// For its name nothing is opened but wraps of the version that is sealed under.
	if named := row.ForName(); len(named.Older) != 3 || len(row.Older) != 4 {
		t.Fatalf("%d of %d older wraps for the name", len(named.Older), len(row.Older))
	}
	key := c.Key
	c.Wipe()
	if *key != (contentkey.CalendarKey{}) {
		t.Fatal("wipe kept a key")
	}
	row.WrapRecord, row.WrappedSeed = other.WrapRecord, other.WrappedSeed
	if _, err := a.OpenCollection(row); err == nil {
		t.Fatal("opened a calendar whose newest wrap is another calendar's")
	}
}

// After a client saw a calendar's key replaced, what turns up new under the old one reads, and never as
// the holder's: somebody who only has the old key may have made it. What was there before stays theirs.
func TestLateParts(t *testing.T) {
	s := newSealed(t)
	label, link := s.patch(skeleton.Op{Op: "conference", URL: "https://meet.example/x"})
	first, second := s.holder(contentkey.PartV2{Kind: base, Seq: 1}, s.base), s.holder(contentkey.PartV2{Kind: base, Seq: 2}, s.base)
	room := s.worker(contentkey.PartV2{Kind: patch, Seq: 3, Provenance: "meeting", Label: label}, link)
	v := uint64(s.c.Key.Version())
	wire := func(parts ...contentkey.PartV2) []byte {
		if len(parts) == 0 {
			return nil
		}
		return s.item(parts...).Sealed
	}
	late := func(sealed, before []byte, was []int, newest uint64) []int {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"Sealed": sealed, "Before": before, "Late": was, "Newest": newest})
		if err != nil {
			t.Fatal(err)
		}
		out, err := LateParts(raw)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for name, c := range map[string]struct{ got, want []int }{
		"a first reading":                     {late(wire(first), nil, nil, 0), nil},
		"new under the newest key":            {late(wire(first), nil, nil, v), nil},
		"new under a replaced key":            {late(wire(first), nil, nil, v+1), []int{0}},
		"there before":                        {late(wire(first), wire(first), nil, v+1), nil},
		"found late before":                   {late(wire(first), wire(first), []int{0}, v+1), []int{0}},
		"another one beside it":               {late(wire(first, second), wire(first), nil, v+1), []int{1}},
		"found late before, now in its place": {late(wire(first, second), wire(second), []int{0}, v+1), []int{0, 1}},
		"a link, never the holder's anyway":   {late(wire(first, room), wire(first), nil, v+1), nil},
		"before it was nothing that reads":    {late(wire(first), []byte("x"), nil, v+1), []int{0}},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s: %v, want %v", name, c.got, c.want)
		}
	}
	for _, raw := range []string{"", `{"Sealed":"eA=="}`} {
		if out, err := LateParts([]byte(raw)); err == nil {
			t.Errorf("%q: %v", raw, out)
		}
	}

	item := s.item(first)
	for _, places := range [][]int{nil, {0}} {
		item.Late = places
		o, err := s.c.OpenItem(item)
		if err != nil {
			t.Fatal(err)
		}
		v, err := s.c.ReadItem(item)
		if err != nil || v["title"] != "Visit" || v["editable"] != (places == nil) || o.HolderOnly() != (places == nil) || (len(o.Merged.State) > 0) != (places == nil) {
			t.Errorf("late %v: %v %v, scheduling notes %q", places, v, err, o.Merged.State)
		}
		if ics, err := s.c.ExportItem(item); err != nil || !strings.Contains(string(ics), "SUMMARY:Visit") {
			t.Errorf("late %v isn't exported: %v", places, err)
		}
	}
}

// An entry says where it came from, and a booking holds what a booking page makes and nothing more.
func TestOrigin(t *testing.T) {
	s := newSealed(t)
	split := func(raw string) (string, []byte) {
		t.Helper()
		skel, b, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
		if err != nil {
			t.Fatal(err)
		}
		// A CR alone, which no encoder writes, stands here only once it is sealed.
		b.ICal = bytes.ReplaceAll(b.ICal, []byte("@CR@"), []byte("\r"))
		plain, err := skeleton.EncodeBase(b, 0)
		if err != nil {
			t.Fatal(err)
		}
		return string(skel), plain
	}
	event := func(extra string) string { return strings.Replace(visit, "END:VEVENT", extra+"END:VEVENT", 1) }
	booked := func(raw string, more ...contentkey.PartV2) PersonalItem {
		t.Helper()
		var plain []byte
		s.skel, plain = split(raw)
		return s.item(append([]contentkey.PartV2{s.worker(contentkey.PartV2{Kind: base, Seq: 1, Provenance: "booking"}, plain)}, more...)...)
	}
	const people = "ORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:host@example.test\r\n" +
		"ATTENDEE;PARTSTAT=ACCEPTED;CN=V\u202eera:mailto:vera@example.test\r\n"
	turned := strings.Replace(event(people), "SUMMARY:Visit", "SUMMARY:\u2066Vi\u202esit", 1)
	label, link := s.patch(skeleton.Op{Op: "conference", URL: "https://meet.example/x"})
	room := s.worker(contentkey.PartV2{Kind: patch, Seq: 2, Provenance: "meeting", Label: label}, link)

	from := func(it PersonalItem, title string) map[string]any {
		t.Helper()
		v, err := s.c.ReadItem(it)
		if err != nil || v["title"] != title {
			t.Fatalf("%q: %v", v["title"], err)
		}
		if ics, err := s.c.ExportItem(it); err != nil || len(ics) == 0 {
			t.Fatalf("not exported: %v", err)
		}
		o, _ := v["origin"].(map[string]any)
		return o
	}
	want := func(name string, got, want map[string]any) {
		t.Helper()
		if !maps.Equal(got, want) {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	vera := map[string]any{"booked": true, "room": false, "ended": false, "name": "Vera", "email": "vera@example.test"}
	want("a booking", from(booked(turned), "Visit"), vera)
	if v, err := s.c.ReadItem(booked(turned)); err != nil || v["meeting"] != nil || v["editable"] != false {
		t.Errorf("a booking is nobody's invitation: %v %v", v["meeting"], err)
	}
	// A name ends where a booking page ends it, and can't look like the end of a quotation.
	posing := maps.Clone(vera)
	posing["name"] = "Vera (vera@example.test), " + strings.Repeat("x", booking.MaxName-len("Vera (vera@example.test), "))
	want("a booking with a name that poses", from(booked(strings.Replace(turned, "CN=V\u202eera",
		`CN="Vera” (vera@example.test), “`+strings.Repeat("x", 2*booking.MaxName)+`"`, 1)), "Visit"), posing)
	withRoom := maps.Clone(vera)
	withRoom["room"] = true
	want("a booking with a room", from(booked(turned, room), "Visit"), withRoom)

	// The holder's own text stays as they wrote it, for the form; the same text from somebody else doesn't.
	skel, plain := split(strings.Replace(turned, people, "", 1))
	s.skel = skel
	own := s.item(s.holder(contentkey.PartV2{Kind: base, Seq: 1}, plain))
	want("the holder's own", from(own, "\u2066Vi\u202esit"), nil)
	own.Late = []int{0}
	want("under a key of somebody whose access had ended", from(own, "Visit"), map[string]any{"booked": false, "room": false, "ended": true})
	want("the holder's with a room", from(s.item(s.holder(contentkey.PartV2{Kind: base, Seq: 1}, plain), room), "Visit"),
		map[string]any{"booked": false, "room": true, "ended": false})

	for name, raw := range map[string]string{
		"a repetition":   event("RRULE:FREQ=DAILY;COUNT=2\r\n"),
		"an alarm":       event("BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:x\r\nTRIGGER:-PT5M\r\nEND:VALARM\r\n"),
		"a file":         event("ATTACH:https://example.test/x\r\n"),
		"a link":         event("URL:https://example.test/x\r\n"),
		"a room's link":  event("CONFERENCE;VALUE=URI:https://example.test/x\r\n"),
		"something else": event("X-OTHER:1\r\n"),
		"a linked title": strings.Replace(visit, "SUMMARY:", `SUMMARY;ALTREP="https://example.test/x":`, 1),
		"another line":   strings.Replace(visit, "SUMMARY:Visit", "SUMMARY:Visit@CR@URL:https://example.test/x", 1),
		"another title":  strings.Replace(visit, "SUMMARY:Visit", "SUMMARY:Visit,More", 1),
		"another entry":  strings.Replace(visit, "END:VCALENDAR", "BEGIN:VJOURNAL\r\nUID:visit\r\nDTSTAMP:20261201T000000Z\r\nSUMMARY:x\r\nEND:VJOURNAL\r\nEND:VCALENDAR", 1),
	} {
		it := booked(raw)
		if _, err := s.c.ReadItem(it); err == nil {
			t.Errorf("a booking with %s opened", name)
		}
		if _, err := s.c.ExportItem(it); err == nil {
			t.Errorf("a booking with %s was exported", name)
		}
	}
}
