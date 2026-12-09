package clientitip

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// unenrolled is alice organizing for bob, who hasn't enrolled yet: bob has no bundle anywhere.
type unenrolled struct {
	o          *org
	alice, bob *person
	ea         *Env
	v0         []byte
	plan       *Plan
	msg        Message
}

func newUnenrolled(t *testing.T) *unenrolled {
	t.Helper()
	alice := enroll(t, "alice", "alice@acme.example", tOrg, false)
	o := newOrg(t, alice)
	o.setDomains(t, "acme.example")
	f := &unenrolled{o: o, alice: alice, ea: o.env(alice, pins(t, alice, nil))}
	f.ea.KyPost = newTestKyPost(t, tCell, tNow).pins
	f.v0 = event("alice@acme.example", "uid-1", 0, "agenda", "bob@acme.example")
	f.plan = mustPlan(t, f.ea, Edit{New: f.v0})
	f.msg = only(t, f.plan, "bob@acme.example")
	return f
}

// enrollBob enrolls bob and lets alice see and pin his bundle.
func (f *unenrolled) enrollBob(t *testing.T) *Env {
	t.Helper()
	f.bob = enroll(t, "bob", "bob@acme.example", tOrg, false)
	f.o.dir["bob"] = f.bob.acct
	f.ea.Pins = pins(t, f.alice, []*person{f.bob})
	return f.o.env(f.bob, pins(t, f.bob, []*person{f.alice}))
}

// P5 (bold): an internal recipient who hasn't enrolled gets a skeleton-only envelope, the content
// waits, and no external mail is sent; it is delivered after they enroll, as a completion that
// applies even when the recipient synced the skeleton first, and one with another skeleton hash
// is refused. And: a skeleton-only envelope is filed in the copy's signed or unsigned state, by
// its signature, at enrollment; a completion of a superseded skeleton-only message is refused.
func TestUnenrolledThenCompletion(t *testing.T) {
	f := newUnenrolled(t)
	if f.msg.Kind != KindSkeletonOnly || f.msg.Sealed != nil || len(f.plan.Messages) != 1 {
		t.Fatalf("unenrolled internal recipient: kind %d, %d messages", f.msg.Kind, len(f.plan.Messages))
	}
	noMarker(t, f.msg)
	in := instance(f.plan.State, "")
	if len(in.Awaiting) != 1 || in.Awaiting[0].MessageID != f.msg.MessageID || len(f.plan.Pending) != 1 {
		t.Fatalf("awaiting %+v, pending %d", in.Awaiting, len(f.plan.Pending))
	}
	// Before bob enrolls the laptop can't complete: he still has no key.
	if _, err := f.ea.Complete(f.plan.Pending[0], f.v0, f.plan.State); !errors.Is(err, ErrNotSetUp) {
		t.Fatalf("completion before enrollment: %v", err)
	}
	eb := f.enrollBob(t)
	// Bob's first client files the held skeleton-only envelope by its signature: signed.
	filed, err := eb.Receive(inbound(f.msg), Copy{})
	if err != nil || filed.Signer != "alice" || filed.Outcome != skeleton.Apply || filed.Content != nil {
		t.Fatalf("filing at enrollment: %+v, %v", filed, err)
	}
	if s := instance(filed.State, ""); s.Signed == nil || s.Signed.MessageID != f.msg.MessageID || s.Unsigned != nil {
		t.Fatalf("filed state: %+v", s)
	}
	t.Run("an unsigned skeleton-only envelope is filed as unsigned", func(t *testing.T) {
		in := inbound(f.msg)
		in.Record = resign(t, f.msg.Record, devRef(f.alice), nil)
		r, err := eb.Receive(in, Copy{})
		if err != nil || r.Signer != "" {
			t.Fatalf("unsigned filing: %+v, %v", r, err)
		}
		if s := instance(r.State, ""); s.Signed != nil || s.Unsigned == nil {
			t.Fatalf("unsigned filed as %+v", s)
		}
	})
	// The laptop completes from its own record.
	c, err := f.ea.Complete(f.plan.Pending[0], f.v0, f.plan.State)
	if err != nil || c.Kind != KindEnvelope || c.Sealed == nil {
		t.Fatalf("completion: %+v, %v", c, err)
	}
	got, err := eb.Receive(inbound(*c), Copy{Base: f.v0, State: filed.State})
	if err != nil || !got.Completion || !bytes.Contains(got.Content, []byte("MARKER-7f3a")) {
		t.Fatalf("completion after the skeleton synced: %+v, %v", got, err)
	}
	t.Run("a completion with another skeleton hash is refused", func(t *testing.T) {
		p := f.plan.Pending[0]
		other := bytes.Replace(p.Skeleton, []byte("20261210T090000Z"), []byte("20261210T093000Z"), 1)
		forged, err := f.ea.envelope(f.ea.Classify("mailto:bob@acme.example"), p.Method, p.UID, p.RecurrenceID, p.Pair, other, p.Content, p.MessageID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eb.Receive(inbound(*forged), Copy{Base: f.v0, State: filed.State}); !errors.Is(err, ErrCompletion) {
			t.Fatalf("completion with another skeleton hash: %v", err)
		}
	})
	t.Run("a completion of a superseded skeleton-only message is refused", func(t *testing.T) {
		f.ea.Now = func() time.Time { return tNow.Add(time.Hour) }
		defer func() { f.ea.Now = func() time.Time { return tNow } }()
		v1 := event("alice@acme.example", "uid-1", 1, "moved", "bob@acme.example")
		p1 := mustPlan(t, f.ea, Edit{Old: f.v0, New: v1, State: f.plan.State})
		r1, err := eb.Receive(inbound(only(t, p1, "bob@acme.example")), Copy{Base: f.v0, State: filed.State})
		if err != nil || r1.Outcome != skeleton.Apply {
			t.Fatalf("the update: %+v, %v", r1, err)
		}
		if _, err := eb.Receive(inbound(*c), Copy{Base: v1, State: r1.State}); !errors.Is(err, ErrCompletion) {
			t.Fatalf("completion of a superseded message: %v", err)
		}
		if _, err := f.ea.Complete(f.plan.Pending[0], v1, p1.State); !errors.Is(err, ErrNeedsApproval) {
			t.Fatalf("laptop completed a superseded message: %v", err)
		}
		if a := instance(p1.State, "").Awaiting; len(a) != 0 {
			t.Fatalf("a superseded skeleton-only message still awaits: %+v", a)
		}
	})
	t.Run("an unsigned completion is refused", func(t *testing.T) {
		in := inbound(*c)
		in.Record = resign(t, c.Record, devRef(f.alice), nil)
		if _, err := eb.Receive(in, Copy{Base: f.v0, State: filed.State}); !errors.Is(err, ErrCompletion) {
			t.Fatalf("unsigned completion: %v", err)
		}
	})
}

// P5 (bold): a skeleton-only invitation sent from the organizer's laptop is re-sent from their
// phone as a new message after the recipient enrolls, once the user approves the copy's current
// content and skeleton there. And (bold): pending content that web code or a co-holder writes
// into the organizer's copy is never signed by another device without the user's approval.
func TestPhoneResendsLaptopInvitation(t *testing.T) {
	f := newUnenrolled(t)
	phone := f.alice.addPhone(t)
	eb := f.enrollBob(t)
	filed, err := eb.Receive(inbound(f.msg), Copy{})
	if err != nil {
		t.Fatal(err)
	}
	ep := f.o.env(f.alice, f.ea.Pins)
	ep.Device = phone
	ep.Now = func() time.Time { return tNow.Add(time.Minute) }
	// The phone never completes the laptop's message, even holding the laptop's record.
	if _, err := ep.Complete(f.plan.Pending[0], f.v0, f.plan.State); !errors.Is(err, ErrNeedsApproval) {
		t.Fatalf("phone completed the laptop's message: %v", err)
	}
	// A co-holder wrote new content into the copy; the phone shows it and the user approves
	// exactly what is shown.
	current := bytes.Replace(f.v0, []byte("agenda"), []byte("agenda + co-holder notes"), 1)
	if _, err := ep.Resend(current, f.plan.State, Approval{Object: f.v0}, []string{"bob@acme.example"}); !errors.Is(err, ErrNeedsApproval) {
		t.Fatalf("re-sent content the user didn't approve: %v", err)
	}
	p, err := ep.Resend(current, f.plan.State, Approval{Object: current}, []string{"bob@acme.example"})
	if err != nil {
		t.Fatal(err)
	}
	m := only(t, p, "bob@acme.example")
	if m.Kind != KindEnvelope || len(p.Messages) != 1 {
		t.Fatalf("re-send: kind %d, %d messages", m.Kind, len(p.Messages))
	}
	r, err := eb.Receive(inbound(m), Copy{Base: f.v0, State: filed.State})
	if err != nil || r.Signer != "alice" || r.Outcome != skeleton.Apply || r.Completion || !bytes.Contains(r.Content, []byte("co-holder notes")) {
		t.Fatalf("phone's new message: %+v, %v", r, err)
	}
	rec, _ := contentkey.DecodeRecord(m.Record)
	if rec.Sigs[0].Signer.Version != phone.DeviceID || len(rec.Field("completes")) != 0 {
		t.Fatal("the re-send isn't a new message signed by the phone")
	}
}

// P5 (bold): a skeleton-only message an unverified web session sent is never completed; after the
// user approves the copy's current content and skeleton in a verified client, a new message goes,
// and changed content needs a fresh approval. One a verified device sent is completed only by
// that device, from its local record and while the copy's content, skeleton and pair match; (bold)
// content or a skeleton that a web session or co-holder writes after the skeleton-only message is
// never sent to its recipient signed, as a completion or a new message, without the user's
// approval.
func TestWebSessionAndChangedCopy(t *testing.T) {
	f := newUnenrolled(t)
	web := *f.ea
	web.Device = nil
	wp := mustPlan(t, &web, Edit{New: f.v0})
	wm := only(t, wp, "bob@acme.example")
	if wm.Kind != KindSkeletonOnly || len(wp.Pending) != 0 {
		t.Fatalf("web session: kind %d, %d local records", wm.Kind, len(wp.Pending))
	}
	if r, _ := contentkey.DecodeRecord(wm.Record); len(r.Sigs) != 0 {
		t.Fatal("a web session signed")
	}
	eb := f.enrollBob(t)
	if _, err := web.Complete(Pending{}, f.v0, wp.State); !errors.Is(err, ErrUnverified) {
		t.Fatalf("web completion: %v", err)
	}
	if _, err := web.Resend(f.v0, wp.State, Approval{Object: f.v0}, []string{"bob@acme.example"}); !errors.Is(err, ErrUnverified) {
		t.Fatalf("web re-send: %v", err)
	}
	// A verified device has no local record of the web session's message: it can only re-send.
	if _, err := f.ea.Complete(Pending{DeviceID: f.alice.dev.DeviceID, MessageID: wm.MessageID, Object: f.v0}, f.v0, wp.State); err == nil {
		t.Fatal("completed a web session's message")
	}
	p, err := f.ea.Resend(f.v0, wp.State, Approval{Object: f.v0}, []string{"bob@acme.example"})
	if err != nil || only(t, p, "bob@acme.example").Kind != KindEnvelope {
		t.Fatalf("approved re-send: %v", err)
	}
	changed := bytes.Replace(f.v0, []byte("agenda"), []byte("web-written agenda"), 1)
	if _, err := f.ea.Resend(changed, wp.State, Approval{Object: f.v0}, []string{"bob@acme.example"}); !errors.Is(err, ErrNeedsApproval) {
		t.Fatalf("changed content re-sent on an old approval: %v", err)
	}
	// The laptop's own message: after a co-holder changes the copy, or the skeleton moves, no
	// completion is signed.
	if _, err := f.ea.Complete(f.plan.Pending[0], changed, f.plan.State); !errors.Is(err, ErrNeedsApproval) {
		t.Fatalf("completion over changed content: %v", err)
	}
	moved := bytes.Replace(f.v0, []byte("20261210T090000Z"), []byte("20261210T110000Z"), 1)
	if _, err := f.ea.Complete(f.plan.Pending[0], moved, f.plan.State); !errors.Is(err, ErrNeedsApproval) {
		t.Fatalf("completion over a changed skeleton: %v", err)
	}
	c, err := f.ea.Complete(f.plan.Pending[0], f.v0, f.plan.State)
	if err != nil {
		t.Fatalf("unchanged copy: %v", err)
	}
	filed, _ := eb.Receive(inbound(f.msg), Copy{})
	if r, err := eb.Receive(inbound(*c), Copy{Base: f.v0, State: filed.State}); err != nil || !r.Completion {
		t.Fatalf("completion: %+v, %v", r, err)
	}
}
