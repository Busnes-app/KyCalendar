package clientitip

import (
	"bytes"
	"errors"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// enrollWeb enrolls id the way hosted Calendar does: one keyring-held web-keyring device that
// every browser of the account unwraps, and no identity key after enrollment.
func enrollWeb(t *testing.T, id, email string) *person {
	t.Helper()
	identity, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	sign, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	slot, _ := contentkey.NewKeyPair()
	device, _ := contentkey.NewKeyPair()
	in := contentkey.WebEnrollmentInput{Org: tOrg, Account: id, Email: email, CalendarID: "cal-" + id, TaskListID: "tasks-" + id,
		Device:     contentkey.Device{ID: "web-" + id, Kind: contentkey.ClientWebKeyring, XWing: device.PublicKey(), Signing: sign.Public().Bytes()},
		SlotPublic: slot.PublicKey(), Wrapped: []byte{1}}
	b, err := contentkey.BuildWebEnrollment(in, identity)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := contentkey.DecodeRecord(b.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	dev, err := contentkey.DecodeRecord(b.Device)
	if err != nil {
		t.Fatal(err)
	}
	aw, err := contentkey.DecodeRecord(b.AccountWrapRecord)
	if err != nil {
		t.Fatal(err)
	}
	bc := contentkey.VerifyBundles(tOrg, id, []contentkey.Record{bundle})
	dc := contentkey.VerifyDeviceChain(tOrg, id, bc.Identities, []contentkey.Record{dev})
	if len(bc.Heads) != 1 || len(dc.Heads) != 1 {
		t.Fatalf("enroll %s: chains don't verify", id)
	}
	acct := &contentkey.Account{Bundles: bc, Devices: dc}
	account, err := contentkey.OpenAccountFromSlotV2(tOrg, id, slot, contentkey.SlotKeyring, "keyring", aw, b.AccountWrap, true, acct)
	if err != nil {
		t.Fatal(err)
	}
	inbox, err := contentkey.OpenInboxKeyV2(tOrg, id, 1, 1, account, b.InboxWrap, acct)
	if err != nil {
		t.Fatal(err)
	}
	return &person{id: id, email: email, acct: acct, dev: &contentkey.VerifiedDevice{Org: tOrg, Account: id, Email: email,
		DeviceID: in.Device.ID, ClientKind: contentkey.ClientWebKeyring, DeviceXWing: device, DeviceSign: sign,
		AccountVer: 1, AccountKey: account, InboxVer: 1, InboxKey: inbox}}
}

// Q9 = no (spec §2.4): a skeleton-only message the web-keyring signer sends is never completed.
// It keeps no Pending, refuses to complete, and a recipient refuses a completion it signed, so a
// second browser holding the same keys can't complete it either. The user re-sends instead.
func TestWebKeyringNeverCompletes(t *testing.T) {
	alice := enrollWeb(t, "alice", "alice@acme.example")
	o := newOrg(t, alice)
	o.setDomains(t, "acme.example")
	ea := o.env(alice, pins(t, alice, nil))
	v0 := event("alice@acme.example", "uid-1", 0, "agenda", "bob@acme.example")
	plan := mustPlan(t, ea, Edit{New: v0})
	msg := only(t, plan, "bob@acme.example")
	if msg.Kind != KindSkeletonOnly || len(plan.Pending) != 0 {
		t.Fatalf("web-keyring skeleton-only send: kind %d, %d pending", msg.Kind, len(plan.Pending))
	}
	if a := instance(plan.State, "").Awaiting; len(a) != 1 || a[0].MessageID != msg.MessageID {
		t.Fatalf("awaiting %+v", a)
	}

	bob := enroll(t, "bob", "bob@acme.example", tOrg, false)
	o.dir["bob"] = bob.acct
	ea.Pins = pins(t, alice, []*person{bob})
	eb := o.env(bob, pins(t, bob, []*person{alice}))
	filed, err := eb.Receive(inbound(msg), Copy{})
	if err != nil || filed.Signer != "alice" || filed.Outcome != skeleton.Apply {
		t.Fatalf("bob files the web-signed skeleton-only message: %+v, %v", filed, err)
	}

	// The record a verified device would have kept: the web signer still refuses to complete it.
	p := Pending{DeviceID: alice.dev.DeviceID, Recipient: "bob", RecipientAddress: "mailto:bob@acme.example",
		MessageID: msg.MessageID, Method: msg.Method, UID: "uid-1", Pair: msg.Pair, Skeleton: msg.Skeleton,
		SkeletonHash: contentkey.SkeletonHash(msg.Skeleton), Content: v0, Object: v0}
	if _, err := ea.Complete(p, v0, plan.State); !errors.Is(err, ErrNeedsApproval) {
		t.Fatalf("web-keyring completion: %v", err)
	}

	// Another browser bypasses Complete and signs a completion with the shared device key.
	forged, err := ea.envelope(ea.Classify("mailto:bob@acme.example"), p.Method, p.UID, "", p.Pair, p.Skeleton, p.Content, p.MessageID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eb.Receive(inbound(*forged), Copy{Base: v0, State: filed.State}); !errors.Is(err, ErrCompletion) {
		t.Fatalf("bob accepted a web-keyring completion: %v", err)
	}

	// After the user approves the current object, the web signer sends it as a new message.
	re, err := ea.Resend(v0, plan.State, Approval{Object: v0}, []string{"bob@acme.example"})
	if err != nil {
		t.Fatal(err)
	}
	sent := only(t, re, "bob@acme.example")
	if sent.MessageID == msg.MessageID {
		t.Fatal("the re-send reused the skeleton-only message's ID")
	}
	got, err := eb.Receive(inbound(sent), Copy{Base: v0, State: filed.State})
	if err != nil || got.Completion || got.Outcome != skeleton.Apply || got.Signer != "alice" || !bytes.Contains(got.Content, []byte("MARKER-7f3a")) {
		t.Fatalf("approved re-send: %+v, %v", got, err)
	}
	if len(re.Pending) != 0 {
		t.Fatalf("re-send kept %d pending", len(re.Pending))
	}
}
