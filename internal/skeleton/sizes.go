package skeleton

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
)

// Sizes are derived, never tallied (content encryption E4): each sealed part records, when it is
// written, what it brings to a merge (a base its Shape, a patch its Edits), and Derive computes
// the merged object's size from the skeleton and those records by Merge's own rules. Every write
// stores Derive's result, so no sequence of writes can drift from it.

// Shape is what one base brings to the objects it is merged into, as Merge writes them.
type Shape struct {
	Len   int64  `json:"len"`           // plaintext bytes, which the fast path serves
	Own   string `json:"own"`           // SHA-256 hex of the base's own skeleton
	Top   int64  `json:"top,omitempty"` // the calendar's own content properties
	Comps []Comp `json:"comps,omitempty"`
}

// Comp is one component's content: its content property bytes, LOCATION's and the room link's
// share of them (the properties a patch replaces), and its nested children, in order.
type Comp struct {
	Name     string `json:"n"`
	ID       string `json:"id,omitempty"` // RECURRENCE-ID, or a VTIMEZONE's TZID
	Content  int64  `json:"c,omitempty"`
	Location int64  `json:"l,omitempty"`
	Room     int64  `json:"r,omitempty"`
	Kids     []Comp `json:"k,omitempty"`
}

// Edit is one patch operation's effect: LOCATION's new bytes on each Component with
// RecurrenceID, or, for a room link (Room set), the most it adds to each VEVENT (Adds).
type Edit struct {
	Component    string `json:"comp,omitempty"`
	RecurrenceID string `json:"rid,omitempty"`
	Location     int64  `json:"l,omitempty"`
	Conference   bool   `json:"conf,omitempty"`
	Room         int64  `json:"r,omitempty"`
}

// Record is one part's recorded sizes: Base for a base, Edits for a patch.
type Record struct {
	Base  *Shape `json:"base,omitempty"`
	Edits []Edit `json:"edits,omitempty"`
}

// Part is a sealed part as Derive sees it: its readable header, its sealed length (never less
// than its plaintext) and its Record, nil when none was recorded (a row sealed before CE3).
type Part struct {
	Base, KeepAlarms bool
	Seq              uint64
	Sealed           int64
	Record           *Record
}

// Total is Derive's result. Exact is false when a base had no Record and its share was bounded
// by its sealed length: never less than the merged object, and recomputed by the next unlocked
// read.
type Total struct {
	Plain, Alarms int64
	Exact         bool
}

// ErrUnrecorded is a patch without a Record: its effect cannot be bounded without the key.
var ErrUnrecorded = errors.New("skeleton: a patch without recorded sizes")

// Measure is raw's Shape, raw being a base's plaintext.
func Measure(raw []byte) (*Shape, error) {
	cal, err := decode(raw)
	if err != nil {
		return nil, err
	}
	own, err := encode(strip(cal.Component))
	if err != nil {
		return nil, err
	}
	s := &Shape{Len: int64(len(raw)), Own: digest(own), Top: contentSize(cal.Component)}
	for _, c := range cal.Children {
		comp := measure(c)
		if c.Name == ical.CompTimezone {
			comp.ID, _ = c.Props.Text(ical.PropTimezoneID)
		} else {
			comp.ID = recurrenceID(c)
		}
		if c.Name == ical.CompEvent || c.Name == ical.CompToDo {
			comp.Location = propsSize(c.Props[ical.PropLocation], ical.PropLocation)
		}
		if c.Name == ical.CompEvent {
			bare := &ical.Calendar{Component: &ical.Component{Name: ical.CompCalendar, Props: ical.Props{}, Children: []*ical.Component{clone(c)}}}
			calendar.SetConference(bare, "")
			comp.Room = size(c) - size(bare.Children[0])
		}
		s.Comps = append(s.Comps, comp)
	}
	return s, nil
}

func measure(c *ical.Component) Comp {
	out := Comp{Name: c.Name, Content: contentSize(c)}
	for _, k := range c.Children {
		out.Kids = append(out.Kids, measure(k))
	}
	return out
}

// contentSize is the bytes c's content properties take, without its children.
func contentSize(c *ical.Component) int64 {
	var n int64
	for name, ps := range c.Props {
		if !isReadable(c.Name, name) {
			n += propsSize(ps, name)
		}
	}
	return n
}

// Edits is the Record of a patch of ops.
func Edits(ops []Op) []Edit {
	var out []Edit
	for _, op := range ops {
		op = op.norm()
		if op.Op == "conference" {
			out = append(out, Edit{Conference: true, Room: Adds(op, 1)})
		} else {
			out = append(out, Edit{Component: op.Component, RecurrenceID: op.RecurrenceID, Location: Adds(op, 0)})
		}
	}
	return out
}

// Derive is the merged object's size and its VALARMs' bytes, from the skeleton and the parts,
// by Merge's rules: content from the newest base by name and RECURRENCE-ID (an override the base
// lacks takes the master's), alarms by position from the newest unmarked base, then the patches
// after the newest base in order. A lone base whose own skeleton is skel is served as its bytes.
func Derive(skel []byte, parts []Part) (Total, error) {
	parts = slices.Clone(parts)
	slices.SortFunc(parts, func(a, b Part) int { return cmpSeq(a.Seq, b.Seq) })
	newest, alarms := -1, -1
	for i, p := range parts {
		if p.Base {
			newest = i
			if !p.KeepAlarms {
				alarms = i
			}
		}
	}
	if newest < 0 {
		return Total{}, errors.New("skeleton: no base")
	}
	if alarms < 0 {
		alarms = newest
	}
	cal, err := decode(skel)
	if err != nil {
		return Total{}, err
	}
	n, a := shapeOf(parts[newest]), shapeOf(parts[alarms])
	t := Total{Plain: int64(len(skel)), Exact: n != nil && a != nil}
	if n != nil {
		t.Plain += n.Top
	} else {
		t.Plain += unrecorded(parts[newest])
	}
	loc := map[*ical.Component]int64{}
	room := map[*ical.Component]int64{}
	for _, c := range cal.Children {
		var src *Comp
		if n != nil {
			if src = findComp(n.Comps, c); src == nil {
				continue // Merge adds nothing to it
			}
			t.Plain += src.Content
			loc[c], room[c] = src.Location, src.Room
		}
		var alarmKids []Comp
		if a != nil {
			if as := findComp(a.Comps, c); as != nil {
				alarmKids = as.Kids
			}
		}
		// Without a record, everything a component takes from one base is no more than its sealed
		// length: Merge takes it from one of the base's components.
		if n == nil {
			t.Plain += unrecorded(parts[newest])
			t.Alarms += unrecorded(parts[newest])
		}
		if a == nil && alarms != newest && hasAlarm(c) {
			t.Plain += unrecorded(parts[alarms])
			t.Alarms += unrecorded(parts[alarms])
		}
		var from []Comp
		if src != nil {
			from = src.Kids
		}
		content, al := kids(c.Children, from, alarmKids, a != nil)
		t.Plain += content
		t.Alarms += al
	}
	for _, p := range parts[newest+1:] {
		if p.Base {
			continue
		}
		if p.Record == nil || len(p.Record.Edits) == 0 {
			return Total{}, ErrUnrecorded
		}
		for _, e := range p.Record.Edits {
			for _, c := range cal.Children {
				switch {
				case e.Conference && c.Name == ical.CompEvent:
					t.Plain += e.Room - room[c]
					room[c] = e.Room
				case !e.Conference && c.Name == e.Component && recurrenceID(c) == e.RecurrenceID:
					t.Plain += e.Location - loc[c]
					loc[c] = e.Location
				}
			}
		}
	}
	if len(parts) == 1 && n != nil && n.Own == digest(skel) {
		t.Plain = n.Len
	}
	return t, nil
}

// unrecorded bounds what Merge writes from an unrecorded part's plaintext: its raw bytes plus
// what the writer adds, at most a CR per line (a property line has at least 3 bytes) and 3 bytes
// per fold (at least 71 bytes apart), so under 4/3 of the sealed length, which is never less than
// the plaintext. Twice is the bound.
func unrecorded(p Part) int64 { return 2 * p.Sealed }

func shapeOf(p Part) *Shape {
	if p.Record == nil {
		return nil
	}
	return p.Record.Base
}

// kids is what Merge adds to skeleton children skel: each takes the content of the child of
// the same name at the same position, VALARMs from alarmsFrom (when known), the rest from from.
// It also returns the merged VALARMs' bytes.
func kids(skel []*ical.Component, from, alarmsFrom []Comp, alarmsKnown bool) (content, alarms int64) {
	seen := map[string]int{}
	for _, ch := range skel {
		pool := from
		if ch.Name == ical.CompAlarm {
			pool = alarmsFrom
		}
		var add int64
		if k := nth(pool, ch.Name, seen[ch.Name]); k != nil && (ch.Name != ical.CompAlarm || alarmsKnown) {
			sub, _ := kids(ch.Children, k.Kids, k.Kids, true)
			add = k.Content + sub
		}
		seen[ch.Name]++
		content += add
		if ch.Name == ical.CompAlarm {
			alarms += size(ch) + add
		}
	}
	return content, alarms
}

func nth(pool []Comp, name string, i int) *Comp {
	for j := range pool {
		if pool[j].Name == name {
			if i == 0 {
				return &pool[j]
			}
			i--
		}
	}
	return nil
}

func hasAlarm(c *ical.Component) bool {
	for _, k := range c.Children {
		if k.Name == ical.CompAlarm {
			return true
		}
	}
	return false
}

// findComp is Merge's find over a Shape: the component with c's name and RECURRENCE-ID (a time
// zone's TZID), else for an override the last master.
func findComp(in []Comp, c *ical.Component) *Comp {
	if c.Name == ical.CompTimezone {
		id, _ := c.Props.Text(ical.PropTimezoneID)
		for i := range in {
			if in[i].Name == c.Name && in[i].ID == id {
				return &in[i]
			}
		}
		return nil
	}
	rid := recurrenceID(c)
	var master *Comp
	for i := range in {
		if in[i].Name != c.Name {
			continue
		}
		switch in[i].ID {
		case rid:
			return &in[i]
		case "":
			master = &in[i]
		}
	}
	return master
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Adds is the most bytes op can add to an object with events VEVENTs where nothing it replaces
// is present. A LOCATION is exact. A room link is bounded: its CONFERENCE line is exact, and the
// "Join:" line it appends to each description is counted with its escaping and folding at
// their largest, so a limit checked against Adds is never passed by the merged object.
func Adds(op Op, events int) int64 {
	op = op.norm()
	switch {
	case op.Op == "set":
		var ps []ical.Prop
		for _, v := range op.Values {
			p := ical.NewProp(op.Property)
			p.Value = v.Value
			for k, vs := range v.Params {
				p.Params[k] = vs
			}
			ps = append(ps, *p)
		}
		return propsSize(ps, op.Property)
	case op.Op == "conference" && op.URL != "":
		ev := ical.NewComponent(ical.CompEvent)
		cal := &ical.Calendar{Component: &ical.Component{Name: ical.CompCalendar, Props: ical.Props{}, Children: []*ical.Component{ev}}}
		calendar.SetConference(cal, op.URL)
		conf := propsSize(ev.Props.Values("CONFERENCE"), "CONFERENCE")
		join := int64(2*len(op.URL) + len(`\n\nJoin: `) + len("DESCRIPTION:\r\n"))
		join += 3 * (join/74 + 2) // a fold is "\r\n "; the added text can start or move one
		return int64(events) * (conf + join)
	}
	return 0
}

// propsSize is the bytes ps take when written as properties named name.
func propsSize(ps []ical.Prop, name string) int64 {
	if len(ps) == 0 {
		return 0
	}
	c := &ical.Component{Name: ical.CompEvent, Props: ical.Props{name: ps}}
	return size(c) - size(&ical.Component{Name: ical.CompEvent, Props: ical.Props{}})
}

func size(c *ical.Component) int64 {
	var b bytes.Buffer
	write(&b, c)
	return int64(b.Len())
}

func clone(c *ical.Component) *ical.Component {
	out := &ical.Component{Name: c.Name, Props: ical.Props{}}
	for name, ps := range c.Props {
		cp := make([]ical.Prop, len(ps))
		for i, p := range ps {
			cp[i] = ical.Prop{Name: p.Name, Value: p.Value, Params: ical.Params{}}
			for k, vs := range p.Params {
				cp[i].Params[k] = append([]string(nil), vs...)
			}
		}
		out.Props[name] = cp
	}
	for _, child := range c.Children {
		out.Children = append(out.Children, clone(child))
	}
	return out
}

// WorkerOp reports whether op is one a writer without the key may make (E5): a set of LOCATION
// on an event or task (with no values it removes it, under the same label), or the room link.
func WorkerOp(op Op) bool {
	op = op.norm()
	return op.Op == "conference" ||
		op.Op == "set" && op.Property == ical.PropLocation && (op.Component == ical.CompEvent || op.Component == ical.CompToDo)
}
