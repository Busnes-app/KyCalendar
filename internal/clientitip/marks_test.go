package clientitip

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// signed is in with KyPost's signature, made at in.Arrived for mailbox; "" for d's own address.
func (d *desk) signed(in MailIn, mailbox string) MailIn {
	d.t.Helper()
	if mailbox == "" {
		mailbox = d.p.email
	}
	at := uint64(in.Arrived.Unix())
	sig, err := contentkey.SignKyPostArrival(d.kypost.signs, contentkey.KyPostArrival{KyPostInbound: in.Fields, KeyVersion: 7, Mailbox: mailbox, ArrivedAt: at}, in.Sealed)
	if err != nil {
		d.t.Fatal(err)
	}
	in.Signed = &MailSignature{KeyVersion: 7, ArrivedAt: at, Signature: sig}
	return in
}

// An answer counts by itself only with KyPost's signature, from a proven sender, and about the event as it is.
func TestProvenAnswerFilesItself(t *testing.T) {
	alice, _, _ := withPat(t)
	alice.approved(lunch(), patAddr)
	uid, seq := uidOf(calOf(t, alice.copy.Base)), fmt.Sprint(itip.Sequence(calOf(t, alice.copy.Base)))
	mail := func(partstat, seq, stamp, proof string, more ...string) MailIn {
		in := alice.mailed(answerMail(uid, "mailto:alice@acme.example", patAddr, partstat, seq, stamp, more...), "REPLY", patAddr, proof)
		in.Arrived = tNow.Add(time.Hour)
		return in
	}
	const stamp = "20261209T083000Z"
	good := alice.signed(mail("ACCEPTED", seq, stamp, "sender"), "")
	before := alice.copy
	for name, c := range map[string]struct {
		in      MailIn
		current bool
	}{
		"no signature": {mail("ACCEPTED", seq, stamp, "sender"), true},
		"another's": {func() MailIn {
			in := good
			s := *in.Signed
			s.Signature = slices.Clone(s.Signature)
			s.Signature[9] ^= 1
			in.Signed = &s
			return in
		}(), true},
		"another key's": {func() MailIn {
			in := good
			s := *in.Signed
			s.KeyVersion = 8
			in.Signed = &s
			return in
		}(), true},
		"to another mailbox":     {alice.signed(mail("ACCEPTED", seq, stamp, "sender"), "carol@acme.example"), true},
		"partly proven":          {alice.signed(mail("ACCEPTED", seq, stamp, "sender_partly"), ""), true},
		"only the provider":      {alice.signed(mail("ACCEPTED", seq, stamp, "provider"), ""), true},
		"a version nobody sent":  {alice.signed(mail("ACCEPTED", "99", stamp, "sender"), ""), false},
		"another time":           {alice.signed(mail("ACCEPTED", seq, stamp, "sender", "DTSTART:20261210T100000Z"), ""), false},
		"another, no version":    {alice.signed(mail("ACCEPTED", "0", stamp, "sender", "DTSTART:20261210T100000Z"), ""), false},
		"a day":                  {alice.signed(mail("ACCEPTED", seq, stamp, "sender", "DTSTART;VALUE=DATE:20261210"), ""), false},
		"a zone nobody here has": {alice.signed(mail("ACCEPTED", seq, stamp, "sender", "DTSTART;TZID=Our Office:20261210T090000"), ""), false},
	} {
		if a := alice.mailReply(c.in, false); a.Outcome != MailOffered || a.Current != c.current || a.Object != nil || !reflect.DeepEqual(alice.copy, before) {
			t.Errorf("%s: %+v", name, a)
		}
	}
	for _, start := range []string{"COMMENT:x", "DTSTART:20261210T090000Z", "DTSTART;TZID=Europe/Berlin:20261210T100000"} {
		alice.copy = before
		if a := alice.mailReply(alice.signed(mail("ACCEPTED", seq, stamp, "sender", start), ""), false); a.Object == nil || !a.Current {
			t.Fatalf("%s: %+v", start, a)
		}
		g := alice.outside(patAddr)
		if g.Answer != "ACCEPTED" || g.AnswerBy != skeleton.AnswerMail || itip.Answer(calOf(t, alice.copy.Base), "mailto:"+patAddr) != "ACCEPTED" {
			t.Fatalf("%s: %+v", start, g)
		}
		if a := alice.copy.State.Instance("").Guest("mailto:" + patAddr).Answer; a.Key != 7 {
			t.Fatalf("the key isn't kept: %+v", a)
		}
	}
	// The next one replaces it, and what it replaced stays to be seen.
	alice.mailReply(alice.signed(mail("DECLINED", seq, "20261209T084000Z", "sender"), ""), false)
	if g := alice.outside(patAddr); g.Answer != "DECLINED" || g.Earlier != "ACCEPTED" {
		t.Fatalf("the next one: %+v", g)
	}
	// What the organizer set stays before all that was written until then.
	plan, err := alice.env.SetAnswer(alice.copy.Base, alice.copy.State, patAddr, "TENTATIVE")
	alice.keep(plan, err, "")
	if a := alice.mailReply(alice.signed(mail("ACCEPTED", seq, "20261209T085000Z", "sender"), ""), false); a.Outcome != MailHistory || a.Object != nil {
		t.Fatalf("written before the organizer decided: %+v", a)
	}
	if g := alice.outside(patAddr); g.Answer != "TENTATIVE" || g.AnswerBy != skeleton.AnswerOrganizer {
		t.Fatalf("set by the organizer: %+v", g)
	}
	// The signed arrival bounds a clock that is ahead, whatever the server says about when it came.
	ahead := alice.signed(mail("ACCEPTED", seq, "20301209T085000Z", "sender"), "")
	ahead.Arrived = tNow.Add(5 * time.Hour)
	alice.mailReply(ahead, false)
	if u := alice.copy.State.Instance("").Replies[0].Unsigned; !u.DTStamp.Equal(tNow.Add(time.Hour)) {
		t.Fatalf("counts as written at %v", u.DTStamp)
	}
}

// series is a daily event of pat's with bob and carol, from 10 December on, as a mail of method; each of dates is
// one date's own lines, after a comma its start.
func series(method string, seq int, stamp string, dates ...string) string {
	o := string(event(patAddr, "uid-pat", seq, "agenda", "bob@acme.example", "carol@acme.example"))
	o = strings.Replace(o, "DTSTAMP:20261201T080000Z", "DTSTAMP:"+stamp, 1)
	ev := o[strings.Index(o, "BEGIN:VEVENT"):strings.Index(o, "END:VCALENDAR")]
	head, all := strings.Replace(o[:strings.Index(o, "BEGIN:VEVENT")], "VERSION:2.0", "VERSION:2.0\r\nMETHOD:"+method, 1), ""
	if method == "REQUEST" || len(dates) == 0 {
		all = strings.Replace(ev, "DTSTART:", "RRULE:FREQ=DAILY;COUNT=9\r\nDTSTART:", 1)
	}
	for _, d := range dates {
		rid, start, _ := strings.Cut(d, ",")
		if start == "" {
			start = strings.TrimSuffix(rid[strings.LastIndexByte(rid, ':')+1:], "Z") + "Z"
		}
		day, _, _ := strings.Cut(start, "T")
		all += strings.NewReplacer("DTSTART:20261210T090000Z", rid+"\r\nDTSTART:"+start, "DTEND:20261210T100000Z", "DTEND:"+day+"T230000Z").Replace(ev)
	}
	return head + all + "END:VCALENDAR\r\n"
}

func (d *desk) crossed() []string {
	whole, dates := Crossed(calOf(d.t, d.copy.Base), d.copy.State)
	if whole {
		return []string{"all"}
	}
	return dates
}

// status is what d's copy says of each of its entries, "" for one that has no STATUS.
func (d *desk) status() map[string]string {
	out := map[string]string{}
	for _, c := range events(calOf(d.t, d.copy.Base)) {
		out[ridOf(c)] = ""
		if p := c.Props.Get(ical.PropStatus); p != nil {
			out[ridOf(c)] = p.Value
		}
	}
	return out
}

func (d *desk) undo(date string) error {
	d.t.Helper()
	plan, err := d.env.PlanAnswer(AnswerEdit{Object: d.copy.Base, State: d.copy.State, Date: date, Undo: true})
	if err != nil {
		return err
	}
	if len(plan.Messages)+len(plan.NotTold) != 0 {
		d.t.Fatalf("taking a mark back told somebody: %+v", plan)
	}
	d.keep(plan, nil, "")
	return nil
}

// A proven cancellation marks the event or its one date and deletes nothing. One click takes that back, and the
// same message doesn't mark it again, a newer one does.
func TestProvenCancellationMarks(t *testing.T) {
	const day, other = "20261212T090000Z", "20261213T090000Z"
	_, bob, _ := withPat(t)
	mail := func(o string) MailIn {
		method := "CANCEL"
		if strings.Contains(o, "METHOD:REQUEST") {
			method = "REQUEST"
		}
		in := bob.mailed(o, method, patAddr, "sender")
		in.Arrived = tNow.Add(12 * time.Hour)
		return bob.signed(in, "")
	}
	open := func(in MailIn) *Invitation {
		t.Helper()
		inv, err := bob.env.OpenMailInvitation(in, bob.copy)
		if err != nil {
			t.Fatal(err)
		}
		return inv
	}
	file := func(what, o, date string) {
		t.Helper()
		inv := open(mail(o))
		if inv.Outcome != InvitationCancel || !inv.Proven || inv.Date != date || inv.Object == nil {
			t.Fatalf("%s: %+v", what, inv)
		}
		bob.take(inv)
	}
	old := func(what, o string) {
		t.Helper()
		if inv := open(mail(o)); inv.Outcome != InvitationOld || inv.Object != nil || inv.Proven {
			t.Fatalf("%s: %+v", what, inv)
		}
	}
	want := func(what string, crossed ...string) {
		t.Helper()
		if got := bob.crossed(); !slices.Equal(got, crossed) {
			t.Fatalf("%s: crossed out %v, want %v", what, got, crossed)
		}
	}
	rid := func(day string) string { return "RECURRENCE-ID:" + day }

	// Of an event this calendar never had, nothing is filed and no name of it is kept.
	for _, o := range []string{series("CANCEL", 1, "20261209T100000Z"), series("CANCEL", 1, "20261209T100000Z", rid(day))} {
		if inv := open(mail(o)); inv.Outcome != InvitationCancel || inv.Proven || strings.Contains(string(inv.Object), secret) {
			t.Fatalf("of nothing: %+v", inv)
		}
	}
	if inv := open(mail(series("REQUEST", 0, "20261209T080000Z", rid(other)+",20261213T120000Z"))); inv.Outcome != InvitationNew || inv.Proven {
		t.Fatalf("an invitation files itself: %+v", inv)
	} else {
		bob.answer(inv, "ACCEPTED")
	}
	one, err := bob.env.PlanAnswer(AnswerEdit{Object: bob.copy.Base, State: bob.copy.State, Date: other, Answer: "TENTATIVE"})
	bob.keep(one, err, "")
	invited := bob.copy
	cancelDay := series("CANCEL", 0, "20261209T100000Z", rid(day))

	for name, in := range map[string]MailIn{
		"no signature": func() MailIn { in := mail(cancelDay); in.Signed = nil; return in }(),
		"partly": func() MailIn {
			in := bob.mailed(cancelDay, "CANCEL", patAddr, "sender_partly")
			in.Arrived = tNow.Add(12 * time.Hour)
			return bob.signed(in, "")
		}(),
	} {
		if inv := open(in); inv.Outcome != InvitationCancel || inv.Proven || inv.Object == nil {
			t.Fatalf("%s: %+v", name, inv)
		}
	}
	if inv, err := bob.env.OpenMailInvitation(mail(cancelDay), Copy{Base: bob.copy.Base, State: bob.copy.State, Foreign: true}); err != nil || inv.Object != nil || inv.Proven {
		t.Fatalf("a copy of somebody else's words: %+v, %v", inv, err)
	}

	// One date, which gets an entry for it.
	file("one date", cancelDay, day)
	want("one date", day)
	if s := bob.status(); s[day] != "CANCELLED" || s[""] != "" || s[other] != "" {
		t.Fatalf("one date: %v", s)
	}
	if u := bob.copy.State.Instance(day).Unsigned; u.Key != 7 || !u.Marked[0].Added {
		t.Fatalf("what is kept of it: %+v", u)
	}
	old("the same again", cancelDay)
	if _, err := bob.env.PlanAnswer(AnswerEdit{Object: bob.copy.Base, State: bob.copy.State, Date: day, Answer: "ACCEPTED"}); !errors.Is(err, ErrEnded) {
		t.Fatalf("an answer to a date that was called off: %v", err)
	}
	for name, a := range map[string]AnswerEdit{"with an answer": {Date: day, Answer: "ACCEPTED"}, "with a removal": {Remove: true}} {
		a.Object, a.State, a.Undo = bob.copy.Base, bob.copy.State, true
		if plan, err := bob.env.PlanAnswer(a); !errors.Is(err, ErrPlan) {
			t.Fatalf("taken back %s: %+v, %v", name, plan, err)
		}
	}
	if err := bob.undo(day); err != nil {
		t.Fatal(err)
	}
	want("taken back")
	if !reflect.DeepEqual(bob.status(), map[string]string{"": "", other: ""}) || on(t, bob.copy.Base, other, "bob") != "TENTATIVE" {
		t.Fatalf("taken back: %v", bob.status())
	}
	old("the same after that", cancelDay)
	if err := bob.undo(day); !errors.Is(err, ErrPlan) {
		t.Fatalf("taken back twice: %v", err)
	}
	file("a newer one", series("CANCEL", 0, "20261209T101000Z", rid(day)), day)
	file("a changed date", series("CANCEL", 0, "20261209T102000Z", rid(other)), other)
	want("two dates", day, other)

	// A changed event from who invited brings back only what was called off before it.
	between := open(mail(series("REQUEST", 0, "20261209T101500Z", rid(other)+",20261213T130000Z")))
	if between.Outcome != InvitationUpdate || between.Proven {
		t.Fatalf("a change files itself: %+v", between)
	}
	two := bob.copy
	bob.take(between)
	want("a change sent between the two", other)
	if err := bob.undo(other); err != nil || !strings.Contains(string(bob.copy.Base), "20261213T130000Z") {
		t.Fatalf("the change to it is lost: %v\n%s", err, bob.copy.Base)
	}
	bob.copy = two
	same := open(mail(series("REQUEST", 0, "20261209T103000Z", rid(other)+",20261213T120000Z")))
	bob.take(same)
	want("a change sent after both")
	if on(t, bob.copy.Base, other, "bob") != "TENTATIVE" {
		t.Fatal("a date that came back as it was lost its answer")
	}

	// All of it: over what is already called off, and each of the two is taken back on its own.
	bob.copy = two
	file("everything", series("CANCEL", 1, "20261209T110000Z"), "")
	want("everything", "all")
	if !itip.Ended(calOf(t, bob.copy.Base)) || !strings.Contains(string(bob.copy.Base), secret) || itip.Sequence(calOf(t, bob.copy.Base)) != 0 {
		t.Fatalf("everything:\n%s", bob.copy.Base)
	}
	old("one date after everything", series("CANCEL", 2, "20261209T115000Z", rid("20261214T090000Z")))
	if err := bob.undo(day); !errors.Is(err, ErrEnded) {
		t.Fatalf("one date of what is over: %v", err)
	}
	if err := bob.undo(""); err != nil {
		t.Fatal(err)
	}
	want("everything taken back", day, other)
	old("everything again", series("CANCEL", 1, "20261209T110000Z"))
	if s := bob.status(); s[""] != "" || s[day] != "CANCELLED" {
		t.Fatalf("everything taken back: %v", s)
	}

	// Removed: a mark of nothing, and nothing to take back.
	file("everything once more", series("CANCEL", 1, "20261209T111000Z"), "")
	plan, err := bob.env.PlanAnswer(AnswerEdit{Object: bob.copy.Base, State: bob.copy.State, Remove: true})
	bob.keep(plan, err, "")
	want("removed")

	// What isn't about this event's dates, or not from who invited, marks nothing.
	bob.copy = invited
	for name, o := range map[string]string{
		"a date it doesn't have": series("CANCEL", 0, "20261209T100000Z", "RECURRENCE-ID:20261212T093000Z"),
		"somebody else":          strings.ReplaceAll(cancelDay, "mailto:"+patAddr, "mailto:eve@partner.example"),
		"not to bob":             strings.ReplaceAll(cancelDay, "mailto:bob@acme.example", "mailto:dora@acme.example"),
	} {
		inv, err := bob.env.OpenMailInvitation(mail(o), bob.copy)
		if err == nil && (inv.Object != nil || inv.Proven) {
			t.Errorf("%s: %+v", name, inv)
		}
	}
	// Eve is proven, and names pat as the organizer.
	eve := bob.mailed(cancelDay, "CANCEL", "eve@partner.example", "sender")
	eve.Arrived = tNow.Add(12 * time.Hour)
	if inv := open(bob.signed(eve, "")); inv.Outcome != InvitationBeside || inv.Object != nil || inv.Proven {
		t.Errorf("in the organizer's name: %+v", inv)
	}
	for name, o := range map[string]string{
		"two dates":              series("CANCEL", 0, "20261209T100000Z", rid(day), rid(other)),
		"this and all following": series("CANCEL", 0, "20261209T100000Z", "RECURRENCE-ID;RANGE=THISANDFUTURE:"+day),
	} {
		if inv, err := bob.env.OpenMailInvitation(mail(o), bob.copy); !errors.Is(err, ErrRepeats) {
			t.Errorf("%s: %+v, %v", name, inv, err)
		}
	}
	// In another way of writing the date.
	file("in a zone", strings.Replace(cancelDay, rid(day), "RECURRENCE-ID;TZID=Europe/Berlin:20261212T100000", 1), day)
	want("in a zone", day)
}

// Once somebody signed for the event, what a mail had crossed out is no longer the holder's to take back.
func TestSignedMessageReplacesMarks(t *testing.T) {
	cal := calOf(t, []byte(strings.Replace(string(event(patAddr, "u", 0, "x", "bob@acme.example")), "DTSTART", "RRULE:FREQ=DAILY\r\nDTSTART", 1)))
	const day = "20261212T090000Z"
	marks, err := crossDate(cal, day, nil)
	if err != nil {
		t.Fatal(err)
	}
	st := skeleton.State{}
	st.Instance("").Unsigned = &skeleton.Message{Method: "REQUEST"}
	st.Instance(day).Unsigned = &skeleton.Message{Method: "CANCEL", Marked: marks}
	if _, dates := Crossed(cal, st); !slices.Equal(dates, []string{day}) {
		t.Fatalf("crossed out: %v", dates)
	}
	signed := st.Clone()
	signed.Instance("").Signed = &skeleton.Message{Method: "REQUEST"}
	if whole, dates := Crossed(cal, signed); whole || dates != nil {
		t.Fatalf("after a signed one: %v %v", whole, dates)
	}
	if took := takeDates(cal, st); len(took) != 1 || st.Instance(day).Unsigned != nil {
		t.Fatalf("%v", took)
	}
	if c, err := calendar.Date(cal, day); err != nil || cancelled(c) || len(events(cal)) != 1 {
		t.Fatal("the mark is still there")
	}
}

// Taking a mark back restores the status that was there, on the event and on a date that had its own entry.
func TestUndoRestoresTheStatus(t *testing.T) {
	const day = "20261212T090000Z"
	cal := calOf(t, []byte(strings.Replace(string(event(patAddr, "u", 0, "x", "bob@acme.example")), "DTSTART", "RRULE:FREQ=DAILY\r\nSTATUS:TENTATIVE\r\nDTSTART", 1)))
	c, err := calendar.AddOverride(cal, day)
	if err != nil {
		t.Fatal(err)
	}
	c.Props.SetText(ical.PropStatus, "CONFIRMED")
	marks := crossAll(cal, nil)
	if !itip.Ended(cal) || !cancelled(c) || len(marks) != 2 {
		t.Fatalf("%+v", marks)
	}
	uncross(cal, marks)
	for i, want := range []string{"TENTATIVE", "CONFIRMED"} {
		if got := events(cal)[i].Props.Get(ical.PropStatus); got == nil || got.Value != want {
			t.Errorf("entry %d: %+v, want %s", i, got, want)
		}
	}
}

// A colleague who invited by mail before signs for the event now: nothing of what mail called off stays.
func TestSignedChangeForgetsMailedCancellations(t *testing.T) {
	const day = "20261212T090000Z"
	alice, bob, _ := withPat(t)
	byAlice := func(method, stamp string, dates ...string) *Invitation {
		t.Helper()
		in := bob.mailed(strings.ReplaceAll(series(method, 0, stamp, dates...), patAddr, "alice@acme.example"), method, "alice@acme.example", "sender")
		in.Arrived = tNow
		inv, err := bob.env.OpenMailInvitation(bob.signed(in, ""), bob.copy)
		if err != nil || inv.Object == nil {
			t.Fatalf("%+v, %v", inv, err)
		}
		return inv
	}
	bob.answer(byAlice("REQUEST", "20261201T080000Z"), "ACCEPTED")
	bob.take(byAlice("CANCEL", "20261201T090000Z", "RECURRENCE-ID:"+day))
	if got := bob.crossed(); !slices.Equal(got, []string{day}) {
		t.Fatalf("crossed out: %v", got)
	}
	own := strings.Replace(string(event("alice@acme.example", "uid-pat", 0, "agenda")), "DTSTART:", "RRULE:FREQ=DAILY;COUNT=9\r\nDTSTART:", 1)
	inv := bob.open(alice.save([]byte(own), nil, "bob").Messages[0])
	if inv.Outcome != InvitationUpdate || inv.Signer == "" {
		t.Fatalf("%+v", inv)
	}
	bob.take(inv)
	if len(bob.status()) != 1 || bob.crossed() != nil || bob.copy.State.Instance(day).Unsigned != nil {
		t.Fatalf("still called off: %v %+v", bob.status(), bob.copy.State.Instance(day))
	}
}

// An answer to one date that moved is about that date's start, not the series'.
func TestProvenAnswerToOneDate(t *testing.T) {
	const day = "20261211T090000Z"
	alice, _, _ := withPat(t)
	berlin, _ := time.LoadLocation("Europe/Berlin")
	start := time.Date(2026, 12, 10, 10, 0, 0, 0, berlin)
	alice.approved(encoded(t, calendar.NewEvent("uid-lunch", calendar.EventInput{Title: marker, Start: start, End: start.Add(time.Hour),
		Zone: berlin, Repeat: calendar.Repeat{Freq: "daily"}}, tNow)), patAddr)
	alice.approved(alice.oneDate(day, 2), patAddr)
	cal := calOf(t, alice.copy.Base)
	seq := fmt.Sprint(alice.copy.State.Instance("").Guest("mailto:" + patAddr).Newest().Sequence)
	before := alice.copy
	for at, filed := range map[string]bool{"DTSTART:20261211T110000Z": true, "DTSTART:20261211T090000Z": false, "DTSTART:20261210T090000Z": false} {
		alice.copy = before
		in := alice.mailed(answerMail(uidOf(cal), "mailto:alice@acme.example", patAddr, "ACCEPTED", seq, "20261209T100000Z", "RECURRENCE-ID:"+day, at), "REPLY", patAddr, "sender")
		in.Arrived = tNow.Add(12 * time.Hour)
		if a := alice.mailReply(alice.signed(in, ""), false); a.Outcome != MailOffered || a.Date != day || a.Current != filed || (a.Object != nil) != filed {
			t.Errorf("%s: %+v", at, a)
		}
	}
}
