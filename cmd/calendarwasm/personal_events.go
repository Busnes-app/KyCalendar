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

// sealEvent splits raw and seals its base as part seq, keeping the scheduling state.
func sealEvent(c *clientcore.Collection, uid string, seq uint64, raw, state []byte) (any, error) {
	if !c.Writable() {
		return nil, errInput
	}
	sk, b, err := skeleton.SplitV2(raw, skeleton.Holder)
	if err != nil {
		return nil, err
	}
	b.State = state
	plain, err := skeleton.EncodeBase(b, 0)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	clear(b.ICal)
	part, err := c.Key.SealV2(c.Org, contentkey.PartV2{Kind: contentkey.PartBase, Seq: seq, Provenance: "client"}, uid, plain)
	if err != nil {
		return nil, err
	}
	wire, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
	if err != nil {
		return nil, err
	}
	return map[string]any{"skeleton": string(sk), "sealed": copyOut(wire)}, nil
}

// newPersonalEvent builds a new event under the caller's draft UID, so a retry names the same
// object: in[2] is the editor's fields (calendar.EventFields).
func newPersonalEvent(in [][]byte) (any, error) {
	collection, item, err := personalInputs(in)
	if err != nil || item.Component != ical.CompEvent || len(item.Sealed) != 0 || item.Skeleton != "" || len(item.UID) > 255 || strings.ContainsAny(item.UID, "\r\n") {
		return nil, errInput
	}
	var f calendar.EventFields
	d := json.NewDecoder(bytes.NewReader(in[2]))
	d.DisallowUnknownFields()
	if d.Decode(&f) != nil || d.Decode(&json.RawMessage{}) != io.EOF {
		return nil, errInput
	}
	ev, err := calendar.ParseEventInput(f, false)
	if err != nil {
		return nil, errInput
	}
	var raw bytes.Buffer
	if err := ical.NewEncoder(&raw).Encode(calendar.NewEvent(item.UID, ev, time.Now())); err != nil {
		return nil, err
	}
	defer clear(raw.Bytes())
	return sealEvent(collection, item.UID, 1, raw.Bytes(), nil)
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
	return sealEvent(collection, item.UID, opened.LastSeq+1, out, opened.Merged.State)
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
	if collection.Owner != activeAccount.Account {
		return nil, errInput // only the owner names a calendar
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
