//go:build js && wasm

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/emersion/go-ical"
)

// Event writes from the web editor run the client core's edit engine (the server's own rules)
// on the opened object and seal the result as one new holder base under the collection key.

// sealEvent splits raw, the holder's own, and seals its base as part seq, keeping what the opened item
// it replaces remembers about its messages and guests (nil for a new one).
func sealEvent(c *clientcore.Collection, uid string, seq uint64, raw []byte, replaces *clientcore.OpenedItem) (map[string]any, error) {
	var state, guests []byte
	if replaces != nil {
		state, guests = replaces.Merged.State, replaces.Merged.Guests
	}
	sk, sealed, err := sealBaseFrom(c, uid, seq, raw, skeleton.Holder, state, guests)
	if err != nil {
		return nil, err
	}
	return map[string]any{"skeleton": string(sk), "sealed": copyOut(sealed)}, nil
}

// sealBaseFrom splits raw, which came from src, and seals its base as part seq.
func sealBaseFrom(c *clientcore.Collection, uid string, seq uint64, raw []byte, src skeleton.Source, state, guests []byte) (sk, sealed []byte, err error) {
	if !c.Writable() {
		return nil, nil, errInput
	}
	sk, b, err := skeleton.SplitV2(raw, src)
	if err != nil {
		return nil, nil, err
	}
	b.State, b.Guests = state, guests
	plain, err := skeleton.EncodeBase(b, 0)
	if err != nil {
		return nil, nil, err
	}
	defer clear(plain)
	clear(b.ICal)
	part, err := c.Key.SealV2(c.Org, contentkey.PartV2{Kind: contentkey.PartBase, Seq: seq, Provenance: "client"}, uid, plain)
	if err != nil {
		return nil, nil, err
	}
	sealed, err = contentkey.EncodePartsV2([]contentkey.PartV2{part})
	return sk, sealed, err
}

// newPersonalEvent builds a new event under the caller's draft UID, so a retry names the same
// object: in[2] is the editor's fields (calendar.EventFields).
func newPersonalEvent(in [][]byte) (any, error) {
	collection, item, err := personalInputs(in)
	if err != nil || item.Component != ical.CompEvent || len(item.Sealed) != 0 || item.Skeleton != "" || len(item.UID) > 255 || strings.ContainsAny(item.UID, "\r\n") {
		return nil, errInput
	}
	raw, err := newEventObject(item.UID, in[2])
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	return sealEvent(collection, item.UID, 1, raw, nil)
}

func newEventObject(uid string, fields []byte) ([]byte, error) {
	var f calendar.EventFields
	d := json.NewDecoder(bytes.NewReader(fields))
	d.DisallowUnknownFields()
	if d.Decode(&f) != nil || d.Decode(&json.RawMessage{}) != io.EOF {
		return nil, errInput
	}
	ev, err := calendar.ParseEventInput(f, false)
	if err != nil {
		return nil, errInput
	}
	var raw bytes.Buffer
	if err := ical.NewEncoder(&raw).Encode(calendar.NewEvent(uid, ev, time.Now())); err != nil {
		return nil, err
	}
	return raw.Bytes(), nil
}

// editOpened applies change to an opened event the holder alone wrote. A deletion of its last
// occurrence comes back as {"delete": true}: the caller deletes the object.
func editOpened(in [][]byte, component string, change func(raw []byte) ([]byte, error)) (any, error) {
	collection, item, err := personalInputs(in)
	if err != nil || item.Component != component {
		return nil, errInput
	}
	opened, err := collection.OpenItem(item)
	if err != nil {
		return nil, err
	}
	defer opened.Clear()
	if !opened.HolderOnly() || opened.LastSeq == ^uint64(0) {
		return nil, errInput
	}
	raw := bytes.Clone(opened.Merged.ICal)
	defer clear(raw)
	out, err := change(raw)
	if errors.Is(err, clientcore.ErrDeleteWhole) {
		return map[string]any{"delete": true}, nil
	}
	if err != nil {
		return nil, errInput
	}
	defer clear(out)
	if len(out) > calendar.MaxObjectSize {
		return nil, errInput
	}
	return sealEvent(collection, item.UID, opened.LastSeq+1, out, opened)
}

// editPersonalEvent: in[2] is clientcore.EventEdit.
func editPersonalEvent(in [][]byte) (any, error) {
	return editOpened(in, ical.CompEvent, func(raw []byte) ([]byte, error) { return clientcore.EditEvent(raw, in[2], time.Now()) })
}

// deletePersonalOccurrence: in[2] is the occurrence's RECURRENCE-ID key.
func deletePersonalOccurrence(in [][]byte) (any, error) {
	return editOpened(in, ical.CompEvent, func(raw []byte) ([]byte, error) { return clientcore.DeleteOccurrence(raw, string(in[2]), time.Now()) })
}

// sealPersonalMetadata seals a new name for a collection the account holds the key of.
func sealPersonalMetadata(in [][]byte) (any, error) {
	var row personalSnapshot
	name := string(in[1])
	if json.Unmarshal(in[0], &row) != nil || strings.TrimSpace(name) == "" || len(name) > 255 || strings.ContainsAny(name, "\r\n\x00") {
		return nil, errInput
	}
	collection, err := activeAccount.OpenCollection(row)
	if err != nil {
		return nil, err
	}
	if collection.Owner != activeAccount.Account || !collection.Writable() {
		return nil, errInput // only the owner names a calendar, and never under a key that is due
	}
	// The description stays as it was (a subscription's marker among others).
	_, description, err := collection.Metadata()
	if err != nil {
		return nil, err
	}
	meta, err := collection.Key.SealCalendarMeta(collection.Org, name, description)
	if err != nil {
		return nil, err
	}
	return copyOut(meta), nil
}
