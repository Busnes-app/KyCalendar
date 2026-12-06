package contentkey

import (
	"bytes"
	"errors"
	"slices"
	"testing"
)

// PR security review on #284 (P1): a chain has one start. A second genesis or record #1, served
// beside the real one, gives its signer no authority: every start is refused, so the chain
// has none until the extra one is withdrawn.
func TestV2SecondStartGivesNoAuthority(t *testing.T) {
	adm, mal, bob, alice := newPerson(t, "admin", "z1"), newPerson(t, "mallory", "m1"), newPerson(t, "bob", "b1"), newPerson(t, "alice", "a1")
	dir := directory(adm, mal, bob, alice)
	t.Run("org root", func(t *testing.T) {
		g1 := makeRoot(t, adm, "z1", rootSpec{seq: 1, action: "genesis", admin: adm, policy: "admin-signed"})
		g2 := makeRoot(t, mal, "m1", rootSpec{seq: 1, action: "genesis", admin: mal, policy: "admin-signed"})
		root := VerifyOrgRoot(tOrg, dir, nil, []Record{g1, g2})
		for _, g := range []Record{g1, g2} {
			if !errors.Is(root.Refused[g.Hash()], ErrRoots) {
				t.Fatalf("genesis: %v", root.Refused[g.Hash()])
			}
		}
		if len(root.Admins) != 0 || root.Policy() != "admin-signed" {
			t.Fatalf("admins %v, policy %s: a second genesis must not loosen the policy", root.Admins, root.Policy())
		}
		ros := makeRoster(t, mal, "m1", rosterSpec{seq: 1, action: "add", member: bob})
		refusedWith(t, VerifyRoster(tOrg, "G", dir, root, []Record{ros}).Refused, ros)
		gr := makeGrant(t, mal, "m1", grantSpec{seq: 1, action: "grant", account: bob, role: "reader"})
		refusedWith(t, VerifyGrants(tOrg, Grants{Calendar: "C", Dir: dir, Root: root}, []Record{gr}).Refused, gr)
	})
	t.Run("roster", func(t *testing.T) {
		r1 := makeRoster(t, bob, "b1", rosterSpec{seq: 1, action: "add", member: alice})
		r2 := makeRoster(t, mal, "m1", rosterSpec{seq: 1, action: "add", member: adm})
		c := VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2})
		if !errors.Is(c.Refused[r1.Hash()], ErrRoots) || !errors.Is(c.Refused[r2.Hash()], ErrRoots) {
			t.Fatalf("record #1s: %v, %v", c.Refused[r1.Hash()], c.Refused[r2.Hash()])
		}
	})
	t.Run("key chain", func(t *testing.T) {
		gr1 := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", account: bob, role: "editor"})
		in := KeyChainIn{Owner: "alice", Dir: dir, Authority: grants(Grants{Calendar: "C", Owner: "alice", Dir: dir}, gr1)}
		c1 := makeChain(t, alice, "a1", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{alice}})
		c2 := makeChain(t, bob, "b1", chainSpec{seq: 1, version: 1, reason: "create", key: 7, holders: []*person{alice, bob}, head: hp(gr1)})
		accepted(t, calChain(in, c2).Refused, c2) // alone, bob's create stands
		kc := calChain(in, c1, c2)
		if !errors.Is(kc.Refused[c1.Hash()], ErrRoots) || !errors.Is(kc.Refused[c2.Hash()], ErrRoots) || len(kc.Versions) != 0 {
			t.Fatalf("creates: %v, %v; versions %d", kc.Refused[c1.Hash()], kc.Refused[c2.Hash()], len(kc.Versions))
		}
	})
	t.Run("a key record whose parents are all refused is not a start", func(t *testing.T) {
		in := KeyChainIn{Owner: "alice", Dir: dir}
		bad := makeChain(t, mal, "m1", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{mal}}) // refused: not the owner
		next := makeChain(t, alice, "a1", chainSpec{seq: 2, version: 1, parents: p(bad), reason: "create", key: 3, holders: []*person{alice}})
		kc := calChain(in, bad, next)
		refusedWith(t, kc.Refused, bad)
		if !errors.Is(kc.Refused[next.Hash()], ErrGap) {
			t.Fatalf("orphan: %v", kc.Refused[next.Hash()])
		}
	})
	t.Run("a record whose parents are all refused is not a start", func(t *testing.T) {
		self := makeRoster(t, alice, "a1", rosterSpec{seq: 1, action: "add", member: alice}) // refused: self-signed
		next := makeRoster(t, bob, "b1", rosterSpec{seq: 2, parents: p(self), action: "add", member: adm})
		c := VerifyRoster(tOrg, "G", dir, nil, []Record{self, next})
		refusedWith(t, c.Refused, self)
		if !errors.Is(c.Refused[next.Hash()], ErrGap) {
			t.Fatalf("orphan: %v", c.Refused[next.Hash()])
		}
	})
}

// PR security review on #284 (P1): a group grant vouches for the roster line its head is on.
// A member only a competing branch added gets nothing through it.
func TestV2GroupGrantFollowsItsRosterLine(t *testing.T) {
	alice, bob, carol, mal, x := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1"), newPerson(t, "carol", "c1"),
		newPerson(t, "mallory", "m1"), newPerson(t, "x", "x1")
	dir := directory(alice, bob, carol, mal, x)
	r1 := makeRoster(t, x, "x1", rosterSpec{seq: 1, action: "add", member: alice})
	r2 := makeRoster(t, alice, "a1", rosterSpec{seq: 2, parents: p(r1), action: "add", member: bob})
	side := makeRoster(t, alice, "a1", rosterSpec{seq: 2, parents: p(r1), action: "add", member: mal})
	gr1 := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", group: "G", role: "manager", rh: r2.Hash()})
	in := Grants{Calendar: "C", Owner: "alice", Dir: dir, Rosters: map[string]*AuthChain{"G": VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, side})}}
	byBob := makeGrant(t, bob, "b1", grantSpec{seq: 2, parents: p(gr1), action: "grant", account: carol, role: "reader"})
	byMal := makeGrant(t, mal, "m1", grantSpec{seq: 2, parents: p(gr1), action: "grant", account: carol, role: "reader"})
	accepted(t, grants(in, gr1, byBob).Refused, byBob)
	refusedWith(t, grants(in, gr1, byMal).Refused, byMal)
	// And on the key chain: mal can't rotate through G.
	kin := KeyChainIn{Owner: "alice", Dir: dir, Authority: grants(in, gr1), Rosters: in.Rosters}
	c1 := makeChain(t, alice, "a1", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{alice}})
	rot := makeChain(t, mal, "m1", chainSpec{seq: 2, version: 2, parents: p(c1), reason: "rotate", key: 2, holders: []*person{alice}, head: hp(gr1)})
	refusedWith(t, calChain(kin, c1, rot).Refused, rot)
}

// PR review on #284 (Guide): an authorization chain that hits the round cap is refused whole,
// and the org root built from it doesn't panic.
func TestV2AuthChainRoundCap(t *testing.T) {
	adm := newPerson(t, "admin", "z1")
	g := makeRoot(t, adm, "z1", rootSpec{seq: 1, action: "genesis", admin: adm, policy: "confirm"})
	defer func(n int) { maxChainRounds = n }(maxChainRounds)
	maxChainRounds = 0
	root := VerifyOrgRoot(tOrg, directory(adm), nil, []Record{g})
	if !errors.Is(root.Refused[g.Hash()], ErrTooLong) || len(root.Admins) != 0 || root.Policy() != "admin-signed" {
		t.Fatalf("refused %v admins %v policy %s", root.Refused[g.Hash()], root.Admins, root.Policy())
	}
}

// PR security review on #284, round 3 (P1): routes are length-prefixed tuples matched field by
// field. Under "|"-joined routes and a prefix match, account "x" took the authority of a real
// admin or member "x|y".
func TestV2RoutesMatchExactAccounts(t *testing.T) {
	real, atk, bob, alice := newPerson(t, "x|y", "r1"), newPerson(t, "x", "k1"), newPerson(t, "bob", "b1"), newPerson(t, "alice", "a1")
	dir := directory(real, atk, bob, alice)
	t.Run("admin", func(t *testing.T) {
		g := makeRoot(t, real, "r1", rootSpec{seq: 1, action: "genesis", admin: real, policy: "admin-signed"})
		root := VerifyOrgRoot(tOrg, dir, nil, []Record{g})
		accepted(t, root.Refused, g)
		byReal := makeRoster(t, real, "r1", rosterSpec{seq: 1, action: "add", member: bob})
		accepted(t, VerifyRoster(tOrg, "G", dir, root, []Record{byReal}).Refused, byReal)
		byAtk := makeRoster(t, atk, "k1", rosterSpec{seq: 1, action: "add", member: bob})
		// Not an admin under admin-signed: refused, or narrowed so its addition is void.
		if c := VerifyRoster(tOrg, "G", dir, root, []Record{byAtk}); c.Refused[byAtk.Hash()] == nil && (!c.Narrowed[byAtk.Hash()] || len(c.states[byAtk.Hash()].m) != 0) {
			t.Fatal("account x acted as admin x|y")
		}
	})
	t.Run("member", func(t *testing.T) {
		r1 := makeRoster(t, bob, "b1", rosterSpec{seq: 1, action: "add", member: real})
		gr1 := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", group: "G", role: "manager", rh: r1.Hash()})
		in := Grants{Calendar: "C", Owner: "alice", Dir: dir, Rosters: map[string]*AuthChain{"G": VerifyRoster(tOrg, "G", dir, nil, []Record{r1})}}
		byReal := makeGrant(t, real, "r1", grantSpec{seq: 2, parents: p(gr1), action: "grant", account: bob, role: "reader"})
		byAtk := makeGrant(t, atk, "k1", grantSpec{seq: 2, parents: p(gr1), action: "grant", account: bob, role: "reader"})
		accepted(t, grants(in, gr1, byReal).Refused, byReal)
		refusedWith(t, grants(in, gr1, byAtk).Refused, byAtk)
		kin := KeyChainIn{Owner: "alice", Dir: dir, Authority: grants(in, gr1), Rosters: in.Rosters}
		c1 := makeChain(t, alice, "a1", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{alice}})
		rot := makeChain(t, atk, "k1", chainSpec{seq: 2, version: 2, parents: p(c1), reason: "rotate", key: 2, holders: []*person{alice}, head: hp(gr1)})
		refusedWith(t, calChain(kin, c1, rot).Refused, rot)
	})
}

// PR review on #284, round 3 (Guide): walking back from a refused named head to its accepted
// ancestors visits each served record once, however many paths diamonds of refused records give.
func TestV2AcceptedAncestorsIsLinear(t *testing.T) {
	alice, bob, mal := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1"), newPerson(t, "mallory", "m1")
	dir := directory(alice, bob, mal)
	gr1 := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", account: bob, role: "editor"})
	recs := []Record{gr1}
	var level [][32]byte
	for _, role := range []string{"reader", "editor"} { // refused: mallory holds nothing
		r := makeGrant(t, mal, "m1", grantSpec{seq: 2, parents: p(gr1), action: "grant", account: mal, role: role})
		recs, level = append(recs, r), append(level, r.Hash())
	}
	for i := 0; i < 40; i++ { // each level's two re-anchors name both of the level below
		slices.SortFunc(level, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
		var next [][32]byte
		for _, role := range []string{"reader", "editor"} {
			bad := [][]byte{bindB(s("account"), s("nobody"), s(role), nil)} // a state no fork gives
			r := makeGrant(t, alice, "a1", grantSpec{seq: uint64(i + 3), parents: level, action: "re-anchor", state: bad})
			recs, next = append(recs, r), append(next, r.Hash())
		}
		level = next
	}
	auth := grants(Grants{Calendar: "C", Owner: "alice", Dir: dir}, recs...)
	top := level[0]
	if auth.Refused[top] == nil {
		t.Fatal("the top re-anchor was accepted")
	}
	if got := auth.acceptedAncestors(top); len(got) != 1 || got[0] != gr1.Hash() {
		t.Fatalf("accepted ancestors %d", len(got))
	}
}

// PR security review on #284, round 4 (P2): each ending keeps its own cutoffs, and a record
// stands only as far as the narrowest leaves it. Bob's removal names no grant-chain head, so
// he keeps nothing there; a later re-anchor that ends him again naming a grant head past his
// post-removal grant must not widen that.
func TestV2LaterEndingNeverWidens(t *testing.T) {
	alice, bob, carol, dan, x := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1"), newPerson(t, "carol", "c1"),
		newPerson(t, "dan", "d1"), newPerson(t, "x", "x1")
	dir := directory(alice, bob, carol, dan, x)
	r1 := makeRoster(t, x, "x1", rosterSpec{seq: 1, action: "add", member: alice})
	r2 := makeRoster(t, alice, "a1", rosterSpec{seq: 2, parents: p(r1), action: "add", member: bob})
	gr1 := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", group: "G", role: "manager", rh: r2.Hash()})
	byBob := makeGrant(t, bob, "b1", grantSpec{seq: 2, parents: p(gr1), action: "grant", account: carol, role: "reader"})
	rm := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "remove", member: bob, cutoffs: []Cutoff{cutAt("group", "G", hashOf("g"))}})
	side := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "add", member: dan})
	re := makeRoster(t, alice, "a1", rosterSpec{seq: 4, parents: p(rm, side), action: "re-anchor", state: []*person{alice},
		cutoffs: []Cutoff{cutAt("grant", "C", byBob.Hash())}})
	rc := VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, rm, side, re})
	accepted(t, rc.Refused, rm, side, re)
	if n := len(rc.Endings[memberRoute("G", "bob", memberVal(bob.bh(), "no"))]); n != 2 {
		t.Fatalf("bob's tuple has %d endings, want the removal's and the re-anchor's", n)
	}
	c := grants(Grants{Calendar: "C", Owner: "alice", Dir: dir, Rosters: map[string]*AuthChain{"G": rc}}, gr1, byBob)
	accepted(t, c.Refused, byBob)
	if st, _ := c.State(); !c.Narrowed[byBob.Hash()] || st[grantKey("account", "carol")] != "" {
		t.Fatalf("bob's post-removal grant: narrowed %v, grants %v", c.Narrowed[byBob.Hash()], st)
	}
}

// PR review on #284, round 6 (Guide): a holder signs with the best standing any of its grants
// gives. Group tuples sort before account ones, so a narrowed group route used to hide bob's
// direct manager grant.
func TestV2HolderTakesItsBestGrant(t *testing.T) {
	alice, bob, carol, x := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1"), newPerson(t, "carol", "c1"), newPerson(t, "x", "x1")
	dir := directory(alice, bob, carol, x)
	r1 := makeRoster(t, x, "x1", rosterSpec{seq: 1, action: "add", member: alice})
	r2 := makeRoster(t, alice, "a1", rosterSpec{seq: 2, parents: p(r1), action: "add", member: bob})
	rm := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "remove", member: bob, cutoffs: []Cutoff{cutAt("group", "G", hashOf("g"))}})
	in := Grants{Calendar: "C", Owner: "alice", Dir: dir, Rosters: map[string]*AuthChain{"G": VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, rm})}}
	gr1 := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", group: "G", role: "manager", rh: r2.Hash()})
	gr2 := makeGrant(t, alice, "a1", grantSpec{seq: 2, parents: p(gr1), action: "grant", account: bob, role: "manager"})
	byBob := makeGrant(t, bob, "b1", grantSpec{seq: 3, parents: p(gr2), action: "grant", account: carol, role: "reader"})
	c := grants(in, gr1, gr2, byBob)
	accepted(t, c.Refused, byBob)
	if st, _ := c.State(); c.Narrowed[byBob.Hash()] || st[grantKey("account", "carol")] == "" {
		t.Fatalf("bob's direct manager grant didn't stand: narrowed %v", c.Narrowed[byBob.Hash()])
	}
}

// PR review on #284, round 6 (Guide): EE6 handover on the key chain. With no holder left after
// the last group's revoke, an editor member of that group signs the handover; nobody else does.
func TestV2KeyChainHandover(t *testing.T) {
	bob, carol, adm, x := newPerson(t, "bob", "b1"), newPerson(t, "carol", "c1"), newPerson(t, "admin", "z1"), newPerson(t, "x", "x1")
	dir := directory(bob, carol, adm, x)
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{makeRoot(t, adm, "z1", rootSpec{seq: 1, action: "genesis", admin: adm, policy: "confirm"})})
	r1 := makeRoster(t, x, "x1", rosterSpec{seq: 1, action: "add", member: bob})
	rosters := map[string]*AuthChain{"G": VerifyRoster(tOrg, "G", dir, root, []Record{r1})}
	gin := Grants{Calendar: "C", Dir: dir, Root: root, Rosters: rosters}
	gr1 := makeGrant(t, adm, "z1", grantSpec{seq: 1, action: "grant", group: "G", role: "editor", rh: r1.Hash()})
	c1 := makeChain(t, bob, "b1", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{bob}, head: hp(gr1)})
	gr2 := makeGrant(t, bob, "b1", grantSpec{seq: 2, parents: p(gr1), action: "revoke", group: "G", cutoffs: []Cutoff{cutAt("calendar", "C", c1.Hash())}})
	in := KeyChainIn{Dir: dir, Authority: grants(gin, gr1, gr2), Rosters: rosters}
	accepted(t, in.Authority.Refused, gr1, gr2)
	ho := makeChain(t, bob, "b1", chainSpec{seq: 2, version: 1, parents: p(c1), reason: "handover", holders: []*person{bob}, head: hp(gr2)})
	kc := calChain(in, c1, ho)
	accepted(t, kc.Refused, c1, ho)
	if kc.Untrusted[1] {
		t.Fatal("the handover's version is untrusted")
	}
	byCarol := makeChain(t, carol, "c1", chainSpec{seq: 2, version: 1, parents: p(c1), reason: "handover", holders: []*person{carol}, head: hp(gr2)})
	refusedWith(t, calChain(in, c1, byCarol).Refused, byCarol)
	// Security on #284, round 12: on a personal calendar the owner is still a holder, so a
	// member of the group it revoked signs no handover.
	alice := newPerson(t, "alice", "l1")
	dir = directory(alice, bob, carol, adm, x)
	gin.Dir, gin.Owner = dir, "alice"
	in = KeyChainIn{Owner: "alice", Dir: dir, Authority: grants(gin, gr1, gr2), Rosters: rosters}
	accepted(t, in.Authority.Refused, gr1, gr2)
	c1o := makeChain(t, alice, "l1", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{alice}})
	hoO := makeChain(t, bob, "b1", chainSpec{seq: 2, version: 1, parents: p(c1o), reason: "handover", holders: []*person{alice}, head: hp(gr2)})
	kc = calChain(in, c1o, hoO)
	accepted(t, kc.Refused, c1o)
	refusedWith(t, kc.Refused, hoO)
}

// PR review on #284, round 8 (Guide): a device's standing comes from its own endings. A fork in
// its account's device chain (two concurrent adds) ends nobody, so the admin's genesis, signed
// by a device never ended, still stands.
func TestV2ForkedDeviceChainEndsNobody(t *testing.T) {
	a1, bob := newPerson(t, "a1", "x1", "x2"), newPerson(t, "bob", "b1")
	for _, d := range []string{"x3", "x4"} {
		r := mustRecord(t, TypeDevice, tOrg, s("a1"), u(3), prev(a1.devRecs[1].Hash()), s("add"), s(d), kemPub(t, 0x60),
			nameKey(t, "a1/"+d).Public().Bytes(), s("android"), cutoffs(), mustList())
		a1.devRecs = append(a1.devRecs, a1.sign(t, r, "x1"))
	}
	a1.reverify(t)
	if len(a1.heads()) != 2 {
		t.Fatalf("a1's device chain has %d heads, want a fork", len(a1.heads()))
	}
	dir := directory(a1, bob)
	g := makeRoot(t, a1, "x1", rootSpec{seq: 1, action: "genesis", admin: a1, policy: "admin-signed"})
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{g})
	accepted(t, root.Refused, g)
	ros := makeRoster(t, a1, "x2", rosterSpec{seq: 1, action: "add", member: bob})
	c := VerifyRoster(tOrg, "G", dir, root, []Record{ros})
	accepted(t, c.Refused, ros)
	if c.Narrowed[ros.Hash()] {
		t.Fatal("a record by a device never ended was narrowed because the device chain forked")
	}
}

// PR review on #284, round 9 (Guide): on a key-version chain an ended group member's record
// follows Rule 2 (kept readable, its version untrusted), judged by key-chain rules: never the
// authorization chains' "old parent" refusal, and never accepted from a void standing.
func TestV2EndedGroupMemberKeyRecordIsRule2(t *testing.T) {
	alice, bob, x := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1"), newPerson(t, "x", "x1")
	dir := directory(alice, bob, x)
	r1 := makeRoster(t, x, "x1", rosterSpec{seq: 1, action: "add", member: alice})
	r2 := makeRoster(t, alice, "a1", rosterSpec{seq: 2, parents: p(r1), action: "add", member: bob})
	gr1 := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", group: "G", role: "editor", rh: r2.Hash()})
	c1 := makeChain(t, alice, "a1", chainSpec{seq: 1, version: 1, reason: "create", holders: []*person{alice}, head: hp(gr1)})
	c2 := makeChain(t, alice, "a1", chainSpec{seq: 2, version: 1, parents: p(c1), reason: "share", holders: []*person{alice}, head: hp(gr1)})
	// Bob is removed; the removal keeps his key-chain records at or before c2.
	rm := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "remove", member: bob,
		cutoffs: []Cutoff{cutAt("calendar", "C", c2.Hash()), cutAt("group", "G", hashOf("g"))}})
	rosters := map[string]*AuthChain{"G": VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, rm})}
	in := KeyChainIn{Owner: "alice", Dir: dir, Authority: grants(Grants{Calendar: "C", Owner: "alice", Dir: dir, Rosters: rosters}, gr1), Rosters: rosters}
	// Bob rotates from c1, a parent strictly before the named head c2.
	rot := makeChain(t, bob, "b1", chainSpec{seq: 2, version: 2, parents: p(c1), reason: "rotate", key: 2, holders: []*person{alice}, head: hp(gr1)})
	kc := calChain(in, c1, c2, rot)
	accepted(t, kc.Refused, c1, c2, rot)
	if !kc.Untrusted[2] || kc.Untrusted[1] {
		t.Fatalf("untrusted %v: bob's version must be untrusted, alice's not", kc.Untrusted)
	}
}

// Guide on #284, round 13: a signer with several routes relies on the same one in every client,
// whatever order a map gives them: the best standing, then one no ending names, then the least.
func TestV2BestRouteIsDeterministic(t *testing.T) {
	ho, hn, hx := hashOf("a"), hashOf("n"), hashOf("x") // the ended old tuple sorts first
	old, cur, other := adminRoute("a2", ho[:]), adminRoute("a2", hn[:]), adminRoute("a2", hx[:])
	st := map[string]standing{old: full, cur: full, other: narrow}
	ended := map[string]bool{old: true, other: true}
	of := func(r string) (standing, bool) { return st[r], ended[r] }
	for i, cands := range [][]string{{old, cur, other}, {cur, other, old}, {other, old, cur}} {
		r, s, ok := bestRoute(cands, of)
		if !ok || r != cur || s != full {
			t.Fatalf("order %d: chose %x standing %v", i, r, s)
		}
	}
	// Two ended routes at the same standing: the least, in any order.
	ended[cur] = true
	least := min(old, cur)
	for i, cands := range [][]string{{old, cur}, {cur, old}} {
		if r, _, _ := bestRoute(cands, of); r != least {
			t.Fatalf("order %d: chose %x, want the least", i, r)
		}
	}
	// A better standing wins over a current tuple, even sorting after it.
	st[old], ended[old], st[cur], ended[cur] = narrow, false, full, true
	if r, _, _ := bestRoute([]string{cur, old}, of); r != cur {
		t.Fatal("a current tuple beat a better standing")
	}
}
