// Package skeleton splits a calendar object into its format v2 readable skeleton and
// sealed base container, validates skeletons against EE3's allowlist, merges skeletons with
// opened parts, and computes the EE16 server-side size bound (docs/CONTENT-ENCRYPTION-FORMAT.md;
// design: docs/superpowers/specs/2026-11-29-calendar-client-e2ee-design.md).
// It does no cryptography and runs as WebAssembly in browsers (EE5).
package skeleton

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/itip"
)

// Format v2's skeleton, base container, parameter sidecars and trust map (E2EE spec EE3, EE4(5),
// (6), (7)).

func set(names ...string) map[string]bool {
	m := map[string]bool{}
	for _, n := range names {
		m[n] = true
	}
	return m
}

var zoneRule = set("DTSTART", "TZOFFSETFROM", "TZOFFSETTO", "RRULE", "RDATE")

// readableV2 is EE3's readable set. VALARM is content entirely, and so is every component not
// named here: a skeleton carries VEVENT, VTODO and VTIMEZONE with its rules, nothing else.
var readableV2 = map[string]map[string]bool{
	ical.CompCalendar:         set("VERSION", "PRODID", "CALSCALE", "METHOD"),
	ical.CompEvent:            eventPropsV2,
	ical.CompToDo:             eventPropsV2,
	ical.CompTimezone:         set("TZID", "LAST-MODIFIED"),
	ical.CompTimezoneStandard: zoneRule,
	ical.CompTimezoneDaylight: zoneRule,
}

var eventPropsV2 = set("UID", "DTSTART", "DTEND", "DUE", "DURATION", "RRULE", "RDATE", "EXDATE", "RECURRENCE-ID",
	"SEQUENCE", "DTSTAMP", "CREATED", "LAST-MODIFIED", "STATUS", "TRANSP", "CLASS", "PRIORITY", "COMPLETED",
	"PERCENT-COMPLETE", "ORGANIZER", "ATTENDEE",
	"X-KY-ESTIMATE", "X-KY-SOURCE", "X-KYCALENDAR-ORGANIZER-SEQUENCE", "X-KYCALENDAR-OUT-OF-OFFICE",
	"X-KYCALENDAR-BOOKING-TYPE", "X-KY-ROOM")

// schedulingParams are the ATTENDEE and ORGANIZER parameters the skeleton keeps (EE3). Every
// other parameter on those properties is sealed in a sidecar (EE4(6)).
var schedulingParams = set("PARTSTAT", "ROLE", "RSVP", "CUTYPE", "SCHEDULE-AGENT", "SCHEDULE-STATUS")

// paramLineSafe reports whether a parameter name and its values can be written as one content
// line: the rule v1 patches follow (checkWith), so a base's binary header can't inject lines.
func paramLineSafe(name string, vs [][]byte) bool {
	if name == "" || !lineSafe(name, `"=;:,`) {
		return false
	}
	for _, v := range vs {
		if !lineSafe(string(v), `"`) {
			return false
		}
	}
	return true
}

func toBytes(vs []string) [][]byte {
	out := make([][]byte, len(vs))
	for i, v := range vs {
		out[i] = []byte(v)
	}
	return out
}

func addressProp(name string) bool { return name == ical.PropAttendee || name == ical.PropOrganizer }

// skeletonComp reports whether a component named name, under a parent named parent, belongs in a
// v2 skeleton: the calendar's VEVENT, VTODO and VTIMEZONE, and a zone's rules.
func skeletonComp(parent, name string) bool {
	switch parent {
	case ical.CompCalendar:
		return name == ical.CompEvent || name == ical.CompToDo || name == ical.CompTimezone
	case ical.CompTimezone:
		return name == ical.CompTimezoneStandard || name == ical.CompTimezoneDaylight
	}
	return false
}

// NormalizeAddress is a calendar user address as for account lookup (EE4(6)): a mailto address
// lower-cased, anything else trimmed and lower-cased.
func NormalizeAddress(v string) string {
	if a, ok := itip.ParseAddress(v); ok {
		return string(a)
	}
	return strings.ToLower(strings.TrimSpace(v))
}

// ErrSkeletonV2 is a v2 skeleton carrying anything outside EE3's readable set.
var ErrSkeletonV2 = errors.New("skeleton: v2 skeleton carries a property, parameter or component outside the readable set")

// ValidateV2 is the server's check of a v2 skeleton (EE3): it refuses one that carries anything
// else than the readable set, so a buggy or old client can't leak content into it.
func ValidateV2(skel []byte) error {
	cal, err := decode(skel)
	if err != nil {
		return err
	}
	return validateV2(cal.Component, "")
}

func validateV2(c *ical.Component, parent string) error {
	if parent != "" && !skeletonComp(parent, c.Name) {
		return fmt.Errorf("%w: component %s", ErrSkeletonV2, c.Name)
	}
	allow := readableV2[c.Name]
	for name, ps := range c.Props {
		if !allow[name] {
			return fmt.Errorf("%w: %s on %s", ErrSkeletonV2, name, c.Name)
		}
		for _, p := range ps {
			for k := range p.Params {
				if addressProp(name) && !schedulingParams[k] {
					return fmt.Errorf("%w: parameter %s on %s", ErrSkeletonV2, k, name)
				}
			}
		}
	}
	for _, ch := range c.Children {
		if err := validateV2(ch, c.Name); err != nil {
			return err
		}
	}
	return nil
}

// Sidecar is one sealed parameter set of an ATTENDEE or ORGANIZER (EE4(6)), keyed by the
// component's UID and RECURRENCE-ID, the property name, the address normalized as for account
// lookup and its index among equal addresses in document order.
type Sidecar struct {
	UID, RecurrenceID, Property, Address string
	Index                                int
	Params                               map[string][]string // never a scheduling parameter
}

// Source is where an item of a base came from (EE4(5)): Holder, a provenance label, or
// Signed(account) for a verified envelope.
type Source string

// Holder marks an item a holder wrote, edited or explicitly accepted.
const Holder Source = "holder"

// Signed is the source of an item a verified envelope from account carried.
func Signed(account string) Source { return Source("signed:" + account) }

var labelSources = set("mail", "booking", "feed", "room", "meeting")

func (s Source) valid() bool {
	return s == Holder || labelSources[string(s)] || (strings.HasPrefix(string(s), "signed:") && len(s) > len("signed:"))
}

// Item names one entry of a trust map (EE4(5)): a whole component (Kind "component"), a content
// property by name ("property"), a whole VALARM child by its position among the component's
// alarms ("alarm"), or a sealed parameter set ("params", Comp empty, Name its sidecar key, which
// already names the component's UID and RECURRENCE-ID).
type Item struct {
	Comp, Kind, Name string // Comp is CompKey's value
}

// CompKey names a component in a trust map: bind(name, UID or TZID, RECURRENCE-ID).
func CompKey(c *ical.Component) string {
	id, _ := c.Props.Text(ical.PropUID)
	if c.Name == ical.CompTimezone {
		id, _ = c.Props.Text(ical.PropTimezoneID)
	}
	return string(bindB([]byte(c.Name), []byte(id), []byte(recurrenceID(c))))
}

func sidecarKey(uid, rid, prop, addr string, i int) string {
	return string(bindB([]byte(uid), []byte(rid), []byte(prop), []byte(addr), strconv.AppendInt(nil, int64(i), 10)))
}

// Key is the sidecar's key, the Name of its trust-map item.
func (s Sidecar) Key() string {
	return sidecarKey(s.UID, s.RecurrenceID, s.Property, s.Address, s.Index)
}

// TrustMap is a base's trust map: an entry per component, content property, sealed parameter set
// and whole VALARM child.
type TrustMap map[Item]Source

// Base is a v2 base's plaintext: the header (trust map, sidecars, scheduling state, guests) and the
// iCalendar with no sealed parameter left on a VEVENT's or VTODO's ATTENDEE or ORGANIZER.
type Base struct {
	Trust    TrustMap
	Sidecars []Sidecar
	State    []byte // the scheduling state's encoding (EncodeState); nil is the empty list
	Guests   []byte // what the organizer keeps about each guest (EncodeGuests); nil for none
	ICal     []byte
}

// container is a base's plaintext magic (EE4(5)).
const container = "KYB2"

// ErrTooLarge is a base over the object's size limit: a fold or edit that would exceed it is
// refused and alerts, and nothing is dropped to fit (EE4(5)).
var ErrTooLarge = errors.New("skeleton: v2 base exceeds the object size limit")

// EncodeBase is "KYB2" ‖ header_len(u32) ‖ header ‖ iCalendar, the header bind(trust map,
// sidecars, scheduling state), each a sorted list, with the guests as a fourth field only when there
// are any. limit is the object's size limit
// (calendar.MaxObjectSize when 0).
func EncodeBase(b Base, limit int) ([]byte, error) {
	if limit == 0 {
		limit = calendar.MaxObjectSize
	}
	var trust, cars [][]byte
	for it, src := range b.Trust {
		if !src.valid() {
			return nil, fmt.Errorf("skeleton: trust source %q", src)
		}
		trust = append(trust, bindB([]byte(it.Comp), []byte(it.Kind), []byte(it.Name), []byte(src)))
	}
	keys := map[string]bool{}
	for _, s := range b.Sidecars {
		if s.Index < 0 {
			return nil, errors.New("skeleton: negative sidecar index")
		}
		if keys[s.Key()] {
			return nil, errors.New("skeleton: two sidecars for one attendee")
		}
		keys[s.Key()] = true
		var ps [][]byte
		for k, vs := range s.Params {
			if schedulingParams[k] {
				return nil, fmt.Errorf("skeleton: scheduling parameter %s in a sidecar", k)
			}
			if !paramLineSafe(k, toBytes(vs)) {
				return nil, fmt.Errorf("skeleton: sidecar parameter %q holds a character a content line cannot", k)
			}
			var vb [][]byte
			for _, v := range vs {
				vb = append(vb, []byte(v))
			}
			ps = append(ps, bindB([]byte(k), bindB(vb...)))
		}
		pl, err := sortedList(ps)
		if err != nil {
			return nil, err
		}
		cars = append(cars, bindB([]byte(s.Key()), pl))
	}
	tl, err := sortedList(trust)
	if err != nil {
		return nil, err
	}
	cl, err := sortedList(cars)
	if err != nil {
		return nil, err
	}
	state := b.State
	if state == nil {
		state = emptyList
	}
	fields := [][]byte{tl, cl, state}
	if len(b.Guests) > 0 {
		fields = append(fields, b.Guests)
	}
	header := bindB(fields...)
	defer clear(header) // a copy of the guests and state; the base returned has its own
	size := 8 + len(header) + len(b.ICal)
	if size > limit { // before b.ICal is copied: the caller can't clear a copy it never gets
		return nil, ErrTooLarge
	}
	out := make([]byte, 0, size)
	out = append(out, container...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(header)))
	return append(append(out, header...), b.ICal...), nil
}

// ErrContainer is a malformed v2 base plaintext.
var ErrContainer = errors.New("skeleton: malformed v2 base container")

// DecodeBase reads EncodeBase's bytes, strictly: one encoding per base.
func DecodeBase(p []byte) (Base, error) {
	if len(p) < 8 || string(p[:4]) != container {
		return Base{}, ErrContainer
	}
	n := binary.BigEndian.Uint32(p[4:])
	if uint64(n) > uint64(len(p)-8) {
		return Base{}, ErrContainer
	}
	f, err := unbindN(p[8:8+n], -1)
	if err != nil || (len(f) != 3 && len(f) != 4) {
		return Base{}, ErrContainer
	}
	b := Base{Trust: TrustMap{}, ICal: p[8+n:]}
	tl, err := decSorted(f[0])
	if err != nil {
		return Base{}, ErrContainer
	}
	for _, e := range tl {
		t, err := unbindN(e, 4)
		if err != nil || !Source(t[3]).valid() {
			return Base{}, ErrContainer
		}
		it := Item{string(t[0]), string(t[1]), string(t[2])}
		if _, dup := b.Trust[it]; dup {
			return Base{}, ErrContainer // one item, two sources: which one applies would be ambiguous
		}
		b.Trust[it] = Source(t[3])
	}
	cl, err := decSorted(f[1])
	if err != nil {
		return Base{}, ErrContainer
	}
	keys := map[string]bool{}
	for _, e := range cl {
		t, err := unbindN(e, 2)
		if err != nil {
			return Base{}, ErrContainer
		}
		k, err := unbindN(t[0], 5)
		if err != nil {
			return Base{}, ErrContainer
		}
		i, err := strconv.Atoi(string(k[4]))
		if err != nil || i < 0 || strconv.Itoa(i) != string(k[4]) {
			return Base{}, ErrContainer
		}
		s := Sidecar{UID: string(k[0]), RecurrenceID: string(k[1]), Property: string(k[2]), Address: string(k[3]), Index: i, Params: map[string][]string{}}
		pl, err := decSorted(t[1])
		if err != nil {
			return Base{}, ErrContainer
		}
		for _, pe := range pl {
			pv, err := unbindN(pe, 2)
			if err != nil || schedulingParams[string(pv[0])] {
				return Base{}, ErrContainer
			}
			if _, dup := s.Params[string(pv[0])]; dup {
				return Base{}, ErrContainer
			}
			vs, err := unbindN(pv[1], -1)
			if err != nil || !paramLineSafe(string(pv[0]), vs) {
				return Base{}, ErrContainer // the header is binary: nothing in it may break a content line
			}
			for _, v := range vs {
				s.Params[string(pv[0])] = append(s.Params[string(pv[0])], string(v))
			}
		}
		if keys[s.Key()] {
			return Base{}, ErrContainer // one attendee, two parameter sets
		}
		keys[s.Key()] = true
		b.Sidecars = append(b.Sidecars, s)
	}
	if _, err := decSorted(f[2]); err != nil {
		return Base{}, ErrContainer
	}
	b.State = f[2]
	if len(f) == 4 {
		if len(f[3]) == 0 || DecodeGuests(f[3], &State{}) != nil {
			return Base{}, ErrContainer
		}
		b.Guests = f[3]
	}
	return b, nil
}

// SplitV2 is raw's v2 skeleton and base. Every item of the base is marked src in its trust map:
// Holder for a holder's own write, otherwise the writer's provenance or Signed(account).
func SplitV2(raw []byte, src Source) ([]byte, Base, error) {
	if !src.valid() {
		return nil, Base{}, fmt.Errorf("skeleton: trust source %q", src)
	}
	cal, err := decode(raw)
	if err != nil {
		return nil, Base{}, err
	}
	skel := stripV2(cal.Component, "")
	sk, err := encode(skel)
	if err != nil {
		return nil, Base{}, err
	}
	b := Base{Trust: TrustMap{}}
	content := &ical.Component{Name: cal.Name, Props: cal.Props, Children: nil}
	for _, c := range cal.Children {
		content.Children = append(content.Children, sealParams(c, &b))
	}
	markAll(cal.Component, src, b.Trust)
	for _, c := range cal.Children {
		markAll(c, src, b.Trust)
	}
	for _, s := range b.Sidecars {
		b.Trust[Item{"", "params", s.Key()}] = src
	}
	if b.ICal, err = encode(content); err != nil {
		return nil, Base{}, err
	}
	return sk, b, nil
}

func stripV2(c *ical.Component, parent string) *ical.Component {
	out := &ical.Component{Name: c.Name, Props: ical.Props{}}
	allow := readableV2[c.Name]
	for name, ps := range c.Props {
		if !allow[name] {
			continue
		}
		for _, p := range ps {
			q := ical.Prop{Name: p.Name, Value: p.Value, Params: ical.Params{}}
			for k, vs := range p.Params {
				// A readable property keeps its parameters (TZID, VALUE), as in v1; an address
				// keeps only the scheduling ones (EE3).
				if !addressProp(name) || schedulingParams[k] {
					q.Params[k] = vs
				}
			}
			out.Props[name] = append(out.Props[name], q)
		}
	}
	for _, ch := range c.Children {
		if skeletonComp(c.Name, ch.Name) {
			out.Children = append(out.Children, stripV2(ch, c.Name))
		}
	}
	return out
}

func decode(raw []byte) (cal *ical.Calendar, err error) {
	if calendar.LongParams(raw) {
		return nil, errors.New("skeleton: iCalendar parameter value too long")
	}
	defer func() {
		if r := recover(); r != nil {
			cal = nil
			err = fmt.Errorf("skeleton: malformed iCalendar: %v", r)
		}
	}()
	cal, err = ical.NewDecoder(bytes.NewReader(raw)).Decode()
	if err != nil {
		return nil, fmt.Errorf("skeleton: %w", err)
	}
	return cal, nil
}

func encode(c *ical.Component) ([]byte, error) {
	if err := paramsLineSafe(c); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	write(&b, c)
	// Whatever is written must read back, as every skeleton reader uses go-ical's decoder.
	if _, err := decode(b.Bytes()); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// paramsLineSafe refuses a parameter name or value in c that write can't put on one content line
// (a line break, a quote), whatever path it came by: write quotes, never escapes.
func paramsLineSafe(c *ical.Component) error {
	for _, ps := range c.Props {
		for _, p := range ps {
			for k, vs := range p.Params {
				if !paramLineSafe(k, toBytes(vs)) {
					return fmt.Errorf("skeleton: parameter %q of %s holds a character a content line cannot", k, p.Name)
				}
			}
		}
	}
	for _, ch := range c.Children {
		if err := paramsLineSafe(ch); err != nil {
			return err
		}
	}
	return nil
}

// write is c as iCalendar text. go-ical's encoder allows only VALARM inside an event, but
// KyCalendar stores any nesting a client sends (RFC 9073 VLOCATION, PARTICIPANT), so the skeleton
// and the merged object are written here: properties in name order, parameters in name order and
// quoted when they hold ':', ';' or ',', lines folded at 75 octets. Values are written as go-ical
// read them, which is still escaped.
func write(b *bytes.Buffer, c *ical.Component) {
	line(b, "BEGIN:"+c.Name)
	names := make([]string, 0, len(c.Props))
	for n := range c.Props {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		for _, p := range c.Props[n] {
			var l strings.Builder
			l.WriteString(n)
			keys := make([]string, 0, len(p.Params))
			for k := range p.Params {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				l.WriteString(";" + k + "=")
				for i, v := range p.Params[k] {
					if i > 0 {
						l.WriteByte(',')
					}
					if strings.ContainsAny(v, ":;,") {
						v = `"` + v + `"`
					}
					l.WriteString(v)
				}
			}
			l.WriteString(":" + p.Value)
			line(b, l.String())
		}
	}
	for _, child := range c.Children {
		write(b, child)
	}
	line(b, "END:"+c.Name)
}

// line writes s folded at 75 octets (RFC 5545 3.1), never inside a UTF-8 character.
func line(b *bytes.Buffer, s string) {
	limit := 75
	for len(s) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if cut == 0 {
			cut = limit // no character starts in reach (invalid UTF-8): cut by byte, never loop
		}
		b.WriteString(s[:cut] + "\r\n ")
		s = s[cut:]
		limit = 74 // the leading space counts
	}
	b.WriteString(s + "\r\n")
}
