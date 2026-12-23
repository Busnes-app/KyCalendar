//go:build js && wasm

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/tasks"
	"github.com/emersion/go-ical"
)

// Task writes from the web Tasks page run the Tasks API's own rules (tasks.ParsePatch, tasks.New,
// and clientcore.EditTask, which the Android client shares) on the opened object and seal the
// result like an event edit. Subtasks need the parent checks the server makes across a list, so
// a hosted change never names a parent.

func taskFields(raw []byte) (tasks.Fields, error) {
	var f tasks.Fields
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&f) != nil || d.Decode(&json.RawMessage{}) != io.EOF || f.Parent != nil {
		return f, errInput
	}
	return f, nil
}

// newPersonalTask builds a task under the caller's draft UID (so a retried create cannot add it
// twice): in[2] is a tasks.Fields with a title.
func newPersonalTask(in [][]byte) (any, error) {
	collection, item, err := personalInputs(in)
	if err != nil || item.Component != ical.CompToDo || len(item.Sealed) != 0 || item.Skeleton != "" || len(item.UID) > 255 || strings.ContainsAny(item.UID, "\r\n") {
		return nil, errInput
	}
	f, err := taskFields(in[2])
	if err != nil {
		return nil, err
	}
	p, err := tasks.ParsePatch(f)
	if err != nil || p.Title == nil {
		return nil, errInput
	}
	cal, err := tasks.New(item.UID, p, "", "", time.Now())
	if err != nil {
		return nil, errInput
	}
	var raw bytes.Buffer
	if err := ical.NewEncoder(&raw).Encode(cal); err != nil {
		return nil, err
	}
	defer clear(raw.Bytes())
	if raw.Len() > calendar.MaxObjectSize {
		return nil, errInput
	}
	return sealEvent(collection, item.UID, 1, raw.Bytes(), nil)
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
	if _, err := taskFields(req.Body); err != nil {
		return nil, err
	}
	return editOpened(in, ical.CompToDo, func(raw []byte) ([]byte, error) {
		return clientcore.EditTask(raw, req.Body, req.Zone, time.Now())
	})
}
