package clientitip

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// oneDate is d's event with date key moved by the hours given, as the page changes one date.
func (d *desk) oneDate(key string, hours int) []byte {
	d.t.Helper()
	cal := calOf(d.t, d.copy.Base)
	rid, err := calendar.RecurrenceValue(cal, key)
	if err != nil {
		d.t.Fatal(err)
	}
	c, err := calendar.Date(cal, rid)
	if err != nil {
		d.t.Fatal(err)
	}
	berlin, _ := time.LoadLocation("Europe/Berlin")
	at, err := c.Props.Get(ical.PropDateTimeStart).DateTime(berlin)
	if err != nil {
		d.t.Fatal(err)
	}
	at = at.Add(time.Duration(hours) * time.Hour)
	if err := calendar.EditOne(cal, key, calendar.EventInput{Title: marker, Description: "agenda", Start: at, End: at.Add(time.Hour), Zone: berlin}, tNow); err != nil {
		d.t.Fatal(err)
	}
	return encoded(d.t, cal)
}

func (d *desk) without(key string) []byte {
	d.t.Helper()
	cal := calOf(d.t, d.copy.Base)
	if err := calendar.DeleteOne(cal, key, tNow); err != nil {
		d.t.Fatal(err)
	}
	return encoded(d.t, cal)
}

func encoded(t *testing.T, cal *ical.Calendar) []byte {
	t.Helper()
	raw, err := encodeCal(cal)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// says answers date key, "" for the series, from d's stored copy.
func (d *desk) says(key, partstat string) Message {
	d.t.Helper()
	plan, err := d.env.PlanAnswer(AnswerEdit{Object: d.copy.Base, State: d.copy.State, Answer: partstat, Date: key})
	d.keep(plan, err, "")
	if len(plan.Messages) != 1 {
		d.t.Fatalf("an answer sent %d messages", len(plan.Messages))
	}
	m := plan.Messages[0]
	if evs := events(calOf(d.t, m.Skeleton)); len(evs) != 1 || ridOf(evs[0]) != m.RecurrenceID || (key == "") != (m.RecurrenceID == "") {
		d.t.Fatalf("an answer for %q is about more than that:\n%s", key, m.Skeleton)
	}
	return m
}

// on is id's answer in ics on the date whose key it is, "" for the series.
func on(t *testing.T, ics []byte, key, id string) string {
	t.Helper()
	cal, rid := calOf(t, ics), ""
	if key != "" {
		var err error
		if rid, err = calendar.RecurrenceValue(cal, key); err != nil {
			t.Fatal(err)
		}
	}
	return itip.AnswerOn(cal, rid, itip.Address("mailto:"+id+"@acme.example"))
}

// One date of a series is moved, answered, moved again and cancelled: everything else keeps its answers, and
// an exception a guest makes for an unchanged date stays between them and the organizer.
func TestSingleDates(t *testing.T) {
	for name, c := range map[string]struct {
		edits                    []string
		first, third, fourth, no string // dates of the series, and one it doesn't have
	}{
		"in UTC": {[]string{"SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=DAILY;COUNT=6"},
			"20261211T090000Z", "20261212T090000Z", "20261213T090000Z", "20261224T090000Z"},
		"across the clock change": {[]string{"DTSTART:20261210T090000Z=>DTSTART;TZID=Europe/Berlin:20270326T100000", "DTEND:20261210T100000Z=>DTEND;TZID=Europe/Berlin:20270326T110000\r\nRRULE:FREQ=DAILY"},
			"20270327T090000Z", "20270328T080000Z", "20270329T080000Z", "20270328T090000Z"},
	} {
		t.Run(name, func(t *testing.T) {
			o := newOffice(t, "alice", "bob", "carol")
			alice, bob, carol := o.desk["alice"], o.desk["bob"], o.desk["carol"]
			first := alice.save(lunch(c.edits...), nil, "bob", "carol")
			alice.reply(bob.answer(bob.open(msgTo(t, first, "bob")), "ACCEPTED"), "bob")
			alice.reply(carol.answer(carol.open(msgTo(t, first, "carol")), "ACCEPTED"), "carol")

			// Moved: that date asks again, the series doesn't.
			moved := alice.save(alice.oneDate(c.first, 2), nil, "bob", "carol")
			if g := alice.guest("bob"); g.Answer != "ACCEPTED" || g.AnswerIsOld || len(g.Dates) != 1 || g.Dates[0].Date != c.first || g.Dates[0].Answer != "" {
				t.Fatalf("after moving a date: %+v", g)
			}
			up := bob.open(msgTo(t, moved, "bob"))
			if up.Outcome != InvitationUpdate || on(t, up.Object, "", "bob") != "ACCEPTED" || on(t, up.Object, c.first, "bob") != "NEEDS-ACTION" {
				t.Fatalf("%s\n%s", up.Outcome, up.Object)
			}
			if g, w := datesOf(t, up.Object, "2026-12-10", 120), datesOf(t, alice.copy.Base, "2026-12-10", 120); !slices.Equal(g, w) {
				t.Fatalf("bob's dates %v, alice's %v", g, w)
			}
			bob.take(up)
			carol.take(carol.open(msgTo(t, moved, "carol")))
			no := bob.says(c.first, "DECLINED")
			if r := alice.reply(no, "bob"); !r.Counts || r.Date != c.first || r.Answer != "DECLINED" {
				t.Fatalf("an answer for one date: %+v", r)
			}
			if r := alice.reply(no, "bob"); !r.Old {
				t.Fatalf("the same answer again: %+v", r)
			}
			if g := alice.guest("bob"); g.Answer != "ACCEPTED" || len(g.Dates) != 1 || g.Dates[0].Answer != "DECLINED" {
				t.Fatalf("yes, except one: %+v", g)
			}
			if on(t, alice.copy.Base, "", "bob") != "ACCEPTED" || on(t, alice.copy.Base, c.first, "bob") != "DECLINED" || on(t, alice.copy.Base, c.first, "carol") != "NEEDS-ACTION" {
				t.Fatalf("alice's event:\n%s", alice.copy.Base)
			}

			// An unchanged date: only the state knows, and the other guests aren't told.
			if r := alice.reply(bob.says(c.third, "TENTATIVE"), "bob"); !r.Counts || r.Date != c.third {
				t.Fatalf("an unchanged date: %+v", r)
			}
			if n := len(events(calOf(t, alice.copy.Base))); n != 2 {
				t.Fatalf("the organizer's event got %d parts", n)
			}
			// Another title keeps all of it, at both.
			titled := alice.save(bytes.ReplaceAll(alice.copy.Base, []byte("Quarterly layoffs"), []byte("Quarterly plans")), nil, "bob", "carol")
			if bytes.Contains(msgTo(t, titled, "carol").Skeleton, []byte("TENTATIVE")) {
				t.Fatalf("carol is told of bob's own exception:\n%s", msgTo(t, titled, "carol").Skeleton)
			}
			bob.take(bob.open(msgTo(t, titled, "bob")))
			for key, want := range map[string]string{"": "ACCEPTED", c.first: "DECLINED", c.third: "TENTATIVE", c.fourth: "ACCEPTED"} {
				if got := on(t, bob.copy.Base, key, "bob"); got != want {
					t.Fatalf("bob's %q is %s, want %s", key, got, want)
				}
			}
			// So does another answer to the series.
			if r := alice.reply(bob.says("", "TENTATIVE"), "bob"); !r.Counts || r.Date != "" {
				t.Fatalf("the series again: %+v", r)
			}
			if on(t, bob.copy.Base, c.first, "bob") != "DECLINED" || on(t, alice.copy.Base, c.first, "bob") != "DECLINED" || on(t, alice.copy.Base, "", "bob") != "TENTATIVE" {
				t.Fatalf("the answer to the series replaced one to a date:\n%s", alice.copy.Base)
			}

			// Moved again while an answer is under way: that one is to the time before.
			late := bob.says(c.first, "ACCEPTED")
			again := alice.save(alice.oneDate(c.first, 1), nil, "bob", "carol")
			if r := alice.reply(late, "bob"); r.Counts || r.Old {
				t.Fatalf("an answer to the time before: %+v", r)
			}
			if d := alice.guest("bob").Dates; len(d) != 2 || d[0].Answer != "" || d[0].Earlier != "ACCEPTED" || d[1].Answer != "TENTATIVE" {
				t.Fatalf("after moving it again: %+v", d)
			}
			bob.take(bob.open(msgTo(t, again, "bob")))
			if on(t, bob.copy.Base, c.first, "bob") != "NEEDS-ACTION" || on(t, bob.copy.Base, c.third, "bob") != "TENTATIVE" {
				t.Fatalf("bob's copy:\n%s", bob.copy.Base)
			}
			// Asked again, the date takes the answer to the series.
			alice.reply(bob.says("", "ACCEPTED"), "bob")
			if on(t, bob.copy.Base, c.first, "bob") != "ACCEPTED" || on(t, alice.copy.Base, c.first, "bob") != "ACCEPTED" {
				t.Fatalf("alice's event:\n%s", alice.copy.Base)
			}

			// Cancelled: gone, asks nobody, and nothing brings it back.
			tooLate := bob.says(c.first, "DECLINED")
			off := alice.save(alice.without(c.first), nil, "bob", "carol")
			bob.take(bob.open(msgTo(t, off, "bob")))
			for _, m := range []Message{msgTo(t, moved, "bob"), msgTo(t, again, "bob"), msgTo(t, first, "bob")} {
				if inv := bob.open(m); inv.Outcome != InvitationOld {
					t.Fatalf("an older message: %s", inv.Outcome)
				}
			}
			if g, w := datesOf(t, bob.copy.Base, "2026-12-10", 120), datesOf(t, alice.copy.Base, "2026-12-10", 120); !slices.Equal(g, w) {
				t.Fatalf("bob's dates %v, alice's %v", g, w)
			}
			if g := alice.guest("bob"); g.Answer != "ACCEPTED" || g.AnswerIsOld || len(g.Dates) != 1 || g.Dates[0].Date != c.third {
				t.Fatalf("after cancelling a date: %+v", g)
			}
			if slices.Contains(alice.copy.State.Dates(), c.first) {
				t.Fatalf("the state keeps a date that is gone: %v", alice.copy.State)
			}
			before := alice.copy.Base
			if r := alice.reply(tooLate, "bob"); r.Counts || !r.Old || !bytes.Equal(before, alice.copy.Base) {
				t.Fatalf("an answer for a cancelled date: %+v", r)
			}
			for _, key := range []string{c.first, c.no} {
				if _, err := bob.env.PlanAnswer(AnswerEdit{Object: bob.copy.Base, State: bob.copy.State, Answer: "ACCEPTED", Date: key}); !errors.Is(err, ErrNoDate) {
					t.Fatalf("an answer for %s: %v", key, err)
				}
			}

			// The whole series at another time asks for everything again, the dates answered alone too.
			all := alice.save(bytes.Replace(alice.copy.Base, []byte("RRULE:FREQ=DAILY"), []byte("RRULE:FREQ=WEEKLY"), 1), nil, "bob", "carol")
			if g := alice.guest("bob"); !g.AnswerIsOld {
				t.Fatalf("after changing the series: %+v", g)
			}
			bob.take(bob.open(msgTo(t, all, "bob")))
			for _, rid := range itip.Dates(calOf(t, bob.copy.Base)) {
				if ps := itip.AnswerOn(calOf(t, bob.copy.Base), rid, "mailto:bob@acme.example"); ps != "NEEDS-ACTION" {
					t.Fatalf("bob still says %s on %q:\n%s", ps, rid, bob.copy.Base)
				}
			}
			carol.take(carol.open(msgTo(t, all, "carol")))
		})
	}
}

// A guest who joins later, is removed and comes back answers anew, on single dates too.
// A date moved onto the day and time of another one stays a date of its own, and changing the other one too
// leaves its answers alone.
func TestSingleDatesMeet(t *testing.T) {
	const first, second = "20261211T090000Z", "20261212T090000Z"
	o := newOffice(t, "alice", "bob")
	alice, bob := o.desk["alice"], o.desk["bob"]
	sent := alice.save(lunch("SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=DAILY;COUNT=6"), nil, "bob")
	alice.reply(bob.answer(bob.open(msgTo(t, sent, "bob")), "ACCEPTED"), "bob")

	bob.take(bob.open(msgTo(t, alice.save(alice.oneDate(first, 24), nil, "bob"), "bob")))
	alice.reply(bob.says(first, "DECLINED"), "bob")
	if a, b := on(t, alice.copy.Base, first, "bob"), on(t, alice.copy.Base, second, "bob"); a != "DECLINED" || b != "ACCEPTED" {
		t.Fatalf("on the same day: %s and %s\n%s", a, b, alice.copy.Base)
	}

	up := bob.open(msgTo(t, alice.save(alice.oneDate(second, 3), nil, "bob"), "bob"))
	bob.take(up)
	if a, b := on(t, up.Object, first, "bob"), on(t, up.Object, second, "bob"); a != "DECLINED" || b != "NEEDS-ACTION" {
		t.Fatalf("after the second change: %s and %s\n%s", a, b, up.Object)
	}
	alice.reply(bob.says(second, "TENTATIVE"), "bob")
	if g := alice.guest("bob"); g.Answer != "ACCEPTED" || len(g.Dates) != 2 || g.Dates[0].Answer != "DECLINED" || g.Dates[1].Answer != "TENTATIVE" {
		t.Fatalf("alice sees %+v", g)
	}
}

func TestSingleDatesOfARemovedGuest(t *testing.T) {
	o := newOffice(t, "alice", "bob", "carol")
	alice, bob := o.desk["alice"], o.desk["bob"]
	const day = "20261211T090000Z"
	alice.save(lunch("SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=DAILY"), nil, "carol")
	alice.save(alice.oneDate(day, 1), nil, "carol")
	bob.answer(bob.open(msgTo(t, alice.save(alice.copy.Base, nil, "bob", "carol"), "bob")), "ACCEPTED")
	if on(t, bob.copy.Base, day, "bob") != "ACCEPTED" {
		t.Fatalf("one answer for all dates, the moved one too:\n%s", bob.copy.Base)
	}
	if r := alice.reply(bob.says(day, "DECLINED"), "bob"); !r.Counts {
		t.Fatalf("%+v", r)
	}
	bob.take(bob.open(msgTo(t, alice.save(alice.copy.Base, nil, "carol"), "bob")))
	alice.save(alice.copy.Base, nil, "bob", "carol")
	if g := alice.guest("bob"); g.Answer != "" || slices.ContainsFunc(g.Dates, func(d DateAnswer) bool { return d.Answer != "" }) {
		t.Fatalf("invited again: %+v", g)
	}
}

// Every message carries the whole series with one guest list: anything else isn't one of ours.
func TestSingleDatesHaveOneGuestList(t *testing.T) {
	o := newOffice(t, "alice", "bob")
	alice, bob := o.desk["alice"], o.desk["bob"]
	alice.save(lunch("SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=DAILY"), nil, "bob")
	alice.save(alice.oneDate("20261211T090000Z", 1), nil, "bob")
	cal := calOf(t, alice.copy.Base)
	cal.Props.SetText(ical.PropMethod, itip.MethodRequest)
	send := func(cal *ical.Calendar) (*Invitation, error) {
		sk, base, err := skeleton.SplitV2(encoded(t, cal), skeleton.Signed("alice"))
		if err != nil {
			t.Fatal(err)
		}
		content, err := skeleton.EncodeBase(base, 0)
		if err != nil {
			t.Fatal(err)
		}
		m, err := alice.env.envelope(alice.env.Classify("mailto:bob@acme.example"), "REQUEST", "uid-lunch", "", skeleton.Pair{Sequence: uint64(itip.Sequence(cal)), DTStamp: tNow}, sk, content, "")
		if err != nil {
			t.Fatal(err)
		}
		return bob.env.OpenInvitation(inbound(*m), Copy{})
	}
	if inv, err := send(cal); err != nil || inv.Outcome != InvitationNew {
		t.Fatalf("%+v, %v", inv, err)
	}
	more := ical.NewProp(ical.PropAttendee)
	more.Value = "mailto:zoe@acme.example"
	events(cal)[1].Props.Add(more)
	if inv, err := send(cal); !errors.Is(err, ErrEnvelope) {
		t.Fatalf("another list on one date: %+v, %v", inv, err)
	}
}

// Nor is an invitation from outside added whose single date has other guests than the series.
func TestSingleDatesByMailHaveOneGuestList(t *testing.T) {
	_, bob, _ := withPat(t)
	open := func(guests ...string) (*Invitation, error) {
		o := string(event(patAddr, "uid-pat", 0, "agenda", "bob@acme.example"))
		date := string(event(patAddr, "uid-pat", 0, "agenda", guests...))
		date = date[strings.Index(date, "BEGIN:VEVENT"):strings.Index(date, "END:VCALENDAR")]
		date = strings.Replace(date, "DTSTART:20261210T090000Z", "RECURRENCE-ID:20261211T090000Z\r\nDTSTART:20261211T080000Z", 1)
		date = strings.Replace(date, "DTEND:20261210T", "DTEND:20261211T", 1)
		o = strings.Replace(o, "DTSTART:", "RRULE:FREQ=DAILY\r\nDTSTART:", 1)
		o = strings.NewReplacer("VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:REQUEST\r\n", "END:VCALENDAR", date+"END:VCALENDAR").Replace(o)
		return bob.env.OpenMailInvitation(bob.mailed(o, "REQUEST", patAddr, "sender"), Copy{})
	}
	if inv, err := open("bob@acme.example"); err != nil || inv.Outcome != InvitationNew {
		t.Fatalf("%+v, %v", inv, err)
	}
	if inv, err := open("bob@acme.example", "carol@acme.example"); !errors.Is(err, ErrRepeats) {
		t.Fatalf("another list on one date: %+v, %v", inv, err)
	}
}

// A guest outside answers one date in their own program's way of writing it.
func TestSingleDatesByMail(t *testing.T) {
	alice, _, _ := withPat(t)
	const day = "20261211T090000Z"
	berlin, _ := time.LoadLocation("Europe/Berlin")
	start := time.Date(2026, 12, 10, 10, 0, 0, 0, berlin)
	alice.approved(encoded(t, calendar.NewEvent("uid-lunch", calendar.EventInput{Title: marker, Description: "agenda", Start: start, End: start.Add(time.Hour),
		Zone: berlin, Repeat: calendar.Repeat{Freq: "daily"}}, tNow)), patAddr)
	answer := func(partstat, stamp, rid string) *MailAnswer {
		cal := calOf(t, alice.copy.Base)
		in := alice.mailed(answerMail(uidOf(cal), "mailto:alice@acme.example", patAddr, partstat, "0", stamp, rid), "REPLY", patAddr, "sender")
		in.Arrived = tNow.Add(12 * time.Hour)
		before := alice.outside(patAddr)
		if a := alice.mailReply(in, false); a.Object != nil || a.State != nil || !reflect.DeepEqual(alice.outside(patAddr), before) {
			t.Fatalf("filed by itself: %+v", a)
		}
		return alice.mailReply(in, true)
	}
	if a := answer("ACCEPTED", "20261209T100000Z", "COMMENT:x"); a.Outcome != MailOffered || !a.Current || a.Date != "" {
		t.Fatalf("the series: %+v", a)
	}
	if a := answer("DECLINED", "20261209T101000Z", "RECURRENCE-ID:"+day); a.Outcome != MailOffered || !a.Current || a.Date != day {
		t.Fatalf("one date, in UTC: %+v", a)
	}
	if a := answer("DECLINED", "20261209T101000Z", "RECURRENCE-ID:"+day); a.Outcome != MailOld {
		t.Fatalf("the same mail again: %+v", a)
	}
	if a := answer("DECLINED", "20261209T101000Z", "RECURRENCE-ID:20261211T100000Z"); a.Outcome != MailOneDate || a.Object != nil {
		t.Fatalf("a date the series doesn't have: %+v", a)
	}
	for partstat, want := range map[string]string{"TENTATIVE": MailHistory, "DECLINED": MailOld} {
		if a := answer(partstat, "20261209T100500Z", "RECURRENCE-ID:"+day); a.Outcome != want || a.Object != nil {
			t.Fatalf("an older mail with %s: %+v", partstat, a)
		}
	}
	want := []DateAnswer{{Date: day, Answer: "DECLINED", AnswerBy: skeleton.AnswerOrganizer}}
	if g := alice.outside(patAddr); g.Answer != "ACCEPTED" || !reflect.DeepEqual(g.Dates, want) {
		t.Fatalf("the guest: %+v", g)
	}
	// The date moves: what was said to it no longer counts, what was said to the series does. The mail says so.
	// What was approved covers the changed date too, and holds while the time goes on.
	other := alice.oneDate(day, 3)
	alice.env.Approved = alice.plan(alice.oneDate(day, 2), patAddr).Mail
	alice.env.Now = func() time.Time { return tNow.Add(time.Minute) }
	if again := alice.plan(alice.oneDate(day, 2), patAddr); len(again.Messages) != 1 {
		t.Fatalf("the mail that was shown: %+v", again)
	}
	if again := alice.plan(other, patAddr); len(again.Messages) != 0 || len(again.Mail) != 1 {
		t.Fatalf("another time went out unseen: %+v", again)
	}
	if _, shown := alice.approved(alice.oneDate(day, 2), patAddr); !strings.Contains(shown.Text, "Different dates") {
		t.Fatalf("the mail doesn't name the date:\n%s", shown.Text)
	}
	if g := alice.outside(patAddr); g.Answer != "ACCEPTED" || len(g.Dates) != 1 || g.Dates[0].Answer != "" {
		t.Fatalf("after moving it: %+v", g)
	}
	// An answer to the series as it was says nothing about the moved date, also once it is accepted.
	if a := answer("TENTATIVE", "20261209T110000Z", "COMMENT:x"); a.Outcome != MailOffered || !a.Current {
		t.Fatalf("the series again: %+v", a)
	}
	if g := alice.outside(patAddr); g.Answer != "TENTATIVE" || len(g.Dates) != 1 || g.Dates[0].Answer != "" {
		t.Fatalf("after the series again: %+v", g)
	}
	if a := answer("ACCEPTED", "20261209T120000Z", "RECURRENCE-ID:"+day); a.Outcome != MailOffered || a.Current || a.Date != day {
		t.Fatalf("an answer to the time before: %+v", a)
	}
	if g := alice.outside(patAddr); g.Answer != "TENTATIVE" || len(g.Dates) != 1 || g.Dates[0].Answer != "ACCEPTED" || g.Dates[0].AnswerIsOld {
		t.Fatalf("which the organizer takes all the same: %+v", g)
	}

	// What they once signed for one date holds against mail, about any date.
	rid, err := calendar.RecurrenceValue(calOf(t, alice.copy.Base), day)
	if err != nil {
		t.Fatal(err)
	}
	alice.copy.State.Instance(rid).Guest("mailto:" + patAddr).Answer.By = ""
	for _, about := range []string{"COMMENT:x", "RECURRENCE-ID:" + day, "RECURRENCE-ID:20261212T090000Z"} {
		if a := answer("DECLINED", "20261209T123000Z", about); a.Outcome != MailHistory || a.Object != nil {
			t.Fatalf("%s after a signed answer: %+v", about, a)
		}
	}
}
