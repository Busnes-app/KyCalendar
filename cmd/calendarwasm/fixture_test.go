//go:build js && wasm

package main

import (
	"encoding/json"
	"flag"
	"os"
	"testing"

	"github.com/emersion/go-ical"
)

var updateFixture = flag.Bool("update-fixture", false, "reseal internal/clientcore/testdata/web-account.json")

const fixturePath = "../../internal/clientcore/testdata/web-account.json"

// webFixture is an account the browser's own operations enrolled, shared and wrote to, as the
// server would serve it. The clientcore and mobile tests open the same file. Its keys are
// throwaway ones made for the file.
type webFixture struct {
	Payload         []byte
	Account         accountSnapshot
	Calendar, Tasks personalSnapshot
	Event, Task     personalItem
	OtherPayload    []byte
	Other           accountSnapshot
}

func (m *member) snapshot(pins []pinSnapshot) accountSnapshot {
	return accountSnapshot{Org: "org-a", Account: m.id, Bundles: m.bundles(), Devices: [][]byte{m.batch.Device},
		Slots: [][]byte{m.batch.Descriptor}, Pins: pins, AccountWrap: m.batch.AccountWrap,
		AccountWrapRecord: m.batch.AccountWrapRecord, InboxWrap: m.batch.InboxWrap}
}

func sealFixture(t *testing.T) {
	o := newOwner(t)
	o.share("personal-alice", "bob", "reader", -1)
	other := enrollMember(t, "carol")
	f := webFixture{Payload: o.m.payload, Account: o.m.snapshot(o.pins), Calendar: o.cals["personal-alice"].snap, Tasks: o.cals["tasks-alice"].snap,
		OtherPayload: other.payload, Other: other.snapshot([]pinSnapshot{{Record: other.batch.Pins, Sealed: other.batch.PinsSealed, AccountKeyVersion: 1}})}
	f.Calendar.Grants, f.Calendar.Contacts = o.cals["personal-alice"].grants, map[string]contactChains{"bob": o.contacts["bob"]}
	f.Calendar.Metadata, f.Tasks.Metadata = o.m.batch.Calendar.Metadata, o.m.batch.Tasks.Metadata
	var err error
	if f.Event, err = writeItem(t, mustJSON(t, f.Calendar), personalItem{UID: "event-1", Component: ical.CompEvent},
		itemDraft{Title: "First title", Notes: "note", Start: "2026-12-20T12:00:00Z", End: "2026-12-20T13:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if f.Event, err = writeItem(t, mustJSON(t, f.Calendar), f.Event, itemDraft{Title: "Dentist", Notes: "bring the form"}); err != nil {
		t.Fatal(err)
	}
	if f.Task, err = writeItem(t, mustJSON(t, f.Tasks), personalItem{UID: "task-1", Component: ical.CompToDo}, itemDraft{Title: "Pay rent", Start: "2026-12-31"}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixturePath, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The browser opens the committed fixture through its exports, so the file the Go-only tests
// read stays what the web writes.
func TestWebFixtureOpens(t *testing.T) {
	defer wipeAccount()
	if *updateFixture {
		sealFixture(t)
	}
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	var f webFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if out := invokeAccount(t, unlockAccount, mustJSON(t, f.Account), f.Payload); out["defaultCalendarID"] != "personal-alice" || out["email"] != "alice@example.test" {
		t.Fatalf("unlock: %v", out)
	}
	if out := invokeAccount(t, readPersonalItem, mustJSON(t, f.Calendar), mustJSON(t, f.Event)); out["title"] != "Dentist" || out["notes"] != "bring the form" || out["editable"] != true {
		t.Fatalf("event: %v", out)
	}
	if out := invokeAccount(t, readPersonalItem, mustJSON(t, f.Tasks), mustJSON(t, f.Task)); out["title"] != "Pay rent" || out["date"] != "2026-12-31" {
		t.Fatalf("task: %v", out)
	}
	// Another account's payload doesn't unlock it, and the session stays closed.
	if out := invokeAccount(t, unlockAccount, mustJSON(t, f.Account), f.OtherPayload); out["error"] == nil || activeAccount.Account != "" {
		t.Fatalf("unlocked with another account's payload: %v", out)
	}
	if out := invokeAccount(t, readPersonalItem, mustJSON(t, f.Calendar), mustJSON(t, f.Event)); out["error"] == nil {
		t.Fatal("read an item with no account open")
	}
	// A changed record in any chain the page passes on refuses the unlock.
	for name, rows := range map[string][][]byte{"bundle": f.Account.Bundles, "device": f.Account.Devices, "slot": f.Account.Slots} {
		last := rows[0]
		last[len(last)-1] ^= 1
		if out := invokeAccount(t, unlockAccount, mustJSON(t, f.Account), f.Payload); out["error"] == nil || activeAccount.Account != "" {
			t.Errorf("unlocked with a changed %s record", name)
		}
		last[len(last)-1] ^= 1
	}
}
