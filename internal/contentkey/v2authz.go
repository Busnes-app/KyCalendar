package contentkey

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// Authorization chains (E2EE spec, Chain core items 3 and 4, EE21, EE22): the org root, group
// rosters and calendar grants. Each record is signed by a device key of an account whose
// authority a tuple in some chain gives it (an admin, a member, a grant, a personal owner),
// and every authority can be ended by a record whose cutoffs bound what it keeps elsewhere.
// Chains are judged in dependency order: each account's bundle and device chains (P1a), then
// the org root, then rosters, then grants; key-version chains (v2keychain.go) come last.

// Directory is the verified state of every account whose records a chain check meets: a
// verifier syncs a signer's device chain before judging its record (Chain core item 4).
type Directory map[string]*Account

// Account is one account's verified bundle and device chains.
type Account struct {
	Bundles *BundleChain
	Devices *DeviceChain
}

// hasBundle reports whether h is an accepted bundle of account: an admin or member tuple names
// the bundle it was approved under.
func (d Directory) hasBundle(account string, h []byte) bool {
	a := d[account]
	if a == nil || a.Bundles == nil || len(h) != 32 {
		return false
	}
	_, ok := a.Bundles.Accepted[[32]byte(h)]
	return ok
}

// Endings maps an authority route to the cutoff list of each effective record that ended it,
// kept apart. Under one list the kept part in a chain is what lies at or before every head the
// list names there, nothing when it names none; under several, a record stands only as far as
// the narrowest list leaves it, so a later ending never widens an earlier one (Chain core
// item 4).
type Endings map[string][][]Cutoff

func (e Endings) add(route string, cs []Cutoff) {
	if cs == nil {
		cs = []Cutoff{} // ended with no cutoff: keeps nothing anywhere
	}
	e[route] = append(e[route], cs)
}

// standingUnder judges n against every ending of a route: the worst standing any one leaves.
func (g *graph) standingUnder(ends [][]Cutoff, chainID []byte, n *cnode, ps [][32]byte, authChain bool) standing {
	st := full
	if len(ends) == 0 {
		st = narrow
	}
	for _, cs := range ends {
		st = max(st, g.standingAt(cs, chainID, n, ps, authChain))
	}
	return st
}

// standing is how far a signing route still reaches at a record's position.
type standing uint8

const (
	full   standing = iota // authorised there
	narrow                 // an ended authority outside its kept part: only what item 4's table allows
	void                   // refused (an old parent, or a chain whose table refuses it)
)

// standingAt judges a record n of chain chainID, with effective parents ps, against an ended
// route's cutoffs cs. In its kept part it stands; outside it, on an authorization chain a
// record whose parent lies strictly before a named head is refused, not a fork; otherwise it
// is narrowed.
func (g *graph) standingAt(cs []Cutoff, chainID []byte, n *cnode, ps [][32]byte, authChain bool) standing {
	var named [][32]byte
	for _, c := range cs {
		if bytes.Equal(c.ChainID, chainID) {
			named = append(named, c.Head)
		}
	}
	if len(named) > 0 {
		kept := true
		for _, h := range named {
			kept = kept && g.isAnc(n.h, h)
		}
		if kept {
			return full
		}
		if authChain {
			for _, p := range ps {
				for _, h := range named {
					if p != h && g.isAnc(p, h) {
						return void
					}
				}
			}
		}
	}
	return narrow
}

// deviceSigner resolves n's device signature: the device's key and its standing in this chain.
// A device the account's chain never added, or a signature that fails, is refused.
func (g *graph) deviceSigner(dir Directory, n *cnode, chainID []byte, ps [][32]byte, authChain bool) (string, standing, error) {
	if len(n.r.Sigs) != 1 || n.r.Sigs[0].Signer.Kind != SignerDevice {
		return "", void, ErrSigner
	}
	ref := n.r.Sigs[0].Signer
	a := dir[ref.ID]
	if a == nil || a.Devices == nil {
		return "", void, ErrSigner
	}
	key, ok := a.Devices.RecordSigningKey(ref.Version, n.r)
	if !ok {
		return "", void, ErrSigner
	}
	if err := g.verify(n.r, func(SignerRef) (*hybridsig.PublicKey, error) { return key, nil }); err != nil {
		return "", void, err
	}
	// A device stands where its own endings (its revoke, or a re-anchor that dropped it) leave
	// it; one never ended stands in full, also while its account's device chain is forked: a
	// fork alone ends nobody, and must not rewrite what the device signed before it.
	st := full
	if ends, ended := a.Devices.Endings[ref.Version]; ended {
		st = g.standingUnder(ends, chainID, n, ps, authChain)
	}
	return ref.ID, st, nil
}

// aState is an authorization chain's state: tuples by key (admins, members or grants), and on
// the org root its domain list and policy. had records that a roster once had a member, so an
// emptied roster stays closed (EE21).
type aState struct {
	m       map[string]string
	domains []string
	policy  string
	had     bool
	// last is the group whose revoke left a calendar with no holder, and the role it held:
	// its members' EE6 handover authority for the next grant.
	last string
	// handover carries that same former group across subsequent additive grant(s) after a
	// holderless period so the former group's members can sign the EE6 key-chain handover
	// naming the new grant head while the key-chain head still has no current holder. It is
	// cleared on any revoke or grant-tuple removal so a long-revoked former group never regains
	// handover authority after a later move.
	handover string
}

func (s aState) clone() aState {
	c := s
	c.m = maps.Clone(s.m)
	if c.m == nil {
		c.m = map[string]string{}
	}
	c.domains = slices.Clone(s.domains)
	return c
}

type endingRec struct {
	at      [32]byte
	cutoffs []Cutoff
}

// AuthChain is a verified org-root, roster or grant chain.
type AuthChain struct {
	// OrgAdminSigned marks accepted links whose verified authority came from the org root.
	// The server checks the current session's tenant claim on admission of such a link.
	OrgAdminSigned map[[32]byte]bool
	Type, ID       string
	Accepted       map[[32]byte]Record
	Refused        map[[32]byte]error
	// Narrowed holds accepted links signed by an ended authority outside its kept part: they
	// contribute only their removals (Chain core item 4, Rule 1), and their cutoffs never apply.
	Narrowed map[[32]byte]bool
	Heads    [][32]byte // more than one is a fork: nothing that relies on the chain proceeds
	// Endings are the effective endings of this chain's tuples, for the chains judged after it.
	Endings   Endings
	endingsAt map[string][]endingRec
	// Ever holds the route of every tuple an accepted record's state held: a void addition
	// never enters a state, so it never gives authority elsewhere.
	Ever map[string]bool
	// Void holds the state keys an ended authority's accepted record tried to add (a member, a
	// grant target): on key-version chains a version relying on one follows Rule 2.
	Void   map[string]bool
	g      *graph
	states map[[32]byte]aState
	route  func(k, v string) string
	branch map[[32]byte]map[string]bool // heldOnBranch's cache
}

// endingsFor returns the cutoffs of every ending of route that applies at named. An ending at
// e.at is skipped ONLY when e.at is strictly before named (e.at != named && isAnc(e.at, named))
// AND an accepted state x strictly after e.at and at or before named actually re-added route
// (e.g. a re-added member in split custody). Without a real re-addition in between, the ending
// always applies.
func (c *AuthChain) endingsFor(route string, named [32]byte) ([][]Cutoff, bool) {
	if c == nil {
		return nil, false
	}
	es := c.endingsAt[route]
	if len(es) == 0 {
		return nil, false
	}
	readdedBetween := func(after, upTo [32]byte) bool {
		if c.g == nil || after == upTo {
			return false
		}
		for x := range c.Accepted {
			if x == after || !c.g.isAnc(after, x) || !c.g.isAnc(x, upTo) {
				continue
			}
			for k, v := range c.states[x].m {
				if c.route(k, v) == route {
					return true
				}
			}
		}
		return false
	}
	var out [][]Cutoff
	for _, e := range es {
		if c.g != nil && e.at != named && c.g.isAnc(e.at, named) && readdedBetween(e.at, named) {
			continue
		}
		out = append(out, e.cutoffs)
	}
	return out, len(out) > 0
}

// ErrRoots refuses every record #1 of a chain served more than one: a second start would
// otherwise give whoever signed it authority beside the real chain, and no order of the two is
// safe to prefer, so the chain has no start until the extra one is withdrawn.
var ErrRoots = fmt.Errorf("%w: the chain has more than one record #1", ErrChain)

// acceptedRoots lists the accepted records with no effective parent: a chain's starts.
func acceptedRoots(g *graph, acc map[[32]byte]bool, eff map[[32]byte][][32]byte) [][32]byte {
	var rs [][32]byte
	for _, n := range g.order {
		if acc[n.h] && len(eff[n.h]) == 0 {
			rs = append(rs, n.h)
		}
	}
	return rs
}

// heldOnBranch reports whether route is a tuple a state held at h, an ancestor of h or a
// descendant of h: the line of the chain a reference to h vouches for, and no competing branch.
func (c *AuthChain) heldOnBranch(h [32]byte, route string) bool {
	if c == nil || c.g == nil {
		return false
	}
	if c.branch == nil {
		c.branch = map[[32]byte]map[string]bool{}
	}
	set, ok := c.branch[h]
	if !ok {
		set = map[string]bool{}
		for x := range c.Accepted {
			if c.g.isAnc(x, h) || c.g.isAnc(h, x) {
				for k, v := range c.states[x].m {
					set[c.route(k, v)] = true
				}
			}
		}
		c.branch[h] = set
	}
	return set[route]
}

// StateAt returns the tuples at an accepted record (members, grants or admins), or false.
func (c *AuthChain) StateAt(h [32]byte) (map[string]string, bool) {
	if c == nil {
		return nil, false
	}
	s, ok := c.states[h]
	return s.m, ok
}

// State is the tuples at the single head; false while forked.
func (c *AuthChain) State() (map[string]string, bool) {
	if len(c.Heads) != 1 {
		return nil, false
	}
	return c.StateAt(c.Heads[0])
}

// Head is the single head, or false while forked or empty.
func (c *AuthChain) Head() ([32]byte, bool) {
	if len(c.Heads) != 1 {
		return [32]byte{}, false
	}
	return c.Heads[0], true
}

// judgement is one record's outcome at its parent state.
type judgement struct {
	next    aState
	routes  []string // the authority tuples that sign it
	ends    []string // the tuples it ends in its own chain
	removed []string // the keys it removes (changed entries included)
	folds   map[string]string
	st      standing
	// discarded are tuples only a fork branch added that a re-anchor drops: they have no kept
	// part anywhere (Chain core item 3).
	discarded []string
}

// authRules is what a chain type adds to the shared engine.
type authRules struct {
	typ     string
	chainID []byte
	init    aState
	// judge checks n at its parent state (the re-anchor's computed state for a re-anchor).
	judge func(g *graph, n *cnode, st aState, ps [][32]byte) (judgement, error)
	// reanchor computes a re-anchor's state from the dominator's and the subgraph's removals.
	reanchor func(base aState, sub []*cnode, js map[[32]byte]judgement) aState
	// stated is the state a re-anchor record lists, to compare with the computed one.
	stated func(r Record) aState
	// narrowRefused is true where an ended authority's record is refused, not narrowed.
	narrowRefused bool
	// effective reports whether an accepted record's endings take effect elsewhere.
	effective func(n *cnode, j judgement) bool
	// route names the authority a state tuple gives, so a re-anchor that drops it ends it.
	route func(key, val string) string
	// added is the state key an add or grant record adds, if any.
	added func(r Record) string
}

var ErrPolicy = fmt.Errorf("%w: signer not authorised under the share policy", ErrSigner)

func (rules authRules) verify(id string, recs []Record, inChain func(Record) bool) *AuthChain {
	g, refused := newGraph(recs, rules.typ, inChain)
	forced, roots := map[[32]byte]bool{}, map[[32]byte]bool{}
	var acc map[[32]byte]bool
	var eff map[[32]byte][][32]byte
	var states map[[32]byte]aState
	var js map[[32]byte]judgement
	for round := 0; ; round++ {
		if round == maxChainRounds {
			return &AuthChain{Type: rules.typ, ID: id, Accepted: map[[32]byte]Record{}, Refused: tooLong(g, refused),
				Narrowed: map[[32]byte]bool{}, Endings: Endings{}, Ever: map[string]bool{}, Void: map[string]bool{}, g: g,
				states: map[[32]byte]aState{}}
		}
		acc, eff, states, js = map[[32]byte]bool{}, map[[32]byte][][32]byte{}, map[[32]byte]aState{}, map[[32]byte]judgement{}
		g.dom = newDoms(g, acc, eff)
		gap := map[[32]byte]bool{}
		for _, n := range g.order {
			delete(refused, n.h)
			ps, ok := g.effParents(n, acc, eff, gap)
			eff[n.h] = ps
			if ok && len(ps) == 0 && len(n.parents) > 0 {
				ok = false // every parent refused, back to the start: never a second record #1
			}
			if !ok || roots[n.h] {
				gap[n.h] = true
			}
			switch {
			case roots[n.h]:
				refused[n.h] = ErrRoots
			case forced[n.h]:
				refused[n.h] = ErrEnded
			case !ok:
				refused[n.h] = ErrGap
			default:
				j, err := rules.judgeAt(g, n, ps, acc, states, js)
				switch {
				case err != nil:
					refused[n.h] = err
				case j.st == void || (j.st == narrow && rules.narrowRefused):
					refused[n.h] = ErrEnded
				default:
					acc[n.h], states[n.h], js[n.h] = true, j.next, j
				}
			}
		}
		more := g.endingRefusals(acc,
			func(n *cnode) []string { return js[n.h].routes },
			func(n *cnode) []string {
				// An ended authority's ending applies none of its cutoffs. A re-anchor settles its
				// own subgraph; what it drops can't sign after it, having left the state, so its
				// endings reach only other chains.
				if js[n.h].st != full || string(n.r.Field("action")) == "re-anchor" {
					return nil
				}
				return js[n.h].ends
			})
		grew := false
		for h := range more {
			if !forced[h] {
				forced[h], grew = true, true
			}
		}
		if rs := acceptedRoots(g, acc, eff); len(rs) > 1 {
			for _, h := range rs {
				roots[h], grew = true, true
			}
		}
		if !grew {
			break
		}
	}
	c := &AuthChain{Type: rules.typ, ID: id, Accepted: map[[32]byte]Record{}, Refused: refused, Narrowed: map[[32]byte]bool{},
		Endings: Endings{}, endingsAt: map[string][]endingRec{}, Ever: map[string]bool{}, Void: map[string]bool{}, g: g, states: states, route: rules.route}
	for _, n := range g.order {
		if !acc[n.h] {
			continue
		}
		c.Accepted[n.h] = n.r
		if rules.route != nil {
			for k, v := range states[n.h].m {
				c.Ever[rules.route(k, v)] = true
			}
		}
		j := js[n.h]
		for _, route := range j.routes {
			if fields(route, 3)[0] == "admin" {
				if c.OrgAdminSigned == nil {
					c.OrgAdminSigned = make(map[[32]byte]bool)
				}
				c.OrgAdminSigned[n.h] = true
				break
			}
		}
		if j.st != full {
			c.Narrowed[n.h] = true
			if rules.added != nil {
				if k := rules.added(n.r); k != "" && states[n.h].m[k] == "" {
					c.Void[k] = true
				}
			}
			continue
		}
		if rules.effective == nil || rules.effective(n, j) {
			cs, _ := DecodeCutoffs(n.r.Field("cutoffs"))
			for _, e := range j.ends {
				c.Endings.add(e, cs)
				c.endingsAt[e] = append(c.endingsAt[e], endingRec{at: n.h, cutoffs: cs})
			}
			for _, e := range j.discarded {
				c.Endings.add(e, nil)
				c.endingsAt[e] = append(c.endingsAt[e], endingRec{at: n.h, cutoffs: nil})
			}
		}
	}
	c.Heads = heads(g.order, acc, eff)
	return c
}

// acceptedAncestors are h's nearest accepted ancestors on every parent path (h itself when
// accepted): where a key-version record names a refused head, EE17's forward rule runs from
// these (Chain core item 4).
func (c *AuthChain) acceptedAncestors(h [32]byte) [][32]byte {
	if _, ok := c.Accepted[h]; ok {
		return [][32]byte{h}
	}
	// One walk with a visited set: served refused records can form diamonds, and a walk per
	// path would be exponential in their depth.
	var out [][32]byte
	seen := map[[32]byte]bool{h: true}
	stack := [][32]byte{h}
	for len(stack) > 0 {
		x := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		n, ok := c.g.nodes[x]
		if !ok {
			continue
		}
		for _, p := range n.parents {
			if seen[p] {
				continue
			}
			seen[p] = true
			if _, ok := c.Accepted[p]; ok {
				out = append(out, p)
			} else {
				stack = append(stack, p)
			}
		}
	}
	slices.SortFunc(out, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
	return out
}

// served reports whether h is a record of this chain (accepted or refused).
func (c *AuthChain) served(h [32]byte) bool {
	if c == nil || c.g == nil {
		return false
	}
	_, ok := c.g.nodes[h]
	return ok
}

// descends reports whether b is a or a descendant of a.
func (c *AuthChain) descends(a, b [32]byte) bool { return c.g.isAnc(a, b) }

// judgeAt computes n's parent state (a re-anchor's from the dominator) and judges it.
func (rules authRules) judgeAt(g *graph, n *cnode, ps [][32]byte, acc map[[32]byte]bool, states map[[32]byte]aState, js map[[32]byte]judgement) (judgement, error) {
	action := string(n.r.Field("action"))
	merge := action == "re-anchor" || (rules.typ == TypeOrgRoot && action == "re-root" && len(ps) > 1)
	var st, base aState
	switch {
	case len(ps) == 0:
		st = rules.init.clone()
	case !merge && len(ps) > 1:
		return judgement{}, fmt.Errorf("%w: only a re-anchor has several parents", ErrChain)
	case !merge:
		st = states[ps[0]].clone()
	default:
		base = rules.init.clone()
		d, ok := g.dominator(ps)
		if ok {
			base = states[d].clone()
		}
		var sub []*cnode
		for _, x := range g.order {
			if !acc[x.h] || (ok && g.isAnc(x.h, d)) {
				continue
			}
			for _, p := range ps {
				if g.isAnc(x.h, p) {
					sub = append(sub, x)
					break
				}
			}
		}
		st = rules.reanchor(base.clone(), sub, js)
		if action == "re-anchor" && !sameAState(st, rules.stated(n.r)) {
			return judgement{}, ErrReanchor
		}
	}
	j, err := rules.judge(g, n, st, ps)
	if err == nil && merge {
		// A merge (a re-anchor, or a re-root naming every fork head) ends every tuple a parent
		// held that its resulting state drops (Chain core item 3): one held at D under its
		// cutoffs, one only a branch added with no kept part at all.
		for _, p := range ps {
			for k, v := range states[p].m {
				if j.next.m[k] == v {
					continue
				}
				if base.m[k] == v {
					j.ends = append(j.ends, rules.route(k, v))
				} else {
					j.discarded = append(j.discarded, rules.route(k, v))
				}
			}
		}
		slices.Sort(j.ends)
		j.ends = slices.Compact(j.ends)
		slices.Sort(j.discarded)
		j.discarded = slices.Compact(j.discarded)
	}
	return j, err
}

func sameAState(a, b aState) bool {
	return maps.Equal(a.m, b.m) && slices.Equal(a.domains, b.domains) && a.policy == b.policy
}

// reanchorRemovals is Chain core item 3's state: the dominator's minus every removal an
// accepted subgraph record made, with no addition from it.
func reanchorRemovals(base aState, sub []*cnode, js map[[32]byte]judgement) aState {
	for _, x := range sub {
		for _, k := range js[x.h].removed {
			delete(base.m, k)
		}
	}
	return base
}

// ---- org root (EE22) ----

// OrgRoot is a verified org-root chain, with the policy transitions other chains need.
type OrgRoot struct {
	*AuthChain
	// Admins holds every admin tuple ("account|bundle hash") a full record ever added.
	Admins map[string]bool
	// Transitions are the policy changes in chain order, each ending the previous policy where
	// its cutoffs don't keep a record. Only those on a current head's line count.
	Transitions []PolicyTransition
}

// PolicyTransition is a genesis, policy, re-root, last-admin removal, or a merge whose policy
// differs from a parent's: from its cutoffs on, a chain it names runs under Policy. At is the
// org-root record that made it.
type PolicyTransition struct {
	Policy  string
	Cutoffs []Cutoff
	At      [32]byte
}

// onLine reports whether t's record is (or precedes) head h: a transition a branch the root
// has since dropped (a merge kept another policy) decides nothing.
func (o *OrgRoot) onLine(t PolicyTransition, h [32]byte) bool { return o.g.isAnc(t.At, h) }

func adminRoute(acct string, bh []byte) string { return rtuple("admin", acct, string(bh)) }

// rtuple encodes a route, a state key or a state value: each field length-prefixed (bind), so
// no two field lists share a string whatever bytes an account ID or hash holds. Every route and
// composite key is built here and read back with fields, never by separator or prefix.
func rtuple(f ...string) string { return string(bind(f...)) }

// fields decodes a tuple of n fields, or n empty fields when it isn't one.
func fields(t string, n int) []string {
	out := make([]string, n)
	if el, err := unbind([]byte(t), n); err == nil {
		for i, e := range el {
			out[i] = string(e)
		}
	}
	return out
}

// VerifyOrgRoot checks an org's root chain. approved holds the re-root records this client's
// member approved (EE22): an unapproved re-root is refused and forks nothing.
func VerifyOrgRoot(org string, dir Directory, approved map[[32]byte]bool, recs []Record) *OrgRoot {
	chainID := ChainID("org-root", org)
	rules := authRules{typ: TypeOrgRoot, chainID: chainID, init: aState{policy: "confirm"}, narrowRefused: true,
		route: func(k, v string) string { return adminRoute(k, []byte(v)) }}
	rules.stated = func(r Record) aState {
		s := aState{m: map[string]string{}, policy: string(r.Field("share policy"))}
		el, _ := decList(r.Field("state"))
		for _, e := range el {
			t, err := unbind(e, 2)
			if err != nil {
				continue // DecodeRecord already refuses a malformed tuple; never index one
			}
			s.m[string(t[0])] = string(t[1])
		}
		s.domains = stringsOf(r.Field("domain list"))
		return s
	}
	rules.reanchor = func(base aState, sub []*cnode, js map[[32]byte]judgement) aState {
		st := reanchorRemovals(base, sub, js)
		for _, x := range sub {
			switch string(x.r.Field("action")) {
			case "domains", "re-anchor":
				st.domains = union(st.domains, stringsOf(x.r.Field("domain list")))
			}
			if p := string(x.r.Field("share policy")); p == "admin-signed" && string(x.r.Field("action")) != "re-root" {
				st.policy = p // the stricter policy any branch names
			}
		}
		return st
	}
	rules.judge = func(g *graph, n *cnode, st aState, ps [][32]byte) (judgement, error) {
		acct, dst, err := g.deviceSigner(dir, n, chainID, ps, true)
		if err != nil {
			return judgement{}, err
		}
		r := n.r
		action := string(r.Field("action"))
		admin, bh := string(r.Field("admin account ID")), r.Field("admin bundle hash")
		cs, _ := DecodeCutoffs(r.Field("cutoffs"))
		j := judgement{next: st.clone(), st: dst}
		signedByAdmin := func() bool {
			b, ok := st.m[acct]
			if ok {
				j.routes = append(j.routes, adminRoute(acct, []byte(b)))
			}
			return ok
		}
		switch action {
		case "genesis":
			if len(ps) != 0 || acct != admin || !dir.hasBundle(admin, bh) {
				return judgement{}, ErrSigner
			}
			j.routes = []string{adminRoute(admin, bh)}
			j.next = aState{m: map[string]string{admin: string(bh)}, policy: string(r.Field("share policy"))}
		case "add-admin":
			if !signedByAdmin() || !dir.hasBundle(admin, bh) {
				return judgement{}, ErrSigner
			}
			old, replacing := st.m[admin]
			if replacing && old == string(bh) {
				return judgement{}, fmt.Errorf("%w: admin already listed", ErrChain)
			}
			if replacing != (len(cs) > 0) {
				return judgement{}, fmt.Errorf("%w: a replacement add-admin, and only it, carries cutoffs", ErrChain)
			}
			if replacing {
				j.ends, j.removed = []string{adminRoute(admin, []byte(old))}, []string{admin}
			}
			j.next.m[admin] = string(bh)
		case "remove-admin":
			old, ok := st.m[admin]
			if !ok || !signedByAdmin() {
				return judgement{}, ErrSigner
			}
			j.ends, j.removed = []string{adminRoute(admin, []byte(old))}, []string{admin}
			delete(j.next.m, admin)
			if len(j.next.m) == 0 {
				j.next.policy = "confirm" // the last admin removed: the org falls back (EE22)
			}
		case "re-root":
			if !approved[n.h] || acct != admin || !dir.hasBundle(admin, bh) {
				return judgement{}, ErrSigner
			}
			for a, b := range st.m {
				if a == admin && b == string(bh) {
					continue // the re-rooter keeps its own unchanged tuple, as a merge does
				}
				j.ends = append(j.ends, adminRoute(a, []byte(b)))
				j.removed = append(j.removed, a)
			}
			j.routes = []string{adminRoute(admin, bh)}
			j.next.m = map[string]string{admin: string(bh)}
			j.next.policy = string(r.Field("share policy"))
			if len(ps) > 1 && !slices.Equal(stringsOf(r.Field("domain list")), st.domains) {
				return judgement{}, ErrReanchor
			}
		case "domains":
			if !signedByAdmin() {
				return judgement{}, ErrSigner
			}
			j.next.domains = stringsOf(r.Field("domain list"))
		case "policy":
			if !signedByAdmin() {
				return judgement{}, ErrSigner
			}
			j.next.policy = string(r.Field("share policy"))
		case "re-anchor":
			// st is the computed state: the signer is an admin at D no subgraph removal ended.
			if !signedByAdmin() {
				return judgement{}, ErrSigner
			}
		}
		slices.Sort(j.ends)
		return j, nil
	}
	c := rules.verify(org, recs, func(r Record) bool { return r.Scope == org })
	o := &OrgRoot{AuthChain: c, Admins: map[string]bool{}}
	for _, n := range c.g.order {
		if _, ok := c.Accepted[n.h]; !ok || c.Narrowed[n.h] {
			continue
		}
		st := c.states[n.h]
		for a, b := range st.m {
			o.Admins[adminRoute(a, []byte(b))] = true
		}
		cs, _ := DecodeCutoffs(n.r.Field("cutoffs"))
		switch string(n.r.Field("action")) {
		case "genesis", "policy", "re-root":
			o.Transitions = append(o.Transitions, PolicyTransition{Policy: st.policy, Cutoffs: cs, At: n.h})
		case "remove-admin":
			if len(st.m) == 0 {
				o.Transitions = append(o.Transitions, PolicyTransition{Policy: "confirm", Cutoffs: cs, At: n.h})
			}
		case "re-anchor":
			// A merge keeps the stricter policy: where a parent's differed, the merge is a
			// transition back to it.
			for _, p := range n.parents {
				if ps, ok := c.states[p]; ok && ps.policy != st.policy {
					o.Transitions = append(o.Transitions, PolicyTransition{Policy: st.policy, Cutoffs: cs, At: n.h})
					break
				}
			}
		}
	}
	return o
}

// Policy is the share policy at the single head (confirm with no root); admin-signed, the
// stricter, while the root is forked.
func (o *OrgRoot) Policy() string {
	if o == nil || len(o.Heads) == 0 && !o.unstarted() {
		return "confirm"
	}
	if len(o.Heads) != 1 {
		return "admin-signed"
	}
	return o.states[o.Heads[0]].policy
}

// Domains is the verified domain list at the single head; while forked, every domain listed at
// any head (a fork never drops a domain, EE23).
func (o *OrgRoot) Domains() []string {
	var out []string
	if o == nil {
		return nil
	}
	for _, h := range o.Heads {
		out = union(out, o.states[h].domains)
	}
	for i, d := range out {
		out[i] = NormalizeDomain(d) // a list signed before signing normalized still matches
	}
	return slices.Compact(slices.Sorted(slices.Values(out)))
}

// NormalizeDomain is the one form a domain is signed and compared in: lower case, with no
// trailing dot. A list signed in mixed case must never stop matching an org address (EE23).
func NormalizeDomain(d string) string {
	return strings.TrimSuffix(strings.ToLower(d), ".")
}

// unstarted reports an org root whose served records were all refused (two geneses, say):
// the org has a root but no start, so it is held to admin-signed with no admin, and nothing
// that needs either proceeds. Falling back to confirm would let anyone who serves a second
// genesis loosen the policy.
func (o *OrgRoot) unstarted() bool {
	return o != nil && o.AuthChain != nil && len(o.Accepted) == 0 && len(o.Refused) > 0
}

// policyAt is the share policy for record n of chain chainID in g: the latest transition whose
// cutoffs don't keep n there, or confirm before any.
func (o *OrgRoot) policyAt(g *graph, chainID []byte, n *cnode) string {
	p := "confirm"
	if o == nil {
		return p
	}
	if o.unstarted() {
		return "admin-signed"
	}
	// Along each head's line, the latest transition whose cutoffs don't keep n; while the root
	// is forked, the stricter of the heads' answers (as Policy does).
	for _, h := range o.Heads {
		hp := "confirm"
		for _, t := range o.Transitions {
			if o.onLine(t, h) && g.standingAt(t.Cutoffs, chainID, n, nil, false) != full {
				hp = t.Policy
			}
		}
		if hp == "admin-signed" {
			return hp
		}
		p = hp
	}
	return p
}

// adminSigner judges n's signer as an admin under the org root: an admin tuple a full record
// added, standing where its endings leave it.
func (o *OrgRoot) adminSigner(g *graph, dir Directory, n *cnode, chainID []byte, ps [][32]byte, acct string) (string, standing, bool) {
	if o == nil {
		return "", void, false
	}
	var cands []string
	for route := range o.Admins {
		if f := fields(route, 3); f[0] == "admin" && f[1] == acct {
			cands = append(cands, route)
		}
	}
	return bestRoute(cands, func(route string) (standing, bool) {
		if cs, ended := o.Endings[route]; ended {
			return g.standingUnder(cs, chainID, n, ps, true), true
		}
		return full, false
	})
}

// bestRoute is the route a signer relies on among its candidate routes: the best standing; among
// equals one no ending names (a current tuple); then the least route. Every client picks the same
// one, whatever order a map gives the candidates.
func bestRoute(cands []string, standingOf func(route string) (standing, bool)) (string, standing, bool) {
	slices.Sort(cands)
	best, found, foundEnded := void, "", false
	for _, r := range cands {
		st, ended := standingOf(r)
		if found == "" || st < best || (st == best && foundEnded && !ended) {
			best, found, foundEnded = st, r, ended
		}
	}
	return found, best, found != ""
}

func stringsOf(b []byte) []string {
	el, _ := decList(b)
	out := make([]string, len(el))
	for i, e := range el {
		out[i] = string(e)
	}
	return out
}

func union(a, b []string) []string {
	out := slices.Clone(a)
	for _, x := range b {
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	slices.Sort(out)
	return out
}
