package contentkey

import (
	"testing"
)

func grantID() []byte { return ChainID("grant", "C") }

var keyCut = []Cutoff{{ChainID("calendar", "C"), [32]byte{'k'}, true}}

func grants(in Grants, recs ...Record) *AuthChain { return VerifyGrants(tOrg, in, recs) }

func TestV2GrantsPersonalCalendar(t *testing.T) {
	alice, bob, adm := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1"), newPerson(t, "admin", "z1")
	dir := directory(alice, bob, adm)
	rootOf := func(policy string) *OrgRoot {
		return VerifyOrgRoot(tOrg, dir, nil, []Record{makeRoot(t, adm, "z1", rootSpec{seq: 1, action: "genesis", admin: adm, policy: policy})})
	}
	toBob := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", account: bob, role: "editor"})
	toG := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", group: "G", role: "reader", rh: hashOf("r")})
	byBob := makeGrant(t, bob, "b1", grantSpec{seq: 2, parents: p(toBob), action: "grant", account: adm, role: "reader"})
	for _, policy := range []string{"confirm", "admin-signed"} {
		in := Grants{Calendar: "C", Owner: "alice", Dir: dir, Root: rootOf(policy)}
		accepted(t, grants(in, toBob).Refused, toBob)
		// Under admin-signed only the owner and admins sign: an editor's grant, valid only under
		// the confirm policy the genesis ended, is an accepted link that adds nothing.
		c := grants(in, toBob, byBob)
		accepted(t, c.Refused, byBob)
		st, _ := c.State()
		if added := st[grantKey("account", "admin")] != ""; added != (policy == "confirm") || c.Narrowed[byBob.Hash()] != (policy == "admin-signed") {
			t.Fatalf("%s: editor's grant added=%v narrowed=%v", policy, added, c.Narrowed[byBob.Hash()])
		}
	}
	refusedWith(t, grants(Grants{Calendar: "C", Owner: "alice", Dir: dir, Root: rootOf("admin-signed")}, toG).Refused, toG)
	accepted(t, grants(Grants{Calendar: "C", Owner: "alice", Dir: dir, Root: rootOf("confirm")}, toG).Refused, toG)
}

func TestV2GrantsHolders(t *testing.T) {
	alice, bob, carol, adm := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1"), newPerson(t, "carol", "c1"), newPerson(t, "admin", "z1")
	dir := directory(alice, bob, carol, adm)
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{makeRoot(t, adm, "z1", rootSpec{seq: 1, action: "genesis", admin: adm, policy: "confirm"})})
	in := Grants{Calendar: "C", Dir: dir, Root: root}
	gr1 := makeGrant(t, adm, "z1", grantSpec{seq: 1, action: "grant", account: alice, role: "manager"})
	gr2 := makeGrant(t, alice, "a1", grantSpec{seq: 2, parents: p(gr1), action: "grant", account: bob, role: "reader"})
	c := grants(in, gr1, gr2)
	accepted(t, c.Refused, gr1, gr2)
	for name, r := range map[string]Record{
		"first grant by a non-admin": makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", account: alice, role: "manager"}),
		"grant by a reader":          makeGrant(t, bob, "b1", grantSpec{seq: 3, parents: p(gr2), action: "grant", account: carol, role: "reader"}),
		"lowering without cutoffs":   makeGrant(t, alice, "a1", grantSpec{seq: 3, parents: p(gr2), action: "grant", account: alice, role: "editor"}),
		"raising with cutoffs":       makeGrant(t, alice, "a1", grantSpec{seq: 3, parents: p(gr2), action: "grant", account: bob, role: "editor", cutoffs: keyCut}),
		"revoke of a grant not held": makeGrant(t, alice, "a1", grantSpec{seq: 3, parents: p(gr2), action: "revoke", account: carol, cutoffs: keyCut}),
	} {
		base := []Record{gr1, gr2}
		if name == "first grant by a non-admin" {
			base = nil
		}
		if grants(in, append(base, r)...).Refused[r.Hash()] == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// An editor signs only where the calendar has no manager grant.
	gr3 := makeGrant(t, alice, "a1", grantSpec{seq: 3, parents: p(gr2), action: "grant", account: bob, role: "editor"})
	byEditor := makeGrant(t, bob, "b1", grantSpec{seq: 4, parents: p(gr3), action: "grant", account: carol, role: "reader"})
	refusedWith(t, grants(in, gr1, gr2, gr3, byEditor).Refused, byEditor)
	lower := makeGrant(t, adm, "z1", grantSpec{seq: 4, parents: p(gr3), action: "grant", account: alice, role: "reader", cutoffs: keyCut})
	_ = lower // an admin under confirm doesn't sign later grants
	low := makeGrant(t, alice, "a1", grantSpec{seq: 4, parents: p(gr3), action: "grant", account: alice, role: "reader", cutoffs: keyCut})
	byEditor2 := makeGrant(t, bob, "b1", grantSpec{seq: 5, parents: p(low), action: "grant", account: carol, role: "reader"})
	c = grants(in, gr1, gr2, gr3, low, byEditor2)
	accepted(t, c.Refused, low, byEditor2)
	// Alice's lowering ended her manager tuple: her later grant is refused.
	late := makeGrant(t, alice, "a1", grantSpec{seq: 5, parents: p(low), action: "grant", account: carol, role: "editor"})
	refusedWith(t, grants(in, gr1, gr2, gr3, low, late).Refused, late)
}

// Round 10 Gemini H2b: under confirm, G has manager authority over C and Bob is in G. Bob's
// grant verifies; after a roster remove(Bob) naming gr2, Bob's gr3 adds nothing.
func TestV2GroupDerivedGrantCutoffs(t *testing.T) {
	alice, bob, carol, puppet, x := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1"), newPerson(t, "carol", "c1"),
		newPerson(t, "puppet", "p1"), newPerson(t, "x", "x1")
	dir := directory(alice, bob, carol, puppet, x)
	r1 := makeRoster(t, x, "x1", rosterSpec{seq: 1, action: "add", member: alice})
	r2 := makeRoster(t, alice, "a1", rosterSpec{seq: 2, parents: p(r1), action: "add", member: bob})
	gr1 := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", group: "G", role: "manager", rh: r2.Hash()})
	in := Grants{Calendar: "C", Owner: "alice", Dir: dir}
	gr2 := makeGrant(t, bob, "b1", grantSpec{seq: 2, parents: p(gr1), action: "grant", account: carol, role: "reader"})
	gr3 := makeGrant(t, bob, "b1", grantSpec{seq: 3, parents: p(gr2), action: "grant", account: puppet, role: "editor"})
	in.Rosters = map[string]*AuthChain{"G": VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2})}
	c := grants(in, gr1, gr2, gr3)
	accepted(t, c.Refused, gr1, gr2, gr3)
	if c.Narrowed[gr3.Hash()] {
		t.Fatal("a current member's grant was narrowed")
	}
	rm := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "remove", member: bob,
		cutoffs: []Cutoff{cutAt("grant", "C", gr2.Hash()), cutAt("group", "G", hashOf("g"))}})
	in.Rosters["G"] = VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, rm})
	c = grants(in, gr1, gr2, gr3)
	accepted(t, c.Refused, gr2, gr3)
	if c.Narrowed[gr2.Hash()] || !c.Narrowed[gr3.Hash()] {
		t.Fatal("the kept grant was narrowed, or the post-cutoff one wasn't")
	}
	if st, _ := c.State(); st[grantKey("account", "puppet")] != "" || st[grantKey("account", "carol")] == "" {
		t.Fatalf("grants %v", st)
	}
	// A grant chain no cutoff names keeps nothing through Bob's ended G authority.
	rmUnnamed := makeRoster(t, alice, "a1", rosterSpec{seq: 3, parents: p(r2), action: "remove", member: bob,
		cutoffs: []Cutoff{cutAt("group", "G", hashOf("g"))}})
	in.Rosters["G"] = VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2, rmUnnamed})
	if !grants(in, gr1, gr2).Narrowed[gr2.Hash()] {
		t.Fatal("an unnamed grant chain kept Bob's grant")
	}
}

// Round 7 Daybreak M3, Gemini M3: roles fold. A manager lowered to reader on one branch, beside
// an unrelated grant on the other, re-anchors as reader with D's roster head; a branch grant
// that names a new roster head removes the grant.
func TestV2GrantRolesFold(t *testing.T) {
	alice, bob, carol, x := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1"), newPerson(t, "carol", "c1"), newPerson(t, "x", "x1")
	dir := directory(alice, bob, carol, x)
	r1 := makeRoster(t, x, "x1", rosterSpec{seq: 1, action: "add", member: bob})
	r2 := makeRoster(t, bob, "b1", rosterSpec{seq: 2, parents: p(r1), action: "add", member: carol})
	in := Grants{Calendar: "C", Owner: "alice", Dir: dir, Rosters: map[string]*AuthChain{"G": VerifyRoster(tOrg, "G", dir, nil, []Record{r1, r2})}}
	gr1 := makeGrant(t, alice, "a1", grantSpec{seq: 1, action: "grant", group: "G", role: "manager", rh: r1.Hash()})
	lowA := makeGrant(t, alice, "a1", grantSpec{seq: 2, parents: p(gr1), action: "grant", group: "G", role: "reader", rh: r1.Hash(), cutoffs: keyCut})
	other := makeGrant(t, alice, "a1", grantSpec{seq: 2, parents: p(gr1), action: "grant", account: x, role: "reader"})
	re := makeGrant(t, alice, "a1", grantSpec{seq: 3, parents: p(lowA, other), action: "re-anchor",
		state: [][]byte{grantTuple("group", "G", "reader", hb(r1.Hash()))}})
	asManager := makeGrant(t, alice, "a1", grantSpec{seq: 3, parents: p(lowA, other), action: "re-anchor",
		state: [][]byte{grantTuple("group", "G", "manager", hb(r1.Hash()))}})
	c := grants(in, gr1, lowA, other, re)
	accepted(t, c.Refused, re)
	if st, _ := c.State(); len(st) != 1 || st[grantKey("group", "G")] != grantVal("reader", hb(r1.Hash())) {
		t.Fatalf("re-anchor state %v", st)
	}
	refusedWith(t, grants(in, gr1, lowA, other, asManager).Refused, asManager)
	// A branch grant naming a new roster head (even lowering the role) removes the grant.
	moved := makeGrant(t, alice, "a1", grantSpec{seq: 2, parents: p(gr1), action: "grant", group: "G", role: "reader", rh: r2.Hash(), cutoffs: keyCut})
	re2 := makeGrant(t, alice, "a1", grantSpec{seq: 3, parents: p(moved, other), action: "re-anchor", state: nil})
	c = grants(in, gr1, moved, other, re2)
	accepted(t, c.Refused, re2)
}

// EE6 handover: after the last group's revoke, a member of that group whose role was manager
// or editor signs the next grant under confirm.
func TestV2GrantHandover(t *testing.T) {
	alice, bob, carol, adm, x := newPerson(t, "alice", "a1"), newPerson(t, "bob", "b1"), newPerson(t, "carol", "c1"), newPerson(t, "admin", "z1"), newPerson(t, "x", "x1")
	dir := directory(alice, bob, carol, adm, x)
	root := VerifyOrgRoot(tOrg, dir, nil, []Record{makeRoot(t, adm, "z1", rootSpec{seq: 1, action: "genesis", admin: adm, policy: "confirm"})})
	r1 := makeRoster(t, x, "x1", rosterSpec{seq: 1, action: "add", member: bob})
	in := Grants{Calendar: "C", Dir: dir, Root: root, Rosters: map[string]*AuthChain{"G": VerifyRoster(tOrg, "G", dir, root, []Record{r1})}}
	gr1 := makeGrant(t, adm, "z1", grantSpec{seq: 1, action: "grant", group: "G", role: "editor", rh: r1.Hash()})
	gr2 := makeGrant(t, bob, "b1", grantSpec{seq: 2, parents: p(gr1), action: "revoke", group: "G", cutoffs: keyCut})
	next := makeGrant(t, bob, "b1", grantSpec{seq: 3, parents: p(gr2), action: "grant", account: carol, role: "manager"})
	byOther := makeGrant(t, carol, "c1", grantSpec{seq: 3, parents: p(gr2), action: "grant", account: carol, role: "manager"})
	c := grants(in, gr1, gr2, next)
	accepted(t, c.Refused, gr1, gr2, next)
	if c.Narrowed[next.Hash()] {
		t.Fatal("the handover grant was narrowed")
	}
	refusedWith(t, grants(in, gr1, gr2, byOther).Refused, byOther)
	// Security on #284, round 12: a personal owner is always a current holder, so a member of
	// the group its owner revoked can't take the calendar back through a handover.
	in.Owner = "alice"
	byOwner := makeGrant(t, alice, "a1", grantSpec{seq: 2, parents: p(gr1), action: "revoke", group: "G", cutoffs: keyCut})
	after := makeGrant(t, bob, "b1", grantSpec{seq: 3, parents: p(byOwner), action: "grant", account: bob, role: "manager"})
	c = grants(in, gr1, byOwner, after)
	accepted(t, c.Refused, gr1, byOwner)
	refusedWith(t, c.Refused, after)
}
