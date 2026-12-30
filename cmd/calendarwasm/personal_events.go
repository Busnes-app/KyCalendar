//go:build js && wasm

package main

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/emersion/go-ical"
)

// Event writes from the web editor: clientcore edits and seals them (seal.go), as on the phone.

// sealBaseFrom is Collection.SealBase as the guest operations call it.
func sealBaseFrom(c *clientcore.Collection, uid string, seq uint64, raw []byte, src skeleton.Source, state, guests []byte) (sk, sealed []byte, err error) {
	e, err := c.SealBase(uid, seq, raw, src, state, guests)
	if err != nil {
		return nil, nil, err
	}
	return e.Skeleton, e.Sealed, nil
}

// sealedEntry is a sealed entry as the page takes it. {"delete": true} means nothing is left of it:
// the caller deletes the object.
func sealedEntry(e *clientcore.SealedEntry, err error) (any, error) {
	if errors.Is(err, clientcore.ErrDeleteWhole) {
		return map[string]any{"delete": true}, nil
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"skeleton": string(e.Skeleton), "sealed": copyOut(e.Sealed)}, nil
}

// newItemInputs is personalInputs for an entry the server doesn't have yet.
func newItemInputs(in [][]byte, component string) (*clientcore.Collection, personalItem, error) {
	collection, item, err := personalInputs(in)
	if err != nil || item.Component != component || len(item.Sealed) != 0 || item.Skeleton != "" {
		return nil, item, errInput
	}
	return collection, item, nil
}

// newPersonalEvent builds a new event under the caller's draft UID, so a retry names the same
// object: in[2] is the editor's fields (calendar.EventFields).
func newPersonalEvent(in [][]byte) (any, error) {
	collection, item, err := newItemInputs(in, ical.CompEvent)
	if err != nil {
		return nil, err
	}
	return sealedEntry(collection.SealNewEvent(item.UID, in[2], time.Now()))
}

// newEventObject is the event of the editor's fields under uid, for the guest operations.
func newEventObject(uid string, fields []byte) ([]byte, error) {
	return clientcore.NewEventAs(uid, fields, time.Now())
}

// editPersonalEvent: in[2] is clientcore.EventEdit.
func editPersonalEvent(in [][]byte) (any, error) {
	collection, item, err := personalInputs(in)
	if err != nil {
		return nil, err
	}
	return sealedEntry(collection.SealEditEvent(item, in[2], time.Now()))
}

// deletePersonalOccurrence: in[2] is the occurrence's RECURRENCE-ID key.
func deletePersonalOccurrence(in [][]byte) (any, error) {
	collection, item, err := personalInputs(in)
	if err != nil {
		return nil, err
	}
	return sealedEntry(collection.SealDeleteOccurrence(item, string(in[2]), time.Now()))
}

// nameable reports whether name can be a calendar's.
func nameable(name string) bool {
	return strings.TrimSpace(name) != "" && len(name) <= 255 && !strings.ContainsAny(name, "\r\n\x00")
}

// sealPersonalMetadata seals a new name for a collection the account holds the key of.
func sealPersonalMetadata(in [][]byte) (any, error) {
	var row personalSnapshot
	name := string(in[1])
	if json.Unmarshal(in[0], &row) != nil || !nameable(name) {
		return nil, errInput
	}
	collection, err := activeAccount.OpenCollection(row.ForName())
	if err != nil {
		return nil, err
	}
	defer collection.Wipe()
	if collection.Owner != activeAccount.Account || !collection.Writable() {
		return nil, errInput // only the owner names a calendar, and never under a key that is due
	}
	meta, err := collection.Rename(name)
	if err != nil {
		return nil, err
	}
	return copyOut(meta), nil
}
