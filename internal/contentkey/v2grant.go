package contentkey

import (
	"fmt"
	"slices"
	"strings"
)

// ---- calendar grants (EE21) ----

var roleRank = map[string]int{"reader": 1, "editor": 2, "manager": 3}

func grantKey(kind, id string) string         { return kind + "|" + id }
func grantVal(role string, rh []byte) string  { return role + "|" + string(rh) }
func grantRoute(cal, key, val string) string  { return "grant:" + cal + "|" + key + "|" + val }
func splitGrantVal(v string) (string, string) { role, rh, _ := strings.Cut(v, "|"); return role, rh }
func splitGrantKey(k string) (string, string) { kind, id, _ := strings.Cut(k, "|"); return kind, id }

// Grants is what a calendar's grant chain check needs besides its records.
type Grants struct {
	Calendar string
	// Owner is the calendar's personal owner, or empty for a calendar with none.
	Owner   string
	Dir     Directory
	Root    *OrgRoot
	Rosters map[string]*AuthChain // verified roster chains by group ID
}

// groupSigner judges acct acting through group G's grant on the calendar: G counts only if
// the roster head the grant names lies in G's verified roster chain (EE21), and acct is a
// member by a tuple a roster state held on that head's line (the head, its ancestors or its
// descendants, never a competing branch), standing where that tuple's endings leave it in this
// chain (a removed member keeps only what the removal's cutoffs keep).
func (in Grants) groupSigner(g *graph, n *cnode, chainID []byte, ps [][32]byte, group, rh, acct string) (string, standing, bool) {
	rc := in.Rosters[group]
	if rc == nil || len(rh) != 32 {
		return "", void, false
	}
	if _, ok := rc.Accepted[[32]byte([]byte(rh))]; !ok {
		return "", void, false
	}
	best, found := void, ""
	prefix := "member:" + group + "|" + acct + "|"
	for route := range rc.Ever {
		if !strings.HasPrefix(route, prefix) || !rc.heldOnBranch([32]byte([]byte(rh)), route) {
			continue
		}
		st := full
		if cs, ended := rc.Endings[route]; ended {
			st = g.standingAt(cs, chainID, n, ps, true)
		}
		if found == "" || st < best {
			best, found = st, route
		}
	}
	return found, best, found != ""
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
			if m, s, ok := in.groupSigner(g, n, chainID, ps, id, rh, acct); ok && s != void {
				return []string{route, m}, s, true
			}
		}
	}
	return nil, void, false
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
			t, _ := unbind(e, 4)
			s.m[grantKey(string(t[0]), string(t[1]))] = grantVal(string(t[2]), t[3])
		}
		return s
	}
	rules.reanchor = func(base aState, sub []*cnode, js map[[32]byte]judgement) aState {
		st := reanchorRemovals(base, sub, js)
		// A kept grant takes the least role it has at D or on any branch, with D's roster head.
		for _, x := range sub {
			for k, role := range js[x.h].folds {
				if cur, ok := st.m[k]; ok {
					if r, rh := splitGrantVal(cur); roleRank[role] < roleRank[r] {
						st.m[k] = grantVal(role, []byte(rh))
					}
				}
			}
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
			routes, rst = []string{"owner:" + acct}, full
		case !st.had:
			// No candidate authorises itself: the first grant is the owner's or an admin's.
			route, s, ok := in.Root.adminSigner(g, in.Dir, n, chainID, ps, acct)
			if !ok {
				return judgement{}, fmt.Errorf("%w: a calendar's first grant is its owner's or an admin's", ErrSigner)
			}
			routes, rst = []string{route}, s
		default:
			hr, hs, hok := in.holderSigner(g, n, chainID, ps, st, acct)
			if !hok && len(st.m) == 0 && st.last != "" {
				// EE6 handover: a member of the last revoked group, while no holder is current.
				parts := strings.SplitN(st.last, "|", 3)
				if len(parts) == 3 && roleRank[parts[1]] >= roleRank["editor"] {
					if m, s, ok := in.groupSigner(g, n, chainID, ps, parts[0], parts[2], acct); ok && s != void {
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
				j.next.last = id + "|" + role + "|" + rh
			}
		}
		if len(j.next.m) > 0 {
			j.next.last = ""
		}
		j.next.had = st.had || len(j.next.m) > 0
		return j, nil
	}
	return rules.verify(in.Calendar, recs, func(r Record) bool {
		return r.Scope == org && string(r.Field("calendar ID")) == in.Calendar
	})
}
