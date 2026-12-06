package contentkey

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"
)

func rootChainID() []byte { return ChainID("org-root", tOrg) }

func TestV2OrgRootAdmins(t *testing.T) {
	a1, a2, a3 := newPerson(t, "a1", "x1", "x2"), newPerson(t, "a2", "y1"), newPerson(t, "a3", "z1")
	dir := directory(a1, a2, a3)
	g := makeRoot(t, a1, "x1", rootSpec{seq: 1, action: "genesis", admin: a1, policy: "admin-signed"})
	add2 := makeRoot(t, a1, "x1", rootSpec{seq: 2, parents: p(g), action: "add-admin", admin: a2})
	o := VerifyOrgRoot(tOrg, dir, nil, []Record{g, add2})
	accepted(t, o.Refused, g, add2)
	if st, _ := o.State(); len(st) != 2 || o.Policy() != "admin-signed" {
		t.Fatalf("admins %v policy %s", st, o.Policy())
	}

	t.Run("refused records", func(t *testing.T) {
		for name, r := range map[string]Record{
			"add-admin by a non-admin":          makeRoot(t, a3, "z1", rootSpec{seq: 3, parents: p(add2), action: "add-admin", admin: a3}),
			"fresh add-admin with cutoffs":      makeRoot(t, a1, "x1", rootSpec{seq: 3, parents: p(add2), action: "add-admin", admin: a3, cutoffs: []Cutoff{cutAt("roster", "G", hashOf("r"))}}),
			"re-adding an admin's same tuple":   makeRoot(t, a1, "x1", rootSpec{seq: 3, parents: p(add2), action: "add-admin", admin: a2}),
			"policy by a non-admin":             makeRoot(t, a3, "z1", rootSpec{seq: 3, parents: p(add2), action: "policy", policy: "confirm", cutoffs: []Cutoff{cutAt("roster", "G", hashOf("r"))}}),
			"genesis naming another admin":      makeRoot(t, a3, "z1", rootSpec{seq: 1, action: "genesis", admin: a1, policy: "confirm"}),
			"remove-admin of a non-admin":       makeRoot(t, a1, "x1", rootSpec{seq: 3, parents: p(add2), action: "remove-admin", admin: a3, cutoffs: []Cutoff{cutAt("roster", "G", hashOf("r"))}}),
			"signed by a device a1 never added": makeRoot(t, a1, "x9", rootSpec{seq: 3, parents: p(add2), action: "domains", domains: []string{"acme.com"}}),
			"unapproved re-root":                makeRoot(t, a3, "z1", rootSpec{seq: 3, parents: p(add2), action: "re-root", admin: a3, policy: "admin-signed", cutoffs: []Cutoff{cutAt("roster", "G", hashOf("r"))}}),
		} {
			recs := []Record{g, add2, r}
			if name == "genesis naming another admin" {
				recs = []Record{r} // alone, so its own rule refuses it, not the second-start rule
			}
			o := VerifyOrgRoot(tOrg, dir, nil, recs)
			if o.Refused[r.Hash()] == nil {
				t.Errorf("%s: accepted", name)
			}
		}
	})
	t.Run("a replacement add-admin carries cutoffs and ends the old tuple", func(t *testing.T) {
		a2b := newPerson(t, "a2", "y1")
		a2b.bundle = signed(t, mustRecord(t, TypeBundle, tOrg, s("a2"), s("a2@example.com"), u(2), prev(a2.bundle.Hash()), u(1),
			nameKey(t, "a2/id").Public().Bytes(), u(1), kemPub(t, 0x41), u(2), kemPub(t, 0x52), nil, nil, cutoffs()), idRef("a2", 1), nameKey(t, "a2/id"))
		acc := &Account{Bundles: VerifyBundles(tOrg, "a2", []Record{a2.bundle, a2b.bundle}), Devices: a2.acc.Devices}
		d := directory(a1, a3)
		d["a2"] = acc
		cut := []Cutoff{cutAt("roster", "G", hashOf("r"))}
		re := makeRoot(t, a1, "x1", rootSpec{seq: 3, parents: p(add2), action: "add-admin", admin: a2b, cutoffs: cut})
		bare := makeRoot(t, a1, "x1", rootSpec{seq: 3, parents: p(add2), action: "add-admin", admin: a2b})
		o := VerifyOrgRoot(tOrg, d, nil, []Record{g, add2, re})
		accepted(t, o.Refused, re)
		if _, ended := o.Endings[adminRoute("a2", a2.bh())]; !ended {
			t.Fatal("the replaced admin tuple isn't ended")
		}
		refusedWith(t, VerifyOrgRoot(tOrg, d, nil, []Record{g, add2, bare}).Refused, bare)
	})
	t.Run("self-signed remove-admin; the removed admin's next record is refused", func(t *testing.T) {
		cut := []Cutoff{cutAt("roster", "G", hashOf("r"))}
		rm := makeRoot(t, a2, "y1", rootSpec{seq: 3, parents: p(add2), action: "remove-admin", admin: a2, cutoffs: cut})
		after := makeRoot(t, a2, "y1", rootSpec{seq: 4, parents: p(rm), action: "domains", domains: []string{"acme.com"}})
		o := VerifyOrgRoot(tOrg, dir, nil, []Record{g, add2, rm, after})
		accepted(t, o.Refused, rm)
		refusedWith(t, o.Refused, after)
	})
	t.Run("removing the last admin falls back to confirm at its cutoffs", func(t *testing.T) {
		cut := []Cutoff{cutAt("roster", "G", hashOf("r"))}
		rm := makeRoot(t, a1, "x1", rootSpec{seq: 2, parents: p(g), action: "remove-admin", admin: a1, cutoffs: cut})
		o := VerifyOrgRoot(tOrg, dir, nil, []Record{g, rm})
		accepted(t, o.Refused, rm)
		if o.Policy() != "confirm" || len(o.Transitions) != 2 || o.Transitions[1].Policy != "confirm" {
			t.Fatalf("policy %s, transitions %v", o.Policy(), o.Transitions)
		}
	})
	t.Run("approved re-root replaces the admins and extends the chain", func(t *testing.T) {
		cut := []Cutoff{cutAt("roster", "G", hashOf("r"))}
		rr := makeRoot(t, a3, "z1", rootSpec{seq: 3, parents: p(add2), action: "re-root", admin: a3, policy: "confirm", cutoffs: cut})
		o := VerifyOrgRoot(tOrg, dir, map[[32]byte]bool{rr.Hash(): true}, []Record{g, add2, rr})
		accepted(t, o.Refused, rr)
		st, _ := o.State()
		if len(st) != 1 || st["a3"] == "" || o.Policy() != "confirm" {
			t.Fatalf("admins %v policy %s", st, o.Policy())
		}
		for _, a := range []*person{a1, a2} {
			if _, ended := o.Endings[adminRoute(a.acct, a.bh())]; !ended {
				t.Fatalf("re-root didn't end %s", a.acct)
			}
		}
	})
}

// Round 9 Gemini H1: an unapproved re-root beside a real record forks nothing.
func TestV2UnapprovedReRootForksNothing(t *testing.T) {
	a1, a2, m := newPerson(t, "a1", "x1"), newPerson(t, "a2", "y1"), newPerson(t, "mallory", "m1")
	dir := directory(a1, a2, m)
	g := makeRoot(t, a1, "x1", rootSpec{seq: 1, action: "genesis", admin: a1, policy: "admin-signed"})
	r1 := makeRoot(t, a1, "x1", rootSpec{seq: 2, parents: p(g), action: "add-admin", admin: a2})
	r2a := makeRoot(t, a1, "x1", rootSpec{seq: 3, parents: p(r1), action: "domains", domains: []string{"acme.com"}})
	r2b := makeRoot(t, m, "m1", rootSpec{seq: 3, parents: p(r1), action: "re-root", admin: m, policy: "confirm", cutoffs: []Cutoff{cutAt("roster", "G", hashOf("r"))}})
	o := VerifyOrgRoot(tOrg, dir, nil, []Record{g, r1, r2a, r2b})
	refusedWith(t, o.Refused, r2b)
	if !sameHeads(o.Heads, r2a) {
		t.Fatal("an unapproved re-root forked the root")
	}
	if st, _ := o.State(); len(st) != 2 {
		t.Fatalf("admins %v", st)
	}
	// Approved, a re-root naming every head ends a fork.
	r2c := makeRoot(t, a2, "y1", rootSpec{seq: 3, parents: p(r1), action: "domains", domains: []string{"beta.com"}})
	rr := makeRoot(t, m, "m1", rootSpec{seq: 4, parents: p(r2a, r2c), action: "re-root", admin: m, policy: "confirm",
		domains: []string{"acme.com", "beta.com"}, cutoffs: []Cutoff{cutAt("roster", "G", hashOf("r"))}})
	o = VerifyOrgRoot(tOrg, dir, map[[32]byte]bool{rr.Hash(): true}, []Record{g, r1, r2a, r2c, rr})
	accepted(t, o.Refused, rr)
	if !sameHeads(o.Heads, rr) {
		t.Fatal("the approved re-root didn't end the fork")
	}
}

// Round 9 Opus H1, Gemini H2: a fork never drops a domain.
func TestV2DomainsThroughAFork(t *testing.T) {
	a1, a2 := newPerson(t, "a1", "x1"), newPerson(t, "a2", "y1")
	dir := directory(a1, a2)
	g := makeRoot(t, a1, "x1", rootSpec{seq: 1, action: "genesis", admin: a1, policy: "admin-signed"})
	r1 := makeRoot(t, a1, "x1", rootSpec{seq: 2, parents: p(g), action: "add-admin", admin: a2})
	d1 := makeRoot(t, a1, "x1", rootSpec{seq: 3, parents: p(r1), action: "domains", domains: []string{"acme.com", "beta.com"}})
	drop := makeRoot(t, a1, "x1", rootSpec{seq: 4, parents: p(d1), action: "domains", domains: []string{"beta.com"}})
	other := makeRoot(t, a2, "y1", rootSpec{seq: 4, parents: p(d1), action: "policy", policy: "admin-signed", cutoffs: []Cutoff{cutAt("roster", "G", hashOf("r"))}})
	o := VerifyOrgRoot(tOrg, dir, nil, []Record{g, r1, d1, drop, other})
	if len(o.Heads) != 2 || !slices.Contains(o.Domains(), "acme.com") {
		t.Fatalf("heads %d domains %v", len(o.Heads), o.Domains())
	}
	keeps := makeRoot(t, a2, "y1", rootSpec{seq: 5, parents: p(drop, other), action: "re-anchor", policy: "admin-signed",
		domains: []string{"acme.com", "beta.com"}, state: []*person{a1, a2}})
	omits := makeRoot(t, a2, "y1", rootSpec{seq: 5, parents: p(drop, other), action: "re-anchor", policy: "admin-signed",
		domains: []string{"beta.com"}, state: []*person{a1, a2}})
	o = VerifyOrgRoot(tOrg, dir, nil, []Record{g, r1, d1, drop, other, keeps})
	accepted(t, o.Refused, keeps)
	if !errors.Is(VerifyOrgRoot(tOrg, dir, nil, []Record{g, r1, d1, drop, other, omits}).Refused[omits.Hash()], ErrReanchor) {
		t.Fatal("a re-anchor that drops a domain verified")
	}
}

// Round 11 Gemini H1: a branch-added admin's removal qualifies at its branch parent; the
// re-anchor keeps the removal and its cutoffs, adds nobody, and is signed by an admin at D.
func TestV2BranchAddedRevoker(t *testing.T) {
	a1, a2, a3 := newPerson(t, "a1", "x1"), newPerson(t, "a2", "y1"), newPerson(t, "a3", "z1")
	dir := directory(a1, a2, a3)
	g := makeRoot(t, a1, "x1", rootSpec{seq: 1, action: "genesis", admin: a1, policy: "admin-signed"})
	r0 := makeRoot(t, a1, "x1", rootSpec{seq: 2, parents: p(g), action: "add-admin", admin: a2})
	r1 := makeRoot(t, a1, "x1", rootSpec{seq: 3, parents: p(r0), action: "add-admin", admin: a3})
	cut := []Cutoff{cutAt("roster", "G", hashOf("r"))}
	r2 := makeRoot(t, a3, "z1", rootSpec{seq: 4, parents: p(r1), action: "remove-admin", admin: a1, cutoffs: cut})
	r1b := makeRoot(t, a2, "y1", rootSpec{seq: 3, parents: p(r0), action: "domains", domains: []string{"acme.com"}})
	re := makeRoot(t, a2, "y1", rootSpec{seq: 5, parents: p(r2, r1b), action: "re-anchor", policy: "admin-signed",
		domains: []string{"acme.com"}, state: []*person{a2}})
	for _, order := range permutations([]Record{r1, r2, r1b, re}) {
		o := VerifyOrgRoot(tOrg, dir, nil, append([]Record{g, r0}, order...))
		accepted(t, o.Refused, r1, r2, r1b, re)
		st, _ := o.State()
		if len(st) != 1 || st["a2"] == "" {
			t.Fatalf("re-anchor state %v", st)
		}
		if _, ended := o.Endings[adminRoute("a1", a1.bh())]; !ended {
			t.Fatal("r2's cutoffs aren't effective")
		}
	}
	// Signed by A1, whom a branch removed, the same re-anchor is refused.
	byA1 := makeRoot(t, a1, "x1", rootSpec{seq: 5, parents: p(r2, r1b), action: "re-anchor", policy: "admin-signed",
		domains: []string{"acme.com"}, state: []*person{a2}})
	refusedWith(t, VerifyOrgRoot(tOrg, dir, nil, []Record{g, r0, r1, r2, r1b, byA1}).Refused, byA1)
}

// An admin's device revoked with a cutoff naming the root: its records at or before the named
// head verify; after it they are refused (an ended authority is refused on the org root).
func TestV2OrgRootDeviceCutoff(t *testing.T) {
	a1, a2 := newPerson(t, "a1", "x1", "x2"), newPerson(t, "a2", "y1")
	g := makeRoot(t, a1, "x2", rootSpec{seq: 1, action: "genesis", admin: a1, policy: "admin-signed"})
	r1 := makeRoot(t, a1, "x2", rootSpec{seq: 2, parents: p(g), action: "add-admin", admin: a2})
	a1.revoke(t, "x2", cutAt("org-root", tOrg, r1.Hash()))
	dir := directory(a1, a2)
	late := makeRoot(t, a1, "x2", rootSpec{seq: 3, parents: p(r1), action: "domains", domains: []string{"acme.com"}})
	byX1 := makeRoot(t, a1, "x1", rootSpec{seq: 3, parents: p(r1), action: "domains", domains: []string{"acme.com"}})
	o := VerifyOrgRoot(tOrg, dir, nil, []Record{g, r1, late})
	accepted(t, o.Refused, g, r1)
	refusedWith(t, o.Refused, late)
	accepted(t, VerifyOrgRoot(tOrg, dir, nil, []Record{g, r1, byX1}).Refused, byX1)
	// Round 9 Opus H1: an ended device can't remove every admin or drop a domain.
	rm := makeRoot(t, a1, "x2", rootSpec{seq: 3, parents: p(r1), action: "remove-admin", admin: a2, cutoffs: []Cutoff{cutAt("roster", "G", hashOf("r"))}})
	o = VerifyOrgRoot(tOrg, dir, nil, []Record{g, r1, rm})
	refusedWith(t, o.Refused, rm)
	if o.Policy() != "admin-signed" {
		t.Fatal("an ended device's removal changed the policy")
	}
}

// PR security review on #284, round 2 (P1): an approved re-root naming every fork head ends
// every earlier admin, including one only a branch added: that admin keeps no authority on
// other chains.
func TestV2ReRootEndsBranchAdmins(t *testing.T) {
	a1, a3, m, bob := newPerson(t, "a1", "x1"), newPerson(t, "a3", "w1"), newPerson(t, "mallory", "m1"), newPerson(t, "bob", "b1")
	dir := directory(a1, a3, m, bob)
	g := makeRoot(t, a1, "x1", rootSpec{seq: 1, action: "genesis", admin: a1, policy: "admin-signed"})
	add := makeRoot(t, a1, "x1", rootSpec{seq: 2, parents: p(g), action: "add-admin", admin: a3})
	dom := makeRoot(t, a1, "x1", rootSpec{seq: 2, parents: p(g), action: "domains", domains: []string{"acme.com"}})
	rr := makeRoot(t, m, "m1", rootSpec{seq: 3, parents: p(add, dom), action: "re-root", admin: m, policy: "admin-signed",
		domains: []string{"acme.com"}, cutoffs: []Cutoff{cutAt("roster", "G", hashOf("r"))}})
	o := VerifyOrgRoot(tOrg, dir, map[[32]byte]bool{rr.Hash(): true}, []Record{g, add, dom, rr})
	accepted(t, o.Refused, g, add, dom, rr)
	if !sameHeads(o.Heads, rr) {
		t.Fatal("the re-root didn't end the fork")
	}
	if _, ended := o.Endings[adminRoute("a3", a3.bh())]; !ended {
		t.Fatal("the branch-added admin isn't ended")
	}
	for _, who := range []*person{a3, a1} {
		ros := makeRoster(t, who, map[*person]string{a3: "w1", a1: "x1"}[who], rosterSpec{seq: 1, action: "add", member: bob})
		// An ended admin's record is refused, or narrowed so its addition is void.
		c := VerifyRoster(tOrg, "G", dir, o, []Record{ros})
		if c.Refused[ros.Hash()] == nil && (!c.Narrowed[ros.Hash()] || len(c.states[ros.Hash()].m) != 0) {
			t.Fatalf("%s still acts as an admin after the re-root", who.acct)
		}
	}
	byNew := makeRoster(t, m, "m1", rosterSpec{seq: 1, action: "add", member: bob})
	accepted(t, VerifyRoster(tOrg, "G", dir, o, []Record{byNew}).Refused, byNew)
}

// Guide on #284, round 11: an existing admin's re-root ends the other admins but not its own
// unchanged tuple, so the re-rooter goes on signing the org root and other chains in full.
func TestV2ExistingAdminReRoots(t *testing.T) {
	a1, a2, bob := newPerson(t, "a1", "x1"), newPerson(t, "a2", "y1"), newPerson(t, "bob", "b1")
	dir := directory(a1, a2, bob)
	g := makeRoot(t, a1, "x1", rootSpec{seq: 1, action: "genesis", admin: a1, policy: "admin-signed"})
	add := makeRoot(t, a1, "x1", rootSpec{seq: 2, parents: p(g), action: "add-admin", admin: a2})
	rr := makeRoot(t, a1, "x1", rootSpec{seq: 3, parents: p(add), action: "re-root", admin: a1, policy: "admin-signed",
		cutoffs: []Cutoff{cutAt("roster", "G", hashOf("r"))}})
	dom := makeRoot(t, a1, "x1", rootSpec{seq: 4, parents: p(rr), action: "domains", domains: []string{"acme.com"}})
	o := VerifyOrgRoot(tOrg, dir, map[[32]byte]bool{rr.Hash(): true}, []Record{g, add, rr, dom})
	accepted(t, o.Refused, g, add, rr, dom)
	if _, ended := o.Endings[adminRoute("a1", a1.bh())]; ended {
		t.Fatal("the re-root ended its own admin")
	}
	if _, ended := o.Endings[adminRoute("a2", a2.bh())]; !ended {
		t.Fatal("the re-root didn't end the other admin")
	}
	ros := makeRoster(t, a1, "x1", rosterSpec{seq: 1, action: "add", member: bob})
	c := VerifyRoster(tOrg, "G", dir, o, []Record{ros})
	accepted(t, c.Refused, ros)
	if c.Narrowed[ros.Hash()] {
		t.Fatal("the re-rooter's roster record was narrowed")
	}
}

// PR security review on #284, round 5 (P2): a policy change a merge dropped decides nothing.
// A1 loosens to confirm on one branch; the re-anchor keeps admin-signed, the stricter, so a
// member-signed roster record past the dropped change's cutoff is still admin-signed's to judge.
func TestV2DroppedPolicyChangeDecidesNothing(t *testing.T) {
	a1, a2, alice, bob, x := newPerson(t, "a1", "x1"), newPerson(t, "a2", "y1"), newPerson(t, "alice", "l1"), newPerson(t, "bob", "b1"), newPerson(t, "x", "k1")
	dir := directory(a1, a2, alice, bob, x)
	g := makeRoot(t, a1, "x1", rootSpec{seq: 1, action: "genesis", admin: a1, policy: "admin-signed"})
	add := makeRoot(t, a1, "x1", rootSpec{seq: 2, parents: p(g), action: "add-admin", admin: a2})
	r1 := makeRoster(t, a1, "x1", rosterSpec{seq: 1, action: "add", member: alice})
	loosen := makeRoot(t, a1, "x1", rootSpec{seq: 3, parents: p(add), action: "policy", policy: "confirm", cutoffs: []Cutoff{cutAt("roster", "G", r1.Hash())}})
	dom := makeRoot(t, a2, "y1", rootSpec{seq: 3, parents: p(add), action: "domains", domains: []string{"acme.com"}})
	re := makeRoot(t, a2, "y1", rootSpec{seq: 4, parents: p(loosen, dom), action: "re-anchor", policy: "admin-signed",
		domains: []string{"acme.com"}, state: []*person{a1, a2}, cutoffs: []Cutoff{cutAt("roster", "G", r1.Hash())}})
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{g, add, loosen, dom, re})
	accepted(t, root.Refused, g, add, loosen, dom, re)
	if root.Policy() != "admin-signed" {
		t.Fatalf("policy %s", root.Policy())
	}
	byMember := makeRoster(t, alice, "l1", rosterSpec{seq: 2, parents: p(r1), action: "add", member: bob})
	c := VerifyRoster(tOrg, "G", dir, root, []Record{r1, byMember})
	accepted(t, c.Refused, r1)
	if c.Refused[byMember.Hash()] == nil && (!c.Narrowed[byMember.Hash()] || len(c.states[byMember.Hash()].m) != 1) {
		t.Fatal("a member's add counted under the policy change the merge dropped")
	}
	// While still forked, the stricter policy decides too, whichever head's hash sorts first:
	// try siblings until both orders are seen.
	// Signing is hedged, so each re-signed pair is a fresh coin toss for which sorts first.
	seen := map[bool]bool{}
	for i := 0; i < 64 && len(seen) < 2; i++ {
		lo := makeRoot(t, a1, "x1", rootSpec{seq: 3, parents: p(add), action: "policy", policy: "confirm", cutoffs: []Cutoff{cutAt("roster", "G", r1.Hash())}})
		sib := makeRoot(t, a2, "y1", rootSpec{seq: 3, parents: p(add), action: "domains", domains: []string{fmt.Sprintf("d%d.com", i)}})
		lh, sh := lo.Hash(), sib.Hash()
		before := bytes.Compare(sh[:], lh[:]) < 0
		if seen[before] {
			continue
		}
		seen[before] = true
		forked := VerifyOrgRoot(tOrg, dir, nil, []Record{g, add, lo, sib})
		c = VerifyRoster(tOrg, "G", dir, forked, []Record{r1, byMember})
		if c.Refused[byMember.Hash()] == nil && (!c.Narrowed[byMember.Hash()] || len(c.states[byMember.Hash()].m) != 1) {
			t.Fatalf("a member's add counted while the root is forked (sibling sorts first: %v)", before)
		}
	}
	if len(seen) < 2 {
		t.Fatal("never saw both head orders")
	}
}
