//go:build js && wasm

package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"syscall/js"
	"testing"

	"github.com/emersion/go-ical"
)

// imported seals the one item of an .ics file made of these components, for a viewer in zone.
func imported(t *testing.T, collection []byte, zone, components string) personalItem {
	t.Helper()
	rows, skips, refused := importRows(t, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\n"+components+"END:VCALENDAR\r\n", zone, "")
	if refused != "" || len(skips) != 0 || len(rows) != 1 {
		t.Fatalf("%d rows, skipped %v, refused %q", len(rows), skips, refused)
	}
	item := personalItem{UID: rows[0].UID, Component: rows[0].Component, Zone: zone}
	i, _ := json.Marshal(item)
	out, err := sealImportedObject([][]byte{collection, i, []byte(rows[0].ICS)})
	if err != nil {
		t.Fatal(err)
	}
	item.Skeleton = out.(map[string]any)["skeleton"].(string)
	item.Sealed = wasmBytes(t, out.(map[string]any)["sealed"].(js.Value))
	return item
}

func occurrences(t *testing.T, item personalItem) []map[string]any {
	t.Helper()
	// 14 to 18 December 2026.
	out, err := expandSkeleton([][]byte{[]byte(item.Skeleton), fmt.Appendf(nil, `{"from_ms":1797206400000,"to_ms":1797552000000,"zone":%q}`, item.Zone)})
	if err != nil {
		t.Fatal(err)
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(out.(string)), &list); err != nil {
		t.Fatal(err)
	}
	return list
}

func allEvents(v map[string]any, title, zone string) string {
	return fmt.Sprintf(`{"fields":{"title":%q,"location":"","description":"","start":%q,"end":%q,"all_day":false,"zone":%q,"repeat":{"freq":%q}},"scope":"all"}`,
		title, v["series_start"], v["series_end"], zone, v["repeat"].(map[string]any)["freq"])
}

// An event without a time zone is at its wall time wherever it is read: the form gets the instant
// the views show, and saving it unchanged moves nothing and keeps every changed occurrence.
func TestFloatingEventIsReadInTheViewersZone(t *testing.T) {
	collection := itemSetup(t)
	const series = "BEGIN:VEVENT\r\nUID:f\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261214T090000\r\nDTEND:20261214T100000\r\nRRULE:FREQ=DAILY;COUNT=4\r\nEXDATE:20261216T090000\r\nSUMMARY:Series\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:f\r\nRECURRENCE-ID:20261215T090000\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261215T110000\r\nDTEND:20261215T120000\r\nSUMMARY:Own\r\nEND:VEVENT\r\n"
	for zone, nine := range map[string]string{"UTC": "2026-12-14T09:00:00Z", "Europe/Berlin": "2026-12-14T08:00:00Z", "America/New_York": "2026-12-14T14:00:00Z"} {
		item := imported(t, collection, zone, series)
		v, err := readItem(t, collection, item)
		if err != nil {
			t.Fatal(err)
		}
		if v["series_start"] != nine || v["alone"] != false {
			t.Errorf("%s: series starts %v, want %s (%v)", zone, v["series_start"], nine, v["alone"])
		}
		own := v["overrides"].(map[string]any)["20261215T090000"].(map[string]any)
		shown := occurrences(t, item)
		if len(shown) != 3 || js.Global().Get("Date").New(own["start"].(string)).Call("getTime").Float() != shown[1]["start_ms"] {
			t.Errorf("%s: the changed occurrence reads %v, shown %v", zone, own, shown)
		}
		item, _, err = eventWrite(t, editPersonalEvent, collection, item, allEvents(v, "Renamed", zone))
		if err != nil {
			t.Fatal(err)
		}
		after, err := readItem(t, collection, item)
		if err != nil {
			t.Fatal(err)
		}
		if after["title"] != "Renamed" || after["series_start"] != nine || after["zone"] != "" || fmt.Sprint(occurrences(t, item)) != fmt.Sprint(shown) {
			t.Errorf("%s: after a new title: %v %v, before %v", zone, after, occurrences(t, item), shown)
		}
	}
}

// Changed occurrences without their series open, and each is edited, deleted and exported.
func TestOccurrenceWithoutItsSeries(t *testing.T) {
	collection := itemSetup(t)
	one := func(day, title string) string {
		return "BEGIN:VEVENT\r\nUID:o\r\nRECURRENCE-ID:202612" + day + "T090000Z\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:202612" + day + "T110000Z\r\nDTEND:202612" + day + "T120000Z\r\nSUMMARY:" + title + "\r\nEND:VEVENT\r\n"
	}
	item := imported(t, collection, "Europe/Berlin", one("15", "First")+one("16", "Second"))
	v, err := readItem(t, collection, item)
	if err != nil {
		t.Fatal(err)
	}
	if v["title"] != "First" || v["alone"] != true || v["editable"] != true || v["series_start"] != "2026-12-15T11:00:00Z" || len(v["overrides"].(map[string]any)) != 2 {
		t.Fatalf("opened: %v", v)
	}
	edit := `{"fields":{"title":"Second, later","location":"","description":"","start":"2026-12-16T13:00:00Z","end":"2026-12-16T14:00:00Z","all_day":false,"zone":"UTC","repeat":{"freq":""}},"scope":"this","recurrence_id":"20261216T090000Z"}`
	if item, _, err = eventWrite(t, editPersonalEvent, collection, item, edit); err != nil {
		t.Fatal(err)
	}
	v, _ = readItem(t, collection, item)
	if own := v["overrides"].(map[string]any)["20261216T090000Z"].(map[string]any); own["title"] != "Second, later" || own["start"] != "2026-12-16T13:00:00Z" {
		t.Fatalf("edited: %v", own)
	}
	if _, err := exportBegin(nil); err != nil {
		t.Fatal(err)
	}
	i, _ := json.Marshal(item)
	out, err := exportItem([][]byte{collection, i})
	if err != nil {
		t.Fatal(err)
	}
	if ics := string(wasmBytes(t, out.(map[string]any)["ics"].(js.Value))); out.(map[string]any)["merged"] != true || strings.Count(ics, "RECURRENCE-ID") != 2 || !strings.Contains(ics, "First") {
		t.Fatalf("exported (merged %v): %s", out.(map[string]any)["merged"], ics)
	}
	exportEnd(nil)
	item, gone, err := eventWrite(t, deletePersonalOccurrence, collection, item, "20261215T090000Z")
	if err != nil || gone {
		t.Fatalf("delete one of two: gone %v, %v", gone, err)
	}
	if v, _ = readItem(t, collection, item); v["title"] != "Second, later" {
		t.Fatalf("after a deletion: %v", v)
	}
	if _, gone, err = eventWrite(t, deletePersonalOccurrence, collection, item, "20261216T090000Z"); err != nil || !gone {
		t.Fatalf("delete the last: gone %v, %v", gone, err)
	}
}

// A task without a time zone is due at the viewer's wall time, and one date of a repeating task
// without the task comes in as a task of its own.
func TestImportedTaskTimes(t *testing.T) {
	collection := itemSetup(t)
	item := imported(t, collection, "Europe/Berlin", "BEGIN:VTODO\r\nUID:t\r\nRECURRENCE-ID:20261214T090000\r\nDTSTAMP:20261201T000000Z\r\nDUE:20261214T090000\r\nSUMMARY:Call\r\nEND:VTODO\r\n")
	v, err := readItem(t, collection, item)
	if err != nil {
		t.Fatal(err)
	}
	if task := v["task"].(map[string]any); v["title"] != "Call" || task["due"] != "2026-12-14T08:00:00Z" {
		t.Fatalf("task: %v", v)
	}
	item, _, err = eventWrite(t, editPersonalTask, collection, item, `{"body":{"title":"Call back"},"zone":"Europe/Berlin"}`)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ = readItem(t, collection, item); v["title"] != "Call back" || v["task"].(map[string]any)["due"] != "2026-12-14T08:00:00Z" {
		t.Fatalf("edited task: %v", v)
	}
}

// A repeating task made in a zone stays at its wall time when the clocks change; the page names
// its zone when it makes one.
func TestNewRepeatingTaskKeepsItsWallTime(t *testing.T) {
	collection := itemSetup(t)
	item, _, err := eventWrite(t, newPersonalTask, collection, personalItem{UID: "r", Component: ical.CompToDo},
		`{"title":"Water","due":"2026-03-28T09:00:00+01:00","rrule":"FREQ=DAILY","zone":"Europe/Berlin"}`)
	if err != nil {
		t.Fatal(err)
	}
	item, _, err = eventWrite(t, editPersonalTask, collection, item, `{"body":{"status":"COMPLETED"},"zone":"Europe/Berlin"}`)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := readItem(t, collection, item); v["task"].(map[string]any)["due"] != "2026-03-29T07:00:00Z" {
		t.Fatalf("next: %v", v["task"])
	}
}
