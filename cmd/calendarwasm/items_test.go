//go:build js && wasm

package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"syscall/js"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/emersion/go-ical"
)

func itemSetup(t *testing.T) []byte {
	t.Helper()
	scope := []byte(`{"org":"org-a","account":"local-member","email":"member@example.test","subject":"member","code":"spent","pk":"recipient","calendarID":"personal","taskListID":"tasks"}`)
	identity := make([]byte, 64)
	rand.Read(identity)
	payload := keyringPayload(t, identity)
	capability := make([]byte, 32)
	rand.Read(capability)
	wrapped := append([]byte{1, 0, 0, 0, 1}, make([]byte, 64)...)
	result, err := enrollmentRequest([][]byte{scope, payload, identity, wrapped, capability})
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Batch contentkey.WebEnrollment `json:"batch"`
		contentkey.EnrollmentCommitment
	}
	if err := json.Unmarshal(wasmBytes(t, result.(js.Value)), &request); err != nil {
		t.Fatal(err)
	}
	b := &request.Batch
	snap := accountSnapshot{Org: "org-a", Account: "local-member", Bundles: [][]byte{b.Bundle}, Devices: [][]byte{b.Device}, Slots: [][]byte{b.Descriptor}, Pins: []pinSnapshot{{Record: b.Pins, Sealed: b.PinsSealed, AccountKeyVersion: 1}}, AccountWrap: b.AccountWrap, AccountWrapRecord: b.AccountWrapRecord, InboxWrap: b.InboxWrap}
	body, _ := json.Marshal(snap)
	if _, err := unlockAccount([][]byte{body, payload}); err != nil {
		t.Fatal(err)
	}
	c := b.Calendar
	collection, _ := json.Marshal(personalSnapshot{ID: "personal", Chain: [][]byte{c.Create}, WrapRecord: c.WrapRecord, WrappedSeed: c.WrappedSeed})
	return collection
}

func writeItem(t *testing.T, collection []byte, item personalItem, draft itemDraft) (personalItem, error) {
	i, _ := json.Marshal(item)
	d, _ := json.Marshal(draft)
	out, err := writePersonalItem([][]byte{collection, i, d})
	if err != nil {
		return item, err
	}
	w := out.(map[string]any)
	item.Skeleton = w["skeleton"].(string)
	item.Sealed = wasmBytes(t, w["sealed"].(js.Value))
	return item, nil
}

func readItem(t *testing.T, collection []byte, item personalItem) (map[string]any, error) {
	i, _ := json.Marshal(item)
	v, err := readPersonalItem([][]byte{collection, i})
	if err != nil {
		return nil, err
	}
	return v.(map[string]any), nil
}

// Edits fold into the sealed item and read back, twice in a row.
func TestPersonalItemEditRoundTrip(t *testing.T) {
	collection := itemSetup(t)
	item, err := writeItem(t, collection, personalItem{UID: "u1", Component: ical.CompEvent}, itemDraft{Title: "one", Notes: "n", Start: "2026-12-20T12:00:00Z", End: "2026-12-20T13:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"two", "three"} {
		if item, err = writeItem(t, collection, item, itemDraft{Title: title, Notes: "n"}); err != nil {
			t.Fatal("edit", err)
		}
		if v, err := readItem(t, collection, item); err != nil || v["title"] != title || v["date"] != "2026-12-20T12:00:00Z" {
			t.Fatalf("edit not applied: %v %v", v, err)
		}
	}
}

// An item new under a replaced key (clientcore.LateParts) reads and is never edited: an edit would seal
// it anew as the holder's own.
func TestLateItemIsReadOnly(t *testing.T) {
	collection := itemSetup(t)
	item, err := writeItem(t, collection, personalItem{UID: "u1", Component: ical.CompEvent}, itemDraft{Title: "one", Start: "2026-12-20T12:00:00Z", End: "2026-12-20T13:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	served, _ := json.Marshal(map[string]any{"Sealed": item.Sealed, "Before": "", "Late": []int{}, "Newest": 2})
	late := invokeAccount(t, func(in [][]byte) (any, error) {
		out, err := lateParts(in)
		return map[string]any{"late": out}, err
	}, served)
	if places, _ := late["late"].([]any); len(places) != 1 || places[0] != 0.0 {
		t.Fatalf("late: %v", late)
	}
	item.Late = []int{0}
	if v, err := readItem(t, collection, item); err != nil || v["title"] != "one" || v["editable"] != false {
		t.Fatalf("reads as %v %v", v, err)
	}
	if _, err := writeItem(t, collection, item, itemDraft{Title: "two"}); err == nil {
		t.Fatal("sealed a late item as the holder's")
	}
	edit := `{"fields":{"title":"x","location":"","description":"","start":"2026-12-20T12:00:00Z","end":"2026-12-20T13:00:00Z","all_day":false,"zone":"UTC","repeat":{"freq":""}},"scope":"all"}`
	if _, _, err := eventWrite(t, editPersonalEvent, collection, item, edit); err == nil {
		t.Fatal("sealed a late event as the holder's")
	}
}

// Every field an item can be created with stays editable: text beyond the patch bound is
// refused at create, and text at the bound edits.
func TestPersonalItemFieldsStayEditable(t *testing.T) {
	collection := itemSetup(t)
	over := strings.Repeat("日", skeleton.MaxPatchValue/3+1)
	if _, err := writeItem(t, collection, personalItem{UID: "u2", Component: ical.CompEvent},
		itemDraft{Title: "t", Notes: over, Start: "2026-12-20T12:00:00Z", End: "2026-12-20T13:00:00Z"}); err == nil {
		t.Fatal("created an item whose notes can never be edited")
	}
	// Escaped text counts as the patch stores it: each of these characters takes two bytes.
	for _, c := range []string{",", ";", "\\", "\n"} {
		half := skeleton.MaxPatchValue / 2
		if _, err := writeItem(t, collection, personalItem{UID: "esc-over", Component: ical.CompEvent},
			itemDraft{Title: "t", Notes: "x" + strings.Repeat(c, half), Start: "2026-12-20T12:00:00Z", End: "2026-12-20T13:00:00Z"}); err == nil {
			t.Fatalf("created notes of %d %q that can never be edited", half, c)
		}
		notes := strings.Repeat(c, half)
		item, err := writeItem(t, collection, personalItem{UID: "esc-at", Component: ical.CompEvent},
			itemDraft{Title: "t", Notes: notes, Start: "2026-12-20T12:00:00Z", End: "2026-12-20T13:00:00Z"})
		if err != nil {
			t.Fatalf("create %q at the bound: %v", c, err)
		}
		if _, err := writeItem(t, collection, item, itemDraft{Title: "renamed", Notes: notes}); err != nil {
			t.Fatalf("edit %q at the bound: %v", c, err)
		}
	}
	at := strings.Repeat("日", skeleton.MaxPatchValue/3)
	item, err := writeItem(t, collection, personalItem{UID: "u3", Component: ical.CompEvent},
		itemDraft{Title: "t", Notes: at, Start: "2026-12-20T12:00:00Z", End: "2026-12-20T13:00:00Z"})
	if err != nil {
		t.Fatal("create", err)
	}
	if _, err := writeItem(t, collection, item, itemDraft{Title: "renamed", Notes: at}); err != nil {
		t.Fatal("edit at the bound", err)
	}
}

// A server-added meeting link (worker key) opens with the key served beside it, and the browser never
// writes such an item: sealing it again would make the link the holder's own.
func TestPersonalItemWithAMeetingLinkIsReadOnly(t *testing.T) {
	collection := itemSetup(t)
	item, err := writeItem(t, collection, personalItem{UID: "u4", Component: ical.CompEvent},
		itemDraft{Title: "t", Start: "2026-12-20T12:00:00Z", End: "2026-12-20T13:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	parts, _ := contentkey.DecodePartsV2(item.Sealed)
	ops := []skeleton.Op{{Op: "conference", URL: "https://meet.example/x"}}
	patch, _ := skeleton.EncodePatchV2(ops)
	wk, _ := contentkey.NewWorkerKey()
	p, err := wk.SealV2("org-a", contentkey.PartV2{Kind: contentkey.PartPatch, Seq: 2, Provenance: "meeting", Label: skeleton.Label(ops)}, "personal", 1, "u4", patch)
	if err != nil {
		t.Fatal(err)
	}
	item.Sealed, _ = contentkey.EncodePartsV2(append(parts, p))
	if _, err := readItem(t, collection, item); err == nil {
		t.Fatal("opened a part without its key")
	}
	var row personalSnapshot
	json.Unmarshal(collection, &row)
	key, err := activeAccount.OpenCollection(row)
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := wk.WrapForV2("org-a", "personal", 1, key.Key.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	item.WorkerKeys = []workerKeyWire{{ID: wk.ID, KeyVersion: 1, Wrapped: wrapped}}
	v, err := readItem(t, collection, item)
	if err != nil || v["title"] != "t" || v["editable"] != false || !strings.Contains(v["notes"].(string), "https://meet.example/x") {
		t.Fatalf("an event with a meeting link: %v %v", v, err)
	}
	if _, err := writeItem(t, collection, item, itemDraft{Title: "mine"}); err == nil {
		t.Fatal("sealed the server's link as the holder's own")
	}
	if _, _, err := eventWrite(t, deletePersonalOccurrence, collection, item, "20261220T120000Z"); err == nil {
		t.Fatal("rewrote an event with the server's link")
	}
}

// A page of items verifies its collection once: the key is cached by the exact snapshot bytes,
// a changed snapshot is verified afresh, and a wipe drops the cache.
func TestPersonalItemCollectionCache(t *testing.T) {
	collection := itemSetup(t)
	item, err := writeItem(t, collection, personalItem{UID: "u5", Component: ical.CompEvent},
		itemDraft{Title: "t", Start: "2026-12-20T12:00:00Z", End: "2026-12-20T13:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readItem(t, collection, item); err != nil {
		t.Fatal(err)
	}
	if n := len(activeAccount.Collections); n != 1 {
		t.Fatalf("%d cached keys for one snapshot", n)
	}
	first := activeAccount.Collections[sha256.Sum256(collection)]
	for range 2 {
		if _, err := readItem(t, collection, item); err != nil {
			t.Fatal(err)
		}
	}
	if activeAccount.Collections[sha256.Sum256(collection)] != first {
		t.Fatal("a repeat read verified the snapshot again instead of reusing its key")
	}
	var snap personalSnapshot
	json.Unmarshal(collection, &snap)
	snap.WrapRecord = append([]byte{}, snap.WrapRecord...)
	snap.WrapRecord[len(snap.WrapRecord)-1] ^= 1
	tampered, _ := json.Marshal(snap)
	if _, err := readItem(t, tampered, item); err == nil {
		t.Fatal("a changed snapshot reused the cached key")
	}
	wipeAccount()
	if activeAccount.Collections != nil {
		t.Fatal("wipe kept cached keys")
	}
}

// An item opens only where its readable times match its sealed base.
func TestPersonalItemTimesMatchTheBase(t *testing.T) {
	collection := itemSetup(t)
	item, err := writeItem(t, collection, personalItem{UID: "u1", Component: ical.CompEvent}, itemDraft{Title: "one", Start: "2026-12-20T12:00:00Z", End: "2026-12-20T13:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readItem(t, collection, item); err != nil {
		t.Fatal("unchanged item:", err)
	}
	for name, change := range map[string]func(string) string{
		"start": func(s string) string {
			return strings.Replace(s, "DTSTART:20261220T120000Z", "DTSTART:20261221T120000Z", 1)
		},
		"end": func(s string) string {
			return strings.Replace(s, "DTEND:20261220T130000Z", "DTEND:20261220T150000Z", 1)
		},
		"repeat": func(s string) string { return strings.Replace(s, "DTSTART:", "RRULE:FREQ=DAILY\r\nDTSTART:", 1) },
	} {
		forged := item
		forged.Skeleton = change(item.Skeleton)
		if forged.Skeleton == item.Skeleton {
			t.Fatalf("%s: skeleton unchanged:\n%s", name, item.Skeleton)
		}
		if _, err := readItem(t, collection, forged); err == nil {
			t.Errorf("%s: an item whose readable times differ from its base opened", name)
		}
	}
}
