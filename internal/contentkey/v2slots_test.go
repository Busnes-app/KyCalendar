package contentkey

import (
	"errors"
	"testing"
)

// Slot descriptor chains (E2EE spec P2: "an account-key rotation refuses a slot whose public
// key differs from its signed slot descriptor", "the slot chain head", "no passphrase slot",
// "revocation retires the slot").

type slotSpec struct {
	seq     uint64
	parents [][32]byte
	action  string
	id      string // the slot added or removed
	kind    string // default passkey
	key     byte   // kemPub seed (default 0x70+id[1])
	signer  string // a device name, or "" for the identity key
	idVer   uint64 // identity signer's version (default 1)
	idKey   byte   // identity signer's key seed (default 1)
	state   []Slot // re-anchor
}

func slotOf(t testing.TB, id, kind string, key byte) Slot {
	if kind == "" {
		kind = "passkey"
	}
	if key == 0 {
		key = 0x70 + id[1]
	}
	return Slot{ID: id, Kind: kind, PublicKey: kemPub(t, key)}
}

func makeSlot(t testing.TB, d slotSpec) Record {
	t.Helper()
	var id, kind, key []byte
	switch d.action {
	case "add":
		sl := slotOf(t, d.id, d.kind, d.key)
		id, kind, key = s(sl.ID), s(sl.Kind), sl.PublicKey
	case "remove":
		id = s(d.id)
	}
	state := emptyList
	if d.action == "re-anchor" {
		var el [][]byte
		for _, sl := range d.state {
			el = append(el, sl.tuple())
		}
		state = mustList(el...)
	}
	r := mustRecord(t, TypeSlot, tOrg, s(tAccount), id, kind, key, u(d.seq), prev(d.parents...), s(d.action), state)
	if d.signer == "" {
		if d.idVer == 0 {
			d.idVer = 1
		}
		if d.idKey == 0 {
			d.idKey = 1
		}
		return signed(t, r, idRef(tAccount, d.idVer), sigKey(t, d.idKey))
	}
	return signed(t, r, devRef(tAccount, d.signer), devKey(t, d.signer))
}

// oneDevice is a device chain whose identity key added d1.
func oneDevice(t testing.TB) (*DeviceChain, Record) {
	d1 := makeDevice(t, devSpec{seq: 1, action: "add", device: "d1"})
	return VerifyDeviceChain(tOrg, tAccount, identity1(t), []Record{d1}), d1
}

func wantAccepted(t *testing.T, sc *SlotChain, name string, r Record) {
	t.Helper()
	if _, ok := sc.Accepted[r.Hash()]; !ok {
		t.Errorf("%s refused: %v", name, sc.Refused[r.Hash()])
	}
}

func wantRefused(t *testing.T, sc *SlotChain, name string, r Record, want error) {
	t.Helper()
	if err := sc.Refused[r.Hash()]; !errors.Is(err, want) {
		t.Errorf("%s: got %v, want %v", name, err, want)
	}
}

func TestV2SlotChainSigners(t *testing.T) {
	devs, _ := oneDevice(t)
	// Enrollment: the identity key signs the first descriptors, then devices sign.
	s1 := makeSlot(t, slotSpec{seq: 1, action: "add", id: "s1"})
	s2 := makeSlot(t, slotSpec{seq: 2, parents: hs(s1), action: "add", id: "s2", kind: "recovery"})
	s3 := makeSlot(t, slotSpec{seq: 3, parents: hs(s2), action: "add", id: "s3", kind: "device", signer: "d1"})
	idLate := makeSlot(t, slotSpec{seq: 4, parents: hs(s3), action: "add", id: "s4"})
	stranger := makeSlot(t, slotSpec{seq: 4, parents: hs(s3), action: "add", id: "s5", signer: "d7"})
	wrongID := makeSlot(t, slotSpec{seq: 2, parents: hs(s1), action: "add", id: "s6", idKey: 2})
	noSuch := makeSlot(t, slotSpec{seq: 4, parents: hs(s3), action: "remove", id: "s9", signer: "d1"})
	sc := VerifySlotChain(tOrg, tAccount, identity1(t), devs, []Record{s1, s2, s3, idLate, stranger, wrongID, noSuch})
	for name, r := range map[string]Record{"identity record #1": s1, "identity run": s2, "device add": s3} {
		wantAccepted(t, sc, name, r)
	}
	wantRefused(t, sc, "identity key after a device record", idLate, ErrSigner)
	wantRefused(t, sc, "a device the chain never added", stranger, ErrSigner)
	wantRefused(t, sc, "a key the identity version doesn't name", wrongID, ErrSignature)
	wantRefused(t, sc, "removing an unlisted slot", noSuch, ErrChain)
	if len(sc.Heads) != 1 || sc.Heads[0] != s3.Hash() || len(sc.Slots) != 3 {
		t.Fatalf("heads %d, slots %v", len(sc.Heads), sc.Slots)
	}
	// With no device chain (a web enrollment) only the identity key signs.
	if sc := VerifySlotChain(tOrg, tAccount, identity1(t), nil, []Record{s1, s2, s3}); len(sc.Accepted) != 2 {
		t.Errorf("web enrollment accepted %d", len(sc.Accepted))
	}
	// Hosted mode has no passphrase slot kind.
	if _, err := NewRecord(TypeSlot, tOrg, s(tAccount), s("s7"), s("passphrase"), kemPub(t, 7), u(4), prev(s3.Hash()), s("add"), emptyList); err == nil {
		t.Error("a passphrase slot descriptor was built")
	}
}

func hs(rs ...Record) [][32]byte {
	var out [][32]byte
	for _, r := range rs {
		out = append(out, r.Hash())
	}
	return out
}

// A revoked device signs on the slot chain only at or before the slot head its revoke names.
func TestV2SlotChainRevokedDevice(t *testing.T) {
	s1 := makeSlot(t, slotSpec{seq: 1, action: "add", id: "s1"})
	s2 := makeSlot(t, slotSpec{seq: 2, parents: hs(s1), action: "add", id: "s2", signer: "d1"})
	after := makeSlot(t, slotSpec{seq: 3, parents: hs(s2), action: "remove", id: "s1", signer: "d1"})
	d1 := makeDevice(t, devSpec{seq: 1, action: "add", device: "d1"})
	d2 := makeDevice(t, devSpec{seq: 2, parents: hs(d1), action: "add", device: "d2", signer: "d1"})
	rv := makeDevice(t, devSpec{seq: 3, parents: hs(d2), action: "revoke", device: "d1", signer: "d2",
		cutoffs: []Cutoff{{ChainID: ChainID("slot", tAccount), Head: s2.Hash(), Current: true}}})
	devs := VerifyDeviceChain(tOrg, tAccount, identity1(t), []Record{d1, d2, rv})
	if !devs.Revoked["d1"] {
		t.Fatal("d1 not revoked")
	}
	sc := VerifySlotChain(tOrg, tAccount, identity1(t), devs, []Record{s1, s2, after})
	wantAccepted(t, sc, "the revoked device's record before its cutoff", s2)
	wantRefused(t, sc, "the revoked device's record after its cutoff", after, ErrEnded)
	// A revoke naming no slot head leaves the device nothing on the slot chain.
	rv0 := makeDevice(t, devSpec{seq: 3, parents: hs(d2), action: "revoke", device: "d1", signer: "d2"})
	sc = VerifySlotChain(tOrg, tAccount, identity1(t), VerifyDeviceChain(tOrg, tAccount, identity1(t), []Record{d1, d2, rv0}), []Record{s1, s2})
	wantRefused(t, sc, "a device ended with no slot cutoff", s2, ErrEnded)
}

// After a reset the new identity key signs the run that follows the slot head its bundle
// names; the replaced identity key signs only up to that head.
func TestV2SlotChainReset(t *testing.T) {
	s1 := makeSlot(t, slotSpec{seq: 1, action: "add", id: "s1"})
	s2 := makeSlot(t, slotSpec{seq: 2, parents: hs(s1), action: "add", id: "s2"})
	rm := makeSlot(t, slotSpec{seq: 3, parents: hs(s2), action: "remove", id: "s1", idVer: 2, idKey: 2})
	add := makeSlot(t, slotSpec{seq: 4, parents: hs(rm), action: "add", id: "s3", idVer: 2, idKey: 2})
	oldAfter := makeSlot(t, slotSpec{seq: 5, parents: hs(add), action: "remove", id: "s2"})
	h2 := s2.Hash()
	ids := []IdentityEpoch{
		{Version: "1", Key: sigKey(t, 1).Public(), Ended: true, SlotEndHeads: [][32]byte{h2}},
		{Version: "2", Key: sigKey(t, 2).Public(), SlotStart: &h2},
	}
	sc := VerifySlotChain(tOrg, tAccount, ids, nil, []Record{s1, s2, rm, add, oldAfter})
	for name, r := range map[string]Record{"old identity's #1": s1, "old identity in its kept part": s2, "reset's first record": rm, "reset run": add} {
		wantAccepted(t, sc, name, r)
	}
	wantRefused(t, sc, "the replaced identity after its cutoff", oldAfter, ErrSigner)
	oldRun := makeSlot(t, slotSpec{seq: 3, parents: hs(s2), action: "add", id: "s5"})
	wantRefused(t, VerifySlotChain(tOrg, tAccount, ids, nil, []Record{s1, s2, oldRun}), "the replaced identity's run past its cutoff", oldRun, ErrSigner)
	// The new identity key doesn't sign before its start.
	early := makeSlot(t, slotSpec{seq: 2, parents: hs(s1), action: "add", id: "s4", idVer: 2, idKey: 2})
	sc = VerifySlotChain(tOrg, tAccount, ids, nil, []Record{s1, s2, early})
	wantRefused(t, sc, "the new identity before its slot start", early, ErrSigner)
	// A record whose every parent is refused is a gap, not a new record #1.
	idsNoKept := []IdentityEpoch{{Version: "1", Key: sigKey(t, 1).Public(), Ended: true}, ids[1]}
	sc = VerifySlotChain(tOrg, tAccount, idsNoKept, nil, []Record{s1, early})
	wantRefused(t, sc, "a record on a refused record #1", early, ErrGap)
	// Two starts: neither is.
	other := makeSlot(t, slotSpec{seq: 1, action: "add", id: "s5"})
	sc = VerifySlotChain(tOrg, tAccount, identity1(t), nil, []Record{s1, other, s2})
	wantRefused(t, sc, "a second record #1", other, ErrRoots)
	wantRefused(t, sc, "the first record #1 beside a second", s1, ErrRoots)
	wantRefused(t, sc, "a record on a refused start", s2, ErrGap)
	// A version two bundles name with different keys signs nothing.
	conflict := []IdentityEpoch{{Version: "1", Key: sigKey(t, 1).Public(), Conflict: true}}
	if sc := VerifySlotChain(tOrg, tAccount, conflict, nil, []Record{s1}); len(sc.Accepted) != 0 {
		t.Error("a conflicting identity version signed record #1")
	}
}

// A fork wraps nothing until a re-anchor states the dominator's slots minus every branch
// removal or replacement, with no branch addition.
func TestV2SlotChainFork(t *testing.T) {
	devs, _ := oneDevice(t)
	s1 := makeSlot(t, slotSpec{seq: 1, action: "add", id: "s1"})
	s2 := makeSlot(t, slotSpec{seq: 2, parents: hs(s1), action: "add", id: "s2"})
	s3 := makeSlot(t, slotSpec{seq: 3, parents: hs(s2), action: "add", id: "s3", kind: "recovery"})
	a := makeSlot(t, slotSpec{seq: 4, parents: hs(s3), action: "remove", id: "s1", signer: "d1"})
	b := makeSlot(t, slotSpec{seq: 4, parents: hs(s3), action: "add", id: "s4", signer: "d1"})
	b2 := makeSlot(t, slotSpec{seq: 5, parents: hs(b), action: "add", id: "s2", key: 0x99, signer: "d1"}) // replaces s2
	recs := []Record{s1, s2, s3, a, b, b2}
	sc := VerifySlotChain(tOrg, tAccount, identity1(t), devs, recs)
	if len(sc.Heads) != 2 || sc.Slots != nil {
		t.Fatalf("a fork has %d heads, slots %v", len(sc.Heads), sc.Slots)
	}
	right := []Slot{slotOf(t, "s3", "recovery", 0)}
	cases := map[string][]Slot{
		"keeps a removed slot":     {slotOf(t, "s1", "", 0), slotOf(t, "s3", "recovery", 0)},
		"keeps a replaced slot":    {slotOf(t, "s2", "", 0), slotOf(t, "s3", "recovery", 0)},
		"takes the replacement":    {slotOf(t, "s2", "", 0x99), slotOf(t, "s3", "recovery", 0)},
		"takes a branch addition":  {slotOf(t, "s3", "recovery", 0), slotOf(t, "s4", "", 0)},
		"drops a dominator's slot": nil,
	}
	for name, st := range cases {
		re := makeSlot(t, slotSpec{seq: 6, parents: hs(a, b2), action: "re-anchor", signer: "d1", state: st})
		sc := VerifySlotChain(tOrg, tAccount, identity1(t), devs, append(recs, re))
		wantRefused(t, sc, "a re-anchor that "+name, re, ErrReanchor)
	}
	re := makeSlot(t, slotSpec{seq: 6, parents: hs(a, b2), action: "re-anchor", signer: "d1", state: right})
	sc = VerifySlotChain(tOrg, tAccount, identity1(t), devs, append(recs, re))
	wantAccepted(t, sc, "the re-anchor", re)
	if len(sc.Heads) != 1 || len(sc.Slots) != 1 {
		t.Errorf("after the re-anchor: heads %d, slots %v", len(sc.Heads), sc.Slots)
	}
	// A re-anchor keeping several slots states them as one sorted list, whatever order a
	// state map yields them in.
	c1 := makeSlot(t, slotSpec{seq: 1, action: "add", id: "s1"})
	c2 := makeSlot(t, slotSpec{seq: 2, parents: hs(c1), action: "add", id: "s2"})
	bx := makeSlot(t, slotSpec{seq: 3, parents: hs(c2), action: "add", id: "s3", signer: "d1"})
	by := makeSlot(t, slotSpec{seq: 3, parents: hs(c2), action: "add", id: "s4", signer: "d1"})
	both := makeSlot(t, slotSpec{seq: 4, parents: hs(bx, by), action: "re-anchor", signer: "d1",
		state: []Slot{slotOf(t, "s2", "", 0), slotOf(t, "s1", "", 0)}})
	for range 20 {
		sc := VerifySlotChain(tOrg, tAccount, identity1(t), devs, []Record{c1, c2, bx, by, both})
		wantAccepted(t, sc, "a re-anchor keeping two slots", both)
		if len(sc.Slots) != 2 {
			t.Fatalf("after a two-slot re-anchor: %v", sc.Slots)
		}
	}
	// The identity key re-anchors too; a non-merge with two parents is refused.
	reID := makeSlot(t, slotSpec{seq: 6, parents: hs(a, b2), action: "re-anchor", state: right})
	wantAccepted(t, VerifySlotChain(tOrg, tAccount, identity1(t), devs, append(recs, reID)), "an identity re-anchor", reID)
	// A re-anchor starts no identity run.
	runOn := makeSlot(t, slotSpec{seq: 7, parents: hs(reID), action: "add", id: "s6"})
	wantRefused(t, VerifySlotChain(tOrg, tAccount, identity1(t), devs, append(recs, reID, runOn)), "an identity add after its re-anchor", runOn, ErrSigner)
	// Only an identity version no change ended re-anchors, even inside its kept part.
	x := makeSlot(t, slotSpec{seq: 7, parents: hs(reID), action: "add", id: "s6", signer: "d1"})
	ended := []IdentityEpoch{{Version: "1", Key: sigKey(t, 1).Public(), Ended: true, SlotEndHeads: hs(x)}}
	wantRefused(t, VerifySlotChain(tOrg, tAccount, ended, devs, append(recs, reID, x)), "an ended identity's re-anchor", reID, ErrSigner)
	// A record built on a refused re-anchor has both fork heads as parents: only a merge may.
	bad := makeSlot(t, slotSpec{seq: 6, parents: hs(a, b2), action: "re-anchor", signer: "d1", state: nil})
	on := makeSlot(t, slotSpec{seq: 7, parents: hs(bad), action: "add", id: "s5", signer: "d1"})
	wantRefused(t, VerifySlotChain(tOrg, tAccount, identity1(t), devs, append(recs, bad, on)), "an add on a refused re-anchor", on, ErrChain)
}

// WrapSlots: a new account key version goes only to stored slots matching a signed descriptor
// at the head the current bundle names.
func TestV2WrapSlots(t *testing.T) {
	devs, _ := oneDevice(t)
	s1 := makeSlot(t, slotSpec{seq: 1, action: "add", id: "s1"})
	s2 := makeSlot(t, slotSpec{seq: 2, parents: hs(s1), action: "add", id: "s2", kind: "recovery"})
	s3 := makeSlot(t, slotSpec{seq: 3, parents: hs(s2), action: "add", id: "s3", kind: "device", signer: "d1"})
	bundleAt := func(r Record) *BundleChain {
		h := r.Hash()
		return VerifyBundles(tOrg, tAccount, []Record{makeBundle(t, bundleSpec{version: 1, slotHead: h[:]})})
	}
	stored := []Slot{slotOf(t, "s1", "", 0), slotOf(t, "s2", "recovery", 0), slotOf(t, "s3", "device", 0),
		slotOf(t, "s8", "passkey", 0), // a passkey a web session added: no descriptor
	}
	id1 := sigKey(t, 1).Public().Bytes()
	sc := VerifySlotChain(tOrg, tAccount, identity1(t), devs, []Record{s1, s2, s3})
	got, err := sc.WrapSlots(bundleAt(s3), "1", id1, stored)
	if err != nil || len(got) != 3 {
		t.Fatalf("wrap slots %v, %v", got, err)
	}
	// A stored key that differs from its descriptor gets no wrap, whatever its account-wrap says.
	swapped := []Slot{slotOf(t, "s1", "", 0x55), slotOf(t, "s2", "passkey", 0)}
	if got, _ := sc.WrapSlots(bundleAt(s3), "1", id1, swapped); len(got) != 0 {
		t.Errorf("wrapped to a slot unlike its descriptor: %v", got)
	}
	// Compromise recovery retires the passkey and recovery slots: nothing new reaches them.
	r1 := makeSlot(t, slotSpec{seq: 4, parents: hs(s3), action: "remove", id: "s1", signer: "d1"})
	r2 := makeSlot(t, slotSpec{seq: 5, parents: hs(r1), action: "remove", id: "s2", signer: "d1"})
	after := VerifySlotChain(tOrg, tAccount, identity1(t), devs, []Record{s1, s2, s3, r1, r2})
	if got, err := after.WrapSlots(bundleAt(r2), "1", id1, stored); err != nil || len(got) != 1 || got[0].ID != "s3" {
		t.Errorf("after the recovery's removes: %v, %v", got, err)
	}
	// A server that serves the post-recovery bundle with the slot chain cut before the removes
	// gets no wrap at all.
	if _, err := sc.WrapSlots(bundleAt(r2), "1", id1, stored); !errors.Is(err, ErrSlot) {
		t.Errorf("truncated slot chain: %v", err)
	}
	// Nor does a forked slot chain, or a bundle chain without one head.
	fork := makeSlot(t, slotSpec{seq: 4, parents: hs(s3), action: "add", id: "s9", signer: "d1"})
	forked := VerifySlotChain(tOrg, tAccount, identity1(t), devs, []Record{s1, s2, s3, r1, fork})
	for _, head := range []Record{r1, fork} {
		if _, err := forked.WrapSlots(bundleAt(head), "1", id1, stored); !errors.Is(err, ErrSlot) {
			t.Errorf("forked slot chain, bundle at one head: %v", err)
		}
	}
	b1 := makeBundle(t, bundleSpec{version: 1, slotHead: hb(s3.Hash())})
	b2a := makeBundle(t, bundleSpec{version: 2, parents: hs(b1), slotHead: hb(s3.Hash()), inVer: 2, inKey: 0x52})
	b2b := makeBundle(t, bundleSpec{version: 2, parents: hs(b1), slotHead: hb(s3.Hash()), inVer: 2, inKey: 0x53})
	if _, err := sc.WrapSlots(VerifyBundles(tOrg, tAccount, []Record{b1, b2a, b2b}), "1", id1, stored); !errors.Is(err, ErrSlot) {
		t.Errorf("forked bundle chain: %v", err)
	}
	// A reset the user hasn't confirmed: the server's new identity key signs a slot after s3 and
	// its bundle names it. Under the pinned identity nothing is wrapped until the user confirms.
	h3 := s3.Hash()
	evil := makeSlot(t, slotSpec{seq: 4, parents: hs(s3), action: "add", id: "s7", idVer: 2, idKey: 2})
	reset := makeBundle(t, bundleSpec{version: 2, parents: hs(b1), idVer: 2, idKey: 2, slotHead: hb(evil.Hash()),
		cutoffs: []Cutoff{{ChainID("slot", tAccount), h3, true}}})
	ids := []IdentityEpoch{
		{Version: "1", Key: sigKey(t, 1).Public(), Ended: true, SlotEndHeads: [][32]byte{h3}},
		{Version: "2", Key: sigKey(t, 2).Public(), SlotStart: &h3},
	}
	rsc := VerifySlotChain(tOrg, tAccount, ids, devs, []Record{s1, s2, s3, evil})
	wantAccepted(t, rsc, "the reset identity's slot", evil)
	bc := VerifyBundles(tOrg, tAccount, []Record{b1, reset})
	withEvil := append(stored, slotOf(t, "s7", "", 0))
	if got, err := rsc.WrapSlots(bc, "1", id1, withEvil); !errors.Is(err, ErrSlot) {
		t.Errorf("an unconfirmed reset's slot was wrapped to: %v, %v", got, err)
	}
	if got, err := rsc.WrapSlots(bc, "2", sigKey(t, 2).Public().Bytes(), withEvil); err != nil || len(got) != 4 {
		t.Errorf("after confirming the new identity: %v, %v", got, err)
	}
}
