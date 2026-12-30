package contentkey

import (
	"errors"
	"maps"
	"slices"
	"testing"
)

func calChain(in KeyChainIn, recs ...Record) *KeyChain {
	in.Scope, in.ID = "calendar", "C"
	return VerifyKeyChain(tOrg, in, recs)
}

func TestV2CalendarKeyChain(t *testing.T) {
	alice, bob, carol := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1"), newPerson(t, "carol", "c1")
	dir := directory(alice, bob, carol)
	gr1 := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", account: bob, role: "editor"})
	gr2 := makeGrant(t, alice, "a1", grantSpec{seq: 2, parents: p(gr1), action: "grant", account: carol, role: "reader"})
	in := KeyChainIn{Owner: "alice", Dir: dir, Authority: grants(Grants{Calendar: "C", Owner: "alice", Dir: dir}, gr1, gr2)}
	c1 := makeChain(t, alice, "a1", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{alice}, wraps: [][32]byte{hashOf("w")}})
	c2 := makeChain(t, alice, "a1", chainSpec{seq: 2, version: 1, parents: p(c1), reason: "share", holders: []*person{alice, bob}, head: hp(gr1)})
	c3 := makeChain(t, bob, "b1", chainSpec{seq: 3, version: 2, parents: p(c2), reason: "rotate", key: 2, holders: []*person{alice, bob, carol}, head: hp(gr2)})
	kc := calChain(in, c1, c2, c3)
	accepted(t, kc.Refused, c1, c2, c3)
	if kc.Due || len(kc.Versions) != 2 || len(kc.Wraps[hashOf("w")]) != 1 || kc.Wraps[hashOf("w")][0] != (WrapBinding{Wrapper: "alice", Version: 1, TargetKind: "account", TargetID: "alice"}) {
		t.Fatalf("due %v versions %d", kc.Due, len(kc.Versions))
	}
	for name, r := range map[string]Record{
		"a reader's rotate":                makeChain(t, carol, "c1", chainSpec{seq: 4, version: 3, parents: p(c3), reason: "rotate", key: 3, holders: []*person{alice, bob, carol}, head: hp(gr2)}),
		"a rotate whose holders differ":    makeChain(t, bob, "b1", chainSpec{seq: 4, version: 3, parents: p(c3), reason: "rotate", key: 3, holders: []*person{alice, bob}, head: hp(gr2)}),
		"a head older than its parent's":   makeChain(t, bob, "b1", chainSpec{seq: 4, version: 3, parents: p(c3), reason: "rotate", key: 3, holders: []*person{alice, bob}, head: hp(gr1)}),
		"a version that skips":             makeChain(t, bob, "b1", chainSpec{seq: 4, version: 5, parents: p(c3), reason: "rotate", key: 3, holders: []*person{alice, bob, carol}, head: hp(gr2)}),
		"a share under a new key":          makeChain(t, bob, "b1", chainSpec{seq: 4, version: 2, parents: p(c3), reason: "share", key: 9, holders: []*person{alice, bob, carol}, head: hp(gr2)}),
		"a head never served":              makeChain(t, bob, "b1", chainSpec{seq: 4, version: 3, parents: p(c3), reason: "rotate", key: 3, holders: []*person{alice, bob, carol}, head: &[32]byte{9}}),
		"a share that names no grant head": makeChain(t, alice, "a1", chainSpec{seq: 4, version: 2, parents: p(c3), reason: "share", key: 2, holders: []*person{alice, bob, carol}}),
	} {
		if calChain(in, c1, c2, c3, r).Refused[r.Hash()] == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Once the calendar has grants, a share names a grant head even when its parent names none.
	noHead := makeChain(t, alice, "a1", chainSpec{seq: 2, version: 1, parents: p(c1), reason: "share", holders: []*person{alice, bob}})
	refusedWith(t, calChain(in, c1, noHead).Refused, noHead)
	t.Run("the owner changed the key before the first grant", func(t *testing.T) {
		r2 := makeChain(t, alice, "a1", chainSpec{seq: 2, version: 2, parents: p(c1), reason: "rotate", key: 2, holders: []*person{alice}})
		r3 := makeChain(t, alice, "a1", chainSpec{seq: 3, version: 2, parents: p(r2), reason: "share", key: 2, holders: []*person{alice, bob, carol}, head: hp(gr2)})
		for _, recs := range [][]Record{{c1, r2}, {c1, r2, r3}} {
			kc := calChain(in, recs...)
			accepted(t, kc.Refused, recs...)
			if len(kc.Heads) != 1 || kc.Due || len(kc.Untrusted) != 0 || len(kc.Versions) != 2 {
				t.Fatalf("%d records: heads %d due %v untrusted %v versions %d", len(recs), len(kc.Heads), kc.Due, kc.Untrusted, len(kc.Versions))
			}
		}
		rotate := func(by *person, dev string, parent Record, seq uint64, holders ...*person) Record {
			return makeChain(t, by, dev, chainSpec{seq: seq, version: 2, parents: p(parent), reason: "rotate", key: 3, holders: holders})
		}
		for name, c := range map[string]struct {
			before []Record
			r      Record
		}{
			"by somebody else":              {[]Record{c1}, rotate(bob, "b1", c1, 2, alice)},
			"with somebody else as holder":  {[]Record{c1}, rotate(alice, "a1", c1, 2, alice, bob)},
			"after a record with a head":    {[]Record{c1, c2}, rotate(alice, "a1", c2, 3, alice)},
			"without the owner as a holder": {[]Record{c1}, rotate(alice, "a1", c1, 2, bob)},
		} {
			if calChain(in, append(c.before, c.r)...).Refused[c.r.Hash()] == nil {
				t.Errorf("a new key that names no grant head, %s: accepted", name)
			}
		}
	})
	t.Run("a share is missing from what was served", func(t *testing.T) {
		create := makeChain(t, alice, "a1", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{alice}})
		early := makeChain(t, alice, "a1", chainSpec{seq: 2, version: 2, parents: p(create), reason: "rotate", key: 2, holders: []*person{alice}})
		cut := []Cutoff{{ChainID: ChainID("calendar", "C"), Head: create.Hash(), Current: true}}
		toBob := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", account: bob, role: "reader"})
		noBob := makeGrant(t, alice, "a1", grantSpec{seq: 2, parents: p(toBob), action: "revoke", account: bob, cutoffs: cut})
		toCarol := makeGrant(t, alice, "a1", grantSpec{seq: 3, parents: p(noBob), action: "grant", account: carol, role: "reader"})
		noCarol := makeGrant(t, alice, "a1", grantSpec{seq: 4, parents: p(toCarol), action: "revoke", account: carol, cutoffs: cut})
		again := makeGrant(t, alice, "a1", grantSpec{seq: 3, parents: p(noBob), action: "grant", account: bob, role: "reader"})
		after := makeChain(t, alice, "a1", chainSpec{seq: 3, version: 3, parents: p(early), reason: "rotate", key: 3, holders: []*person{alice}, head: hp(noBob)})
		pending := makeChain(t, alice, "a1", chainSpec{seq: 3, version: 3, parents: p(early), reason: "rotate", key: 3, holders: []*person{alice, bob}, pending: []*person{bob}, head: hp(toBob)})
		shared := makeChain(t, alice, "a1", chainSpec{seq: 3, version: 2, parents: p(early), reason: "share", key: 2, holders: []*person{alice, bob}, head: hp(again)})
		anew := makeChain(t, alice, "a1", chainSpec{seq: 3, version: 3, parents: p(early), reason: "rotate", key: 3, holders: []*person{alice, bob}, head: hp(again)})
		for name, c := range map[string]struct {
			grants, recs []Record
			due          bool
		}{
			"record #1, let in and removed since":        {[]Record{toBob, noBob}, []Record{create}, true},
			"a new key, let in and removed since":        {[]Record{toBob, noBob}, []Record{create, early}, true},
			"let in and not removed":                     {[]Record{toBob}, []Record{create, early}, false},
			"let in, removed and let in again":           {[]Record{toBob, noBob, again}, []Record{create, early}, true},
			"let in again and given the same key":        {[]Record{toBob, noBob, again}, []Record{create, early, shared}, true},
			"let in again and given a new key":           {[]Record{toBob, noBob, again}, []Record{create, early, anew}, false},
			"a new key after the removal":                {[]Record{toBob, noBob}, []Record{create, early, after}, false},
			"the next member let in after it":            {[]Record{toBob, noBob, toCarol}, []Record{create, early, after}, false},
			"the next member let in and removed as well": {[]Record{toBob, noBob, toCarol, noCarol}, []Record{create, early, after}, true},
			"waiting in the newest record, then removed": {[]Record{toBob, noBob}, []Record{create, early, pending}, true},
		} {
			kc := calChain(KeyChainIn{Owner: "alice", Dir: dir, Authority: grants(Grants{Calendar: "C", Owner: "alice", Dir: dir}, c.grants...)}, c.recs...)
			accepted(t, kc.Refused, c.recs...)
			if kc.Due != c.due {
				t.Errorf("%s: due %v, want %v", name, kc.Due, c.due)
			}
		}
	})
	t.Run("web enrollment: record #1 by the owner's identity key", func(t *testing.T) {
		c1id := makeChain(t, alice, "", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{alice}})
		accepted(t, calChain(in, c1id).Refused, c1id)
		byBob := makeChain(t, bob, "", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{bob}})
		refusedWith(t, calChain(in, byBob).Refused, byBob)
		// Security round 14: a replaced identity key's record #1 stays readable only under Rule 2,
		// so no client writes under its key; a version two bundles name with different keys signs
		// nothing, whichever entry holds the real key.
		ended := in
		ended.Dir = identitiesEdited(dir, "alice", endedIdentity(t))
		kc := calChain(ended, c1id)
		accepted(t, kc.Refused, c1id)
		if !kc.Untrusted[1] || !kc.Due {
			t.Errorf("a replaced identity key's record #1: untrusted %v due %v", kc.Untrusted[1], kc.Due)
		}
		conflict := in
		conflict.Dir = identitiesEdited(dir, "alice", conflictingIdentity(t))
		refusedWith(t, calChain(conflict, c1id).Refused, c1id)
	})
	t.Run("a fork halts writes until a resolve naming every head", func(t *testing.T) {
		x := makeChain(t, alice, "a1", chainSpec{seq: 4, version: 3, parents: p(c3), reason: "rotate", key: 3, holders: []*person{alice, bob, carol}, head: hp(gr2)})
		y := makeChain(t, bob, "b1", chainSpec{seq: 4, version: 3, parents: p(c3), reason: "rotate", key: 4, holders: []*person{alice, bob, carol}, head: hp(gr2)})
		if kc := calChain(in, c1, c2, c3, x, y); len(kc.Heads) != 2 {
			t.Fatalf("heads %d", len(kc.Heads))
		}
		res := makeChain(t, alice, "a1", chainSpec{seq: 5, version: 4, parents: p(x, y), reason: "resolve", key: 5, holders: []*person{alice, bob, carol}, head: hp(gr2)})
		kc := calChain(in, c1, c2, c3, x, y, res)
		accepted(t, kc.Refused, res)
		if len(kc.Heads) != 1 {
			t.Fatal("the resolve didn't end the fork")
		}
		oneHead := makeChain(t, alice, "a1", chainSpec{seq: 5, version: 4, parents: p(x), reason: "rotate", key: 5, holders: []*person{alice, bob, carol}, head: hp(gr2)})
		if kc := calChain(in, c1, c2, c3, x, y, oneHead); len(kc.Heads) != 2 {
			t.Fatal("a record naming one head ended the fork")
		}
	})
}

// Round 12 Gemini H1 (removed pending signer) and Rule 2: after a grant ending names c2, the
// ended holder's rotation stays readable, untrusted, and makes the chain due; a clean rotation
// by a current holder clears it.
func TestV2KeyChainRule2(t *testing.T) {
	alice, bob := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1")
	dir := directory(alice, bob)
	gr1 := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", account: bob, role: "editor"})
	c1 := makeChain(t, alice, "a1", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{alice}})
	c2 := makeChain(t, alice, "a1", chainSpec{seq: 2, version: 1, parents: p(c1), reason: "share", holders: []*person{alice}, pending: []*person{bob}, head: hp(gr1)})
	gr2 := makeGrant(t, alice, "a1", grantSpec{seq: 2, parents: p(gr1), action: "revoke", account: bob, cutoffs: []Cutoff{cutAt("calendar", "C", c2.Hash())}})
	in := KeyChainIn{Owner: "alice", Dir: dir, Authority: grants(Grants{Calendar: "C", Owner: "alice", Dir: dir}, gr1, gr2)}
	c3 := makeChain(t, bob, "b1", chainSpec{seq: 3, version: 2, parents: p(c2), reason: "rotate", key: 6, holders: []*person{alice, bob}, head: hp(gr1)})
	kc := calChain(in, c1, c2, c3)
	accepted(t, kc.Refused, c3)
	if !kc.Untrusted[2] || !kc.Due {
		t.Fatalf("untrusted %v due %v", kc.Untrusted, kc.Due)
	}
	c4 := makeChain(t, alice, "a1", chainSpec{seq: 4, version: 3, parents: p(c3), reason: "rotate", key: 7, holders: []*person{alice}, head: hp(gr2)})
	kc = calChain(in, c1, c2, c3, c4)
	accepted(t, kc.Refused, c4)
	if kc.Untrusted[3] || kc.Due || !kc.Untrusted[2] {
		t.Fatalf("after a clean rotation: untrusted %v due %v", kc.Untrusted, kc.Due)
	}
	// EE4(4), M2: a part under a Rule 2 version, a version the chain doesn't reach, or a worker
	// or inbox key is untrusted; one under a superseded version is untrusted only if it arrived
	// after the client saw the rotate.
	part := func(ref string, v uint64) PartV2 {
		p := PartV2{Ref: ref, KeyVersion: v}
		if ref == RefWorker {
			p.WorkerKey = "00"
		}
		return p
	}
	for name, untrusted := range map[string]bool{
		"under the clean version":              kc.PartUntrusted(part(RefCalendar, 3), 9, 0),
		"under v1, before the rotate was seen": kc.PartUntrusted(part(RefCalendar, 1), 4, 5),
		"under v1, the rotate not yet seen":    kc.PartUntrusted(part(RefCalendar, 1), 9, 0),
	} {
		if untrusted {
			t.Errorf("a part %s is untrusted", name)
		}
	}
	for name, untrusted := range map[string]bool{
		"under the Rule 2 version":            kc.PartUntrusted(part(RefCalendar, 2), 1, 0),
		"under v1, after the rotate was seen": kc.PartUntrusted(part(RefCalendar, 1), 6, 5),
		"under a version the chain lacks":     kc.PartUntrusted(part(RefCalendar, 9), 1, 0),
		"under a worker key":                  kc.PartUntrusted(part(RefWorker, 3), 1, 0),
		"under an inbox key":                  kc.PartUntrusted(part(RefInbox, 3), 1, 0),
	} {
		if !untrusted {
			t.Errorf("a part %s is trusted", name)
		}
	}
	// A version made while the holder still held the grant (in the kept part) keeps its trust.
	c3ok := makeChain(t, bob, "b1", chainSpec{seq: 2, version: 2, parents: p(c1), reason: "rotate", key: 6, holders: []*person{alice, bob}, head: hp(gr1)})
	gr2b := makeGrant(t, alice, "a1", grantSpec{seq: 2, parents: p(gr1), action: "revoke", account: bob, cutoffs: []Cutoff{cutAt("calendar", "C", c3ok.Hash())}})
	in.Authority = grants(Grants{Calendar: "C", Owner: "alice", Dir: dir}, gr1, gr2b)
	kc = calChain(in, c1, c3ok)
	if kc.Untrusted[2] {
		t.Fatal("a version in the kept part lost its trust")
	}
	if !kc.Due {
		t.Fatal("holders the grants no longer cover didn't make the chain due")
	}
}

// Round 9 Gemini H3: Rule 2 against the forward rule on a group chain. D1's cutoff names r3;
// Bob's r4; D1's r5 = add(Puppet), an accepted link whose addition is void; Puppet's rotate g5
// stays readable and makes the group due; Bob's g6 on g5 verifies and rotates. A g5 with a bad
// signature, a wrap its record doesn't bind, or a roster head never served is refused.
func TestV2GroupKeyChainRule2(t *testing.T) {
	alice, bob, puppet, x := newPerson(t, "alice", "a1", "d1"), newPerson(t, "bob", "b1"), newPerson(t, "puppet", "p1"), newPerson(t, "x", "x1")
	r1 := makeRoster(t, x, "x1", rosterSpec{seq: 1, action: "add", member: alice})
	r2 := makeRoster(t, alice, "a1", rosterSpec{seq: 2, parents: p(r1), action: "add", member: bob})
	r3 := makeRoster(t, bob, "b1", rosterSpec{seq: 3, parents: p(r2), action: "add", member: x})
	alice.revoke(t, "d1", cutAt("roster", "G", r3.Hash()))
	dir := directory(alice, bob, puppet, x)
	r4 := makeRoster(t, bob, "b1", rosterSpec{seq: 4, parents: p(r3), action: "remove", member: x, cutoffs: []Cutoff{cutAt("group", "G", hashOf("g"))}})
	r5 := makeRoster(t, alice, "d1", rosterSpec{seq: 5, parents: p(r4), action: "add", member: puppet})
	roster := VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, r3, r4, r5})
	if !roster.Void["puppet"] {
		t.Fatal("puppet's addition isn't void")
	}
	in := KeyChainIn{Scope: "group", ID: "G", Dir: dir, Authority: roster}
	g1 := makeChain(t, alice, "a1", chainSpec{scope: "group", seq: 1, version: 1, reason: "create", holders: []*person{alice, bob}, head: hp(r2)})
	g5 := makeChain(t, puppet, "p1", chainSpec{scope: "group", seq: 2, version: 2, parents: p(g1), reason: "rotate", key: 5, holders: []*person{alice, bob, puppet}, head: hp(r5)})
	g6 := makeChain(t, bob, "b1", chainSpec{scope: "group", seq: 3, version: 3, parents: p(g5), reason: "rotate", key: 6, holders: []*person{alice, bob}, head: hp(r5)})
	kc := VerifyKeyChain(tOrg, in, []Record{g1, g5})
	accepted(t, kc.Refused, g1, g5)
	if !kc.Untrusted[2] || !kc.Due {
		t.Fatalf("puppet's version: untrusted %v due %v", kc.Untrusted, kc.Due)
	}
	kc = VerifyKeyChain(tOrg, in, []Record{g1, g5, g6})
	accepted(t, kc.Refused, g6)
	if kc.Due {
		t.Fatal("bob's clean rotation left the group due")
	}
	bad := g5
	bad.Sigs = []Signature{{Signer: g5.Sigs[0].Signer, Sig: g6.Sigs[0].Sig}}
	never := makeChain(t, puppet, "p1", chainSpec{scope: "group", seq: 2, version: 2, parents: p(g1), reason: "rotate", key: 5, holders: []*person{alice, bob}, head: &[32]byte{7}})
	nonMember := makeChain(t, x, "x1", chainSpec{scope: "group", seq: 2, version: 2, parents: p(g1), reason: "rotate", key: 5, holders: []*person{alice, bob}, head: hp(r2)})
	for name, r := range map[string]Record{"bad signature": bad, "roster head never served": never, "a non-member's rotate": nonMember} {
		if VerifyKeyChain(tOrg, in, []Record{g1, r}).Refused[r.Hash()] == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := VerifyKeyChain(tOrg, in, []Record{g1, never}).Refused[never.Hash()]; !errors.Is(err, ErrGap) {
		t.Fatalf("unserved head: %v", err)
	}
}

// A share missing from what was served leaves no holder to compare: the roster alone says that a member
// left since the group's key was made, also once they are back.
func TestV2GroupKeyChainAfterARemoval(t *testing.T) {
	alice, bob := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1")
	dir := directory(alice, bob)
	first := makeRoster(t, bob, "b1", rosterSpec{seq: 1, action: "add", member: alice})
	in := makeRoster(t, alice, "a1", rosterSpec{seq: 2, parents: p(first), action: "add", member: bob})
	out := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(in), action: "remove", member: bob, cutoffs: []Cutoff{cutAt("group", "G", hashOf("g"))}})
	back := makeRoster(t, alice, "a1", rosterSpec{seq: 4, parents: p(out), action: "add", member: bob})
	create := makeChain(t, alice, "a1", chainSpec{scope: "group", seq: 1, version: 1, reason: "create", holders: []*person{alice}, head: hp(first)})
	anew := makeChain(t, alice, "a1", chainSpec{scope: "group", seq: 2, version: 2, parents: p(create), reason: "rotate", key: 2, holders: []*person{alice, bob}, head: hp(back)})

	// The same member again with a new account key, and with the key they had but compared.
	oldBob := *bob
	id := nameKey(t, "bob/id")
	newKey := signed(t, mustRecord(t, TypeBundle, tOrg, s("bob"), s("bob@example.com"), u(2), prev(bob.bundle.Hash()), u(1),
		id.Public().Bytes(), u(2), kemPub(t, 0x42), u(1), kemPub(t, 0x51), nil, nil, cutoffs()), idRef("bob", 1), id)
	bc := VerifyBundles(tOrg, "bob", []Record{bob.bundle, newKey})
	accepted(t, bc.Refused, bob.bundle, newKey)
	bob.bundle, bob.acc = newKey, &Account{Bundles: bc, Devices: bob.acc.Devices}
	dir = directory(alice, bob)
	cut := []Cutoff{cutAt("group", "G", hashOf("g"))}
	replaced := makeRoster(t, bob, "b1", rosterSpec{seq: 3, parents: p(in), action: "add", member: bob, cutoffs: cut})
	compared := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(in), action: "add", member: &oldBob, compared: "yes", cutoffs: cut})
	afterIt := makeChain(t, alice, "a1", chainSpec{scope: "group", seq: 2, version: 2, parents: p(create), reason: "rotate", key: 2, holders: []*person{alice, bob}, head: hp(replaced)})
	for name, c := range map[string]struct {
		roster, recs []Record
		due          bool
	}{
		"added":                          {[]Record{first, in}, []Record{create}, false},
		"added and removed":              {[]Record{first, in, out}, []Record{create}, true},
		"added, removed and added":       {[]Record{first, in, out, back}, []Record{create}, true},
		"a new key after they came back": {[]Record{first, in, out, back}, []Record{create, anew}, false},
		"added again with new keys":      {[]Record{first, in, replaced}, []Record{create}, true},
		"a new key after that":           {[]Record{first, in, replaced}, []Record{create, afterIt}, false},
		"compared, with the same keys":   {[]Record{first, in, compared}, []Record{create}, false},
	} {
		roster := VerifyRoster(tOrg, "G", dir, nil, c.roster)
		accepted(t, roster.Refused, c.roster...)
		kc := VerifyKeyChain(tOrg, KeyChainIn{Scope: "group", ID: "G", Dir: dir, Authority: roster}, c.recs)
		accepted(t, kc.Refused, c.recs...)
		if kc.Due != c.due {
			t.Errorf("%s: due %v, want %v", name, kc.Due, c.due)
		}
	}
}

// identitiesEdited is dir with acct's identity epochs passed through edit, the rest shared.
func identitiesEdited(dir Directory, acct string, edit func([]IdentityEpoch) []IdentityEpoch) Directory {
	out := maps.Clone(dir)
	a := *dir[acct]
	bc := *a.Bundles
	bc.Identities = edit(slices.Clone(bc.Identities))
	a.Bundles = &bc
	out[acct] = &a
	return out
}

// endedIdentity ends version "1" with an accepted identity change to version "2".
func endedIdentity(t testing.TB) func([]IdentityEpoch) []IdentityEpoch {
	return func(ids []IdentityEpoch) []IdentityEpoch {
		for i := range ids {
			ids[i].Ended = ids[i].Version == "1"
		}
		return append(ids, IdentityEpoch{Version: "2", Key: sigKey(t, 0x77).Public()})
	}
}

// conflictingIdentity has two bundles name version "1" with different keys, the real key last.
func conflictingIdentity(t testing.TB) func([]IdentityEpoch) []IdentityEpoch {
	return func(ids []IdentityEpoch) []IdentityEpoch {
		var out []IdentityEpoch
		for _, e := range ids {
			if e.Version == "1" {
				e.Conflict = true
				out = append(out, IdentityEpoch{Version: "1", Key: sigKey(t, 0x78).Public(), Conflict: true})
			}
			out = append(out, e)
		}
		return out
	}
}
