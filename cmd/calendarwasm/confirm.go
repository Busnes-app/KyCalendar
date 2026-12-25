//go:build js && wasm

package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/clientitip"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

const pinsPath = "/api/e2ee/v1/accounts/me/chains/pins"

// safetyNumberOf is the six groups the user compares for a bundle head's identity.
func safetyNumberOf(org, account string, head contentkey.Record) (string, error) {
	number, err := contentkey.IdentitySafetyNumber(org, account, head.FieldInt("identity key version"), head.Field("identity public key"))
	if err != nil {
		return "", err
	}
	groups := number.Groups()
	return strings.Join(groups[:], " "), nil
}

// contactStatus lists the served members this account already pinned whose verified identity
// isn't the one the pins seal to: a key change the user hasn't confirmed. The page shows each
// with the new safety number, the served head it covers (passed back to confirmContact), the
// address from the bundle pinned before and, when the served bundle claims another one, that
// address as newEmail. A member never pinned isn't a key change and isn't listed. Unverifiable
// chains are left out.
func contactStatus(in [][]byte) (any, error) {
	a := &activeAccount
	var served map[string]contactChains
	if a.Account == "" || json.Unmarshal(in[0], &served) != nil {
		return nil, errInput
	}
	dir, _ := a.Contacts(served)
	listed := []any{}
	for _, id := range slices.Sorted(func(yield func(string) bool) {
		for id := range dir {
			if !yield(id) {
				return
			}
		}
	}) {
		if id == a.Account {
			continue
		}
		head, _ := dir[id].Bundles.Head()
		email := clientcore.PinnedAddress(a.Pins, id)
		if email == "" || sameIdentity(a.Pins, id, head) {
			continue
		}
		member, err := shownMember(a.Org, id, email, head)
		if err != nil {
			return nil, err
		}
		if claimed := string(head.Field("email")); !strings.EqualFold(claimed, email) {
			member["newEmail"] = claimed
		}
		listed = append(listed, member)
	}
	return listed, nil
}

func shownMember(org, account, email string, head contentkey.Record) (map[string]any, error) {
	safety, err := safetyNumberOf(org, account, head)
	h := head.Hash()
	return map[string]any{"account": account, "email": email, "safetyNumber": safety, "head": hex.EncodeToString(h[:])}, err
}

// newSharedOwner returns the owner of a served calendar as contactStatus returns a changed member, when
// this account never pinned them and their signed grant shares the calendar with it; else null. The
// calendar opens once the user accepts the identity shown (confirmContact with Shared).
func newSharedOwner(in [][]byte) (any, error) {
	a := &activeAccount
	var row personalSnapshot
	if a.Account == "" || json.Unmarshal(in[0], &row) != nil {
		return nil, errInput
	}
	owner, err := a.SharedBy(row)
	if err != nil || len(a.Pins.Contact(owner).Candidates) != 0 {
		return nil, err
	}
	dir, _ := a.Contacts(row.Contacts)
	head, _ := dir[owner].Bundles.Head()
	return shownMember(a.Org, owner, string(head.Field("email")), head)
}

// sameIdentity reports whether head carries the identity the pins seal to for account.
func sameIdentity(pins *contentkey.PinState, account string, head contentkey.Record) bool {
	c, ok := pins.Contact(account).SealTo()
	return ok && c.Version == head.FieldInt("identity key version") && bytes.Equal(c.Key, head.Field("identity public key"))
}

type confirmRequest struct {
	Binding string
	Pins    []pinSnapshot
	Account string
	Contact contactChains
	// Head is the bundle head whose safety number the user compared (hex): only it is pinned.
	Head string
	// Shared accepts a member never pinned before: the calendar they share with this account, as
	// served now. Its contacts are Contact alone.
	Shared json.RawMessage `json:",omitempty"`
	// Compared: the user compared the safety number with this person. It is remembered, and makes a
	// first contact, somebody who sent an invitation, as good as a calendar they share.
	Compared bool `json:",omitempty"`
}

// confirmContact records the user's confirmation of a member's served identity after a key change or,
// with Compared, once they compared its safety number: it pins that identity if it is new and chooses it,
// signed by this account, so the member seals to it again. With Shared it is the first use of that
// calendar's owner's identity, under the same limits as sharing's, and only while their signed grant for
// this account is served. The trust is retained at once, as a share's is.
func confirmContact(in [][]byte) (any, error) {
	a := &activeAccount
	var req confirmRequest
	if a.Account == "" || json.Unmarshal(in[0], &req) != nil || req.Account == "" || req.Account == a.Account {
		return nil, errInput
	}
	if b, err := hex.DecodeString(req.Binding); err != nil || len(b) != 32 {
		return nil, errInput
	}
	dir, chains := a.Contacts(map[string]contactChains{req.Account: req.Contact})
	member := dir[req.Account]
	if member == nil {
		return nil, errInput
	}
	head, _ := member.Bundles.Head()
	// The server may serve another key now than the one whose number the user compared.
	if h := head.Hash(); hex.EncodeToString(h[:]) != req.Head {
		return nil, errInput
	}
	safety, err := safetyNumberOf(a.Org, req.Account, head)
	if err != nil {
		return nil, err
	}
	dev, err := a.device()
	if err != nil {
		return nil, err
	}
	w := &pinWriter{a: a, dev: dev, binding: req.Binding, chains: chains}
	if err := w.open(req.Pins); err != nil {
		return nil, err
	}
	state := w.state
	// Only a member this account already pinned has a key to change, and only one it never
	// pinned is new: a key change is never accepted as a first contact.
	first := len(state.Contact(req.Account).Candidates) == 0
	isNew := len(req.Shared) > 0
	if first && !isNew && !req.Compared || !first && isNew && !sameIdentity(state, req.Account, head) {
		return nil, errInput
	}
	if isNew {
		var row personalSnapshot
		if json.Unmarshal(req.Shared, &row) != nil {
			return nil, errInput
		}
		row.Contacts = map[string]contactChains{req.Account: req.Contact}
		if owner, err := a.SharedBy(row); err != nil || owner != req.Account {
			return nil, errInput
		}
	}
	// An address new to this account, a changed member's included, can't be another member's.
	if email := string(head.Field("email")); clientitip.MemberAddress(email) != clientitip.MemberAddress(clientcore.PinnedAddress(state, req.Account)) && clientcore.AddressTaken(state, req.Account, email) {
		return map[string]any{"mismatch": true}, nil
	}
	if first {
		if len(state.ContactBundles()) >= maxContacts {
			return map[string]any{"full": true}, nil
		}
	}
	if err := w.firstUse(head); err != nil {
		return nil, err
	}
	choice := func() contentkey.PinChoiceIn {
		return contentkey.PinChoiceIn{Dev: dev, State: w.state, Parents: w.parents, Seq: w.seq,
			Account: req.Account, Version: head.FieldInt("identity key version"), Key: head.Field("identity public key")}
	}
	if err := w.sign(contentkey.PlanPinChoice(choice())); err != nil {
		return nil, err
	}
	if !sameIdentity(w.state, req.Account, head) {
		return nil, errInput
	}
	if req.Compared {
		if err := w.sign(contentkey.PlanPinVerified(choice())); err != nil {
			return nil, err
		}
	}
	if first && !withinBudget(len(in[0]), w.steps) {
		return map[string]any{"full": true}, nil
	}
	w.keep()
	return map[string]any{"steps": w.steps, "safetyNumber": safety}, nil
}

// pinWriter signs changes to the account's pin history, one after the other, as steps the page sends in
// order.
type pinWriter struct {
	a       *unlockedAccount
	dev     *contentkey.VerifiedDevice
	binding string
	store   *clientcore.PinStore
	chains  clientcore.BundleChains
	state   *contentkey.PinState
	parents [][32]byte
	seq     uint64
	steps   []any
	signed  []*contentkey.PinContactsPlan
	gone    []clientcore.Overtaken
}

// open reads the served history and brings this session's own unsaved pins in: again as they are, or, once
// another browser's record took their place, signed anew at the chain's end where they still say something.
func (w *pinWriter) open(rows []pinSnapshot) (err error) {
	if w.store, err = w.a.NewPinStore(rows); err != nil {
		return err
	}
	if w.gone, err = w.a.TakeOvertaken(w.store); err != nil {
		return err
	}
	if w.state, w.parents, w.seq, err = w.a.FoldPins(w.store, w.chains); err != nil {
		return err
	}
	w.a.Remember(w.store)
	if err := w.resend(); err != nil {
		return err
	}
	for _, g := range w.gone {
		if err := w.sign(contentkey.PlanPinReplay(contentkey.PinContactsIn{Dev: w.dev, State: w.state, Parents: w.parents, Seq: w.seq}, g.Payload)); err != nil {
			return err
		}
	}
	return nil
}

func (w *pinWriter) add(record, sealed []byte, version uint64) error {
	s, err := w.a.step(w.dev, pinsPath, w.binding, map[string]any{"record": record, "sealed": sealed, "account_key_version": version})
	w.steps = append(w.steps, s)
	return err
}

// resend repeats this session's own pins that the served history lacks.
func (w *pinWriter) resend() error {
	w.steps = []any{}
	for _, row := range w.store.Resend {
		if err := w.add(row.Record, row.Sealed, row.AccountKeyVersion); err != nil {
			return err
		}
	}
	return nil
}

func tooLarge(plan *contentkey.PinContactsPlan) bool {
	return plan != nil && len(plan.Record.Encode())+len(plan.Sealed) > contentkey.MaxRecordSize
}

// sign adds one planned change; a nil plan changes nothing. One the server would refuse is an error here:
// kept, it would come first in every later operation.
func (w *pinWriter) sign(plan *contentkey.PinContactsPlan, err error) error {
	if err != nil || plan == nil {
		return err
	}
	if tooLarge(plan) {
		return errInput
	}
	if err := w.add(plan.Record.Encode(), plan.Sealed, w.a.AccountVersion); err != nil {
		return err
	}
	w.signed = append(w.signed, plan)
	w.store.Records = append(w.store.Records, plan.Record)
	w.store.Sealed[plan.Record.Hash()] = plan.Sealed
	w.state, w.parents, w.seq, err = w.a.FoldPins(w.store, w.chains)
	return err
}

// maxFirstUse is how many people one pin record names. Each brings their bundle, usually 8 to 10 KB.
const maxFirstUse = 8

// firstUse remembers the identities of heads that aren't yet, in as many records as their size needs.
func (w *pinWriter) firstUse(heads ...contentkey.Record) error {
	for n := maxFirstUse; len(heads) > 0; {
		n = min(n, len(heads))
		plan, err := contentkey.PlanPinContacts(contentkey.PinContactsIn{Dev: w.dev, State: w.state, Parents: w.parents, Seq: w.seq, Bundles: heads[:n]})
		if err == nil && n > 1 && tooLarge(plan) {
			n /= 2
			continue
		}
		if err := w.sign(plan, err); err != nil {
			return err
		}
		heads = heads[n:]
	}
	return nil
}

// keep makes the signed changes hold from now on, before the server has them, and lets go of the overtaken
// ones they stand for.
func (w *pinWriter) keep() {
	for _, g := range w.gone {
		delete(w.a.PendingPins, g.Hash)
		delete(w.a.SeenPins, g.Hash)
	}
	if w.a.PendingPins == nil {
		w.a.PendingPins = map[[32]byte]pinSnapshot{}
	}
	for _, p := range w.signed {
		h := p.Record.Hash()
		w.a.PendingPins[h] = pinSnapshot{Record: p.Record.Encode(), Sealed: p.Sealed, AccountKeyVersion: w.a.AccountVersion}
		w.a.SeenPins[h] = true
	}
	w.a.SetPins(w.state)
}
