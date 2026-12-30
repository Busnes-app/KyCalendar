// Package clientcore holds the Calendar client operations that both client adapters call: the
// browser's syscall/js module (cmd/calendarwasm) and the Android gomobile binding (mobile).
// Every operation takes and returns bytes and plain values, so an adapter only copies across its
// own boundary. No server package may import it (cmd/server forbiddenImportPrefixes).
package clientcore

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/tasks"
	"github.com/emersion/go-ical"
	"github.com/google/uuid"
)

// MaxInput bounds every byte argument an adapter passes in.
const MaxInput = calendar.MaxObjectSize

// Bounded reports whether every argument fits MaxInput.
func Bounded(in ...[]byte) bool {
	for _, b := range in {
		if len(b) > MaxInput {
			return false
		}
	}
	return true
}

// GenerateKeyPair makes a fresh Calendar X-Wing key pair and returns its seed and public key.
// The caller owns the seed and must clear it once it is wrapped. The key pair made here keeps
// its own copy of the seed and expanded key inside ky-primitives, which the garbage collector
// frees without clearing.
func GenerateKeyPair() (seed, public []byte, err error) {
	key, err := contentkey.NewKeyPair()
	if err != nil {
		return nil, nil, err
	}
	return key.Seed(), key.PublicKey(), nil
}

// OpenHandoff opens an X-Wing sealed handoff with the key derived from seed.
func OpenHandoff(seed, info, aad, sealed []byte) ([]byte, error) {
	key, err := xwing.FromSeed(seed)
	if err != nil {
		return nil, err
	}
	return xwing.Open(key, info, aad, sealed)
}

// SplitObject splits a holder's iCalendar object into its readable skeleton and the encoded
// base, which the caller seals. The base is plaintext: the caller clears it after sealing.
func SplitObject(raw []byte) (skel, base []byte, err error) {
	skel, b, err := skeleton.SplitV2(raw, skeleton.Holder)
	if err != nil {
		return nil, nil, err
	}
	base, err = skeleton.EncodeBase(b, calendar.MaxObjectSize)
	if err != nil {
		return nil, nil, err
	}
	return skel, base, nil
}

// MaxInstances bounds the occurrences one ExpandSkeleton call returns; a view asks for a month
// or a week, never more.
const MaxInstances = 2000

// MaxWindow bounds the range one ExpandSkeleton call covers.
const MaxWindow = 400 * 24 * time.Hour

// Occurrence is one expanded instance, as the client views lay it out. A timed one carries
// absolute Unix milliseconds; an all-day one carries viewer-local dates (YYYY-MM-DD,
// end exclusive), the same in every zone.
type Occurrence struct {
	UID          string `json:"uid"`
	RecurrenceID string `json:"recurrence_id,omitempty"`
	StartMillis  int64  `json:"start_ms,omitempty"`
	EndMillis    int64  `json:"end_ms,omitempty"`
	AllDay       bool   `json:"all_day"`
	FirstDate    string `json:"first_date,omitempty"`
	EndDate      string `json:"end_date,omitempty"`
	Floating     bool   `json:"floating,omitempty"`
	UnknownZone  bool   `json:"unknown_zone,omitempty"`
	Partial      bool   `json:"partial,omitempty"`
	// Cancelled is an occurrence that was called off.
	Cancelled bool `json:"cancelled,omitempty"`
	// Declined is an occurrence of somebody else's meeting that the viewer said no to.
	Declined bool `json:"declined,omitempty"`
}

// ExpandSkeleton expands a readable skeleton's events over [from, to) for a viewer in zone
// (an IANA name) and returns them as JSON, sorted by start. It reads only what the skeleton
// already shows (EE3): times, rules and their exceptions, never content. A range longer than
// MaxWindow, an unknown zone, or more than MaxInstances occurrences is an error.
//
// self is the viewer's own address (UnlockedAccount.Address), which Declined needs; without it no
// occurrence is reported as declined. An address that isn't one is an error.
func ExpandSkeleton(skel []byte, from, to time.Time, zone string, self itip.Address) ([]byte, error) {
	if self != "" {
		a, ok := itip.ParseAddress(string(self))
		if !ok {
			return nil, errors.New("clientcore: bad address")
		}
		self = a
	}
	if !to.After(from) || to.Sub(from) > MaxWindow {
		return nil, errors.New("clientcore: bad range")
	}
	viewer, err := time.LoadLocation(zone)
	if err != nil || zone == "" || zone == "Local" {
		return nil, errors.New("clientcore: unknown zone")
	}
	cal, err := decodeCalendar(skel)
	if err != nil {
		return nil, err
	}
	if itip.Mark(cal) {
		return []byte("[]"), nil // what stays of a meeting that ended is no event to show
	}
	insts, err := calendar.Expand(cal, from, to, viewer, MaxInstances)
	if err != nil {
		return nil, err
	}
	org, _ := itip.Organizer(cal)
	invited := self != "" && org != "" && org != self
	out := make([]Occurrence, 0, len(insts))
	for _, in := range insts {
		o := Occurrence{
			UID: in.UID, RecurrenceID: in.RecurrenceID, AllDay: in.AllDay,
			Floating: in.Floating, UnknownZone: in.UnknownZone, Partial: in.Partial,
			Declined: invited && itip.AnswerOf(in.Event, self) == "DECLINED",
		}
		if p := in.Event.Props.Get(ical.PropStatus); p != nil {
			o.Cancelled = strings.EqualFold(p.Value, "CANCELLED")
		}
		if in.AllDay {
			o.FirstDate = in.Start.In(viewer).Format(time.DateOnly)
			o.EndDate = in.End.In(viewer).Format(time.DateOnly)
		} else {
			o.StartMillis, o.EndMillis = in.Start.UnixMilli(), in.End.UnixMilli()
		}
		out = append(out, o)
	}
	return json.Marshal(out)
}

// decodeCalendar decodes iCalendar bytes from outside. A parameter value over
// calendar.MaxParamValue is refused first: go-ical builds parameter values a byte at a time, so
// decoding one is quadratic in its length.
func decodeCalendar(raw []byte) (*ical.Calendar, error) {
	if calendar.LongParams(raw) {
		return nil, errors.New("clientcore: parameter value too long")
	}
	return ical.NewDecoder(bytes.NewReader(raw)).Decode()
}

// EventEdit is one edit from a client editor: the fields, and for a recurring event whether it
// changes every occurrence ("all") or one ("this", naming its RecurrenceID).
type EventEdit struct {
	Fields       calendar.EventFields `json:"fields"`
	Scope        string               `json:"scope"`
	RecurrenceID string               `json:"recurrence_id,omitempty"`
}

// NewEvent builds a new event object from a client's fields (validated by the same rules as the
// REST API) under a fresh UID, and returns its iCalendar bytes. The caller splits and seals it.
func NewEvent(fields []byte, now time.Time) ([]byte, error) {
	return NewEventAs(uuid.NewString(), fields, now)
}

// NewEventAs is NewEvent under the caller's uid.
func NewEventAs(uid string, fields []byte, now time.Time) ([]byte, error) {
	var f calendar.EventFields
	if err := strictJSON(fields, &f); err != nil {
		return nil, err
	}
	in, err := calendar.ParseEventInput(f, false)
	if err != nil {
		return nil, err
	}
	return encode(calendar.NewEvent(uid, in, now))
}

// EditEvent applies a client's edit to an event object (the holder's plaintext iCalendar) and
// returns the edited object.
func EditEvent(raw, edit []byte, now time.Time) ([]byte, error) {
	var e EventEdit
	if err := strictJSON(edit, &e); err != nil {
		return nil, err
	}
	in, err := calendar.ParseEventInput(e.Fields, true)
	if err != nil {
		return nil, err
	}
	cal, err := decodeCalendar(raw)
	if err != nil {
		return nil, err
	}
	switch e.Scope {
	case "", "all":
		err = calendar.EditAll(cal, in, now)
	case "this":
		err = calendar.EditOne(cal, e.RecurrenceID, in, now)
	default:
		return nil, errors.New("clientcore: scope must be this or all")
	}
	if err != nil {
		return nil, err
	}
	return encode(cal)
}

// ErrDeleteWhole means the occurrence was the only one the object holds: delete the object.
var ErrDeleteWhole = calendar.ErrLastOccurrence

// DeleteOccurrence removes one occurrence of a recurring event object and returns the edited
// object, or ErrDeleteWhole when no other occurrence remains.
func DeleteOccurrence(raw []byte, recurrenceID string, now time.Time) ([]byte, error) {
	cal, err := decodeCalendar(raw)
	if err != nil {
		return nil, err
	}
	if err := calendar.DeleteOne(cal, recurrenceID, now); err != nil {
		return nil, err
	}
	return encode(cal)
}

// strictJSON decodes one JSON value with no unknown fields and nothing after it.
func strictJSON(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	// Anything after the value, even a stray "}" or "]" that More would not report, refuses it.
	var extra json.RawMessage
	if err := d.Decode(&extra); err != io.EOF {
		return errors.New("clientcore: trailing data")
	}
	return nil
}

func encode(cal *ical.Calendar) ([]byte, error) {
	var buf bytes.Buffer
	if err := ical.NewEncoder(&buf).Encode(cal); err != nil {
		clear(buf.Bytes())
		return nil, err
	}
	if buf.Len() > calendar.MaxObjectSize {
		clear(buf.Bytes())
		return nil, RefusedTooLarge
	}
	return buf.Bytes(), nil
}

// NewTask builds a new task object from a client's fields (validated by tasks.ParsePatch, the
// REST API's own rule) under a fresh UID, and returns its iCalendar bytes. A parent is checked
// against the task list by the server, which holds it.
func NewTask(fields []byte, now time.Time) ([]byte, error) {
	return newTaskAs(uuid.NewString(), fields, now)
}

func newTaskAs(uid string, fields []byte, now time.Time) ([]byte, error) {
	var f tasks.Fields
	if err := strictJSON(fields, &f); err != nil {
		return nil, err
	}
	p, err := tasks.ParsePatch(f)
	if err != nil {
		return nil, err
	}
	cal, err := tasks.New(uid, p, "", "", now)
	if err != nil {
		return nil, err
	}
	return encode(cal)
}

// EditTask applies a client's fields to a task object (the holder's plaintext iCalendar) for a
// viewer in zone (an IANA name; dates without one are read there) and returns the edited object.
func EditTask(raw, fields []byte, zone string, now time.Time) ([]byte, error) {
	var f tasks.Fields
	if err := strictJSON(fields, &f); err != nil {
		return nil, err
	}
	p, err := tasks.ParsePatch(f)
	if err != nil {
		return nil, err
	}
	viewer, ok := tasks.ZoneNamed(zone)
	if !ok || zone == "" {
		return nil, errors.New("clientcore: unknown zone")
	}
	if p.Zone == nil {
		p.Zone = viewer
	}
	cal, err := decodeCalendar(raw)
	if err != nil {
		return nil, err
	}
	if _, err := tasks.Apply(cal, p, now, viewer); err != nil {
		return nil, err
	}
	return encode(cal)
}
