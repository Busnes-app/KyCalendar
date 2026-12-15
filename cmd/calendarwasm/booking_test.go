//go:build js && wasm

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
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
	m := invokeOp(t, bookingPrepare, req(seal))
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
	r := invokeOp(t, bookingRemail, re)
	mail, err := base64.StdEncoding.DecodeString(r["mail"].(string))
	if r["mail_key_version"] != float64(3) || err != nil || len(mail) == 0 || bytes.Contains(mail, []byte("MARKER")) {
		t.Fatalf("remail: %v %v", r["mail_key_version"], err)
	}

	// No pin for the cell: nothing is sealed and nothing can be sent.
	seal.Cell = "unpinned"
	if out := invokeOp(t, bookingPrepare, req(seal)); out["unavailable"] != true {
		t.Fatalf("unpinned cell prepared: %v", out)
	}
	re, _ = json.Marshal(map[string]any{"org": "org-a", "cell": "unpinned", "link": link, "copy": h.Copy})
	if out := invokeOp(t, bookingRemail, re); out["unavailable"] != true {
		t.Fatalf("unpinned cell remailed: %v", out)
	}
}

// invokeOp calls an export the way the page does, so its result must survive syscall/js.
func invokeOp(t *testing.T, fn func([][]byte) (any, error), arg []byte) map[string]any {
	t.Helper()
	op := operation(1, fn)
	defer op.Release()
	v := js.Global().Get("Uint8Array").New(len(arg))
	js.CopyBytesToJS(v, arg)
	var out map[string]any
	if err := json.Unmarshal([]byte(js.Global().Get("JSON").Call("stringify", op.Invoke(v)).String()), &out); err != nil {
		t.Fatal(err)
	}
	if out["error"] != nil {
		t.Fatalf("operation failed: %v", out["error"])
	}
	return out
}

// The repository's release pins carry no cell yet, so a real build seals nothing.
func TestReleasePinsSealNothingYet(t *testing.T) {
	if keys := sendingKeys("eu-central-1", time.Now()); len(keys) != 0 {
		t.Fatal("a KyPost pin shipped; update this test with the release")
	}
}
