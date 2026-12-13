package contentkey

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// Slot descriptor chains (E2EE spec EE2, EE19, Signed records `slot`, Chain core). A client
// wraps a new account key version only to a slot whose descriptor a device of the account (or
// its identity key at enrollment or a reset) signed, at the slot chain head the account's
// current bundle names.

// Slot is one signed slot descriptor.
type Slot struct {
	ID, Kind  string
	PublicKey []byte
}

func (s Slot) tuple() []byte { return bindB([]byte(s.ID), []byte(s.Kind), s.PublicKey) }

type slotState map[string]Slot

// SlotChain is a verified slot descriptor chain.
type SlotChain struct {
	Accepted map[[32]byte]Record
	Refused  map[[32]byte]error
	Heads    [][32]byte      // more than one is a fork: no account key version is wrapped
	Slots    map[string]Slot // the state at the single head; nil while forked
}

// VerifySlotChain checks an account's served slot chain against its verified identity epochs
// and device chain. A record is signed by a device the device chain added and no ending of it
// reaches there, or by the identity key: its run of records from the chain's start or from the
// head a reset's bundle names, and a re-anchor. A slot record never ends a signer, so the chain
// has no ending graph of its own; a revoked device's records after its cutoffs are refused.
func VerifySlotChain(org, account string, ids []IdentityEpoch, devices *DeviceChain, recs []Record) *SlotChain {
	g, refused := newGraph(recs, TypeSlot, func(r Record) bool {
		return r.Scope == org && string(r.Field("account ID")) == account
	})
	chainID := ChainID("slot", account)
	roots := map[[32]byte]bool{}
	var acc map[[32]byte]bool
	var eff map[[32]byte][][32]byte
	var states map[[32]byte]slotState
	// A second pass runs only when the first accepted more than one record #1: then none is.
	for pass := 0; pass < 2; pass++ {
		acc, eff, states = map[[32]byte]bool{}, map[[32]byte][][32]byte{}, map[[32]byte]slotState{}
		gap := map[[32]byte]bool{}
		g.dom = newDoms(g, acc, eff)
		for _, n := range g.order {
			delete(refused, n.h)
			ps, ok := g.effParents(n, acc, eff, gap)
			eff[n.h] = ps
			if ok && len(ps) == 0 && len(n.parents) > 0 {
				ok = false // every parent refused: a gap, never a second record #1
			}
			switch {
			case roots[n.h]:
				gap[n.h], refused[n.h] = true, ErrRoots
				continue
			case !ok:
				gap[n.h], refused[n.h] = true, ErrGap
				continue
			}
			st, err := checkSlot(n, g, chainID, ids, devices, ps, acc, eff, states)
			if err != nil {
				refused[n.h] = err
				continue
			}
			acc[n.h], states[n.h] = true, st
		}
		rs := acceptedRoots(g, acc, eff)
		if len(rs) < 2 {
			break
		}
		for _, h := range rs {
			roots[h] = true
		}
	}
	sc := &SlotChain{Accepted: map[[32]byte]Record{}, Refused: refused, Heads: heads(g.order, acc, eff)}
	for h := range acc {
		sc.Accepted[h] = g.nodes[h].r
	}
	if len(sc.Heads) == 1 {
		sc.Slots = states[sc.Heads[0]]
	}
	return sc
}

func checkSlot(n *cnode, g *graph, chainID []byte, ids []IdentityEpoch, devices *DeviceChain, ps [][32]byte,
	acc map[[32]byte]bool, eff map[[32]byte][][32]byte, states map[[32]byte]slotState) (slotState, error) {
	action := string(n.r.Field("action"))
	if len(ps) > 1 && action != "re-anchor" {
		return nil, fmt.Errorf("%w: only a re-anchor has several parents", ErrChain)
	}
	parent := slotState{}
	if len(ps) == 1 {
		parent = states[ps[0]]
	}
	ref := n.r.Sigs[0].Signer
	var key *hybridsig.PublicKey
	switch ref.Kind {
	case SignerDevice:
		if devices == nil {
			return nil, ErrSigner
		}
		k, ok := devices.RecordSigningKey(ref.Version, n.r)
		if !ok {
			return nil, ErrSigner
		}
		// slot is one of item 4's chains where an ended device's record outside its kept part
		// is refused, not narrowed.
		if ends, ended := devices.Endings[ref.Version]; ended && g.standingUnder(ends, chainID, n, ps, true) != full {
			return nil, ErrEnded
		}
		key = k
	case SignerIdentity:
		key = slotIdentityKey(n, g, ids, ps, action)
	}
	if key == nil {
		return nil, ErrSigner
	}
	if err := g.verify(n.r, func(SignerRef) (*hybridsig.PublicKey, error) { return key, nil }); err != nil {
		return nil, err
	}
	next := maps.Clone(parent)
	switch action {
	case "add":
		s := Slot{ID: string(n.r.Field("slot ID")), Kind: string(n.r.Field("kind")), PublicKey: n.r.Field("slot public key")}
		next[s.ID] = s // an add for a listed slot ID replaces its descriptor
	case "remove":
		id := string(n.r.Field("slot ID"))
		if _, ok := parent[id]; !ok {
			return nil, fmt.Errorf("%w: remove of a slot not in the chain", ErrChain)
		}
		delete(next, id)
	case "re-anchor":
		want := slotReanchorState(n, g, acc, eff, states)
		var stated [][]byte
		for _, s := range want {
			stated = append(stated, s.tuple())
		}
		if !bytes.Equal(n.r.Field("state"), mustList(stated...)) {
			return nil, ErrReanchor
		}
		next = want
	}
	return next, nil
}

// slotIdentityKey returns the identity key that may sign n, or nil: record #1, the first record
// after the slot head the version's introducing bundle names, the rest of that run (a parent
// the same version signed), and a re-anchor by a version no identity change ended. An ended
// version signs only in its kept part.
func slotIdentityKey(n *cnode, g *graph, ids []IdentityEpoch, ps [][32]byte, action string) *hybridsig.PublicKey {
	ref := n.r.Sigs[0].Signer
	for _, e := range ids {
		if e.Version != ref.Version {
			continue
		}
		if e.Conflict {
			return nil
		}
		if e.Ended {
			if len(e.SlotEndHeads) == 0 {
				return nil
			}
			for _, h := range e.SlotEndHeads {
				if !g.isAnc(n.h, h) {
					return nil
				}
			}
		}
		switch {
		case action == "re-anchor":
			if e.Ended {
				return nil
			}
		case len(ps) == 0:
		case len(ps) != 1:
			return nil
		case e.SlotStart != nil && *e.SlotStart == ps[0]:
		default:
			p := g.nodes[ps[0]].r
			if s := p.Sigs[0].Signer; s.Kind != SignerIdentity || s.Version != e.Version || string(p.Field("action")) == "re-anchor" {
				return nil
			}
		}
		return e.Key
	}
	return nil
}

// slotReanchorState is a slot re-anchor's state (Chain core item 3): the state at the nearest
// common dominator of its parents, minus every slot a fork subgraph record removed or replaced,
// with no addition from the subgraph.
func slotReanchorState(n *cnode, g *graph, acc map[[32]byte]bool, eff map[[32]byte][][32]byte, states map[[32]byte]slotState) slotState {
	ps := eff[n.h]
	d, ok := g.dominator(ps)
	base := slotState{}
	if ok {
		base = states[d]
	}
	want := maps.Clone(base)
	for _, x := range g.order[:n.i] {
		if !acc[x.h] || (ok && g.isAnc(x.h, d)) || !slices.ContainsFunc(ps, func(p [32]byte) bool { return g.isAnc(x.h, p) }) {
			continue
		}
		// A branch add of a listed slot replaces it: the old tuple goes. A branch re-anchor
		// drops nothing its own subgraph, which lies in this one, didn't remove.
		if a := string(x.r.Field("action")); a == "remove" || a == "add" {
			delete(want, string(x.r.Field("slot ID")))
		}
	}
	return want
}

// ErrSlot refuses a wrap of a new account key version: the bundle head isn't under the pinned
// identity, the slot chain is forked or isn't at the head that bundle names, or the slot has no
// matching signed descriptor.
var ErrSlot = errors.New("contentkey: slot has no current signed descriptor")

// WrapSlots returns the stored slots a new account key version may be wrapped to (EE2, EE9(1),
// EE18, EE19): those whose ID, kind and public key equal a descriptor at the slot chain's single
// head, which must be the head named by the account's single current bundle under the identity
// the client pinned (SealTarget). A head under an unconfirmed identity, or a truncated or forked
// chain, wraps to no slot; a slot an unverified web session added, or one whose key differs from
// its descriptor, is left out even when its account-wrap signature is valid.
func (sc *SlotChain) WrapSlots(bundles *BundleChain, pinnedVersion string, pinnedKey []byte, stored []Slot) ([]Slot, error) {
	b, err := bundles.SealTarget(pinnedVersion, pinnedKey)
	if err != nil || len(sc.Heads) != 1 || !bytes.Equal(b.Field("slot chain head hash"), sc.Heads[0][:]) {
		return nil, ErrSlot
	}
	var out []Slot
	for _, s := range stored {
		d, ok := sc.Slots[s.ID]
		if ok && d.Kind == s.Kind && bytes.Equal(d.PublicKey, s.PublicKey) {
			out = append(out, s)
		}
	}
	return out, nil
}
