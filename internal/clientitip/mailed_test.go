package clientitip

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calpart"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// mailed is object as KyPost hands it over: cut and sealed at its edge to d's inbox key.
func (d *desk) mailed(object, method, from, proof string) MailIn {
	d.t.Helper()
	b, _ := d.p.acct.Bundles.Head()
	key := b.Field("inbox public key")
	in := MailIn{Arrived: tNow, Fields: contentkey.KyPostInbound{Cell: tCell, Org: tOrg, Account: d.p.id, From: from, Method: method,
		EventID: mailEvent + "1", InboxKeyVersion: b.FieldInt("inbox key version"), InboxKeyHash: contentkey.KyPostKeyHash(key), Proof: proof}}
	o, code := calpart.Parse(d.t.Context(), []byte(object), method)
	if code != calpart.None {
		d.t.Fatalf("%s: %s", code, object)
	}
	if in.Skeleton, code = o.Skeleton(d.t.Context()); code != calpart.None {
		d.t.Fatal(code)
	}
	var err error
	if in.Sealed, err = contentkey.SealKyPostInbound(key, in.Fields, []byte(object)); err != nil {
		d.t.Fatal(err)
	}
	return in
}

// answerMail is a REPLY as a mail program writes it; seq "" names no version.
func answerMail(uid, organizer, attendee, partstat, seq, stamp string, more ...string) string {
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//test//EN", "METHOD:REPLY", "BEGIN:VEVENT", "UID:" + uid, "DTSTAMP:" + stamp,
		"ORGANIZER:" + organizer, "ATTENDEE;PARTSTAT=" + partstat + ":mailto:" + attendee}
	if seq != "" {
		lines = append(lines, "SEQUENCE:"+seq)
	}
	return strings.Join(append(append(lines, more...), "END:VEVENT", "END:VCALENDAR"), "\r\n") + "\r\n"
}

func (d *desk) mailReply(in MailIn, accept bool) *MailAnswer {
	d.t.Helper()
	a, err := d.env.OpenMailAnswer(in, d.copy, accept)
	if err != nil {
		d.t.Fatal(err)
	}
	if a.Object != nil {
		d.keep(&GuestPlan{Object: a.Object, State: a.State, Unchanged: true}, nil, itip.MethodReply)
	}
	return a
}

func (d *desk) outside(address string) GuestView {
	d.t.Helper()
	gs, err := Guests(d.copy.Base, d.copy.State)
	if err != nil {
		d.t.Fatal(err)
	}
	for _, g := range gs {
		if g.Address == address {
			return g
		}
	}
	d.t.Fatalf("no guest %s: %+v", address, gs)
	return GuestView{}
}

func calOf(t *testing.T, raw []byte) *ical.Calendar {
	t.Helper()
	cal, err := itip.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return cal
}

// What the contract's tables say, by the code that decides it (KyPost's calendar-sealed-send-v2.md, section 8).
func TestArrivedMailAsAgreed(t *testing.T) {
	raw, err := os.ReadFile("testdata/calendar-sealed-send-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	var ex struct {
		ArrivedAnswers []struct {
			Name, Proof, Organizer, Attendee, Result string
			Event                                    struct {
				Organizer string
				Own       bool
				Guests    []string
			}
			Unchanged bool
		} `json:"arrived_answers"`
		Cancellations []struct {
			Name, Proof, From, Account string
			InvitedBy                  string `json:"invited_by"`
			Attendees                  []string
			Sequence                   int
			DTStamp, Arrived           string
			Held                       struct {
				Sequence int
				DTStamp  string
			}
			Marks bool
		}
	}
	if err := json.Unmarshal(raw, &ex); err != nil {
		t.Fatal(err)
	}
	if len(ex.ArrivedAnswers) == 0 || len(ex.Cancellations) == 0 {
		t.Fatal("no examples")
	}
	ps := map[string]*person{}
	at := func(address string) *desk {
		if ps[address] == nil {
			ps[address] = enrollWeb(t, "p"+fmt.Sprint(len(ps)), address)
		}
		p := ps[address]
		return &desk{t: t, p: p, env: newOrg(t, p).env(p, pins(t, p, nil))}
	}
	for _, a := range ex.ArrivedAnswers {
		me := at(a.Event.Organizer)
		organizer := a.Event.Organizer
		if !a.Event.Own {
			organizer = "zoe@example.org"
		}
		st := skeleton.State{}
		in := st.Instance("")
		for _, g := range a.Event.Guests {
			s := in.Guest("mailto:" + g)
			s.Told = skeleton.ToldOutside
			s.Sent(skeleton.GuestVersion{Sequence: 1, Since: 1, MessageID: "a"})
			if !a.Unchanged {
				in.Moved = 2
				s.Sent(skeleton.GuestVersion{Sequence: 2, Since: 2, MessageID: "b"})
			}
		}
		me.copy = Copy{Base: event(organizer, "uid-1", 2, "x", a.Event.Guests...), State: st}
		from := strings.TrimPrefix(a.Attendee, "mailto:")
		if a.Organizer == "" {
			continue // KyPost doesn't take it, and calpart doesn't read it
		}
		got, err := me.env.OpenMailAnswer(me.mailed(answerMail("uid-1", a.Organizer, from, "ACCEPTED", "1", "20261208T080000Z"), "REPLY", from, a.Proof), me.copy, false)
		if err != nil || got.Outcome != a.Result {
			t.Errorf("%s: %+v, %v", a.Name, got, err)
		}
		if filed := got != nil && got.Object != nil; filed != (a.Result == MailCounts) {
			t.Errorf("%s: filed by itself: %v", a.Name, filed)
		}
	}
	day := func(s string) time.Time {
		at, err := time.Parse(dtstampLayout, s)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	for _, c := range ex.Cancellations {
		me := at(c.Account)
		st := skeleton.State{}
		held := &skeleton.Message{Pair: skeleton.Pair{Sequence: uint64(c.Held.Sequence), DTStamp: day(c.Held.DTStamp)}, MessageID: mailEvent + "0", Method: "REQUEST"}
		organizer := c.InvitedBy
		if organizer == "" { // a signed one
			organizer, held.MessageID = c.From, "m"
			st.Instance("").Signed = held
		} else {
			st.Instance("").Unsigned = held
		}
		me.copy = Copy{Base: event(organizer, "uid-1", c.Held.Sequence, "x", c.Account), State: st}
		lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//test//EN", "METHOD:CANCEL", "BEGIN:VEVENT", "UID:uid-1", "DTSTAMP:" + c.DTStamp,
			"DTSTART:20261210T090000Z", "STATUS:CANCELLED", "ORGANIZER:mailto:" + c.From}
		if c.Sequence > 0 || c.Name != "without a version" {
			lines = append(lines, "SEQUENCE:"+fmt.Sprint(c.Sequence))
		}
		for _, a := range c.Attendees {
			lines = append(lines, "ATTENDEE:"+a)
		}
		in := me.mailed(strings.Join(append(lines, "END:VEVENT", "END:VCALENDAR", ""), "\r\n"), "CANCEL", c.From, c.Proof)
		in.Arrived = day(c.Arrived)
		got, err := me.env.OpenMailInvitation(in, me.copy)
		if err != nil {
			t.Errorf("%s: %v", c.Name, err)
			continue
		}
		if marks := got.Outcome == InvitationCancel && got.Proven; marks != c.Marks {
			t.Errorf("%s: marks %v: %+v", c.Name, marks, got)
		}
		if got.Object != nil && got.Outcome != InvitationCancel {
			t.Errorf("%s: something to file with %s", c.Name, got.Outcome)
		}
	}
}

// An answer by mail counts, a later one replaces it, and what the organizer set stays until the guest writes again.
func TestAnswersByMail(t *testing.T) {
	alice, _, _ := withPat(t)
	alice.approved(lunch(), patAddr)
	uid := uidOf(calOf(t, alice.copy.Base))
	const me = "mailto:alice@acme.example"
	send := func(partstat, seq, stamp, proof string) MailIn {
		return alice.mailed(answerMail(uid, me, patAddr, partstat, seq, stamp), "REPLY", patAddr, proof)
	}
	seq := fmt.Sprint(itip.Sequence(calOf(t, alice.copy.Base)))
	if a := alice.mailReply(send("ACCEPTED", seq, "20261209T083000Z", "sender"), false); a.Outcome != MailCounts {
		t.Fatalf("the first answer: %+v", a)
	}
	if g := alice.outside(patAddr); g.Answer != "ACCEPTED" || g.AnswerBy != skeleton.AnswerMail || !g.Delivered {
		t.Fatalf("the guest: %+v", g)
	}
	if a := alice.mailReply(send("ACCEPTED", seq, "20261209T083000Z", "sender"), false); a.Outcome != MailOld {
		t.Fatalf("the same mail again: %+v", a)
	}
	// Nobody proved who sent it: only the organizer makes it count, and then it is theirs.
	partly := send("DECLINED", seq, "20261209T084000Z", "sender_partly")
	if a := alice.mailReply(partly, false); a.Outcome != MailOffered || a.Object != nil || alice.outside(patAddr).Answer != "ACCEPTED" {
		t.Fatalf("an unproven answer: %+v", a)
	}
	alice.mailReply(partly, true)
	if g := alice.outside(patAddr); g.Answer != "DECLINED" || g.AnswerBy != skeleton.AnswerOrganizer || g.Earlier != "ACCEPTED" {
		t.Fatalf("accepted: %+v", g)
	}
	// Written before that: history, once.
	before := send("TENTATIVE", seq, "20261209T085000Z", "sender")
	if a := alice.mailReply(before, false); a.Outcome != MailHistory || a.Object == nil {
		t.Fatalf("an older mail: %+v", a)
	}
	if g := alice.outside(patAddr); g.Answer != "DECLINED" || g.Earlier != "TENTATIVE" {
		t.Fatalf("after an older mail: %+v", g)
	}
	if a := alice.mailReply(before, false); a.Outcome != MailOld {
		t.Fatalf("the older mail again: %+v", a)
	}
	// A clock far ahead counts as the arrival, so the next answer still replaces it.
	ahead := send("ACCEPTED", seq, "20301209T085000Z", "sender")
	ahead.Arrived = tNow.Add(time.Hour)
	if a := alice.mailReply(ahead, false); a.Outcome != MailCounts || alice.outside(patAddr).Earlier != "DECLINED" {
		t.Fatalf("a newer mail: %+v %+v", a, alice.outside(patAddr))
	}
	next := send("DECLINED", "", "20261209T110000Z", "sender") // and names no version: nothing moved since the invitation
	next.Arrived = tNow.Add(2 * time.Hour)
	if a := alice.mailReply(next, false); a.Outcome != MailCounts || alice.outside(patAddr).Answer != "DECLINED" {
		t.Fatalf("an answer without a version: %+v", a)
	}

	// Another time: an answer to the old one, or to no version at all, is only offered.
	alice.approved(edited(alice.copy.Base, later), patAddr)
	for _, s := range []string{seq, "", "0"} {
		in := send("ACCEPTED", s, "20261209T130000Z", "sender")
		in.Arrived = tNow.Add(4 * time.Hour)
		if a := alice.mailReply(in, false); a.Outcome != MailOffered {
			t.Errorf("an answer to version %q after a move: %+v", s, a)
		}
	}
	now := fmt.Sprint(itip.Sequence(calOf(t, alice.copy.Base)))
	in := send("ACCEPTED", now, "20261209T130000Z", "sender")
	in.Arrived = tNow.Add(4 * time.Hour)
	if a := alice.mailReply(in, false); a.Outcome != MailCounts {
		t.Fatalf("an answer to the new time: %+v", a)
	}

	// Set by hand, on the word of the guest on the phone.
	plan, err := alice.env.SetAnswer(alice.copy.Base, alice.copy.State, patAddr, "DECLINED")
	alice.keep(plan, err, "")
	if g := alice.outside(patAddr); g.Answer != "DECLINED" || g.AnswerBy != skeleton.AnswerOrganizer || len(plan.Messages) != 0 {
		t.Fatalf("set by hand: %+v", g)
	}
	if _, err := alice.env.SetAnswer(alice.copy.Base, alice.copy.State, "zoe@partner.example", "DECLINED"); !errors.Is(err, skeleton.ErrNotAttendee) {
		t.Fatalf("somebody who isn't invited: %v", err)
	}

	one := alice.mailed(answerMail(uid, me, patAddr, "DECLINED", now, "20261209T140000Z", "RECURRENCE-ID:20261210T090000Z"), "REPLY", patAddr, "sender")
	if a := alice.mailReply(one, true); a.Outcome != MailOneDate || a.Object != nil {
		t.Fatalf("one date: %+v", a)
	}
}

// Nothing the server changes on the way counts, and nobody else's mail opens.
func TestMailedMessageHoldsTogether(t *testing.T) {
	alice, bob, _ := withPat(t)
	object := strings.Replace(string(event(patAddr, "uid-pat", 0, "agenda", "bob@acme.example")), "VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:REQUEST\r\n", 1)
	good := bob.mailed(object, "REQUEST", patAddr, "sender")
	if _, err := alice.env.OpenMailInvitation(good, Copy{}); !errors.Is(err, ErrNotYours) {
		t.Fatalf("alice opened bob's mail: %v", err)
	}
	for name, change := range map[string]func(*MailIn){
		"the skeleton": func(m *MailIn) {
			m.Skeleton = []byte(strings.Replace(string(m.Skeleton), "20261210T090000Z", "20261210T100000Z", 1))
		},
		"the sender": func(m *MailIn) { m.Fields.From = "eve@partner.example" },
		"the proof":  func(m *MailIn) { m.Fields.Proof = "provider" },
		"the event":  func(m *MailIn) { m.Fields.EventID = mailEvent + "2" },
		"the method": func(m *MailIn) { m.Fields.Method = "CANCEL" },
		"no arrival": func(m *MailIn) { m.Arrived = time.Time{} },
	} {
		in := good
		change(&in)
		if inv, err := bob.env.OpenMailInvitation(in, Copy{}); !errors.Is(err, ErrEnvelope) {
			t.Errorf("%s: %+v, %v", name, inv, err)
		}
	}
}

// Somebody outside invites bob: he decides, and their own change and cancellation follow by themselves only
// when their domain signed for all of the mail.
func TestInvitationByMail(t *testing.T) {
	_, bob, read := withPat(t)
	mail := func(method string, seq int, stamp, proof, extra string) MailIn {
		o := string(event(patAddr, "uid-pat", seq, "agenda", "bob@acme.example", "carol@acme.example"))
		o = strings.NewReplacer("VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:"+method+"\r\n", "DTSTAMP:20261201T080000Z", "DTSTAMP:"+stamp, "X-EXTRA", "").Replace(o)
		if extra != "" {
			o = strings.Replace(o, "DTSTART:20261210T090000Z", extra, 1)
		}
		in := bob.mailed(o, method, patAddr, proof)
		in.Fields.EventID += stamp
		return bob.reseal(in, o)
	}
	open := func(in MailIn) *Invitation {
		t.Helper()
		inv, err := bob.env.OpenMailInvitation(in, bob.copy)
		if err != nil {
			t.Fatal(err)
		}
		return inv
	}
	unknown := open(mail("CANCEL", 1, "20261202T080000Z", "sender", ""))
	if unknown.Outcome != InvitationCancel || strings.Contains(string(unknown.Object), secret) {
		t.Fatalf("a cancellation of nothing: %+v", unknown)
	}
	inv := open(mail("REQUEST", 1, "20261202T080000Z", "sender", ""))
	if inv.Outcome != InvitationNew || !inv.Answerable || inv.Signer != "" || inv.Source != "mail" || !strings.Contains(string(inv.Shown), marker) {
		t.Fatalf("the invitation: %+v", inv)
	}
	ics, _ := read(bob.answer(inv, "ACCEPTED"))
	if !strings.Contains(ics, "PARTSTAT=ACCEPTED:mailto:bob@acme.example") {
		t.Fatalf("the answer:\n%s", ics)
	}
	if inv := open(mail("REQUEST", 1, "20261202T080000Z", "sender", "")); inv.Outcome != InvitationOld {
		t.Fatalf("the same again: %+v", inv)
	}
	const moved = "DTSTART:20261210T091500Z"
	if inv := open(mail("REQUEST", 2, "20261203T080000Z", "sender_partly", moved)); inv.Outcome != InvitationUpdate || inv.Proven || inv.Object == nil {
		t.Fatalf("a change nobody proved: %+v", inv)
	}
	change := open(mail("REQUEST", 2, "20261203T080000Z", "sender", moved))
	if change.Outcome != InvitationUpdate || !change.Proven {
		t.Fatalf("a change: %+v", change)
	}
	bob.take(change)
	if !strings.Contains(string(bob.copy.Base), "20261210T091500Z") || itip.Answer(calOf(t, bob.copy.Base), "mailto:bob@acme.example") != "NEEDS-ACTION" {
		t.Fatalf("the change isn't in the copy:\n%s", bob.copy.Base)
	}
	bob.take(open(mail("CANCEL", 2, "20261203T080000Z", "sender", moved)))
	if !itip.Ended(calOf(t, bob.copy.Base)) {
		t.Fatal("the cancellation left the event as it was")
	}
	if inv := open(mail("REQUEST", 3, "20261204T080000Z", "sender", "")); inv.Outcome != InvitationAgain {
		t.Fatalf("a new one after the end: %+v", inv)
	}
	if inv := open(mail("REQUEST", 2, "20261203T080000Z", "sender", moved)); inv.Outcome != InvitationOld {
		t.Fatalf("the ended one again: %+v", inv)
	}
}

// reseal is in with object sealed under the fields it has now.
func (d *desk) reseal(in MailIn, object string) MailIn {
	d.t.Helper()
	b, _ := d.p.acct.Bundles.Head()
	var err error
	if in.Sealed, err = contentkey.SealKyPostInbound(b.Field("inbox public key"), in.Fields, []byte(object)); err != nil {
		d.t.Fatal(err)
	}
	return in
}

// A signed event is never changed by mail, whoever it seems to come from.
func TestMailNeverChangesASignedEvent(t *testing.T) {
	alice, bob, _ := withPat(t)
	bob.take(bob.open(msgTo(t, alice.save(lunch(), nil, "bob"), "bob")))
	uid := uidOf(calOf(t, bob.copy.Base))
	for _, method := range []string{"REQUEST", "CANCEL"} {
		o := strings.Replace(string(event("alice@acme.example", uid, 9, "x", "bob@acme.example")), "VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:"+method+"\r\n", 1)
		o = strings.Replace(o, "DTSTAMP:20261201T080000Z", "DTSTAMP:20261209T085900Z", 1)
		inv, err := bob.env.OpenMailInvitation(bob.mailed(o, method, "alice@acme.example", "sender"), bob.copy)
		if err != nil || inv.Outcome != InvitationBeside || inv.Object != nil {
			t.Errorf("%s: %+v, %v", method, inv, err)
		}
	}
}
