package clientitip

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// two is a fixture org with organizer alice and enrolled attendee bob, each pinning the other.
type two struct {
	o          *org
	alice, bob *person
	ea, eb     *Env
}

func newTwo(t *testing.T) *two {
	t.Helper()
	alice := enroll(t, "alice", "alice@acme.example", tOrg, false)
	bob := enroll(t, "bob", "bob@acme.example", tOrg, false)
	o := newOrg(t, alice, bob)
	o.setDomains(t, "acme.example")
	return &two{o: o, alice: alice, bob: bob,
		ea: o.env(alice, pins(t, alice, []*person{bob})), eb: o.env(bob, pins(t, bob, []*person{alice}))}
}

// P5: an envelope without the sender's valid signature is shown as untrusted, and an older
// envelope is ignored by a copy that holds a higher signed pair.
func TestEnvelopeSignatureAndOrder(t *testing.T) {
	f := newTwo(t)
	v0 := event("alice@acme.example", "uid-1", 0, "agenda", "bob@acme.example")
	p0 := mustPlan(t, f.ea, Edit{New: v0})
	m0 := only(t, p0, "bob@acme.example")
	if m0.Kind != KindEnvelope || m0.Sealed == nil {
		t.Fatalf("enrolled internal recipient: kind %d", m0.Kind)
	}
	noMarker(t, m0)
	got, err := f.eb.Receive(inbound(m0), Copy{})
	if err != nil || got.Signer != "alice" || got.Outcome != skeleton.Apply || !bytes.Contains(got.Content, []byte("MARKER-7f3a")) {
		t.Fatalf("signed invitation: %+v, %v", got, err)
	}
	if got.Source != skeleton.Signed("alice") {
		t.Fatalf("source %q", got.Source)
	}
	cp := Copy{Base: v0, State: got.State}

	f.ea.Now = func() time.Time { return tNow.Add(time.Hour) }
	v1 := event("alice@acme.example", "uid-1", 1, "moved", "bob@acme.example")
	m1 := only(t, mustPlan(t, f.ea, Edit{Old: v0, New: v1, State: p0.State}), "bob@acme.example")

	t.Run("unsigned is untrusted and changes nothing a signed message set", func(t *testing.T) {
		in := inbound(m1)
		in.Record = resign(t, m1.Record, devRef(f.alice), nil)
		r, err := f.eb.Receive(in, cp)
		if err != nil || r.Signer != "" || r.Outcome != skeleton.ShowBeside || r.Source != "mail" {
			t.Fatalf("unsigned: %+v, %v", r, err)
		}
		if s := instance(r.State, ""); !s.Signed.Pair.DTStamp.Equal(instance(cp.State, "").Signed.DTStamp) || s.Signed.Sequence != 0 {
			t.Fatal("an unsigned message moved the signed pair")
		}
	})
	t.Run("an unsigned envelope never names its own trust", func(t *testing.T) {
		// Anyone with bob's public inbox key (the server holding his inbox, say) can seal an
		// unsigned envelope: whatever provenance it claims, it is never Holder or a signed source,
		// and only the untrusted labels survive.
		rec, err := contentkey.DecodeRecord(m0.Record)
		if err != nil {
			t.Fatal(err)
		}
		to := f.ea.Classify("mailto:bob@acme.example")
		for claim, want := range map[string]skeleton.Source{"holder": "mail", "signed:alice": "mail",
			"client": "mail", "booking": "booking", "nonsense": "mail"} {
			env := contentkey.Envelope{Org: rec.Scope, SenderAccount: "alice", SenderBundleHash: rec.Fields[1],
				RecipientAccount: "bob", Method: "REQUEST", UID: "uid-1", Sequence: 0, DTStamp: string(rec.Field("DTSTAMP")),
				Provenance: claim, SkeletonHash: rec.Fields[11], MessageID: m0.MessageID}
			forged, sealed, err := contentkey.SealEnvelope(env, to.InboxVersion, to.InboxKey, got.Content)
			if err != nil {
				t.Fatal(err)
			}
			in := inbound(m0)
			in.Record, in.Sealed = forged.Encode(), sealed
			r, err := f.eb.Receive(in, Copy{})
			if err != nil {
				t.Fatalf("claimed %q: %v", claim, err)
			}
			if r.Signer != "" || r.Source != want || r.Outcome != skeleton.Apply {
				t.Fatalf("claimed %q: source %q, signer %q, outcome %d", claim, r.Source, r.Signer, r.Outcome)
			}
		}
	})
	t.Run("a signature that doesn't verify is untrusted", func(t *testing.T) {
		r, err := contentkey.DecodeRecord(bytes.Clone(m1.Record))
		if err != nil {
			t.Fatal(err)
		}
		r.Sigs[0].Sig[len(r.Sigs[0].Sig)-1] ^= 1
		in := inbound(m1)
		in.Record = r.Encode()
		if got, err := f.eb.Receive(in, cp); err != nil || got.Signer != "" || got.Outcome == skeleton.Apply {
			t.Fatalf("bad signature: %+v, %v", got, err)
		}
	})
	t.Run("a non-organizer's valid signature never moves the event", func(t *testing.T) {
		mallory := enroll(t, "mallory", "mallory@acme.example", tOrg, false)
		f.o.dir["mallory"] = mallory.acct
		defer delete(f.o.dir, "mallory")
		em := f.o.env(mallory, pins(t, mallory, []*person{f.bob}))
		raw := strings.Replace(string(event("alice@acme.example", "uid-1", 5, "x", "bob@acme.example")), "VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:CANCEL\r\n", 1)
		sk, base, _ := skeleton.SplitV2([]byte(raw), skeleton.Signed("mallory"))
		content, _ := skeleton.EncodeBase(base, 0)
		pair := skeleton.Pair{Sequence: 5, DTStamp: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)}
		forged, err := em.envelope(em.Classify("mailto:bob@acme.example"), "CANCEL", "uid-1", "", pair, sk, content, "")
		if err != nil {
			t.Fatal(err)
		}
		if r, err := f.eb.Receive(inbound(*forged), cp); err != nil || r.Signer != "" || r.Outcome == skeleton.Apply {
			t.Fatalf("mallory's CANCEL moved alice's event: %+v, %v", r, err)
		}
	})
	r1, err := f.eb.Receive(inbound(m1), cp)
	if err != nil || r1.Outcome != skeleton.Apply {
		t.Fatalf("signed update: %+v, %v", r1, err)
	}
	t.Run("an older envelope is ignored", func(t *testing.T) {
		r, err := f.eb.Receive(inbound(m0), Copy{Base: v1, State: r1.State})
		if err != nil || r.Outcome != skeleton.Ignore || r.Content != nil {
			t.Fatalf("older envelope: %+v, %v", r, err)
		}
	})
	t.Run("tampered skeleton or another recipient is refused", func(t *testing.T) {
		in := inbound(m1)
		in.Skeleton = bytes.Replace(in.Skeleton, []byte("20261210T090000Z"), []byte("20261211T090000Z"), 1)
		if _, err := f.eb.Receive(in, cp); !errors.Is(err, ErrEnvelope) {
			t.Fatalf("tampered skeleton: %v", err)
		}
		if _, err := f.ea.Receive(inbound(m1), cp); !errors.Is(err, ErrEnvelope) {
			t.Fatalf("another recipient's envelope: %v", err)
		}
	})
}

// P5: sealed inbound iTIP from KyPost is shown as untrusted and doesn't cancel an event a signed
// organizer message set, and an external organizer's CANCEL by mail cancels its own invitation.
func TestMailIsUntrusted(t *testing.T) {
	f := newTwo(t)
	b, _ := f.bob.acct.Bundles.Head()
	mail := func(org, uid string, seq uint64, method string) Inbound {
		t.Helper()
		cal := strings.Replace(string(event(org, uid, int(seq), "x", "bob@acme.example")), "VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:"+method+"\r\n", 1)
		cal = strings.Replace(cal, "DTSTAMP:20261201T080000Z", "DTSTAMP:20261205T080000Z", 1)
		sk, base, err := skeleton.SplitV2([]byte(cal), "mail")
		if err != nil {
			t.Fatal(err)
		}
		content, _ := skeleton.EncodeBase(base, 0)
		env := contentkey.Envelope{Org: tOrg, RecipientAccount: "bob", Method: method, UID: uid, Sequence: seq,
			DTStamp: "20261205T080000Z", Provenance: "mail", SkeletonHash: contentkey.SkeletonHash(sk), MessageID: "kypost-" + uid}
		rec, ct, err := contentkey.SealEnvelope(env, b.FieldInt("inbox key version"), b.Field("inbox public key"), content)
		if err != nil {
			t.Fatal(err)
		}
		return Inbound{Record: rec.Encode(), Sealed: ct, Skeleton: sk}
	}
	// A signed invitation from alice; then a CANCEL by mail claiming alice as ORGANIZER.
	v0 := event("alice@acme.example", "uid-1", 0, "x", "bob@acme.example")
	got, err := f.eb.Receive(inbound(only(t, mustPlan(t, f.ea, Edit{New: v0}), "bob@acme.example")), Copy{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.eb.Receive(mail("alice@acme.example", "uid-1", 9, "CANCEL"), Copy{Base: v0, State: got.State})
	if err != nil || r.Signer != "" || r.Outcome != skeleton.ShowBeside || r.Source != "mail" {
		t.Fatalf("mail CANCEL of a signed event: %+v, %v", r, err)
	}
	// An external organizer's invitation and CANCEL, both by mail.
	ext := event("pat@partner.example", "uid-ext", 0, "x", "bob@acme.example")
	r0, err := f.eb.Receive(mail("pat@partner.example", "uid-ext", 0, "REQUEST"), Copy{})
	if err != nil || r0.Outcome != skeleton.Apply || r0.Signer != "" {
		t.Fatalf("external invitation: %+v, %v", r0, err)
	}
	rc, err := f.eb.Receive(mail("pat@partner.example", "uid-ext", 1, "CANCEL"), Copy{Base: ext, State: r0.State})
	if err != nil || rc.Outcome != skeleton.Apply {
		t.Fatalf("external organizer's CANCEL: %+v, %v", rc, err)
	}
}

// P5 (bold): after the server adds an attendee to a skeleton, editing the event's description
// sends that attendee no invitation until the user explicitly approves them.
func TestServerAddedAttendeeNeedsApproval(t *testing.T) {
	f := newTwo(t)
	carol := enroll(t, "carol", "carol@acme.example", tOrg, false)
	f.o.dir["carol"] = carol.acct
	f.ea.Pins = pins(t, f.alice, []*person{f.bob, carol})
	v0 := event("alice@acme.example", "uid-1", 0, "agenda", "bob@acme.example")
	sk, base, err := skeleton.SplitV2(v0, skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := skeleton.EncodeBase(base, 0)
	// The server writes carol into the stored skeleton.
	tampered := bytes.Replace(sk, []byte("END:VEVENT"), []byte("ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:carol@acme.example\r\nEND:VEVENT"), 1)
	merged, err := skeleton.MergeV2(tampered, []skeleton.LayerV2{{Layer: skeleton.Layer{Seq: 1, Base: true, Plaintext: plain}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var flagged []string
	for _, fl := range merged.Flags {
		if fl.Kind == "unexplained-address" {
			flagged = append(flagged, fl.Address)
		}
	}
	if len(flagged) != 1 || flagged[0] != "mailto:carol@acme.example" {
		t.Fatalf("flags: %+v", merged.Flags)
	}
	edited := bytes.Replace(merged.ICal, []byte("agenda"), []byte("new agenda"), 1)
	p := mustPlan(t, f.ea, Edit{Old: merged.ICal, New: edited, Flagged: flagged})
	if len(to(p, "carol@acme.example")) != 0 || len(to(p, "bob@acme.example")) != 1 {
		t.Fatalf("server-added attendee invited: %d messages", len(p.Messages))
	}
	// Even an object that lists carol sends her nothing while she is flagged and not approved.
	withCarol := event("alice@acme.example", "uid-1", 0, "new agenda", "bob@acme.example", "carol@acme.example")
	if p := mustPlan(t, f.ea, Edit{Old: merged.ICal, New: withCarol, Flagged: flagged}); len(to(p, "carol@acme.example")) != 0 {
		t.Fatal("a flagged address was invited without approval")
	}
	p = mustPlan(t, f.ea, Edit{Old: merged.ICal, New: withCarol, Flagged: flagged, Approved: flagged})
	if len(to(p, "carol@acme.example")) != 1 {
		t.Fatal("the approved attendee got no invitation")
	}
}

// P5: dedupe keys (message IDs) are random, never derived from content.
func TestMessageIDsAreRandom(t *testing.T) {
	f := newTwo(t)
	v0 := event("alice@acme.example", "uid-1", 0, "agenda", "bob@acme.example")
	a := only(t, mustPlan(t, f.ea, Edit{New: v0}), "bob@acme.example")
	b := only(t, mustPlan(t, f.ea, Edit{New: v0}), "bob@acme.example")
	if a.MessageID == b.MessageID || len(a.MessageID) < 22 {
		t.Fatalf("message IDs %q and %q for the same content", a.MessageID, b.MessageID)
	}
}

// P5: an organizer update keeps the attendee's alarms after the client merges (a keep-alarms base).
func TestUpdateKeepsAttendeeAlarms(t *testing.T) {
	f := newTwo(t)
	v0 := event("alice@acme.example", "uid-1", 0, "agenda", "bob@acme.example")
	got, err := f.eb.Receive(inbound(only(t, mustPlan(t, f.ea, Edit{New: v0}), "bob@acme.example")), Copy{})
	if err != nil {
		t.Fatal(err)
	}
	// Bob's copy: the invitation folded, plus his own alarm.
	withAlarm := bytes.Replace(v0, []byte("END:VEVENT"), []byte("BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:bob's reminder\r\nTRIGGER:-PT15M\r\nEND:VALARM\r\nEND:VEVENT"), 1)
	_, own, _ := skeleton.SplitV2(withAlarm, skeleton.Holder)
	ownBase, _ := skeleton.EncodeBase(own, 0)
	f.ea.Now = func() time.Time { return tNow.Add(time.Hour) }
	v1 := event("alice@acme.example", "uid-1", 1, "moved", "bob@acme.example")
	m1 := only(t, mustPlan(t, f.ea, Edit{Old: v0, New: v1}), "bob@acme.example")
	r1, err := f.eb.Receive(inbound(m1), Copy{Base: v0, State: got.State})
	if err != nil || r1.Outcome != skeleton.Apply {
		t.Fatalf("update: %+v, %v", r1, err)
	}
	merged, err := skeleton.MergeV2(m1.Skeleton, []skeleton.LayerV2{
		{Layer: skeleton.Layer{Seq: 1, Base: true, Plaintext: ownBase}},
		{Layer: skeleton.Layer{Seq: 2, Base: true, KeepAlarms: true, Plaintext: r1.Content}, Source: r1.Source},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(merged.ICal, []byte("bob's reminder")) || !bytes.Contains(merged.ICal, []byte("moved")) {
		t.Fatalf("merged update lost the alarm or the update:\n%s", merged.ICal)
	}
}
