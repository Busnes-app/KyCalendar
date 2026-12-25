package contentkey

import (
	"bytes"
	"slices"
)

// PinContactsIn is a pin-store append that first-use pins contacts' verified bundle heads.
type PinContactsIn struct {
	Dev     *VerifiedDevice
	State   *PinState  // the joined state at Parents
	Parents [][32]byte // the pin chain's current heads
	Seq     uint64     // the next pin sequence
	Bundles []Record   // each contact's verified bundle head
}

// PinContactsPlan is the signed pins record and its payload sealed under the account key.
type PinContactsPlan struct {
	Record Record
	Sealed []byte
}

// PlanPinContacts pins each bundle's identity key and head (trust on first use, Launch trust).
// It never chooses between keys: a bundle whose identity key differs from a pinned one becomes
// a second candidate, which the pin store reports as a key-change block until the user decides
// in a verified flow. Nothing to pin returns nil. The web-keyring signer may sign it.
func PlanPinContacts(in PinContactsIn) (*PinContactsPlan, error) {
	if !in.Dev.canSignSharedRecords() || in.State == nil || in.Seq == 0 || (in.Seq == 1) != (len(in.Parents) == 0) {
		return nil, ErrLifecycle
	}
	var p PinPayload
	seen := map[string]bool{}
	for _, b := range in.Bundles {
		acct := b.Field("account ID")
		if b.Type != TypeBundle || b.Scope != in.Dev.Org || len(acct) == 0 || string(acct) == in.Dev.Account || seen[string(acct)] {
			return nil, ErrLifecycle
		}
		seen[string(acct)] = true
		key := PinKey(PinContact, acct, b.Field("identity key version"), b.Field("identity public key"))
		h := b.Hash()
		if in.State.pinned(key, h) {
			continue
		}
		value, err := EncodeHashes(h)
		if err != nil {
			return nil, err
		}
		ev := HeadEvidence(ChainID("bundle", string(acct)), b)
		p.Evidence = append(p.Evidence, ev)
		p.Changes = append(p.Changes, PinChange{Key: key, Op: "set", Value: value, Evidence: [][32]byte{ev.Hash()}})
	}
	if len(p.Changes) == 0 {
		return nil, nil
	}
	slices.SortFunc(p.Changes, func(a, b PinChange) int { return bytes.Compare(a.Key, b.Key) })
	return signPins(in.Dev, in.Parents, in.Seq, p)
}

// signPins seals a delta under the account key and signs its pins record.
func signPins(dev *VerifiedDevice, parents [][32]byte, seq uint64, p PinPayload) (*PinContactsPlan, error) {
	plain, err := p.Encode()
	if err != nil {
		return nil, err
	}
	sealed, ph, err := SealPins(dev.AccountKey.PublicKey(), dev.Org, dev.Account, dev.AccountVer, seq, plain)
	if err != nil {
		return nil, err
	}
	prev, err := EncodeHashes(parents...)
	if err != nil {
		return nil, err
	}
	r, err := NewRecord(TypePins, dev.Org, s2b(dev.Account), encInt(seq), prev, ph[:])
	if err != nil {
		return nil, err
	}
	if r, err = dev.signDevice(r); err != nil {
		return nil, err
	}
	return &PinContactsPlan{Record: r, Sealed: sealed}, nil
}

// PinChoiceIn confirms one of a contact's pinned identities after a key change.
type PinChoiceIn struct {
	Dev     *VerifiedDevice
	State   *PinState  // the joined state at Parents
	Parents [][32]byte // the pin chain's current heads
	Seq     uint64     // the next pin sequence
	Account string     // the contact
	Version uint64     // the chosen identity's version
	Key     []byte     // the chosen identity's public key
}

// PlanPinChoice records the user's confirmation that a contact's identity is Version/Key, over
// the contact's current candidate set (Launch trust key-change block). The identity must already
// be a pinned candidate; the choice resolves the block in its favour. Nothing to choose (it is
// already the only live choice or the only candidate) returns nil. The evidence's displayed value
// is the chosen identity's safety number, computed here, never a caller's: readers treat it as
// informational (proven checks the entry key and the observed root). The client is what binds
// the confirmation to the number the user compared, by pinning only that exact head.
func PlanPinChoice(in PinChoiceIn) (*PinContactsPlan, error) {
	if !in.Dev.canSignSharedRecords() || in.State == nil || in.Seq == 0 || (in.Seq == 1) != (len(in.Parents) == 0) ||
		in.Account == "" || in.Account == in.Dev.Account {
		return nil, ErrLifecycle
	}
	trust := in.State.Contact(in.Account)
	if !slices.ContainsFunc(trust.Candidates, func(c Candidate) bool { return c.Version == in.Version && bytes.Equal(c.Key, in.Key) }) {
		return nil, ErrLifecycle
	}
	if a, ok := trust.SealTo(); ok && a.Version == in.Version && bytes.Equal(a.Key, in.Key) {
		return nil, nil
	}
	number, err := IdentitySafetyNumber(in.Dev.Org, in.Account, in.Version, in.Key)
	if err != nil {
		return nil, ErrLifecycle
	}
	key := PinKey(PinContactChoice, s2b(in.Account), trust.Root[:], encInt(in.Version), in.Key)
	ev := ChoiceEvidence(key, number[:], in.State.observedRoot(in.Dev.Account, in.Parents))
	return signPins(in.Dev, in.Parents, in.Seq, PinPayload{
		Changes:  []PinChange{{Key: key, Op: "set", Evidence: [][32]byte{ev.Hash()}}},
		Evidence: []PinEvidence{ev},
	})
}

// PlanPinVerified records that the user compared the safety number of a contact's identity
// Version/Key, the one the pin store seals to. The number is computed here, never a caller's. An
// identity already marked returns nil.
func PlanPinVerified(in PinChoiceIn) (*PinContactsPlan, error) {
	if !in.Dev.canSignSharedRecords() || in.State == nil || in.Seq == 0 || (in.Seq == 1) != (len(in.Parents) == 0) ||
		in.Account == "" || in.Account == in.Dev.Account {
		return nil, ErrLifecycle
	}
	trust := in.State.Contact(in.Account)
	if a, ok := trust.SealTo(); !ok || a.Version != in.Version || !bytes.Equal(a.Key, in.Key) {
		return nil, ErrLifecycle
	}
	if trust.Verified {
		return nil, nil
	}
	number, err := IdentitySafetyNumber(in.Dev.Org, in.Account, in.Version, in.Key)
	if err != nil {
		return nil, ErrLifecycle
	}
	return signPins(in.Dev, in.Parents, in.Seq, PinPayload{Changes: []PinChange{{
		Key: PinKey(PinVerified, s2b(in.Account), encInt(in.Version), in.Key), Op: "set", Value: bindB(number[:])}}})
}

// PlanPinReplay signs again, at the chain's current end (in, without Bundles), what the account's own unsaved
// record with payload p said about a contact: another browser's record took its place in the chain. It is
// never more than p said, and nothing the chain says meanwhile is put back: an identity pinned there isn't
// pinned again, a choice stands only over the same candidates and while nobody has chosen among them, and a
// comparison only for the identity the pins seal to. Anything else is dropped (nil), so the user is asked again.
func PlanPinReplay(in PinContactsIn, p *PinPayload) (*PinContactsPlan, error) {
	if in.State == nil || len(p.Changes) == 0 {
		return nil, ErrLifecycle
	}
	ns, f, err := parsePinKey(p.Changes[0].Key)
	if err != nil || p.Changes[0].Op != "set" {
		return nil, err
	}
	switch ns {
	case PinContact:
		in.Bundles = nil
		for _, e := range p.Evidence {
			if _, b, ok := e.Head(); ok && b.Type == TypeBundle {
				key := PinKey(PinContact, b.Field("account ID"), b.Field("identity key version"), b.Field("identity public key"))
				if _, known := in.State.entries[string(key)]; !known {
					in.Bundles = append(in.Bundles, b)
				}
			}
		}
		return PlanPinContacts(in)
	case PinContactChoice:
		account := string(f[0])
		if t := in.State.Contact(account); !bytes.Equal(t.Root[:], f[1]) || in.State.chosen(account, f[1]) {
			return nil, nil
		}
		return PlanPinChoice(PinChoiceIn{Dev: in.Dev, State: in.State, Parents: in.Parents, Seq: in.Seq, Account: account, Version: mustInt(f[2]), Key: f[3]})
	case PinVerified:
		c, ok := in.State.Contact(string(f[0])).SealTo()
		if !ok || c.Version != mustInt(f[1]) || !bytes.Equal(c.Key, f[2]) {
			return nil, nil
		}
		return PlanPinVerified(PinChoiceIn{Dev: in.Dev, State: in.State, Parents: in.Parents, Seq: in.Seq, Account: string(f[0]), Version: c.Version, Key: c.Key})
	}
	return nil, nil
}

// chosen reports whether the state holds any choice, a withdrawn one too, among account's candidates of root.
func (s *PinState) chosen(account string, root []byte) bool {
	for k := range s.entries {
		if ns, f, _ := parsePinKey([]byte(k)); ns == PinContactChoice && string(f[0]) == account && bytes.Equal(f[1], root) {
			return true
		}
	}
	return false
}

// pinned reports whether key is a contact pin already holding head h.
func (s *PinState) pinned(key []byte, h [32]byte) bool {
	e, ok := s.entries[string(key)]
	if !ok {
		return false
	}
	hs, err := DecodeHashes(e.value)
	return err == nil && slices.Contains(hs, h)
}

// Head decodes a `head` evidence item into its chain ID and head record, under the same
// rules as checkEvidence.
func (e PinEvidence) Head() ([]byte, Record, bool) {
	if checkEvidence(e) != nil || e.Kind != "head" {
		return nil, Record{}, false
	}
	x, _ := unbind(e.Bytes, 2)
	r, _ := DecodeRecord(x[1])
	return x[0], r, true
}
