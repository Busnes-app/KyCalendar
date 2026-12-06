package contentkey

import (
	"bytes"
	"errors"
	"slices"
)

// The Chain core's graph rules shared by every chain type (E2EE spec, "Chain core"): parents
// and gaps (item 2), effective parents past refused records, forks (item 3), the nearest common
// dominator a re-anchor states its result at, and the own-chain ending graph (items 3 and 4).
// A chain type supplies only who signs a record and what it ends.

// Errors a chain check gives a refused record.
var (
	ErrGap      = errors.New("contentkey: chain record's parent was never served")
	ErrSigner   = errors.New("contentkey: chain record's signer is not authorised at its parent")
	ErrEnded    = errors.New("contentkey: chain record signed by an ended authority")
	ErrReanchor = errors.New("contentkey: re-anchor does not state its fork's result")
	ErrChain    = errors.New("contentkey: chain record breaks its chain's rules")
	ErrTooLong  = errors.New("contentkey: chain has more records than a client verifies")
)

// maxChainRecords caps the records one bundle or device chain check takes, which bounds the
// ending graph's and dominator's polynomial work. An account's bundles and devices stay far
// below it.
const maxChainRecords = 1024

type cnode struct {
	h       [32]byte
	r       Record
	seq     uint64
	parents [][32]byte
}

type graph struct {
	nodes map[[32]byte]*cnode
	order []*cnode                       // by sequence, then hash: parents before children
	anc   map[[32]byte]map[[32]byte]bool // ancestors-or-self over every served parent
}

// newGraph indexes the served records of one chain. A record of another type or chain, or
// whose parents don't precede it, is refused before any rule runs.
func newGraph(recs []Record, typ string, inChain func(Record) bool) (*graph, map[[32]byte]error) {
	g := &graph{nodes: map[[32]byte]*cnode{}, anc: map[[32]byte]map[[32]byte]bool{}}
	refused := map[[32]byte]error{}
	if len(recs) > maxChainRecords {
		// Bound every later step (ending graph, dominator) before any work: refuse the chain.
		for _, r := range recs {
			refused[r.Hash()] = ErrTooLong
		}
		return g, refused
	}
	for _, r := range recs {
		h := r.Hash()
		if _, dup := g.nodes[h]; dup {
			continue
		}
		if r.Type != typ || !inChain(r) {
			refused[h] = ErrChain
			continue
		}
		g.nodes[h] = &cnode{h: h, r: r, seq: r.FieldInt(sequenceField[typ]), parents: r.PreviousHashes()}
	}
	for _, n := range g.nodes {
		g.order = append(g.order, n)
	}
	slices.SortFunc(g.order, func(a, b *cnode) int {
		if a.seq != b.seq {
			if a.seq < b.seq {
				return -1
			}
			return 1
		}
		return bytes.Compare(a.h[:], b.h[:])
	})
	for _, n := range g.order {
		a := map[[32]byte]bool{n.h: true}
		for _, p := range n.parents {
			if pn, ok := g.nodes[p]; ok && pn.seq < n.seq {
				for x := range g.anc[p] {
					a[x] = true
				}
			}
		}
		g.anc[n.h] = a
	}
	return g, refused
}

// isAnc reports whether a is b or one of b's ancestors.
func (g *graph) isAnc(a, b [32]byte) bool { return g.anc[b][a] }

// effParents are n's nearest accepted ancestors on every parent path: a successor that skips
// only refused records is, for this client, the valid branch (item 2). ok is false on a gap
// (a parent never served) or a parent that doesn't precede n. Callers visit records in
// g.order and store each result in eff (gap marks !ok), so a refused parent's own effective
// parents are reused, never recomputed: served merge records can't make the walk exponential.
func (g *graph) effParents(n *cnode, accepted map[[32]byte]bool, eff map[[32]byte][][32]byte, gap map[[32]byte]bool) ([][32]byte, bool) {
	var out [][32]byte
	for _, p := range n.parents {
		pn, served := g.nodes[p]
		if !served || pn.seq >= n.seq || gap[p] {
			return nil, false
		}
		if accepted[p] {
			out = append(out, p)
			continue
		}
		out = append(out, eff[p]...)
	}
	slices.SortFunc(out, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
	return slices.Compact(out), true
}

// heads are the accepted records no accepted record names as an effective parent. More than
// one is a fork (item 3).
func heads(order []*cnode, accepted map[[32]byte]bool, eff map[[32]byte][][32]byte) [][32]byte {
	child := map[[32]byte]bool{}
	for _, n := range order {
		if accepted[n.h] {
			for _, p := range eff[n.h] {
				child[p] = true
			}
		}
	}
	var hs [][32]byte
	for _, n := range order {
		if accepted[n.h] && !child[n.h] {
			hs = append(hs, n.h)
		}
	}
	return hs
}

// dominator is the nearest common dominator of hs over the accepted records' effective
// parents: the deepest record on every path from record #1 to every head. ok is false when
// none is (the empty state before record #1).
func dominator(order []*cnode, accepted map[[32]byte]bool, eff map[[32]byte][][32]byte, hs [][32]byte) ([32]byte, bool) {
	// Walk candidates deepest first; c dominates h if h is unreachable from the roots with c cut.
	for i := len(order) - 1; i >= 0; i-- {
		c := order[i].h
		if !accepted[c] {
			continue
		}
		reach := map[[32]byte]bool{}
		for _, n := range order {
			if !accepted[n.h] || n.h == c {
				continue
			}
			ps := eff[n.h]
			if len(ps) == 0 {
				reach[n.h] = true
			}
			for _, p := range ps {
				if reach[p] {
					reach[n.h] = true
				}
			}
		}
		all := true
		for _, h := range hs {
			if reach[h] || !accepted[h] {
				all = false
			}
		}
		if all {
			return c, true
		}
	}
	return [32]byte{}, false
}

// endingRefusals runs item 3's ending graph over one round's accepted records and returns the
// records the own-chain rule (item 4) refuses. signers(n) and ends(n) name authorities as
// strings. An edge E → F means competing ending E ends the signer of F or of an ancestor F
// depends on along its branch; components of that graph are processed in topological order,
// a singleton applying its ending first, a cycle staying a fork whose removals apply together.
func (g *graph) endingRefusals(accepted map[[32]byte]bool, signers, ends func(*cnode) []string) map[[32]byte]bool {
	var endings []*cnode
	for _, n := range g.order {
		if accepted[n.h] && len(ends(n)) > 0 {
			endings = append(endings, n)
		}
	}
	edge := func(e, f *cnode) bool {
		if e == f || g.isAnc(e.h, f.h) || g.isAnc(f.h, e.h) {
			return false
		}
		for _, a := range g.order {
			if accepted[a.h] && g.isAnc(a.h, f.h) && !g.isAnc(a.h, e.h) && overlaps(signers(a), ends(e)) {
				return true
			}
		}
		return false
	}
	refused := map[[32]byte]bool{}
	dead := func(n *cnode) bool {
		for x := range g.anc[n.h] {
			if refused[x] {
				return true
			}
		}
		return false
	}
	apply := func(e *cnode, protect map[[32]byte]bool) {
		for _, r := range g.order {
			if !accepted[r.h] || r == e || protect[r.h] || refused[r.h] || !overlaps(signers(r), ends(e)) {
				continue
			}
			kept := len(e.parents) > 0
			for _, p := range e.parents {
				kept = kept && g.isAnc(r.h, p)
			}
			if !kept {
				refused[r.h] = true
			}
		}
	}
	var run func(nodes []*cnode)
	run = func(nodes []*cnode) {
		for _, comp := range sccTopo(nodes, edge) {
			var live []*cnode
			for _, n := range comp {
				if !dead(n) {
					live = append(live, n)
				}
			}
			if len(live) == 0 {
				continue
			}
			if len(live) < len(comp) {
				run(live) // a remaining cycle is recomputed among the survivors
				continue
			}
			if len(live) == 1 {
				apply(live[0], nil)
				continue
			}
			protect := map[[32]byte]bool{}
			for _, n := range live {
				for x := range g.anc[n.h] {
					protect[x] = true
				}
			}
			for _, n := range live {
				apply(n, protect)
			}
		}
	}
	run(endings)
	return refused
}

func overlaps(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

// sccTopo returns the strongly connected components of nodes under edge, sources first.
func sccTopo(nodes []*cnode, edge func(a, b *cnode) bool) [][]*cnode {
	idx, low, on := map[*cnode]int{}, map[*cnode]int{}, map[*cnode]bool{}
	var stack []*cnode
	var comps [][]*cnode
	next := 0
	var visit func(v *cnode)
	visit = func(v *cnode) {
		idx[v], low[v] = next, next
		next++
		stack = append(stack, v)
		on[v] = true
		for _, w := range nodes {
			if !edge(v, w) {
				continue
			}
			if _, seen := idx[w]; !seen {
				visit(w)
				low[v] = min(low[v], low[w])
			} else if on[w] {
				low[v] = min(low[v], idx[w])
			}
		}
		if low[v] == idx[v] {
			var c []*cnode
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				on[w] = false
				c = append(c, w)
				if w == v {
					break
				}
			}
			comps = append(comps, c)
		}
	}
	for _, v := range nodes {
		if _, seen := idx[v]; !seen {
			visit(v)
		}
	}
	slices.Reverse(comps) // Tarjan emits sinks first
	return comps
}
