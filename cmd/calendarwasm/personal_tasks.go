//go:build js && wasm

package main

import (
	"encoding/json"
	"time"

	"github.com/emersion/go-ical"
)

// Task writes from the web Tasks page: clientcore edits and seals them (seal.go), as on the phone.

// newPersonalTask builds a task under the caller's draft UID (so a retried create cannot add it
// twice): in[2] is a tasks.Fields with a title.
func newPersonalTask(in [][]byte) (any, error) {
	collection, item, err := newItemInputs(in, ical.CompToDo)
	if err != nil {
		return nil, err
	}
	return sealedEntry(collection.SealNewTask(item.UID, in[2], time.Now()))
}

// editPersonalTask: in[2] is {"body": tasks.Fields, "zone": the viewer's IANA zone}, the zone a
// repeating task moves on from and that date-times are written in when the body names none.
func editPersonalTask(in [][]byte) (any, error) {
	var req struct {
		Body json.RawMessage `json:"body"`
		Zone string          `json:"zone"`
	}
	if json.Unmarshal(in[2], &req) != nil {
		return nil, errInput
	}
	defer clear(req.Body)
	collection, item, err := personalInputs(in)
	if err != nil {
		return nil, err
	}
	return sealedEntry(collection.SealEditTask(item, req.Body, req.Zone, time.Now()))
}
