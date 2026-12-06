package skeleton

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/emersion/go-ical"
)

// bindB is EE20's bind: each field as a big-endian u32 length and its bytes (as contentkey's).
func bindB(fields ...[]byte) []byte {
	var b []byte
	for _, f := range fields {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return b
}

// unbindN splits b into exactly n fields, or any number when n < 0.
func unbindN(b []byte, n int) ([][]byte, error) {
	out := [][]byte{}
	for len(b) > 0 {
		if len(b) < 4 {
			return nil, ErrContainer
		}
		l := binary.BigEndian.Uint32(b)
		if uint64(l) > uint64(len(b)-4) {
			return nil, ErrContainer
		}
		out = append(out, b[4:4+l:4+l])
		b = b[4+l:]
	}
	if n >= 0 && len(out) != n {
		return nil, ErrContainer
	}
	return out, nil
}

// emptyList is bind("0"), every empty list (EE20).
var emptyList = bindB([]byte("0"))

// sortedList is bind(count, elements sorted bytewise), refusing duplicates.
func sortedList(el [][]byte) ([]byte, error) {
	s := slices.Clone(el)
	slices.SortFunc(s, bytes.Compare)
	for i := 1; i < len(s); i++ {
		if bytes.Equal(s[i-1], s[i]) {
			return nil, errors.New("skeleton: duplicate list element")
		}
	}
	return bindB(append([][]byte{strconv.AppendInt(nil, int64(len(s)), 10)}, s...)...), nil
}

// decSorted reads sortedList's bytes: strictly increasing elements, a canonical count.
func decSorted(b []byte) ([][]byte, error) {
	f, err := unbindN(b, -1)
	if err != nil || len(f) == 0 || strconv.Itoa(len(f)-1) != string(f[0]) {
		return nil, ErrContainer
	}
	for i := 2; i < len(f); i++ {
		if bytes.Compare(f[i-1], f[i]) >= 0 {
			return nil, ErrContainer
		}
	}
	return f[1:], nil
}

// addrKey is an ATTENDEE or ORGANIZER instance's place in a component: its property name, its
// address normalized as for account lookup, and its index among equal addresses in document order.
type addrKey struct {
	prop, addr string
	index      int
}

// addresses lists c's ORGANIZER and ATTENDEE instances in document order with their keys.
func addresses(c *ical.Component) ([]addrKey, []ical.Prop) {
	var keys []addrKey
	var props []ical.Prop
	seen := map[[2]string]int{}
	for _, name := range []string{ical.PropOrganizer, ical.PropAttendee} {
		for _, p := range c.Props[name] {
			a := NormalizeAddress(p.Value)
			k := [2]string{name, a}
			keys = append(keys, addrKey{name, a, seen[k]})
			seen[k]++
			props = append(props, p)
		}
	}
	return keys, props
}

// sealParams is c with every ATTENDEE and ORGANIZER parameter removed, its non-scheduling ones
// recorded as b's sidecars (EE4(6)): the base keeps no copy of scheduling parameters.
func sealParams(c *ical.Component, b *Base) *ical.Component {
	out := &ical.Component{Name: c.Name, Props: ical.Props{}}
	// Only a VEVENT's or VTODO's addresses are in the skeleton, so only theirs move to sidecars.
	// Any other component (an EMAIL alarm, a VJOURNAL) is content whole and keeps its own.
	sched := c.Name == ical.CompEvent || c.Name == ical.CompToDo
	for name, ps := range c.Props {
		if !sched || !addressProp(name) {
			out.Props[name] = ps
		}
	}
	if sched {
		uid, _ := c.Props.Text(ical.PropUID)
		keys, props := addresses(c)
		for i, p := range props {
			sc := Sidecar{UID: uid, RecurrenceID: recurrenceID(c), Property: keys[i].prop, Address: keys[i].addr, Index: keys[i].index, Params: map[string][]string{}}
			for k, vs := range p.Params {
				if !schedulingParams[k] {
					sc.Params[k] = vs
				}
			}
			if len(sc.Params) > 0 {
				b.Sidecars = append(b.Sidecars, sc)
			}
			out.Props[keys[i].prop] = append(out.Props[keys[i].prop], ical.Prop{Name: keys[i].prop, Value: p.Value, Params: ical.Params{}})
		}
	}
	for _, ch := range c.Children {
		out.Children = append(out.Children, sealParams(ch, b))
	}
	return out
}

// markAll marks every trust-map item of the top-level component c as src.
func markAll(c *ical.Component, src Source, t TrustMap) {
	k := CompKey(c)
	t[Item{k, "component", ""}] = src
	for name := range c.Props {
		if !isReadableV2(c.Name, name) {
			t[Item{k, "property", name}] = src
		}
	}
	for i := range alarmsOf(c) {
		t[Item{k, "alarm", strconv.Itoa(i)}] = src
	}
}

// copyAllTrust copies every trust entry markAll would make for the top-level component c, from
// src to dst: a component the merge takes whole keeps each of its entries.
func copyAllTrust(dst, src TrustMap, c *ical.Component) {
	k := CompKey(c)
	copyTrust(dst, src, Item{k, "component", ""})
	for name := range c.Props {
		if !isReadableV2(c.Name, name) {
			copyTrust(dst, src, Item{k, "property", name})
		}
	}
	for i := range alarmsOf(c) {
		copyTrust(dst, src, Item{k, "alarm", strconv.Itoa(i)})
	}
}

func isReadableV2(comp, name string) bool { return readableV2[comp][name] }

func alarmsOf(c *ical.Component) []*ical.Component {
	var out []*ical.Component
	if c != nil {
		for _, ch := range c.Children {
			if ch.Name == ical.CompAlarm {
				out = append(out, ch)
			}
		}
	}
	return out
}

// LayerV2 is one opened v2 part of an object. A base's Plaintext is its container (EncodeBase), a
// patch's EncodePatch's bytes. Source overrides what the part's own trust map claims: a base under
// a worker or inbox key, or under a key version Rule 2 keeps or a rotate superseded, takes that
// source for every item whatever its map says (EE4(4)); empty keeps the map, for a trusted base. A
// patch's Source is required: Holder for a holder's own edit.
type LayerV2 struct {
	Layer
	Source Source
}

// Flag is something a v2 merge refused to merge silently (EE4(6)).
type Flag struct {
	Kind                            string // "unexplained-address", "unmatched-sidecar", "missing-address", "untrusted-state"
	UID                             string
	RecurrenceID, Property, Address string
}

// Explains reports whether an authorised signed envelope or the client's own write explains a
// skeleton address the base lacks (EE4(6)). nil explains nothing.
type Explains func(uid, recurrenceID, property, address string) bool

// Merged is a v2 merge's result: the object a reader is shown, its trust map, and what was flagged.
type Merged struct {
	ICal  []byte
	Trust TrustMap
	Flags []Flag
	State []byte // the newest trusted base's scheduling state: it survives every fold (EE8)
}

// MergeV2 is the object a v2 reader is shown (EE3, EE4(5), (6)): readable properties and the
// scheduling parameters from the skeleton; content, the set of ORGANIZER and ATTENDEE addresses
// and their sealed parameters from the newest base; each component's alarms whole from the alarm
// source (the newest base not marked keep-alarms), never from the skeleton; then the patches
// written after the newest base. Each item keeps the trust its source part gives it.
func MergeV2(skeleton []byte, layers []LayerV2, explains Explains) (Merged, error) {
	layers = slices.Clone(layers)
	slices.SortFunc(layers, func(a, b LayerV2) int { return cmpSeq(a.Seq, b.Seq) })
	newest, alarms, stateFrom := -1, -1, -1
	for i, l := range layers {
		if l.Base {
			newest = i
			if !l.KeepAlarms {
				alarms = i
			}
			if l.Source == "" || l.Source == Holder {
				stateFrom = i
			}
		}
	}
	if newest < 0 {
		return Merged{}, errors.New("skeleton: no base")
	}
	if alarms < 0 {
		alarms = newest
	}
	skel, err := decode(skeleton)
	if err != nil {
		return Merged{}, err
	}
	if err := validateV2(skel.Component, ""); err != nil {
		return Merged{}, err
	}
	base, content, trust, err := openBase(layers[newest])
	if err != nil {
		return Merged{}, err
	}
	alarmContent, alarmTrust := content, trust
	if alarms != newest {
		if _, alarmContent, alarmTrust, err = openBase(layers[alarms]); err != nil {
			return Merged{}, err
		}
	}
	cars := map[string]Sidecar{}
	for _, s := range base.Sidecars {
		cars[s.Key()] = s
	}
	m := Merged{Trust: TrustMap{}}
	// The scheduling state decides which organizer messages apply, so it comes only from the
	// newest base a holder wrote: one under a worker or inbox key, a Rule 2 version or a
	// superseded one (a Source given) sets nothing, and a state it carries is flagged.
	switch {
	case stateFrom == newest:
		m.State = base.State
	case stateFrom >= 0:
		tb, err := DecodeBase(layers[stateFrom].Plaintext)
		if err != nil {
			return Merged{}, err
		}
		m.State = tb.State
	}
	if stateFrom != newest && len(base.State) > 0 && !bytes.Equal(base.State, emptyList) && !bytes.Equal(base.State, m.State) {
		m.Flags = append(m.Flags, Flag{Kind: "untrusted-state"})
	}
	top := &ical.Component{Name: skel.Name, Props: ical.Props{}}
	for name, ps := range skel.Props {
		top.Props[name] = ps
	}
	calKey := CompKey(content.Component)
	for name, ps := range content.Props {
		if !isReadableV2(ical.CompCalendar, name) {
			top.Props[name] = ps
			copyTrust(m.Trust, trust, Item{calKey, "property", name})
		}
	}
	copyTrust(m.Trust, trust, Item{calKey, "component", ""})
	used := map[string]bool{}
	for _, c := range skel.Children {
		src := find(content.Component, c)
		if src == nil {
			// A component the base lacks still has its addresses checked: one nothing explains
			// is flagged and left out, never merged (EE4(6)).
			src = &ical.Component{Name: c.Name, Props: ical.Props{}}
		}
		out := mergeV2(c, src, find(alarmContent.Component, c), cars, used, explains, &m.Flags)
		k := CompKey(out)
		copyTrust(m.Trust, trust, Item{k, "component", ""})
		for name := range out.Props {
			if !isReadableV2(out.Name, name) {
				copyTrust(m.Trust, trust, Item{CompKey(src), "property", name}, Item{k, "property", name})
			}
		}
		asrc := find(alarmContent.Component, c)
		for i := range alarmsOf(out) {
			n := strconv.Itoa(i)
			if asrc != nil {
				copyTrust(m.Trust, alarmTrust, Item{CompKey(asrc), "alarm", n}, Item{k, "alarm", n})
			}
		}
		top.Children = append(top.Children, out)
	}
	for _, c := range content.Children {
		if !skeletonComp(ical.CompCalendar, c.Name) {
			top.Children = append(top.Children, c) // content entirely: a VJOURNAL and the like
			copyAllTrust(m.Trust, trust, c)
		}
	}
	for k, s := range cars {
		if used[k] {
			copyTrust(m.Trust, trust, Item{"", "params", k})
		} else {
			m.Flags = append(m.Flags, Flag{"unmatched-sidecar", s.UID, s.RecurrenceID, s.Property, s.Address})
		}
	}
	out := &ical.Calendar{Component: top}
	for _, l := range layers[newest+1:] {
		if l.Base {
			continue
		}
		if !l.Source.valid() {
			return Merged{}, fmt.Errorf("skeleton: patch trust source %q", l.Source)
		}
		ops, err := DecodePatchV2(l.Plaintext)
		if err != nil {
			return Merged{}, err
		}
		for _, o := range ops {
			before := snapshot(out)
			apply(out, o)
			for _, c := range out.Children {
				k := CompKey(c)
				for name := range c.Props {
					if !isReadableV2(c.Name, name) && !propsEqual(before[k][name], c.Props[name]) {
						m.Trust[Item{k, "property", name}] = l.Source
					}
				}
				for name := range before[k] {
					if _, ok := c.Props[name]; !ok {
						delete(m.Trust, Item{k, "property", name}) // removed: nothing left to trust
					}
				}
			}
		}
	}
	slices.SortFunc(m.Flags, func(a, b Flag) int {
		return bytes.Compare([]byte(a.Kind+a.UID+a.RecurrenceID+a.Property+a.Address), []byte(b.Kind+b.UID+b.RecurrenceID+b.Property+b.Address))
	})
	if m.ICal, err = encode(out.Component); err != nil {
		return Merged{}, err
	}
	return m, nil
}

// snapshot is each top-level component's content properties, by CompKey, to see what a patch
// operation changed: whatever it changed takes the patch's trust.
func snapshot(cal *ical.Calendar) map[string]map[string][]ical.Prop {
	out := map[string]map[string][]ical.Prop{}
	for _, c := range cal.Children {
		m := map[string][]ical.Prop{}
		for name, ps := range c.Props {
			if !isReadableV2(c.Name, name) {
				m[name] = slices.Clone(ps)
			}
		}
		out[CompKey(c)] = m
	}
	return out
}

func propsEqual(a, b []ical.Prop) bool {
	return slices.EqualFunc(a, b, func(x, y ical.Prop) bool {
		if x.Value != y.Value || len(x.Params) != len(y.Params) {
			return false
		}
		for k, v := range x.Params {
			if !slices.Equal(v, y.Params[k]) {
				return false
			}
		}
		return true
	})
}

// EncodePatchV2 is a v2 patch's plaintext: v1's operations, checked against v2's readable set
// (EE3), so X-KY-HABIT is content a patch may set and X-KY-ROOM is readable and never patched.
func EncodePatchV2(ops []Op) ([]byte, error) {
	ops = slices.Clone(ops)
	for i := range ops {
		ops[i] = ops[i].norm()
		if err := ops[i].checkWith(isReadableV2); err != nil {
			return nil, err
		}
	}
	return json.Marshal(ops)
}

// DecodePatchV2 reads EncodePatchV2's bytes.
func DecodePatchV2(b []byte) ([]Op, error) {
	var ops []Op
	if err := json.Unmarshal(b, &ops); err != nil {
		return nil, fmt.Errorf("skeleton: patch: %w", err)
	}
	for i := range ops {
		ops[i] = ops[i].norm()
		if err := ops[i].checkWith(isReadableV2); err != nil {
			return nil, err
		}
	}
	return ops, nil
}

func copyTrust(dst, src TrustMap, from Item, to ...Item) {
	t := from
	if len(to) > 0 {
		t = to[0]
	}
	if s, ok := src[from]; ok {
		dst[t] = s
	}
}

// openBase decodes a base layer: its container, its iCalendar and its trust map, every entry
// replaced by the layer's Source when it has one.
func openBase(l LayerV2) (Base, *ical.Calendar, TrustMap, error) {
	b, err := DecodeBase(l.Plaintext)
	if err != nil {
		return Base{}, nil, nil, err
	}
	cal, err := decode(b.ICal)
	if err != nil {
		return Base{}, nil, nil, err
	}
	t := b.Trust
	if l.Source != "" {
		if !l.Source.valid() {
			return Base{}, nil, nil, fmt.Errorf("skeleton: trust source %q", l.Source)
		}
		t = TrustMap{}
		for _, c := range cal.Children {
			markAll(c, l.Source, t)
		}
		markAll(cal.Component, l.Source, t)
		for _, s := range b.Sidecars {
			t[Item{"", "params", s.Key()}] = l.Source
		}
	}
	return b, cal, t, nil
}

// mergeV2 merges one skeleton component c with its base component src: readable properties from
// c, content from src, addresses as EE4(6) says, alarms whole from alarmsFrom, every other child
// from src.
func mergeV2(c, src, alarmsFrom *ical.Component, cars map[string]Sidecar, used map[string]bool, explains Explains, flags *[]Flag) *ical.Component {
	out := &ical.Component{Name: c.Name, Props: ical.Props{}}
	for name, ps := range c.Props {
		if !addressProp(name) {
			out.Props[name] = ps
		}
	}
	for name, ps := range src.Props {
		if !isReadableV2(c.Name, name) {
			out.Props[name] = ps
		}
	}
	uid, _ := c.Props.Text(ical.PropUID)
	rid := recurrenceID(c)
	inBase := map[addrKey]bool{}
	bkeys, bprops := addresses(src)
	for _, k := range bkeys {
		inBase[k] = true
	}
	inSkel := map[addrKey]bool{}
	skeys, sprops := addresses(c)
	for i, k := range skeys {
		inSkel[k] = true
		p := sprops[i]
		if !inBase[k] && (explains == nil || !explains(uid, rid, k.prop, k.addr)) {
			*flags = append(*flags, Flag{"unexplained-address", uid, rid, k.prop, k.addr})
			continue
		}
		q := ical.Prop{Name: k.prop, Value: p.Value, Params: ical.Params{}}
		for pk, vs := range p.Params {
			q.Params[pk] = vs // scheduling parameters, which ValidateV2 left alone
		}
		sk := sidecarKey(uid, rid, k.prop, k.addr, k.index)
		if s, ok := cars[sk]; ok {
			for pk, vs := range s.Params {
				q.Params[pk] = vs
			}
			used[sk] = true
		}
		out.Props[k.prop] = append(out.Props[k.prop], q)
	}
	for i, k := range bkeys {
		if !inSkel[k] {
			// The base names an address the skeleton dropped: the base gives the address set, so
			// it is kept with its sealed parameters (a fold never erases them), and flagged.
			*flags = append(*flags, Flag{"missing-address", uid, rid, k.prop, k.addr})
			q := ical.Prop{Name: k.prop, Value: bprops[i].Value, Params: ical.Params{}}
			sk := sidecarKey(uid, rid, k.prop, k.addr, k.index)
			if s, ok := cars[sk]; ok {
				for pk, vs := range s.Params {
					q.Params[pk] = vs
				}
				used[sk] = true
			}
			out.Props[k.prop] = append(out.Props[k.prop], q)
		}
	}
	for _, ch := range src.Children {
		if ch.Name != ical.CompAlarm && !skeletonComp(c.Name, ch.Name) {
			out.Children = append(out.Children, ch)
		}
	}
	pos := map[string]int{}
	for _, ch := range c.Children {
		s := findRule(src, ch, pos[ch.Name])
		pos[ch.Name]++
		if s != nil {
			out.Children = append(out.Children, mergeRule(ch, s))
		} else {
			out.Children = append(out.Children, ch)
		}
	}
	out.Children = append(out.Children, alarmsOf(alarmsFrom)...)
	return out
}

// findRule is src's rule (STANDARD or DAYLIGHT) at ch's position among rules of its name.
func findRule(src, ch *ical.Component, pos int) *ical.Component {
	i := 0
	for _, x := range src.Children {
		if x.Name == ch.Name {
			if i == pos {
				return x
			}
			i++
		}
	}
	return nil
}

// mergeRule is a zone rule with its readable properties from ch and the rest (TZNAME, COMMENT)
// from src.
func mergeRule(ch, src *ical.Component) *ical.Component {
	out := &ical.Component{Name: ch.Name, Props: ical.Props{}}
	for name, ps := range ch.Props {
		out.Props[name] = ps
	}
	for name, ps := range src.Props {
		if !isReadableV2(ch.Name, name) {
			out.Props[name] = ps
		}
	}
	return out
}

// FoldV2 merges skeleton and layers into one new base under the calendar key, with the trust map
// copied item by item from the parts it took each item from and the newest trusted base's
// scheduling state (EE4(5), EE8). It refuses a base over limit (ErrTooLarge): nothing is dropped to fit.
func FoldV2(skeleton []byte, layers []LayerV2, explains Explains, limit int) ([]byte, []byte, Merged, error) {
	m, err := MergeV2(skeleton, layers, explains)
	if err != nil {
		return nil, nil, Merged{}, err
	}
	sk, b, err := SplitV2(m.ICal, Holder)
	if err != nil {
		return nil, nil, Merged{}, err
	}
	b.Trust, b.State = m.Trust, m.State
	if b.State == nil || bytes.Equal(b.State, emptyList) {
		b.State = nil
	}
	enc, err := EncodeBase(b, limit)
	if err != nil {
		return nil, nil, Merged{}, err
	}
	return sk, enc, m, nil
}

// Accept marks item as a holder's: a holder explicitly accepted it (EE4(5)).
func (t TrustMap) Accept(it Item) { t[it] = Holder }
