//go:build js && wasm

package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"syscall/js"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/csvimport"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/emersion/go-ical"
)

func importRows(t *testing.T, file, zone, order string) (rows []importRow, skips []importSkip, refused string) {
	t.Helper()
	out, err := parseImport([][]byte{[]byte(file), []byte(zone), []byte(order)})
	if err != nil {
		t.Fatal(err)
	}
	b := []byte(out.(string))
	var v struct {
		Rows    []importRow  `json:"rows"`
		Skipped []importSkip `json:"skipped"`
		Refused string       `json:"refused"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v.Rows, v.Skipped, v.Refused
}

// A CSV reads as the self-hosted import reads it (the same skip reasons); each row gets a random
// UID, never one derived from what it says, and seals as a new event with nothing of it in the
// skeleton. Its key is the event as read back, which is how a second import finds it.
func TestImportCSV(t *testing.T) {
	collection := itemSetup(t)
	csv := "Subject,Start Date,Start Time,End Date,End Time,All day event,Location,Description\r\n" +
		"MARKER review,12/14/2026,9:00 AM,12/14/2026,10:00 AM,False,MARKER room,MARKER notes\r\n" +
		"Holiday,12/24/2026,,12/24/2026,,True,,\r\n" +
		"Old,12/14/1800,9:00 AM,12/14/1800,10:00 AM,False,,\r\n" +
		"Bad\x01,12/14/2026,9:00 AM,12/14/2026,10:00 AM,False,,\r\n"
	rows, skips, refused := importRows(t, csv, "Europe/London", "mdy")
	if refused != "" || len(rows) != 2 || len(skips) != 2 {
		t.Fatalf("rows %+v skips %+v refused %q", rows, skips, refused)
	}
	if skips[0].Row != 4 || skips[0].Reason != "years must be 1900 to 9000" || skips[1].Row != 5 || skips[1].Reason != "its text is too long or has control characters" {
		t.Fatalf("skips: %+v", skips)
	}
	r := rows[0]
	if r.Row != 2 || !strings.HasPrefix(r.UID, "csv-") || r.Name != r.UID+".ics" || r.Fields == nil ||
		r.Fields.Start != "2026-12-14T09:00:00Z" || r.Fields.Zone != "Europe/London" || r.Fields.Title != "MARKER review" {
		t.Fatalf("row: %+v %+v", r, r.Fields)
	}
	parsed, _, err := csvimport.Parse([]byte(csv), time.UTC, false)
	if err != nil {
		t.Fatal(err)
	}
	if again, _, _ := importRows(t, csv, "Europe/London", "mdy"); again[0].UID == r.UID || again[0].Key != r.Key || r.UID == parsed[0].UID() {
		t.Fatalf("UIDs %q %q (unkeyed %q), keys %q %q", r.UID, again[0].UID, parsed[0].UID(), r.Key, again[0].Key)
	}
	if !rows[1].Fields.AllDay || rows[1].Fields.Start != "2026-12-24" || rows[1].Fields.End != "2026-12-25" {
		t.Fatalf("all-day: %+v", rows[1].Fields)
	}
	fields, _ := json.Marshal(r.Fields)
	item, _, err := eventWrite(t, newPersonalEvent, collection, personalItem{UID: r.UID, Component: ical.CompEvent}, string(fields))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(item.Skeleton, "MARKER") || !strings.Contains(item.Skeleton, "UID:"+r.UID) {
		t.Fatalf("skeleton: %s", item.Skeleton)
	}
	v, err := readItem(t, collection, item)
	if err != nil || v["title"] != "MARKER review" || v["location"] != "MARKER room" {
		t.Fatalf("read back: %v %v", v, err)
	}
	if read := readKey(v); read != r.Key {
		t.Fatalf("key %q, read back %q", r.Key, read)
	}
	fields, _ = json.Marshal(rows[1].Fields)
	day, _, err := eventWrite(t, newPersonalEvent, collection, personalItem{UID: rows[1].UID, Component: ical.CompEvent}, string(fields))
	if err != nil {
		t.Fatal(err)
	}
	if v, err := readItem(t, collection, day); err != nil || readKey(v) != rows[1].Key {
		t.Fatalf("all-day key %q, read back %v %v", rows[1].Key, v, err)
	}
	// Rows that differ only in place or notes are different events.
	twins := "Subject,Start Date,Start Time,End Date,End Time,Location,Description\r\n" +
		"Review,12/14/2026,9:00 AM,12/14/2026,10:00 AM,Room A,\r\n" +
		"Review,12/14/2026,9:00 AM,12/14/2026,10:00 AM,Room B,\r\n" +
		"Review,12/14/2026,9:00 AM,12/14/2026,10:00 AM,Room B,Agenda\r\n" +
		"Review,12/14/2026,9:00 AM,12/14/2026,10:00 AM,Room B,Agenda\r\n"
	if tw, _, _ := importRows(t, twins, "UTC", "mdy"); len(tw) != 4 || tw[0].Key == tw[1].Key || tw[1].Key == tw[2].Key || tw[2].Key != tw[3].Key {
		t.Fatalf("keys of rows differing in place or notes: %q", []string{tw[0].Key, tw[1].Key, tw[2].Key, tw[3].Key})
	}
	if _, _, refused := importRows(t, "just,some\r\ntext,here\r\n", "UTC", "mdy"); refused != "not_calendar" {
		t.Fatalf("not a calendar: %q", refused)
	}
	big := "Subject,Start Date\r\n" + strings.Repeat("x,12/14/2026\r\n", 5001)
	if _, _, refused := importRows(t, big, "UTC", "mdy"); refused != "too_many_rows" {
		t.Fatalf("too many rows: %q", refused)
	}
	if _, err := parseImport([][]byte{[]byte(csv), []byte("Local"), []byte("mdy")}); err == nil {
		t.Fatal("Local accepted as a zone")
	}
}

// readKey is an opened event's key as the browser builds it (importKey in sealedCalendarData.tsx).
func readKey(v map[string]any) string {
	return fmt.Sprintf("csv\x00%v\x00%v\x00%v\x00%v\x00%v\x00%v", v["title"], v["location"], v["notes"], v["all_day"], v["series_start"], v["series_end"])
}

// An .ics splits by UID with its overrides and the zones it names; attendees and the organizer
// are dropped; an object that fails the CalDAV checks is skipped. sealImportedObject seals only
// a checked object under its own UID and kind.
func TestImportICS(t *testing.T) {
	collection := itemSetup(t)
	ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nMETHOD:PUBLISH\r\n" +
		"BEGIN:VTIMEZONE\r\nTZID:Test/Zone\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0000\r\nTZOFFSETTO:+0000\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
		"BEGIN:VTIMEZONE\r\nTZID:Unused/Zone\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0100\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
		"BEGIN:VEVENT\r\nUID:weekly@x\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Test/Zone:20261214T090000\r\nDTEND;TZID=Test/Zone:20261214T100000\r\n" +
		"RRULE:FREQ=WEEKLY;COUNT=3\r\nSUMMARY:MARKER weekly\r\nORGANIZER:mailto:boss@example.com\r\nATTENDEE:mailto:me@example.com\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:broken\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261214T090000Z\r\nEND:VEVENT\r\n" +
		"BEGIN:VTODO\r\nUID:broken\r\nDTSTAMP:20261201T000000Z\r\nEND:VTODO\r\n" +
		"BEGIN:VEVENT\r\nUID:weekly@x\r\nRECURRENCE-ID;TZID=Test/Zone:20261221T090000\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Test/Zone:20261221T110000\r\nDTEND;TZID=Test/Zone:20261221T120000\r\nSUMMARY:MARKER moved\r\nEND:VEVENT\r\n" +
		"BEGIN:VTODO\r\nUID:todo-1\r\nDTSTAMP:20261201T000000Z\r\nSUMMARY:MARKER task\r\nEND:VTODO\r\n" +
		"END:VCALENDAR\r\n"
	rows, skips, refused := importRows(t, ics, "UTC", "")
	if refused != "" || len(rows) != 2 || len(skips) != 1 || skips[0].Row != 2 {
		t.Fatalf("rows %d skips %+v refused %q", len(rows), skips, refused)
	}
	// A Windows export's byte-order mark and blank lines read the same.
	if bomRows, _, bomRefused := importRows(t, "\xef\xbb\xbf\r\n"+ics, "UTC", ""); bomRefused != "" || len(bomRows) != 2 || strings.ReplaceAll(bomRows[0].ICS, bomRows[0].UID, "") != strings.ReplaceAll(rows[0].ICS, rows[0].UID, "") {
		t.Fatalf("with a byte-order mark: %d rows, refused %q", len(bomRows), bomRefused)
	}
	ev := rows[0]
	// The file's UIDs stay sealed: each item is a new object under a random UID and name, and
	// its key, in this browser only, is a digest of the source item, sealed inside the object.
	key := strings.TrimPrefix(ev.Key, "ics\x00")
	if again, _, _ := importRows(t, ics, "UTC", ""); again[0].UID == ev.UID || again[0].Key != ev.Key || len(key) != 64 || strings.Count(ev.ICS, clientcore.ImportKeyProp+";VALUE=TEXT:"+key) != 2 {
		t.Fatalf("UIDs %q %q keys %q %q", ev.UID, again[0].UID, ev.Key, again[0].Key)
	}
	if !strings.HasPrefix(ev.UID, "ics-") || ev.Name != ev.UID+".ics" || strings.Count(ev.ICS, "UID:"+ev.UID) != 2 || strings.Contains(ev.ICS, "weekly@x") ||
		ev.Component != ical.CompEvent || ev.Row != 1 ||
		strings.Count(ev.ICS, "BEGIN:VEVENT") != 2 || !strings.Contains(ev.ICS, "TZID:Test/Zone") || strings.Contains(ev.ICS, "Unused/Zone") ||
		strings.Contains(ev.ICS, "ATTENDEE") || strings.Contains(ev.ICS, "ORGANIZER") || strings.Contains(ev.ICS, "METHOD") {
		t.Fatalf("event: %+v", ev)
	}
	if rows[1].Component != ical.CompToDo || rows[1].Row != 5 {
		t.Fatalf("task: %+v", rows[1])
	}
	i, _ := json.Marshal(personalItem{UID: ev.UID, Component: ical.CompEvent})
	out, err := sealImportedObject([][]byte{collection, i, []byte(ev.ICS)})
	if err != nil {
		t.Fatal(err)
	}
	item := personalItem{UID: ev.UID, Component: ical.CompEvent}
	item.Skeleton = out.(map[string]any)["skeleton"].(string)
	item.Sealed = wasmBytes(t, out.(map[string]any)["sealed"].(js.Value))
	if strings.Contains(item.Skeleton, "MARKER") || strings.Contains(item.Skeleton, "weekly@x") || !strings.Contains(item.Skeleton, "UID:"+ev.UID) {
		t.Fatalf("skeleton: %s", item.Skeleton)
	}
	if v, err := readItem(t, collection, item); err != nil || v["title"] != "MARKER weekly" || v["editable"] != true || v["import_key"] != key {
		t.Fatalf("read back: %v %v", v, err)
	}
	refuse := map[string]struct {
		item personalItem
		raw  string
	}{
		"another UID":   {personalItem{UID: "other", Component: ical.CompEvent}, ev.ICS},
		"another kind":  {personalItem{UID: ev.UID, Component: ical.CompToDo}, ev.ICS},
		"attendees":     {personalItem{UID: "m", Component: ical.CompEvent}, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:m\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261214T090000Z\r\nATTENDEE:mailto:a@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"},
		"METHOD":        {personalItem{UID: "m", Component: ical.CompEvent}, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:m\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261214T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"},
		"not iCalendar": {personalItem{UID: "m", Component: ical.CompEvent}, "hello"},
	}
	for name, c := range refuse {
		i, _ := json.Marshal(c.item)
		if _, err := sealImportedObject([][]byte{collection, i, []byte(c.raw)}); err == nil {
			t.Errorf("%s: sealed", name)
		}
	}
	var many strings.Builder
	many.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\n")
	for i := range 5001 {
		fmt.Fprintf(&many, "BEGIN:VEVENT\r\nUID:%d\r\nDTSTART:20261214T090000Z\r\nEND:VEVENT\r\n", i)
	}
	many.WriteString("END:VCALENDAR\r\n")
	if _, _, refused := importRows(t, many.String(), "UTC", ""); refused != "too_many_rows" {
		t.Fatalf("too many items: %q", refused)
	}
	if _, _, refused := importRows(t, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nEND:VCALENDAR\r\n", "UTC", ""); refused != "not_calendar" {
		t.Fatalf("empty calendar: %q", refused)
	}
}

// An .ics item's key is the item: another item under the same source UID has another key, and
// the same item exported again (a new DTSTAMP) has the same one.
func TestImportICSKeyIsTheItem(t *testing.T) {
	file := func(stamp, summary string) string {
		return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:shared@x\r\nDTSTAMP:" + stamp +
			"\r\nDTSTART:20261214T090000Z\r\nSUMMARY:" + summary + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	}
	key := func(f string) string {
		rows, _, refused := importRows(t, f, "UTC", "")
		if refused != "" || len(rows) != 1 {
			t.Fatalf("%d rows, refused %q", len(rows), refused)
		}
		return rows[0].Key
	}
	one := key(file("20261201T000000Z", "Dentist"))
	if other := key(file("20261201T000000Z", "Team lunch")); other == one {
		t.Fatal("two items sharing a source UID have one key")
	}
	if again := key(file("20261215T120000Z", "Dentist")); again != one {
		t.Fatal("the same item exported again has another key")
	}
}

// Every item's recurrence is checked, and one import spends a bounded number of steps on it all,
// kept or not; it also stops at its deadline.
func TestImportICSRecurrenceWork(t *testing.T) {
	file := func(n int) string {
		var f strings.Builder
		f.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\n")
		for i := range n {
			fmt.Fprintf(&f, "BEGIN:VEVENT\r\nUID:%d\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20260101T000000Z\r\nRRULE:FREQ=HOURLY;COUNT=100000\r\nEND:VEVENT\r\n", i)
		}
		f.WriteString("END:VCALENDAR\r\n")
		return f.String()
	}
	collection := itemSetup(t)
	// At the limit, with an item skipped beside them: every accepted item seals as checked, and
	// sealing takes only bytes an import checked, so it never repeats the work.
	limit := strings.Replace(file(19), "END:VCALENDAR", "BEGIN:VEVENT\r\nUID:bad\r\nDTSTART:20260101T000000Z\r\nRRULE:FREQ=HOURLY;BYSETPOS=0\r\nEND:VEVENT\r\nEND:VCALENDAR", 1)
	rows, skips, refused := importRows(t, limit, "UTC", "")
	if refused != "" || len(rows) != 19 || len(skips) != 1 {
		t.Fatalf("%d rows, skips %+v, refused %q", len(rows), skips, refused)
	}
	for _, r := range rows {
		i, _ := json.Marshal(personalItem{UID: r.UID, Component: r.Component})
		if _, err := sealImportedObject([][]byte{collection, i, []byte(r.ICS)}); err != nil {
			t.Fatalf("row %d: %v", r.Row, err)
		}
	}
	unchecked := strings.Replace(rows[0].ICS, "COUNT=100000", "COUNT=99999", 1)
	i, _ := json.Marshal(personalItem{UID: rows[0].UID, Component: rows[0].Component})
	if _, err := sealImportedObject([][]byte{collection, i, []byte(unchecked)}); err == nil {
		t.Fatal("sealed an object no import checked")
	}
	if f := file(21); len(f) > 1<<20 {
		t.Fatalf("file %d bytes, over the import limit", len(f))
	} else if rows, _, refused := importRows(t, f, "UTC", ""); refused != "too_complex" {
		t.Fatalf("%d rows, refused %q", len(rows), refused)
	}
	defer func(d time.Duration) { importDeadline = d }(importDeadline)
	importDeadline = 0
	if rows, _, refused := importRows(t, file(1), "UTC", ""); refused != "too_complex" {
		t.Fatalf("past the deadline: %d rows, refused %q", len(rows), refused)
	}
}

// One time zone named by many items is copied into each: the import's output, not only each
// item's, stays bounded.
func TestImportICSSharedZoneBudget(t *testing.T) {
	var f strings.Builder
	f.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VTIMEZONE\r\nTZID:Big/Zone\r\n")
	for range 1000 {
		f.WriteString("COMMENT:" + strings.Repeat("z", 60) + "\r\n")
	}
	f.WriteString("BEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0000\r\nTZOFFSETTO:+0000\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n")
	for i := range 400 {
		fmt.Fprintf(&f, "BEGIN:VEVENT\r\nUID:%d\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Big/Zone:20261214T090000\r\nEND:VEVENT\r\n", i)
	}
	f.WriteString("END:VCALENDAR\r\n")
	if f.Len() > 1<<20 {
		t.Fatalf("file %d bytes, over the import limit", f.Len())
	}
	if rows, _, refused := importRows(t, f.String(), "UTC", ""); refused != "too_large" {
		t.Fatalf("%d rows, refused %q", len(rows), refused)
	}
	// The same zone named by a few items is fine.
	few := f.String()[:strings.Index(f.String(), "BEGIN:VEVENT\r\nUID:10\r\n")] + "END:VCALENDAR\r\n"
	if rows, _, refused := importRows(t, few, "UTC", ""); refused != "" || len(rows) != 10 {
		t.Fatalf("%d rows, refused %q", len(rows), refused)
	}
}

// A subscribed collection's objects are one base the server's refresh sealed under a worker key
// wrapped to the collection (EE15). They open only when the browser marks the item as a feed's,
// read as the feed's (never editable), and a worker part anywhere else is refused.
func TestFeedItemsOpenOnlyInSubscribedCollections(t *testing.T) {
	collection := itemSetup(t)
	var row personalSnapshot
	json.Unmarshal(collection, &row)
	key, err := activeAccount.OpenCollection(row)
	if err != nil {
		t.Fatal(err)
	}
	// The holder made the collection for a subscription: its sealed metadata says so.
	withMeta := func(name, description string) []byte {
		row.Metadata, _ = key.Key.SealCalendarMeta("org-a", name, description)
		b, _ := json.Marshal(row)
		return b
	}
	private := withMeta("Private", "")
	collection = withMeta("Holidays", clientcore.FeedMarker)
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:feed-1\r\nDTSTAMP:19700101T000000Z\r\n" +
		"DTSTART:20261214T090000Z\r\nDTEND:20261214T100000Z\r\nSUMMARY:From the feed\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	// Split claiming the holder's trust, as a hostile server could: the browser's own label decides.
	sk, b, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := skeleton.EncodeBase(b, 0)
	if err != nil {
		t.Fatal(err)
	}
	wk, err := contentkey.NewWorkerKey()
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := wk.WrapForV2("org-a", row.ID, key.Key.Version(), key.Key.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	part, err := wk.SealV2("org-a", contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "feed"}, row.ID, key.Key.Version(), "feed-1", plain)
	if err != nil {
		t.Fatal(err)
	}
	wire, _ := contentkey.EncodePartsV2([]contentkey.PartV2{part})
	keys := []workerKeyWire{{ID: wk.ID, KeyVersion: uint64(key.Key.Version()), Wrapped: wrapped}}
	item := personalItem{UID: "feed-1", Component: ical.CompEvent, Skeleton: string(sk), Sealed: wire, Feed: true, WorkerKeys: keys}
	v, err := readItem(t, collection, item)
	if err != nil || v["title"] != "From the feed" || v["editable"] != false {
		t.Fatalf("feed read: %v %v", v, err)
	}
	edit := `{"fields":{"title":"x","location":"","description":"","start":"2026-12-14T09:00:00Z","end":"2026-12-14T10:00:00Z","all_day":false,"zone":"UTC","repeat":{"freq":""}},"scope":"all"}`
	if _, _, err := eventWrite(t, editPersonalEvent, collection, item, edit); err == nil {
		t.Fatal("rewrote a feed's event as the holder's")
	}
	notFeed := item
	notFeed.Feed = false
	if _, err := readItem(t, collection, notFeed); err == nil {
		t.Fatal("opened a worker part in a collection not marked subscribed")
	}
	// The browser's flag (the server's subscribed list) alone opens nothing in a collection its
	// holder did not make for a subscription.
	if _, err := readItem(t, private, item); err == nil {
		t.Fatal("opened a worker part in a collection without the holder's marker")
	}
	// A rename keeps the marker.
	renamed, err := sealPersonalMetadata([][]byte{collection, []byte("Renamed")})
	if err != nil {
		t.Fatal(err)
	}
	row.Metadata = wasmBytes(t, renamed.(js.Value))
	again, _ := json.Marshal(row)
	if v, err := readItem(t, again, item); err != nil || v["title"] != "From the feed" {
		t.Fatalf("feed read after a rename: %v %v", v, err)
	}
	noKey := item
	noKey.WorkerKeys = nil
	if _, err := readItem(t, collection, noKey); err == nil {
		t.Fatal("opened a worker part without its wrap")
	}
	otherVersion := item
	otherVersion.WorkerKeys = []workerKeyWire{{ID: wk.ID, KeyVersion: uint64(key.Key.Version()) + 1, Wrapped: wrapped}}
	if _, err := readItem(t, collection, otherVersion); err == nil {
		t.Fatal("opened a worker part through a wrap for another key version")
	}
	mail, err := wk.SealV2("org-a", contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "mail"}, row.ID, key.Key.Version(), "feed-1", plain)
	if err != nil {
		t.Fatal(err)
	}
	mailWire, _ := contentkey.EncodePartsV2([]contentkey.PartV2{mail})
	labelled := item
	labelled.Sealed = mailWire
	if _, err := readItem(t, collection, labelled); err == nil {
		t.Fatal("opened a worker part labelled other than feed")
	}
}

// An .ics file in Windows-1252 reads as that encoding, as a CSV does: the object the browser
// gets back through JSON is the one the import checked, so it seals and reads back as written.
func TestImportICSWindows1252(t *testing.T) {
	collection := itemSetup(t)
	ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:cafe@x\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261214T090000Z\r\nSUMMARY:Caf\xe9 \x80\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	rows, skips, refused := importRows(t, ics, "UTC", "")
	if refused != "" || len(rows) != 1 || len(skips) != 0 || !strings.Contains(rows[0].ICS, "SUMMARY:Café €") {
		t.Fatalf("rows %+v skips %+v refused %q", rows, skips, refused)
	}
	ev := rows[0]
	i, _ := json.Marshal(personalItem{UID: ev.UID, Component: ical.CompEvent})
	out, err := sealImportedObject([][]byte{collection, i, []byte(ev.ICS)})
	if err != nil {
		t.Fatalf("seal after the JSON round trip: %v", err)
	}
	item := personalItem{UID: ev.UID, Component: ical.CompEvent}
	item.Skeleton = out.(map[string]any)["skeleton"].(string)
	item.Sealed = wasmBytes(t, out.(map[string]any)["sealed"].(js.Value))
	if v, err := readItem(t, collection, item); err != nil || v["title"] != "Café €" {
		t.Fatalf("read back: %v %v", v, err)
	}
}
