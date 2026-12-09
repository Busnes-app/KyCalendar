package contentkey

import (
	"fmt"
)

// ---- group rosters (EE21) ----

func memberRoute(group, acct, val string) string { return rtuple("member", group, acct, val) }

func memberVal(bh []byte, compared string) string { return rtuple(string(bh), compared) }

// RosterMemberBundle is the bundle hash a verified roster state pins for account: the one
// bundle the roster entry admitted, so a later bundle naming another address isn't a member's.
func RosterMemberBundle(state map[string]string, account string) ([32]byte, bool) {
	v, ok := state[account]
	if !ok || v == "" {
		return [32]byte{}, false
	}
	bh := fields(v, 2)[0]
	if len(bh) != 32 {
		return [32]byte{}, false
	}
	return [32]byte([]byte(bh)), true
}

// policySigner judges n's signer under the share policy at its position in chainID: under
// admin-signed an admin of the org root; under confirm whoever byConfirm accepts. A signer the
// policy at n doesn't allow, but the policy a transition ended does, stands where that
// transition's cutoffs leave it: an ended authority, narrowed or refused (Chain core item 4).
func policySigner(g *graph, dir Directory, root *OrgRoot, n *cnode, chainID []byte, ps [][32]byte, acct string,
	byConfirm func() (string, bool)) (string, standing, error) {
	byAdmin := func() (string, standing, bool) { return root.adminSigner(g, dir, n, chainID, ps, acct) }
	policy := root.policyAt(g, chainID, n)
	if policy == "admin-signed" {
		if route, st, ok := byAdmin(); ok {
			return route, st, nil
		}
		if route, ok := byConfirm(); ok {
			return route, root.endedAt(g, chainID, n, ps, "admin-signed"), nil
		}
	} else {
		if route, ok := byConfirm(); ok {
			return route, full, nil
		}
		if route, _, ok := byAdmin(); ok {
			return route, root.endedAt(g, chainID, n, ps, "confirm"), nil
		}
	}
	return "", void, ErrPolicy
}

// endedAt is the standing of a record valid only under the policy before the latest
// transition to now that applies to n.
func (o *OrgRoot) endedAt(g *graph, chainID []byte, n *cnode, ps [][32]byte, now string) standing {
	st := void
	if o == nil {
		return st
	}
	for _, t := range o.Transitions {
		live := false
		for _, h := range o.Heads {
			live = live || o.onLine(t, h)
		}
		if t.Policy == now && live {
			if s := g.standingAt(t.Cutoffs, chainID, n, ps, true); s != full {
				st = s
			}
		}
	}
	return st
}

// VerifyRoster checks group's roster chain under the org root (nil when the org has none).
// Under confirm a current member signs; under admin-signed an admin. Record #1 is never signed
// by the member it adds, and an emptied roster reopens only by an admin's add, under every
// policy.
func VerifyRoster(org, group string, dir Directory, root *OrgRoot, recs []Record) *AuthChain {
	chainID := ChainID("roster", group)
	rules := authRules{typ: TypeRoster, chainID: chainID, reanchor: reanchorRemovals,
		route: func(k, v string) string { return memberRoute(group, k, v) },
		added: func(r Record) string {
			if string(r.Field("action")) == "add" {
				return string(r.Field("member account ID"))
			}
			return ""
		}}
	rules.stated = func(r Record) aState {
		s := aState{m: map[string]string{}}
		el, _ := decList(r.Field("state"))
		for _, e := range el {
			t, err := unbind(e, 3)
			if err != nil {
				continue // DecodeRecord already refuses a malformed tuple; never index one
			}
			s.m[string(t[0])] = memberVal(t[1], string(t[2]))
		}
		return s
	}
	rules.judge = func(g *graph, n *cnode, st aState, ps [][32]byte) (judgement, error) {
		acct, dst, err := g.deviceSigner(dir, n, chainID, ps, true)
		if err != nil {
			return judgement{}, err
		}
		r := n.r
		action := string(r.Field("action"))
		member := string(r.Field("member account ID"))
		cs, _ := DecodeCutoffs(r.Field("cutoffs"))
		var route string
		var rst standing
		switch {
		case len(ps) == 0:
			// Record #1: an admin, or under confirm any account but the one it adds (EE21).
			route, rst, err = policySigner(g, dir, root, n, chainID, ps, acct, func() (string, bool) {
				return rtuple("bootstrap", acct), acct != member
			})
		case action == "add" && st.had && len(st.m) == 0:
			// An emptied roster is closed: only an admin under the pinned org root reopens it.
			var ok bool
			route, rst, ok = root.adminSigner(g, dir, n, chainID, ps, acct)
			if !ok {
				err = fmt.Errorf("%w: an emptied roster reopens only by an admin", ErrSigner)
			}
		default:
			route, rst, err = policySigner(g, dir, root, n, chainID, ps, acct, func() (string, bool) {
				v, ok := st.m[acct]
				return memberRoute(group, acct, v), ok
			})
		}
		if err != nil {
			return judgement{}, err
		}
		j := judgement{next: st.clone(), routes: []string{route}, st: max(dst, rst)}
		switch action {
		case "add":
			bh, cmp := r.Field("member bundle hash"), string(r.Field("compared"))
			if !dir.hasBundle(member, bh) {
				return judgement{}, fmt.Errorf("%w: member bundle isn't the member's", ErrChain)
			}
			old, replacing := st.m[member]
			val := memberVal(bh, cmp)
			if replacing && old == val {
				return judgement{}, fmt.Errorf("%w: member already listed", ErrChain)
			}
			if replacing != (len(cs) > 0) {
				return judgement{}, fmt.Errorf("%w: a replaced member entry, and only it, carries cutoffs", ErrChain)
			}
			if replacing {
				j.ends, j.removed = []string{memberRoute(group, member, old)}, []string{member}
				delete(j.next.m, member)
			}
			if j.st == full {
				j.next.m[member] = val // an ended authority's addition is void
			}
		case "remove":
			old, ok := st.m[member]
			if !ok {
				return judgement{}, fmt.Errorf("%w: remove of a non-member", ErrChain)
			}
			j.ends, j.removed = []string{memberRoute(group, member, old)}, []string{member}
			delete(j.next.m, member)
		}
		j.next.had = st.had || len(j.next.m) > 0
		return j, nil
	}
	return rules.verify(group, recs, func(r Record) bool { return r.Scope == org && string(r.Field("group ID")) == group })
}
