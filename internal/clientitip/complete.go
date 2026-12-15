package clientitip

import (
	"bytes"
	"errors"
	"slices"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

var (
	// ErrNeedsApproval is a pending skeleton-only message this device may not complete: another
	// device or a web session sent it, this is the shared web-keyring signer, or the copy's
	// content, skeleton or pair moved since. It goes as a new message only after the user
	// approves the copy's current content and skeleton (EE8, EE23, Q9).
	ErrNeedsApproval = errors.New("clientitip: needs the user's approval of the copy's current content")
	// ErrNotSetUp is a recipient who still has no pinned inbox key.
	ErrNotSetUp = errors.New("clientitip: the recipient hasn't set up encryption")
	// ErrUnverified is an unverified web session: it signs nothing, so it completes and re-sends
	// nothing.
	ErrUnverified = errors.New("clientitip: needs a verified client")
)

// Complete sends the content of a skeleton-only message once its recipient's bundle appears
// (EE23). Only the verified device that sent it does, from its own local record p, and only
// while the copy's current merged object (object) is the one p was planned from and the copy's
// state still lists p as the latest awaiting message at its pair: so pending content a web
// session or co-holder wrote into the copy is never signed without approval.
func (e *Env) Complete(p Pending, object []byte, state skeleton.State) (*Message, error) {
	if e.Device == nil {
		return nil, ErrUnverified
	}
	if !e.completes() || p.DeviceID != e.Device.DeviceID || !bytes.Equal(object, p.Object) {
		return nil, ErrNeedsApproval
	}
	st := state.Clone()
	in := st.Instance(p.RecurrenceID)
	if in.Sent == nil || in.Sent.Sequence != p.Pair.Sequence || !in.Sent.DTStamp.Equal(p.Pair.DTStamp) {
		return nil, ErrNeedsApproval // the pair moved: a later message superseded it
	}
	if !slices.ContainsFunc(in.Awaiting, func(a skeleton.Awaiting) bool {
		return a.MessageID == p.MessageID && bytes.Equal(a.SkeletonHash, p.SkeletonHash)
	}) {
		return nil, ErrNeedsApproval
	}
	r := e.Classify(p.RecipientAddress)
	if r.Class != Internal {
		return nil, ErrNotSetUp
	}
	if p.Recipient != "" && p.Recipient != p.RecipientAddress && r.Account != p.Recipient {
		return nil, ErrNeedsApproval
	}
	return e.envelope(r, p.Method, p.UID, p.RecurrenceID, p.Pair, p.Skeleton, p.Content, p.MessageID)
}

// completes reports whether this client may complete its own skeleton-only messages. Every
// browser holds the same web-keyring signer, so none of them can be the sending device (Q9).
func (e *Env) completes() bool {
	return e.Device != nil && e.Device.ClientKind != contentkey.ClientWebKeyring
}

// Approval is the user's explicit approval, in a verified client, of the copy's current merged
// object: content and skeleton as shown.
type Approval struct{ Object []byte }

// Resend sends the copy's current object as a new message to recipients, once the user has
// approved exactly that object (EE8): any change after the approval needs a fresh one. It goes
// only to recipients the merged object still lists, and orders above everything sent before.
func (e *Env) Resend(object []byte, state skeleton.State, approved Approval, recipients []string) (*Plan, error) {
	if e.Device == nil {
		return nil, ErrUnverified
	}
	if !bytes.Equal(object, approved.Object) {
		return nil, ErrNeedsApproval
	}
	return e.PlanEdit(Edit{New: object, State: state, Only: recipients})
}
