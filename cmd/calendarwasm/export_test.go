//go:build js && wasm

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"syscall/js"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/calexport"
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/emersion/go-ical"
)

// sealImport seals the rows an import file gives into the collection.
func sealImport(t *testing.T, collection []byte, file string) []personalItem {
	t.Helper()
	rows, skips, refused := importRows(t, file, "UTC", "")
	if refused != "" || len(skips) != 0 {
		t.Fatalf("skips %+v refused %q", skips, refused)
	}
	var items []personalItem
	for _, r := range rows {
		item := personalItem{UID: r.UID, Component: r.Component}
		i, _ := json.Marshal(item)
		out, err := sealImportedObject([][]byte{collection, i, []byte(r.ICS)})
		if err != nil {
			t.Fatal(err)
		}
		item.Skeleton = out.(map[string]any)["skeleton"].(string)
		item.Sealed = wasmBytes(t, out.(map[string]any)["sealed"].(js.Value))
		items = append(items, item)
	}
	return items
}

// content is a file's components as text, without the UID and DTSTAMP each import gives anew.
func content(t *testing.T, file string) map[string][]string {
	t.Helper()
	cal, err := ical.NewDecoder(strings.NewReader(file)).Decode()
	if err != nil {
		t.Fatalf("%v in\n%s", err, file)
	}
	out := map[string][]string{}
	for _, c := range cal.Children {
		c.Props.Del(ical.PropUID)
		c.Props.Del(ical.PropDateTimeStamp)
		var b strings.Builder
		if err := ical.NewEncoder(&b).Encode(&ical.Calendar{Component: &ical.Component{Name: ical.CompCalendar,
			Props: ical.Props{"VERSION": {{Name: "VERSION", Value: "2.0"}}, "PRODID": {{Name: "PRODID", Value: "x"}}}, Children: []*ical.Component{c}}}); err != nil && c.Name == ical.CompTimezone {
			t.Fatal(err)
		}
		if b.Len() == 0 { // the encoder wants a UID and DTSTAMP on an item
			c.Props.SetText(ical.PropUID, "u")
			c.Props.SetText(ical.PropDateTimeStamp, "19700101T000000Z")
			if err := ical.NewEncoder(&b).Encode(&ical.Calendar{Component: &ical.Component{Name: ical.CompCalendar,
				Props: ical.Props{"VERSION": {{Name: "VERSION", Value: "2.0"}}, "PRODID": {{Name: "PRODID", Value: "x"}}}, Children: []*ical.Component{c}}}); err != nil {
				t.Fatal(err)
			}
		}
		out[c.Name] = append(out[c.Name], b.String())
	}
	return out
}

// An exported file imports again as the same items: the rule, a moved and a removed occurrence,
// alarms, tasks and the time zone, once. The app's own import key stays out of it.
func TestExportReadsBack(t *testing.T) {
	collection := itemSetup(t)
	file := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\n" +
		"BEGIN:VTIMEZONE\r\nTZID:Test/Zone\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0100\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
		"BEGIN:VEVENT\r\nUID:weekly\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Test/Zone:20261214T090000\r\nDTEND;TZID=Test/Zone:20261214T100000\r\n" +
		"RRULE:FREQ=WEEKLY;COUNT=5\r\nEXDATE;TZID=Test/Zone:20261228T090000\r\nSUMMARY:Weekly\\, with a comma\r\nLOCATION:Room 1\r\nDESCRIPTION:Line one\\nLine two\r\nCATEGORIES:work,team\r\nURL:https://example.com/a\r\n" +
		"BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:Soon\r\nTRIGGER:-PT15M\r\nEND:VALARM\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:weekly\r\nRECURRENCE-ID;TZID=Test/Zone:20261221T090000\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Test/Zone:20261221T110000\r\nDTEND;TZID=Test/Zone:20261221T120000\r\nSUMMARY:Moved\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:single\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Test/Zone:20261215T090000\r\nDTEND;TZID=Test/Zone:20261215T100000\r\nSUMMARY:Single\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:day\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;VALUE=DATE:20261224\r\nDTEND;VALUE=DATE:20261226\r\nSUMMARY:Holiday\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	items := sealImport(t, collection, file)
	if len(items) != 3 {
		t.Fatalf("%d items", len(items))
	}
	if _, err := exportItem([][]byte{collection, []byte("{}")}); err == nil {
		t.Fatal("an item was exported before the file began")
	}
	exportBegin(nil)
	var out strings.Builder
	for _, item := range items {
		raw, _ := json.Marshal(item)
		v, err := exportItem([][]byte{collection, raw})
		if err != nil {
			t.Fatal(err)
		}
		if v.(map[string]any)["merged"] != true {
			t.Fatalf("not merged: %s", item.UID)
		}
		out.Write(wasmBytes(t, v.(map[string]any)["ics"].(js.Value)))
	}
	damaged := items[0]
	damaged.Sealed = append([]byte{}, damaged.Sealed...)
	damaged.Sealed[len(damaged.Sealed)-1] ^= 1
	raw, _ := json.Marshal(damaged)
	if _, err := exportItem([][]byte{collection, raw}); err == nil {
		t.Fatal("a damaged item was exported")
	}
	end, err := exportEnd(nil)
	if err != nil {
		t.Fatal(err)
	}
	out.Write(wasmBytes(t, end.(js.Value)))
	got, want := content(t, out.String()), content(t, file)
	for _, kind := range []string{ical.CompTimezone, ical.CompEvent} {
		if strings.Join(got[kind], "\n") != strings.Join(want[kind], "\n") {
			t.Errorf("%s:\ngot\n%s\nwant\n%s", kind, strings.Join(got[kind], "\n"), strings.Join(want[kind], "\n"))
		}
	}
	if strings.Contains(out.String(), clientcore.ImportKeyProp) {
		t.Error("the import key left the app")
	}
	if rows, skips, refused := importRows(t, out.String(), "UTC", ""); len(rows) != 3 || len(skips) != 0 || refused != "" {
		t.Errorf("imported again: %d rows, %+v, %q", len(rows), skips, refused)
	}
	if _, err := exportEnd(nil); err == nil {
		t.Error("a file ended twice")
	}
}

// Locking the account ends an export: nothing more is opened or written.
func TestWipeEndsAnExport(t *testing.T) {
	collection := itemSetup(t)
	item, err := writeItem(t, collection, personalItem{UID: "a", Component: ical.CompEvent}, itemDraft{Title: "A", Start: "2026-12-14T09:00:00Z", End: "2026-12-14T10:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	exportBegin(nil)
	wipeAccount()
	raw, _ := json.Marshal(item)
	if _, err := exportItem([][]byte{collection, raw}); err == nil {
		t.Error("an item was exported after the lock")
	}
	if _, err := exportEnd(nil); err == nil {
		t.Error("a file ended after the lock")
	}
}

// An item the file has no room for comes back whole and is not called merged: the page saves it
// as a file of its own.
func TestExportItemThatDoesNotFit(t *testing.T) {
	collection := itemSetup(t)
	event := func(zone string) string {
		return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VTIMEZONE\r\nTZID:" + zone +
			"\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0100\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
			"BEGIN:VEVENT\r\nUID:" + zone + "\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=" + zone + ":20261214T090000\r\nDTEND;TZID=" + zone +
			":20261214T100000\r\nSUMMARY:In " + zone + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	}
	exporting = calexport.NewMerger(1)
	defer func() { exporting = nil }()
	for i, zone := range []string{"First", "Second"} {
		item := sealImport(t, collection, event(zone))[0]
		if i == 1 { // a CR alone, which only sealing it by hand puts there
			item.Skeleton, item.Sealed = sealByHand(t, collection, item.UID, strings.Replace(event(zone), "UID:"+zone, "UID:"+item.UID, 1), "SUMMARY:In", "SUMMARY:In\rURL:x")
		}
		raw, _ := json.Marshal(item)
		v, err := exportItem([][]byte{collection, raw})
		if err != nil {
			t.Fatal(err)
		}
		if merged := v.(map[string]any)["merged"]; merged != (i == 0) {
			t.Fatalf("%s: merged %v", zone, merged)
		}
		if i == 1 && len(content(t, string(wasmBytes(t, v.(map[string]any)["ics"].(js.Value))))[ical.CompTimezone]) != 1 {
			t.Fatal("the item's own file lacks its time zone")
		}
		if i == 1 && strings.Contains(strings.ReplaceAll(string(wasmBytes(t, v.(map[string]any)["ics"].(js.Value))), "\r\n", ""), "\r") {
			t.Fatal("the item's own file has a line end inside a line")
		}
	}
}

// sealByHand seals object as the holder's, with old replaced by new where no encoder looks at it.
func sealByHand(t *testing.T, collection []byte, uid, object, old, new string) (string, []byte) {
	t.Helper()
	var row personalSnapshot
	if err := json.Unmarshal(collection, &row); err != nil {
		t.Fatal(err)
	}
	c, err := activeAccount.OpenCollection(row)
	if err != nil {
		t.Fatal(err)
	}
	sk, b, err := skeleton.SplitV2([]byte(object), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	b.ICal = bytes.Replace(b.ICal, []byte(old), []byte(new), 1)
	plain, err := skeleton.EncodeBase(b, 0)
	if err != nil {
		t.Fatal(err)
	}
	part, err := c.Key.SealV2(c.Org, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, uid, plain)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
	if err != nil {
		t.Fatal(err)
	}
	return string(sk), sealed
}

type noRoom struct{}

func (noRoom) Write([]byte) (int, error) { return 0, errors.New("no room") }

// A file that failed is dropped, its time zones too: no later item or end is taken for it.
func TestAFailedFileIsDropped(t *testing.T) {
	collection := itemSetup(t)
	item, err := writeItem(t, collection, personalItem{UID: "a", Component: ical.CompEvent}, itemDraft{Title: "A", Start: "2026-12-14T09:00:00Z", End: "2026-12-14T10:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(item)
	failed := func() *calexport.Merger {
		m := calexport.NewMerger(1)
		if err := m.Close(noRoom{}); err == nil {
			t.Fatal("the write did not fail")
		}
		return m
	}
	exporting = failed()
	if _, err := exportItem([][]byte{collection, raw}); err == nil || exporting != nil {
		t.Errorf("an item after a failed write: %v, file kept %v", err, exporting != nil)
	}
	exporting = failed()
	if _, err := exportEnd(nil); err == nil || exporting != nil {
		t.Errorf("the end after a failed write: %v, file kept %v", err, exporting != nil)
	}
}
