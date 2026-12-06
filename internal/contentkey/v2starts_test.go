package contentkey

import (
	"errors"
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
