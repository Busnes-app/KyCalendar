//go:build js && wasm

package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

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
// with the new safety number, the served head it covers (passed back to confirmContact) and the
// address from the bundle pinned before. A member never pinned isn't a key change and isn't
// listed: first use happens only when sharing. Unverifiable chains are left out.
func contactStatus(in [][]byte) (any, error) {
	a := &activeAccount
	var served map[string]contactChains
	if a.Account == "" || json.Unmarshal(in[0], &served) != nil {
		return nil, errInput
	}
	dir, _ := a.Contacts(served)
	changed := []any{}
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
		trust := a.Pins.Contact(id)
		pinned := a.Pins.ContactBundles()[id]
		if len(trust.Candidates) == 0 || len(pinned) == 0 {
			continue
		}
		if c, ok := trust.SealTo(); ok && c.Version == head.FieldInt("identity key version") && bytes.Equal(c.Key, head.Field("identity public key")) {
			continue
		}
		safety, err := safetyNumberOf(a.Org, id, head)
		if err != nil {
			return nil, err
		}
		h := head.Hash()
		changed = append(changed, map[string]any{"account": id, "email": string(pinned[0].Field("email")), "safetyNumber": safety, "head": hex.EncodeToString(h[:])})
	}
	return changed, nil
}

type confirmRequest struct {
	Binding string
	Pins    []pinSnapshot
	Account string
	Contact contactChains
	// Head is the bundle head whose safety number the user compared (hex): only it is pinned.
	Head string
}

// confirmContact records the user's confirmation of a member's served identity after a key
// change: it pins that identity if it is new and chooses it, signed by this account, so the
// member seals to it again. The trust is retained at once, as a share's is.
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
	pins, err := a.NewPinStore(req.Pins)
	if err != nil {
		return nil, err
	}
	state, parents, seq, err := a.FoldPins(pins, chains)
	if err != nil {
		return nil, err
	}
	// Only a member this account already pinned has a key to change.
	if len(state.Contact(req.Account).Candidates) == 0 {
		return nil, errInput
	}
	a.Remember(pins)
	steps := []any{}
	for _, row := range pins.Resend {
		s, err := a.step(dev, pinsPath, req.Binding, map[string]any{"record": row.Record, "sealed": row.Sealed, "account_key_version": row.AccountKeyVersion})
		if err != nil {
			return nil, err
		}
		steps = append(steps, s)
	}
	var signed []*contentkey.PinContactsPlan
	sign := func(plan *contentkey.PinContactsPlan, err error) error {
		if err != nil || plan == nil {
			return err
		}
		s, err := a.step(dev, pinsPath, req.Binding, map[string]any{"record": plan.Record.Encode(), "sealed": plan.Sealed, "account_key_version": a.AccountVersion})
		if err != nil {
			return err
		}
		steps, signed = append(steps, s), append(signed, plan)
		pins.Records = append(pins.Records, plan.Record)
		pins.Sealed[plan.Record.Hash()] = plan.Sealed
		state, parents, seq, err = a.FoldPins(pins, chains)
		return err
	}
	if err := sign(contentkey.PlanPinContacts(contentkey.PinContactsIn{Dev: dev, State: state, Parents: parents, Seq: seq, Bundles: []contentkey.Record{head}})); err != nil {
		return nil, err
	}
	ver, key := head.FieldInt("identity key version"), head.Field("identity public key")
	if err := sign(contentkey.PlanPinChoice(contentkey.PinChoiceIn{Dev: dev, State: state, Parents: parents, Seq: seq,
		Account: req.Account, Version: ver, Key: key})); err != nil {
		return nil, err
	}
	if c, ok := state.Contact(req.Account).SealTo(); !ok || c.Version != ver || !bytes.Equal(c.Key, key) {
		return nil, errInput
	}
	if a.PendingPins == nil {
		a.PendingPins = map[[32]byte]pinSnapshot{}
	}
	for _, p := range signed {
		h := p.Record.Hash()
		a.PendingPins[h] = pinSnapshot{Record: p.Record.Encode(), Sealed: p.Sealed, AccountKeyVersion: a.AccountVersion}
		a.SeenPins[h] = true
	}
	a.Pins, a.Collections = state, nil
	return map[string]any{"steps": steps, "safetyNumber": safety}, nil
}
