package contentkey

import (
	"bytes"
	"testing"
)

func makeWrap(t testing.TB, signer *person, dev string, target *person, version uint64, ct []byte) Record {
	t.Helper()
	r := mustRecord(t, TypeWrap, tOrg, s("calendar"), s("C"), u(version), s("account"), s(target.acct), u(1), target.bh(), sum(ct))
	if dev == "" {
		return signed(t, r, idRef(signer.acct, 1), nameKey(t, signer.acct+"/id"))
	}
	return signer.sign(t, r, dev)
}

func verifyWrap(w Record, ct []byte, kc *KeyChain, dir Directory) error {
	_, err := VerifyWrap(w, ct, kc, dir)
	return err
}

// Security round 10: a wrap holds only to the version and target its binding entry names, and an
// entry binds only a wrap of its own record's version. An ended holder's Rule 2 rotate can't
// vouch for a wrap of the clean rotation that follows it.
func TestV2WrapFollowsItsBindingEntry(t *testing.T) {
	alice, bob := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1")
	dir := directory(alice, bob)
	gr1 := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", account: bob, role: "editor"})
	c1 := makeChain(t, alice, "a1", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{alice}})
	c2 := makeChain(t, alice, "a1", chainSpec{seq: 2, version: 1, parents: p(c1), reason: "share", holders: []*person{alice}, pending: []*person{bob}, head: hp(gr1)})
	gr2 := makeGrant(t, alice, "a1", grantSpec{seq: 2, parents: p(gr1), action: "revoke", account: bob, cutoffs: []Cutoff{cutAt("calendar", "C", c2.Hash())}})
	in := KeyChainIn{Owner: "alice", Dir: dir, Authority: grants(Grants{Calendar: "C", Owner: "alice", Dir: dir}, gr1, gr2)}
	stale, forged := []byte("bob's wrap of v2"), []byte("bob's wrap claiming v3")
	c3 := makeChain(t, bob, "b1", chainSpec{seq: 3, version: 2, parents: p(c2), reason: "rotate", key: 6, holders: []*person{alice, bob}, head: hp(gr1),
		wraps: [][32]byte{[32]byte(sum(stale))}})
	c3x := makeChain(t, bob, "b1", chainSpec{seq: 3, version: 2, parents: p(c2), reason: "rotate", key: 6, holders: []*person{alice, bob}, head: hp(gr1),
		wraps: [][32]byte{[32]byte(sum(forged))}, wrapAt: 3})
	c4 := makeChain(t, alice, "a1", chainSpec{seq: 4, version: 3, parents: p(c3), reason: "rotate", key: 7, holders: []*person{alice}, head: hp(gr2)})
	c4x := makeChain(t, alice, "a1", chainSpec{seq: 4, version: 3, parents: p(c3x), reason: "rotate", key: 7, holders: []*person{alice}, head: hp(gr2)})
	kc := calChain(in, c1, c2, c3, c4)
	accepted(t, kc.Refused, c3, c4)
	untrusted, err := VerifyWrap(makeWrap(t, bob, "b1", alice, 2, stale), stale, kc, dir)
	if err != nil || !untrusted {
		t.Fatalf("a Rule 2 record's wrap of its own version: untrusted %v, %v", untrusted, err)
	}
	groupKind := bob.sign(t, mustRecord(t, TypeWrap, tOrg, s("calendar"), s("C"), u(2), s("group"), s("alice"), u(1), alice.bh(), sum(stale)), "b1")
	for name, err := range map[string]error{
		"a wrap claiming a version its entry doesn't name": verifyWrap(makeWrap(t, bob, "b1", alice, 3, stale), stale, kc, dir),
		"a wrap to a target its entry doesn't name":        verifyWrap(makeWrap(t, bob, "b1", bob, 2, stale), stale, kc, dir),
		"a wrap to a target kind its entry doesn't name":   verifyWrap(groupKind, stale, kc, dir),
	} {
		if err == nil {
			t.Errorf("%s: verified", name)
		}
	}
	// The entry names the clean version 3; its record is version 2, so it binds nothing.
	kc = calChain(in, c1, c2, c3x, c4x)
	accepted(t, kc.Refused, c3x, c4x)
	if !kc.Untrusted[2] || kc.Untrusted[3] {
		t.Fatalf("untrusted %v", kc.Untrusted)
	}
	if len(kc.Wraps) != 0 || verifyWrap(makeWrap(t, bob, "b1", alice, 3, forged), forged, kc, dir) == nil {
		t.Fatal("an ended holder's Rule 2 record vouched for a wrap of the clean version")
	}
}

func TestV2SignedWraps(t *testing.T) {
	alice, bob := newPerson(t, "alice", "a1", "a2"), newPerson(t, "bob", "b1")
	dir := directory(alice, bob)
	in := KeyChainIn{Scope: "calendar", ID: "C", Owner: "alice", Dir: dir}
	bound, loose := []byte("wrap to alice"), []byte("wrap to bob")
	c1 := makeChain(t, alice, "a2", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{alice}, wraps: [][32]byte{[32]byte(sum(bound))}})
	kc := VerifyKeyChain(tOrg, in, []Record{c1})
	w := makeWrap(t, alice, "a2", alice, 1, bound)
	lw := makeWrap(t, alice, "a2", bob, 1, loose)
	if err := verifyWrap(w, bound, kc, dir); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"a wrap whose bytes differ":               verifyWrap(w, loose, kc, dir),
		"a wrap by a device alice never added":    verifyWrap(makeWrap(t, alice, "a9", alice, 1, bound), bound, kc, dir),
		"a wrap signed by another account":        verifyWrap(makeWrap(t, bob, "b1", alice, 1, bound), bound, kc, directory(bob)),
		"a wrap to a version the chain lacks":     verifyWrap(makeWrap(t, alice, "a2", alice, 7, bound), bound, kc, dir),
		"an identity-signed wrap the chain lacks": verifyWrap(makeWrap(t, alice, "", alice, 1, loose), loose, kc, dir),
	} {
		if err == nil {
			t.Errorf("%s: verified", name)
		}
	}
	if verifyWrap(lw, loose, kc, dir) == nil {
		t.Fatal("a wrap no chain record binds verified")
	}
	// After the wrapper's revocation, a bound wrap still opens on a device that first receives
	// it then.
	alice.revoke(t, "a2", cutAt("calendar", "C", c1.Hash()))
	dir = directory(alice, bob)
	if err := verifyWrap(w, bound, kc, dir); err != nil {
		t.Fatalf("a bound wrap after its wrapper's revocation: %v", err)
	}
	// A web enrollment's self-wrap by the identity key, bound by its record #1.
	idw := []byte("enrollment self-wrap")
	c1id := makeChain(t, alice, "", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{alice}, wraps: [][32]byte{[32]byte(sum(idw))}})
	if err := verifyWrap(makeWrap(t, alice, "", alice, 1, idw), idw, VerifyKeyChain(tOrg, in, []Record{c1id}), dir); err != nil {
		t.Fatalf("enrollment self-wrap: %v", err)
	}
	// Security round 14: under a replaced identity key the self-wrap is reported untrusted, even
	// against a chain judged before the change; under a conflicting version it is refused.
	kcID := VerifyKeyChain(tOrg, in, []Record{c1id})
	if untrusted, err := VerifyWrap(makeWrap(t, alice, "", alice, 1, idw), idw, kcID, identitiesEdited(dir, "alice", endedIdentity(t))); err != nil || !untrusted {
		t.Errorf("a self-wrap by a replaced identity key: untrusted %v, %v", untrusted, err)
	}
	if err := verifyWrap(makeWrap(t, alice, "", alice, 1, idw), idw, kcID, identitiesEdited(dir, "alice", conflictingIdentity(t))); err == nil {
		t.Error("a self-wrap by a conflicting identity version verified")
	}
}

func makeAccountWrap(t testing.TB, p *person, dev string, version uint64, wrap []byte) Record {
	t.Helper()
	r := mustRecord(t, TypeAccountWrap, tOrg, s(p.acct), s("slot1"), kemPub(t, 0x33), u(version), sum(wrap))
	if dev == "" {
		return r
	}
	return p.sign(t, r, dev)
}

func TestV2AccountWraps(t *testing.T) {
	alice, bob := newPerson(t, "alice", "a1", "a2"), newPerson(t, "bob", "b1")
	right, _ := KeyPairFromSeed(bytes.Repeat([]byte{0x41}, 32)) // the account key alice's bundle names
	wrong, _ := KeyPairFromSeed(bytes.Repeat([]byte{0x42}, 32))
	wrap := []byte("account wrap")
	signedW, unsigned := makeAccountWrap(t, alice, "a1", 1, wrap), makeAccountWrap(t, alice, "", 1, wrap)
	if err := VerifyAccountWrap(signedW, wrap, "device", true, alice.acc, right); err != nil {
		t.Fatal(err)
	}
	if err := VerifyAccountWrap(unsigned, wrap, "passkey", false, alice.acc, right); err != nil {
		t.Fatalf("an unverified web session's passkey wrap: %v", err)
	}
	for name, err := range map[string]error{
		"an unsigned wrap on a device slot":         VerifyAccountWrap(unsigned, wrap, "device", false, alice.acc, nil),
		"an unsigned wrap on a signed slot":         VerifyAccountWrap(unsigned, wrap, "recovery", true, alice.acc, nil),
		"a wrap signed by another account's device": VerifyAccountWrap(makeAccountWrap(t, bob, "b1", 1, wrap), wrap, "device", true, alice.acc, nil),
		"an unsigned wrap opening another key":      VerifyAccountWrap(unsigned, wrap, "passkey", false, alice.acc, wrong),
		"a signed wrap opening another key":         VerifyAccountWrap(signedW, wrap, "device", true, alice.acc, wrong),
		"a wrap for a version no bundle names":      VerifyAccountWrap(makeAccountWrap(t, alice, "a1", 2, wrap), wrap, "device", true, alice.acc, right),
		"a wrap whose bytes differ":                 VerifyAccountWrap(signedW, []byte("other"), "device", true, alice.acc, nil),
		"a wrap a2 claims but a1 signed":            VerifyAccountWrap(signed(t, makeAccountWrap(t, alice, "", 1, wrap), devRef("alice", "a2"), nameKey(t, "alice/a1")), wrap, "device", true, alice.acc, nil),
	} {
		if err == nil {
			t.Errorf("%s: verified", name)
		}
	}
}

func makePreviousKey(t testing.TB, p *person, dev string, older *KeyPair, ct []byte) Record {
	t.Helper()
	r := mustRecord(t, TypePreviousKey, tOrg, s(p.acct), u(1), older.PublicKey(), u(2), sum(ct))
	if dev == "" {
		return r
	}
	return p.sign(t, r, dev)
}

func TestV2PreviousKeyRows(t *testing.T) {
	alice := newPerson(t, "alice", "a1", "a2")
	older, _ := KeyPairFromSeed(bytes.Repeat([]byte{0x41}, 32))
	other, _ := KeyPairFromSeed(bytes.Repeat([]byte{0x42}, 32))
	ct := []byte("previous key row")
	pk := makePreviousKey(t, alice, "a2", older, ct)
	if err := VerifyPreviousKey(pk, ct, alice.acc, older); err != nil {
		t.Fatal(err)
	}
	alice.revoke(t, "a2", cutAt("calendar", "C", hashOf("c")))
	if err := VerifyPreviousKey(pk, ct, alice.acc, older); err != nil {
		t.Fatalf("after its signer's revocation: %v", err)
	}
	for name, err := range map[string]error{
		"an unsigned row":                      VerifyPreviousKey(makePreviousKey(t, alice, "", older, ct), ct, alice.acc, nil),
		"a row signed by a device never added": VerifyPreviousKey(makePreviousKey(t, alice, "a9", older, ct), ct, alice.acc, nil),
		"a row opening another key":            VerifyPreviousKey(pk, ct, alice.acc, other),
		"a row naming a key its bundle lacks":  VerifyPreviousKey(makePreviousKey(t, alice, "a1", other, ct), ct, alice.acc, other),
		"a row whose bytes differ":             VerifyPreviousKey(pk, []byte("x"), alice.acc, nil),
		"a row a2 claims but a1 signed":        VerifyPreviousKey(signed(t, makePreviousKey(t, alice, "", older, ct), devRef("alice", "a2"), nameKey(t, "alice/a1")), ct, alice.acc, nil),
	} {
		if err == nil {
			t.Errorf("%s: verified", name)
		}
	}
}
