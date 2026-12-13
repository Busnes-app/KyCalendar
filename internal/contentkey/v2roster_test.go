package contentkey

import (
	"errors"
	"slices"
	"testing"
)

func rosterID() []byte { return ChainID("roster", "G") }

// A group under confirm (no org root): record #1 by anyone but its member, then members sign.
func TestV2RosterConfirm(t *testing.T) {
	alice, bob, carol, mal := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1"), newPerson(t, "carol", "c1"), newPerson(t, "mallory", "m1")
	dir := directory(alice, bob, carol, mal)
	r1 := makeRoster(t, bob, "b1", rosterSpec{seq: 1, action: "add", member: alice})
	r2 := makeRoster(t, alice, "a1", rosterSpec{seq: 2, parents: p(r1), action: "add", member: carol})
	c := VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2})
	accepted(t, c.Refused, r1, r2)
	if got := members(t, c); !slices.Equal(got, []string{"alice", "carol"}) {
		t.Fatalf("members %v", got)
	}
	for name, r := range map[string]Record{
		"self-signed record #1":     makeRoster(t, alice, "a1", rosterSpec{seq: 1, action: "add", member: alice}),
		"add by a non-member":       makeRoster(t, mal, "m1", rosterSpec{seq: 3, parents: p(r2), action: "add", member: mal}),
		"fresh add with cutoffs":    makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "add", member: bob, cutoffs: []Cutoff{cutAt("group", "G", hashOf("g"))}}),
		"remove of a non-member":    makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "remove", member: bob, cutoffs: []Cutoff{cutAt("group", "G", hashOf("g"))}}),
		"same member tuple again":   makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "add", member: carol}),
		"changed entry, no cutoffs": makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "add", member: carol, compared: "yes"}),
	} {
		base := []Record{r1, r2}
		if name == "self-signed record #1" {
			base = nil
		}
		if c := VerifyRoster(tOrg, "G", dir, nil, append(base, r)); c.Refused[r.Hash()] == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	t.Run("a removed member's later record is refused", func(t *testing.T) {
		rm := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "remove", member: carol, cutoffs: []Cutoff{cutAt("group", "G", hashOf("g"))}})
		late := makeRoster(t, carol, "c1", rosterSpec{seq: 4, parents: p(rm), action: "add", member: mal})
		c := VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, rm, late})
		accepted(t, c.Refused, rm)
		refusedWith(t, c.Refused, late)
		if _, ended := c.Endings[memberRoute("G", "carol", memberVal(carol.bh(), "no"))]; !ended {
			t.Fatal("the removal didn't end carol's tuple")
		}
	})
	t.Run("a changed entry ends the old tuple", func(t *testing.T) {
		ch := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "add", member: carol, compared: "yes",
			cutoffs: []Cutoff{cutAt("group", "G", hashOf("g"))}})
		c := VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, ch})
		accepted(t, c.Refused, ch)
		if st, _ := c.State(); st["carol"] != memberVal(carol.bh(), "yes") {
			t.Fatal("the entry didn't change")
		}
		if _, ended := c.Endings[memberRoute("G", "carol", memberVal(carol.bh(), "no"))]; !ended {
			t.Fatal("the old tuple isn't ended")
		}
	})
	t.Run("an emptied roster is closed", func(t *testing.T) {
		cut := []Cutoff{cutAt("group", "G", hashOf("g"))}
		rm1 := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "remove", member: carol, cutoffs: cut})
		rm2 := makeRoster(t, alice, "a1", rosterSpec{seq: 4, parents: p(rm1), action: "remove", member: alice, cutoffs: cut})
		refill := makeRoster(t, mal, "m1", rosterSpec{seq: 5, parents: p(rm2), action: "add", member: mal})
		c := VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, rm1, rm2, refill})
		accepted(t, c.Refused, rm1, rm2)
		refusedWith(t, c.Refused, refill)
		// An admin under the pinned org root reopens it, under every policy.
		adm := newPerson(t, "admin", "z1")
		d := directory(alice, bob, carol, mal, adm)
		g := makeRoot(t, adm, "z1", rootSpec{seq: 1, action: "genesis", admin: adm, policy: "confirm"})
		root := VerifyOrgRoot(tOrg, d, nil, []Record{g})
		byAdmin := makeRoster(t, adm, "z1", rosterSpec{seq: 5, parents: p(rm2), action: "add", member: bob})
		rc := VerifyRoster(tOrg, "G", d, root, []Record{r1, r2, rm1, rm2, byAdmin})
		accepted(t, rc.Refused, byAdmin)
		if !rc.OrgAdminSigned[byAdmin.Hash()] || rc.OrgAdminSigned[r1.Hash()] {
			t.Fatal("roster must distinguish an Org Admin approval from member bootstrap")
		}
		if got := members(t, rc); !slices.Equal(got, []string{"bob"}) || rc.Narrowed[byAdmin.Hash()] {
			t.Fatalf("the admin's reopening add: members %v, narrowed %v", got, rc.Narrowed[byAdmin.Hash()])
		}
	})
	t.Run("a removed member's concurrent record is refused", func(t *testing.T) {
		// carol signs on a branch beside her removal: the removal's cutoffs name no head of this
		// chain, so her tuple keeps nothing and the branch record is ended (Chain core item 4).
		rm := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "remove", member: carol, cutoffs: []Cutoff{cutAt("group", "G", hashOf("g"))}})
		side := makeRoster(t, carol, "c1", rosterSpec{seq: 3, parents: p(r2), action: "add", member: mal})
		c := VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, rm, side})
		accepted(t, c.Refused, rm)
		if !errors.Is(c.Refused[side.Hash()], ErrEnded) {
			t.Fatalf("carol's branch record: %v", c.Refused[side.Hash()])
		}
		if h, ok := c.Head(); !ok || h != rm.Hash() {
			t.Fatal("the removal isn't the single head")
		}
	})
}

// Policy cutoffs: a member-signed roster record before a genesis's cutoffs verifies under
// confirm, and one after them adds nothing under admin-signed.
func TestV2RosterPolicyCutoffs(t *testing.T) {
	alice, bob, carol, adm := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1"), newPerson(t, "carol", "c1"), newPerson(t, "admin", "z1")
	dir := directory(alice, bob, carol, adm)
	r1 := makeRoster(t, bob, "b1", rosterSpec{seq: 1, action: "add", member: alice})
	r2 := makeRoster(t, alice, "a1", rosterSpec{seq: 2, parents: p(r1), action: "add", member: bob})
	g := makeRoot(t, adm, "z1", rootSpec{seq: 1, action: "genesis", admin: adm, policy: "admin-signed", cutoffs: []Cutoff{cutAt("roster", "G", r2.Hash())}})
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{g})
	r3 := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "add", member: carol})
	c := VerifyRoster(tOrg, "G", dir, root, []Record{r1, r2, r3})
	accepted(t, c.Refused, r1, r2, r3)
	if !c.Narrowed[r3.Hash()] || slices.Contains(members(t, c), "carol") {
		t.Fatal("a member's add after the genesis cutoff added someone")
	}
	// Its removals still narrow.
	rm := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "remove", member: bob, cutoffs: []Cutoff{cutAt("group", "G", hashOf("g"))}})
	c = VerifyRoster(tOrg, "G", dir, root, []Record{r1, r2, rm})
	if !c.Narrowed[rm.Hash()] || slices.Contains(members(t, c), "bob") {
		t.Fatal("a post-cutoff removal didn't apply")
	}
	if len(c.Endings) != 0 {
		t.Fatal("a post-cutoff removal's cutoffs took effect")
	}
	// The admin signs from then on.
	r3a := makeRoster(t, adm, "z1", rosterSpec{seq: 3, parents: p(r2), action: "add", member: carol})
	c = VerifyRoster(tOrg, "G", dir, root, []Record{r1, r2, r3a})
	accepted(t, c.Refused, r3a)
	if c.Narrowed[r3a.Hash()] || !slices.Contains(members(t, c), "carol") {
		t.Fatal("the admin's add didn't apply")
	}
	// A genesis that doesn't name the chain keeps nothing of the confirm era there: record #1's
	// addition is void, so Alice's r2 relies on it and is refused.
	g2 := makeRoot(t, adm, "z1", rootSpec{seq: 1, action: "genesis", admin: adm, policy: "admin-signed"})
	root2 := VerifyOrgRoot(tOrg, dir, nil, []Record{g2})
	c = VerifyRoster(tOrg, "G", dir, root2, []Record{r1, r2})
	if !c.Narrowed[r1.Hash()] || c.Refused[r2.Hash()] == nil {
		t.Fatal("a chain the genesis didn't name kept its member-signed additions")
	}
}

// Round 8: void additions after a cutoff. Alice's revoke of D1 names roster G at r4. D1's
// r5 = add(Puppet) is an accepted link with a void addition; Bob's r6 = add(Dave) on r5 adds
// Dave; a roster record Puppet signs is refused; D1's remove(Carol) still removes Carol.
func TestV2RosterVoidAdditions(t *testing.T) {
	alice, bob, carol, puppet, dave, x := newPerson(t, "alice", "a1", "d1"), newPerson(t, "bob", "b1"), newPerson(t, "carol", "c1"),
		newPerson(t, "puppet", "p1"), newPerson(t, "dave", "e1"), newPerson(t, "x", "x1")
	r1 := makeRoster(t, x, "x1", rosterSpec{seq: 1, action: "add", member: alice})
	r2 := makeRoster(t, alice, "a1", rosterSpec{seq: 2, parents: p(r1), action: "add", member: bob})
	r3 := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "add", member: carol})
	r4 := makeRoster(t, bob, "b1", rosterSpec{seq: 4, parents: p(r3), action: "add", member: x})
	alice.revoke(t, "d1", cutAt("roster", "G", r4.Hash()))
	dir := directory(alice, bob, carol, puppet, dave, x)
	r5 := makeRoster(t, alice, "d1", rosterSpec{seq: 5, parents: p(r4), action: "add", member: puppet})
	r6 := makeRoster(t, bob, "b1", rosterSpec{seq: 6, parents: p(r5), action: "add", member: dave})
	byPuppet := makeRoster(t, puppet, "p1", rosterSpec{seq: 7, parents: p(r6), action: "add", member: x})
	for _, order := range permutations([]Record{r5, r6, byPuppet}) {
		c := VerifyRoster(tOrg, "G", dir, nil, append([]Record{r1, r2, r3, r4}, order...))
		accepted(t, c.Refused, r5, r6)
		refusedWith(t, c.Refused, byPuppet)
		got := members(t, c)
		if slices.Contains(got, "puppet") || !slices.Contains(got, "dave") {
			t.Fatalf("members %v", got)
		}
	}
	rmCarol := makeRoster(t, alice, "d1", rosterSpec{seq: 5, parents: p(r4), action: "remove", member: carol, cutoffs: []Cutoff{cutAt("group", "G", hashOf("g"))}})
	c := VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, r3, r4, rmCarol})
	if slices.Contains(members(t, c), "carol") || len(c.Endings) != 0 {
		t.Fatal("D1's post-cutoff removal didn't narrow, or its cutoffs applied")
	}
	// Old-parent records (round 9 Opus M1): D1's record whose parent lies before the named head
	// is refused, not a fork.
	old := makeRoster(t, alice, "d1", rosterSpec{seq: 4, parents: p(r3), action: "add", member: puppet})
	c = VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, r3, r4, old})
	if !errors.Is(c.Refused[old.Hash()], ErrEnded) || len(c.Heads) != 1 {
		t.Fatalf("old-parent record: %v, heads %d", c.Refused[old.Hash()], len(c.Heads))
	}
}

// Round 6 Opus N1: under confirm, Y's remove(P) beside P's add(P2): P's add is refused, and
// the re-anchor states the ancestor's members without P or P2.
func TestV2RosterReanchor(t *testing.T) {
	y, pp, p2, z, x := newPerson(t, "y", "y1"), newPerson(t, "p", "p1"), newPerson(t, "p2", "q1"), newPerson(t, "z", "z1"), newPerson(t, "x", "x1")
	dir := directory(y, pp, p2, z, x)
	r1 := makeRoster(t, x, "x1", rosterSpec{seq: 1, action: "add", member: y})
	r2 := makeRoster(t, y, "y1", rosterSpec{seq: 2, parents: p(r1), action: "add", member: pp})
	r3 := makeRoster(t, y, "y1", rosterSpec{seq: 3, parents: p(r2), action: "add", member: z})
	rmP := makeRoster(t, y, "y1", rosterSpec{seq: 4, parents: p(r3), action: "remove", member: pp, cutoffs: []Cutoff{cutAt("group", "G", hashOf("g"))}})
	addP2 := makeRoster(t, pp, "p1", rosterSpec{seq: 4, parents: p(r3), action: "add", member: p2})
	c := VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, r3, rmP, addP2})
	accepted(t, c.Refused, rmP)
	refusedWith(t, c.Refused, addP2)
	// A real fork: z adds x2 beside y's removal of p; the re-anchor keeps y and z.
	x2 := newPerson(t, "x2", "w1")
	dir["x2"] = x2.acc
	addX2 := makeRoster(t, z, "z1", rosterSpec{seq: 4, parents: p(r3), action: "add", member: x2})
	c = VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, r3, rmP, addX2})
	if len(c.Heads) != 2 {
		t.Fatalf("heads %d", len(c.Heads))
	}
	re := makeRoster(t, y, "y1", rosterSpec{seq: 5, parents: p(rmP, addX2), action: "re-anchor", state: []*person{y, z}})
	keepsAdd := makeRoster(t, y, "y1", rosterSpec{seq: 5, parents: p(rmP, addX2), action: "re-anchor", state: []*person{y, z, x2}})
	keepsP := makeRoster(t, y, "y1", rosterSpec{seq: 5, parents: p(rmP, addX2), action: "re-anchor", state: []*person{y, z, pp}})
	byP := makeRoster(t, pp, "p1", rosterSpec{seq: 5, parents: p(rmP, addX2), action: "re-anchor", state: []*person{y, z}})
	missing := makeRoster(t, y, "y1", rosterSpec{seq: 5, parents: p(rmP), action: "add", member: x})
	c = VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, r3, rmP, addX2, re})
	accepted(t, c.Refused, re)
	if got := members(t, c); !slices.Equal(got, []string{"y", "z"}) {
		t.Fatalf("re-anchor state %v", got)
	}
	for name, bad := range map[string]Record{"keeps a branch addition": keepsAdd, "keeps a branch removal's member": keepsP, "signed by a removed member": byP} {
		if VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, r3, rmP, addX2, bad}).Refused[bad.Hash()] == nil {
			t.Errorf("re-anchor that %s verified", name)
		}
	}
	if c := VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, r3, rmP, addX2, missing}); len(c.Heads) != 2 {
		t.Fatal("a record naming one head ended the fork")
	}
}

// Round 8 Gemini H3: after an org-root re-anchor drops a branch's add-admin(Puppet), Puppet's
// roster add is void, even beside cutoffs naming the roster: a discarded branch addition has
// no kept part.
func TestV2ReanchorDroppedAuthorities(t *testing.T) {
	a1, a2, puppet, bob, x := newPerson(t, "a1", "x1"), newPerson(t, "a2", "y1"), newPerson(t, "puppet", "p1"), newPerson(t, "bob", "b1"), newPerson(t, "x", "w1")
	dir := directory(a1, a2, puppet, bob, x)
	r1 := makeRoster(t, a1, "x1", rosterSpec{seq: 1, action: "add", member: x})
	byPuppet := makeRoster(t, puppet, "p1", rosterSpec{seq: 2, parents: p(r1), action: "add", member: bob})
	g := makeRoot(t, a1, "x1", rootSpec{seq: 1, action: "genesis", admin: a1, policy: "admin-signed", cutoffs: []Cutoff{cutAt("roster", "G", r1.Hash())}})
	o1 := makeRoot(t, a1, "x1", rootSpec{seq: 2, parents: p(g), action: "add-admin", admin: a2})
	addP := makeRoot(t, a1, "x1", rootSpec{seq: 3, parents: p(o1), action: "add-admin", admin: puppet})
	other := makeRoot(t, a2, "y1", rootSpec{seq: 3, parents: p(o1), action: "domains", domains: []string{"acme.com"}})
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{g, o1, addP})
	if c := VerifyRoster(tOrg, "G", dir, root, []Record{r1, byPuppet}); c.Narrowed[byPuppet.Hash()] || c.Refused[byPuppet.Hash()] != nil {
		t.Fatal("a current admin's roster add didn't count")
	}
	re := makeRoot(t, a2, "y1", rootSpec{seq: 4, parents: p(addP, other), action: "re-anchor", policy: "admin-signed",
		domains: []string{"acme.com"}, state: []*person{a1, a2}, cutoffs: []Cutoff{cutAt("roster", "G", byPuppet.Hash())}})
	root = VerifyOrgRoot(tOrg, dir, nil, []Record{g, o1, addP, other, re})
	accepted(t, root.Refused, re)
	c := VerifyRoster(tOrg, "G", dir, root, []Record{r1, byPuppet})
	if !c.Narrowed[byPuppet.Hash()] || slices.Contains(members(t, c), "bob") {
		t.Fatal("a discarded branch admin's roster add still counts")
	}
}
