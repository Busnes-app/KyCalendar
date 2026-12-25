package contentkey

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"slices"

	"github.com/Busnes-app/ky-primitives/hybridsig"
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

// MaxChainRecords caps the records one chain check takes, of every type but pins and slots, and maxChainRounds
// the fixpoint rounds (each round can only refuse more records, and a real chain settles in two
// or three). With n records, a round costs O(n²/64) bitset words for the ending graph's edges
// plus O(n·p) per ending, re-anchor and dominator query; each signature is checked once per
// chain check, not once per round. An account's bundles and devices stay far below both caps.
const MaxChainRecords = 1024

// MaxRecordSize caps one stored record with what is sealed beside it. The server refuses a larger one, so a
// client checks what it signs before it relies on it.
const MaxRecordSize = 128 << 10

var maxChainRounds = 16 // a variable only so a test can lower it

// bits is a set of record positions in graph.order.
type bits []uint64

func newBits(n int) bits      { return make(bits, (n+63)/64) }
func (b bits) set(i int)      { b[i/64] |= 1 << (i % 64) }
func (b bits) has(i int) bool { return b[i/64]&(1<<(i%64)) != 0 }
func (b bits) or(c bits) {
	for i := range b {
		b[i] |= c[i]
	}
}
func (b bits) meets(c bits) bool {
	for i := range b {
		if b[i]&c[i] != 0 {
			return true
		}
	}
	return false
}

type cnode struct {
	h       [32]byte
	r       Record
	seq     uint64
	parents [][32]byte
	i       int   // position in graph.order
	up      []int // positions of the served parents that precede it
}

type graph struct {
	nodes    map[[32]byte]*cnode
	order    []*cnode         // by sequence, then hash: parents before children
	anc      []bits           // anc[i]: ancestors-or-self of order[i] over every served parent
	verified map[string]error // signature results by record hash and signer keys
	dom      *doms            // the current round's dominator tree (device chains)
}

// newGraph indexes the served records of one chain. A record of another type or chain, or
// whose parents don't precede it, is refused before any rule runs.
func newGraph(recs []Record, typ string, inChain func(Record) bool) (*graph, map[[32]byte]error) {
	g := &graph{nodes: map[[32]byte]*cnode{}, verified: map[string]error{}}
	refused := map[[32]byte]error{}
	if len(recs) > MaxChainRecords {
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
	for i, n := range g.order {
		n.i = i
	}
	g.anc = make([]bits, len(g.order))
	for _, n := range g.order {
		a := newBits(len(g.order))
		a.set(n.i)
		for _, p := range n.parents {
			if pn, ok := g.nodes[p]; ok && pn.seq < n.seq {
				n.up = append(n.up, pn.i)
				a.or(g.anc[pn.i])
			}
		}
		g.anc[n.i] = a
	}
	return g, refused
}

// isAnc reports whether a is b or one of b's ancestors.
func (g *graph) isAnc(a, b [32]byte) bool {
	na, okA := g.nodes[a]
	nb, okB := g.nodes[b]
	return okA && okB && g.anc[nb.i].has(na.i)
}

// verify is Record.Verify with each record and signer-key set checked once per chain check:
// the fixpoint rounds judge a record again but never re-run its signatures.
func (g *graph) verify(r Record, key func(SignerRef) (*hybridsig.PublicKey, error)) error {
	h := r.Hash()
	m := sha256.New()
	m.Write(h[:])
	for _, s := range r.Sigs {
		pk, err := key(s.Signer)
		if err != nil || pk == nil {
			return ErrSignature
		}
		m.Write(bindB(pk.Bytes()))
	}
	k := string(m.Sum(nil))
	if err, ok := g.verified[k]; ok {
		return err
	}
	err := r.Verify(key)
	g.verified[k] = err
	return err
}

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

// doms is one round's dominator tree over the accepted records' effective parents, built as
// records are accepted in g.order: a record's immediate dominator is the nearest common
// dominator of its effective parents, and a record with none hangs off the empty state (-1).
type doms struct {
	acc   map[[32]byte]bool
	eff   map[[32]byte][][32]byte
	g     *graph
	idom  []int
	depth []int // 0 for the empty state; 0 here also means not yet computed
}

func newDoms(g *graph, acc map[[32]byte]bool, eff map[[32]byte][][32]byte) *doms {
	return &doms{acc: acc, eff: eff, g: g, idom: make([]int, len(g.order)), depth: make([]int, len(g.order))}
}

func (d *doms) dep(i int) int {
	if i < 0 {
		return 0
	}
	if d.depth[i] == 0 {
		ps := d.eff[d.g.order[i].h]
		up := -1
		for k, p := range ps {
			if k == 0 {
				up = d.g.nodes[p].i
			} else {
				up = d.meet(up, d.g.nodes[p].i)
			}
		}
		d.idom[i], d.depth[i] = up, d.dep(up)+1
	}
	return d.depth[i]
}

// meet is the deepest record dominating both a and b (each dominates itself), or -1.
func (d *doms) meet(a, b int) int {
	for a != b {
		if d.dep(a) < d.dep(b) {
			a, b = b, a
		}
		a = d.idom[a]
	}
	return a
}

// dominator is the nearest common dominator of hs over the accepted records' effective
// parents: the deepest record on every path from record #1 to every head. ok is false when
// none is (the empty state before record #1).
func (g *graph) dominator(hs [][32]byte) ([32]byte, bool) {
	d := g.dom
	at := -2
	for _, h := range hs {
		n, served := g.nodes[h]
		if !served || !d.acc[h] {
			return [32]byte{}, false
		}
		if at == -2 {
			at = n.i
		} else {
			at = d.meet(at, n.i)
		}
	}
	if at < 0 {
		return [32]byte{}, false
	}
	return g.order[at].h, true
}

// endingRefusals runs item 3's ending graph over one round's accepted records and returns the
// records the own-chain rule (item 4) refuses. signers(n) and ends(n) name authorities as
// strings. An edge E → F means competing ending E ends the signer of F or of an ancestor F
// depends on along its branch; components of that graph are processed in topological order,
// a singleton applying its ending first, a cycle staying a fork whose removals apply together.
func (g *graph) endingRefusals(accepted map[[32]byte]bool, signers, ends func(*cnode) []string) map[[32]byte]bool {
	n := len(g.order)
	sig, end := make([][]string, n), make([][]string, n)
	var endings []*cnode
	for _, r := range g.order {
		if !accepted[r.h] {
			continue
		}
		sig[r.i] = signers(r)
		if e := ends(r); len(e) > 0 {
			end[r.i] = e
			endings = append(endings, r)
		}
	}
	// out[E] holds every F with E → F, built once: one pass marks the records at or below an
	// accepted record that E's ending ends and that isn't E's ancestor.
	out := make([]bits, n)
	for _, e := range endings {
		hit := newBits(n)
		for _, a := range g.order {
			if accepted[a.h] && !g.anc[e.i].has(a.i) && overlaps(sig[a.i], end[e.i]) {
				hit.set(a.i)
				continue
			}
			for _, p := range a.up {
				if hit.has(p) {
					hit.set(a.i)
					break
				}
			}
		}
		out[e.i] = newBits(n)
		for _, f := range endings {
			if f != e && hit.has(f.i) && !g.anc[f.i].has(e.i) && !g.anc[e.i].has(f.i) {
				out[e.i].set(f.i)
			}
		}
	}
	edge := func(e, f *cnode) bool { return out[e.i].has(f.i) }
	refused := map[[32]byte]bool{}
	gone := newBits(n)
	dead := func(r *cnode) bool { return gone.meets(g.anc[r.i]) }
	apply := func(e *cnode, protect bits) {
		for _, r := range g.order {
			if !accepted[r.h] || r == e || (protect != nil && protect.has(r.i)) || gone.has(r.i) || !overlaps(sig[r.i], end[e.i]) {
				continue
			}
			// An ending never refuses its own ancestry: for a merge, every parent's line.
			if !g.anc[e.i].has(r.i) {
				refused[r.h] = true
				gone.set(r.i)
			}
		}
	}
	var run func(nodes []*cnode)
	run = func(nodes []*cnode) {
		for _, comp := range sccTopo(nodes, edge) {
			var live []*cnode
			for _, r := range comp {
				if !dead(r) {
					live = append(live, r)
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
			protect := newBits(n)
			for _, r := range live {
				protect.or(g.anc[r.i])
			}
			for _, r := range live {
				apply(r, protect)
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

// sccTopo returns the strongly connected components of nodes under edge in topological order,
// sources first, ties broken by the earliest record (ancestors first).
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
	// Order the components sources first, and among the ready ones take the one holding the
	// earliest record in g.order: an ancestor's ending can remove what a descendant ending
	// depends on, but a descendant's ending never reaches an ancestor's (its kept part holds
	// them), so ancestor first is the one order-free choice. Tarjan's own output order would
	// apply a later ending before the earlier one that leaves it dead.
	comp := map[*cnode]int{}
	first := make([]int, len(comps))
	for c, members := range comps {
		first[c] = members[0].i
		for _, v := range members {
			comp[v] = c
			first[c] = min(first[c], v.i)
		}
	}
	in := make([]int, len(comps))
	succ := make([][]int, len(comps))
	for _, v := range nodes {
		for _, w := range nodes {
			if cv, cw := comp[v], comp[w]; cv != cw && edge(v, w) {
				succ[cv] = append(succ[cv], cw)
				in[cw]++
			}
		}
	}
	out := make([][]*cnode, 0, len(comps))
	done := make([]bool, len(comps))
	for range comps {
		pick := -1
		for c := range comps {
			if !done[c] && in[c] == 0 && (pick < 0 || first[c] < first[pick]) {
				pick = c
			}
		}
		done[pick] = true
		out = append(out, comps[pick])
		for _, w := range succ[pick] {
			in[w]--
		}
	}
	return out
}
