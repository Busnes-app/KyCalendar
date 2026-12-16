package contentkey

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// Bundles and device chains (E2EE spec EE19, with the Chain core). Both checks are pure: they
// take the records the server served and return what a client accepts, refuses and computes.

// ---- bundle chains ----

// IdentityEpoch is one identity key version an account's bundle chain accepted.
type IdentityEpoch struct {
	Version string
	Key     *hybridsig.PublicKey
	// Start is the device chain head the identity change that introduced this version names in
	// its cutoffs (nil for the first identity, or when the device chain was empty): records the
	// new identity key signs at a reset follow it.
	Start *[32]byte
	// Ended is true once an accepted identity change replaced this version. Its kept part in the
	// device chain is what lies at or before every head the ending cutoffs name there (EndHeads);
	// with no such head it keeps nothing (Chain core item 4).
	Ended    bool
	EndHeads [][32]byte
	// SlotStart and SlotEndHeads are Start and EndHeads on the account's slot chain;
	// PinsEndHeads are EndHeads on the account's pins chain.
	SlotStart    *[32]byte
	SlotEndHeads [][32]byte
	PinsEndHeads [][32]byte
	// Conflict is true when two accepted bundles name this version with different keys (a
	// server can serve sibling resets). Such a version signs nothing in the device chain, and
	// the bundle chain reports a key change.
	Conflict bool
}

// BundleChain is a verified bundle chain.
type BundleChain struct {
	Accepted   map[[32]byte]Record
	Refused    map[[32]byte]error
	Heads      [][32]byte // more than one is a fork (a key change unless SameIdentity)
	Identities []IdentityEpoch
	// KeyChange is true when contacts must confirm: an identity change without the previous
	// key's signature (a reset, EE18), or a fork whose heads carry different identity keys.
	KeyChange bool
}

type bundleState struct {
	idVer          uint64
	idKey          []byte
	acctVer, inVer uint64
	acctKey, inKey []byte
}

func stateOf(r Record) bundleState {
	return bundleState{
		idVer: r.FieldInt("identity key version"), idKey: r.Field("identity public key"),
		acctVer: r.FieldInt("account key version"), acctKey: r.Field("account public key"),
		inVer: r.FieldInt("inbox key version"), inKey: r.Field("inbox public key"),
	}
}

// VerifyBundles checks an account's served bundles (EE19, EE20): each is signed by the identity
// key it names; a successor keeps that identity or changes it with cutoffs, signed second by the
// previous identity key unless it is a reset; key versions never go back, and a version keeps
// its key. A bundle by an identity key after an accepted change ended it is refused.
func VerifyBundles(org, account string, recs []Record) *BundleChain {
	g, refused := newGraph(recs, TypeBundle, func(r Record) bool {
		return r.Scope == org && string(r.Field("account ID")) == account
	})
	bc := &BundleChain{Accepted: map[[32]byte]Record{}, Refused: refused}
	forced := map[[32]byte]bool{}
	var acc map[[32]byte]bool
	var eff map[[32]byte][][32]byte
	for round := 0; ; round++ {
		if round == maxChainRounds {
			return &BundleChain{Accepted: map[[32]byte]Record{}, Refused: tooLong(g, refused)}
		}
		acc, eff = map[[32]byte]bool{}, map[[32]byte][][32]byte{}
		gap := map[[32]byte]bool{}
		for _, n := range g.order {
			delete(refused, n.h)
			ps, ok := g.effParents(n, acc, eff, gap)
			eff[n.h] = ps
			if !ok {
				gap[n.h] = true
			}
			switch {
			case forced[n.h]:
				refused[n.h] = ErrEnded
			case !ok:
				refused[n.h] = ErrGap
			default:
				if err := checkBundle(n.r, g, ps); err != nil {
					refused[n.h] = err
				} else {
					acc[n.h] = true
				}
			}
		}
		more := g.endingRefusals(acc, bundleSigners, func(n *cnode) []string { return bundleEnds(n, g, eff[n.h]) })
		grew := false
		for h := range more {
			if !forced[h] {
				forced[h], grew = true, true
			}
		}
		if !grew {
			break
		}
	}
	for h := range acc {
		bc.Accepted[h] = g.nodes[h].r
	}
	bc.Heads = heads(g.order, acc, eff)
	bc.Identities, bc.KeyChange = identityEpochs(g, acc, eff, account)
	if len(bc.Heads) > 1 {
		first := stateOf(g.nodes[bc.Heads[0]].r)
		for _, h := range bc.Heads[1:] {
			s := stateOf(g.nodes[h].r)
			if s.idVer != first.idVer || !bytes.Equal(s.idKey, first.idKey) {
				bc.KeyChange = true
			}
		}
	}
	return bc
}

// tooLong refuses every record of a chain whose rounds don't settle within maxChainRounds.
func tooLong(g *graph, refused map[[32]byte]error) map[[32]byte]error {
	for _, n := range g.order {
		refused[n.h] = ErrTooLong
	}
	return refused
}

func bundleSigners(n *cnode) []string {
	var out []string
	for _, s := range n.r.Sigs {
		out = append(out, "identity:"+s.Signer.Version)
	}
	return out
}

// bundleEnds names the identity versions an identity change ends: every parent's that differs.
func bundleEnds(n *cnode, g *graph, ps [][32]byte) []string {
	s := stateOf(n.r)
	var out []string
	for _, p := range ps {
		if q := stateOf(g.nodes[p].r); q.idVer != s.idVer {
			out = append(out, fmt.Sprintf("identity:%d", q.idVer))
		}
	}
	return out
}

func checkBundle(r Record, g *graph, ps [][32]byte) error {
	s := stateOf(r)
	idKey, err := hybridsig.ParsePublicKey(s.idKey)
	if err != nil || len(r.Sigs) == 0 || r.Sigs[0].Signer.Version != string(r.Field("identity key version")) {
		return ErrSigner
	}
	changed := false
	var prevIDs []bundleState
	for _, p := range ps {
		q := stateOf(g.nodes[p].r)
		switch {
		case q.idVer == s.idVer && !bytes.Equal(q.idKey, s.idKey),
			q.idVer > s.idVer,
			q.acctVer > s.acctVer, q.acctVer == s.acctVer && !bytes.Equal(q.acctKey, s.acctKey),
			q.inVer > s.inVer, q.inVer == s.inVer && !bytes.Equal(q.inKey, s.inKey):
			return fmt.Errorf("%w: a bundle never goes back or changes a version's key", ErrChain)
		case q.idVer < s.idVer:
			changed = true
		}
		prevIDs = append(prevIDs, q)
	}
	hasCutoffs := !bytes.Equal(r.Field("cutoffs"), emptyList)
	if changed != hasCutoffs || (len(ps) == 0 && len(r.Sigs) > 1) {
		return fmt.Errorf("%w: an identity change, and only it, names cutoffs", ErrChain)
	}
	keys := func(ref SignerRef) (*hybridsig.PublicKey, error) {
		if ref == r.Sigs[0].Signer {
			return idKey, nil
		}
		for _, q := range prevIDs {
			if ref.Version == fmt.Sprint(q.idVer) && q.idVer != s.idVer {
				return hybridsig.ParsePublicKey(q.idKey)
			}
		}
		return nil, ErrSigner
	}
	return g.verify(r, keys)
}

func identityEpochs(g *graph, acc map[[32]byte]bool, eff map[[32]byte][][32]byte, account string) ([]IdentityEpoch, bool) {
	byVer := map[uint64]*IdentityEpoch{}
	rawKey := map[uint64][]byte{}
	keyChange := false
	devChain, slotChain, pinsChain := ChainID("device", account), ChainID("slot", account), ChainID("pins", account)
	namedHeads := func(r Record, chain []byte) [][32]byte {
		cs, _ := DecodeCutoffs(r.Field("cutoffs"))
		var hs [][32]byte
		for _, c := range cs {
			if bytes.Equal(c.ChainID, chain) {
				hs = append(hs, c.Head)
			}
		}
		return hs
	}
	deviceHeads := func(r Record) [][32]byte { return namedHeads(r, devChain) }
	for _, n := range g.order {
		if !acc[n.h] {
			continue
		}
		s := stateOf(n.r)
		e, ok := byVer[s.idVer]
		if ok && !bytes.Equal(rawKey[s.idVer], s.idKey) {
			e.Conflict, keyChange = true, true
		}
		if !ok {
			k, _ := hybridsig.ParsePublicKey(s.idKey)
			e = &IdentityEpoch{Version: fmt.Sprint(s.idVer), Key: k}
			byVer[s.idVer], rawKey[s.idVer] = e, s.idKey
			if dh := deviceHeads(n.r); len(dh) > 0 {
				e.Start = &dh[0]
			}
			if sh := namedHeads(n.r, slotChain); len(sh) > 0 {
				e.SlotStart = &sh[0]
			}
		}
		for _, p := range eff[n.h] {
			q := stateOf(g.nodes[p].r)
			if q.idVer == s.idVer {
				continue
			}
			old := byVer[q.idVer]
			old.Ended = true
			old.EndHeads = append(old.EndHeads, deviceHeads(n.r)...)
			old.SlotEndHeads = append(old.SlotEndHeads, namedHeads(n.r, slotChain)...)
			old.PinsEndHeads = append(old.PinsEndHeads, namedHeads(n.r, pinsChain)...)
			if len(n.r.Sigs) < 2 {
				keyChange = true // a reset: contacts confirm it (EE18)
			}
		}
	}
	vers := slices.Sorted(maps.Keys(byVer))
	out := make([]IdentityEpoch, 0, len(vers))
	for _, v := range vers {
		out = append(out, *byVer[v])
	}
	return out, keyChange
}

// Head returns the chain's single head bundle, or false while it is forked or empty.
func (bc *BundleChain) Head() (Record, bool) {
	if len(bc.Heads) != 1 {
		return Record{}, false
	}
	return bc.Accepted[bc.Heads[0]], true
}

// ErrSealTarget refuses a wrap or seal to keys outside the target's current signed bundle.
var ErrSealTarget = errors.New("contentkey: target keys are not the pinned identity's current bundle")

// SealTarget returns the bundle a client wraps or seals to for an account whose identity it
// pinned (EE19): the latest bundle, under exactly that identity key version and key. A fork, or
// a head under another identity, has no seal target until the user confirms the key change.
func (bc *BundleChain) SealTarget(pinnedVersion string, pinnedKey []byte) (Record, error) {
	r, ok := bc.Head()
	if !ok || string(r.Field("identity key version")) != pinnedVersion || !bytes.Equal(r.Field("identity public key"), pinnedKey) {
		return Record{}, ErrSealTarget
	}
	return r, nil
}

// CheckWrapTarget refuses a wrap whose account target isn't the pinned identity's current
// bundle and account key version (the bundle-successor rule, EE19).
func (bc *BundleChain) CheckWrapTarget(wrap Record, pinnedVersion string, pinnedKey []byte) error {
	b, err := bc.SealTarget(pinnedVersion, pinnedKey)
	if err != nil {
		return err
	}
	h := b.Hash()
	if wrap.Type != TypeWrap || string(wrap.Field("target kind")) != "account" ||
		!bytes.Equal(wrap.Field("target bundle hash"), h[:]) ||
		!bytes.Equal(wrap.Field("target key version"), b.Field("account key version")) {
		return ErrSealTarget
	}
	return nil
}

// ---- device chains ----

// Device is one entry of a device chain's state.
type Device struct {
	ID, Kind       string
	XWing, Signing []byte
}

func (d Device) tuple() []byte { return bindB([]byte(d.ID), d.XWing, d.Signing, []byte(d.Kind)) }

// DeviceChain is a verified device chain.
type DeviceChain struct {
	Account  string
	Accepted map[[32]byte]Record
	Refused  map[[32]byte]error
	Heads    [][32]byte // more than one is a fork: nothing that relies on the chain proceeds
	// Devices is the state at the single head; nil while forked.
	Devices map[string]Device
	// Known holds every device any accepted record added, and Revoked those an accepted record
	// revoked, so a record a device signed before its revocation still verifies (EE9(1)).
	Known   map[string]Device
	Revoked map[string]bool
	// Endings holds, per ended device, the cutoff list of each accepted record that ended it
	// (its revoke, or a re-anchor that dropped it), kept apart: its kept part in every other
	// chain is what the narrowest list leaves (Chain core item 4).
	Endings Endings
}

type devState map[string]Device

// VerifyDeviceChain checks an account's served device chain against its verified identity
// epochs (EE19, EE18, Chain core). A record is signed by a device its parent's state lists, or
// by the identity key at the chain's start, at a reset, or for a re-anchor; an ended identity
// key signs only in its kept part. A revoked device's records after the revoke are refused, and
// mutually revoking branches stay a fork until the identity key's re-anchor.
func VerifyDeviceChain(org, account string, ids []IdentityEpoch, recs []Record) *DeviceChain {
	g, refused := newGraph(recs, TypeDevice, func(r Record) bool {
		return r.Scope == org && string(r.Field("account ID")) == account
	})
	forced := map[[32]byte]bool{}
	var acc map[[32]byte]bool
	var eff map[[32]byte][][32]byte
	var states map[[32]byte]devState
	for round := 0; ; round++ {
		if round == maxChainRounds {
			return &DeviceChain{Account: account, Accepted: map[[32]byte]Record{}, Refused: tooLong(g, refused),
				Known: map[string]Device{}, Revoked: map[string]bool{}}
		}
		acc, eff, states = map[[32]byte]bool{}, map[[32]byte][][32]byte{}, map[[32]byte]devState{}
		g.dom = newDoms(g, acc, eff)
		gap := map[[32]byte]bool{}
		for _, n := range g.order {
			delete(refused, n.h)
			ps, ok := g.effParents(n, acc, eff, gap)
			eff[n.h] = ps
			if !ok {
				gap[n.h] = true
			}
			switch {
			case forced[n.h]:
				refused[n.h] = ErrEnded
			case !ok:
				refused[n.h] = ErrGap
			default:
				st, err := checkDevice(n, g, ids, acc, eff, states)
				if err != nil {
					refused[n.h] = err
				} else {
					acc[n.h], states[n.h] = true, st
				}
			}
		}
		more := g.endingRefusals(acc, deviceSigners, deviceEnds)
		grew := false
		for h := range more {
			if !forced[h] {
				forced[h], grew = true, true
			}
		}
		if !grew {
			break
		}
	}
	dc := &DeviceChain{Account: account, Accepted: map[[32]byte]Record{}, Refused: refused, Known: map[string]Device{},
		Revoked: map[string]bool{}, Endings: Endings{}}
	for _, n := range g.order {
		if !acc[n.h] {
			continue
		}
		dc.Accepted[n.h] = n.r
		cs, _ := DecodeCutoffs(n.r.Field("cutoffs"))
		switch string(n.r.Field("action")) {
		case "add":
			d := deviceOf(n.r)
			dc.Known[d.ID] = d
		case "revoke":
			id := string(n.r.Field("device ID"))
			dc.Revoked[id] = true
			dc.Endings.add(id, cs)
		case "re-anchor":
			// A dropped device held at the dominator ends at the re-anchor's cutoffs; one only a
			// fork branch added has no kept part anywhere (Chain core item 3).
			var atD devState
			if d, ok := g.dominator(eff[n.h]); ok {
				atD = states[d]
			}
			for _, p := range eff[n.h] {
				for id := range states[p] {
					if _, kept := states[n.h][id]; kept {
						continue
					}
					if _, held := atD[id]; held {
						dc.Endings.add(id, cs)
					} else {
						dc.Endings.add(id, nil)
					}
				}
			}
		}
	}
	dc.Heads = heads(g.order, acc, eff)
	if len(dc.Heads) == 1 {
		dc.Devices = states[dc.Heads[0]]
	}
	return dc
}

func deviceOf(r Record) Device {
	return Device{ID: string(r.Field("device ID")), Kind: string(r.Field("client kind")),
		XWing: r.Field("X-Wing public key"), Signing: r.Field("signing public key")}
}

func deviceSigners(n *cnode) []string {
	s := n.r.Sigs[0].Signer
	return []string{s.Kind + ":" + s.Version}
}

func deviceEnds(n *cnode) []string {
	if string(n.r.Field("action")) == "revoke" {
		return []string{"device:" + string(n.r.Field("device ID"))}
	}
	return nil
}

func checkDevice(n *cnode, g *graph, ids []IdentityEpoch, acc map[[32]byte]bool, eff map[[32]byte][][32]byte, states map[[32]byte]devState) (devState, error) {
	ps := eff[n.h]
	action := string(n.r.Field("action"))
	if len(ps) > 1 && action != "re-anchor" {
		return nil, fmt.Errorf("%w: only a re-anchor has several parents", ErrChain)
	}
	parent := devState{}
	if len(ps) == 1 {
		parent = states[ps[0]]
	}
	ref := n.r.Sigs[0].Signer
	var key *hybridsig.PublicKey
	switch ref.Kind {
	case SignerDevice:
		d, ok := parent[ref.Version]
		if action == "re-anchor" {
			d, ok = Device{}, false // judged against the dominator's state below
		}
		if ok && d.Kind != ClientWebKeyring {
			key, _ = hybridsig.ParsePublicKey(d.Signing)
		}
	case SignerIdentity:
		key = identityKeyFor(n, g, ids, ps, parent, action)
	}
	next := maps.Clone(parent)
	switch action {
	case "add":
		d := deviceOf(n.r)
		for _, x := range g.order[:n.i] {
			if g.anc[n.i].has(x.i) && acc[x.h] && string(x.r.Field("action")) == "add" && string(x.r.Field("device ID")) == d.ID {
				return nil, fmt.Errorf("%w: device ID already in the chain", ErrChain)
			}
		}
		next[d.ID] = d
	case "revoke":
		id := string(n.r.Field("device ID"))
		if _, ok := parent[id]; !ok {
			return nil, fmt.Errorf("%w: revoke of a device not in the chain", ErrChain)
		}
		delete(next, id)
	case "re-anchor":
		want, err := deviceReanchorState(n, g, acc, eff, states)
		if err != nil {
			return nil, err
		}
		if ref.Kind == SignerDevice {
			if d, ok := want[ref.Version]; ok && d.Kind != ClientWebKeyring {
				key, _ = hybridsig.ParsePublicKey(d.Signing)
			}
		}
		next = want
	}
	if key == nil {
		return nil, ErrSigner
	}
	if err := g.verify(n.r, func(SignerRef) (*hybridsig.PublicKey, error) { return key, nil }); err != nil {
		return nil, err
	}
	return next, nil
}

// identityKeyOffChain is identity version v's key for a record with no place on the device chain
// (a key chain's record #1 or a self-wrap at a web enrollment), and whether an accepted identity
// change ended v. A version two bundles name with different keys signs nothing, as on the device
// chain: which key it means is the server's choice. An ended version has no kept part to place
// such a record in, so its signature counts only under Rule 2.
func identityKeyOffChain(ids []IdentityEpoch, v string) (key *hybridsig.PublicKey, ended bool) {
	for _, e := range ids {
		if e.Version != v {
			continue
		}
		if e.Conflict {
			return nil, false
		}
		key, ended = e.Key, e.Ended
	}
	return key, ended
}

// identityKeyFor returns the identity key that may sign n, or nil. The identity key signs
// record #1 (or the first record on an empty state), the records of a reset that follow the
// head its introducing bundle names, and a re-anchor; an ended version signs only in its kept
// part.
func identityKeyFor(n *cnode, g *graph, ids []IdentityEpoch, ps [][32]byte, parent devState, action string) *hybridsig.PublicKey {
	ref := n.r.Sigs[0].Signer
	for _, e := range ids {
		if e.Version != ref.Version {
			continue
		}
		if e.Conflict {
			return nil // which key the version means is the server's choice: neither signs
		}
		if e.Ended {
			if len(e.EndHeads) == 0 {
				return nil
			}
			for _, h := range e.EndHeads {
				if !g.isAnc(n.h, h) {
					return nil
				}
			}
		}
		atReset := false
		if len(ps) == 1 {
			p := g.nodes[ps[0]]
			atReset = (e.Start != nil && *e.Start == ps[0]) ||
				(p.r.Sigs[0].Signer.Kind == SignerIdentity && p.r.Sigs[0].Signer.Version == e.Version && e.Start != nil)
		}
		if action == "re-anchor" {
			if e.Ended {
				return nil // only the latest accepted bundle's identity key re-anchors
			}
			return e.Key
		}
		if len(parent) == 0 || atReset {
			return e.Key
		}
		return nil
	}
	return nil
}

// deviceReanchorState recomputes a device re-anchor's state (Chain core item 3): the state at
// the nearest common dominator D of its parents, minus every removal an accepted record in the
// fork subgraph made, with no addition from it. The record must state exactly that, sign as a
// device D lists that no subgraph removal ends (or the identity key), and carry cutoffs when it
// drops a device a branch added rather than revoked.
func deviceReanchorState(n *cnode, g *graph, acc map[[32]byte]bool, eff map[[32]byte][][32]byte, states map[[32]byte]devState) (devState, error) {
	ps := eff[n.h]
	d, ok := g.dominator(ps)
	base := devState{}
	if ok {
		base = states[d]
	}
	want := maps.Clone(base)
	branchAdded := false
	for _, x := range g.order {
		if !acc[x.h] || (ok && g.isAnc(x.h, d)) {
			continue
		}
		inSub := false
		for _, p := range ps {
			inSub = inSub || g.isAnc(x.h, p)
		}
		if !inSub {
			continue
		}
		switch string(x.r.Field("action")) {
		case "revoke":
			delete(want, string(x.r.Field("device ID")))
		case "add":
			branchAdded = true
		case "re-anchor":
			for id := range base {
				if _, kept := states[x.h][id]; !kept {
					delete(want, id)
				}
			}
		}
	}
	var stated [][]byte
	for _, d := range want {
		stated = append(stated, d.tuple())
	}
	if !bytes.Equal(n.r.Field("state"), mustList(stated...)) {
		return nil, ErrReanchor
	}
	hasCutoffs := !bytes.Equal(n.r.Field("cutoffs"), emptyList)
	if branchAdded != hasCutoffs {
		return nil, fmt.Errorf("%w: cutoffs name exactly the dropped branch devices", ErrReanchor)
	}
	ref := n.r.Sigs[0].Signer
	if ref.Kind == SignerDevice {
		if _, ok := want[ref.Version]; !ok {
			return nil, ErrSigner
		}
	}
	return want, nil
}

// DeviceKey returns the signing key of a device the chain ever added, for a record whose
// verification the caller judges by position or receipt (EE9(1)): a revoked device's key
// still verifies what it signed before its revocation.
func (dc *DeviceChain) DeviceKey(id string) (*hybridsig.PublicKey, bool) {
	d, ok := dc.Known[id]
	if !ok {
		return nil, false
	}
	k, err := hybridsig.ParsePublicKey(d.Signing)
	return k, err == nil
}

// RecordSigningKey applies the signed client kind to the record being verified.
func (dc *DeviceChain) RecordSigningKey(id string, r Record) (*hybridsig.PublicKey, bool) {
	if dc.Known[id].Kind == ClientWebKeyring {
		switch r.Type {
		case TypeBundle, TypeDevice, TypeSlot, TypePreviousKey:
			return nil, false
		case TypeOrgRoot:
			if string(r.Field("action")) != "genesis" {
				return nil, false
			}
		case TypeEnvelope:
			if len(r.Field("completes")) > 0 {
				return nil, false
			}
		}
	}
	return dc.DeviceKey(id)
}

// VerifyLive checks a live record (an envelope, reply or wrap) signed by one of the account's
// devices. Nothing relies on a forked chain. The signer must be listed at the head, or be a
// device the chain once listed and then ended (revoked, or dropped by a re-anchor) whose record
// the client received before it learned of that ending (EE9(1)).
func (dc *DeviceChain) VerifyLive(r Record, receivedAfterEnding bool) error {
	if len(dc.Heads) != 1 || len(r.Sigs) != 1 || r.Sigs[0].Signer.Kind != SignerDevice || r.Sigs[0].Signer.ID != dc.Account {
		return ErrSigner
	}
	id := r.Sigs[0].Signer.Version
	key, ok := dc.RecordSigningKey(id, r)
	if _, live := dc.Devices[id]; !ok || (!live && receivedAfterEnding) {
		return ErrSigner
	}
	return r.Verify(func(SignerRef) (*hybridsig.PublicKey, error) { return key, nil })
}

// DroppedDevices lists, sorted, the devices live on before that are not active on after: a
// revoke, a re-anchor that leaves a device out, or a reset. While before is forked, every device
// an accepted record added and none revoked counts as live. A forked or empty after settles no
// device's fate and lists nothing. before and after may be nil.
func DroppedDevices(before, after *DeviceChain) []string {
	if before == nil || after == nil || len(after.Heads) != 1 {
		return nil
	}
	live := map[string]bool{}
	if len(before.Heads) == 1 {
		for id := range before.Devices {
			live[id] = true
		}
	} else {
		for id := range before.Known {
			if !before.Revoked[id] {
				live[id] = true
			}
		}
	}
	var out []string
	for id := range live {
		if _, kept := after.Devices[id]; !kept {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}
