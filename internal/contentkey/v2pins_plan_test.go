package contentkey

import (
	"errors"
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
