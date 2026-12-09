package clientitip

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// KyPost's contract, section 4b (EE8, EE23): an invitation from outside that KyPost sealed at its
// edge opens only with this account's inbox key under the fields KyPost bound, is split by the
// client itself, is always shown as mail, and never changes what a signed message set.
func TestMailSealedAtKyPostEdge(t *testing.T) {
	f := newTwo(t)
	b, _ := f.bob.acct.Bundles.Head()
	seal := func(obj string, in contentkey.KyPostInbound) MailIn {
		t.Helper()
		ct, err := contentkey.SealKyPostInbound(b.Field("inbox public key"), in, []byte(obj))
		if err != nil {
			t.Fatal(err)
		}
		sk, _, err := skeleton.SplitV2([]byte(obj), "mail")
		if err != nil {
			t.Fatal(err)
		}
		return MailIn{Fields: in, Method: "REQUEST", Skeleton: sk, Sealed: ct}
	}
	fields := contentkey.KyPostInbound{Cell: tCell, Org: tOrg, Account: "bob", From: "pat@partner.example",
		EventID: "kypost-inbound-1", InboxKeyVersion: b.FieldInt("inbox key version")}
	withMethod := func(obj []byte, method string) string {
		return strings.Replace(string(obj), "VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:"+method+"\r\n", 1)
	}
	ext := withMethod(event("pat@partner.example", "uid-ext", 0, "agenda", "bob@acme.example"), "REQUEST")

	r, op, err := f.eb.ReceiveMail(seal(ext, fields), Copy{})
	if err != nil || r.Signer != "" || r.Source != "mail" || r.Outcome != skeleton.Apply || op.ServerDiffers ||
		!bytes.Contains(r.Content, []byte("MARKER-7f3a")) {
		t.Fatalf("mailed invitation: %+v %+v, %v", r, op, err)
	}

	// The external organizer's own CANCEL by mail cancels its own invitation.
	xc := withMethod(event("pat@partner.example", "uid-ext", 1, "agenda", "bob@acme.example"), "CANCEL")
	xc = strings.Replace(xc, "DTSTAMP:20261201T080000Z", "DTSTAMP:20261205T080000Z", 1)
	xin := seal(xc, fields)
	xin.Method = "CANCEL"
	xin.Fields.EventID = "kypost-inbound-x"
	xin = seal(xc, xin.Fields)
	xin.Method = "CANCEL"
	if r, _, err := f.eb.ReceiveMail(xin, Copy{Base: []byte(ext), State: r.State}); err != nil || r.Outcome != skeleton.Apply {
		t.Fatalf("external organizer's CANCEL: %+v, %v", r, err)
	}

	// A server that swaps the stored skeleton is caught: the client shows its own split.
	in := seal(ext, fields)
	in.Skeleton = bytes.Replace(in.Skeleton, []byte("DTSTART"), []byte("DTSTART;X-SERVER=1"), 1)
	if _, op, err := f.eb.ReceiveMail(in, Copy{}); err != nil || !op.ServerDiffers {
		t.Fatalf("server-changed skeleton: %+v, %v", op, err)
	}

	// Sealed for another account, or under fields the server changed: refused.
	in = seal(ext, fields)
	in.Fields.EventID = "kypost-inbound-2"
	if _, _, err := f.eb.ReceiveMail(in, Copy{}); !errors.Is(err, ErrEnvelope) {
		t.Fatalf("changed event ID: %v", err)
	}
	for name, ch := range map[string]func(*contentkey.KyPostInbound){
		"account": func(c *contentkey.KyPostInbound) { c.Account = "alice" },
		"org":     func(c *contentkey.KyPostInbound) { c.Org = "other" },
		"version": func(c *contentkey.KyPostInbound) { c.InboxKeyVersion += 7 },
	} {
		c := fields
		ch(&c)
		if _, _, err := f.eb.ReceiveMail(seal(ext, c), Copy{}); !errors.Is(err, ErrNotYours) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, _, err := f.ea.ReceiveMail(seal(ext, fields), Copy{}); !errors.Is(err, ErrNotYours) {
		t.Fatalf("alice opened bob's mail: %v", err)
	}

	// A mailed CANCEL claiming alice as ORGANIZER of her signed invitation is shown beside it.
	v0 := event("alice@acme.example", "uid-1", 0, "x", "bob@acme.example")
	got, err := f.eb.Receive(inbound(only(t, mustPlan(t, f.ea, Edit{New: v0}), "bob@acme.example")), Copy{})
	if err != nil {
		t.Fatal(err)
	}
	cancel := withMethod(event("alice@acme.example", "uid-1", 9, "x", "bob@acme.example"), "CANCEL")
	cancel = strings.Replace(cancel, "DTSTAMP:20261201T080000Z", "DTSTAMP:20261205T080000Z", 1)
	cin := seal(cancel, fields)
	cin.Method = "CANCEL"
	r, _, err = f.eb.ReceiveMail(cin, Copy{Base: v0, State: got.State})
	if err != nil || r.Signer != "" || r.Outcome != skeleton.ShowBeside {
		t.Fatalf("mail CANCEL of a signed event: %+v, %v", r, err)
	}
	// The method KyPost named must be the object's.
	cin.Method = "REQUEST"
	if _, _, err := f.eb.ReceiveMail(cin, Copy{Base: v0, State: got.State}); !errors.Is(err, ErrEnvelope) {
		t.Fatalf("method mismatch: %v", err)
	}
}
