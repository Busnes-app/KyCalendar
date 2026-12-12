// Package calexport writes a calendar's stored objects as one iCalendar file, for kycalendar
// export-org and a member's own export (tenancy spec, Export).
package calexport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// ErrSealed is an export of sealed content with no credential to open it: a skeleton is not an
// export.
var ErrSealed = errors.New("calexport: the calendar holds sealed content, which this export cannot open")

// CalendarICS is one VCALENDAR holding every stored object of calendar calID, each time zone
// once, how many objects it holds, and the objects it could not merge: those that do not parse or
// that go-ical cannot write back. A caller hands those over as stored, so an export is never short.
func CalendarICS(ctx context.Context, st store.Store, calID string) (body []byte, items int, unmerged []*store.CalendarObject, err error) {
	objs, err := st.Calendars().ListObjects(ctx, calID)
	if err != nil {
		return nil, 0, nil, err
	}
	// The server never opens sealed objects; refuse rather than exporting a readable skeleton.
	for _, o := range objs {
		if o.Sealed != nil {
			return nil, 0, nil, ErrSealed
		}
	}
	return MergeICS(objs)
}

// MergeICS is CalendarICS over objects already read, whose Data is plain iCalendar.
func MergeICS(objs []*store.CalendarObject) (body []byte, items int, unmerged []*store.CalendarObject, err error) {
	out := ical.NewCalendar()
	out.Props.SetText(ical.PropVersion, "2.0")
	out.Props.SetText(ical.PropProductID, "-//Busnes-app//KyCalendar export//EN")
	zones := map[string][]byte{} // TZID -> the encoded VTIMEZONE written under it
	for _, o := range objs {
		cal, err := decodeICalSafe(o.Data)
		if err == nil {
			err = ical.NewEncoder(io.Discard).Encode(cal) // what is merged must write back
		}
		if err != nil {
			unmerged = append(unmerged, o)
			continue
		}
		renamed := map[string]string{}
		var comps []*ical.Component
		for _, child := range cal.Children {
			if child.Name != ical.CompTimezone {
				comps = append(comps, child)
				continue
			}
			id, _ := child.Props.Text(ical.PropTimezoneID)
			body, err := zoneBytes(child)
			if err != nil {
				return nil, 0, nil, err // the whole object encoded, so its zone does too
			}
			// One TZID may name different rules in different objects (Outlook's "Customized Time
			// Zone"): only an identical definition is shared; another gets a TZID of its own.
			name := id
			for n := 2; zones[name] != nil && !bytes.Equal(zones[name], body); n++ {
				name = fmt.Sprintf("%s (%d)", id, n)
			}
			if name != id {
				renamed[id] = name // set before sharing, so a reused renamed zone is still pointed at
			}
			if zones[name] != nil {
				continue // this exact definition is already written under name
			}
			child.Props.SetText(ical.PropTimezoneID, name)
			zones[name] = body
			out.Children = append(out.Children, child)
		}
		for _, c := range comps {
			renameTZID(c, renamed)
		}
		out.Children = append(out.Children, comps...)
		items++
	}
	var b bytes.Buffer
	if len(out.Children) == 0 {
		// go-ical refuses a calendar with no components; an empty calendar is still exported.
		b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Busnes-app//KyCalendar export//EN\r\nEND:VCALENDAR\r\n")
		return b.Bytes(), items, unmerged, nil
	}
	if err := ical.NewEncoder(&b).Encode(out); err != nil {
		return nil, 0, nil, err
	}
	return b.Bytes(), items, unmerged, nil
}

// MemoryHooks lets a caller account for and bound working-set memory during MergeICSStream before
// allocations occur. Returning an error from Reserve aborts the merge immediately.
type MemoryHooks struct {
	Reserve func(n int64) error
	Release func(n int64)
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
func MergeICSStream(objs []*store.CalendarObject, w io.Writer, hooks MemoryHooks) (items int, unmergedNames []string, err error) {
	reserve := hooks.Reserve
	if reserve == nil {
		reserve = func(int64) error { return nil }
	}
	release := hooks.Release
	if release == nil {
		release = func(int64) {}
	}

	zones := map[string][]byte{}
	var zonesMem int64
	defer func() {
		zones = nil
		if zonesMem > 0 {
			release(zonesMem)
			zonesMem = 0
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
			name := id
			for n := 2; zones[name] != nil && !bytes.Equal(zones[name], body); n++ {
				name = fmt.Sprintf("%s (%d)", id, n)
			}
			if name != id {
				renamed[id] = name
			}
			if zones[name] != nil {
				release(zMem)
				continue
			}
			nameMem := int64(len(name))
			if err := reserve(nameMem); err != nil {
				release(zMem)
				cal = nil
				release(parseMem)
				return 0, nil, err
			}
			child.Props.SetText(ical.PropTimezoneID, name)
			zones[name] = body
			zonesMem += zMem + nameMem
			toEmit = append(toEmit, child)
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
			sw := &stripCalendarWrapperWriter{w: w}
			tmpCal := &ical.Calendar{Component: &ical.Component{
				Name: ical.CompCalendar,
				Props: ical.Props{
					ical.PropVersion:   {{Name: ical.PropVersion, Value: "2.0"}},
					ical.PropProductID: {{Name: ical.PropProductID, Value: "-//Busnes-app//KyCalendar export//EN"}},
				},
				Children: toEmit,
			}}
			if err := ical.NewEncoder(sw).Encode(tmpCal); err != nil {
				cal = nil
				release(parseMem)
				return 0, nil, err
			}
			if err := sw.Finish(); err != nil {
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
