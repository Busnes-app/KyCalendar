package clientitip

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/xwing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// P5 (bold): an inbox envelope the server places in a calendar the recipient doesn't own, or in
// an owned, shared calendar that isn't the pinned default and holds no copy, is neither folded
// nor uploaded under its key, and alerts; one in a pinned default calendar an assistant holds is
// folded, and an organizer's update reaches the calendar its pin store's event-calendar entry
// records for its (ORGANIZER, UID); (bold) a stub with the same UID and ORGANIZER that a
// co-holder writes into a shared owned calendar doesn't make that calendar a fold target.
func TestFoldTarget(t *testing.T) {
	alice := enroll(t, "alice", "alice@acme.example", tOrg, false)
	bob := enroll(t, "bob", "bob@acme.example", tOrg, false)
	asst := enroll(t, "asst", "asst@acme.example", tOrg, false)
	o := newOrg(t, alice, bob, asst)
	bobPins := pins(t, bob, []*person{alice, asst})

	// Bob owns "cal-shared" and shares it with his assistant.
	gr, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: bob.dev, CalendarID: "cal-shared", Owner: "bob", TargetKind: "account", TargetID: "asst", Role: "editor"})
	if err != nil {
		t.Fatal(err)
	}
	grants := contentkey.VerifyGrants(tOrg, contentkey.Grants{Calendar: "cal-shared", Owner: "bob", Dir: o.dir}, []contentkey.Record{gr})
	create, err := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{Dev: bob.dev, CalendarID: "cal-shared", Owner: "bob", Grants: grants, Dir: o.dir, Pins: bobPins})
	if err != nil {
		t.Fatal(err)
	}
	shared := contentkey.VerifyKeyChain(tOrg, contentkey.KeyChainIn{Scope: "calendar", ID: "cal-shared", Owner: "bob", Dir: o.dir, Authority: grants},
		[]contentkey.Record{create.Record})
	if len(shared.Heads) != 1 {
		t.Fatalf("shared chain: %v", shared.Refused)
	}
	personal := bob.verifyCalendar(t, o.dir)
	alices := alice.verifyCalendar(t, o.dir)
	// The server claims bob owns alice's calendar: record #1 isn't bob's.
	claimed := contentkey.VerifyKeyChain(tOrg, contentkey.KeyChainIn{Scope: "calendar", ID: "cal-alice", Owner: "bob", Dir: o.dir,
		Authority: contentkey.VerifyGrants(tOrg, contentkey.Grants{Calendar: "cal-alice", Owner: "bob", Dir: o.dir}, nil)},
		[]contentkey.Record{alice.res.PersonalCalendar.CreateRecord})

	e := o.env(bob, bobPins)
	for name, c := range map[string]struct {
		id    string
		chain *contentkey.KeyChain
	}{
		"a calendar bob doesn't own":             {"cal-alice", alices},
		"another calendar's chain":               {"cal-shared", personal},
		"a server-claimed owner":                 {"cal-alice", claimed},
		"an owned, shared, non-default calendar": {"cal-shared", shared},
	} {
		if err := e.FoldTarget(c.id, c.chain, "mailto:alice@acme.example", "uid-1"); !errors.Is(err, ErrNotFoldTarget) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Bob's own unshared calendar: sole holder.
	if err := e.FoldTarget("cal-bob", personal, "mailto:alice@acme.example", "uid-1"); err != nil {
		t.Fatalf("sole-holder calendar: %v", err)
	}
	// A co-holder's stub with the same UID changes nothing: the fold rule reads only verified
	// chains and the pin store, never what is stored in the calendar.
	if err := e.FoldTarget("cal-shared", shared, "mailto:alice@acme.example", "uid-1"); !errors.Is(err, ErrNotFoldTarget) {
		t.Fatalf("co-holder stub: %v", err)
	}
	// Bob pins cal-shared as his default (an executive whose assistant holds it): folded.
	e.Pins = pins(t, bob, []*person{alice, asst}, setPin(contentkey.PinDefaultCalendar, "cal-shared", "bob"))
	if err := e.FoldTarget("cal-shared", shared, "mailto:alice@acme.example", "uid-1"); err != nil {
		t.Fatalf("pinned shared default: %v", err)
	}
	// Bob moved alice's uid-2 to cal-shared: its updates fold there, and no other UID's do.
	e.Pins = pins(t, bob, []*person{alice, asst}, setPin(contentkey.PinEventCalendar, "cal-shared", "alice", "uid-2"))
	if err := e.FoldTarget("cal-shared", shared, "mailto:alice@acme.example", "uid-2"); err != nil {
		t.Fatalf("event-calendar entry: %v", err)
	}
	if err := e.FoldTarget("cal-shared", shared, "mailto:alice@acme.example", "uid-3"); !errors.Is(err, ErrNotFoldTarget) {
		t.Fatalf("another UID: %v", err)
	}
	// A pin never makes a calendar bob doesn't own a target, even one the server claims he owns.
	e.Pins = pins(t, bob, []*person{alice, asst}, setPin(contentkey.PinDefaultCalendar, "cal-alice", "bob"),
		setPin(contentkey.PinEventCalendar, "cal-alice", "alice", "uid-2"))
	for name, c := range map[string]*contentkey.KeyChain{"alice's calendar": alices, "a server-claimed owner": claimed} {
		if err := e.FoldTarget("cal-alice", c, "mailto:alice@acme.example", "uid-2"); !errors.Is(err, ErrNotFoldTarget) {
			t.Errorf("%s pinned as default and event calendar: %v", name, err)
		}
	}
}

// P5 (bold): a reply's COMMENT never appears in a part or base of a shared calendar. It is
// sealed to the organizer's inbox key, and its opened text goes to the organizer's own store.
func TestReplyComment(t *testing.T) {
	f := newTwo(t)
	v0 := event("alice@acme.example", "uid-1", 0, "agenda", "bob@acme.example")
	got, err := f.eb.Receive(inbound(only(t, mustPlan(t, f.ea, Edit{New: v0}), "bob@acme.example")), Copy{})
	if err != nil {
		t.Fatal(err)
	}
	f.eb.Now = func() time.Time { return tNow.Add(time.Minute) }
	answered := bytes.Replace(v0, []byte("PARTSTAT=NEEDS-ACTION"), []byte("PARTSTAT=ACCEPTED"), 1)
	answered = bytes.Replace(answered, []byte("END:VEVENT"), []byte("COMMENT:MARKER-7f3a I'll bring the layoffs list\r\nEND:VEVENT"), 1)
	p := mustPlan(t, f.eb, Edit{Old: v0, New: answered, State: got.State})
	m := only(t, p, "alice@acme.example")
	if m.Kind != KindReply || m.Sealed == nil {
		t.Fatalf("reply: kind %d", m.Kind)
	}
	noMarker(t, m) // the skeleton, record and ciphertext carry no comment text
	r, err := f.ea.ReceiveReply(ReplyIn{Record: m.Record, Comment: m.Sealed, Skeleton: m.Skeleton, Attendee: "bob@acme.example"},
		Copy{Base: v0})
	if err != nil || r.Signer != "bob" || r.Flagged || r.Outcome != skeleton.Apply || !bytes.Contains(r.Comment, []byte("layoffs list")) {
		t.Fatalf("signed reply: %+v, %v", r, err)
	}
	// The organizer's copy folds the reply's skeleton (PARTSTAT only): no comment in the base.
	_, base, _ := skeleton.SplitV2(v0, skeleton.Holder)
	plain, _ := skeleton.EncodeBase(base, 0)
	_, folded, _, err := skeleton.FoldV2(m.Skeleton, []skeleton.LayerV2{{Layer: skeleton.Layer{Seq: 1, Base: true, Plaintext: plain}}}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(folded, []byte("bring the")) || bytes.Contains(folded, []byte("COMMENT")) {
		t.Fatal("the comment reached the calendar's base")
	}
	t.Run("a signed PARTSTAT the skeleton contradicts is flagged", func(t *testing.T) {
		sk := bytes.Replace(m.Skeleton, []byte("PARTSTAT=ACCEPTED"), []byte("PARTSTAT=DECLINED"), 1)
		r, err := f.ea.ReceiveReply(ReplyIn{Record: m.Record, Skeleton: sk, Attendee: "bob@acme.example"}, Copy{Base: v0})
		if err != nil || !r.Flagged {
			t.Fatalf("tampered PARTSTAT: %+v, %v", r, err)
		}
	})
	t.Run("an RSVP-card answer is unsigned and not flagged", func(t *testing.T) {
		r, err := f.ea.ReceiveReply(ReplyIn{Skeleton: m.Skeleton, Attendee: "bob@acme.example"}, Copy{Base: v0})
		if err != nil || r.Signer != "" || r.Flagged || r.Comment != nil {
			t.Fatalf("answered from mail: %+v, %v", r, err)
		}
	})
	t.Run("a reply for an address the copy lacks is refused", func(t *testing.T) {
		if _, err := f.ea.ReceiveReply(ReplyIn{Skeleton: bytes.ReplaceAll(m.Skeleton, []byte("bob@"), []byte("eve@")), Attendee: "eve@acme.example"},
			Copy{Base: v0}); err == nil {
			t.Fatal("a REPLY added an ATTENDEE")
		}
	})
	t.Run("a web session's reply stays unsigned", func(t *testing.T) {
		web := *f.eb
		web.Device = nil
		wm := only(t, mustPlan(t, &web, Edit{Old: v0, New: answered, State: got.State}), "alice@acme.example")
		if r, _ := contentkey.DecodeRecord(wm.Record); len(r.Sigs) != 0 {
			t.Fatal("a web session signed a reply")
		}
	})
}

// EE10: external mail is sealed to the newest pinned sending key, bound to its sender,
// recipient, method and message ID; with no valid pinned key nothing is sent.
func TestExternalMailSealedToPinnedKey(t *testing.T) {
	f := newTwo(t)
	kp := newTestKyPost(t, tCell, tNow)
	f.ea.KyPost = kp.pins
	v0 := event("alice@acme.example", "uid-1", 0, "agenda", "pat@partner.example")
	m := only(t, mustPlan(t, f.ea, Edit{New: v0}), "pat@partner.example")
	if m.Kind != KindKyPost || m.KyPost.KeyVersion != kp.nextV || m.Skeleton != nil || m.Record != nil {
		t.Fatalf("external: %+v", m)
	}
	noMarker(t, m)
	want := contentkey.KyPostMail{Cell: tCell, Org: tOrg, SenderAccount: "alice", Sender: "alice@acme.example",
		Recipient: "pat@partner.example", Class: contentkey.ClassOutside, Method: "REQUEST", MessageID: m.MessageID, KeyVersion: kp.nextV,
		Expires: uint64(tNow.Add(contentkey.KyPostMailTTL).Unix())}
	if *m.KyPost != want {
		t.Fatalf("mail AAD fields %+v", *m.KyPost)
	}
	priv := xwingPriv(t, kp.next)
	imip, err := xwing.Open(priv, []byte("kycalendar/e2ee/v3/kypost-mail"), want.AAD(), m.Sealed)
	if err != nil || !bytes.Contains(imip, []byte("METHOD:REQUEST")) || !bytes.Contains(imip, []byte("MARKER-7f3a")) {
		t.Fatalf("KyPost opens: %v", err)
	}
	other := want
	other.Recipient = "eve@partner.example"
	if _, err := xwing.Open(priv, []byte("kycalendar/e2ee/v3/kypost-mail"), other.AAD(), m.Sealed); err == nil {
		t.Fatal("the mail opens for another recipient")
	}
	// The next key expires: the current one is used; both expired: nothing is sent.
	f.ea.Now = func() time.Time { return tNow.Add(2 * time.Hour) }
	if m := mustPlan(t, f.ea, Edit{New: v0}); len(m.Messages) != 1 || m.Messages[0].KyPost.KeyVersion != kp.nextV {
		t.Fatal("next key not used while valid")
	}
	f.ea.Now = func() time.Time { return tNow.Add(31 * 24 * time.Hour) }
	p := mustPlan(t, f.ea, Edit{New: v0})
	if len(p.Messages) != 0 || len(p.Refused) != 1 || !strings.Contains(p.Refused[0], "pat@") {
		t.Fatalf("expired keys: %d messages, refused %v", len(p.Messages), p.Refused)
	}
	// An unreleased build pins nothing: no external mail at all.
	f.ea.KyPost, f.ea.Now = nil, func() time.Time { return tNow }
	if p := mustPlan(t, f.ea, Edit{New: v0}); len(p.Messages) != 0 {
		t.Fatal("the committed pin file pinned a sending key")
	}
}

func xwingPriv(t *testing.T, k *contentkey.KeyPair) xwing.PrivateKey {
	t.Helper()
	p, err := xwing.FromSeed(k.Seed())
	if err != nil {
		t.Fatal(err)
	}
	return p
}
