//go:build js && wasm

package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"syscall/js"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/emersion/go-ical"
)

// eventWrite runs one of the editor's operations and returns the stored item it would PUT,
// or delete=true.
func eventWrite(t *testing.T, op func([][]byte) (any, error), collection []byte, item personalItem, arg string) (personalItem, bool, error) {
	t.Helper()
	i, _ := json.Marshal(item)
	out, err := op([][]byte{collection, i, []byte(arg)})
	if err != nil {
		return item, false, err
	}
	w := out.(map[string]any)
	if w["delete"] == true {
		return item, true, nil
	}
	item.Skeleton = w["skeleton"].(string)
	item.Sealed = wasmBytes(t, w["sealed"].(js.Value))
	return item, false, nil
}

// The web editor's create, edit, occurrence delete and rename run on sealed items: content never
// enters the skeleton, the form reads the series back, and the last occurrence deletes the object.
func TestPersonalEventEditing(t *testing.T) {
	collection := itemSetup(t)
	fields := `{"title":"MARKER standup","location":"MARKER room","description":"MARKER notes","start":"2026-12-14T09:00:00Z","end":"2026-12-14T09:15:00Z","all_day":false,"zone":"Europe/London","repeat":{"freq":"daily"}}`
	item, _, err := eventWrite(t, newPersonalEvent, collection, personalItem{UID: "draft-1", Component: ical.CompEvent}, fields)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(item.Skeleton, "MARKER") || !strings.Contains(item.Skeleton, "UID:draft-1") || !strings.Contains(item.Skeleton, "RRULE:FREQ=DAILY") {
		t.Fatalf("skeleton: %s", item.Skeleton)
	}
	v, err := readItem(t, collection, item)
	if err != nil || v["title"] != "MARKER standup" || v["location"] != "MARKER room" || v["editable"] != true || v["zone"] != "Europe/London" ||
		v["series_start"] != "2026-12-14T09:00:00Z" || v["series_end"] != "2026-12-14T09:15:00Z" || v["all_day"] != false ||
		v["repeat"].(map[string]any)["freq"] != "daily" {
		t.Fatalf("read back: %v %v", v, err)
	}
	// Move the whole series an hour later and rename it.
	edit := `{"fields":{"title":"MARKER moved","location":"","description":"","start":"2026-12-14T10:00:00Z","end":"2026-12-14T10:15:00Z","all_day":false,"zone":"Europe/London","repeat":{"freq":"custom"}},"scope":"all"}`
	if item, _, err = eventWrite(t, editPersonalEvent, collection, item, edit); err != nil {
		t.Fatal("edit", err)
	}
	parts, _ := contentkey.DecodePartsV2(item.Sealed)
	if len(parts) != 1 || parts[0].Seq != 2 || parts[0].Kind != contentkey.PartBase {
		t.Fatalf("edit parts: %+v", parts)
	}
	if v, err = readItem(t, collection, item); err != nil || v["title"] != "MARKER moved" || v["series_start"] != "2026-12-14T10:00:00Z" || v["repeat"].(map[string]any)["freq"] != "daily" {
		t.Fatalf("edit read back: %v %v", v, err)
	}
	// One occurrence goes; the series stays.
	if item, _, err = eventWrite(t, deletePersonalOccurrence, collection, item, "20261215T100000Z"); err != nil || !strings.Contains(item.Skeleton, "EXDATE") {
		t.Fatalf("occurrence delete: %v %s", err, item.Skeleton)
	}
	// Bad input is refused: an unknown field, a custom rule on create, an unknown scope.
	for name, call := range map[string]func() error{
		"unknown field": func() error {
			_, _, err := eventWrite(t, newPersonalEvent, collection, personalItem{UID: "d2", Component: ical.CompEvent}, strings.Replace(fields, `"title"`, `"organizer":"x","title"`, 1))
			return err
		},
		"custom on create": func() error {
			_, _, err := eventWrite(t, newPersonalEvent, collection, personalItem{UID: "d3", Component: ical.CompEvent}, strings.Replace(fields, `"daily"`, `"custom"`, 1))
			return err
		},
		"bad scope": func() error {
			_, _, err := eventWrite(t, editPersonalEvent, collection, item, strings.Replace(edit, `"all"`, `"every"`, 1))
			return err
		},
		"a task": func() error {
			_, _, err := eventWrite(t, newPersonalEvent, collection, personalItem{UID: "d4", Component: ical.CompToDo}, fields)
			return err
		},
	} {
		if call() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A one-off event has no occurrence to remove on its own: the client deletes the object.
	single, _, err := eventWrite(t, newPersonalEvent, collection, personalItem{UID: "single", Component: ical.CompEvent}, strings.Replace(fields, `"daily"`, `""`, 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, whole, err := eventWrite(t, deletePersonalOccurrence, collection, single, "20261214T090000Z"); err == nil || whole {
		t.Fatalf("occurrence of a one-off event: whole=%v %v", whole, err)
	}
	// A rename seals a new name that opens with the collection key.
	var row personalSnapshot
	json.Unmarshal(collection, &row)
	key, _ := activeAccount.OpenCollection(row)
	row.Metadata, _ = key.Key.SealCalendarMeta("org-a", "Personal", "")
	collection, _ = json.Marshal(row)
	meta, err := sealPersonalMetadata([][]byte{collection, []byte("MARKER renamed")})
	if err != nil {
		t.Fatal(err)
	}
	row.Metadata = wasmBytes(t, meta.(js.Value))
	renamed, _ := json.Marshal(row)
	if name, err := personalMetadata([][]byte{renamed}); err != nil || name.(map[string]any)["name"] != "MARKER renamed" {
		t.Fatalf("rename: %v %v", name, err)
	}
	if _, err := sealPersonalMetadata([][]byte{collection, []byte(" ")}); err == nil {
		t.Fatal("sealed an empty name")
	}
}

// An object whose base carries content from another source (an invitation that came by mail)
// opens and shows, but this browser does not rewrite it: sealing the edit as a holder base would
// relabel that content as the holder's own.
func TestPersonalEventEditsOnlyHolderObjects(t *testing.T) {
	collection := itemSetup(t)
	var row personalSnapshot
	json.Unmarshal(collection, &row)
	key, err := activeAccount.OpenCollection(row)
	if err != nil {
		t.Fatal(err)
	}
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:mailed\r\nDTSTAMP:20261201T000000Z\r\n" +
		"DTSTART:20261214T090000Z\r\nDTEND:20261214T100000Z\r\nSUMMARY:From mail\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	sk, b, err := skeleton.SplitV2([]byte(raw), skeleton.Source("mail"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := skeleton.EncodeBase(b, 0)
	if err != nil {
		t.Fatal(err)
	}
	part, err := key.Key.SealV2("org-a", contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, "mailed", plain)
	if err != nil {
		t.Fatal(err)
	}
	wire, _ := contentkey.EncodePartsV2([]contentkey.PartV2{part})
	item := personalItem{UID: "mailed", Component: ical.CompEvent, Skeleton: string(sk), Sealed: wire}
	v, err := readItem(t, collection, item)
	if err != nil || v["title"] != "From mail" || v["editable"] != false {
		t.Fatalf("mailed read: %v %v", v, err)
	}
	edit := `{"fields":{"title":"x","location":"","description":"","start":"2026-12-14T09:00:00Z","end":"2026-12-14T10:00:00Z","all_day":false,"zone":"UTC","repeat":{"freq":""}},"scope":"all"}`
	if _, _, err := eventWrite(t, editPersonalEvent, collection, item, edit); err == nil {
		t.Fatal("rewrote content from another source as the holder's")
	}
	if _, _, err := eventWrite(t, deletePersonalOccurrence, collection, item, "20261214T090000Z"); err == nil {
		t.Fatal("rewrote content from another source as the holder's")
	}
}

// A changed occurrence reads back with its own text, under the key the views expand it by.
func TestPersonalEventOverrideText(t *testing.T) {
	collection := itemSetup(t)
	fields := `{"title":"Series","location":"Room A","description":"series notes","start":"2026-12-14T09:00:00Z","end":"2026-12-14T09:15:00Z","all_day":false,"zone":"UTC","repeat":{"freq":"daily"}}`
	item, _, err := eventWrite(t, newPersonalEvent, collection, personalItem{UID: "ov-1", Component: ical.CompEvent}, fields)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := readItem(t, collection, item); v["overrides"] != nil {
		t.Fatalf("a plain series has overrides: %v", v["overrides"])
	}
	one := `{"fields":{"title":"Own title","location":"Room B","description":"own notes","start":"2026-12-15T11:00:00Z","end":"2026-12-15T11:30:00Z","all_day":false,"zone":"UTC","repeat":{"freq":"daily"}},"scope":"this","recurrence_id":"20261215T090000Z"}`
	if item, _, err = eventWrite(t, editPersonalEvent, collection, item, one); err != nil {
		t.Fatal(err)
	}
	v, err := readItem(t, collection, item)
	if err != nil {
		t.Fatal(err)
	}
	if v["title"] != "Series" {
		t.Errorf("series title: %v", v["title"])
	}
	own, _ := v["overrides"].(map[string]any)["20261215T090000Z"].(map[string]any)
	if own["title"] != "Own title" || own["notes"] != "own notes" || own["location"] != "Room B" {
		t.Fatalf("override text: %v", v["overrides"])
	}
	if own["start"] != "2026-12-15T11:00:00Z" || own["end"] != "2026-12-15T11:30:00Z" || own["all_day"] != false || own["floating"] != false || own["was_end"] != "2026-12-15T09:15:00Z" {
		t.Fatalf("override times: %v", own)
	}
	out, err := expandSkeleton([][]byte{[]byte(item.Skeleton), []byte(`{"from_ms":1797206400000,"to_ms":1797465600000,"zone":"UTC"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.(string), `"recurrence_id":"20261215T090000Z"`) {
		t.Fatalf("expansion keys the override differently: %s", out)
	}

	// Moving the changed occurrence again, with the text the view shows for it, keeps that text.
	again := strings.Replace(one, "11:", "12:", 2)
	if item, _, err = eventWrite(t, editPersonalEvent, collection, item, again); err != nil {
		t.Fatal(err)
	}
	if v, _ = readItem(t, collection, item); v["title"] != "Series" {
		t.Errorf("series title after moving the occurrence: %v", v["title"])
	}
	own, _ = v["overrides"].(map[string]any)["20261215T090000Z"].(map[string]any)
	if own["title"] != "Own title" || own["notes"] != "own notes" || own["location"] != "Room B" {
		t.Fatalf("override text after a move: %v", v["overrides"])
	}

	// Moving the series with the series text, as the views send it, keeps the series text.
	all := `{"fields":{"title":"Series","location":"Room A","description":"series notes","start":"2026-12-14T10:00:00Z","end":"2026-12-14T10:15:00Z","all_day":false,"zone":"UTC","repeat":{"freq":"daily"}},"scope":"all"}`
	if item, _, err = eventWrite(t, editPersonalEvent, collection, item, all); err != nil {
		t.Fatal(err)
	}
	v, _ = readItem(t, collection, item)
	if v["title"] != "Series" || v["notes"] != "series notes" || v["location"] != "Room A" {
		t.Fatalf("series text after moving the series: %v", v)
	}
}

// An All-events save of a series whose changed occurrence is another kind (timed in an all-day
// series, as the form sends it from the series' own dates) keeps the series and that occurrence.
func TestPersonalEventSeriesKeepsItsKind(t *testing.T) {
	collection := itemSetup(t)
	fields := `{"title":"Series","location":"","description":"","start":"2026-12-14","end":"2026-12-15","all_day":true,"zone":"","repeat":{"freq":"daily"}}`
	item, _, err := eventWrite(t, newPersonalEvent, collection, personalItem{UID: "kind-1", Component: ical.CompEvent}, fields)
	if err != nil {
		t.Fatal(err)
	}
	one := `{"fields":{"title":"Own","location":"","description":"","start":"2026-12-15T11:00:00Z","end":"2026-12-15T12:00:00Z","all_day":false,"zone":"UTC","repeat":{"freq":"daily"}},"scope":"this","recurrence_id":"20261215"}`
	if item, _, err = eventWrite(t, editPersonalEvent, collection, item, one); err != nil {
		t.Fatal(err)
	}
	v, _ := readItem(t, collection, item)
	all := fmt.Sprintf(`{"fields":{"title":"Series","location":"","description":"","start":%q,"end":%q,"all_day":true,"zone":"","repeat":{"freq":"daily"}},"scope":"all"}`, v["series_start"], v["series_end"])
	if item, _, err = eventWrite(t, editPersonalEvent, collection, item, all); err != nil {
		t.Fatal(err)
	}
	v, _ = readItem(t, collection, item)
	if v["all_day"] != true || v["series_start"] != "2026-12-14" || v["series_end"] != "2026-12-15" {
		t.Fatalf("series after an All-events save: %v", v)
	}
	if own, _ := v["overrides"].(map[string]any)["20261215"].(map[string]any); own["title"] != "Own" || own["all_day"] != false || own["start"] != "2026-12-15T11:00:00Z" || own["was_end"] != "2026-12-16" {
		t.Fatalf("changed occurrence after an All-events save: %v", v["overrides"])
	}
	out, err := expandSkeleton([][]byte{[]byte(item.Skeleton), []byte(`{"from_ms":1797206400000,"to_ms":1797465600000,"zone":"UTC"}`)})
	if err != nil || !strings.Contains(out.(string), `"start_ms":1797332400000`) {
		t.Fatalf("the changed occurrence lost its time: %v %v", out, err)
	}
}
