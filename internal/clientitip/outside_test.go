package clientitip

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/xwing"

	"github.com/Busnes-app/kycalendar/internal/calpart"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

const patAddr = "pat@partner.example"

// withPat is alice's and bob's office, where pat is outside.
func withPat(t *testing.T) (alice, bob *desk, read func(Message) (ics, record string)) {
	t.Helper()
	o := newOffice(t, "alice", "bob")
	kp := newTestKyPost(t, tCell, tNow)
	alice, bob = o.desk["alice"], o.desk["bob"]
	for _, d := range o.desk {
		d.env.KyPost, d.env.Outside = kp.pins, []string{"Pat@Partner.example"}
		d.kypost = kp
	}
	return alice, bob, func(m Message) (string, string) {
		t.Helper()
		if m.Kind != KindKyPost || m.Skeleton != nil || m.Record != nil {
			t.Fatalf("not mail: %+v", m)
		}
		noMarker(t, m)
		body, err := xwing.Open(xwingPriv(t, kp.next), []byte("kycalendar/e2ee/v3/kypost-mail"), m.KyPost.AAD(), m.Sealed)
		if err != nil {
			t.Fatal(err)
		}
		cut := func() string { // the contract's bind(object, record)
			n := binary.BigEndian.Uint32(body)
			f := body[4 : 4+n]
			body = body[4+n:]
			return string(f)
		}
		return cut(), cut()
	}
}

func (d *desk) plan(ics []byte, guests ...string) *GuestPlan {
	d.t.Helper()
	plan, err := d.env.PlanGuests(GuestEdit{Old: d.copy.Base, New: ics, Guests: guests, State: d.copy.State})
	if err != nil {
		d.t.Fatal(err)
	}
	return plan
}

// approved plans, shows, and plans again with the user's yes.
func (d *desk) approved(ics []byte, guests ...string) (*GuestPlan, MailPreview) {
	d.t.Helper()
	d.env.Approved = nil
	asked := d.plan(ics, guests...)
	if len(asked.Mail) != 1 || len(asked.Messages) != 0 {
		d.t.Fatalf("not asked first: %+v", asked)
	}
	d.env.Approved = asked.Mail
	return d.keep(d.plan(ics, guests...), nil, ""), asked.Mail[0]
}

// Somebody outside gets a mail of their own that names nobody else, and only the words the organizer has seen.
func TestGuestOutsideGetsWhatWasShown(t *testing.T) {
	alice, bob, read := withPat(t)
	const both = "bob@acme.example"
	first, shown := alice.approved(lunch(), both, patAddr)
	if shown.Address != patAddr || shown.WasInside || !strings.Contains(shown.Text, secret) || strings.Contains(shown.Text, "bob") {
		t.Fatalf("shown: %+v", shown)
	}
	if len(first.Messages) != 2 || len(first.NotSetUp) != 0 {
		t.Fatalf("messages: %+v", first.Messages)
	}
	mail := only(t, &Plan{Messages: first.Messages}, patAddr)
	ics, record := read(mail)
	if strings.Contains(ics, "bob") || strings.Count(ics, "ATTENDEE") != 1 || !strings.Contains(ics, "ATTENDEE;PARTSTAT=NEEDS-ACTION;ROLE=REQ-PARTICIPANT;RSVP=TRUE:mailto:"+patAddr) {
		t.Fatalf("the mail:\n%s", ics)
	}
	out, code := calpart.CheckOutgoing(t.Context(), []byte(ics), "REQUEST", "alice@acme.example", patAddr)
	if code != calpart.None {
		t.Fatalf("KyPost refuses it: %s", code)
	}
	if subject, text := out.Text(false); record != "" || subject != shown.Subject || text != shown.Text {
		t.Fatalf("KyPost writes %q %q, shown %q %q", subject, text, shown.Subject, shown.Text)
	}
	if g, _ := Guests(alice.copy.Base, alice.copy.State); len(g) != 2 || g[1].Address != patAddr || g[1].Told != skeleton.ToldOutside || g[0].Told != skeleton.ToldInside {
		t.Fatalf("guests: %+v", g)
	}
	bob.take(bob.open(msgTo(t, first, "bob")))

	// The yes was to those words: another time is another mail, now as a change.
	moved := edited(alice.copy.Base, later)
	if again := alice.plan(moved, both, patAddr); len(again.Mail) != 1 || len(again.Messages) != 0 || again.Mail[0].Text == shown.Text {
		t.Fatalf("a changed event went out unseen: %+v", again)
	}
	second, shown := alice.approved(moved, both, patAddr)
	ics, record = read(only(t, &Plan{Messages: second.Messages}, patAddr))
	out, _ = calpart.CheckOutgoing(t.Context(), []byte(ics), "REQUEST", "alice@acme.example", patAddr)
	if subject, text := out.Text(true); record != "changed" || subject != shown.Subject || text != shown.Text {
		t.Fatalf("the change, %q: KyPost writes %q, shown %q", record, subject, shown.Subject)
	}
	off, shown := alice.approved(alice.copy.Base, both)
	end := only(t, &Plan{Messages: off.Messages}, patAddr)
	if end.Method != itip.MethodCancel || shown.WasInside {
		t.Fatalf("pat isn't invited any more: %+v", end)
	}
	if ics, _ = read(end); !strings.Contains(ics, "STATUS:CANCELLED") {
		t.Fatalf("the cancellation:\n%s", ics)
	}
}

// The yes is to the attached event as well, which can say more than the text: the text names only some of many
// dates. What it never shows isn't sent.
func TestApprovalCoversTheWholeMail(t *testing.T) {
	alice, _, read := withPat(t)
	without := func(uid string, last int) []byte {
		var days []string
		for day := 11; day < 22; day++ {
			days = append(days, fmt.Sprintf("202612%dT090000Z", day))
		}
		days = append(days, fmt.Sprintf("202612%dT090000Z", last))
		return lunch("uid-lunch=>"+uid, "SEQUENCE:0=>SEQUENCE:0\r\nTRANSP:TRANSPARENT\r\nRRULE:FREQ=DAILY\r\nEXDATE:"+strings.Join(days, ","))
	}
	shown := alice.plan(without("uid-lunch", 23), patAddr).Mail
	alice.env.Approved = shown
	again := alice.plan(without("uid-lunch", 24), patAddr)
	if len(again.Messages) != 0 || len(again.Mail) != 1 || again.Mail[0].Text != shown[0].Text || again.Mail[0].Event == shown[0].Event {
		t.Fatalf("another date went out unseen: %+v", again)
	}
	// A new event gets another UID each time it is planned, and the time goes on.
	alice.env.Now = func() time.Time { return tNow.Add(time.Minute) }
	sent := alice.plan(without("uid-other", 23), patAddr)
	if len(sent.Messages) != 1 {
		t.Fatalf("the mail that was shown: %+v", sent)
	}
	if ics, _ := read(sent.Messages[0]); strings.Contains(ics, "TRANSP") || !strings.Contains(ics, "UID:uid-other") || !strings.Contains(ics, "20261223T090000Z") {
		t.Fatalf("the mail:\n%s", ics)
	}
}

// Nobody of the organization gets mail, whatever the server calls them, and nobody the server doesn't
// call outside. What was encrypted until now says so before it is mailed.
func TestNoMailToColleagues(t *testing.T) {
	alice, _, _ := withPat(t)
	alice.env.Outside = []string{"bob@acme.example"}
	if r := alice.env.Classify("mailto:bob@acme.example"); r.Class != Internal {
		t.Fatalf("bob, called outside by the server: %+v", r)
	}
	if r := alice.env.Classify("mailto:dora@acme.example"); r.Class != Unenrolled {
		t.Fatalf("a colleague without a key: %+v", r)
	}
	plan := alice.keep(alice.plan(lunch(), patAddr), nil, "")
	if len(plan.Messages) != 1 || plan.Messages[0].Kind != KindSkeletonOnly {
		t.Fatalf("somebody nobody calls outside: %+v", plan.Messages)
	}
	alice.env.Outside = []string{patAddr}
	if _, shown := alice.approved(edited(alice.copy.Base, later), patAddr); !shown.WasInside {
		t.Fatalf("mail to somebody told inside before: %+v", shown)
	}
}

func TestEventsThatCantBeMailed(t *testing.T) {
	alice, _, _ := withPat(t)
	for name, c := range map[string]struct {
		ics  []byte
		want error
	}{
		"a time without a zone": {lunch("DTSTART:20261210T090000Z=>DTSTART:20261210T090000", "DTEND:20261210T100000Z=>DTEND:20261210T100000"), ErrNotMailable},
		"too long a text":       {lunch("DESCRIPTION:agenda=>DESCRIPTION:" + strings.Repeat("a", calpart.MaxOutgoing)), ErrTextTooLong},
	} {
		if plan, err := alice.env.PlanGuests(GuestEdit{New: c.ics, Guests: []string{patAddr}}); !errors.Is(err, c.want) {
			t.Errorf("%s: %+v, %v", name, plan, err)
		}
	}
	// A build without a key for KyPost shows the mail but sends nothing.
	alice.env.KyPost = nil
	alice.env.Approved = alice.plan(lunch(), patAddr).Mail
	if plan, err := alice.env.PlanGuests(GuestEdit{New: lunch(), Guests: []string{patAddr}}); !errors.Is(err, ErrNoMail) {
		t.Fatalf("no key: %+v, %v", plan, err)
	}
}

// An answer goes by mail to an organizer who invited by mail, never to one whose invitation was signed.
func TestAnswerToAnOrganizerOutside(t *testing.T) {
	_, bob, read := withPat(t)
	object := event(patAddr, "uid-pat", 3, "agenda", "bob@acme.example", "carol@acme.example")
	st := skeleton.State{}
	in := st.Instance("")
	in.Unsigned = &skeleton.Message{MessageID: mailEvent + "1", Method: itip.MethodRequest, Pair: skeleton.Pair{Sequence: 3, DTStamp: tNow}}
	plan, err := bob.env.PlanAnswer(AnswerEdit{Object: object, State: st, Answer: "ACCEPTED"})
	if err != nil || len(plan.Messages) != 1 {
		t.Fatalf("the answer: %+v, %v", plan, err)
	}
	ics, _ := read(plan.Messages[0])
	if out, code := calpart.CheckOutgoing(t.Context(), []byte(ics), "REPLY", "bob@acme.example", patAddr); code != calpart.None || out.UID != "uid-pat" || !strings.Contains(ics, "SEQUENCE:3\r\n") ||
		!strings.Contains(ics, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:bob@acme.example") || strings.Contains(ics, "carol") || strings.Contains(ics, "agenda") {
		t.Fatalf("the reply, %s:\n%s", code, ics)
	}
	st = plan.State.Clone()
	st.Instance("").Unsigned.MessageID = "from-a-colleague"
	if plan, err := bob.env.PlanAnswer(AnswerEdit{Object: plan.Object, State: st, Answer: "DECLINED"}); err != nil || len(plan.Refused) != 1 || len(plan.Messages) != 0 {
		t.Fatalf("an answer to somebody who left: %+v, %v", plan, err)
	}
}
