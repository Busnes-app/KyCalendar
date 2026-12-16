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
	"time"

	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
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
	var f calendar.EventFields
	if err := strictJSON(fields, &f); err != nil {
		return nil, err
	}
	in, err := calendar.ParseEventInput(f, false)
	if err != nil {
		return nil, err
	}
	return encode(calendar.NewEvent(uuid.NewString(), in, now))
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
	// Refused before decoding: go-ical decodes a parameter value in time quadratic in its length.
	if calendar.LongParams(raw) {
		return nil, errors.New("clientcore: parameter value too long")
	}
	cal, err := ical.NewDecoder(bytes.NewReader(raw)).Decode()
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
	// Refused before decoding: go-ical decodes a parameter value in time quadratic in its length.
	if calendar.LongParams(raw) {
		return nil, errors.New("clientcore: parameter value too long")
	}
	cal, err := ical.NewDecoder(bytes.NewReader(raw)).Decode()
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
		return nil, err
	}
	if buf.Len() > calendar.MaxObjectSize {
		return nil, errors.New("clientcore: object too large")
	}
	return buf.Bytes(), nil
}
