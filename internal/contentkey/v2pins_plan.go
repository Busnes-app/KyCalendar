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
	plain, err := p.Encode()
	if err != nil {
		return nil, err
	}
	sealed, ph, err := SealPins(in.Dev.AccountKey.PublicKey(), in.Dev.Org, in.Dev.Account, in.Dev.AccountVer, in.Seq, plain)
	if err != nil {
		return nil, err
	}
	parents, err := EncodeHashes(in.Parents...)
	if err != nil {
		return nil, err
	}
	r, err := NewRecord(TypePins, in.Dev.Org, s2b(in.Dev.Account), encInt(in.Seq), parents, ph[:])
	if err != nil {
		return nil, err
	}
	if r, err = in.Dev.signDevice(r); err != nil {
		return nil, err
	}
	return &PinContactsPlan{Record: r, Sealed: sealed}, nil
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
