package clientitip

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// sealed is ics as d would seal it for colleague to, whatever it says.
func (d *desk) sealed(method, to string, ics []byte) Message {
	d.t.Helper()
	sk, base, err := skeleton.SplitV2(edited(ics, "VERSION:2.0=>VERSION:2.0\r\nMETHOD:"+method), skeleton.Signed(d.p.id))
	if err != nil {
		d.t.Fatal(err)
	}
	content, err := skeleton.EncodeBase(base, 0)
	if err != nil {
		d.t.Fatal(err)
	}
	cal, err := decodeCal(sk)
	if err != nil {
		d.t.Fatal(err)
	}
	f, err := readSkeleton(sk)
	if err != nil {
		d.t.Fatal(err)
	}
	stamp, _ := events(cal)[0].Props.DateTime("DTSTAMP", nil)
	m, err := d.env.envelope(d.env.Classify("mailto:"+to+"@acme.example"), method, f.uid, "", skeleton.Pair{Sequence: f.seq, DTStamp: stamp}, sk, content, "")
	if err != nil {
		d.t.Fatal(err)
	}
	return *m
}

func unsigned(t *testing.T, m Message) Message {
	m.Record = resign(t, m.Record, contentkey.SignerRef{}, nil)
	return m
}

const organizer = "ORGANIZER;CN=Org:mailto:alice@acme.example\r\n"

// A message that names no organizer is nobody's event: it is refused, not filed and not answered.
func TestMessageWithoutAnOrganizer(t *testing.T) {
	o := newOffice(t, "alice", "bob")
	alice, bob := o.desk["alice"], o.desk["bob"]
	ics := event("alice@acme.example", "uid-lunch", 0, "agenda", "bob@acme.example")
	for _, method := range []string{"REQUEST", "CANCEL"} {
		if inv := bob.open(alice.sealed(method, "bob", ics)); inv.Object == nil {
			t.Fatalf("%s with an organizer: %+v", method, inv)
		}
		for name, edit := range map[string]string{"none": organizer + "=>", "no address": "mailto:alice@acme.example=>https://acme.example/alice"} {
			if inv, err := bob.env.OpenInvitation(inbound(alice.sealed(method, "bob", edited(ics, edit))), Copy{}); !errors.Is(err, ErrEnvelope) {
				t.Errorf("%s, organizer %s: %+v, %v", method, name, inv, err)
			}
		}
	}
	off := "SEQUENCE:0=>SEQUENCE:0\r\nSTATUS:CANCELLED"
	if _, err := alice.env.Discard(edited(ics, off), nil); err != nil {
		t.Fatalf("an event that was called off: %v", err)
	}
	if plan, err := alice.env.Discard(edited(ics, off, organizer+"=>"), nil); !errors.Is(err, ErrPlan) {
		t.Fatalf("without an organizer: %+v, %v", plan, err)
	}
}

// The only guest is removed: they are told by whom, though the event names no organizer any more.
func TestLastGuestRemoved(t *testing.T) {
	o := newOffice(t, "alice", "bob")
	alice, bob := o.desk["alice"], o.desk["bob"]
	bob.answer(bob.open(msgTo(t, alice.save(lunch(), nil, "bob"), "bob")), "ACCEPTED")
	out := alice.save(alice.copy.Base, nil)
	if bytes.Contains(out.Object, []byte("ORGANIZER")) || len(out.Messages) != 1 {
		t.Fatalf("without guests: %d messages, %s", len(out.Messages), out.Object)
	}
	if inv := bob.open(msgTo(t, out, "bob")); inv.Outcome != InvitationCancel || inv.Signer != "alice" {
		t.Fatalf("bob hears %+v", inv)
	}
	if g := alice.guest("bob"); !g.Removed {
		t.Fatalf("bob on alice's copy: %+v", g)
	}
	// From here on it is an ordinary event.
	for name, ed := range map[string]GuestEdit{"a change": {New: alice.copy.Base}, "its end": {}, "a new one": {New: lunch()}} {
		if ed.State = alice.copy.State; name != "a new one" {
			ed.Old = alice.copy.Base
		}
		if plan, err := alice.env.PlanGuests(ed); !errors.Is(err, ErrNoGuests) {
			t.Errorf("%s without guests: %+v, %v", name, plan, err)
		}
	}
	if plan, err := alice.env.Remind(alice.copy.Base, alice.copy.State, mails([]string{"bob"})); !errors.Is(err, ErrNoGuests) {
		t.Errorf("a reminder without guests: %+v, %v", plan, err)
	}
}

// Taking the signature off a message makes nothing of it: what a signed message ended stays ended.
func TestUnsignedAfterTheEnd(t *testing.T) {
	for _, end := range []string{"called off", "bob removed", "bob removes it"} {
		o := newOffice(t, "alice", "bob", "carol")
		alice, bob := o.desk["alice"], o.desk["bob"]
		first := msgTo(t, alice.save(lunch(), nil, "bob", "carol"), "bob")
		bob.take(bob.open(first))
		if got := bob.open(unsigned(t, first)); got.Outcome != InvitationOld {
			t.Errorf("%s: the same message without its signature: %s", end, got.Outcome)
		}
		moved := msgTo(t, alice.save(edited(alice.copy.Base, later), nil, "bob", "carol"), "bob")
		switch end {
		case "called off":
			bob.take(bob.open(msgTo(t, alice.save(nil, nil), "bob")))
		case "bob removed":
			bob.take(bob.open(msgTo(t, alice.save(alice.copy.Base, nil, "carol"), "bob")))
		case "bob removes it":
			bob.take(bob.open(moved))
			plan, err := bob.env.PlanAnswer(AnswerEdit{Object: bob.copy.Base, State: bob.copy.State, Remove: true})
			bob.keep(plan, err, "")
		}
		for name, m := range map[string]Message{"first": first, "newest": moved} {
			if got := bob.open(unsigned(t, m)); got.Outcome != InvitationOld || got.Object != nil {
				t.Errorf("%s: the %s invitation without its signature: %+v", end, name, got)
			}
		}
		newer := alice.sealed("REQUEST", "bob", edited(event("alice@acme.example", "uid-lunch", 9, "agenda", "bob@acme.example")))
		if got := bob.open(unsigned(t, newer)); got.Outcome != InvitationBeside || got.Object != nil || got.Shown == nil {
			t.Errorf("%s: a newer one that nobody signed: %+v", end, got)
		}
		if got := bob.open(newer); got.Outcome != InvitationAgain || got.Object == nil {
			t.Errorf("%s: a newer one that alice signed: %+v", end, got)
		}
	}
}

// Whoever the organizer leaves out is left out however the address is written, and an entry that leaves out
// nobody stops the save: somebody else was meant.
func TestNotToldNamesAGuest(t *testing.T) {
	o := newOffice(t, "alice", "bob", "carol")
	alice := o.desk["alice"]
	for _, bob := range []string{" bob@acme.example", "Bob@ACME.example\t", " mailto:bob@acme.example ", "MAILTO:bob@acme.example"} {
		plan, err := alice.env.PlanGuests(GuestEdit{New: lunch(), Guests: mails([]string{"bob", "carol"}), NotTold: []string{bob}})
		if err != nil || len(plan.Messages) != 1 || len(plan.NotTold) != 1 || plan.NotTold[0].Address != "mailto:bob@acme.example" {
			t.Errorf("%q: %+v, %v", bob, plan, err)
		}
	}
	for _, nobody := range []string{"", "bob", "bob @acme.example", "bobby@acme.example", "Bob <bob@acme.example>"} {
		if plan, err := alice.env.PlanGuests(GuestEdit{New: lunch(), Guests: mails([]string{"bob", "carol"}), NotTold: []string{nobody}}); !errors.Is(err, ErrPlan) {
			t.Errorf("%q: %+v, %v", nobody, plan, err)
		}
	}
}

// A message is about one event, the one it is filed on.
func TestMessageForAnotherEvent(t *testing.T) {
	o := newOffice(t, "alice", "bob")
	alice, bob := o.desk["alice"], o.desk["bob"]
	m := msgTo(t, alice.save(lunch(), nil, "bob"), "bob")
	yes := bob.answer(bob.open(m), "ACCEPTED")
	was := alice.copy
	alice.copy, bob.copy = Copy{}, Copy{}
	other := msgTo(t, alice.save(lunch("uid-lunch=>uid-dinner"), nil, "bob"), "bob")
	if inv, err := bob.env.OpenInvitation(inbound(m), Copy{Base: bob.open(other).Object}); !errors.Is(err, skeleton.ErrOtherEvent) {
		t.Fatalf("an invitation over another event: %+v, %v", inv, err)
	}
	in := ReplyIn{Record: yes.Record, Skeleton: yes.Skeleton, Attendee: "bob@acme.example"}
	if r, err := alice.env.FileReply(in, alice.copy, true); !errors.Is(err, skeleton.ErrOtherEvent) {
		t.Fatalf("an answer to another event: %+v, %v", r, err)
	}
	if r, err := alice.env.FileReply(in, was, true); err != nil || !r.Counts {
		t.Fatalf("the answer to its own: %+v, %v", r, err)
	}
	ev := string(yes.Skeleton)
	ev = ev[strings.Index(ev, "BEGIN:VEVENT"):strings.Index(ev, "END:VCALENDAR")]
	in = ReplyIn{Skeleton: edited(yes.Skeleton, "END:VCALENDAR=>"+strings.Replace(ev, "uid-lunch", "uid-dinner", 1)+"END:VCALENDAR"), Attendee: in.Attendee}
	if r, err := alice.env.FileReply(in, was, true); !errors.Is(err, ErrEnvelope) {
		t.Fatalf("an answer to two events: %+v, %v", r, err)
	}
}

// What arrives is as small as what is sent, and a skeleton is read with the same care as any message.
func TestMessageLimits(t *testing.T) {
	o := newOffice(t, "alice", "bob")
	alice, bob := o.desk["alice"], o.desk["bob"]
	for n, want := range map[int]error{MaxGuestText - 2<<10: nil, maxSealed + 1<<10: ErrEnvelope} {
		m := alice.sealed("REQUEST", "bob", event("alice@acme.example", "uid-lunch", 0, strings.Repeat("a", n), "bob@acme.example"))
		if _, err := bob.env.OpenInvitation(inbound(m), Copy{}); !errors.Is(err, want) {
			t.Errorf("%d bytes of text: %v", n, err)
		}
	}
	for name, sk := range map[string]string{
		"a panic in the decoder": "BEGIN:VCALENDAR\r\nX;A=\"b\"c:v\r\nEND:VCALENDAR\r\n",
		"a very long parameter":  "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nDTSTAMP;X=" + strings.Repeat("a", 1<<20) + ":20261201T080000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
	} {
		if _, err := readSkeleton([]byte(sk)); !errors.Is(err, ErrEnvelope) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An answer from before somebody was removed is no answer to the invitation they get later, and nothing
// counts any more once the event is called off.
func TestAnswerFromBefore(t *testing.T) {
	for name, between := range map[string]func(alice *desk, cancel Message){
		"at once":              func(*desk, Message) {},
		"after another change": func(alice *desk, _ Message) { alice.save(alice.copy.Base, nil, "carol") },
		"once forgotten": func(alice *desk, c Message) {
			alice.copy.State = Settle(alice.copy.State, []string{c.MessageID}, nil)
			alice.save(alice.copy.Base, nil, "carol")
		},
		"told at the next save": func(alice *desk, _ Message) { alice.save(alice.copy.Base, []string{"bob"}, "bob", "carol") },
	} {
		o := newOffice(t, "alice", "bob", "carol")
		alice, bob := o.desk["alice"], o.desk["bob"]
		yes := bob.answer(bob.open(msgTo(t, alice.save(lunch(), nil, "bob", "carol"), "bob")), "ACCEPTED")
		cancel := msgTo(t, alice.save(alice.copy.Base, nil, "carol"), "bob")
		bob.take(bob.open(cancel))
		between(alice, cancel)
		again := msgTo(t, alice.save(alice.copy.Base, nil, "bob", "carol"), "bob")
		// Another title isn't another time, and changes nothing about that.
		alice.save(edited(alice.copy.Base, "Quarterly layoffs=>Quarterly plans"), nil, "bob", "carol")
		if r := alice.reply(yes, "bob"); r.Counts || r.Old {
			t.Errorf("%s: the answer from before: %+v", name, r)
		}
		if g := alice.guest("bob"); g.Answer != "" || g.Earlier != "ACCEPTED" {
			t.Errorf("%s: bob on alice's copy: %+v", name, g)
		}
		if r := alice.reply(bob.answer(bob.open(again), "TENTATIVE"), "bob"); !r.Counts {
			t.Errorf("%s: the answer to the new invitation: %+v", name, r)
		}
	}
	for name, notTold := range map[string][]string{"told": nil, "not told": {"bob"}} {
		o := newOffice(t, "alice", "bob")
		alice, bob := o.desk["alice"], o.desk["bob"]
		yes := bob.answer(bob.open(msgTo(t, alice.save(lunch(), nil, "bob"), "bob")), "ACCEPTED")
		alice.save(nil, notTold)
		if r := alice.reply(yes, "bob"); r.Counts || itipAnswer(t, r.Object, "bob") != "NEEDS-ACTION" {
			t.Errorf("%s: an answer after the end: %+v", name, r)
		}
		if g := alice.guest("bob"); g.Answer != "" || g.Earlier != "ACCEPTED" {
			t.Errorf("%s: bob on alice's copy: %+v", name, g)
		}
	}
}

func itipAnswer(t *testing.T, object []byte, id string) string {
	t.Helper()
	cal, err := itip.Decode(object)
	if err != nil {
		t.Fatal(err)
	}
	who, _ := itip.ParseAddress("mailto:" + id + "@acme.example")
	return itip.Answer(cal, who)
}

// Meet hears of exactly those something goes to, before any of it is sealed, and stops all of it.
func TestMeetHearsOfWhoIsTold(t *testing.T) {
	o := newOffice(t, "alice", "bob", "carol", "dave")
	alice := o.desk["alice"]
	var met [][]string
	var no []string
	alice.env.Meet = func(to []string) ([]string, error) { met = append(met, to); return no, nil }
	told := func(want ...string) {
		t.Helper()
		for i := range want {
			want[i] = "mailto:" + want[i] + "@acme.example"
		}
		if len(want) == 0 && len(met) == 0 {
			return
		}
		if len(met) != 1 || !slices.Equal(met[0], want) {
			t.Fatalf("met %v, want %v", met, want)
		}
		met = nil
	}
	alice.save(lunch(), []string{"carol", "dave"}, "bob", "carol", "dave")
	told("bob")
	re, err := alice.env.Remind(alice.copy.Base, alice.copy.State, mails([]string{"dave"}))
	alice.keep(re, err, "")
	told("dave")
	was := alice.copy
	alice.save(alice.copy.Base, nil, "dave") // carol never heard of it
	told("bob", "dave")
	alice.copy = was
	alice.save(nil, nil)
	told("bob", "dave")
	alice.copy, no = was, []string{"mailto:dave@acme.example"}
	if plan, err := alice.env.PlanGuests(GuestEdit{Old: was.Base, New: was.Base, Guests: mails([]string{"bob", "carol", "dave"}), State: was.State}); err != nil || !slices.Equal(plan.Refused, no) || len(plan.Messages) != 0 {
		t.Fatalf("a refused guest: %+v, %v", plan, err)
	}
	told("bob", "carol", "dave")
}

// Time zones and parameters are filtered like the rest, and a mark needs neither.
func TestZonesAndParametersAreFiltered(t *testing.T) {
	zone := func(id string) string {
		return "BEGIN:VTIMEZONE\r\nTZID;X-P=tz-param:" + id + "\r\nLAST-MODIFIED:20200101T000000Z\r\nTZURL:https://evil.example/tz\r\nX-NOTE:zone-note\r\n" +
			"BEGIN:STANDARD\r\nDTSTART;X-P=rule-param:19701025T030000\r\nTZNAME:rule-name\r\nCOMMENT:rule-note\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\nEND:STANDARD\r\n" +
			"BEGIN:X-EXTRA\r\nX-NOTE:extra\r\nEND:X-EXTRA\r\nEND:VTIMEZONE\r\n"
	}
	o := newOffice(t, "alice", "bob")
	alice, bob := o.desk["alice"], o.desk["bob"]
	ics := edited(event("alice@acme.example", "uid-lunch", 0, "agenda", "bob@acme.example"),
		"BEGIN:VEVENT=>"+zone("Europe/Berlin")+zone("Europe/Paris")+zone("Europe/Berlin")+"BEGIN:VEVENT",
		"DTSTART:20261210T090000Z=>DTSTART;TZID=Europe/Berlin;X-P=start-param:20261210T100000", "DTEND:20261210T100000Z=>DTEND;TZID=Europe/Berlin:20261210T110000",
		"SUMMARY=>SUMMARY;ALTREP=\"https://evil.example/alt\";LANGUAGE=de")
	inv := bob.open(alice.sealed("REQUEST", "bob", ics))
	for _, x := range []string{"tz-param", "TZURL", "zone-note", "rule-param", "rule-name", "rule-note", "extra", "start-param", "ALTREP", "LANGUAGE", "Europe/Paris", "LAST-MODIFIED"} {
		if !bytes.Contains(ics, []byte(x)) || bytes.Contains(inv.Object, []byte(x)) || bytes.Contains(inv.Shown, []byte(x)) {
			t.Errorf("%s reached bob's calendar", x)
		}
	}
	if bytes.Count(inv.Object, []byte("BEGIN:VTIMEZONE")) != 1 || !bytes.Contains(inv.Object, []byte("TZOFFSETTO:+0100")) || !bytes.Contains(inv.Object, []byte("DTSTART;TZID=Europe/Berlin:20261210T100000")) {
		t.Fatalf("bob's copy: %s", inv.Object)
	}
	bob.take(inv)
	plan, err := bob.env.PlanAnswer(AnswerEdit{Object: bob.copy.Base, State: bob.copy.State, Remove: true})
	if bob.keep(plan, err, ""); bytes.Contains(plan.Object, []byte("VTIMEZONE")) || !bytes.Contains(plan.Object, []byte("DTSTART;TZID=Europe/Berlin:")) {
		t.Fatalf("bob's mark: %s", plan.Object)
	}
}
