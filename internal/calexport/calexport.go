// Package calexport writes a calendar's objects as one iCalendar file, for kycalendar
// export-org, a member's own export (tenancy spec, Export) and the export a hosted member's
// browser makes. It reads no store: the browser module links it.
package calexport

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
)

// Object is one calendar object as plain iCalendar.
type Object struct {
	Name string
	Data []byte
}

// ErrTooManyTimezones is returned when a merged calendar exceeds the distinct VTIMEZONE variant
// limit.
var ErrTooManyTimezones = errors.New("calexport: calendar exceeds timezone variant limit")

// ErrWrite is a Merger's file that could not be written on: part of an object may be in it, so the
// Merger is finished and every later call returns the same error.
var ErrWrite = errors.New("calexport: the file could not be written")

// TooManyTimezonesError is ErrTooManyTimezones from MergeICSStream, with how many distinct
// definitions the calendar holds: a limit of Needed merges it.
type TooManyTimezonesError struct{ Limit, Needed int }

func (e *TooManyTimezonesError) Error() string {
	return fmt.Sprintf("%v (%d; the calendar has %d)", ErrTooManyTimezones, e.Limit, e.Needed)
}

func (e *TooManyTimezonesError) Unwrap() error { return ErrTooManyTimezones }

// DefaultMaxTimezones bounds the total distinct VTIMEZONE definitions retained while merging one
// calendar.
const DefaultMaxTimezones = 1024

type zoneKey struct {
	origID string
	digest [32]byte
}

type zoneEntry struct {
	name string
	body []byte
}

// zoneRegistry deduplicates canonical VTIMEZONE definitions per TZID in O(1) using a SHA-256
// digest verified by exact byte comparison, allocates renamed variants in amortized O(1), and caps
// total distinct variants.
type zoneRegistry struct {
	used         map[string][]byte
	byOrigDigest map[zoneKey][]zoneEntry
	nextSuffix   map[string]int
	maxZones     int
}

func newZoneRegistry(maxZones int) *zoneRegistry {
	if maxZones <= 0 {
		maxZones = DefaultMaxTimezones
	}
	return &zoneRegistry{
		used:         map[string][]byte{},
		byOrigDigest: map[zoneKey][]zoneEntry{},
		nextSuffix:   map[string]int{},
		maxZones:     maxZones,
	}
}

func (r *zoneRegistry) lookup(origID string, digest [32]byte, body []byte) (string, bool) {
	if existing, ok := r.used[origID]; ok && bytes.Equal(existing, body) {
		return origID, true
	}
	for _, e := range r.byOrigDigest[zoneKey{origID: origID, digest: digest}] {
		if bytes.Equal(e.body, body) {
			return e.name, true
		}
	}
	return "", false
}

func (r *zoneRegistry) allocateName(origID string) (name string, next int, err error) {
	if len(r.used) >= r.maxZones {
		return "", 0, fmt.Errorf("%w (%d)", ErrTooManyTimezones, r.maxZones)
	}
	if _, exists := r.used[origID]; !exists {
		return origID, r.nextSuffix[origID], nil
	}
	n := r.nextSuffix[origID]
	if n < 2 {
		n = 2
	}
	for {
		cand := fmt.Sprintf("%s (%d)", origID, n)
		n++
		if _, exists := r.used[cand]; !exists {
			return cand, n, nil
		}
	}
}

func (r *zoneRegistry) insert(origID, name string, next int, digest [32]byte, body []byte) {
	r.used[name] = body
	k := zoneKey{origID: origID, digest: digest}
	r.byOrigDigest[k] = append(r.byOrigDigest[k], zoneEntry{name: name, body: body})
	if next > r.nextSuffix[origID] {
		r.nextSuffix[origID] = next
	}
}

// Merger writes one VCALENDAR an object at a time, each time zone once. The objects' bytes go to
// the writer as they are added; only the zone definitions stay in memory.
type Merger struct {
	zones  *zoneRegistry
	wrote  bool
	failed error // an ErrWrite: nothing more is written
}

// NewMerger starts a file of at most maxZones time zone definitions.
func NewMerger(maxZones int) *Merger { return &Merger{zones: newZoneRegistry(maxZones)} }

// Add writes data's components to w. An object that does not parse, that go-ical cannot write back
// or whose time zones pass the limit is refused with nothing written and the merge unchanged: the
// caller hands it over as it is, so an export is never short. A failed write is an ErrWrite.
func (m *Merger) Add(data []byte, w io.Writer) error {
	if m.failed != nil {
		return m.failed
	}
	cal, err := decodeICalSafe(data)
	if err != nil {
		return err
	}
	if err := ical.NewEncoder(io.Discard).Encode(cal); err != nil { // what is merged must write back
		return err
	}
	type zone struct {
		child  *ical.Component
		id     string
		body   []byte
		digest [32]byte
	}
	renamed := map[string]string{}
	var fresh []zone
	var emit, comps []*ical.Component
	for _, child := range cal.Children {
		if child.Name != ical.CompTimezone {
			comps = append(comps, child)
			continue
		}
		id, _ := child.Props.Text(ical.PropTimezoneID)
		body, err := zoneBytes(child)
		if err != nil {
			return err
		}
		// One TZID may name different rules in different objects (Outlook's "Customized Time
		// Zone"): only an identical definition is shared; another gets a TZID of its own.
		digest := sha256.Sum256(body)
		if name, reused := m.zones.lookup(id, digest, body); reused {
			if name != id {
				renamed[id] = name // point at the already-emitted renamed variant
			}
			continue
		}
		// An object may define the same zone twice: one definition, counted and written once.
		if slices.ContainsFunc(fresh, func(z zone) bool { return z.id == id && bytes.Equal(z.body, body) }) {
			continue
		}
		fresh = append(fresh, zone{child, id, body, digest})
	}
	if len(m.zones.used)+len(fresh) > m.zones.maxZones {
		return fmt.Errorf("%w (%d)", ErrTooManyTimezones, m.zones.maxZones)
	}
	for _, z := range fresh {
		name, next, err := m.zones.allocateName(z.id)
		if err != nil {
			return err
		}
		if name != z.id {
			renamed[z.id] = name
		}
		z.child.Props.SetText(ical.PropTimezoneID, name)
		m.zones.insert(z.id, name, next, z.digest, z.body)
		emit = append(emit, z.child)
	}
	for _, c := range comps {
		renameTZID(c, renamed)
	}
	if emit = append(emit, comps...); len(emit) == 0 {
		return nil
	}
	if !m.wrote {
		if _, err := io.WriteString(w, icsHeader); err != nil {
			return m.fail(err)
		}
		m.wrote = true
	}
	if err := writeComponents(w, emit); err != nil {
		return m.fail(err)
	}
	return nil
}

func (m *Merger) fail(err error) error {
	m.failed = fmt.Errorf("%w: %w", ErrWrite, err)
	return m.failed
}

// Close ends the file; one nothing was added to is an empty calendar.
func (m *Merger) Close(w io.Writer) error {
	if m.failed != nil {
		return m.failed
	}
	end := icsFooter
	if !m.wrote {
		end = icsEmpty // go-ical refuses a calendar with no components; it is still exported
	}
	if _, err := io.WriteString(w, end); err != nil {
		return m.fail(err)
	}
	return nil
}

// writeComponents writes comps without the VCALENDAR around them.
func writeComponents(w io.Writer, comps []*ical.Component) error {
	sw := &stripCalendarWrapperWriter{w: w}
	if err := ical.NewEncoder(sw).Encode(&ical.Calendar{Component: &ical.Component{
		Name: ical.CompCalendar,
		Props: ical.Props{
			ical.PropVersion:   {{Name: ical.PropVersion, Value: "2.0"}},
			ical.PropProductID: {{Name: ical.PropProductID, Value: "-//Busnes-app//KyCalendar export//EN"}},
		},
		Children: comps,
	}}); err != nil {
		return err
	}
	return sw.Finish()
}

// MergeICS is one VCALENDAR holding every object, each time zone once, how many objects it
// holds, and the ones it could not merge.
func MergeICS(objs []Object) (body []byte, items int, unmerged []Object, err error) {
	m := NewMerger(DefaultMaxTimezones)
	var b bytes.Buffer
	for _, o := range objs {
		if err := m.Add(o.Data, &b); errors.Is(err, ErrTooManyTimezones) || errors.Is(err, ErrWrite) {
			return nil, 0, nil, err
		} else if err != nil {
			unmerged = append(unmerged, o)
			continue
		}
		items++
	}
	if err := m.Close(&b); err != nil {
		return nil, 0, nil, err
	}
	return b.Bytes(), items, unmerged, nil
}

// MemoryHooks lets a caller account for and bound working-set memory and distinct VTIMEZONE
// variants during MergeICSStream before allocations occur. Returning an error from Reserve aborts
// the merge immediately.
type MemoryHooks struct {
	Reserve      func(n int64) error
	Release      func(n int64)
	MaxTimezones int // defaults to DefaultMaxTimezones when <= 0
}

const (
	icsHeader = "BEGIN:VCALENDAR\r\nPRODID:-//Busnes-app//KyCalendar export//EN\r\nVERSION:2.0\r\n"
	icsFooter = "END:VCALENDAR\r\n"
	icsEmpty  = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Busnes-app//KyCalendar export//EN\r\nEND:VCALENDAR\r\n"
)

// MergeICSStream writes the same merged VCALENDAR as MergeICS into w one object at a time so only
// one parsed iCalendar AST is live at once, reserving and releasing active parser and deduplicated
// VTIMEZONE working-set bytes through hooks. Unmerged objects are returned by Name only so no
// reference to objs elements survives the call.
func MergeICSStream(objs []Object, w io.Writer, hooks MemoryHooks) (items int, unmergedNames []string, err error) {
	reserve := hooks.Reserve
	if reserve == nil {
		reserve = func(int64) error { return nil }
	}
	release := hooks.Release
	if release == nil {
		release = func(int64) {}
	}

	zones := newZoneRegistry(hooks.MaxTimezones)
	var zonesMem, unmergedMem int64
	// Past the limit nothing more is written: the merge only counts the distinct definitions
	// left (beyond, by digest, each charged like the rest), so the error can name the limit that
	// merges the calendar.
	var beyond map[[32]byte]bool
	defer func() {
		zones = nil
		if zonesMem > 0 {
			release(zonesMem)
			zonesMem = 0
		}
		if unmergedMem > 0 {
			release(unmergedMem)
			unmergedMem = 0
		}
	}()

	wroteHeader := false
	for _, o := range objs {
		// Reserve an upper-bound estimate of the active object's go-ical AST working set (string
		// copies plus per-content-line Prop/Params map and parameter overhead) before decoding.
		lines := countContentLines(o.Data)
		params := int64(bytes.Count(o.Data, []byte{';'}))
		parseMem := int64(len(o.Data)) + lines*128 + params*64
		if err := reserve(parseMem); err != nil {
			return 0, nil, err
		}

		cal, decErr := decodeICalSafe(o.Data)
		if decErr == nil {
			decErr = ical.NewEncoder(io.Discard).Encode(cal)
		}
		if decErr != nil {
			cal = nil
			release(parseMem)
			uMem := int64(len(o.Name)) + 32
			if err := reserve(uMem); err != nil {
				return 0, nil, err
			}
			unmergedMem += uMem
			unmergedNames = append(unmergedNames, o.Name)
			continue
		}

		renamed := map[string]string{}
		var comps []*ical.Component
		var toEmit []*ical.Component
		for _, child := range cal.Children {
			if child.Name != ical.CompTimezone {
				comps = append(comps, child)
				continue
			}
			id, _ := child.Props.Text(ical.PropTimezoneID)
			body, zMem, err := zoneBytesBounded(child, reserve, release)
			if err != nil {
				cal = nil
				release(parseMem)
				return 0, nil, err
			}
			digest := sha256.Sum256(body)
			if name, reused := zones.lookup(id, digest, body); reused {
				if name != id {
					renamed[id] = name
				}
				release(zMem)
				continue
			}
			var name string
			var next int
			if beyond == nil {
				name, next, err = zones.allocateName(id)
				if errors.Is(err, ErrTooManyTimezones) {
					beyond = map[[32]byte]bool{}
				} else if err != nil {
					release(zMem)
					cal = nil
					release(parseMem)
					return 0, nil, err
				}
			}
			if beyond != nil {
				release(zMem)
				if !beyond[digest] {
					if err := reserve(beyondEntryBytes); err != nil {
						cal = nil
						release(parseMem)
						return 0, nil, err
					}
					zonesMem += beyondEntryBytes
					beyond[digest] = true
				}
				continue
			}
			entryMem := int64(len(name)) + int64(len(id)) + 128
			if err := reserve(entryMem); err != nil {
				release(zMem)
				cal = nil
				release(parseMem)
				return 0, nil, err
			}
			if name != id {
				renamed[id] = name
			}
			child.Props.SetText(ical.PropTimezoneID, name)
			zones.insert(id, name, next, digest, body)
			zonesMem += zMem + entryMem
			toEmit = append(toEmit, child)
		}
		if beyond != nil {
			cal = nil
			release(parseMem)
			continue
		}
		for _, c := range comps {
			renameTZID(c, renamed)
		}
		toEmit = append(toEmit, comps...)

		if len(toEmit) > 0 {
			if !wroteHeader {
				if _, err := io.WriteString(w, icsHeader); err != nil {
					cal = nil
					release(parseMem)
					return 0, nil, err
				}
				wroteHeader = true
			}
			if err := writeComponents(w, toEmit); err != nil {
				cal = nil
				release(parseMem)
				return 0, nil, err
			}
		}

		cal = nil
		toEmit = nil
		comps = nil
		release(parseMem)
		items++
	}

	if beyond != nil {
		return 0, nil, &TooManyTimezonesError{Limit: zones.maxZones, Needed: len(zones.used) + len(beyond)}
	}
	if !wroteHeader {
		if _, err := io.WriteString(w, icsEmpty); err != nil {
			return 0, nil, err
		}
	} else {
		if _, err := io.WriteString(w, icsFooter); err != nil {
			return 0, nil, err
		}
	}
	zones = nil
	if zonesMem > 0 {
		release(zonesMem)
		zonesMem = 0
	}
	return items, unmergedNames, nil
}

// beyondEntryBytes is what one definition counted past the limit holds: its digest in a map.
const beyondEntryBytes = 96

type reserveBuffer struct {
	buf      bytes.Buffer
	reserve  func(int64) error
	reserved int64
}

func (rb *reserveBuffer) Write(p []byte) (int, error) {
	n := int64(len(p))
	if n > 0 {
		if err := rb.reserve(n); err != nil {
			return 0, err
		}
		rb.reserved += n
	}
	return rb.buf.Write(p)
}

func zoneBytesBounded(z *ical.Component, reserve func(int64) error, release func(int64)) ([]byte, int64, error) {
	rb := &reserveBuffer{reserve: reserve}
	err := ical.NewEncoder(rb).Encode(&ical.Calendar{Component: &ical.Component{Name: ical.CompCalendar,
		Props:    ical.Props{ical.PropVersion: {{Name: ical.PropVersion, Value: "2.0"}}, ical.PropProductID: {{Name: ical.PropProductID, Value: "x"}}},
		Children: []*ical.Component{z}}})
	if err != nil {
		release(rb.reserved)
		return nil, 0, err
	}
	return rb.buf.Bytes(), rb.reserved, nil
}

// stripCalendarWrapperWriter strips the fixed outer VCALENDAR header and footer written by
// go-ical while streaming inner component bytes straight through to w with O(1) tail buffering.
type stripCalendarWrapperWriter struct {
	w         io.Writer
	headerPos int
	tail      []byte
}

func (s *stripCalendarWrapperWriter) Write(p []byte) (int, error) {
	origLen := len(p)
	if s.headerPos < len(icsHeader) {
		need := len(icsHeader) - s.headerPos
		take := min(need, len(p))
		if string(p[:take]) != icsHeader[s.headerPos:s.headerPos+take] {
			return 0, errors.New("calexport: unexpected iCalendar encoder header")
		}
		s.headerPos += take
		p = p[take:]
		if len(p) == 0 {
			return origLen, nil
		}
	}
	if len(p) >= len(icsFooter) {
		if len(s.tail) > 0 {
			if _, err := s.w.Write(s.tail); err != nil {
				return 0, err
			}
		}
		flushEnd := len(p) - len(icsFooter)
		if flushEnd > 0 {
			if _, err := s.w.Write(p[:flushEnd]); err != nil {
				return 0, err
			}
		}
		s.tail = append(s.tail[:0], p[flushEnd:]...)
		return origLen, nil
	}
	s.tail = append(s.tail, p...)
	if excess := len(s.tail) - len(icsFooter); excess > 0 {
		if _, err := s.w.Write(s.tail[:excess]); err != nil {
			return 0, err
		}
		copy(s.tail, s.tail[excess:])
		s.tail = s.tail[:len(icsFooter)]
	}
	return origLen, nil
}

func (s *stripCalendarWrapperWriter) Finish() error {
	if s.headerPos != len(icsHeader) || string(s.tail) != icsFooter {
		return errors.New("calexport: unexpected iCalendar encoder wrapper")
	}
	s.tail = nil
	return nil
}

// decodeICalSafe refuses pathologically long parameters (quadratic in go-ical) and contains
// go-ical decoder panics as ordinary errors.
func decodeICalSafe(data []byte) (cal *ical.Calendar, err error) {
	if calendar.LongParams(data) {
		return nil, errors.New("calexport: iCalendar parameter value too long")
	}
	defer func() {
		if r := recover(); r != nil {
			cal = nil
			err = fmt.Errorf("calexport: malformed iCalendar: %v", r)
		}
	}()
	return ical.NewDecoder(bytes.NewReader(data)).Decode()
}

// countContentLines counts unfolded iCalendar content lines, ignoring RFC 5545 folded
// continuation lines (starting with SP or HTAB) that append to the preceding property.
func countContentLines(data []byte) int64 {
	var lines int64
	for start := 0; start < len(data); {
		if data[start] != ' ' && data[start] != '\t' && data[start] != '\r' && data[start] != '\n' {
			lines++
		}
		nl := bytes.IndexByte(data[start:], '\n')
		if nl < 0 {
			break
		}
		start += nl + 1
	}
	return lines
}

// AddZoneDigests adds to seen the digest of each VTIMEZONE definition in data, told apart as the
// zone registry tells them apart, until seen holds more than limit. Data that does not decode, or a
// zone that does not encode, adds nothing: the merge would not count it either.
func AddZoneDigests(data []byte, seen map[[32]byte]bool, limit int) {
	if len(seen) > limit || !bytes.Contains(data, []byte("BEGIN:VTIMEZONE")) {
		return
	}
	cal, err := decodeICalSafe(data)
	if err != nil {
		return
	}
	for _, child := range cal.Children {
		if len(seen) > limit {
			return
		}
		if child.Name != ical.CompTimezone {
			continue
		}
		if body, err := zoneBytes(child); err == nil {
			seen[sha256.Sum256(body)] = true
		}
	}
}

// zoneBytes is z encoded on its own, to compare two definitions.
func zoneBytes(z *ical.Component) ([]byte, error) {
	var b bytes.Buffer
	err := ical.NewEncoder(&b).Encode(&ical.Calendar{Component: &ical.Component{Name: ical.CompCalendar,
		Props:    ical.Props{ical.PropVersion: {{Name: ical.PropVersion, Value: "2.0"}}, ical.PropProductID: {{Name: ical.PropProductID, Value: "x"}}},
		Children: []*ical.Component{z}}})
	return b.Bytes(), err
}

// renameTZID points every TZID parameter in c and its children at the renamed zones.
func renameTZID(c *ical.Component, renamed map[string]string) {
	if len(renamed) == 0 {
		return
	}
	for _, ps := range c.Props {
		for i := range ps {
			if to, ok := renamed[ps[i].Params.Get(ical.ParamTimezoneID)]; ok {
				ps[i].Params.Set(ical.ParamTimezoneID, to)
			}
		}
	}
	for _, child := range c.Children {
		renameTZID(child, renamed)
	}
}

// Alone is one item's calendar data as a file of its own, for one the shared file can't take. It wasn't
// encoded again, so every CR that ends no line is left out: some programs take it for a line's end, and
// would read properties nobody was shown.
func Alone(data []byte) []byte {
	out := make([]byte, 0, len(data))
	for i, c := range data {
		if c != '\r' || i+1 < len(data) && data[i+1] == '\n' {
			out = append(out, c)
		}
	}
	return out
}
