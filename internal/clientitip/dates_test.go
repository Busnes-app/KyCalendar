package clientitip

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/calpart"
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

// The series ends later or meets elsewhere, one of its dates was changed on its own and stays as it is: an answer
// already filed for that date stays, and one still under way counts, so both have the same. That holds for a date at
// another time and for one that only got a text of its own.
func TestSeriesChangesAroundADate(t *testing.T) {
	const day, plain = "20261211T090000Z", "20261212T090000Z"
	start := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	was := calendar.EventInput{Title: marker, Description: "agenda", Start: start, End: start.Add(time.Hour), Zone: time.UTC, Repeat: calendar.Repeat{Freq: "daily"}}
	longer, elsewhere := was, was
	longer.End = start.Add(90 * time.Minute)
	elsewhere.Location = "Room 2"
	for i := range 8 {
		name, in, underWay, hours := "another end", longer, i&2 != 0, 0
		if i&1 != 0 {
			name, in = "another place", elsewhere
		}
		if i&4 != 0 {
			hours = 2
		}
		t.Run(fmt.Sprintf("%s, answer under way %v, date %d hours later", name, underWay, hours), func(t *testing.T) {
			o := newOffice(t, "alice", "bob")
			alice, bob := o.desk["alice"], o.desk["bob"]
			both := func(series, date string) {
				t.Helper()
				for _, d := range []*desk{alice, bob} {
					if s, one := on(t, d.copy.Base, "", "bob"), on(t, d.copy.Base, day, "bob"); s != series || one != date {
						t.Fatalf("%s has %s and %s for the date, want %s and %s", d.p.id, s, one, series, date)
					}
				}
			}
			alice.reply(bob.answer(bob.open(msgTo(t, alice.save(encoded(t, calendar.NewEvent("uid-lunch", was, tNow)), nil, "bob"), "bob")), "ACCEPTED"), "bob")
			bob.take(bob.open(msgTo(t, alice.save(alice.oneDate(day, hours), nil, "bob"), "bob")))
			no := bob.says(day, "DECLINED")
			if !underWay {
				alice.reply(no, "bob")
			}
			alice.reply(bob.says(plain, "TENTATIVE"), "bob") // a date like the rest goes with the series
			cal := calOf(t, alice.copy.Base)
			if err := calendar.EditAll(cal, in, tNow); err != nil {
				t.Fatal(err)
			}
			changed := alice.save(encoded(t, cal), nil, "bob")
			if underWay {
				if r := alice.reply(no, "bob"); !r.Counts {
					t.Fatalf("an answer to a date that is what it was: %+v", r)
				}
			}
			bob.take(bob.open(msgTo(t, changed, "bob")))
			if a, b := on(t, alice.copy.Base, plain, "bob"), on(t, bob.copy.Base, plain, "bob"); a != "NEEDS-ACTION" || b != a {
				t.Fatalf("a date like the rest: alice has %s, bob %s", a, b)
			}
			both("NEEDS-ACTION", "DECLINED")
			alice.reply(bob.says("", "ACCEPTED"), "bob")
			both("ACCEPTED", "DECLINED")
			if d := alice.guest("bob").Dates; len(d) != 2 || d[0].Answer != "DECLINED" || d[1].Answer != "ACCEPTED" {
				t.Fatalf("alice sees %+v", d)
			}

			// The date itself at another time asks again.
			bob.take(bob.open(msgTo(t, alice.save(alice.oneDate(day, 1), nil, "bob"), "bob")))
			both("ACCEPTED", "NEEDS-ACTION")
		})
	}
}

// When the series changes, a date changed on its own keeps the version it changed at. One that had none takes that of
// the series before the change, which is 0 only in a state from an older client.
func TestSeriesChangesAfterItsDates(t *testing.T) {
	const day, other = "20261211T090000Z", "20261212T090000Z"
	alice := newOffice(t, "alice", "bob").desk["alice"]
	alice.save(lunch("SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=DAILY"), nil, "bob")
	alice.save(alice.oneDate(day, 2), nil, "bob")
	alice.save(alice.oneDate(other, 0), nil, "bob")
	old, next := calOf(t, alice.copy.Base), calOf(t, alice.copy.Base)
	for _, ev := range events(next) {
		if ridOf(ev) == "" {
			ev.Props.SetText(ical.PropLocation, "Room 2")
		}
	}
	for before, want := range map[uint64]uint64{0: 1, 1: 1, 4: 4} {
		st := alice.copy.State.Clone()
		st.Instance("").Moved = before
		askAgain(&st, old, next, 9, "mailto:alice@acme.example")
		got := map[string]uint64{}
		for _, in := range st {
			got[in.RecurrenceID] = in.Moved
		}
		if !reflect.DeepEqual(got, map[string]uint64{"": 9, day: 2, other: want}) {
			t.Fatalf("the series moved at %d before: %v", before, got)
		}
	}
}

// A guest is removed and invited again while answers are under way: none of them counts, neither for the series
// nor for a date, changed on its own or not, also once the series changed around that date.
func TestDatesOfAGuestInvitedAgain(t *testing.T) {
	const day, plain = "20261211T090000Z", "20261212T090000Z"
	for _, seriesToo := range []bool{false, true} {
		t.Run(fmt.Sprintf("series changed %v", seriesToo), func(t *testing.T) {
			o := newOffice(t, "alice", "bob", "carol")
			alice, bob := o.desk["alice"], o.desk["bob"]
			bob.take(bob.open(msgTo(t, alice.save(lunch("SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=DAILY"), nil, "bob", "carol"), "bob")))
			bob.take(bob.open(msgTo(t, alice.save(alice.oneDate(day, 2), nil, "bob", "carol"), "bob")))
			late := map[string]Message{day: bob.says(day, "ACCEPTED"), plain: bob.says(plain, "ACCEPTED"), "": bob.says("", "ACCEPTED")}
			alice.save(alice.copy.Base, nil, "carol")
			back := alice.save(alice.copy.Base, nil, "bob", "carol")
			if seriesToo {
				cal := calOf(t, alice.copy.Base)
				for _, ev := range events(cal) {
					if ridOf(ev) == "" {
						ev.Props.SetText(ical.PropLocation, "Room 2")
					}
				}
				back = alice.save(encoded(t, cal), nil, "bob", "carol")
			}
			for key, m := range late {
				if r := alice.reply(m, "bob"); r.Counts {
					t.Fatalf("%q from before the removal: %+v", key, r)
				}
				if got := on(t, alice.copy.Base, key, "bob"); got != "NEEDS-ACTION" {
					t.Fatalf("alice has %s for %q", got, key)
				}
			}
			bob.take(bob.open(msgTo(t, back, "bob")))
			for _, key := range []string{day, plain, ""} {
				if r := alice.reply(bob.says(key, "TENTATIVE"), "bob"); !r.Counts {
					t.Fatalf("%q after the new invitation: %+v", key, r)
				}
			}
		})
	}
}

// The same by mail, where every answer names its version.
func TestDatesOfAMailedGuestInvitedAgain(t *testing.T) {
	const day, plain = "20261211T090000Z", "20261212T090000Z"
	for _, seriesToo := range []bool{false, true} {
		t.Run(fmt.Sprintf("series changed %v", seriesToo), func(t *testing.T) {
			alice, _, _ := withPat(t)
			alice.approved(lunch("SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=DAILY"), patAddr)
			alice.approved(alice.oneDate(day, 2), patAddr)
			seq := func() string { return strconv.Itoa(itip.Sequence(calOf(t, alice.copy.Base))) }
			answer := func(seq, key string) *MailAnswer {
				about := "COMMENT:x"
				if key != "" {
					about = "RECURRENCE-ID:" + key
				}
				in := alice.mailed(answerMail(uidOf(calOf(t, alice.copy.Base)), "mailto:alice@acme.example", patAddr, "ACCEPTED", seq, "20261209T100000Z", about), "REPLY", patAddr, "sender")
				return alice.mailReply(in, false)
			}
			before := seq()
			for _, key := range []string{day, plain, ""} {
				if a := answer(before, key); a.Outcome != MailOffered || !a.Current {
					t.Fatalf("%q before the removal: %+v", key, a)
				}
			}
			alice.approved(alice.copy.Base)
			alice.approved(alice.copy.Base, patAddr)
			if seriesToo {
				cal := calOf(t, alice.copy.Base)
				for _, ev := range events(cal) {
					if ridOf(ev) == "" {
						ev.Props.SetText(ical.PropLocation, "Room 2")
					}
				}
				alice.approved(encoded(t, cal), patAddr)
			}
			for _, key := range []string{day, plain, ""} {
				if a := answer(before, key); a.Current {
					t.Fatalf("%q from before the removal: %+v", key, a)
				}
				if a := answer(seq(), key); a.Outcome != MailOffered || !a.Current {
					t.Fatalf("%q after the new invitation: %+v", key, a)
				}
			}
		})
	}
}

// By mail it is the same: a proven answer to a date that was changed on its own counts by itself, also when the
// series changed after it was written. Any other date goes with the series, and an answer from before the guest was
// invited again counts for none.
func TestAMailedAnswerToAChangedDate(t *testing.T) {
	const day, plain = "20261211T090000Z", "20261212T090000Z"
	alice, _, _ := withPat(t)
	alice.approved(lunch("SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=DAILY"), patAddr)
	first := itip.Sequence(calOf(t, alice.copy.Base))
	alice.approved(alice.oneDate(day, 2), patAddr)
	seq := itip.Sequence(calOf(t, alice.copy.Base))
	series := func(place string) []byte {
		cal := calOf(t, alice.copy.Base)
		for _, ev := range events(cal) {
			if ridOf(ev) == "" {
				ev.Props.SetText(ical.PropLocation, place)
			}
		}
		return encoded(t, cal)
	}
	alice.approved(series("Room 2"), patAddr)
	changed := alice.copy
	if g := changed.State.Instance("").Guest("mailto:" + patAddr); g.Newest().Since <= uint64(seq) || changed.State.Instance(day).Moved != uint64(seq) {
		t.Fatalf("not the case: %+v", g)
	}
	answer := func(seq int, key, proof string, more ...string) (*MailAnswer, string) {
		t.Helper()
		in := alice.mailed(answerMail(uidOf(calOf(t, alice.copy.Base)), "mailto:alice@acme.example", patAddr, "TENTATIVE", strconv.Itoa(seq), "20261209T083000Z", append(more, "RECURRENCE-ID:"+key)...), "REPLY", patAddr, proof)
		in.Arrived = tNow.Add(time.Hour)
		a := alice.mailReply(alice.signed(in, ""), false)
		said := ""
		if d, _, _ := alice.copy.State.AnswerOn(key, "mailto:"+patAddr); d != nil {
			said = d.PartStat
		}
		return a, said
	}
	for name, c := range map[string]struct {
		seq        int
		key, proof string
		more       []string
		counts     bool
	}{
		"the date":                      {seq, day, "sender", nil, true},
		"before the date was changed":   {first, day, "sender", nil, false},
		"a version nobody sent":         {seq + 9, day, "sender", nil, false},
		"another start":                 {seq, day, "sender", []string{"DTSTART:20261211T090000Z"}, false},
		"not proven":                    {seq, day, "provider", nil, false},
		"names no version":              {0, day, "sender", nil, false},
		"a date without its own change": {seq, plain, "sender", nil, false},
	} {
		alice.copy = Copy{Base: changed.Base, State: changed.State.Clone()}
		a, said := answer(c.seq, c.key, c.proof, c.more...)
		if counted := a.State != nil; counted != c.counts || c.counts && said != "TENTATIVE" {
			t.Errorf("%s: %+v, says %q", name, a, said)
		}
	}
	// Where it isn't known since when the guest is invited, the stricter rule stays.
	alice.copy = Copy{Base: changed.Base, State: changed.State.Clone()}
	alice.copy.State.Instance("").Guest("mailto:" + patAddr).Invited = 0
	if a, _ := answer(seq, day, "sender"); a.State != nil || a.Current {
		t.Errorf("invited nobody knows when: %+v", a)
	}
	// Invited again, the older version among those sent or not.
	for _, kept := range []bool{false, true} {
		alice.copy = Copy{Base: changed.Base, State: changed.State.Clone()}
		alice.approved(alice.copy.Base)
		alice.approved(alice.copy.Base, patAddr)
		if g := alice.copy.State.Instance("").Guest("mailto:" + patAddr); kept {
			g.Versions = append([]skeleton.GuestVersion{{Sequence: uint64(seq), Since: uint64(first)}}, g.Versions...)
		}
		if a, _ := answer(seq, day, "sender"); a.State != nil || a.Current {
			t.Errorf("from before the new invitation: %+v", a)
		}
		if a, said := answer(itip.Sequence(calOf(t, alice.copy.Base)), day, "sender"); a.State == nil || said != "TENTATIVE" {
			t.Errorf("after the new invitation: %+v, says %q", a, said)
		}
	}
}

// Every message says all there is to say about the series: an older one that arrives late changes nothing, and
// one that never arrived is made good by the next, also for a date that was cancelled.
func TestSingleDatesOutOfOrder(t *testing.T) {
	const first, second = "20261211T090000Z", "20261212T090000Z"
	o := newOffice(t, "alice", "bob")
	alice, bob := o.desk["alice"], o.desk["bob"]
	late := func(what string, ms ...Message) {
		t.Helper()
		for _, m := range ms {
			if inv := bob.open(m); inv.Outcome != InvitationOld {
				t.Fatalf("after %s an older message is %s:\n%s", what, inv.Outcome, inv.Object)
			}
		}
		if g, w := datesOf(t, bob.copy.Base, "2026-12-10", 6), datesOf(t, alice.copy.Base, "2026-12-10", 6); !slices.Equal(g, w) {
			t.Fatalf("after %s bob has %v, alice %v", what, g, w)
		}
	}
	bob.take(bob.open(msgTo(t, alice.save(lunch("SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=DAILY;COUNT=6"), nil, "bob"), "bob")))
	moved := msgTo(t, alice.save(alice.oneDate(first, 2), nil, "bob"), "bob")
	again := msgTo(t, alice.save(alice.oneDate(first, 1), nil, "bob"), "bob")
	bob.take(bob.open(again))
	late("a newer time for the date", moved)
	bob.take(bob.open(msgTo(t, alice.save(edited(alice.copy.Base, "DTEND:20261210T100000Z=>DTEND:20261210T103000Z"), nil, "bob"), "bob")))
	late("a change of the series", moved, again)

	off := alice.save(alice.without(second), nil, "bob")
	alice.copy.State = Settle(alice.copy.State, nil, []string{msgTo(t, off, "bob").MessageID})
	if g := alice.guest("bob"); g.Behind != BehindText {
		t.Fatalf("the cancellation failed: %+v", g)
	}
	re, err := alice.env.Remind(alice.copy.Base, alice.copy.State, mails([]string{"bob"}))
	bob.take(bob.open(msgTo(t, alice.keep(re, err, ""), "bob")))
	late("a reminder", moved, again)
	if n := len(datesOf(t, bob.copy.Base, "2026-12-10", 6)); n != 5 {
		t.Fatalf("bob has %d dates", n)
	}
	if g := alice.guest("bob"); g.Behind != "" {
		t.Fatalf("bob was told: %+v", g)
	}
}

// The mail names only some of many dates: the one it is about is always one of them, for the organizer before it
// goes out and in what KyPost writes, and so is it in a reminder. The series goes along whole.
func TestMailNamesTheDateItIsAbout(t *testing.T) {
	alice, _, read := withPat(t)
	at := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	alice.approved(encoded(t, calendar.NewEvent("uid-lunch", calendar.EventInput{Title: marker, Start: at, End: at.Add(time.Hour), Zone: time.UTC,
		Repeat: calendar.Repeat{Freq: "daily"}}, tNow)), patAddr)
	names := func(plan *GuestPlan, shown MailPreview, line string, dates int) {
		t.Helper()
		ics, _ := read(only(t, &Plan{Messages: plan.Messages}, patAddr))
		out, code := calpart.CheckOutgoing(t.Context(), []byte(ics), "REQUEST", "alice@acme.example", patAddr)
		if code != calpart.None {
			t.Fatalf("KyPost refuses it: %s", code)
		}
		if _, text := out.Text(true); text != shown.Text || !strings.Contains(text, line) {
			t.Fatalf("no %q in the mail:\n%s\nshown:\n%s", line, text, shown.Text)
		}
		if !strings.Contains(ics, "RRULE:FREQ=DAILY") || strings.Count(ics, "EXDATE")+strings.Count(ics, "RECURRENCE-ID") != dates {
			t.Fatalf("not the whole series:\n%s", ics)
		}
		// As the calendar stores and reads it.
		sk, base, err := skeleton.SplitV2(alice.copy.Base, skeleton.Holder)
		if err != nil {
			t.Fatal(err)
		}
		content, err := skeleton.EncodeBase(base, 0)
		if err != nil {
			t.Fatal(err)
		}
		m, err := skeleton.MergeV2(sk, []skeleton.LayerV2{{Layer: skeleton.Layer{Base: true, Seq: 1, Plaintext: content}, Source: skeleton.Holder}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		alice.copy.Base = m.ICal
	}
	day := func(n int) string { return at.AddDate(0, 0, n).Format("20060102T150405Z") }
	for n := 1; n <= 11; n++ {
		plan, shown := alice.approved(alice.without(day(n)), patAddr)
		names(plan, shown, "\n  Not on "+at.AddDate(0, 0, n).Format("Monday 2 January 2006"), n)
	}
	for n := 12; n <= 23; n++ {
		plan, shown := alice.approved(alice.oneDate(day(n), 2), patAddr)
		names(plan, shown, at.AddDate(0, 0, n).Format("Monday 2 January 2006")+", 09:00 (UTC) is now ", n)
	}
	// One that was changed before is changed again, in its old place among the others.
	alice.env.Now = func() time.Time { return tNow.Add(time.Hour) }
	cal := calOf(t, alice.copy.Base)
	to := at.AddDate(0, 0, 12).Add(5 * time.Hour)
	if err := calendar.EditOne(cal, day(12), calendar.EventInput{Title: marker, Start: to, End: to.Add(time.Hour), Zone: time.UTC}, tNow.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	const line = "Tuesday 22 December 2026, 09:00 (UTC) is now Tuesday 22 December 2026, 14:00 to 15:00"
	plan, shown := alice.approved(encoded(t, cal), patAddr)
	names(plan, shown, line, 23)

	alice.copy.State = Settle(alice.copy.State, nil, []string{plan.Messages[0].MessageID})
	alice.env.Approved = nil
	asked, err := alice.env.Remind(alice.copy.Base, alice.copy.State, []string{patAddr})
	if err != nil || len(asked.Mail) != 1 || len(asked.Messages) != 0 {
		t.Fatalf("a reminder: %+v, %v", asked, err)
	}
	alice.env.Approved = asked.Mail
	re, err := alice.env.Remind(alice.copy.Base, alice.copy.State, []string{patAddr})
	names(alice.keep(re, err, ""), asked.Mail[0], line, 23)
}

// A guest who joins later, is removed and comes back answers anew, on single dates too.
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

// answeredSeries is alice's daily series with day at another time, which bob answered yes as a whole.
func answeredSeries(t *testing.T, day string) (alice, bob *desk, change func(title, place string) Message) {
	t.Helper()
	start := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	in := calendar.EventInput{Title: marker, Description: "agenda", Start: start, End: start.Add(time.Hour), Zone: time.UTC, Repeat: calendar.Repeat{Freq: "daily"}}
	o := newOffice(t, "alice", "bob")
	alice, bob = o.desk["alice"], o.desk["bob"]
	bob.take(bob.open(msgTo(t, alice.save(encoded(t, calendar.NewEvent("uid-lunch", in, tNow)), nil, "bob"), "bob")))
	bob.take(bob.open(msgTo(t, alice.save(alice.oneDate(day, 2), nil, "bob"), "bob")))
	alice.reply(bob.says("", "ACCEPTED"), "bob")
	return alice, bob, func(title, place string) Message {
		t.Helper()
		cal := calOf(t, alice.copy.Base)
		in.Title, in.Location = title, place
		if err := calendar.EditAll(cal, in, tNow); err != nil {
			t.Fatal(err)
		}
		return msgTo(t, alice.save(encoded(t, cal), nil, "bob"), "bob")
	}
}

// planned is what d's answer for date key would make of copy at, told or not. It files nothing.
func (d *desk) planned(at Copy, key, partstat string, quiet bool) *GuestPlan {
	d.t.Helper()
	plan, err := d.env.PlanAnswer(AnswerEdit{Object: at.Base, State: at.State, Answer: partstat, Date: key, Quiet: quiet})
	if err != nil || quiet == (len(plan.Messages) > 0) {
		d.t.Fatalf("%+v, %v", plan, err)
	}
	return plan
}

func notes(st skeleton.State) map[string]skeleton.DateAnswer {
	out := map[string]skeleton.DateAnswer{}
	for _, in := range st {
		if in.Answered != 0 {
			out[in.RecurrenceID] = in.Answered
		}
	}
	return out
}

func sameAnswers(t *testing.T, when, day, series, date string, desks ...*desk) {
	t.Helper()
	for _, d := range desks {
		if s, one := on(t, d.copy.Base, "", "bob"), on(t, d.copy.Base, day, "bob"); s != series || one != date {
			t.Fatalf("%s: %s has %s and %s for the date, want %s and %s", when, d.p.id, s, one, series, date)
		}
	}
}

// A changed date that only has the answer to the series goes with the next one to the series, however often the
// series asks again before that, and whether or not the organizer is told.
func TestDatesGoWithTheSeries(t *testing.T) {
	const day = "20261211T090000Z"
	for _, times := range []int{1, 3} {
		for _, quiet := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d changes, quiet %v", times, quiet), func(t *testing.T) {
				alice, bob, change := answeredSeries(t, day)
				if n := notes(bob.copy.State); len(n) != 0 {
					t.Fatalf("a note without a question: %v", n)
				}
				for i := range times {
					bob.take(bob.open(change(marker, fmt.Sprint("Room ", i))))
					sameAnswers(t, "asked again", day, "NEEDS-ACTION", "ACCEPTED", alice, bob)
					if n := notes(bob.copy.State); !reflect.DeepEqual(n, map[string]skeleton.DateAnswer{day: skeleton.WithSeries}) {
						t.Fatalf("after change %d: %v", i, n)
					}
				}
				plan := bob.keep(bob.planned(bob.copy, "", "TENTATIVE", quiet), nil, "")
				if n := notes(bob.copy.State); len(n) != 0 {
					t.Fatalf("a note after the answer: %v", n)
				}
				sameAnswers(t, "answered", day, "TENTATIVE", "TENTATIVE", bob)
				if !quiet {
					alice.reply(plan.Messages[0], "bob")
					sameAnswers(t, "answered", day, "TENTATIVE", "TENTATIVE", alice)
				}
				// And so does the next one, without a question in between.
				alice.reply(bob.says("", "DECLINED"), "bob")
				sameAnswers(t, "answered twice", day, "DECLINED", "DECLINED", alice, bob)
			})
		}
	}
}

// Where the answers alone say it, the copy stays as it was: nothing is noted while the date has the series' answer, or
// none.
func TestNoNoteWithoutNeed(t *testing.T) {
	const day = "20261211T090000Z"
	alice, bob, change := answeredSeries(t, day)
	bob.take(bob.open(change("another title", "")))
	sameAnswers(t, "another title", day, "ACCEPTED", "ACCEPTED", alice, bob)
	if n := notes(bob.copy.State); len(n) != 0 {
		t.Fatalf("the series wasn't asked again: %v", n)
	}
	o := newOffice(t, "alice", "bob")
	alice, bob = o.desk["alice"], o.desk["bob"]
	bob.take(bob.open(msgTo(t, alice.save(lunch("SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=DAILY"), nil, "bob"), "bob")))
	bob.take(bob.open(msgTo(t, alice.save(alice.oneDate(day, 2), nil, "bob"), "bob")))
	alice.reply(bob.says("", "DECLINED"), "bob")
	bob.take(bob.open(msgTo(t, alice.save(alice.oneDate(day, 4), nil, "bob"), "bob")))
	sameAnswers(t, "the date asks again", day, "DECLINED", "NEEDS-ACTION", alice, bob)
	if n := notes(bob.copy.State); len(n) != 0 {
		t.Fatalf("a note about no answer: %v", n)
	}
}

// An answer to the date itself stays, before and after the series asks again, also when it is the one to the series
// and when the organizer isn't told. Of two devices of the guest the one that saves second is refused and does its work
// again on what is stored, so that holds in either order.
func TestDatesAnsweredAloneStay(t *testing.T) {
	const day = "20261211T090000Z"
	for i := range 16 {
		first, quiet, partstat, places := i&1 != 0, i&2 != 0, "ACCEPTED", []string{"Room 2", "Room 3"}
		if i&4 != 0 {
			partstat = "DECLINED"
		}
		if i&8 != 0 {
			places[1] = places[0] // the second change is only one of the title, which asks nobody
		}
		t.Run(fmt.Sprintf("%s, answered first %v, quiet %v, then %s", partstat, first, quiet, places[1]), func(t *testing.T) {
			alice, bob, change := answeredSeries(t, day)
			ask := change(marker, places[0])
			before := bob.copy // on both devices
			update := func() *GuestPlan {
				inv := bob.open(ask)
				plan, err := bob.env.PlanAnswer(AnswerEdit{Object: inv.Object, State: inv.State})
				if err != nil || notes(plan.State)[day] == skeleton.WithSeries == (bob.copy.State.Instance(day).Sent != nil || notes(bob.copy.State)[day] == skeleton.Alone) {
					t.Fatalf("%v, %v", notes(plan.State), err)
				}
				return plan
			}
			var one *GuestPlan
			if first {
				update() // on the other device, which is refused
				one = bob.keep(bob.planned(before, day, partstat, quiet), nil, "")
				bob.keep(update(), nil, itip.MethodRequest)
			} else {
				bob.keep(update(), nil, itip.MethodRequest)
				bob.planned(before, day, partstat, quiet) // on the other device, which is refused
				one = bob.keep(bob.planned(bob.copy, day, partstat, quiet), nil, "")
			}
			want := map[string]skeleton.DateAnswer{}
			desks := []*desk{bob}
			if quiet {
				want[day] = skeleton.Alone
			} else {
				alice.reply(one.Messages[0], "bob")
				desks = append(desks, alice)
			}
			check := func(when, series string) {
				t.Helper()
				sameAnswers(t, when, day, series, partstat, desks...)
				if n := notes(bob.copy.State); !reflect.DeepEqual(n, want) {
					t.Fatalf("%s: %v", when, n)
				}
			}
			check("answered alone", "NEEDS-ACTION")
			alice.reply(bob.says("", "ACCEPTED"), "bob")
			check("the series answered", "ACCEPTED")
			bob.take(bob.open(change("Another title", places[1])))
			alice.reply(bob.says("", "TENTATIVE"), "bob")
			check("after the next change", "TENTATIVE")
		})
	}
}

// The same for a date only the guest says something about: the organizer's next version doesn't have it.
func TestADateAnsweredLikeTheSeriesStays(t *testing.T) {
	const plain = "20261214T090000Z"
	for _, quiet := range []bool{false, true} {
		alice, bob, change := answeredSeries(t, "20261211T090000Z")
		one := bob.keep(bob.planned(bob.copy, plain, "ACCEPTED", quiet), nil, "")
		desks := []*desk{bob}
		if !quiet {
			alice.reply(one.Messages[0], "bob")
		}
		bob.take(bob.open(change("Another title", "")))
		alice.reply(bob.says("", "DECLINED"), "bob")
		sameAnswers(t, fmt.Sprint("quiet ", quiet), plain, "DECLINED", "ACCEPTED", desks...)
		if counts, _, _ := alice.copy.State.AnswerOn(plain, "mailto:bob@acme.example"); counts == nil || (counts.PartStat == "ACCEPTED") == quiet {
			t.Fatalf("quiet %v: alice counts %+v", quiet, counts)
		}
	}
}
