package contentkey

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// webSigner enrolls account as hosted Calendar does and returns its web-keyring signer, its
// verified account chains and the enrollment pins record with its sealed payload.
func webSigner(t *testing.T, account string) (*VerifiedDevice, *Account, Record, []byte) {
	t.Helper()
	identity, _ := hybridsig.Generate()
	sign, _ := hybridsig.Generate()
	slot, _ := NewKeyPair()
	device, _ := NewKeyPair()
	b, err := BuildWebEnrollment(WebEnrollmentInput{Org: tOrg, Account: account, Email: account + "@example.com",
		Device:     Device{ID: "web-keyring", Kind: ClientWebKeyring, XWing: device.PublicKey(), Signing: sign.Public().Bytes()},
		SlotPublic: slot.PublicKey(), Wrapped: []byte{1}, CalendarID: "cal-" + account, TaskListID: "tasks-" + account}, identity)
	if err != nil {
		t.Fatal(err)
	}
	dec := func(raw []byte) Record {
		r, err := DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	bc := VerifyBundles(tOrg, account, []Record{dec(b.Bundle)})
	acct := &Account{Bundles: bc, Devices: VerifyDeviceChain(tOrg, account, bc.Identities, []Record{dec(b.Device)})}
	key, err := OpenAccountFromSlotV2(tOrg, account, slot, SlotKeyring, "keyring", dec(b.AccountWrapRecord), b.AccountWrap, true, acct)
	if err != nil {
		t.Fatal(err)
	}
	dev := &VerifiedDevice{Org: tOrg, Account: account, DeviceID: "web-keyring", ClientKind: ClientWebKeyring,
		DeviceXWing: device, DeviceSign: sign, AccountVer: 1, AccountKey: key}
	return dev, acct, dec(b.Pins), b.PinsSealed
}

func contactBundle(t *testing.T, account string) Record {
	t.Helper()
	_, res, err := EnrollVerified(VerifiedEnrollIn{Org: tOrg, Account: account, Email: account + "@example.com", DeviceID: "dev-" + account,
		ClientKind: "bridge", DeviceSlotID: "slot-dev", RecoverySlotID: "slot-rec", PersonalCalendarID: "cal-" + account, DefaultTaskListID: "tasks-" + account})
	if err != nil {
		t.Fatal(err)
	}
	return res.Bundle
}

// The web-keyring signer first-use pins a contact; the account's own pin chain verifies the
// record at full standing, the contact becomes sealable, a repeat pins nothing, and a changed
// identity key becomes a second candidate: a key-change block, never a silent replacement.
func TestPlanPinContactsTOFUAndKeyChangeBlock(t *testing.T) {
	dev, acct, genesis, genesisSealed := webSigner(t, "alice")
	chains := newMemPinChains()
	sealed := map[[32]byte][]byte{genesis.Hash(): genesisSealed}
	recs := []Record{genesis}
	fold := func() *PinState {
		t.Helper()
		states, refused := VerifyPinChain(tOrg, "alice", acct, recs, func(r Record) (*PinPayload, error) {
			return OpenPins(r, dev.AccountKey, 1, sealed[r.Hash()])
		}, chains)
		if len(refused) != 0 {
			t.Fatalf("pins refused: %v", refused)
		}
		return states[recs[len(recs)-1].Hash()]
	}
	pin := func(state *PinState, bundles ...Record) *PinContactsPlan {
		t.Helper()
		last := recs[len(recs)-1]
		p, err := PlanPinContacts(PinContactsIn{Dev: dev, State: state, Parents: [][32]byte{last.Hash()}, Seq: uint64(len(recs) + 1), Bundles: bundles})
		if err != nil {
			t.Fatal(err)
		}
		if p != nil {
			recs = append(recs, p.Record)
			sealed[p.Record.Hash()] = p.Sealed
		}
		return p
	}

	bob := contactBundle(t, "bob")
	chains.add(ChainID("bundle", "bob"), bob)
	state := fold()
	if c := state.Contact("bob"); len(c.Candidates) != 0 {
		t.Fatalf("bob pinned before first use: %+v", c)
	}
	if pin(state, bob) == nil {
		t.Fatal("first use pinned nothing")
	}
	state = fold()
	if c := state.Contact("bob"); c.Blocked {
		t.Fatalf("first use blocked: %+v", c)
	} else if _, ok := c.SealTo(); !ok {
		t.Fatalf("first use not sealable: %+v", c)
	}
	if pin(state, bob) != nil {
		t.Fatal("a repeat pin wrote a record")
	}

	// Bob's identity is replaced (same account, new identity key): the block must appear.
	bob2 := contactBundle(t, "bob")
	chains.add(ChainID("bundle", "bob"), bob2)
	if pin(state, bob2) == nil {
		t.Fatal("a new identity key pinned nothing")
	}
	state = fold()
	if c := state.Contact("bob"); !c.Blocked || len(c.Candidates) != 2 {
		t.Fatalf("identity change without a key-change block: %+v", c)
	} else if _, ok := c.SealTo(); ok {
		t.Fatal("blocked contact still sealable")
	}

	t.Run("refuses self, duplicates, other orgs and identity-holding web signers", func(t *testing.T) {
		own := contactBundle(t, "alice")
		other := contactBundle(t, "carol")
		other.Scope = "org_other"
		held := *dev
		held.IdentitySign, _ = hybridsig.Generate()
		for name, in := range map[string]PinContactsIn{
			"self":                  {Dev: dev, State: state, Parents: [][32]byte{recs[len(recs)-1].Hash()}, Seq: 9, Bundles: []Record{own}},
			"duplicate":             {Dev: dev, State: state, Parents: [][32]byte{recs[len(recs)-1].Hash()}, Seq: 9, Bundles: []Record{bob, bob}},
			"org":                   {Dev: dev, State: state, Parents: [][32]byte{recs[len(recs)-1].Hash()}, Seq: 9, Bundles: []Record{other}},
			"signer":                {Dev: &held, State: state, Parents: [][32]byte{recs[len(recs)-1].Hash()}, Seq: 9, Bundles: []Record{bob}},
			"seq 2 without parents": {Dev: dev, State: state, Seq: 2, Bundles: []Record{bob}},
			"seq 0":                 {Dev: dev, State: state, Seq: 0, Bundles: []Record{bob}},
			"seq 0 with parents":    {Dev: dev, State: state, Parents: [][32]byte{recs[0].Hash()}, Seq: 0, Bundles: []Record{bob}},
			"genesis with parents":  {Dev: dev, State: state, Parents: [][32]byte{recs[0].Hash()}, Seq: 1, Bundles: []Record{bob}},
			"no state":              {Dev: dev, Parents: [][32]byte{recs[0].Hash()}, Seq: 9, Bundles: []Record{bob}},
		} {
			if _, err := PlanPinContacts(in); !errors.Is(err, ErrLifecycle) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
}

// A pins genesis has no parents, and the planned record names exactly the given parents and
// sequence. Its head evidence decodes back to the pinned bundle.
func TestPlanPinContactsGenesisAndEvidence(t *testing.T) {
	dev, _, _, _ := webSigner(t, "alice")
	bob := contactBundle(t, "bob")
	p, err := PlanPinContacts(PinContactsIn{Dev: dev, State: NewPinState(), Seq: 1, Bundles: []Record{bob}})
	if err != nil || p == nil {
		t.Fatalf("genesis: %v", err)
	}
	if p.Record.FieldInt("pin sequence") != 1 || len(p.Record.PreviousHashes()) != 0 {
		t.Fatalf("genesis record: seq %d, %d parents", p.Record.FieldInt("pin sequence"), len(p.Record.PreviousHashes()))
	}
	parent := p.Record.Hash()
	next, err := PlanPinContacts(PinContactsIn{Dev: dev, State: NewPinState(), Parents: [][32]byte{parent}, Seq: 2, Bundles: []Record{bob}})
	if err != nil || next.Record.FieldInt("pin sequence") != 2 || len(next.Record.PreviousHashes()) != 1 || next.Record.PreviousHashes()[0] != parent {
		t.Fatalf("child record: %v", err)
	}
	payload, err := OpenPins(p.Record, dev.AccountKey, 1, p.Sealed)
	if err != nil || len(payload.Evidence) != 1 {
		t.Fatalf("open: %v", err)
	}
	id, head, ok := payload.Evidence[0].Head()
	if !ok || string(id) != string(ChainID("bundle", "bob")) || head.Hash() != bob.Hash() {
		t.Fatal("head evidence does not decode to the pinned bundle")
	}
	record := bob.Encode()
	for name, e := range map[string]PinEvidence{
		"choice kind":    {Kind: "choice", Bytes: payload.Evidence[0].Bytes},
		"bad chain ID":   {Kind: "head", Bytes: bindB([]byte("not a chain id"), record)},
		"truncated":      {Kind: "head", Bytes: payload.Evidence[0].Bytes[:len(payload.Evidence[0].Bytes)-1]},
		"invalid record": {Kind: "head", Bytes: bindB(ChainID("bundle", "bob"), []byte("not a record"))},
	} {
		if _, _, ok := e.Head(); ok {
			t.Errorf("%s decoded as a head", name)
		}
	}
}

// After a key change blocks a contact, the user's confirmation of the new identity resolves the
// block: the contact seals to that identity again. Confirming it twice writes nothing; an
// identity that was never pinned, or the account itself, is refused.
func TestPlanPinChoiceResolvesAKeyChange(t *testing.T) {
	dev, acct, genesis, genesisSealed := webSigner(t, "alice")
	chains := newMemPinChains()
	sealed := map[[32]byte][]byte{genesis.Hash(): genesisSealed}
	recs := []Record{genesis}
	fold := func() *PinState {
		t.Helper()
		states, refused := VerifyPinChain(tOrg, "alice", acct, recs, func(r Record) (*PinPayload, error) {
			return OpenPins(r, dev.AccountKey, 1, sealed[r.Hash()])
		}, chains)
		if len(refused) != 0 {
			t.Fatalf("pins refused: %v", refused)
		}
		return states[recs[len(recs)-1].Hash()]
	}
	add := func(p *PinContactsPlan, err error) {
		t.Helper()
		if err != nil || p == nil {
			t.Fatalf("plan: %v", err)
		}
		recs = append(recs, p.Record)
		sealed[p.Record.Hash()] = p.Sealed
	}
	next := func() ([][32]byte, uint64) { return [][32]byte{recs[len(recs)-1].Hash()}, uint64(len(recs) + 1) }

	bob, bob2 := contactBundle(t, "bob"), contactBundle(t, "bob")
	chains.add(ChainID("bundle", "bob"), bob, bob2)
	parents, seq := next()
	add(PlanPinContacts(PinContactsIn{Dev: dev, State: fold(), Parents: parents, Seq: seq, Bundles: []Record{bob}}))
	parents, seq = next()
	add(PlanPinContacts(PinContactsIn{Dev: dev, State: fold(), Parents: parents, Seq: seq, Bundles: []Record{bob2}}))
	if c := fold().Contact("bob"); !c.Blocked {
		t.Fatalf("no key-change block: %+v", c)
	}

	ver, key := bob2.FieldInt("identity key version"), bob2.Field("identity public key")
	parents, seq = next()
	choice := PinChoiceIn{Dev: dev, State: fold(), Parents: parents, Seq: seq, Account: "bob", Version: ver, Key: key}
	planned, err := PlanPinChoice(choice)
	add(planned, err)
	// The displayed value is the chosen identity's safety number, whatever the caller showed.
	payload, err := OpenPins(planned.Record, dev.AccountKey, 1, planned.Sealed)
	if err != nil || len(payload.Evidence) != 1 || payload.Evidence[0].Kind != "choice" {
		t.Fatalf("choice payload: %v", err)
	}
	x, _ := unbind(payload.Evidence[0].Bytes, 3)
	if number, _ := IdentitySafetyNumber(tOrg, "bob", ver, key); !bytes.Equal(x[1], number[:]) {
		t.Fatal("the choice doesn't carry the chosen identity's safety number")
	}
	state := fold()
	if a, ok := state.Contact("bob").SealTo(); !ok || a.Version != ver || !bytes.Equal(a.Key, key) {
		t.Fatalf("the confirmed identity isn't sealable: %+v", state.Contact("bob"))
	}
	parents, seq = next()
	if p, err := PlanPinChoice(PinChoiceIn{Dev: dev, State: state, Parents: parents, Seq: seq, Account: "bob", Version: ver, Key: key}); err != nil || p != nil {
		t.Fatalf("a repeat confirmation: %v %v", p, err)
	}
	other := contactBundle(t, "bob")
	for name, in := range map[string]PinChoiceIn{
		"unpinned identity": {Dev: dev, State: state, Parents: parents, Seq: seq, Account: "bob", Version: other.FieldInt("identity key version"), Key: other.Field("identity public key")},
		"self":              {Dev: dev, State: state, Parents: parents, Seq: seq, Account: "alice", Version: ver, Key: key},
	} {
		if _, err := PlanPinChoice(in); !errors.Is(err, ErrLifecycle) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Comparing a safety number marks exactly the identity the pins seal to, once, and the mark is gone when
// that contact's key changes.
func TestPlanPinVerified(t *testing.T) {
	dev, acct, genesis, genesisSealed := webSigner(t, "alice")
	chains := newMemPinChains()
	sealed := map[[32]byte][]byte{genesis.Hash(): genesisSealed}
	recs := []Record{genesis}
	in := func(b Record) PinChoiceIn {
		t.Helper()
		states, refused := VerifyPinChain(tOrg, "alice", acct, recs, func(r Record) (*PinPayload, error) {
			return OpenPins(r, dev.AccountKey, 1, sealed[r.Hash()])
		}, chains)
		if len(refused) != 0 {
			t.Fatalf("pins refused: %v", refused)
		}
		head := recs[len(recs)-1].Hash()
		return PinChoiceIn{Dev: dev, State: states[head], Parents: [][32]byte{head}, Seq: uint64(len(recs) + 1), Account: "bob",
			Version: b.FieldInt("identity key version"), Key: b.Field("identity public key")}
	}
	add := func(p *PinContactsPlan, err error) {
		t.Helper()
		if err != nil || p == nil {
			t.Fatalf("plan: %v", err)
		}
		recs, sealed[p.Record.Hash()] = append(recs, p.Record), p.Sealed
	}
	pin := func(b Record) {
		t.Helper()
		i := in(b)
		add(PlanPinContacts(PinContactsIn{Dev: dev, State: i.State, Parents: i.Parents, Seq: i.Seq, Bundles: []Record{b}}))
	}
	bob, bob2 := contactBundle(t, "bob"), contactBundle(t, "bob")
	chains.add(ChainID("bundle", "bob"), bob, bob2)
	refused := func(what string, i PinChoiceIn) {
		t.Helper()
		if p, err := PlanPinVerified(i); !errors.Is(err, ErrLifecycle) {
			t.Errorf("%s: %v %v", what, p, err)
		}
	}
	refused("nobody pinned", in(bob))
	pin(bob)
	self := in(bob)
	self.Account = "alice"
	refused("the account itself", self)
	refused("another identity than the pinned one", in(bob2))
	if in(bob).State.Contact("bob").Verified {
		t.Fatal("a first use counts as compared")
	}
	add(PlanPinVerified(in(bob)))
	if !in(bob).State.Contact("bob").Verified {
		t.Fatal("not marked as compared")
	}
	if p, err := PlanPinVerified(in(bob)); p != nil || err != nil {
		t.Fatalf("comparing again: %v %v", p, err)
	}
	pin(bob2)
	refused("while the key change isn't confirmed", in(bob2))
	add(PlanPinChoice(in(bob2)))
	if in(bob2).State.Contact("bob").Verified {
		t.Fatal("the new key counts as compared")
	}
	add(PlanPinVerified(in(bob2)))
	if !in(bob2).State.Contact("bob").Verified {
		t.Fatal("the new key isn't marked as compared")
	}
}

// A reader ignores a malformed choice: one with two choice evidence items, or bound to another
// observed root. The contact stays blocked.
func TestVerifyPinChainIgnoresMalformedChoices(t *testing.T) {
	dev, acct, genesis, genesisSealed := webSigner(t, "alice")
	chains := newMemPinChains()
	bob, bob2 := contactBundle(t, "bob"), contactBundle(t, "bob")
	chains.add(ChainID("bundle", "bob"), bob, bob2)
	sealed := map[[32]byte][]byte{genesis.Hash(): genesisSealed}
	recs := []Record{genesis}
	fold := func(rs []Record) *PinState {
		t.Helper()
		states, _ := VerifyPinChain(tOrg, "alice", acct, rs, func(r Record) (*PinPayload, error) {
			return OpenPins(r, dev.AccountKey, 1, sealed[r.Hash()])
		}, chains)
		return states[rs[len(rs)-1].Hash()]
	}
	for _, b := range []Record{bob, bob2} {
		p, err := PlanPinContacts(PinContactsIn{Dev: dev, State: fold(recs), Parents: [][32]byte{recs[len(recs)-1].Hash()}, Seq: uint64(len(recs) + 1), Bundles: []Record{b}})
		if err != nil || p == nil {
			t.Fatal(err)
		}
		recs, sealed[p.Record.Hash()] = append(recs, p.Record), p.Sealed
	}
	state := fold(recs)
	trust := state.Contact("bob")
	if !trust.Blocked {
		t.Fatal("setup: no key-change block")
	}
	ver, key := bob2.FieldInt("identity key version"), bob2.Field("identity public key")
	entry := PinKey(PinContactChoice, []byte("bob"), trust.Root[:], encInt(ver), key)
	parents := [][32]byte{recs[len(recs)-1].Hash()}
	observed := state.observedRoot("alice", parents)
	for name, ev := range map[string][]PinEvidence{
		"two choice evidences": {ChoiceEvidence(entry, []byte("a"), observed), ChoiceEvidence(entry, []byte("b"), observed)},
		"wrong observed root":  {ChoiceEvidence(entry, []byte("a"), [32]byte{1})},
	} {
		refs := make([][32]byte, len(ev))
		for i, e := range ev {
			refs[i] = e.Hash()
		}
		p, err := signPins(dev, parents, uint64(len(recs)+1), PinPayload{Changes: []PinChange{{Key: entry, Op: "set", Evidence: refs}}, Evidence: ev})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		sealed[p.Record.Hash()] = p.Sealed
		got := fold(append(slices.Clone(recs), p.Record))
		if got == nil {
			continue // refused outright
		}
		if c := got.Contact("bob"); !c.Blocked {
			t.Errorf("%s: a malformed choice resolved the block", name)
		}
	}
}
