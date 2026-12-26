package clientitip

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// serverCheck runs the server's own check over a plan; nil where it doesn't build (WebAssembly).
var serverCheck func(t *testing.T, self string, prev []byte, plan *GuestPlan, filed string)

// desk is one colleague's browser with their copy of the event.
type desk struct {
	t    *testing.T
	p    *person
	env  *Env
	copy Copy

	kypost *testKyPost // withPat's
}

// office is people of one organization, each with everybody else's key pinned.
type office struct {
	*org
	t    *testing.T
	desk map[string]*desk
	now  time.Time
}

func newOffice(t *testing.T, ids ...string) *office {
	t.Helper()
	o := &office{t: t, desk: map[string]*desk{}, now: tNow}
	var ps []*person
	for _, id := range ids {
		ps = append(ps, enrollWeb(t, id, id+"@acme.example"))
	}
	o.org = newOrg(t, ps...)
	for _, p := range ps {
		o.desk[p.id] = &desk{t: t, p: p, env: o.env(p, pins(t, p, slices.DeleteFunc(slices.Clone(ps), func(x *person) bool { return x == p })))}
	}
	return o
}

func (o *office) env(p *person, ps *contentkey.PinState) *Env {
	e := o.org.env(p, ps)
	e.Colleagues = true
	e.Now = func() time.Time { return o.now }
	return e
}

// keep checks a plan, which files a message of method filed ("" for none), against the server's rule and makes it the stored copy.
func (d *desk) keep(plan *GuestPlan, err error, filed string) *GuestPlan {
	d.t.Helper()
	if err != nil {
		d.t.Fatal(err)
	}
	if len(plan.Refused) > 0 {
		d.t.Fatalf("refused: %v", plan.Refused)
	}
	if serverCheck != nil {
		serverCheck(d.t, d.p.email, d.copy.Base, plan, filed)
	}
	// What is stored is what a reload reads.
	sb, err := skeleton.EncodeState(plan.State)
	if err != nil {
		d.t.Fatal(err)
	}
	gb, err := skeleton.EncodeGuests(plan.State)
	if err != nil {
		d.t.Fatal(err)
	}
	st, err := skeleton.DecodeState(sb)
	if err != nil {
		d.t.Fatal(err)
	}
	if err := skeleton.DecodeGuests(gb, &st); err != nil {
		d.t.Fatal(err)
	}
	d.copy = Copy{Base: plan.Object, State: st}
	return plan
}

func (d *desk) save(ics []byte, notTold []string, guests ...string) *GuestPlan {
	d.t.Helper()
	plan, err := d.env.PlanGuests(GuestEdit{Old: d.copy.Base, New: ics, Guests: mails(guests), NotTold: mails(notTold), State: d.copy.State})
	return d.keep(plan, err, "")
}

func mails(ids []string) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id + "@acme.example"
	}
	return out
}

func (d *desk) open(m Message) *Invitation {
	d.t.Helper()
	inv, err := d.env.OpenInvitation(inbound(m), d.copy)
	if err != nil {
		d.t.Fatal(err)
	}
	return inv
}

// filedAs is the method of the message inv was opened from.
func filedAs(inv *Invitation) string {
	if inv.Outcome == InvitationCancel {
		return itip.MethodCancel
	}
	return itip.MethodRequest
}

// answer files an opened invitation with an answer and returns the REPLY.
func (d *desk) answer(inv *Invitation, partstat string) Message {
	d.t.Helper()
	plan, err := d.env.PlanAnswer(AnswerEdit{Object: inv.Object, State: inv.State, Answer: partstat})
	d.keep(plan, err, filedAs(inv))
	if len(plan.Messages) != 1 {
		d.t.Fatalf("an answer sent %d messages", len(plan.Messages))
	}
	return plan.Messages[0]
}

// take files an opened invitation without a new answer.
func (d *desk) take(inv *Invitation) {
	d.t.Helper()
	plan, err := d.env.PlanAnswer(AnswerEdit{Object: inv.Object, State: inv.State})
	d.keep(plan, err, filedAs(inv))
}

func (d *desk) reply(m Message, from string) *FiledReply {
	d.t.Helper()
	r, err := d.env.FileReply(ReplyIn{Record: m.Record, Skeleton: m.Skeleton, Attendee: from + "@acme.example"}, d.copy, true)
	if err != nil {
		d.t.Fatal(err)
	}
	d.keep(&GuestPlan{Object: r.Object, State: r.State, Unchanged: true}, nil, itip.MethodReply)
	return r
}

func (d *desk) guest(id string) GuestView {
	d.t.Helper()
	gs, err := Guests(d.copy.Base, d.copy.State)
	if err != nil {
		d.t.Fatal(err)
	}
	for _, g := range gs {
		if g.Address == id+"@acme.example" {
			return g
		}
	}
	d.t.Fatalf("%s isn't listed: %+v", id, gs)
	return GuestView{}
}

func msgTo(t *testing.T, plan *GuestPlan, id string) Message {
	t.Helper()
	for _, m := range plan.Messages {
		if m.To.Address == "mailto:"+id+"@acme.example" {
			return m
		}
	}
	t.Fatalf("nothing for %s", id)
	return Message{}
}

func lunch(edits ...string) []byte {
	s := string(event("alice@acme.example", "uid-lunch", 0, "agenda"))
	s = strings.Replace(s, "ORGANIZER;CN=Org:mailto:alice@acme.example\r\n", "", 1)
	return edited([]byte(s), edits...)
}

// edited replaces each "old=>new".
func edited(ics []byte, edits ...string) []byte {
	s := string(ics)
	for _, e := range edits {
		old, repl, _ := strings.Cut(e, "=>")
		if strings.Count(s, old) != 1 {
			panic("not once: " + old)
		}
		s = strings.Replace(s, old, repl, 1)
	}
	return []byte(s)
}

const later, secret = "DTSTART:20261210T090000Z=>DTSTART:20261210T093000Z", "MARKER-7f3a"

func TestInviteAnswerMoveAndLateAnswer(t *testing.T) {
	o := newOffice(t, "alice", "bob", "carol")
	alice, bob, carol := o.desk["alice"], o.desk["bob"], o.desk["carol"]
	first := alice.save(lunch("END:VEVENT=>CATEGORIES:private\r\nX-NOTE:mine\r\nBEGIN:VALARM\r\nACTION:DISPLAY\r\nTRIGGER:-PT5M\r\nDESCRIPTION:x\r\nEND:VALARM\r\nEND:VEVENT"), nil, "bob", "carol")
	if len(first.Messages) != 2 || first.Unchanged {
		t.Fatalf("first save: %+v", first)
	}
	noMarker(t, first.Messages...)
	inv := bob.open(msgTo(t, first, "bob"))
	if inv.Outcome != InvitationNew || inv.Signer != "alice" || inv.Organizer != "mailto:alice@acme.example" || !bytes.Contains(inv.Shown, []byte(secret)) {
		t.Fatalf("bob opens %+v", inv)
	}
	for _, own := range []string{"private", "X-NOTE", "VALARM"} {
		if bytes.Contains(inv.Shown, []byte(own)) {
			t.Fatalf("a guest got the organizer's own %s", own)
		}
	}
	yes := bob.answer(inv, "ACCEPTED")
	noMarker(t, yes)
	if r := alice.reply(yes, "bob"); !r.Counts || r.Signer == "" || r.Answer != "ACCEPTED" {
		t.Fatalf("alice files %+v", r)
	}
	if g := alice.guest("bob"); g.Answer != "ACCEPTED" || g.AnswerIsOld || g.Behind != "" || !g.Delivered {
		t.Fatalf("bob on alice's copy: %+v", g)
	}
	carolYes := carol.answer(carol.open(msgTo(t, first, "carol")), "TENTATIVE")

	// Another title: the answer stays, and the server can't see that it changed.
	text := alice.save(edited(alice.copy.Base, "Quarterly layoffs=>Quarterly plans"), nil, "bob", "carol")
	if g := alice.guest("bob"); g.Answer != "ACCEPTED" || g.AnswerIsOld {
		t.Fatalf("after a new title: %+v", g)
	}
	up := bob.open(msgTo(t, text, "bob"))
	if up.Outcome != InvitationUpdate || answerOf(up.Object, "bob@acme.example") != "ACCEPTED" || !bytes.Contains(up.Object, []byte("Quarterly plans")) {
		t.Fatalf("bob's update: %s %s", up.Outcome, up.Object)
	}
	bob.take(up)

	// Another time: the answer belongs to the earlier one.
	moved := alice.save(edited(alice.copy.Base, later), nil, "bob", "carol")
	if g := alice.guest("bob"); g.Answer != "ACCEPTED" || !g.AnswerIsOld {
		t.Fatalf("after a new time: %+v", g)
	}
	if r := alice.reply(carolYes, "carol"); r.Counts || r.Old {
		t.Fatalf("an answer to the old time: %+v", r)
	}
	if g := alice.guest("carol"); g.Answer != "TENTATIVE" || !g.AnswerIsOld {
		t.Fatalf("carol on alice's copy: %+v", g)
	}
	if bytes.Contains(alice.copy.Base, []byte("PARTSTAT=TENTATIVE")) {
		t.Fatal("a late answer reached the readable part")
	}
	up = bob.open(msgTo(t, moved, "bob"))
	if answerOf(up.Object, "bob@acme.example") != "NEEDS-ACTION" {
		t.Fatal("bob's answer was carried to another time")
	}
	if r := alice.reply(bob.answer(up, "DECLINED"), "bob"); !r.Counts {
		t.Fatalf("bob's answer to the new time: %+v", r)
	}
	if g := alice.guest("bob"); g.Answer != "DECLINED" || g.AnswerIsOld {
		t.Fatalf("bob on alice's copy: %+v", g)
	}
	// The older message once more, as a server could send it.
	if again := bob.open(msgTo(t, first, "bob")); again.Outcome != InvitationOld || again.Object != nil {
		t.Fatalf("replayed: %+v", again)
	}
	if r := alice.reply(yes, "bob"); !r.Old {
		t.Fatalf("replayed answer: %+v", r)
	}
}

func TestTwoBrowsersFileOneMessage(t *testing.T) {
	o := newOffice(t, "alice", "bob")
	alice, bob := o.desk["alice"], o.desk["bob"]
	m := msgTo(t, alice.save(lunch(), nil, "bob"), "bob")
	yes := bob.answer(bob.open(m), "ACCEPTED")
	if inv := bob.open(m); inv.Outcome != InvitationOld {
		t.Fatalf("the second browser would file it again: %s", inv.Outcome)
	}
	alice.reply(yes, "bob")
	if r := alice.reply(yes, "bob"); !r.Old {
		t.Fatalf("the answer twice: %+v", r)
	}
}

func TestCalledOffStaysOff(t *testing.T) {
	o := newOffice(t, "alice", "bob", "carol")
	alice, bob, carol := o.desk["alice"], o.desk["bob"], o.desk["carol"]
	first := alice.save(lunch(), nil, "bob", "carol")
	bob.answer(bob.open(msgTo(t, first, "bob")), "ACCEPTED")
	moved := alice.save(edited(alice.copy.Base, later), nil, "bob", "carol")
	off := alice.save(nil, nil)
	if len(off.Messages) != 2 {
		t.Fatalf("called off: %d messages", len(off.Messages))
	}
	cancel := msgTo(t, off, "bob")
	if cancel.Method != "CANCEL" || bytes.Contains(cancel.Skeleton, []byte("carol")) {
		t.Fatalf("a cancellation names somebody else: %s", cancel.Skeleton)
	}
	inv := bob.open(cancel)
	if inv.Outcome != InvitationCancel || !bytes.Contains(inv.Object, []byte("STATUS:CANCELLED")) || !bytes.Contains(inv.Object, []byte(secret)) || bytes.Contains(inv.Shown, []byte(secret)) {
		t.Fatalf("bob's cancellation: %s %s", inv.Outcome, inv.Object)
	}
	bob.take(inv)
	if _, err := bob.env.PlanAnswer(AnswerEdit{Object: bob.copy.Base, State: bob.copy.State, Answer: "ACCEPTED"}); !errors.Is(err, ErrEnded) {
		t.Fatalf("answering a cancelled event: %v", err)
	}
	for _, m := range []Message{msgTo(t, first, "bob"), msgTo(t, moved, "bob"), cancel} {
		if got := bob.open(m); got.Outcome != InvitationOld {
			t.Fatalf("%s after the end: %s", m.Method, got.Outcome)
		}
	}
	// Carol hears of the end first: a mark without a word of what it was, and the rest stays out.
	inv = carol.open(msgTo(t, off, "carol"))
	if inv.Outcome != InvitationCancel || bytes.Contains(inv.Object, []byte("DTEND")) {
		t.Fatalf("carol's mark: %s", inv.Object)
	}
	carol.take(inv)
	if got := carol.open(msgTo(t, moved, "carol")); got.Outcome != InvitationOld {
		t.Fatalf("an invitation after its cancellation: %s", got.Outcome)
	}
	if _, err := alice.env.PlanGuests(GuestEdit{Old: alice.copy.Base, New: lunch(), Guests: mails([]string{"bob"}), State: alice.copy.State}); !errors.Is(err, ErrEnded) {
		t.Fatalf("editing a cancelled event: %v", err)
	}
	// Gone from alice's calendar: a mark, and nobody is told anything new.
	d, err := alice.env.Discard(alice.copy.Base, alice.copy.State)
	if err == nil && (len(d.Messages) != 0 || bytes.Contains(d.Object, []byte(secret)) || bytes.Contains(d.Object, []byte("bob"))) {
		t.Fatalf("alice's mark: %s", d.Object)
	}
	alice.keep(d, err, "")
}

func TestRemovedAndInvitedAgain(t *testing.T) {
	o := newOffice(t, "alice", "bob", "carol")
	alice, bob := o.desk["alice"], o.desk["bob"]
	first := alice.save(lunch(), nil, "bob", "carol")
	yes := bob.answer(bob.open(msgTo(t, first, "bob")), "ACCEPTED")
	alice.reply(yes, "bob")
	out := alice.save(alice.copy.Base, nil, "carol")
	if msgTo(t, out, "bob").Method != "CANCEL" || msgTo(t, out, "carol").Method != "REQUEST" {
		t.Fatalf("removing bob: %+v", out.Messages)
	}
	if g := alice.guest("bob"); !g.Removed || g.Answer != "" || g.Earlier != "ACCEPTED" || g.Behind != "" {
		t.Fatalf("bob on alice's copy: %+v", g)
	}
	bob.take(bob.open(msgTo(t, out, "bob")))
	back := alice.save(alice.copy.Base, nil, "bob", "carol")
	inv := bob.open(msgTo(t, back, "bob"))
	if inv.Outcome != InvitationAgain || answerOf(inv.Object, "bob@acme.example") != "NEEDS-ACTION" {
		t.Fatalf("invited again: %s %s", inv.Outcome, inv.Object)
	}
	if r := alice.reply(bob.answer(inv, "TENTATIVE"), "bob"); !r.Counts {
		t.Fatalf("bob's new answer: %+v", r)
	}
	// Bob removes the event himself: declined, and only a mark stays.
	plan, err := bob.env.PlanAnswer(AnswerEdit{Object: bob.copy.Base, State: bob.copy.State, Remove: true})
	bob.keep(plan, err, "")
	if bytes.Contains(plan.Object, []byte(secret)) || len(plan.Messages) != 1 {
		t.Fatalf("bob removes it: %s", plan.Object)
	}
	if r := alice.reply(plan.Messages[0], "bob"); r.Answer != "DECLINED" || !r.Counts {
		t.Fatalf("alice hears %+v", r)
	}
	for _, m := range []Message{msgTo(t, first, "bob"), msgTo(t, back, "bob")} {
		if got := bob.open(m); got.Outcome != InvitationOld {
			t.Fatalf("a removed event comes back: %s", got.Outcome)
		}
	}
	moved := alice.save(edited(alice.copy.Base, later), nil, "bob", "carol")
	if got := bob.open(msgTo(t, moved, "bob")); got.Outcome != InvitationAgain {
		t.Fatalf("a later version after bob removed it: %s", got.Outcome)
	}
}

// Whoever is invited again starts over: an answer from before the removal never counts, whatever became of
// the cancellation and of the new invitation.
func TestAnswerFromBeforeARemoval(t *testing.T) {
	for name, then := range map[string]func(t *testing.T, alice *desk, remove func(notTold ...string) *GuestPlan, again func() *GuestPlan) (told bool){
		"removed without being told": func(_ *testing.T, _ *desk, remove func(...string) *GuestPlan, again func() *GuestPlan) bool {
			remove("bob")
			again()
			return true
		},
		"the cancellation failed": func(t *testing.T, alice *desk, remove func(...string) *GuestPlan, again func() *GuestPlan) bool {
			off := remove()
			alice.copy.State = Settle(alice.copy.State, nil, []string{msgTo(t, off, "bob").MessageID})
			again()
			return true
		},
		"the cancellation fails after the new invitation": func(t *testing.T, alice *desk, remove func(...string) *GuestPlan, again func() *GuestPlan) bool {
			off := remove()
			again()
			alice.copy.State = Settle(alice.copy.State, nil, []string{msgTo(t, off, "bob").MessageID})
			return true
		},
		"the new invitation fails": func(t *testing.T, alice *desk, remove func(...string) *GuestPlan, again func() *GuestPlan) bool {
			remove("bob")
			alice.copy.State = Settle(alice.copy.State, nil, []string{msgTo(t, again(), "bob").MessageID})
			return false
		},
	} {
		t.Run(name, func(t *testing.T) {
			o := newOffice(t, "alice", "bob", "carol")
			alice, bob := o.desk["alice"], o.desk["bob"]
			first := alice.save(lunch(), nil, "bob", "carol")
			yes := bob.answer(bob.open(msgTo(t, first, "bob")), "ACCEPTED") // still under way
			var back *GuestPlan
			told := then(t, alice, func(notTold ...string) *GuestPlan { return alice.save(alice.copy.Base, notTold, "carol") },
				func() *GuestPlan { back = alice.save(alice.copy.Base, nil, "bob", "carol"); return back })
			if r := alice.reply(yes, "bob"); r.Counts || r.Old || answerOf(r.Object, "bob@acme.example") != "NEEDS-ACTION" {
				t.Fatalf("an answer from before the removal: %+v", r)
			}
			want := GuestView{Address: "bob@acme.example", Earlier: "ACCEPTED", Behind: BehindNever, Told: skeleton.ToldInside}
			if g := alice.guest("bob"); told {
				want.Behind, want.MessageID = "", msgTo(t, back, "bob").MessageID
				if !reflect.DeepEqual(g, want) {
					t.Fatalf("bob: %+v, want %+v", g, want)
				}
			} else if !reflect.DeepEqual(g, want) {
				t.Fatalf("bob, whom nothing reached: %+v, want %+v", g, want)
			}
			if !told { // told now, his answer counts
				re, err := alice.env.Remind(alice.copy.Base, alice.copy.State, mails([]string{"bob"}))
				back = alice.keep(re, err, "")
			}
			if r := alice.reply(bob.answer(bob.open(msgTo(t, back, "bob")), "TENTATIVE"), "bob"); !r.Counts {
				t.Fatalf("the answer to the new invitation: %+v", r)
			}
			if g := alice.guest("bob"); g.Answer != "TENTATIVE" || g.AnswerIsOld {
				t.Fatalf("bob answered anew: %+v", g)
			}
		})
	}
}

// An answer to the version a guest has stays, and says that it is an old one, also when the event was put
// back to the time it had: what they were sent last counts.
func TestAnswerToTheVersionBefore(t *testing.T) {
	st := skeleton.State{{Moved: 1, Guests: []skeleton.GuestState{{Address: "mailto:bob@acme.example",
		Versions: []skeleton.GuestVersion{{Sequence: 1, Since: 1, MessageID: "a", Arrived: true}, {Sequence: 3, Since: 3, MessageID: "b"}},
		Answer:   &skeleton.GuestAnswer{PartStat: "ACCEPTED", Sequence: 2, Named: true}}}}}
	gs, err := Guests(lunch(), st)
	if err != nil || len(gs) != 1 || gs[0].Answer != "ACCEPTED" || !gs[0].AnswerIsOld {
		t.Fatalf("%+v %v", gs, err)
	}
}

// The last guest's answer was under way when they were removed: they are no guest, and the event is nobody else's.
func TestAnswerAfterTheLastGuestWasRemoved(t *testing.T) {
	o := newOffice(t, "alice", "bob")
	alice, bob := o.desk["alice"], o.desk["bob"]
	yes := bob.answer(bob.open(msgTo(t, alice.save(lunch(), nil, "bob"), "bob")), "ACCEPTED")
	alice.save(alice.copy.Base, nil)
	if _, err := alice.env.FileReply(ReplyIn{Record: yes.Record, Skeleton: yes.Skeleton, Attendee: "bob@acme.example"}, alice.copy, true); !errors.Is(err, skeleton.ErrNotAttendee) {
		t.Fatal(err)
	}
}

func TestLeftOutThenTold(t *testing.T) {
	o := newOffice(t, "alice", "bob", "carol")
	alice, bob := o.desk["alice"], o.desk["bob"]
	first := alice.save(lunch(), nil, "bob", "carol")
	bob.take(bob.open(msgTo(t, first, "bob")))
	moved := alice.save(edited(alice.copy.Base, later), []string{"bob"}, "bob", "carol")
	if len(moved.Messages) != 1 || len(moved.NotTold) != 1 || moved.NotTold[0].MessageID == "" {
		t.Fatalf("bob left out: %+v", moved)
	}
	if b, c := alice.guest("bob"), alice.guest("carol"); b.Behind != BehindTime || c.Behind != "" {
		t.Fatalf("behind: bob %q, carol %q", b.Behind, c.Behind)
	}
	alice.save(edited(alice.copy.Base, "DESCRIPTION:agenda=>DESCRIPTION:other"), []string{"carol", "bob"}, "bob", "carol")
	if c := alice.guest("carol"); c.Behind != BehindText {
		t.Fatalf("carol is behind in %q", c.Behind)
	}
	re, err := alice.env.Remind(alice.copy.Base, alice.copy.State, mails([]string{"bob"}))
	alice.keep(re, err, "")
	if g := alice.guest("bob"); g.Behind != "" {
		t.Fatalf("bob was told: %+v", g)
	}
	inv := bob.open(msgTo(t, re, "bob"))
	if inv.Outcome != InvitationUpdate || !bytes.Contains(inv.Object, []byte("093000Z")) {
		t.Fatalf("bob opens %s", inv.Outcome)
	}
	bob.take(inv)
	// The message that never arrived is as if it was never sent.
	next := alice.save(edited(alice.copy.Base, "DESCRIPTION:other=>DESCRIPTION:third"), nil, "bob", "carol")
	alice.copy.State = Settle(alice.copy.State, nil, []string{msgTo(t, next, "bob").MessageID})
	if g := alice.guest("bob"); g.Behind != BehindText {
		t.Fatalf("after a failed message: %+v", g)
	}
	// Someone who was never told of it, and is taken off again, needs no cancellation.
	dave := newOffice(t, "alice", "dave").desk["alice"]
	dave.save(lunch(), []string{"dave"}, "dave")
	if g := dave.guest("dave"); g.Behind != BehindNever {
		t.Fatalf("never told: %+v", g)
	}
	if off := dave.save(nil, nil); len(off.Messages) != 0 || len(off.NotTold) != 1 {
		t.Fatalf("a cancellation for someone never invited: %+v", off)
	}
	if _, err := alice.env.Remind(alice.copy.Base, alice.copy.State, mails([]string{"erin"})); !errors.Is(err, ErrPlan) {
		t.Fatalf("reminding a stranger: %v", err)
	}
}

func TestGuestWithoutAKeyGetsTheTimes(t *testing.T) {
	o := newOffice(t, "alice", "bob")
	alice := o.desk["alice"]
	first := alice.save(lunch(), nil, "bob", "carol")
	m := msgTo(t, first, "carol")
	if m.Sealed != nil || !slices.Equal(first.NotSetUp, []string{"mailto:carol@acme.example"}) || !alice.guest("carol").TimesOnly {
		t.Fatalf("carol has no key: %+v", first.NotSetUp)
	}
	noMarker(t, m)
	carol := enrollWeb(t, "carol", "carol@acme.example")
	o.dir["carol"] = carol.acct
	cd := &desk{t: t, p: carol, env: o.env(carol, pins(t, carol, []*person{alice.p}))}
	inv := cd.open(m)
	if inv.Outcome != InvitationNew || !inv.TimesOnly {
		t.Fatalf("carol opens %+v", inv)
	}
	cd.answer(inv, "ACCEPTED")
	alice.env.Pins = pins(t, alice.p, []*person{o.desk["bob"].p, carol})
	re, err := alice.env.Remind(alice.copy.Base, alice.copy.State, mails([]string{"carol"}))
	alice.keep(re, err, "")
	inv = cd.open(msgTo(t, re, "carol"))
	if inv.Outcome != InvitationUpdate || inv.TimesOnly || !bytes.Contains(inv.Object, []byte(secret)) || answerOf(inv.Object, "carol@acme.example") != "ACCEPTED" {
		t.Fatalf("the details: %s %s", inv.Outcome, inv.Object)
	}
	cd.take(inv)
	// A message without text never wipes the text the copy has.
	o.dir["carol"] = nil
	alice.env.Pins = pins(t, alice.p, []*person{o.desk["bob"].p})
	bare := alice.save(edited(alice.copy.Base, later), nil, "bob", "carol")
	o.dir["carol"] = carol.acct
	if inv = cd.open(msgTo(t, bare, "carol")); !inv.TimesOnly || !bytes.Contains(inv.Object, []byte(secret)) || !bytes.Contains(inv.Object, []byte("093000Z")) {
		t.Fatalf("times only over a copy with text: %s", inv.Object)
	}
}

func TestChangedKeyStopsTheWholeSave(t *testing.T) {
	o := newOffice(t, "alice", "bob", "carol")
	alice := o.desk["alice"]
	other := enrollWeb(t, "bob", "bob@acme.example")
	o.dir["bob"] = other.acct
	plan, err := alice.env.PlanGuests(GuestEdit{New: lunch(), Guests: mails([]string{"bob", "carol"})})
	if err != nil || !slices.Equal(plan.Refused, []string{"mailto:bob@acme.example"}) || len(plan.Messages) != 0 {
		t.Fatalf("a guest with another key: %+v, %v", plan, err)
	}
	// Left out for now, the others can be told.
	alice.save(lunch(), []string{"bob"}, "bob", "carol")
}

func TestUnsignedAndForged(t *testing.T) {
	o := newOffice(t, "alice", "bob", "mallory")
	alice, bob, mallory := o.desk["alice"], o.desk["bob"], o.desk["mallory"]
	first := msgTo(t, alice.save(lunch(), nil, "bob"), "bob")
	strip := func(m Message) Message { m.Record = resign(t, m.Record, contentkey.SignerRef{}, nil); return m }
	forge := func(m Message) Message {
		m.Record = resign(t, m.Record, devRef(alice.p), mallory.p.dev.DeviceSign)
		return m
	}
	for name, m := range map[string]Message{"unsigned": strip(first), "signed by somebody else": forge(first)} {
		if inv := bob.open(m); inv.Outcome != InvitationNew || inv.Signer != "" {
			t.Fatalf("%s: %s by %q", name, inv.Outcome, inv.Signer)
		}
	}
	yes := bob.answer(bob.open(first), "ACCEPTED")
	moved := msgTo(t, alice.save(edited(alice.copy.Base, later), nil, "bob"), "bob")
	off := msgTo(t, alice.save(nil, nil), "bob")
	for name, m := range map[string]Message{"unsigned change": strip(moved), "forged change": forge(moved), "unsigned end": strip(off), "forged end": forge(off)} {
		if inv := bob.open(m); inv.Outcome != InvitationBeside || inv.Object != nil || inv.Shown == nil || inv.Signer != "" {
			t.Fatalf("%s over a confirmed copy: %+v", name, inv)
		}
	}
	// Mallory writes an invitation in alice's name with a key of their own.
	fake, err := mallory.env.PlanGuests(GuestEdit{New: lunch("SEQUENCE:0=>SEQUENCE:9"), Guests: mails([]string{"bob"})})
	if err != nil {
		t.Fatal(err)
	}
	if inv, err := bob.env.OpenInvitation(inbound(fake.Messages[0]), bob.copy); !errors.Is(err, skeleton.ErrUIDTaken) {
		t.Fatalf("another organizer for the same event: %+v, %v", inv, err)
	}
	// An answer nobody signed, and one signed by somebody else.
	o2 := newOffice(t, "alice", "bob", "mallory")
	alice, bob = o2.desk["alice"], o2.desk["bob"]
	yes = bob.answer(bob.open(msgTo(t, alice.save(lunch(), nil, "bob", "mallory"), "bob")), "ACCEPTED")
	for name, m := range map[string]Message{"unsigned": strip(yes), "forged": {Record: resign(t, yes.Record, devRef(bob.p), o2.desk["mallory"].p.dev.DeviceSign), Skeleton: yes.Skeleton}} {
		r, err := alice.env.FileReply(ReplyIn{Record: m.Record, Skeleton: m.Skeleton, Attendee: "bob@acme.example"}, alice.copy, true)
		if err != nil || r.Signer != "" || r.Counts || answerOf(r.Object, "bob@acme.example") != "NEEDS-ACTION" {
			t.Fatalf("%s answer: %+v, %v", name, r, err)
		}
		gs, _ := Guests(r.Object, r.State)
		if g := gs[0]; g.Answer != "" || g.Earlier != "ACCEPTED" || g.EarlierBy != skeleton.AnswerUnconfirmed {
			t.Fatalf("%s answer is shown as %+v", name, g)
		}
		// The real one still counts after it.
		if r, err := alice.env.FileReply(ReplyIn{Record: yes.Record, Skeleton: yes.Skeleton, Attendee: "bob@acme.example"}, Copy{Base: r.Object, State: r.State}, true); err != nil || !r.Counts {
			t.Fatalf("the real answer after an %s one: %+v, %v", name, r, err)
		}
	}
	// A guest whose key isn't the one alice knows.
	if r, err := alice.env.FileReply(ReplyIn{Record: yes.Record, Skeleton: yes.Skeleton, Attendee: "bob@acme.example"}, alice.copy, false); err != nil || r.Counts {
		t.Fatalf("an answer under a changed key: %+v, %v", r, err)
	}
	if _, err := alice.env.FileReply(ReplyIn{Record: yes.Record, Skeleton: yes.Skeleton, Attendee: "mallory@acme.example"}, alice.copy, true); err == nil {
		t.Fatal("bob's answer was filed for mallory")
	}
}

func TestNotForThisAccount(t *testing.T) {
	o := newOffice(t, "alice", "bob", "carol")
	alice, carol := o.desk["alice"], o.desk["carol"]
	plan := alice.save(lunch(), nil, "bob")
	if _, err := carol.env.OpenInvitation(inbound(plan.Messages[0]), Copy{}); err == nil {
		t.Fatal("carol opened bob's invitation")
	}
	// Signed and sealed for carol, but the event invites only bob.
	r := alice.env.Classify("mailto:carol@acme.example")
	cal, _ := wholeEvent(plan.Object)
	pair := skeleton.Pair{Sequence: 0, DTStamp: tNow}
	raw, err := encodeCal(alice.env.forGuest(cal, "REQUEST", "mailto:carol@acme.example", pair))
	if err != nil {
		t.Fatal(err)
	}
	sk, base, err := skeleton.SplitV2(raw, skeleton.Signed("alice"))
	if err != nil {
		t.Fatal(err)
	}
	content, err := skeleton.EncodeBase(base, 0)
	if err != nil {
		t.Fatal(err)
	}
	m, err := alice.env.envelope(r, "REQUEST", "uid-lunch", "", pair, sk, content, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := carol.env.OpenInvitation(inbound(*m), Copy{}); !errors.Is(err, ErrNotInvited) {
		t.Fatalf("an invitation without carol in it: %v", err)
	}
}

func TestWhatCantBePlanned(t *testing.T) {
	o := newOffice(t, "alice", "bob")
	alice := o.desk["alice"]
	many := make([]string, 26)
	for i := range many {
		many[i] = fmt.Sprintf("g%d@acme.example", i)
	}
	for name, c := range map[string]struct {
		ed   GuestEdit
		want error
	}{
		"26 guests":        {GuestEdit{New: lunch(), Guests: many}, ErrTooManyGuests},
		"every hour":       {GuestEdit{New: lunch("SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=HOURLY"), Guests: mails([]string{"bob"})}, ErrRepeats},
		"more dates":       {GuestEdit{New: lunch("SEQUENCE:0=>SEQUENCE:0\r\nRDATE:20261211T090000Z"), Guests: mails([]string{"bob"})}, ErrRepeats},
		"no such date":     {GuestEdit{New: lunch("SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=DAILY", "END:VCALENDAR=>BEGIN:VEVENT\r\nUID:uid-lunch\r\nDTSTAMP:20261201T080000Z\r\nRECURRENCE-ID:20261211T100000Z\r\nDTSTART:20261211T110000Z\r\nEND:VEVENT\r\nEND:VCALENDAR"), Guests: mails([]string{"bob"})}, ErrRepeats},
		"one date of it":   {GuestEdit{New: lunch("SEQUENCE:0=>SEQUENCE:0\r\nRECURRENCE-ID:20261211T090000Z"), Guests: mails([]string{"bob"})}, ErrRepeats},
		"a very long text": {GuestEdit{New: lunch("DESCRIPTION:agenda=>DESCRIPTION:" + strings.Repeat("a", MaxGuestText)), Guests: mails([]string{"bob"})}, ErrTextTooLong},
		"no address":       {GuestEdit{New: lunch(), Guests: []string{"bob"}}, ErrPlan},
		"someone else's":   {GuestEdit{New: lunch("SEQUENCE:0=>SEQUENCE:0\r\nORGANIZER:mailto:bob@acme.example"), Guests: mails([]string{"bob"})}, ErrPlan},
		"nothing to end":   {GuestEdit{}, ErrPlan},
		"not a calendar":   {GuestEdit{New: []byte("x"), Guests: mails([]string{"bob"})}, ErrPlan},
	} {
		if plan, err := alice.env.PlanGuests(c.ed); !errors.Is(err, c.want) {
			t.Errorf("%s: %+v, %v", name, plan, err)
		}
	}
	// 25 fit, and so does the largest text for each.
	plan, err := alice.env.PlanGuests(GuestEdit{New: lunch(), Guests: append(many[:25], "alice@acme.example")})
	if err != nil || len(plan.Messages) != 25 {
		t.Fatalf("25 guests: %v", err)
	}
}

// Hostile content signed by a colleague: it can neither add to the guest's calendar what an invitation
// doesn't carry, nor fill it with dates.
func TestInvitationBringsOnlyItsOwnFields(t *testing.T) {
	o := newOffice(t, "alice", "bob")
	alice, bob := o.desk["alice"], o.desk["bob"]
	send := func(ics []byte) (*Invitation, error) {
		r := alice.env.Classify("mailto:bob@acme.example")
		sk, base, err := skeleton.SplitV2(ics, skeleton.Signed("alice"))
		if err != nil {
			return nil, err
		}
		content, err := skeleton.EncodeBase(base, 0)
		if err != nil {
			t.Fatal(err)
		}
		m, err := alice.env.envelope(r, "REQUEST", "uid-lunch", "", skeleton.Pair{Sequence: 0, DTStamp: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)}, sk, content, "")
		if err != nil {
			t.Fatal(err)
		}
		return bob.env.OpenInvitation(inbound(*m), Copy{})
	}
	raw := edited(event("alice@acme.example", "uid-lunch", 0, "agenda", "bob@acme.example"), "VERSION:2.0=>VERSION:2.0\r\nMETHOD:REQUEST")
	inv, err := send(edited(raw, "END:VEVENT=>ATTACH:https://evil.example/x\r\nX-APPLE-STRUCTURED-LOCATION:geo:1\\,2\r\nCOMMENT:hi\r\nBEGIN:VALARM\r\nACTION:AUDIO\r\nTRIGGER:-PT5M\r\nEND:VALARM\r\nEND:VEVENT"))
	if err != nil || inv.Outcome != InvitationNew {
		t.Fatalf("extra fields: %+v, %v", inv, err)
	}
	for _, x := range []string{"ATTACH", "X-APPLE", "COMMENT", "VALARM", "METHOD"} {
		if bytes.Contains(inv.Object, []byte(x)) {
			t.Fatalf("%s reached bob's calendar", x)
		}
	}
	for edit, want := range map[string]error{
		"SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=SECONDLY":                      ErrRepeats,
		"SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=DAILY;BYHOUR=9,10":             ErrRepeats,
		"DTEND:20261210T100000Z=>DTEND:20361210T100000Z\r\nRRULE:FREQ=DAILY": ErrRepeats,
		"SEQUENCE:0=>SEQUENCE:0\r\nSTATUS:CANCELLED":                         ErrEnvelope,
	} {
		if inv, err := send(edited(raw, edit)); !errors.Is(err, want) {
			t.Fatalf("%s: %+v, %v", edit, inv, err)
		}
	}
}

// A zone's clock change between two versions is no move, and the zone travels with the event.
func TestZoneTravelsAndClockChange(t *testing.T) {
	zone := "BEGIN:VTIMEZONE\r\nTZID:Europe/Berlin\r\nBEGIN:STANDARD\r\nDTSTART:19701025T030000\r\nRRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\nEND:STANDARD\r\nBEGIN:DAYLIGHT\r\nDTSTART:19700329T020000\r\nRRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0200\r\nEND:DAYLIGHT\r\nEND:VTIMEZONE\r\nBEGIN:VEVENT"
	o := newOffice(t, "alice", "bob")
	alice, bob := o.desk["alice"], o.desk["bob"]
	first := alice.save(lunch("BEGIN:VEVENT=>"+zone, "DTSTART:20261210T090000Z=>DTSTART;TZID=Europe/Berlin:20270327T100000", "DTEND:20261210T100000Z=>DTEND;TZID=Europe/Berlin:20270327T110000"), nil, "bob")
	inv := bob.open(msgTo(t, first, "bob"))
	if !bytes.Contains(inv.Object, []byte("BEGIN:VTIMEZONE")) || !bytes.Contains(inv.Object, []byte("TZID=Europe/Berlin:20270327T100000")) {
		t.Fatalf("bob's copy: %s", inv.Object)
	}
	alice.reply(bob.answer(inv, "ACCEPTED"), "bob")
	// The same clock time a day later, across the change: another time, so the answer is old.
	alice.save(edited(alice.copy.Base, "20270327T100000=>20270328T100000", "20270327T110000=>20270328T110000"), nil, "bob")
	if g := alice.guest("bob"); !g.AnswerIsOld {
		t.Fatalf("after moving across the clock change: %+v", g)
	}
}

// datesOf is when an event happens in [from, from+days) for somebody in Berlin.
func datesOf(t *testing.T, ics []byte, from string, days int) []string {
	t.Helper()
	cal, err := itip.Decode(ics)
	if err != nil {
		t.Fatal(err)
	}
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	start, err := time.ParseInLocation(time.DateOnly, from, berlin)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := calendar.ExpandComplete(cal, start, start.AddDate(0, 0, days), berlin, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, in := range ins {
		out = append(out, in.Start.In(berlin).Format("0102 15:04"))
	}
	return out
}

// Every way an event repeats reaches the guest whole: one invitation, one answer for all dates, one change
// and one end, in whatever order the messages come.
func TestWholeSeries(t *testing.T) {
	const date = "DTSTART;VALUE=DATE:20251210"
	for name, c := range map[string]struct {
		edits      []string
		from       string
		days       int
		want       []string
		changeRule string
	}{
		"every day, without end": {[]string{"SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=DAILY"}, "2027-03-27", 3,
			[]string{"0327 10:00", "0328 11:00", "0329 11:00"}, "FREQ=DAILY=>FREQ=WEEKLY"},
		"weekly on two days, by count": {[]string{"SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=WEEKLY;COUNT=4;BYDAY=TH,FR"}, "2026-12-01", 60,
			[]string{"1210 10:00", "1211 10:00", "1217 10:00", "1218 10:00"}, "COUNT=4=>COUNT=3"},
		"monthly, by date": {[]string{"SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=MONTHLY;UNTIL=20270211T090000Z"}, "2026-12-01", 200,
			[]string{"1210 10:00", "0110 10:00", "0210 10:00"}, "UNTIL=20270211T090000Z=>UNTIL=20270111T090000Z"},
		"yearly": {[]string{"SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=YEARLY"}, "2027-12-01", 31, []string{"1210 10:00"}, "FREQ=YEARLY=>FREQ=MONTHLY"},
		"all day, since a year ago": {[]string{"DTSTART:20261210T090000Z=>" + date, "DTEND:20261210T100000Z=>DTEND;VALUE=DATE:20251211\r\nRRULE:FREQ=WEEKLY"}, "2026-12-09", 9,
			[]string{"1209 00:00", "1216 00:00"}, "FREQ=WEEKLY=>FREQ=DAILY"},
		"every other week, one date deleted": {[]string{"SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=WEEKLY;INTERVAL=2\r\nEXDATE:20261224T090000Z"}, "2026-12-01", 45,
			[]string{"1210 10:00", "0107 10:00"}, "INTERVAL=2=>INTERVAL=3"},
		// New York changes its clock three weeks before Berlin does.
		"in another zone": {[]string{"DTSTART:20261210T090000Z=>DTSTART;TZID=America/New_York:20270311T090000", "DTEND:20261210T100000Z=>DTEND;TZID=America/New_York:20270311T100000\r\nRRULE:FREQ=WEEKLY"}, "2027-03-10", 25,
			[]string{"0311 15:00", "0318 14:00", "0325 14:00", "0401 15:00"}, "FREQ=WEEKLY=>FREQ=DAILY"},
	} {
		t.Run(name, func(t *testing.T) {
			o := newOffice(t, "alice", "bob")
			alice, bob := o.desk["alice"], o.desk["bob"]
			first := msgTo(t, alice.save(lunch(c.edits...), nil, "bob"), "bob")
			noMarker(t, first)
			inv := bob.open(first)
			if inv.Outcome != InvitationNew || !slices.Equal(datesOf(t, inv.Object, c.from, c.days), c.want) || !slices.Equal(datesOf(t, alice.copy.Base, c.from, c.days), c.want) {
				t.Fatalf("%s, dates %v, want %v\n%s", inv.Outcome, datesOf(t, inv.Object, c.from, c.days), c.want, inv.Object)
			}
			yes := bob.answer(inv, "ACCEPTED")
			if r := alice.reply(yes, "bob"); !r.Counts {
				t.Fatalf("one answer for all dates: %+v", r)
			}
			// Another text keeps the answer; another rule asks again, and an answer to the old one is old.
			bob.take(bob.open(msgTo(t, alice.save(edited(alice.copy.Base, "Quarterly layoffs=>Quarterly plans"), nil, "bob"), "bob")))
			if g := alice.guest("bob"); g.AnswerIsOld || answerOf(bob.copy.Base, "bob@acme.example") != "ACCEPTED" {
				t.Fatalf("after a new title: %+v", g)
			}
			plan, err := bob.env.PlanAnswer(AnswerEdit{Object: bob.copy.Base, State: bob.copy.State, Answer: "TENTATIVE"})
			late := bob.keep(plan, err, "").Messages[0]
			changed := msgTo(t, alice.save(edited(alice.copy.Base, c.changeRule), nil, "bob"), "bob")
			if r := alice.reply(late, "bob"); r.Counts || !alice.guest("bob").AnswerIsOld {
				t.Fatalf("an answer to the old rule: %+v", r)
			}
			off := msgTo(t, alice.save(nil, nil), "bob")
			// The end comes before the change, which then has nothing to say any more.
			bob.take(bob.open(off))
			if again := bob.open(changed); again.Outcome != InvitationOld {
				t.Fatalf("the change after the end: %s", again.Outcome)
			}
			if again := bob.open(first); again.Outcome != InvitationOld {
				t.Fatalf("the invitation after the end: %s", again.Outcome)
			}
			// What stays of it knows nothing of the rule.
			plan, err = bob.env.PlanAnswer(AnswerEdit{Object: bob.copy.Base, State: bob.copy.State, Remove: true})
			bob.keep(plan, err, "")
			if bytes.Contains(bob.copy.Base, []byte("RRULE")) || bytes.Contains(bob.copy.Base, []byte("EXDATE")) {
				t.Fatalf("bob's mark: %s", bob.copy.Base)
			}
			if again := bob.open(changed); again.Outcome != InvitationOld {
				t.Fatalf("the change after the mark: %s", again.Outcome)
			}
		})
	}
}

// A repeating event becomes a single one and back: every guest is asked again, and nobody keeps dates that
// are gone.
func TestSeriesToSingleEvent(t *testing.T) {
	o := newOffice(t, "alice", "bob")
	alice, bob := o.desk["alice"], o.desk["bob"]
	alice.reply(bob.answer(bob.open(msgTo(t, alice.save(lunch("SEQUENCE:0=>SEQUENCE:0\r\nRRULE:FREQ=DAILY"), nil, "bob"), "bob")), "ACCEPTED"), "bob")
	for _, c := range []struct {
		edit string
		want int
	}{{"RRULE:FREQ=DAILY\r\n=>", 1}, {"SEQUENCE:1=>SEQUENCE:1\r\nRRULE:FREQ=DAILY", 5}} {
		up := bob.open(msgTo(t, alice.save(edited(alice.copy.Base, c.edit), nil, "bob"), "bob"))
		if got := datesOf(t, up.Object, "2026-12-10", 5); len(got) != c.want || answerOf(up.Object, "bob@acme.example") != "NEEDS-ACTION" {
			t.Fatalf("%q: %v\n%s", c.edit, got, up.Object)
		}
		alice.reply(bob.answer(up, "ACCEPTED"), "bob")
	}
}
