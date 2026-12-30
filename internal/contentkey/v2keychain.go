package contentkey

import (
	"bytes"
	"fmt"
	"maps"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// ---- key-version chains (EE17) ----

// KeyChainIn is what a calendar or group key-version chain check needs besides its records.
type KeyChainIn struct {
	Scope string // "calendar" or "group"
	ID    string
	// Owner is a calendar's personal owner (empty for a group or a calendar with none).
	Owner string
	Dir   Directory
	// Authority is the grant chain of a calendar, or the roster chain of a group.
	Authority *AuthChain
	// Rosters are the verified roster chains of the groups a calendar is granted to.
	Rosters map[string]*AuthChain
}

// KeyChain is a verified key-version chain.
type KeyChain struct {
	Scope, ID string
	// Owner is the personal owner the chain was verified under (KeyChainIn.Owner).
	Owner    string
	Accepted map[[32]byte]Record
	Refused  map[[32]byte]error
	Heads    [][32]byte // more than one is a fork: writes halt until a resolve
	// Versions holds every public key the chain reaches, by version.
	Versions map[uint64][]byte
	// Untrusted holds the versions Rule 2 keeps readable: made by an ended authority outside
	// its kept part, or relying on a void addition (Chain core item 4). Every part under one is
	// untrusted, and the chain is due while its head's version is one.
	Untrusted map[uint64]bool
	// Wraps holds the wrap ciphertext hashes accepted records bind, each with the entries that
	// bind it: a wrap stays valid while such a record does, after its wrapper's revocation
	// (EE9(1)).
	Wraps map[[32]byte][]WrapBinding
	// Due is true when no client may write under the head's version: it is untrusted, or the
	// grants or roster at the authority's head no longer cover the head's holders (EE9(2)).
	Due bool
	// current is the head's non-pending holders as clean records declare them (EE6).
	current map[holder]bool
}

// WrapBinding is one wrap-list entry of an accepted key-chain record: the account that signed
// the record (the wrapper), and the version and target the entry names. The version is always
// the record's own.
type WrapBinding struct {
	Wrapper              string
	Version              uint64
	TargetKind, TargetID string
}

type holder struct{ kind, id string }

type kState struct {
	version uint64
	key     []byte
	holders map[holder]bool
	named   [32]byte
	hasHead bool
	// current: non-pending holders from the nearest clean records. A Rule 2 record's own
	// holder list binds no wraps of a clean version, so it never declares a current holder.
	current map[holder]bool
}

var ErrForward = fmt.Errorf("%w: a key-version record's authority head moved back", ErrChain)

// VerifyKeyChain checks a calendar or group key-version chain against its verified grant or
// roster chain (EE17). Record #1 is the creator's: a calendar's personal owner (its identity key
// at a web enrollment), or a holder the named grant covers; on a calendar only a manager or
// editor shares or rotates, and on a group any member by its roster at the named head. Named
// heads only move forward, a rotate or resolve lists exactly the holders its head covers, and
// a resolve's parents are every fork head. A record an ended or void-added authority made is
// kept readable under Rule 2.
func VerifyKeyChain(org string, in KeyChainIn, recs []Record) *KeyChain {
	chainID := ChainID(in.Scope, in.ID)
	headField := "grant head hash"
	if in.Scope == "group" {
		headField = "roster head hash"
	}
	g, refused := newGraph(recs, TypeChain, func(r Record) bool {
		return r.Scope == org && string(r.Field("scope")) == in.Scope && string(r.Field("scope ID")) == in.ID
	})
	roots := map[[32]byte]bool{}
	for {
		kc, more := in.pass(g, refused, roots, chainID, headField)
		if !more {
			return kc
		}
	}
}

// pass judges every record once, refusing those in roots. It reports true, with roots grown,
// when it accepted more than one record #1: then every start is refused and the pass reruns.
func (in KeyChainIn) pass(g *graph, refused map[[32]byte]error, roots map[[32]byte]bool, chainID []byte, headField string) (*KeyChain, bool) {
	kc := &KeyChain{Scope: in.Scope, ID: in.ID, Owner: in.Owner, Accepted: map[[32]byte]Record{}, Refused: refused,
		Versions: map[uint64][]byte{}, Untrusted: map[uint64]bool{}, Wraps: map[[32]byte][]WrapBinding{}}
	acc, eff, gap := map[[32]byte]bool{}, map[[32]byte][][32]byte{}, map[[32]byte]bool{}
	states := map[[32]byte]kState{}
	rule2Rec := map[[32]byte]bool{}
	for _, n := range g.order {
		delete(refused, n.h)
		ps, ok := g.effParents(n, acc, eff, gap)
		eff[n.h] = ps
		if ok && len(ps) == 0 && len(n.parents) > 0 {
			ok = false // every parent refused, back to the start: never a second record #1
		}
		if !ok {
			gap[n.h] = true
			refused[n.h] = ErrGap
			continue
		}
		if roots[n.h] {
			gap[n.h] = true
			refused[n.h] = ErrRoots
			continue
		}
		st, rule2, err := in.judge(g, n, ps, states, chainID, headField)
		if err != nil {
			refused[n.h] = err
			continue
		}
		st.current = map[holder]bool{}
		if rule2 {
			for _, p := range ps {
				maps.Copy(st.current, states[p].current)
			}
		} else {
			for _, he := range holderEntries(n.r) {
				if !he.pending {
					st.current[holder{he.kind, he.id}] = true
				}
			}
		}
		acc[n.h], states[n.h] = true, st
		kc.Accepted[n.h] = n.r
		reason := string(n.r.Field("reason"))
		if rule2 {
			rule2Rec[n.h] = true
			if reason != "share" && reason != "handover" {
				kc.Untrusted[st.version] = true
			}
		}
		if _, seen := kc.Versions[st.version]; !seen {
			kc.Versions[st.version] = st.key
		}
		wraps, _ := decList(n.r.Field("wrap list"))
		for _, w := range wraps {
			t, err := unbind(w, 4)
			if err != nil {
				continue // DecodeRecord already refuses a malformed tuple; never index one
			}
			v, err := decInt(t[0])
			if err != nil || len(t[3]) != 32 {
				continue
			}
			// Clean share and handover records may bind wraps of historical versions already in
			// the chain (Sharing step 3, EE6, round 15 Neon M3 split custody). Version-creating
			// records and Rule 2 records bind only their own version, and a Rule 2 share or
			// handover never vouches for a clean version.
			if !rule2 && (reason == "share" || reason == "handover") {
				if v > st.version || kc.Versions[v] == nil {
					continue
				}
			} else if v != st.version || (rule2 && !kc.Untrusted[v]) {
				continue
			}
			h := [32]byte(t[3])
			kc.Wraps[h] = append(kc.Wraps[h], WrapBinding{Wrapper: n.r.Sigs[0].Signer.ID,
				Version: v, TargetKind: string(t[1]), TargetID: string(t[2])})
		}
	}
	if rs := acceptedRoots(g, acc, eff); len(rs) > 1 {
		for _, h := range rs {
			roots[h] = true
		}
		return nil, true
	}
	kc.Heads = heads(g.order, acc, eff)
	if len(kc.Heads) == 1 {
		kc.Due = in.versionDue(kc, states[kc.Heads[0]].version, rule2Rec)
		kc.current = states[kc.Heads[0]].current
	}
	return kc, false
}

// judge checks one record and returns its state and whether Rule 2 keeps it.
func (in KeyChainIn) judge(g *graph, n *cnode, ps [][32]byte, states map[[32]byte]kState, chainID []byte, headField string) (kState, bool, error) {
	r := n.r
	reason := string(r.Field("reason"))
	if len(ps) > 1 && reason != "resolve" {
		return kState{}, false, fmt.Errorf("%w: only a resolve has several parents", ErrChain)
	}
	if (len(ps) == 0) != (reason == "create") {
		return kState{}, false, fmt.Errorf("%w: record #1, and only it, creates the chain", ErrChain)
	}
	// The head it names exists, and moves only forward from every parent's.
	nh := r.Field(headField)
	st := kState{holders: holdersOf(r), version: r.FieldInt("version"), key: r.Field("public key")}
	if len(nh) == 32 {
		st.named, st.hasHead = [32]byte(nh), true
		if !in.Authority.served(st.named) {
			return kState{}, false, fmt.Errorf("%w: named authority head never served", ErrGap)
		}
	} else if in.Scope == "group" || ((reason == "share" || reason == "handover") && in.Authority != nil && len(in.Authority.Accepted) > 0) {
		// Before its first grant a personal calendar's records name none: record #1, and a new key its
		// owner made meanwhile. The chains don't say which came first, so such a record stays valid once
		// there are grants. It gives nobody anything: authority takes it from the owner alone, covers
		// with nobody but the owner as holder, and none follows a record that names a head (ErrForward).
		return kState{}, false, fmt.Errorf("%w: a key-version record names its authority head", ErrChain)
	}
	for _, p := range ps {
		pst := states[p]
		if !pst.hasHead {
			continue
		}
		if !st.hasHead {
			return kState{}, false, ErrForward
		}
		for _, a := range in.Authority.acceptedAncestors(pst.named) {
			if !in.Authority.descends(a, st.named) {
				return kState{}, false, ErrForward
			}
		}
	}
	// Versions: a new one for create, rotate, reset and resolve; the newest existing one for
	// share and handover.
	top := uint64(0)
	for _, p := range ps {
		top = max(top, states[p].version)
	}
	switch reason {
	case "create":
		if st.version != 1 {
			return kState{}, false, fmt.Errorf("%w: a chain starts at version 1", ErrChain)
		}
	case "share", "handover":
		if st.version != top || !bytes.Equal(st.key, states[ps[0]].key) {
			return kState{}, false, fmt.Errorf("%w: a share names the newest existing version", ErrChain)
		}
	default:
		if st.version != top+1 {
			return kState{}, false, fmt.Errorf("%w: a new version is one above the highest", ErrChain)
		}
	}
	// The signer, at the named head.
	sst, err := in.signer(g, n, ps, st, states, chainID, reason)
	if err != nil {
		return kState{}, false, err
	}
	rule2 := sst != full
	if !rule2 && (reason == "rotate" || reason == "resolve" || reason == "reset") && !in.covers(st) {
		return kState{}, false, fmt.Errorf("%w: a rotation's holders differ from what its head covers", ErrChain)
	}
	return st, rule2, nil
}

func holdersOf(r Record) map[holder]bool {
	out := map[holder]bool{}
	el, _ := decList(r.Field("holder list"))
	for _, e := range el {
		t, err := unbind(e, 4)
		if err != nil {
			continue // DecodeRecord already refuses a malformed tuple; never index one
		}
		out[holder{string(t[0]), string(t[1])}] = true
	}
	return out
}

// signer judges n's signer at the head it names. full: authorised; narrow: Rule 2 (an ended
// route outside its kept part, or one only a void addition gave); an error: never authorised.
func (in KeyChainIn) signer(g *graph, n *cnode, ps [][32]byte, st kState, states map[[32]byte]kState, chainID []byte, reason string) (standing, error) {
	if len(n.r.Sigs) == 1 && n.r.Sigs[0].Signer.Kind == SignerIdentity {
		// A web enrollment's personal calendar: record #1 by the owner's identity key (EE18).
		ref := n.r.Sigs[0].Signer
		a := in.Dir[ref.ID]
		if reason != "create" || in.Scope != "calendar" || ref.ID != in.Owner || a == nil || a.Bundles == nil {
			return void, ErrSigner
		}
		k, ended := identityKeyOffChain(a.Bundles.Identities, ref.Version)
		if k == nil {
			return void, ErrSigner
		}
		if err := g.verify(n.r, func(SignerRef) (*hybridsig.PublicKey, error) { return k, nil }); err != nil {
			return void, err
		}
		if ended {
			return narrow, nil // a replaced identity key: Rule 2, so no client writes under it
		}
		return full, nil
	}
	acct, dst, err := g.deviceSigner(in.Dir, n, chainID, ps, false)
	if err != nil {
		return void, err
	}
	rst, err := in.authority(g, n, ps, st, states, chainID, reason, acct)
	if err != nil {
		return void, err
	}
	// Key-chain standings come from key-chain rules (an ended authority's record is kept under
	// Rule 2, never refused for an old parent), so void can't reach here; never accept one.
	if s := max(dst, rst); s != void {
		return s, nil
	}
	return void, ErrEnded
}

// authority judges acct's role at the named head.
func (in KeyChainIn) authority(g *graph, n *cnode, ps [][32]byte, st kState, states map[[32]byte]kState, chainID []byte, reason, acct string) (standing, error) {
	if reason == "handover" {
		// EE6: handover is allowed ONLY on a non-personal calendar when the parent key-chain
		// state has no current holder in auth, signed by a manager/editor member of the last
		// revoked group (within its roster-ending cutoffs).
		if in.Scope != "calendar" || in.Owner != "" || !st.hasHead || len(ps) != 1 {
			return void, ErrSigner
		}
		auth, _ := in.Authority.StateAt(st.named)
		for h := range states[ps[0]].current {
			if _, ok := auth[grantKey(h.kind, h.id)]; ok {
				return void, fmt.Errorf("%w: handover refused while chain head has a current holder", ErrSigner)
			}
		}
		former := in.Authority.states[st.named].last
		if len(auth) > 0 {
			former = in.Authority.states[st.named].handover
		}
		if former == "" {
			return void, ErrSigner
		}
		last := fields(former, 3)
		if roleRank[last[1]] >= roleRank["editor"] {
			if _, s, ok := (Grants{Calendar: in.ID, Owner: in.Owner, Rosters: in.Rosters}).groupSigner(g, n, chainID, ps, last[0], last[2], acct, false); ok && s != void {
				return s, nil
			}
		}
		return void, fmt.Errorf("%w: not an authorised former-group manager/editor for handover", ErrSigner)
	}
	if in.Scope == "calendar" && in.Owner != "" && acct == in.Owner {
		return full, nil
	}
	if !st.hasHead {
		return void, ErrSigner
	}
	auth, _ := in.Authority.StateAt(st.named)
	routeStanding := func(c *AuthChain, route string) standing {
		if cs, ended := c.endingsFor(route, st.named); ended {
			return g.standingUnder(cs, chainID, n, ps, false)
		}
		return full
	}
	if in.Scope == "group" {
		if v, ok := auth[acct]; ok {
			return routeStanding(in.Authority, memberRoute(in.ID, acct, v)), nil
		}
		if in.Authority.Void[acct] {
			return narrow, nil // a member only a void addition gave: Rule 2
		}
		return void, fmt.Errorf("%w: not a member at the named roster head", ErrSigner)
	}
	// A calendar: create by a holder the named grant covers; share and rotate by a manager or
	// editor.
	need := 2
	if reason == "create" {
		need = 1
	}
	best, found := void, false
	for k, v := range auth {
		role, rh := splitGrantVal(v)
		if roleRank[role] < need {
			continue
		}
		kind, id := splitGrantKey(k)
		gst := routeStanding(in.Authority, grantRoute(in.ID, k, v))
		switch {
		case kind == "account" && id == acct:
			best, found = min(best, gst), true
		case kind == "group":
			if _, s, ok := (Grants{Calendar: in.ID, Owner: in.Owner, Rosters: in.Rosters}).groupSigner(g, n, chainID, ps, id, rh, acct, false); ok {
				best, found = min(best, max(gst, s)), true
			}
		}
	}
	if found {
		return best, nil
	}
	if in.Authority.Void[grantKey("account", acct)] {
		return narrow, nil
	}
	return void, fmt.Errorf("%w: no manager or editor role at the named grant head", ErrSigner)
}

// covers reports whether st's holder set is exactly what its named head covers: the grant
// targets (and a personal owner) of a calendar, or a group's members.
func (in KeyChainIn) covers(st kState) bool {
	want := map[holder]bool{}
	if st.hasHead {
		auth, _ := in.Authority.StateAt(st.named)
		for k := range auth {
			if in.Scope == "group" {
				want[holder{"account", k}] = true
			} else {
				kind, id := splitGrantKey(k)
				want[holder{kind, id}] = true
			}
		}
	}
	if in.Scope == "calendar" && in.Owner != "" {
		want[holder{"account", in.Owner}] = true
	}
	return maps.Equal(want, st.holders)
}

// versionDue computes the chain-level EE9(2) rotation due triggers for headVer: untrusted
// version, Rule 2 record, handover record, any non-pending holder no longer covered by the
// authority's current head, anyone the authority removed since the version was made (removedSince), or
// any signer of a record carrying headVer no longer authorised at the latest grants and rosters. Adding
// a new member to the authority does NOT make a clean version due (allowing a share instead of a
// rotation).
func (in KeyChainIn) versionDue(kc *KeyChain, headVer uint64, rule2Rec map[[32]byte]bool) bool {
	if kc.Untrusted[headVer] {
		return true
	}
	var auth map[string]string
	unsharedPersonal := in.Scope == "calendar" && in.Owner != ""
	if in.Authority == nil {
		if !unsharedPersonal {
			return true
		}
	} else {
		st, ok := in.Authority.State()
		if !ok {
			if !unsharedPersonal || len(in.Authority.Heads) > 1 {
				return true
			}
		} else {
			auth = st
		}
	}
	want := map[holder]bool{}
	for k := range auth {
		if in.Scope == "group" {
			want[holder{"account", k}] = true
		} else {
			kind, id := splitGrantKey(k)
			want[holder{kind, id}] = true
		}
	}
	if unsharedPersonal {
		want[holder{"account", in.Owner}] = true
	}
	for h, r := range kc.Accepted {
		if r.FieldInt("version") != headVer {
			continue
		}
		reason := string(r.Field("reason"))
		if reason != "share" && reason != "handover" && in.removedSince(r) {
			return true
		}
		if rule2Rec[h] || reason == "handover" {
			return true
		}
		for _, he := range holderEntries(r) {
			if he.pending {
				continue
			}
			if !want[holder{he.kind, he.id}] {
				return true
			}
			if in.Scope == "calendar" && he.kind == "group" {
				v, ok := auth[grantKey("group", he.id)]
				if !ok {
					return true
				}
				_, rh := splitGrantVal(v)
				if len(rh) != 32 || GroupGrantPendingForCalendar(in.Owner, [32]byte([]byte(rh)), in.Rosters[he.id]) {
					return true
				}
			}
		}
		if !in.signerAuthorizedAtHead(r, auth) {
			return true
		}
	}
	return false
}

// removedSince reports whether a grant or roster record that isn't at or before the head made names
// took somebody out, or gave a group's member another bundle, made being the record that made a key version.
// They may hold that version although no record served here says so: a share can be missing from what was
// served. Letting them in again changes nothing about that, since they may have replaced the account key it
// was sealed to meanwhile, as a member with another bundle may have.
func (in KeyChainIn) removedSince(made Record) bool {
	c := in.Authority
	if c == nil {
		return false
	}
	named := made.Field("grant head hash")
	if in.Scope == "group" {
		named = made.Field("roster head hash")
	}
	for h := range c.Accepted {
		if len(named) == 32 && c.descends(h, [32]byte(named)) {
			continue
		}
		for _, parent := range c.g.nodes[h].parents {
			for _, p := range c.acceptedAncestors(parent) {
				for k, old := range c.states[p].m {
					now, ok := c.states[h].m[k]
					if !ok || in.Scope == "group" && fields(now, 2)[0] != fields(old, 2)[0] {
						return true
					}
				}
			}
		}
	}
	return false
}

// signerAuthorizedAtHead checks whether r's signer is still authorised to make r under the
// latest verified authority state and latest group rosters (EE9(2)).
func (in KeyChainIn) signerAuthorizedAtHead(r Record, auth map[string]string) bool {
	if len(r.Sigs) != 1 {
		return false
	}
	ref := r.Sigs[0].Signer
	acct := ref.ID
	if in.Scope == "calendar" && in.Owner != "" && acct == in.Owner {
		return true
	}
	if in.Scope == "group" {
		_, ok := auth[acct]
		return ok
	}
	reason := string(r.Field("reason"))
	need := 2
	if reason == "create" {
		need = 1
	}
	for k, v := range auth {
		role, rh := splitGrantVal(v)
		if roleRank[role] < need {
			continue
		}
		kind, id := splitGrantKey(k)
		if kind == "account" && id == acct {
			return true
		}
		if kind == "group" && len(rh) == 32 {
			rc := in.Rosters[id]
			if GroupGrantPendingForCalendar(in.Owner, [32]byte([]byte(rh)), rc) {
				continue
			}
			if rst, ok := rc.State(); ok {
				if _, isMem := rst[acct]; isMem {
					return true
				}
			}
		}
	}
	return false
}

// PartUntrusted reports a v2 part no holder vouches for, whatever its provenance label or its
// base's trust map says (EE4(4)): one under a worker or inbox key; one under a calendar key
// version the chain doesn't reach or Rule 2 keeps (Untrusted); and one under a version a rotate
// superseded that arrived after the client saw that rotate, by the change feed's sequence.
// arrived is the part's feed sequence; rotateSeen is the feed sequence at which the client first
// saw a record rotating past p's version, 0 if it hasn't.
func (kc *KeyChain) PartUntrusted(p PartV2, arrived, rotateSeen uint64) bool {
	if kc == nil || p.Untrusted() || kc.Untrusted[p.KeyVersion] {
		return true
	}
	if _, ok := kc.Versions[p.KeyVersion]; !ok {
		return true
	}
	return rotateSeen != 0 && arrived > rotateSeen
}

// OnlyEver reports whether account is the one holder every record of the calendar's verified chain
// lists: nobody else was ever given one of its keys.
func (kc *KeyChain) OnlyEver(account string) bool {
	if kc == nil || kc.Scope != "calendar" || len(kc.Accepted) == 0 {
		return false
	}
	for _, r := range kc.Accepted {
		hs := holdersOf(r)
		if len(hs) != 1 || !hs[holder{"account", account}] {
			return false
		}
	}
	return true
}

// FoldFacts are what EE8's fold rule reads from a calendar's verified chain: owned when its record
// #1 is account's own `create`, signed by account as the calendar's personal owner (the chain was
// verified with account as Owner, so record #1 stood as the owner's, not as a group grant
// holder's); sole when the single head lists account, and only account, as a holder.
func (kc *KeyChain) FoldFacts(account string) (owned, sole bool) {
	if kc == nil || kc.Scope != "calendar" {
		return false, false
	}
	for _, r := range kc.Accepted {
		if string(r.Field("reason")) == "create" && len(r.PreviousHashes()) == 0 {
			owned = kc.Owner == account && len(r.Sigs) == 1 && r.Sigs[0].Signer.ID == account
		}
	}
	if len(kc.Heads) == 1 {
		hs := holdersOf(kc.Accepted[kc.Heads[0]])
		sole = len(hs) == 1 && hs[holder{"account", account}]
	}
	return owned, sole
}
