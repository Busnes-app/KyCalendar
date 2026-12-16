//go:build js && wasm

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"syscall/js"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/booking"
	"github.com/Busnes-app/kycalendar/internal/clientbooking"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// The hosted booking page seals in the visitor's browser with KyPost's pinned key only. A test
// key stands in for a release pin here; no real pin or key is ever generated or committed.
func TestBookingSealsInTheBrowserAndFailsClosed(t *testing.T) {
	defer func(f func(string, time.Time) []contentkey.KyPostKey) { sendingKeys = f }(sendingKeys)
	kp, _ := contentkey.NewKeyPair()
	sendingKeys = func(cell string, _ time.Time) []contentkey.KyPostKey {
		if cell != "test-cell" {
			return nil
		}
		return []contentkey.KyPostKey{{Version: 3, PublicKey: kp.PublicKey()}}
	}
	ck, _ := contentkey.CalendarKeyFromSeed("cal-1", 1, bytes.Repeat([]byte{7}, 32))
	seal := booking.Seal{Org: "org-a", Cell: "test-cell", CalendarID: "cal-1", KeyVersion: 1, PublicKey: ck.PublicKey(),
		TypeID: "t1", Title: "Intro", Organizer: "host@example.com", Zone: "UTC", ManagePrefix: "https://cal.example/book/m#"}
	req := func(s booking.Seal) []byte {
		b, _ := json.Marshal(map[string]any{"seal": s, "start": "2026-12-20T10:00:00Z", "durationMinutes": 30,
			"email": "visitor@example.net", "name": "MARKER Visitor", "note": "MARKER note"})
		return b
	}
	m := invokeExport(t, "bookingPrepare", req(seal))
	hold, link := m["hold"].(string), m["link"].(string)
	uid, _, copyKey, ok := clientbooking.ParseLink(link)
	if !ok || !strings.HasPrefix(link, seal.ManagePrefix) {
		t.Fatalf("manage link %q", link)
	}
	if strings.Contains(hold, "MARKER") || strings.Contains(hold, copyKey) || strings.Contains(hold, link) {
		t.Fatal("the hold body carries plaintext or the copy key")
	}
	var h booking.SealedHold
	if err := json.Unmarshal([]byte(hold), &h); err != nil || h.UID != uid || h.MailKeyVersion != 3 || h.Email != "visitor@example.net" {
		t.Fatalf("hold %+v: %v", h, err)
	}

	re, _ := json.Marshal(map[string]any{"org": "org-a", "cell": "test-cell", "link": link, "copy": h.Copy})
	r := invokeExport(t, "bookingRemail", re)
	mail, err := base64.StdEncoding.DecodeString(r["mail"].(string))
	if r["mail_key_version"] != float64(3) || err != nil || len(mail) == 0 || bytes.Contains(mail, []byte("MARKER")) {
		t.Fatalf("remail: %v %v", r["mail_key_version"], err)
	}

	// A named zone resolves too. Called directly: under Node a zone lookup inside a JS callback
	// waits on Node's filesystem, while a browser falls through to the embedded tzdata.
	london := seal
	london.Zone = "Europe/London"
	if out, err := bookingPrepare([][]byte{req(london)}); err != nil || out.(map[string]any)["hold"] == nil {
		t.Fatalf("Europe/London booking: %v %v", out, err)
	}

	// No pin for the cell: nothing is sealed and nothing can be sent.
	seal.Cell = "unpinned"
	if out := invokeExport(t, "bookingPrepare", req(seal)); out["unavailable"] != true {
		t.Fatalf("unpinned cell prepared: %v", out)
	}
	re, _ = json.Marshal(map[string]any{"org": "org-a", "cell": "unpinned", "link": link, "copy": h.Copy})
	if out := invokeExport(t, "bookingRemail", re); out["unavailable"] != true {
		t.Fatalf("unpinned cell remailed: %v", out)
	}
}

// invokeExport calls a registered export by name, the way the page does, so a missing export
// or a result syscall/js can't convert fails here.
func invokeExport(t *testing.T, name string, arg []byte) map[string]any {
	t.Helper()
	fn, ok := exports()[name].(js.Func)
	if !ok {
		t.Fatalf("calendarWasm has no %s", name)
	}
	v := js.Global().Get("Uint8Array").New(len(arg))
	js.CopyBytesToJS(v, arg)
	var out map[string]any
	if err := json.Unmarshal([]byte(js.Global().Get("JSON").Call("stringify", fn.Invoke(v)).String()), &out); err != nil {
		t.Fatal(err)
	}
	if out["error"] != nil {
		t.Fatalf("%s failed: %v", name, out["error"])
	}
	return out
}

// A browser has no zoneinfo files, so the module must carry its own time zone data: booking
// pages and the calendar views in named zones fail otherwise (Node's filesystem would hide that
// in this test).
func TestWasmEmbedsTimeZoneData(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "expand.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(f.Imports, func(i *ast.ImportSpec) bool { return i.Path.Value == `"time/tzdata"` }) {
		t.Fatal("cmd/calendarwasm does not embed time/tzdata")
	}
}

// The repository's release pins carry no cell yet, so a real build seals nothing.
func TestReleasePinsSealNothingYet(t *testing.T) {
	if keys := sendingKeys("eu-central-1", time.Now()); len(keys) != 0 {
		t.Fatal("a KyPost pin shipped; update this test with the release")
	}
}
