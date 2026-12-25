package clientcore

import (
	"bytes"
	"cmp"
	"maps"
	"slices"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// PinSnapshot is one served pin record with its sealed payload.
type PinSnapshot struct {
	Record, Sealed    []byte
	AccountKeyVersion uint64 `json:"account_key_version"`
}

// ContactChains are another member's public bundle and device chains, as the server served
// them. They are verified here before anything uses them.
type ContactChains struct{ Bundles, Devices [][]byte }

// BundleChains is the reader's verified store of contact bundle records for pin proofs.
// It keeps, per chain, each accepted record with the hashes of the ones before it.
type BundleChains map[string]map[[32]byte][][32]byte

// Verified reports whether r is one of the chain's verified records.
func (b BundleChains) Verified(chainID []byte, r contentkey.Record) bool {
	_, ok := b[string(chainID)][r.Hash()]
	return ok
}

// IsAncestor follows the accepted records back from later, so a bundle that replaces an accepted one under the
// same key isn't a fork beside it.
// ponytail: a record in between that is no longer served can't be followed, and the two count as a fork, which
// stops sealing until the number is compared again; pin the ones in between too if clients renew bundles often.
func (b BundleChains) IsAncestor(chainID []byte, earlier, later [32]byte) bool {
	chain, seen := b[string(chainID)], map[[32]byte]bool{}
	next := slices.Clone(chain[later])
	for len(next) > 0 {
		h := next[0]
		next = next[1:]
		if h == earlier {
			_, ok := chain[h]
			return ok
		}
		if !seen[h] {
			seen[h] = true
			next = append(next, chain[h]...)
		}
	}
	return false
}

// Contacts verifies each served contact chain and returns the directory and pin proof store.
// A contact whose chains don't verify to one head is left out, so nothing seals to it.
func (a *UnlockedAccount) Contacts(served map[string]ContactChains) (contentkey.Directory, BundleChains) {
	dir := contentkey.Directory{a.Account: a.Directory[a.Account]}
	chains := BundleChains{}
	for id, c := range served {
		if id == "" || id == a.Account {
			continue
		}
		b, err1 := DecodeChain(c.Bundles, contentkey.TypeBundle)
		d, err2 := DecodeChain(c.Devices, contentkey.TypeDevice)
		if err1 != nil || err2 != nil {
			continue
		}
		bc := contentkey.VerifyBundles(a.Org, id, b)
		dc := contentkey.VerifyDeviceChain(a.Org, id, bc.Identities, d)
		if len(bc.Heads) != 1 || len(dc.Heads) != 1 {
			continue
		}
		dir[id] = &contentkey.Account{Bundles: bc, Devices: dc}
		cid := string(contentkey.ChainID("bundle", id))
		chains[cid] = map[[32]byte][][32]byte{}
		for h, r := range bc.Accepted {
			chains[cid][h] = r.PreviousHashes()
		}
	}
	return dir, chains
}

// PinStore is one served pin history, with this session's own unsaved pins folded back in.
type PinStore struct {
	Records []contentkey.Record
	Sealed  map[[32]byte][]byte
	Resend  []PinSnapshot // this session's signed pins the served history lacks, in sequence order
}

// FoldPins folds the account's pin chain with contact proofs and returns the joined state,
// its heads and the next sequence.
func (a *UnlockedAccount) FoldPins(p *PinStore, served BundleChains) (*contentkey.PinState, [][32]byte, uint64, error) {
	key, err := contentkey.KeyPairFromSeed(a.AccountSeed)
	if err != nil {
		return nil, nil, 0, err
	}
	defer wipeKeyPair(key)
	// The client keeps no chain store of its own, so the server could drop a contact's old
	// bundle records and make an earlier pin unprovable, turning a key change into a silent
	// first use. A bundle head this signer pinned was checked when it pinned it: count the
	// evidence of its own records (VerifyPinChain still checks each record's signature).
	chains := BundleChains{}
	for id, hs := range served {
		chains[id] = maps.Clone(hs)
	}
	for _, r := range p.Records {
		if len(r.Sigs) != 1 || r.Sigs[0].Signer.Kind != contentkey.SignerDevice || r.Sigs[0].Signer.ID != a.Account || r.Sigs[0].Signer.Version != WebDeviceID {
			continue
		}
		payload, err := contentkey.OpenPins(r, key, a.AccountVersion, p.Sealed[r.Hash()])
		if err != nil {
			return nil, nil, 0, err
		}
		for _, e := range payload.Evidence {
			if id, head, ok := e.Head(); ok && head.Type == contentkey.TypeBundle {
				if chains[string(id)] == nil {
					chains[string(id)] = map[[32]byte][][32]byte{}
				}
				chains[string(id)][head.Hash()] = head.PreviousHashes()
			}
		}
	}
	states, refused := contentkey.VerifyPinChain(a.Org, a.Account, a.Directory[a.Account], p.Records, func(r contentkey.Record) (*contentkey.PinPayload, error) {
		return contentkey.OpenPins(r, key, a.AccountVersion, p.Sealed[r.Hash()])
	}, chains)
	if len(refused) != 0 || len(states) != len(p.Records) {
		return nil, nil, 0, errInput
	}
	parents := map[[32]byte]bool{}
	var seq uint64
	for _, r := range p.Records {
		for _, h := range r.PreviousHashes() {
			parents[h] = true
		}
		seq = max(seq, r.FieldInt("pin sequence"))
	}
	var heads [][32]byte
	var joined []*contentkey.PinState
	for _, r := range p.Records {
		if h := r.Hash(); !parents[h] {
			heads, joined = append(heads, h), append(joined, states[h])
		}
	}
	return contentkey.JoinPins(chains, joined...), heads, seq + 1, nil
}

// NewPinStore decodes a served pin history. It must hold every pin record verified this session.
func (a *UnlockedAccount) NewPinStore(rows []PinSnapshot) (*PinStore, error) {
	p := &PinStore{Sealed: map[[32]byte][]byte{}}
	for _, row := range rows {
		r, err := contentkey.DecodeRecord(row.Record)
		if err != nil || r.Type != contentkey.TypePins || row.AccountKeyVersion != a.AccountVersion {
			return nil, errInput
		}
		p.Records = append(p.Records, r)
		p.Sealed[r.Hash()] = row.Sealed
	}
	if len(p.Records) == 0 {
		return nil, errInput
	}
	for h := range a.SeenPins {
		if _, ok := p.Sealed[h]; ok {
			continue
		}
		row, ok := a.PendingPins[h]
		if !ok {
			return nil, errInput // an older history than this session has seen
		}
		// Our own signed pin the server doesn't serve (a lost write, or a rollback): keep its
		// trust, and let a share re-send it.
		r, err := contentkey.DecodeRecord(row.Record)
		if err != nil {
			return nil, errInput
		}
		p.Records = append(p.Records, r)
		p.Sealed[h] = row.Sealed
		p.Resend = append(p.Resend, row)
	}
	slices.SortFunc(p.Resend, func(x, y PinSnapshot) int {
		rx, _ := contentkey.DecodeRecord(x.Record)
		ry, _ := contentkey.DecodeRecord(y.Record)
		return cmp.Compare(rx.FieldInt("pin sequence"), ry.FieldInt("pin sequence"))
	})
	return p, nil
}

// Overtaken is a pin of this session's own that can't be saved any more, because another browser's record took
// its place in the chain.
type Overtaken struct {
	Hash    [32]byte
	Payload *contentkey.PinPayload
}

// TakeOvertaken takes this session's overtaken pins out of p, in sequence order. What they said counts again
// only once it is signed anew at the chain's end (contentkey.PlanPinReplay). Nothing the server served is
// taken out.
func (a *UnlockedAccount) TakeOvertaken(p *PinStore) ([]Overtaken, error) {
	var tail contentkey.Record
	var seq uint64
	for _, r := range p.Records[:len(p.Records)-len(p.Resend)] {
		if n := r.FieldInt("pin sequence"); n > seq {
			tail, seq = r, n
		}
	}
	keep := 0
	for ; keep < len(p.Resend); keep++ {
		r, err := contentkey.DecodeRecord(p.Resend[keep].Record)
		if err != nil {
			return nil, err
		}
		if r.FieldInt("pin sequence") != seq+1 || !slices.Contains(r.PreviousHashes(), tail.Hash()) {
			break // and so is every later one, which follows it
		}
		tail, seq = r, seq+1
	}
	if keep == len(p.Resend) {
		return nil, nil
	}
	key, err := contentkey.KeyPairFromSeed(a.AccountSeed)
	if err != nil {
		return nil, err
	}
	defer wipeKeyPair(key)
	var out []Overtaken
	for _, row := range p.Resend[keep:] {
		r, err := contentkey.DecodeRecord(row.Record)
		if err != nil {
			return nil, err
		}
		payload, err := contentkey.OpenPins(r, key, a.AccountVersion, row.Sealed)
		if err != nil {
			return nil, err
		}
		h := r.Hash()
		out = append(out, Overtaken{h, payload})
		delete(p.Sealed, h)
		p.Records = slices.DeleteFunc(p.Records, func(r contentkey.Record) bool { return r.Hash() == h })
	}
	p.Resend = p.Resend[:keep]
	return out, nil
}

// Remember marks a verified history as seen.
func (a *UnlockedAccount) Remember(p *PinStore) {
	if a.SeenPins == nil {
		a.SeenPins = map[[32]byte]bool{}
	}
	for h := range p.Sealed {
		a.SeenPins[h] = true
	}
}

// DecodeOptional is DecodeChain, with an empty chain allowed.
func DecodeOptional(rows [][]byte, kind string) ([]contentkey.Record, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	return DecodeChain(rows, kind)
}

// ConfirmContacts refuses a served contact whose verified bundle head isn't the identity the
// account pinned for it: the server can't swap a member's identity under a collection.
func ConfirmContacts(dir contentkey.Directory, pins *contentkey.PinState, account, except string) error {
	for id, ac := range dir {
		if id == account || id == except {
			continue
		}
		head, ok := ac.Bundles.Head()
		if !ok || pins == nil {
			return errInput
		}
		c, ok := pins.Contact(id).SealTo()
		if !ok || c.Version != head.FieldInt("identity key version") || !bytes.Equal(c.Key, head.Field("identity public key")) {
			return errInput
		}
	}
	return nil
}

// LoadPins folds the account's pin chain and keeps it for collection loads (SetPins).
func (a *UnlockedAccount) LoadPins(rows []PinSnapshot) error {
	store, err := a.NewPinStore(rows)
	if err != nil {
		return err
	}
	state, _, _, err := a.FoldPins(store, BundleChains{})
	if err != nil {
		return err
	}
	a.Remember(store)
	a.SetPins(state)
	return nil
}

// SetPins keeps a newly folded pin state. Cached collection keys were checked against the
// previous pins, so they are wiped and dropped.
func (a *UnlockedAccount) SetPins(state *contentkey.PinState) {
	a.dropCollections()
	a.Pins = state
}
