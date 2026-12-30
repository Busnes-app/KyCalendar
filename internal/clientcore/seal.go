package clientcore

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/tasks"
	"github.com/emersion/go-ical"
)

// Why an entry isn't sealed.
const (
	RefusedReadOnly Refusal = "read-only" // the account may only read here
	RefusedDue      Refusal = "due"       // the calendar's key must be replaced first
	RefusedNotYours Refusal = "not-yours" // somebody else wrote the entry, or a part of it
	RefusedInvalid  Refusal = "invalid"   // the fields, or the date they are about, don't fit the entry
	RefusedTooLarge Refusal = "too-large" // the entry would pass calendar.MaxObjectSize
)

// SealedEntry is an entry as the server stores it.
type SealedEntry struct{ Skeleton, Sealed []byte }

// SealNewEvent builds an event under uid from a client's fields, as NewEvent does, and seals it. The
// caller makes the uid, so a retry names the same entry.
func (c *Collection) SealNewEvent(uid string, fields []byte, now time.Time) (*SealedEntry, error) {
	raw, err := NewEventAs(uid, fields, now)
	return c.sealNew(uid, raw, err)
}

// SealNewTask is SealNewEvent for a task, which needs a title. A parent is refused, here and in SealEditTask: only
// somebody who sees the whole list can check it.
func (c *Collection) SealNewTask(uid string, fields []byte, now time.Time) (*SealedEntry, error) {
	if f, err := taskFields(fields); err != nil || f.Title == nil {
		return nil, RefusedInvalid
	}
	raw, err := newTaskAs(uid, fields, now)
	return c.sealNew(uid, raw, err)
}

func (c *Collection) sealNew(uid string, raw []byte, err error) (*SealedEntry, error) {
	defer clear(raw)
	if err != nil {
		return nil, unfit(err)
	}
	if !plainUID(uid) {
		return nil, RefusedInvalid
	}
	return c.SealBase(uid, 1, raw, skeleton.Holder, nil, nil)
}

// plainUID reports whether a new entry may be named uid: up to 255 printable ASCII characters that
// iCalendar writes as they are. Another one could come back changed, and the entry would not open.
func plainUID(uid string) bool {
	return uid != "" && len(uid) <= 255 && !strings.ContainsFunc(uid, func(r rune) bool {
		return r <= ' ' || r > '~' || strings.ContainsRune(`\;,`, r)
	})
}

// SealEditEvent opens a served event, applies edit as EditEvent does, and seals the result.
func (c *Collection) SealEditEvent(item PersonalItem, edit []byte, now time.Time) (*SealedEntry, error) {
	return c.sealEdit(item, ical.CompEvent, func(raw []byte) ([]byte, error) { return EditEvent(raw, edit, now) })
}

// SealDeleteOccurrence opens a served event, takes one occurrence out and seals the rest. With
// ErrDeleteWhole nothing is left: the caller deletes the entry.
func (c *Collection) SealDeleteOccurrence(item PersonalItem, recurrenceID string, now time.Time) (*SealedEntry, error) {
	return c.sealEdit(item, ical.CompEvent, func(raw []byte) ([]byte, error) { return DeleteOccurrence(raw, recurrenceID, now) })
}

// SealEditTask opens a served task, applies fields as EditTask does, and seals the result.
func (c *Collection) SealEditTask(item PersonalItem, fields []byte, zone string, now time.Time) (*SealedEntry, error) {
	if _, err := taskFields(fields); err != nil {
		return nil, err
	}
	return c.sealEdit(item, ical.CompToDo, func(raw []byte) ([]byte, error) { return EditTask(raw, fields, zone, now) })
}

// sealEdit applies change to an entry the holder alone wrote: sealing another's text again would
// make it the holder's. What the entry remembers about its messages and guests stays.
func (c *Collection) sealEdit(item PersonalItem, component string, change func(raw []byte) ([]byte, error)) (*SealedEntry, error) {
	if err := c.sealable(); err != nil { // before the change: ErrDeleteWhole tells the caller to write too
		return nil, err
	}
	if item.Component != component {
		return nil, RefusedInvalid
	}
	opened, err := c.OpenItem(item)
	if err != nil {
		return nil, err
	}
	defer opened.Clear()
	if !opened.HolderOnly() {
		return nil, RefusedNotYours
	}
	if opened.LastSeq == math.MaxUint64 {
		return nil, errInput
	}
	raw := bytes.Clone(opened.Merged.ICal)
	defer clear(raw)
	out, err := change(raw)
	defer clear(out)
	if errors.Is(err, ErrDeleteWhole) {
		return nil, ErrDeleteWhole
	}
	if err != nil {
		return nil, unfit(err)
	}
	return c.SealBase(item.UID, opened.LastSeq+1, out, skeleton.Holder, opened.Merged.State, opened.Merged.Guests)
}

// sealable is why nothing may be written here, nil when it may.
func (c *Collection) sealable() error {
	if c.Role == "reader" {
		return RefusedReadOnly
	}
	if !c.Writable() {
		return RefusedDue
	}
	return nil
}

// SealBase splits raw, which came from src, and seals it as part seq of entry uid under the newest
// key, with what the entry remembers about its messages (state) and guests. The caller clears raw.
func (c *Collection) SealBase(uid string, seq uint64, raw []byte, src skeleton.Source, state, guests []byte) (*SealedEntry, error) {
	if err := c.sealable(); err != nil {
		return nil, err
	}
	skel, b, err := skeleton.SplitV2(raw, src)
	if err != nil {
		return nil, err
	}
	b.State, b.Guests = state, guests
	plain, err := skeleton.EncodeBase(b, 0)
	clear(b.ICal)
	if errors.Is(err, skeleton.ErrTooLarge) {
		return nil, RefusedTooLarge
	}
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	part, err := c.Key.SealV2(c.Org, contentkey.PartV2{Kind: contentkey.PartBase, Seq: seq, Provenance: "client"}, uid, plain)
	if err != nil {
		return nil, err
	}
	sealed, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
	if err != nil {
		return nil, err
	}
	return &SealedEntry{Skeleton: skel, Sealed: sealed}, nil
}

// unfit is why the edit engine turned a client's fields down, without its words: they may repeat them.
func unfit(err error) error {
	if errors.Is(err, RefusedTooLarge) {
		return RefusedTooLarge
	}
	return RefusedInvalid
}

func taskFields(raw []byte) (tasks.Fields, error) {
	var f tasks.Fields
	if strictJSON(raw, &f) != nil || f.Parent != nil {
		return f, RefusedInvalid
	}
	return f, nil
}
