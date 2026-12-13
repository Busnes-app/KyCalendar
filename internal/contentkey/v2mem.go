package contentkey

// Conservative heap estimates for a caller that bounds the memory of the chains it keeps (the
// offline opener). They over-count a little on purpose: the point is a hard ceiling, not accuracy.

const (
	memMapEntry = 64 // a map entry's key, value header and bucket overhead
	memCutoff   = 64
)

// MemBytes estimates the heap one record holds.
func (r Record) MemBytes() int64 {
	n := int64(len(r.Type)) + int64(len(r.Scope)) + 96
	for _, f := range r.Fields {
		n += int64(len(f)) + 24
	}
	for _, s := range r.Sigs {
		n += int64(len(s.Signer.Kind)) + int64(len(s.Signer.ID)) + int64(len(s.Signer.Version)) + int64(len(s.Sig)) + 96
	}
	return n
}

func (s aState) memBytes() int64 {
	n := int64(len(s.policy)+len(s.last)+len(s.handover)) + 160
	for k, v := range s.m {
		n += int64(len(k)+len(v)) + memMapEntry
	}
	for _, d := range s.domains {
		n += int64(len(d)) + 16
	}
	return n
}

// RetainedBytes estimates the heap an AuthChain keeps: every served record, its graph and
// ancestor sets, each record's authority state, the endings and the caches built from them.
func (c *AuthChain) RetainedBytes() int64 {
	if c == nil {
		return 0
	}
	n := int64(len(c.Heads))*32 + 256
	n += int64(len(c.Accepted)+len(c.Refused)+len(c.Narrowed)) * memMapEntry
	for k := range c.Ever {
		n += int64(len(k)) + memMapEntry
	}
	for k := range c.Void {
		n += int64(len(k)) + memMapEntry
	}
	for route, es := range c.Endings {
		n += int64(len(route)) + memMapEntry
		for _, cs := range es {
			n += int64(len(cs))*memCutoff + 24
			for _, x := range cs {
				n += int64(len(x.ChainID))
			}
		}
	}
	for route, es := range c.endingsAt {
		n += int64(len(route)) + memMapEntry
		for _, e := range es {
			n += int64(len(e.cutoffs))*memCutoff + 64
			for _, x := range e.cutoffs {
				n += int64(len(x.ChainID))
			}
		}
	}
	for _, set := range c.branch {
		n += memMapEntry
		for k := range set {
			n += int64(len(k)) + memMapEntry
		}
	}
	for _, st := range c.states {
		n += st.memBytes() + memMapEntry
	}
	if g := c.g; g != nil {
		words := int64(len(g.order)+63) / 64
		n += int64(len(g.order)) * (8 + 24 + 8*words)
		for _, node := range g.nodes {
			n += node.r.MemBytes() + int64(len(node.parents))*32 + int64(len(node.up))*8 + 128 + memMapEntry
		}
		for k := range g.verified {
			n += int64(len(k)) + 48 + memMapEntry
		}
		if d := g.dom; d != nil {
			n += int64(len(d.idom)+len(d.depth)) * 8
			n += int64(len(d.acc)+len(d.eff)) * memMapEntry
		}
	}
	return n
}

// RetainedBytes adds the admin set and policy transitions to the chain's own estimate.
func (o *OrgRoot) RetainedBytes() int64 {
	if o == nil {
		return 0
	}
	n := o.AuthChain.RetainedBytes()
	for k := range o.Admins {
		n += int64(len(k)) + memMapEntry
	}
	for _, t := range o.Transitions {
		n += int64(len(t.Policy)) + 64
		for _, x := range t.Cutoffs {
			n += int64(len(x.ChainID)) + 64
		}
	}
	return n
}
