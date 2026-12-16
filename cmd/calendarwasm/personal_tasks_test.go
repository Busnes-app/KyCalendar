//go:build js && wasm

package main

import (
	"strings"
	"testing"

	"github.com/emersion/go-ical"
)

// The Tasks page's create, edit and complete run the Tasks API's rules on sealed items.
func TestPersonalTaskEditing(t *testing.T) {
	collection := itemSetup(t)
	item, _, err := eventWrite(t, newPersonalTask, collection, personalItem{UID: "task-1", Component: ical.CompToDo},
		`{"title":"MARKER water plants","notes":"MARKER notes","due":"2026-12-14","priority":1,"tags":["home"],"rrule":"FREQ=WEEKLY"}`)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(item.Skeleton, "MARKER") || !strings.Contains(item.Skeleton, "UID:task-1") {
		t.Fatalf("skeleton: %s", item.Skeleton)
	}
	v, err := readItem(t, collection, item)
	task, _ := v["task"].(map[string]any)
	if err != nil || v["title"] != "MARKER water plants" || v["editable"] != true || task["due"] != "2026-12-14" || task["status"] != "NEEDS-ACTION" ||
		task["priority"] != 1 || task["rrule"] != "FREQ=WEEKLY" || task["tags"].([]any)[0] != "home" {
		t.Fatalf("read back: %v %v", v, err)
	}
	// Completing a repeating task moves it to its next date, as the server does.
	if item, _, err = eventWrite(t, editPersonalTask, collection, item, `{"body":{"status":"COMPLETED"},"zone":"UTC"}`); err != nil {
		t.Fatal(err)
	}
	if v, _ = readItem(t, collection, item); v["task"].(map[string]any)["due"] != "2026-12-21" || v["task"].(map[string]any)["status"] != "NEEDS-ACTION" {
		t.Fatalf("completed: %v", v)
	}
	// The server's refusals hold here too, and a hosted body never names a parent.
	for name, call := range map[string]func() error{
		"no title": func() error {
			_, _, err := eventWrite(t, newPersonalTask, collection, personalItem{UID: "t2", Component: ical.CompToDo}, `{"notes":"x"}`)
			return err
		},
		"hourly": func() error {
			_, _, err := eventWrite(t, editPersonalTask, collection, item, `{"body":{"rrule":"FREQ=HOURLY"},"zone":"UTC"}`)
			return err
		},
		"parent": func() error {
			_, _, err := eventWrite(t, editPersonalTask, collection, item, `{"body":{"parent":"x"},"zone":"UTC"}`)
			return err
		},
		"unknown": func() error {
			_, _, err := eventWrite(t, editPersonalTask, collection, item, `{"body":{"files":[]},"zone":"UTC"}`)
			return err
		},
		"local zone": func() error {
			_, _, err := eventWrite(t, editPersonalTask, collection, item, `{"body":{},"zone":"Local"}`)
			return err
		},
		"no zone": func() error {
			_, _, err := eventWrite(t, editPersonalTask, collection, item, `{"body":{"title":"y"}}`)
			return err
		},
		"trailing": func() error {
			_, _, err := eventWrite(t, newPersonalTask, collection, personalItem{UID: "t4", Component: ical.CompToDo}, `{"title":"x"}{}`)
			return err
		},
		"create with files": func() error {
			_, _, err := eventWrite(t, newPersonalTask, collection, personalItem{UID: "t6", Component: ical.CompToDo}, `{"title":"x","files":[]}`)
			return err
		},
		"create with parent": func() error {
			_, _, err := eventWrite(t, newPersonalTask, collection, personalItem{UID: "t5", Component: ical.CompToDo}, `{"title":"x","parent":"p"}`)
			return err
		},
		"an event": func() error {
			_, _, err := eventWrite(t, newPersonalTask, collection, personalItem{UID: "t3", Component: ical.CompEvent}, `{"title":"x"}`)
			return err
		},
		"event as task": func() error {
			_, _, err := eventWrite(t, editPersonalTask, collection, personalItem{UID: item.UID, Component: ical.CompEvent, Skeleton: item.Skeleton, Sealed: item.Sealed}, `{"body":{},"zone":"UTC"}`)
			return err
		},
	} {
		if call() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
