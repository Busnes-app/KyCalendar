package skeleton

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
)

func ics(lines ...string) []byte {
	return []byte(strings.Join(append(append([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//t//t//EN"}, lines...), "END:VCALENDAR"), "\r\n") + "\r\n")
}

var v2Meeting = ics(
	"BEGIN:VEVENT",
	"UID:m1",
	"DTSTAMP:20261201T090000Z",
	"DTSTART:20261210T100000Z",
	"SUMMARY:Board review",
	"X-KY-HABIT:daily",
	"X-KY-REPEAT-FROM:completion",
	"X-KY-REF:task-7",
	"X-KY-ROOM:room-3",
	"ORGANIZER;CN=Alice A:mailto:alice@example.com",
	"ATTENDEE;CN=Bob B;PARTSTAT=NEEDS-ACTION;ROLE=REQ-PARTICIPANT;X-NOTE=vip:mailto:Bob@Example.com",
	"ATTENDEE;CN=Carol C;PARTSTAT=ACCEPTED;DIR=\"ldap://x\":mailto:carol@example.com",
	"BEGIN:VALARM",
	"ACTION:DISPLAY",
	"TRIGGER:-PT15M",
	"DESCRIPTION:Leave now",
	"END:VALARM",
	"END:VEVENT",
)

func split(t *testing.T, raw []byte, src Source) ([]byte, []byte) {
	t.Helper()
	sk, b, err := SplitV2(raw, src)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := EncodeBase(b, 0)
	if err != nil {
		t.Fatal(err)
	}
	return sk, enc
}

func merged(t *testing.T, sk []byte, ex Explains, layers ...LayerV2) Merged {
	t.Helper()
	m, err := MergeV2(sk, layers, ex)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func base(seq uint64, b []byte) LayerV2 {
	return LayerV2{Layer: Layer{Base: true, Seq: seq, Plaintext: b}}
}

// EE3: a v2 skeleton holds no CN, VALARM, X-KY-REPEAT-FROM, X-KY-HABIT or X-KY-REF, keeps the
// scheduling parameters and X-KY-ROOM, and the server's check refuses anything else.
func TestV2SkeletonReadableSet(t *testing.T) {
	sk, _ := split(t, v2Meeting, Holder)
	for _, leak := range []string{"CN=", "VALARM", "X-KY-REPEAT-FROM", "X-KY-HABIT", "X-KY-REF", "SUMMARY", "Leave now", "X-NOTE", "DIR="} {
		if bytes.Contains(sk, []byte(leak)) {
			t.Errorf("the skeleton carries %s:\n%s", leak, sk)
		}
	}
	for _, keep := range []string{"PARTSTAT=NEEDS-ACTION", "ROLE=REQ-PARTICIPANT", "X-KY-ROOM:room-3", "mailto:Bob@Example.com"} {
		if !bytes.Contains(sk, []byte(keep)) {
			t.Errorf("the skeleton lost %s", keep)
		}
	}
	if err := ValidateV2(sk); err != nil {
		t.Fatalf("its own skeleton: %v", err)
	}
	ev := func(l ...string) []byte {
		return ics(append(append([]string{"BEGIN:VEVENT", "UID:m1", "DTSTAMP:20261201T090000Z"}, l...), "END:VEVENT")...)
	}
	for name, bad := range map[string][]byte{
		"a CN":                      ev("ATTENDEE;CN=Bob:mailto:bob@example.com"),
		"a summary":                 ev("SUMMARY:x"),
		"an alarm":                  ev("BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT5M", "END:VALARM"),
		"X-KY-HABIT":                ev("X-KY-HABIT:daily"),
		"X-KY-REF":                  ev("X-KY-REF:t"),
		"X-KY-REPEAT-FROM":          ev("X-KY-REPEAT-FROM:due"),
		"an ORGANIZER's CN":         ev("ORGANIZER;CN=Al:mailto:alice@example.com"),
		"an attendee's DIR":         ev("ATTENDEE;DIR=\"ldap://x\":mailto:bob@example.com"),
		"a nested component":        ev("BEGIN:VLOCATION", "UID:l", "END:VLOCATION"),
		"an empty nested component": ev("BEGIN:VLOCATION", "END:VLOCATION"),
		"a calendar name":           ics("X-WR-CALNAME:Secret", "BEGIN:VEVENT", "UID:m1", "END:VEVENT"),
		"a journal":                 ics("BEGIN:VJOURNAL", "UID:j", "END:VJOURNAL"),
		"a zone name":               ics("BEGIN:VTIMEZONE", "TZID:Z", "BEGIN:STANDARD", "DTSTART:19700101T000000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0100", "TZNAME:CET", "END:STANDARD", "END:VTIMEZONE"),
	} {
		if err := ValidateV2(bad); !errors.Is(err, ErrSkeletonV2) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// EE4(6): the base keeps no copy of scheduling parameters, so a skeleton-only PARTSTAT change
// merges without touching the sidecars, and CN survives it.
func TestV2CNSurvivesSkeletonOnlyPartstat(t *testing.T) {
	sk, b := split(t, v2Meeting, Holder)
	dec, err := DecodeBase(b)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(dec.ICal, []byte("PARTSTAT")) || bytes.Contains(dec.ICal, []byte("CN=")) {
		t.Fatalf("the base iCalendar keeps attendee parameters:\n%s", dec.ICal)
	}
	updated := bytes.Replace(sk, []byte("PARTSTAT=NEEDS-ACTION"), []byte("PARTSTAT=ACCEPTED"), 1)
	m := merged(t, updated, nil, base(1, b))
	for _, want := range []string{"CN=Bob B", "PARTSTAT=ACCEPTED", "X-NOTE=vip", "CN=Carol C", "DIR=\"ldap://x\"", "CN=Alice A", "SUMMARY:Board review", "Leave now"} {
		if !bytes.Contains(unfold(m.ICal), []byte(want)) {
			t.Errorf("merged object lacks %s:\n%s", want, m.ICal)
		}
	}
	if len(m.Flags) != 0 {
		t.Fatalf("flags %v", m.Flags)
	}
}

func unfold(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n "), nil) }

// EE4(6): sidecars attach by canonical address and duplicate index, never by position.
func TestV2SidecarsByAddress(t *testing.T) {
	raw := ics("BEGIN:VEVENT", "UID:d1", "DTSTAMP:20261201T090000Z",
		"ORGANIZER:mailto:alice@example.com",
		"ATTENDEE;CN=First:mailto:dup@example.com",
		"ATTENDEE;CN=Second:mailto:DUP@example.com",
		"ATTENDEE;CN=Bob:mailto:bob@example.com",
		"END:VEVENT")
	sk, b := split(t, raw, Holder)
	// The server reorders the attendees in the skeleton: Bob first.
	lines := strings.Split(string(sk), "\r\n")
	var bob, rest []string
	for _, l := range lines {
		if strings.Contains(l, "bob@") {
			bob = append(bob, l)
		} else {
			rest = append(rest, l)
		}
	}
	var re []string
	for _, l := range rest {
		if strings.HasPrefix(l, "ATTENDEE") && bob != nil {
			re, bob = append(re, bob...), nil
		}
		re = append(re, l)
	}
	m := merged(t, []byte(strings.Join(re, "\r\n")), nil, base(1, b))
	got := string(unfold(m.ICal))
	for _, want := range []string{"ATTENDEE;CN=Bob:mailto:bob@example.com", "ATTENDEE;CN=First:mailto:dup@example.com", "ATTENDEE;CN=Second:mailto:DUP@example.com"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	if len(m.Flags) != 0 {
		t.Fatalf("flags %v", m.Flags)
	}
	// The skeleton writes Bob's address in another case: it is still Bob's, parameters and all.
	upper := bytes.Replace(sk, []byte("mailto:bob@example.com"), []byte("mailto:BOB@EXAMPLE.COM"), 1)
	m = merged(t, upper, nil, base(1, b))
	if len(m.Flags) != 0 || !bytes.Contains(unfold(m.ICal), []byte("ATTENDEE;CN=Bob:mailto:BOB@EXAMPLE.COM")) {
		t.Fatalf("a re-cased address: flags %v\n%s", m.Flags, m.ICal)
	}
}

// EE4(6): a server-returned skeleton with an extra attendee and no sidecar is flagged, and the
// attendee isn't in the merged object, unless a signed envelope or the client's own write
// explains it. A sidecar for an address no skeleton property has is flagged, not merged.
func TestV2ExtraAttendeeFlagged(t *testing.T) {
	sk, b := split(t, v2Meeting, Holder)
	extra := bytes.Replace(sk, []byte("END:VEVENT"), []byte("ATTENDEE;PARTSTAT=ACCEPTED:mailto:mallory@example.com\r\nEND:VEVENT"), 1)
	m := merged(t, extra, nil, base(1, b))
	if bytes.Contains(m.ICal, []byte("mallory")) {
		t.Fatal("an unexplained skeleton attendee reached the merged object")
	}
	if len(m.Flags) != 1 || m.Flags[0].Kind != "unexplained-address" || m.Flags[0].Address != "mailto:mallory@example.com" {
		t.Fatalf("flags %v", m.Flags)
	}
	ok := merged(t, extra, func(uid, rid, prop, addr string) bool { return addr == "mailto:mallory@example.com" }, base(1, b))
	if !bytes.Contains(ok.ICal, []byte("mallory")) || len(ok.Flags) != 0 {
		t.Fatalf("an explained attendee: flags %v", ok.Flags)
	}
	// Security round 14 (#285): a skeleton component the base lacks gets the same check, and
	// a fold never seals its unexplained address into the base.
	todo := bytes.Replace(sk, []byte("END:VCALENDAR"), []byte("BEGIN:VTODO\r\nUID:t1\r\nDTSTAMP:20261201T090000Z\r\n"+
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:mallory@example.com\r\nEND:VTODO\r\nEND:VCALENDAR"), 1)
	m = merged(t, todo, nil, base(1, b))
	if bytes.Contains(m.ICal, []byte("mallory")) || !bytes.Contains(m.ICal, []byte("UID:t1")) {
		t.Fatalf("a skeleton-only component's unexplained attendee:\n%s", m.ICal)
	}
	if len(m.Flags) != 1 || m.Flags[0].Kind != "unexplained-address" || m.Flags[0].UID != "t1" {
		t.Fatalf("a skeleton-only component: flags %v", m.Flags)
	}
	if _, folded, _, err := FoldV2(todo, []LayerV2{base(1, b)}, nil, 0); err != nil || bytes.Contains(folded, []byte("mallory")) {
		t.Fatalf("a fold sealed a skeleton-only component's unexplained attendee: %v", err)
	}
	// The skeleton drops Carol: the base gives the address set, so she is kept with her sealed
	// parameters and flagged, and a fold never erases them (the Guide, round 17, #285).
	var keep []string
	for _, l := range strings.Split(string(sk), "\r\n") {
		if !strings.Contains(l, "carol@") {
			keep = append(keep, l)
		}
	}
	dropped := []byte(strings.Join(keep, "\r\n"))
	m = merged(t, dropped, nil, base(1, b))
	if len(m.Flags) != 1 || m.Flags[0].Kind != "missing-address" || m.Flags[0].Address != "mailto:carol@example.com" ||
		!bytes.Contains(m.ICal, []byte("CN=Carol")) {
		t.Fatalf("flags %v\n%s", m.Flags, m.ICal)
	}
	sk2, folded, _, err := FoldV2(dropped, []LayerV2{base(1, b)}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if again := merged(t, sk2, nil, base(2, folded)); !bytes.Contains(again.ICal, []byte("CN=Carol")) || len(again.Flags) != 0 {
		t.Fatalf("a fold erased a dropped attendee's parameters: flags %v\n%s", again.Flags, again.ICal)
	}
	// A sidecar no base address names is flagged and attaches to nobody.
	gb, err := DecodeBase(b)
	if err != nil {
		t.Fatal(err)
	}
	gb.Sidecars = append(gb.Sidecars, Sidecar{UID: "m1", Property: "ATTENDEE", Address: "mailto:ghost@example.com", Params: map[string][]string{"CN": {"Ghost"}}})
	ghost, err := EncodeBase(gb, 0)
	if err != nil {
		t.Fatal(err)
	}
	m = merged(t, sk, nil, base(1, ghost))
	if len(m.Flags) != 1 || m.Flags[0].Kind != "unmatched-sidecar" || bytes.Contains(m.ICal, []byte("Ghost")) {
		t.Fatalf("an unmatched sidecar: flags %v", m.Flags)
	}
}

// EE3: a component's alarms are the VALARM children of the alarm source's matching component,
// whole, never from the skeleton, including across a keep-alarms base.
func TestV2AlarmMerge(t *testing.T) {
	sk, b1 := split(t, v2Meeting, Holder)
	update := bytes.Replace(v2Meeting, []byte("SUMMARY:Board review"), []byte("SUMMARY:Board review (moved)"), 1)
	update = bytes.Replace(update, []byte("DESCRIPTION:Leave now"), []byte("DESCRIPTION:organizer alarm"), 1)
	_, b2 := split(t, update, Signed("alice"))
	keep := base(2, b2)
	keep.KeepAlarms = true
	m := merged(t, sk, nil, base(1, b1), keep)
	if !bytes.Contains(m.ICal, []byte("Leave now")) || bytes.Contains(m.ICal, []byte("organizer alarm")) || !bytes.Contains(m.ICal, []byte("(moved)")) {
		t.Fatalf("keep-alarms merge:\n%s", m.ICal)
	}
	if m.Trust[Item{evKey("m1", ""), "alarm", "0"}] != Holder {
		t.Fatalf("the kept alarm's trust is %q", m.Trust[Item{evKey("m1", ""), "alarm", "0"}])
	}
	if m.Trust[Item{evKey("m1", ""), "property", "SUMMARY"}] != Signed("alice") {
		t.Fatal("the summary's trust isn't the newest base's")
	}
	two := bytes.Replace(v2Meeting, []byte("END:VALARM"), []byte("END:VALARM\r\nBEGIN:VALARM\r\nACTION:AUDIO\r\nTRIGGER:-PT1H\r\nEND:VALARM"), 1)
	sk2, b3 := split(t, two, Holder)
	m = merged(t, sk2, nil, base(1, b3))
	if bytes.Count(m.ICal, []byte("BEGIN:VALARM")) != 2 {
		t.Fatalf("an alarm was lost:\n%s", m.ICal)
	}
}

func evKey(uid, rid string) string { return string(bindB([]byte("VEVENT"), []byte(uid), []byte(rid))) }

// EE4(5): the trust map covers components, content properties, parameter sets and whole VALARM
// children; a worker's room-link patch folded on one device is still untrusted when a second
// device reads the folded base, and becomes trusted only when a holder accepts or edits it.
func TestV2TrustSurvivesFolds(t *testing.T) {
	sk, b := split(t, v2Meeting, Holder)
	dec, _ := DecodeBase(b)
	k := evKey("m1", "")
	for _, it := range []Item{{k, "component", ""}, {k, "property", "SUMMARY"}, {k, "property", "X-KY-HABIT"}, {k, "alarm", "0"},
		{"", "params", sidecarKey("m1", "", "ATTENDEE", "mailto:bob@example.com", 0)}, {"", "params", sidecarKey("m1", "", "ORGANIZER", "mailto:alice@example.com", 0)}} {
		if dec.Trust[it] != Holder {
			t.Errorf("trust map lacks %q %q", it.Kind, it.Name)
		}
	}
	room, err := EncodePatchV2([]Op{{Op: "conference", URL: "https://meet.example/abc"}})
	if err != nil {
		t.Fatal(err)
	}
	patch := LayerV2{Layer: Layer{Seq: 2, Plaintext: room}, Source: "room"}
	sk2, folded, _, err := FoldV2(sk, []LayerV2{base(1, b), patch}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	// A second device reads only the folded base.
	m := merged(t, sk2, nil, base(3, folded))
	if !bytes.Contains(m.ICal, []byte("meet.example")) || m.Trust[Item{k, "property", "CONFERENCE"}] != "room" {
		t.Fatalf("the folded room link's trust is %q", m.Trust[Item{k, "property", "CONFERENCE"}])
	}
	if m.Trust[Item{k, "property", "SUMMARY"}] != Holder {
		t.Fatal("the fold lost the summary's trust")
	}
	m.Trust.Accept(Item{k, "property", "CONFERENCE"})
	if m.Trust[Item{k, "property", "CONFERENCE"}] != Holder {
		t.Fatal("accepting didn't make it a holder's")
	}
	edit, _ := EncodePatchV2([]Op{{Op: "set", Component: "VEVENT", Property: "CONFERENCE", Values: []PropValue{{Value: "https://meet.example/own"}}}})
	m = merged(t, sk2, nil, base(3, folded), LayerV2{Layer: Layer{Seq: 4, Plaintext: edit}, Source: Holder})
	if m.Trust[Item{k, "property", "CONFERENCE"}] != Holder {
		t.Fatal("a holder's edit didn't make it a holder's")
	}
	// A base under a worker or inbox key takes its key's trust, whatever its own map claims.
	inbox := base(5, folded)
	inbox.Source = Signed("mallory")
	m = merged(t, sk2, nil, inbox)
	if m.Trust[Item{k, "property", "SUMMARY"}] != Signed("mallory") {
		t.Fatal("an inbox-key base kept its claimed trust")
	}
}

// EE4(5): the base container's bytes, and its limits.
func TestV2BaseContainer(t *testing.T) {
	b := Base{
		Trust:    TrustMap{{evKey("u", ""), "property", "SUMMARY"}: Holder, {"", "params", sidecarKey("u", "", "ATTENDEE", "mailto:b@x", 0)}: "mail"},
		Sidecars: []Sidecar{{UID: "u", Property: "ATTENDEE", Address: "mailto:b@x", Params: map[string][]string{"CN": {"B"}}}},
		ICal:     []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"),
	}
	enc, err := EncodeBase(b, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The vector: "KYB2", the header's length, bind(trust map, sidecars, state), the iCalendar.
	const want = "4b594232000000e9000000870000000132000000420000000000000006706172616d730000002800000001750000000000000008415454454e4445450000000a6d61696c746f3a6240780000000130000000046d61696c000000380000001300000006564556454e540000000175000000000000000870726f70657274790000000753554d4d41525900000006686f6c646572000000510000000131000000480000002800000001750000000000000008415454454e4445450000000a6d61696c746f3a62407800000001300000001800000001310000000f00000002434e000000050000000142000000050000000130424547494e3a5643414c454e4441520d0a454e443a5643414c454e4441520d0a"
	if hex.EncodeToString(enc) != want {
		t.Fatalf("container bytes changed:\n%x", enc)
	}
	got, err := DecodeBase(enc)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := EncodeBase(got, 0); !bytes.Equal(again, enc) {
		t.Fatal("decode then encode isn't the same bytes")
	}
	if got.Sidecars[0].Params["CN"][0] != "B" || got.Trust[Item{evKey("u", ""), "property", "SUMMARY"}] != Holder {
		t.Fatalf("decoded %+v", got)
	}
	for name, bad := range map[string][]byte{
		"magic":         append([]byte("KYB1"), enc[4:]...),
		"header length": append(append(append([]byte{}, enc[:4]...), 0xff, 0xff, 0xff, 0xff), enc[8:]...),
		"short":         enc[:6],
		"header one past the end": func() []byte {
			b := append([]byte{}, enc...)
			binary.BigEndian.PutUint32(b[4:], uint32(len(b)-7))
			return b
		}(),
		"header far past the end": func() []byte {
			b := append([]byte{}, enc...)
			binary.BigEndian.PutUint32(b[4:], 1<<20)
			return b
		}(),
		"unknown source": bytes.Replace(enc, []byte("holder"), []byte("hacker"), 1),
	} {
		if _, err := DecodeBase(bad); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	// The Guide, round 14 (#285): one encoding per base. An item with two sources, two parameter
	// sets for one attendee, or one parameter twice is refused, never resolved by byte order.
	mkBase := func(trust, cars [][]byte) []byte {
		tl, err := sortedList(trust)
		if err != nil {
			t.Fatal(err)
		}
		cl, err := sortedList(cars)
		if err != nil {
			t.Fatal(err)
		}
		h := bindB(tl, cl, emptyList)
		return append(binary.BigEndian.AppendUint32([]byte(container), uint32(len(h))), h...)
	}
	item := func(src string) []byte {
		return bindB([]byte(evKey("u", "")), []byte("property"), []byte("SUMMARY"), []byte(src))
	}
	key := []byte(sidecarKey("u", "", "ATTENDEE", "mailto:b@x", 0))
	param := func(v string) []byte { return bindB([]byte("CN"), bindB([]byte(v))) }
	car := func(ps ...[]byte) []byte {
		pl, err := sortedList(ps)
		if err != nil {
			t.Fatal(err)
		}
		return bindB(key, pl)
	}
	if _, err := DecodeBase(mkBase([][]byte{item("holder")}, [][]byte{car(param("A"))})); err != nil {
		t.Fatalf("a well-formed container: %v", err)
	}
	for name, bad := range map[string][]byte{
		"one item, two sources":      mkBase([][]byte{item("holder"), item("mail")}, nil),
		"one attendee, two sidecars": mkBase(nil, [][]byte{car(param("A")), car(param("B"))}),
		"one parameter twice":        mkBase(nil, [][]byte{car(param("A"), param("B"))}),
	} {
		if _, err := DecodeBase(bad); !errors.Is(err, ErrContainer) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Security round 18 (#285): the header is binary, so a sidecar parameter that would break a
	// content line (a line break in its name or value, a quote in its value) is refused when
	// decoded and when encoded, and the writer refuses one whatever path it came by.
	for name, bad := range map[string][]byte{
		"a line break in a name":  mkBase(nil, [][]byte{car(bindB([]byte("CN\r\nBEGIN:VALARM"), bindB([]byte("A"))))}),
		"a line break in a value": mkBase(nil, [][]byte{car(param("A\r\nATTENDEE:mailto:evil@x"))}),
		"a quote in a value":      mkBase(nil, [][]byte{car(param(`A":evil`))}),
		"an empty name":           mkBase(nil, [][]byte{car(bindB(nil, bindB([]byte("A"))))}),
	} {
		if _, err := DecodeBase(bad); !errors.Is(err, ErrContainer) {
			t.Errorf("%s: %v", name, err)
		}
	}
	evil := []Sidecar{{UID: "u", Property: "ATTENDEE", Address: "mailto:b@x", Params: map[string][]string{"CN": {"A\nX-EVIL:1"}}}}
	if _, err := EncodeBase(Base{Sidecars: evil}, 0); err == nil {
		t.Error("a sidecar value with a line break encoded")
	}
	// A value that writes as two lines that both parse: an injected X-EVIL and another address.
	att := ical.Prop{Name: "ATTENDEE", Value: "mailto:b@x", Params: ical.Params{"CN": {"A\":mailto:a@x\r\nX-EVIL:\""}}}
	ev := &ical.Component{Name: "VEVENT", Props: ical.Props{"UID": {{Name: "UID", Value: "u"}}, "ATTENDEE": {att}}}
	cal := &ical.Component{Name: "VCALENDAR", Props: ical.Props{"VERSION": {{Name: "VERSION", Value: "2.0"}},
		"PRODID": {{Name: "PRODID", Value: "-//test//EN"}}}, Children: []*ical.Component{ev}}
	if _, err := encode(cal); err == nil {
		t.Error("the writer wrote a parameter with a line break")
	}
	two := []Sidecar{{UID: "u", Property: "ATTENDEE", Address: "mailto:b@x", Params: map[string][]string{"CN": {"A"}}},
		{UID: "u", Property: "ATTENDEE", Address: "mailto:b@x", Params: map[string][]string{"CN": {"B"}}}}
	if _, err := EncodeBase(Base{Sidecars: two}, 0); err == nil {
		t.Error("two sidecars for one attendee encoded")
	}
	if _, err := EncodeBase(Base{Sidecars: []Sidecar{{UID: "u", Params: map[string][]string{"PARTSTAT": {"ACCEPTED"}}}}}, 0); err == nil {
		t.Fatal("a scheduling parameter in a sidecar encoded")
	}
	if _, err := EncodeBase(b, len(enc)-1); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over the limit: %v", err)
	}
	// A fold that would exceed the object's limit is refused; nothing is dropped to fit.
	sk, mb := split(t, v2Meeting, Holder)
	if _, _, _, err := FoldV2(sk, []LayerV2{base(1, mb)}, nil, 200); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("an oversized fold: %v", err)
	}
}

func at(s string) time.Time {
	t, err := time.Parse(dtstampLayout, s)
	if err != nil {
		panic(err)
	}
	return t
}

func hash(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

// EE8: the scheduling state's bind encoding, and that it survives a fold to a second device.
func TestV2SchedulingStateEncoding(t *testing.T) {
	s := State{{RecurrenceID: "", Signed: &Message{Pair: Pair{2, at("20261201T090000Z")}, MessageID: "m-1", Method: "REQUEST", SkeletonHash: hash("s")},
		Sent:     &Pair{2, at("20261201T090000Z")},
		Replies:  []ReplyState{{Address: "mailto:bob@example.com", Signed: &Pair{2, at("20261202T090000Z")}}},
		Awaiting: []Awaiting{{"bob", "m-1", hash("s")}}}}
	enc, err := EncodeState(s)
	if err != nil {
		t.Fatal(err)
	}
	empty, _ := EncodeState(nil)
	if !bytes.Equal(empty, emptyList) {
		t.Fatalf("the empty state is %x", empty)
	}
	// The vector: a one-entry sorted list of bind(RECURRENCE-ID, signed, unsigned (zero bytes),
	// sent, replies, awaiting).
	const want = "0000000131000000ff000000000000004f0000000132000000103230323631323031543039303030305a000000036d2d31000000075245515545535400000020043a718774c572bd8a25adbeb1bfcd5c0256ae11cecf9f9c3f925d0e52beaf8900000000000000190000000132000000103230323631323031543039303030305a0000004400000001310000003b000000166d61696c746f3a626f62406578616d706c652e636f6d000000190000000132000000103230323631323032543039303030305a000000000000003b00000001310000003200000003626f62000000036d2d3100000020043a718774c572bd8a25adbeb1bfcd5c0256ae11cecf9f9c3f925d0e52beaf89"
	if hex.EncodeToString(enc) != want {
		t.Fatalf("state bytes changed:\n%x", enc)
	}
	got, err := DecodeState(enc)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := EncodeState(got); !bytes.Equal(again, enc) {
		t.Fatal("state doesn't round-trip byte for byte")
	}
	if !bytes.HasPrefix(enc, bindB([]byte("1"))) {
		t.Fatalf("not a one-element sorted list: %x", enc[:8])
	}
	for name, bad := range map[string]State{
		"two entries for one RECURRENCE-ID": {{RecurrenceID: "x"}, {RecurrenceID: "x", Sent: &Pair{1, at("20261201T090000Z")}}},
	} {
		b, err := EncodeState(bad)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := DecodeState(b); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	// The state rides in the base header and survives a fold to a second device.
	sk, b0, err := SplitV2(v2Meeting, Holder)
	if err != nil {
		t.Fatal(err)
	}
	b0.State = enc
	b, err := EncodeBase(b0, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, folded, _, err := FoldV2(sk, []LayerV2{base(1, b)}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := DecodeBase(folded)
	if err != nil || !bytes.Equal(dec.State, enc) {
		t.Fatalf("the fold lost the scheduling state: %v", err)
	}
}

// What a cancellation by mail leaves behind: the key that signed its arrival and what it crossed out.
func TestV2MarkedEncoding(t *testing.T) {
	m := Message{Pair: Pair{2, at("20261201T090000Z")}, MessageID: "m-1", Method: "CANCEL", SkeletonHash: hash("s")}
	encode := func(m Message) []byte {
		t.Helper()
		b, err := EncodeState(State{{RecurrenceID: "", Unsigned: &m}})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	plain := encode(m)
	for _, more := range []Message{{Key: 3}, {Marked: []Mark{{Status: "CONFIRMED"}}},
		{Key: 3, Marked: []Mark{{RecurrenceID: "", Status: ""}, {RecurrenceID: "20261208T090000Z", Added: true}}}} {
		more.Pair, more.MessageID, more.Method, more.SkeletonHash = m.Pair, m.MessageID, m.Method, m.SkeletonHash
		b := encode(more)
		s, err := DecodeState(b)
		if err != nil || !reflect.DeepEqual(*s[0].Unsigned, more) || bytes.Equal(b, plain) {
			t.Fatalf("%+v came back as %+v, %v", more, s, err)
		}
	}
	five := [][]byte{[]byte("2"), []byte("20261201T090000Z"), []byte("m-1"), []byte("CANCEL"), hash("s")}
	mark := bindB(nil, nil, nil)
	for name, more := range map[string][][]byte{
		"neither":        {[]byte("0"), nil},
		"only a key":     {[]byte("3")},
		"three more":     {[]byte("3"), nil, nil},
		"a zero before":  {[]byte("03"), nil},
		"one date twice": {[]byte("3"), bindB(mark, mark)},
		"a short mark":   {[]byte("3"), bindB(bindB(nil, nil))},
	} {
		if m, err := decMessage(bindB(append(slices.Clone(five), more...)...)); err == nil {
			t.Errorf("%s: decoded as %+v", name, m)
		}
	}
}

// A date's note about the answer to it is one field more, and only there: every other copy keeps its bytes. A build
// from before the note reads six fields and refuses the state, it never drops the note.
func TestV2AnsweredEncoding(t *testing.T) {
	const rid = "20261208T090000Z"
	six := func(rid string) [][]byte {
		return [][]byte{[]byte(rid), nil, nil, encPair(&Pair{2, at("20261201T090000Z")}), bindB([]byte("0")), bindB([]byte("0"))}
	}
	list := func(f [][]byte) []byte { return bindB([]byte("1"), bindB(f...)) }
	state := func(rid string, a DateAnswer) State {
		return State{{RecurrenceID: rid, Sent: &Pair{2, at("20261201T090000Z")}, Answered: a}}
	}
	if b, err := EncodeState(state(rid, 0)); err != nil || !bytes.Equal(b, list(six(rid))) {
		t.Fatalf("a date without a note: %x, %v", b, err)
	}
	for _, a := range []DateAnswer{WithSeries, Alone} {
		b, err := EncodeState(state(rid, a))
		if err != nil || !bytes.Equal(b, list(append(six(rid), encUint(uint64(a))))) {
			t.Fatalf("note %d: %x, %v", a, b, err)
		}
		if s, err := DecodeState(b); err != nil || s[0].Answered != a {
			t.Fatalf("note %d came back as %+v, %v", a, s, err)
		}
		if _, err := EncodeState(state("", a)); err == nil {
			t.Errorf("note %d on the series was written", a)
		}
	}
	if _, err := EncodeState(state(rid, 3)); err == nil {
		t.Error("a note nobody knows was written")
	}
	for name, f := range map[string][][]byte{
		"no note":        append(six(rid), []byte("0")),
		"an empty note":  append(six(rid), nil),
		"unknown":        append(six(rid), []byte("3")),
		"a zero before":  append(six(rid), []byte("01")),
		"two notes":      append(six(rid), []byte("1"), []byte("1")),
		"on the series":  append(six(""), []byte("1")),
		"one field less": six(rid)[:5],
	} {
		if s, err := DecodeState(list(f)); err == nil {
			t.Errorf("%s: decoded as %+v", name, s)
		}
	}
}

// EE8: a weekly 30-person meeting with 20 overrides: its organizer's state fits its header.
func TestV2SchedulingStateFits(t *testing.T) {
	var s State
	for i := 0; i <= 20; i++ {
		rid := ""
		if i > 0 {
			rid = fmt.Sprintf("2027%02d%02dT100000Z", 1+i/4, 1+7*(i%4))
		}
		in := InstanceState{RecurrenceID: rid, Signed: &Message{Pair: Pair{uint64(i + 3), at("20261201T090000Z")}, MessageID: fmt.Sprintf("msg-%032d", i), Method: "REQUEST", SkeletonHash: hash(rid)},
			Unsigned: &Message{Pair: Pair{uint64(i + 4), at("20261201T090000Z")}, MessageID: fmt.Sprintf("web-%032d", i), Method: "REQUEST", SkeletonHash: hash("u" + rid)},
			Sent:     &Pair{uint64(i + 3), at("20261201T090000Z")}}
		for a := 0; a < 30; a++ {
			in.Replies = append(in.Replies, ReplyState{Address: fmt.Sprintf("mailto:attendee-%02d@a-long-company-domain.example.com", a),
				Signed: &Pair{uint64(i + 3), at("20261202T090000Z")}, Unsigned: &Pair{uint64(i + 3), at("20261203T090000Z")}})
			in.Awaiting = append(in.Awaiting, Awaiting{fmt.Sprintf("account-%02d", a), fmt.Sprintf("msg-%032d", i), hash(rid)})
		}
		s = append(s, in)
	}
	enc, err := EncodeState(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := EncodeBase(Base{State: enc, ICal: v2Meeting}, 0); err != nil {
		t.Fatalf("a %d-byte state: %v", len(enc), err)
	}
	t.Logf("state of a weekly 30-person meeting with 20 overrides: %d bytes", len(enc))
}

// EE8: RFC 5546's ordering on the copy.
func TestV2Ordering(t *testing.T) {
	var s State
	in := s.Instance("")
	req := func(seq uint64, stamp, id string) Message {
		return Message{Pair: Pair{seq, at(stamp)}, MessageID: id, Method: "REQUEST", SkeletonHash: hash(id)}
	}
	if in.ApplyMessage(req(2, "20261201T090000Z", "a"), true) != Apply {
		t.Fatal("the first signed message didn't apply")
	}
	if in.ApplyMessage(req(2, "20261201T090000Z", "b"), true) != Ignore || in.ApplyMessage(req(1, "20261205T090000Z", "c"), true) != Ignore {
		t.Fatal("a signed message not above the signed pair applied")
	}
	if in.ApplyMessage(req(2, "20261201T090001Z", "d"), true) != Apply {
		t.Fatal("a higher DTSTAMP at the same SEQUENCE didn't apply")
	}
	// An unsigned REQUEST with a very high SEQUENCE is only shown, and doesn't stop the
	// organizer's later signed REQUEST at a lower pair.
	if in.ApplyMessage(req(999, "20261201T090000Z", "x"), false) != ShowBeside {
		t.Fatal("an unsigned message beside a signed state moved the event")
	}
	if in.ApplyMessage(req(3, "20261202T090000Z", "e"), true) != Apply || in.Signed.MessageID != "e" {
		t.Fatal("the unsigned message blocked the organizer's signed update")
	}
	// An external organizer's unsigned CANCEL cancels an event no signed message set.
	var ext State
	e := ext.Instance("")
	e.ApplyMessage(req(1, "20261201T090000Z", "r"), false)
	if e.ApplyMessage(Message{Pair: Pair{2, at("20261201T090000Z")}, MessageID: "c", Method: "CANCEL", SkeletonHash: hash("c")}, false) != Apply {
		t.Fatal("an external organizer's unsigned CANCEL didn't apply")
	}
	if e.ApplyMessage(req(1, "20261202T090000Z", "late"), false) != Ignore {
		t.Fatal("an unsigned message below the unsigned pair applied")
	}
	// Replies are ordered per attendee: either order applies, and an older one is ignored.
	o := s.Instance("")
	if o.ApplyReply("mailto:carol@example.com", Pair{3, at("20261203T090000Z")}, true) != Apply ||
		o.ApplyReply("mailto:Bob@example.com", Pair{3, at("20261202T090000Z")}, true) != Apply {
		t.Fatal("two attendees' replies didn't both apply")
	}
	if o.ApplyReply("mailto:bob@example.com", Pair{3, at("20261201T090000Z")}, true) != Ignore {
		t.Fatal("an older signed reply after a newer one applied")
	}
	// An unsigned RSVP answer after a signed reply is shown beside it and leaves it unchanged.
	for _, old := range []Pair{{3, at("20261202T090000Z")}, {3, at("20261201T090000Z")}, {2, at("20261205T090000Z")}} {
		if o.ApplyReply("mailto:bob@example.com", old, false) != Ignore {
			t.Fatalf("a reply that isn't newer than the signed one came back without its signature: %v", old)
		}
	}
	if o.ApplyReply("mailto:bob@example.com", Pair{4, at("20261204T090000Z")}, false) != ShowBeside {
		t.Fatal("an unsigned answer after a signed reply wasn't shown beside it")
	}
	for _, r := range o.Replies {
		if r.Address == "mailto:bob@example.com" && !r.Signed.DTStamp.Equal(at("20261202T090000Z")) {
			t.Fatal("the unsigned answer changed the signed reply")
		}
	}
	// A device whose clock is an hour slow still sends above the pair its copy last sent.
	last := Pair{3, at("20261202T090000Z")}
	if next := NextDTStamp(at("20261202T080000Z"), &last); !next.After(last.DTStamp) {
		t.Fatalf("a slow clock sent %v", next)
	}
	if next := NextDTStamp(at("20261202T100000Z"), &last); !next.Equal(at("20261202T100000Z")) {
		t.Fatalf("a correct clock sent %v", next)
	}
}

// EE8: a completion names the signed skeleton-only message the copy holds, at the same pair,
// method and skeleton hash; an unsigned one listed in awaiting never becomes signed.
func TestV2Completion(t *testing.T) {
	var s State
	in := s.Instance("")
	so := Message{Pair: Pair{2, at("20261201T090000Z")}, MessageID: "so-1", Method: "REQUEST", SkeletonHash: hash("skel")}
	in.ApplyMessage(so, true)
	if !in.Completes("so-1", so.Pair, "REQUEST", hash("skel")) {
		t.Fatal("the matching completion was refused")
	}
	for name, ok := range map[string]bool{
		"another message":  in.Completes("so-2", so.Pair, "REQUEST", hash("skel")),
		"another pair":     in.Completes("so-1", Pair{3, so.DTStamp}, "REQUEST", hash("skel")),
		"another method":   in.Completes("so-1", so.Pair, "CANCEL", hash("skel")),
		"another skeleton": in.Completes("so-1", so.Pair, "REQUEST", hash("other")),
	} {
		if ok {
			t.Errorf("%s completed", name)
		}
	}
	var w State
	web := w.Instance("")
	web.ApplyMessage(Message{Pair: Pair{2, at("20261201T090000Z")}, MessageID: "web-1", Method: "REQUEST", SkeletonHash: hash("skel")}, false)
	web.Awaiting = append(web.Awaiting, Awaiting{"bob", "web-1", hash("skel")})
	if web.Completes("web-1", Pair{2, at("20261201T090000Z")}, "REQUEST", hash("skel")) {
		t.Fatal("an unsigned skeleton-only message listed in awaiting was completed")
	}
}

func accounts(a string) string {
	return map[string]string{"mailto:alice@example.com": "alice", "mailto:bob@example.com": "bob",
		"mailto:carol@example.com": "carol", "mailto:mallory@example.com": "mallory"}[a]
}

// EE8: only the authorised signer moves an event, and a copy is bound to its organizer.
func TestV2SchedulingAuthorization(t *testing.T) {
	_, b := split(t, v2Meeting, Holder)
	dec, _ := DecodeBase(b)
	copyBase := dec.ICal
	msg := func(org string, extra ...string) []byte {
		return ics(append(append([]string{"BEGIN:VEVENT", "UID:m1", "DTSTAMP:20261202T090000Z", "SEQUENCE:3", "ORGANIZER:" + org,
			"ATTENDEE;PARTSTAT=ACCEPTED:mailto:bob@example.com"}, extra...), "END:VEVENT")...)
	}
	alice := msg("mailto:alice@example.com")
	if err := Authorize(copyBase, Incoming{Method: "REQUEST", Skeleton: alice, Signer: "alice"}, accounts); err != nil {
		t.Fatalf("the organizer's signed REQUEST: %v", err)
	}
	if err := Authorize(copyBase, Incoming{Method: "CANCEL", Skeleton: alice, Signer: "carol"}, accounts); !errors.Is(err, ErrNotOrganizer) {
		t.Fatalf("a CANCEL signed by another account: %v", err)
	}
	if err := Authorize(copyBase, Incoming{Method: "REQUEST", Skeleton: alice, Signer: "bob"}, accounts); !errors.Is(err, ErrNotOrganizer) {
		t.Fatalf("a signed non-organizer REQUEST: %v", err)
	}
	// An unsigned CANCEL passes authorization only to be ordered as unsigned: beside a signed
	// state it doesn't cancel.
	if err := Authorize(copyBase, Incoming{Method: "CANCEL", Skeleton: alice}, accounts); err != nil {
		t.Fatal(err)
	}
	var s State
	in := s.Instance("")
	in.ApplyMessage(Message{Pair: Pair{2, at("20261201T090000Z")}, MessageID: "a", Method: "REQUEST", SkeletonHash: hash("a")}, true)
	if in.ApplyMessage(Message{Pair: Pair{9, at("20261201T090000Z")}, MessageID: "c", Method: "CANCEL", SkeletonHash: hash("c")}, false) == Apply {
		t.Fatal("an unsigned CANCEL cancelled an event a signed message set")
	}
	// Mallory's signed REQUEST naming Mallory as ORGANIZER with Alice's UID: uid_taken.
	if err := Authorize(copyBase, Incoming{Method: "REQUEST", Skeleton: msg("mailto:mallory@example.com"), Signer: "mallory"}, accounts); !errors.Is(err, ErrUIDTaken) {
		t.Fatalf("Mallory's takeover: %v", err)
	}
	// A message whose override names another ORGANIZER than its master is refused.
	split2 := ics("BEGIN:VEVENT", "UID:m1", "ORGANIZER:mailto:alice@example.com", "END:VEVENT",
		"BEGIN:VEVENT", "UID:m1", "RECURRENCE-ID:20261217T100000Z", "ORGANIZER:mailto:mallory@example.com", "END:VEVENT")
	if err := Authorize(nil, Incoming{Method: "REQUEST", Skeleton: split2, Signer: "alice"}, accounts); !errors.Is(err, ErrOrganizers) {
		t.Fatalf("two organizers: %v", err)
	}
	// Replies: only from the attendee they answer for, who must be in the copy's base.
	reply := msg("mailto:alice@example.com")
	if err := Authorize(copyBase, Incoming{Method: "REPLY", Skeleton: reply, Signer: "bob", Attendee: "mailto:bob@example.com"}, accounts); err != nil {
		t.Fatalf("Bob's signed REPLY: %v", err)
	}
	if err := Authorize(copyBase, Incoming{Method: "REPLY", Skeleton: reply, Signer: "mallory", Attendee: "mailto:mallory@example.com"}, accounts); !errors.Is(err, ErrNotAttendee) {
		t.Fatalf("a REPLY from a non-attendee: %v", err)
	}
	if err := Authorize(copyBase, Incoming{Method: "REPLY", Skeleton: reply, Signer: "carol", Attendee: "mailto:bob@example.com"}, accounts); !errors.Is(err, ErrNotAttendee) {
		t.Fatalf("Carol signing Bob's REPLY: %v", err)
	}
	// An instance with no override: the master's attendees answer for it.
	if err := Authorize(copyBase, Incoming{Method: "REPLY", Skeleton: reply, Signer: "bob", Attendee: "mailto:bob@example.com", RecurrenceID: "20261217T100000Z"}, accounts); err != nil {
		t.Fatalf("a REPLY for an instance with no override: %v", err)
	}
	// A reply whose signed PARTSTAT differs from the skeleton is flagged.
	if ok, _ := ReplyMatches(reply, "", "mailto:bob@example.com", "DECLINED"); ok {
		t.Fatal("a differing PARTSTAT matched")
	}
	if ok, _ := ReplyMatches(reply, "", "mailto:BOB@example.com", "ACCEPTED"); !ok {
		t.Fatal("the matching PARTSTAT didn't match")
	}
}

// EE3: a zone keeps only its rules readable; its TZNAME and a component outside the readable set
// (a VJOURNAL) are content, and the merge brings them back from the base.
func TestV2ZonesAndContentComponents(t *testing.T) {
	raw := ics("BEGIN:VTIMEZONE", "TZID:Europe/Paris",
		"BEGIN:STANDARD", "DTSTART:19701025T030000", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0100", "TZNAME:CET", "END:STANDARD",
		"BEGIN:STANDARD", "DTSTART:19400101T000000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0100", "TZNAME:PMT", "END:STANDARD",
		"BEGIN:DAYLIGHT", "DTSTART:19700329T020000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0200", "TZNAME:CEST", "END:DAYLIGHT",
		"END:VTIMEZONE",
		"BEGIN:VEVENT", "UID:z1", "DTSTAMP:20261201T090000Z", "DTSTART;TZID=Europe/Paris:20261210T100000",
		"BEGIN:VALARM", "ACTION:EMAIL", "TRIGGER:-PT15M", "SUMMARY:Soon", "DESCRIPTION:Soon",
		"ATTENDEE;CN=Alarm Inbox:mailto:alarms@example.com", "END:VALARM", "END:VEVENT",
		"BEGIN:VJOURNAL", "UID:j1", "SUMMARY:private note", "ORGANIZER;CN=Journal Owner:mailto:owner@example.com", "END:VJOURNAL")
	sk, b := split(t, raw, Holder)
	if bytes.Contains(sk, []byte("TZNAME")) || bytes.Contains(sk, []byte("VJOURNAL")) || !bytes.Contains(sk, []byte("TZID=Europe/Paris")) {
		t.Fatalf("skeleton:\n%s", sk)
	}
	if err := ValidateV2(sk); err != nil {
		t.Fatal(err)
	}
	m := merged(t, sk, nil, base(1, b))
	if bytes.Contains(sk, []byte("example.com")) {
		t.Fatalf("a content component's address reached the skeleton:\n%s", sk)
	}
	// The Guide, round 14 (#285): only a VEVENT's or VTODO's addresses move to sidecars; an
	// EMAIL alarm's or a VJOURNAL's stay whole in the base.
	for _, want := range []string{"TZNAME:CET", "TZNAME:CEST", "private note", "TZID=Europe/Paris:20261210T100000",
		"ATTENDEE;CN=Alarm Inbox:mailto:alarms@example.com", "ORGANIZER;CN=Journal Owner:mailto:owner@example.com"} {
		if !bytes.Contains(m.ICal, []byte(want)) {
			t.Errorf("merged lacks %s:\n%s", want, m.ICal)
		}
	}
	// The Guide, round 16 (#285): a content-only component keeps each trust entry through a
	// merge and a fold, not only its component entry.
	_, folded, _, err := FoldV2(sk, []LayerV2{base(1, b)}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	fb, err := DecodeBase(folded)
	if err != nil {
		t.Fatal(err)
	}
	jk := string(bindB([]byte("VJOURNAL"), []byte("j1"), nil))
	for _, it := range []Item{{jk, "component", ""}, {jk, "property", "SUMMARY"}, {jk, "property", "ORGANIZER"}} {
		if m.Trust[it] != Holder || fb.Trust[it] != Holder {
			t.Errorf("%v: merged trust %q, folded trust %q", it, m.Trust[it], fb.Trust[it])
		}
	}
	if bytes.Count(m.ICal, []byte("TZNAME:CET\r")) != 1 || bytes.Count(m.ICal, []byte("TZNAME:PMT\r")) != 1 {
		t.Fatalf("a zone rule took another rule's content:\n%s", m.ICal)
	}
	if bytes.Index(m.ICal, []byte("TZNAME:PMT")) < bytes.Index(m.ICal, []byte("DTSTART:19400101T000000")) {
		t.Fatalf("the second STANDARD rule took the first's name:\n%s", m.ICal)
	}
}

// EE3: v2 patches follow v2's readable set: X-KY-HABIT is content a patch sets, while X-KY-ROOM
// and the addresses are readable and change only in the skeleton.
func TestV2Patches(t *testing.T) {
	habit := []Op{{Op: "set", Component: "VEVENT", Property: "X-KY-HABIT", Values: []PropValue{{Value: "weekly"}}}}
	p, err := EncodePatchV2(habit)
	if err != nil {
		t.Fatalf("a v2 patch of X-KY-HABIT: %v", err)
	}
	for _, prop := range []string{"X-KY-ROOM", "ATTENDEE", "ORGANIZER", "DTSTART"} {
		if _, err := EncodePatchV2([]Op{{Op: "set", Component: "VEVENT", Property: prop}}); err == nil {
			t.Errorf("a v2 patch of readable %s encoded", prop)
		}
	}
	if _, err := DecodePatchV2([]byte(`[{"op":"set","component":"VEVENT","property":"X-KY-ROOM"}]`)); err == nil {
		t.Fatal("a v2 patch of X-KY-ROOM decoded")
	}
	sk, b := split(t, v2Meeting, Holder)
	m := merged(t, sk, nil, base(1, b), LayerV2{Layer: Layer{Seq: 2, Plaintext: p}, Source: "feed"})
	if !bytes.Contains(m.ICal, []byte("X-KY-HABIT:weekly")) || m.Trust[Item{evKey("m1", ""), "property", "X-KY-HABIT"}] != "feed" {
		t.Fatalf("the habit patch: %q\n%s", m.Trust[Item{evKey("m1", ""), "property", "X-KY-HABIT"}], m.ICal)
	}
	if _, err := MergeV2(sk, []LayerV2{base(1, b), {Layer: Layer{Seq: 2, Plaintext: p}}}, nil); err == nil {
		t.Fatal("a patch with no trust source merged")
	}
}

// Security round 17 (#285): the scheduling state decides which organizer messages apply, so it
// comes only from the newest base a holder wrote. A newer base under a worker or inbox key (a
// Source given) sets nothing, and its state is flagged; a fold keeps the trusted state.
func TestV2StateOnlyFromTrustedBase(t *testing.T) {
	sk, b := split(t, v2Meeting, Holder)
	withState := func(enc []byte, s State) []byte {
		t.Helper()
		d, err := DecodeBase(enc)
		if err != nil {
			t.Fatal(err)
		}
		if d.State, err = EncodeState(s); err != nil {
			t.Fatal(err)
		}
		out, err := EncodeBase(d, 0)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	trusted, _ := EncodeState(State{{Signed: &Message{Pair: Pair{2, at("20261201T090000Z")}, MessageID: "m-1", Method: "REQUEST", SkeletonHash: hash("s")}}})
	a := withState(b, State{{Signed: &Message{Pair: Pair{2, at("20261201T090000Z")}, MessageID: "m-1", Method: "REQUEST", SkeletonHash: hash("s")}}})
	high := withState(b, State{{Signed: &Message{Pair: Pair{99, at("20271201T090000Z")}, MessageID: "m-x", Method: "REQUEST", SkeletonHash: hash("x")}}})
	worker := base(2, high)
	worker.Source = "room"
	m := merged(t, sk, nil, base(1, a), worker)
	if !bytes.Equal(m.State, trusted) {
		t.Fatal("a worker-key base set the scheduling state")
	}
	if len(m.Flags) != 1 || m.Flags[0].Kind != "untrusted-state" {
		t.Fatalf("flags %v", m.Flags)
	}
	_, folded, _, err := FoldV2(sk, []LayerV2{base(1, a), worker}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if fb, err := DecodeBase(folded); err != nil || !bytes.Equal(fb.State, trusted) {
		t.Fatalf("the fold sealed another state: %v", err)
	}
	// With no trusted base at all, the state is empty, never the untrusted one.
	if m := merged(t, sk, nil, worker); m.State != nil {
		t.Fatal("an untrusted base's state was kept with no trusted base")
	}
	// A holder's own newer base sets it, unflagged.
	if m := merged(t, sk, nil, base(1, a), base(2, high)); bytes.Equal(m.State, trusted) || len(m.Flags) != 0 {
		t.Fatalf("a holder's newer base: flags %v", m.Flags)
	}
}

// Planning or receiving against a clone never changes the state it was cloned from: a retry
// after a failed upload plans from the same saved state.
func TestStateCloneSharesNothing(t *testing.T) {
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	orig := State{{RecurrenceID: "", Replies: []ReplyState{{Address: "mailto:bob@acme.example"}},
		Awaiting: []Awaiting{{Recipient: "bob", MessageID: "m1", SkeletonHash: []byte{1}}, {Recipient: "carol", MessageID: "m2"}}}}
	c := orig.Clone()
	in := c.Instance("")
	in.ApplyReply("mailto:bob@acme.example", Pair{Sequence: 1, DTStamp: at}, true)
	in.Awaiting = slices.DeleteFunc(in.Awaiting, func(a Awaiting) bool { return a.Recipient == "bob" })
	if orig[0].Replies[0].Signed != nil {
		t.Fatal("a reply applied to the clone changed the original")
	}
	if len(orig[0].Awaiting) != 2 || orig[0].Awaiting[0].MessageID != "m1" || orig[0].Awaiting[1].MessageID != "m2" {
		t.Fatalf("removing an awaiting entry from the clone changed the original: %+v", orig[0].Awaiting)
	}
	if State(nil).Clone() != nil {
		t.Fatal("nil state cloned to non-nil")
	}
}

func TestSameTimesV2(t *testing.T) {
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:u1\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261220T120000Z\r\nDTEND:20261220T130000Z\r\nRRULE:FREQ=WEEKLY\r\nSUMMARY:secret\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:u1\r\nDTSTAMP:20261201T000000Z\r\nRECURRENCE-ID:20261227T120000Z\r\nDTSTART:20261227T140000Z\r\nDTEND:20261227T150000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	sk, b, err := SplitV2([]byte(raw), Holder)
	if err != nil {
		t.Fatal(err)
	}
	if !SameTimesV2(sk, b.ICal) {
		t.Fatal("a split's own skeleton differs from its base")
	}
	for _, c := range [][2]string{
		{"DTSTART:20261227T140000Z", "DTSTART:20261227T160000Z"},
		{"RRULE:FREQ=WEEKLY", "RRULE:FREQ=DAILY"},
		{"RRULE:FREQ=WEEKLY\r\n", "RRULE:FREQ=WEEKLY\r\nEXDATE:20261227T120000Z\r\n"},
		{"RECURRENCE-ID:20261227T120000Z", "RECURRENCE-ID:20270103T120000Z"},
	} {
		changed := strings.Replace(string(sk), c[0], c[1], 1)
		if changed == string(sk) {
			t.Fatalf("%q not in skeleton:\n%s", c[0], sk)
		}
		if SameTimesV2([]byte(changed), b.ICal) {
			t.Errorf("%q -> %q passed", c[0], c[1])
		}
	}
	// A readable property that does not place the item in time may differ.
	if !SameTimesV2([]byte(strings.Replace(string(sk), "DTSTAMP:20261201T000000Z", "DTSTAMP:20261202T000000Z", 1)), b.ICal) {
		t.Error("a changed DTSTAMP was refused")
	}
}
