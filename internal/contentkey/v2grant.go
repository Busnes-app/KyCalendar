package contentkey

import (
	"fmt"
	"slices"
)

// ---- calendar grants (EE21) ----

var roleRank = map[string]int{"reader": 1, "editor": 2, "manager": 3}

func grantKey(kind, id string) string         { return rtuple(kind, id) }
func grantVal(role string, rh []byte) string  { return rtuple(role, string(rh)) }
func grantRoute(cal, key, val string) string  { return rtuple("grant", cal, key, val) }
func splitGrantVal(v string) (string, string) { f := fields(v, 2); return f[0], f[1] }
func splitGrantKey(k string) (string, string) { f := fields(k, 2); return f[0], f[1] }

// GrantRole is the role the single-headed grant chain gives a target, or "".
func (c *AuthChain) GrantRole(kind, id string) string {
	if c == nil {
		return ""
	}
	st, ok := c.State()
	if !ok {
		return ""
	}
	role, _ := splitGrantVal(st[grantKey(kind, id)])
	return role
}

// Grants is what a calendar's grant chain check needs besides its records.
type Grants struct {
	Calendar string
	// Owner is the calendar's personal owner, or empty for a calendar with none.
	Owner   string
	Dir     Directory
	Root    *OrgRoot
	Rosters map[string]*AuthChain // verified roster chains by group ID
}

// GrantTargets lists, sorted, the targets of one kind the single-headed grant chain covers now.
func (c *AuthChain) GrantTargets(kind string) []string {
	if c == nil {
		return nil
	}
	st, _ := c.State()
	var ids []string
	for key := range st {
		if k, id := splitGrantKey(key); k == kind {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// emptiedBetween reports whether any accepted record strictly after from and at or before to
// had an empty state (EE21, round 17 Opus M-3).
func (c *AuthChain) emptiedBetween(from, to [32]byte) bool {
	if c == nil || c.g == nil {
		return false
	}
	for x := range c.Accepted {
		if x != from && c.g.isAnc(from, x) && c.g.isAnc(x, to) && len(c.states[x].m) == 0 {
			return true
		}
	}
	return false
}

// GroupGrantPendingForCalendar reports whether a group grant naming grantRosterHead must stay
// pending (no calendar key wrap, no calendar authority) on a calendar owned by owner (empty for
// a non-personal calendar). A group is pending if its roster chain is missing, forked, does not
// contain grantRosterHead on its current head's line (EE21, round 16 Neon F2, round 17 Opus L-3),
// or — for a personal calendar — emptied after grantRosterHead (round 17 Opus M-3).
func GroupGrantPendingForCalendar(owner string, grantRosterHead [32]byte, roster *AuthChain) bool {
	if roster == nil || roster.g == nil || len(roster.Heads) != 1 {
		return true
	}
	if _, ok := roster.Accepted[grantRosterHead]; !ok {
		return true
	}
	head := roster.Heads[0]
	if !roster.g.isAnc(grantRosterHead, head) {
		return true
	}
	if owner != "" && roster.emptiedBetween(grantRosterHead, head) {
		return true
	}
	return false
}

// groupSigner judges acct acting through group G's grant on the calendar: G counts only if
// the roster head the grant names lies in G's verified roster chain (EE21), and acct is a
// member by a tuple a roster state held on that head's line (the head, its ancestors or its
// descendants, never a competing branch), standing where that tuple's endings leave it in this
// chain (a removed member keeps only what the removal's cutoffs keep).
func (in Grants) groupSigner(g *graph, n *cnode, chainID []byte, ps [][32]byte, group, rh, acct string, authChain bool) (string, standing, bool) {
	rc := in.Rosters[group]
	if rc == nil || len(rh) != 32 {
		return "", void, false
	}
	rh32 := [32]byte([]byte(rh))
	if _, ok := rc.Accepted[rh32]; !ok {
		return "", void, false
	}
	var cands []string
	for route := range rc.Ever {
		if f := fields(route, 4); f[0] == "member" && f[1] == group && f[2] == acct && rc.heldOnBranch(rh32, route) {
			if in.Owner != "" && rc.onlyAfterEmpty(rh32, route) {
				continue // personal C: a member added only after G emptied needs C's owner to re-grant (round 17 Opus M-3)
			}
			cands = append(cands, route)
		}
	}
	return bestRoute(cands, func(route string) (standing, bool) {
		if cs, ended := rc.endingsFor(route, rh32); ended {
			return g.standingUnder(cs, chainID, n, ps, authChain), true
		}
		return full, false
	})
}

// onlyAfterEmpty reports whether every accepted state on from's line that holds route lies at
// or after an empty state strictly following from.
func (c *AuthChain) onlyAfterEmpty(from [32]byte, route string) bool {
	if c == nil || c.g == nil {
		return false
	}
	foundBefore := false
	foundAny := false
	for x := range c.Accepted {
		if !c.g.isAnc(x, from) && !c.g.isAnc(from, x) {
			continue
		}
		held := false
		for k, v := range c.states[x].m {
			if c.route(k, v) == route {
				held = true
				break
			}
		}
		if !held {
			continue
		}
		foundAny = true
		if c.g.isAnc(x, from) || !c.emptiedBetween(from, x) {
			foundBefore = true
		}
	}
	return foundAny && !foundBefore
}

// holderSigner judges acct as a holder of the calendar under confirm: a manager grant, or an
// editor grant on a calendar with no manager grant, held directly or through a group.
func (in Grants) holderSigner(g *graph, n *cnode, chainID []byte, ps [][32]byte, st aState, acct string) ([]string, standing, bool) {
	need := "editor"
	for _, v := range st.m {
		if role, _ := splitGrantVal(v); role == "manager" {
			need = "manager"
		}
	}
	keys := make([]string, 0, len(st.m))
	for k := range st.m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	// A direct grant stands in full; otherwise the best standing any group grant gives, so a
	// narrowed group route never hides a better one.
	var best []string
	bestSt := void
	for _, k := range keys {
		v := st.m[k]
		role, rh := splitGrantVal(v)
		if roleRank[role] < roleRank[need] {
			continue
		}
		kind, id := splitGrantKey(k)
		route := grantRoute(in.Calendar, k, v)
		switch {
		case kind == "account" && id == acct:
			return []string{route}, full, true
		case kind == "group":
			if m, s, ok := in.groupSigner(g, n, chainID, ps, id, rh, acct, true); ok && s != void && (best == nil || s < bestSt) {
				best, bestSt = []string{route, m}, s
			}
		}
	}
	return best, bestSt, best != nil
}

// VerifyGrants checks a calendar's grant chain. Its personal owner signs under every policy
// (to an account only, under admin-signed); otherwise an admin under admin-signed, and under
// confirm a manager holder (an editor where no manager grant exists). The first grant of a
// calendar with no holder is signed by its owner or an admin; under confirm, the next grant
// after the last group's revoke may be signed by a member of that group whose role was manager
// or editor (EE6 handover).
func VerifyGrants(org string, in Grants, recs []Record) *AuthChain {
	chainID := ChainID("grant", in.Calendar)
	rules := authRules{typ: TypeGrant, chainID: chainID,
		route: func(k, v string) string { return grantRoute(in.Calendar, k, v) },
		added: func(r Record) string {
			if string(r.Field("action")) == "grant" {
				return grantKey(string(r.Field("target kind")), string(r.Field("target ID")))
			}
			return ""
		}}
	rules.stated = func(r Record) aState {
		s := aState{m: map[string]string{}}
		el, _ := decList(r.Field("state"))
		for _, e := range el {
			t, err := unbind(e, 4)
			if err != nil {
				continue // DecodeRecord already refuses a malformed tuple; never index one
			}
			s.m[grantKey(string(t[0]), string(t[1]))] = grantVal(string(t[2]), t[3])
		}
		return s
	}
	rules.reanchor = func(base aState, sub []*cnode, js map[[32]byte]judgement) aState {
		st := reanchorRemovals(base, sub, js)
		// A kept grant takes the least role it has at D or on any branch, with D's roster head.
		for _, x := range sub {
			if len(js[x.h].removed) > 0 {
				st.handover = ""
			}
			for k, role := range js[x.h].folds {
				if cur, ok := st.m[k]; ok {
					if r, rh := splitGrantVal(cur); roleRank[role] < roleRank[r] {
						st.m[k] = grantVal(role, []byte(rh))
					}
				}
			}
		}
		if len(st.m) == 0 {
			st.handover = ""
		}
		return st
	}
	rules.judge = func(g *graph, n *cnode, st aState, ps [][32]byte) (judgement, error) {
		acct, dst, err := g.deviceSigner(in.Dir, n, chainID, ps, true)
		if err != nil {
			return judgement{}, err
		}
		r := n.r
		action := string(r.Field("action"))
		kind, id := string(r.Field("target kind")), string(r.Field("target ID"))
		key := grantKey(kind, id)
		cs, _ := DecodeCutoffs(r.Field("cutoffs"))
		var routes []string
		var rst standing
		switch {
		case in.Owner != "" && acct == in.Owner:
			if action == "grant" && kind == "group" && in.Root.policyAt(g, chainID, n) == "admin-signed" {
				return judgement{}, fmt.Errorf("%w: under admin-signed an owner grants only to accounts", ErrChain)
			}
			routes, rst = []string{rtuple("owner", acct)}, full
		case !st.had:
			// No candidate authorises itself: the first grant is the owner's or an admin's.
			route, s, ok := in.Root.adminSigner(g, in.Dir, n, chainID, ps, acct)
			if !ok {
				return judgement{}, fmt.Errorf("%w: a calendar's first grant is its owner's or an admin's", ErrSigner)
			}
			routes, rst = []string{route}, s
		default:
			hr, hs, hok := in.holderSigner(g, n, chainID, ps, st, acct)
			if !hok && in.Owner == "" && len(st.m) == 0 && st.last != "" {
				// EE6 handover: a member of the last revoked group, while no holder is current.
				// A personal owner is always a current holder, so its calendar never hands over.
				parts := fields(st.last, 3)
				if roleRank[parts[1]] >= roleRank["editor"] {
					if m, s, ok := in.groupSigner(g, n, chainID, ps, parts[0], parts[2], acct, true); ok && s != void {
						hr, hs, hok = []string{m}, s, true
					}
				}
			}
			route, pst, err := policySigner(g, in.Dir, in.Root, n, chainID, ps, acct, func() (string, bool) {
				if hok {
					return hr[0], true
				}
				return "", false
			})
			if err != nil {
				return judgement{}, err
			}
			if hok && route == hr[0] {
				routes, rst = hr, max(pst, hs)
			} else {
				routes, rst = []string{route}, pst
			}
		}
		j := judgement{next: st.clone(), routes: routes, st: max(dst, rst), folds: map[string]string{}}
		old, exists := st.m[key]
		switch action {
		case "grant":
			role, rh := string(r.Field("role")), r.Field("group roster head hash")
			val := grantVal(role, rh)
			oldRole, oldRH := splitGrantVal(old)
			changed := exists && oldRH != string(rh)
			lowered := exists && !changed && roleRank[role] < roleRank[oldRole]
			if exists && old == val {
				return judgement{}, fmt.Errorf("%w: grant already listed", ErrChain)
			}
			if (changed || lowered) != (len(cs) > 0) {
				return judgement{}, fmt.Errorf("%w: a lowered role or changed grant tuple, and only it, carries cutoffs", ErrChain)
			}
			switch {
			case changed:
				j.ends, j.removed = []string{grantRoute(in.Calendar, key, old)}, []string{key}
				delete(j.next.m, key)
				if j.st == full {
					j.next.m[key] = val
				}
			case lowered:
				j.ends, j.folds[key] = []string{grantRoute(in.Calendar, key, old)}, role
				j.next.m[key] = val // a lowering narrows, so it applies even from an ended authority
			default:
				if j.st == full {
					j.next.m[key] = val // a new grant or raised role from an ended authority is void
				}
			}
		case "revoke":
			if !exists {
				return judgement{}, fmt.Errorf("%w: revoke of a grant the calendar doesn't hold", ErrChain)
			}
			j.ends, j.removed = []string{grantRoute(in.Calendar, key, old)}, []string{key}
			delete(j.next.m, key)
			if kind == "group" && len(j.next.m) == 0 {
				role, rh := splitGrantVal(old)
				j.next.last = rtuple(id, role, rh)
			}
		}
		if len(j.next.m) > 0 {
			switch {
			case len(st.m) == 0 && st.last != "":
				j.next.handover = st.last
			case action == "grant" && len(j.removed) == 0:
				j.next.handover = st.handover
			default:
				j.next.handover = ""
			}
			j.next.last = ""
		} else {
			j.next.handover = ""
		}
		j.next.had = st.had || len(j.next.m) > 0
		return j, nil
	}
	return rules.verify(in.Calendar, recs, func(r Record) bool {
		return r.Scope == org && string(r.Field("calendar ID")) == in.Calendar
	})
}
