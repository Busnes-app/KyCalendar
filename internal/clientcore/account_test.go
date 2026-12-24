package clientcore

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// webFixture is testdata/web-account.json, sealed by the browser module's own operations
// (cmd/calendarwasm TestWebFixtureOpens -update-fixture): alice's account, her calendar shared
// with bob, one item in each collection, and carol's unrelated account.
type webFixture struct {
	Payload         []byte
	Account         AccountSnapshot
	Calendar, Tasks CollectionSnapshot
	Event, Task     PersonalItem
	OtherPayload    []byte
	Other           AccountSnapshot
}

func loadFixture(t *testing.T) *webFixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/web-account.json")
	if err != nil {
		t.Fatal(err)
	}
	f := &webFixture{}
	if err := json.Unmarshal(raw, f); err != nil {
		t.Fatal(err)
	}
	return f
}

func toJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (f *webFixture) unlock(t *testing.T) *UnlockedAccount {
	t.Helper()
	a, err := Unlock(toJSON(t, f.Account), f.Payload)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// Content from several people has no single author.
func TestOpenedItemSource(t *testing.T) {
	a, b := skeleton.Item{Name: "SUMMARY"}, skeleton.Item{Name: "LOCATION"}
	for want, trust := range map[skeleton.Source]skeleton.TrustMap{
		skeleton.Holder:          {},
		skeleton.Signed("alice"): {a: skeleton.Signed("alice"), b: skeleton.Signed("alice")},
		skeleton.Source("mail"):  {a: skeleton.Signed("alice"), b: skeleton.Holder},
	} {
		if got := (&OpenedItem{Merged: skeleton.Merged{Trust: trust}}).Source(); got != want {
			t.Errorf("source %q, want %q", got, want)
		}
	}
}

func flipLast(b []byte) { b[len(b)-1] ^= 1 }

func TestWebAccountOpens(t *testing.T) {
	f := loadFixture(t)
	payload := bytes.Clone(f.Payload)
	a, err := Unlock(toJSON(t, f.Account), payload)
	if err != nil {
		t.Fatal(err)
	}
	clear(payload) // Nothing after unlock needs the payload, its signing seeds least of all.
	if a.DefaultCalendarID != "personal-alice" || len(strings.Fields(a.SafetyNumber)) != 6 {
		t.Fatalf("account view: %q %q", a.DefaultCalendarID, a.SafetyNumber)
	}
	c, err := a.OpenCollection(f.Calendar)
	if err != nil {
		t.Fatal(err)
	}
	if name, _, err := c.Metadata(); err != nil || name != "Calendar" {
		t.Fatalf("metadata: %q %v", name, err)
	}
	view, err := a.ReadPersonalItem(toJSON(t, f.Calendar), toJSON(t, f.Event))
	if err != nil || view["title"] != "Dentist" || view["notes"] != "bring the form" || view["date"] != "2026-12-20T12:00:00Z" || view["editable"] != true {
		t.Fatalf("event: %v %v", view, err)
	}
	view, err = a.ReadPersonalItem(toJSON(t, f.Tasks), toJSON(t, f.Task))
	if err != nil || view["title"] != "Pay rent" || view["date"] != "2026-12-31" {
		t.Fatalf("task: %v %v", view, err)
	}

	seed, inbox, cached := a.AccountSeed, a.InboxSeed, a.Collections
	if len(inbox) != 32 || bytes.Equal(inbox, make([]byte, 32)) || a.InboxVersion != 1 {
		t.Fatal("no inbox key after unlock")
	}
	keys := []*contentkey.CalendarKey{}
	for _, c := range cached {
		keys = append(keys, c.Key)
	}
	a.Wipe()
	if !bytes.Equal(seed, make([]byte, 32)) || !bytes.Equal(inbox, make([]byte, 32)) || a.AccountSeed != nil || a.InboxSeed != nil || a.Collections != nil {
		t.Fatal("wipe kept the account or inbox key")
	}
	if len(keys) != 2 {
		t.Fatalf("%d cached collections", len(keys))
	}
	for _, k := range keys {
		if *k != (contentkey.CalendarKey{}) {
			t.Fatal("wipe kept a collection key")
		}
	}
	if _, err := a.ReadPersonalItem(toJSON(t, f.Calendar), toJSON(t, f.Event)); err == nil {
		t.Fatal("a wiped account still reads")
	}
	a.Wipe() // A second wipe is harmless.
}

// Every way a key leaves the cache zeroes it; the collection just opened keeps working.
func TestCachedKeysAreWipedWhenDropped(t *testing.T) {
	f := loadFixture(t)
	a := f.unlock(t)
	event := toJSON(t, f.Event)
	open := func(pad int) *Collection {
		t.Helper()
		// Trailing spaces make another snapshot of the same calendar.
		c, _, err := a.ItemInputs(append(toJSON(t, f.Calendar), bytes.Repeat([]byte(" "), pad)...), event)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	works := func(c *Collection) {
		t.Helper()
		if view, err := c.ReadItem(f.Event); err != nil || view["title"] != "Dentist" {
			t.Fatalf("the open collection stopped working: %v", err)
		}
	}
	var keys []*contentkey.CalendarKey
	wiped := func(when string) {
		t.Helper()
		for i, k := range keys {
			if *k != (contentkey.CalendarKey{}) {
				t.Fatalf("%s kept cached key %d", when, i)
			}
		}
		keys = nil
	}

	for i := range 32 {
		keys = append(keys, open(i).Key)
	}
	works(open(0)) // A full cache still serves what it holds.
	last := open(32)
	wiped("a full cache")
	works(last)
	if len(a.Collections) != 1 {
		t.Fatalf("%d collections after a full cache", len(a.Collections))
	}

	keys = append(keys, last.Key)
	if err := a.LoadPins(f.Account.Pins); err != nil {
		t.Fatal(err)
	}
	wiped("LoadPins")
	works(open(0))
}

func TestItemRefusesTooManyWorkerKeys(t *testing.T) {
	item := loadFixture(t).Event
	item.WorkerKeys = make([]WorkerKey, MaxWorkerKeys)
	if _, err := ParseItem(toJSON(t, item)); err != nil {
		t.Fatal(err)
	}
	item.WorkerKeys = append(item.WorkerKeys, WorkerKey{})
	if _, err := ParseItem(toJSON(t, item)); err == nil {
		t.Fatal("parsed 17 worker keys")
	}
}

func TestUnlockRefusesTamperedRecords(t *testing.T) {
	for name, change := range map[string]func(*AccountSnapshot){
		"bundle":        func(s *AccountSnapshot) { flipLast(s.Bundles[0]) },
		"device":        func(s *AccountSnapshot) { flipLast(s.Devices[0]) },
		"slot":          func(s *AccountSnapshot) { flipLast(s.Slots[0]) },
		"no devices":    func(s *AccountSnapshot) { s.Devices = nil },
		"swapped kinds": func(s *AccountSnapshot) { s.Devices, s.Slots = s.Slots, s.Devices },
		"account wrap":  func(s *AccountSnapshot) { flipLast(s.AccountWrap) },
		"wrap record":   func(s *AccountSnapshot) { flipLast(s.AccountWrapRecord) },
		"inbox wrap":    func(s *AccountSnapshot) { flipLast(s.InboxWrap) },
		"pin record":    func(s *AccountSnapshot) { flipLast(s.Pins[len(s.Pins)-1].Record) },
		"pin payload":   func(s *AccountSnapshot) { flipLast(s.Pins[len(s.Pins)-1].Sealed) },
		"pin genesis":   func(s *AccountSnapshot) { s.Pins = s.Pins[1:] },
		"no pins":       func(s *AccountSnapshot) { s.Pins = nil },
		"account":       func(s *AccountSnapshot) { s.Account = "carol" },
		"org":           func(s *AccountSnapshot) { s.Org = "org-b" },
	} {
		f := loadFixture(t)
		change(&f.Account)
		if a, err := Unlock(toJSON(t, f.Account), f.Payload); err == nil || a != nil {
			t.Errorf("%s: unlocked", name)
		}
	}
}

func TestUnlockRefusesAnotherIdentity(t *testing.T) {
	f := loadFixture(t)
	if _, err := Unlock(toJSON(t, f.Other), f.OtherPayload); err != nil {
		t.Fatal("the other account does not unlock:", err)
	}
	if _, err := Unlock(toJSON(t, f.Account), f.OtherPayload); err == nil {
		t.Fatal("unlocked with another account's payload")
	}
	if _, err := Unlock(toJSON(t, f.Other), f.Payload); err == nil {
		t.Fatal("unlocked another account's records")
	}
	pin := bytes.Clone(f.Payload)
	flipLast(pin)
	if _, err := Unlock(toJSON(t, f.Account), pin); err == nil {
		t.Fatal("unlocked with a payload pinning another identity")
	}
	// Records that verify on their own, reusing this browser's public keys under a new identity.
	slot, device, signer, err := BrowserKeys(f.Payload)
	if err != nil {
		t.Fatal(err)
	}
	enroll := func(identity *hybridsig.PrivateKey, payload []byte) error {
		b, err := contentkey.BuildWebEnrollment(contentkey.WebEnrollmentInput{Org: "org-a", Account: "alice", Email: "alice@example.test",
			CalendarID: "personal-alice", TaskListID: "tasks-alice",
			Device:     contentkey.Device{ID: WebDeviceID, Kind: contentkey.ClientWebKeyring, XWing: device.PublicKey(), Signing: signer.Public().Bytes()},
			SlotPublic: slot.PublicKey(), Wrapped: []byte{1}}, identity)
		if err != nil {
			t.Fatal(err)
		}
		_, err = Unlock(toJSON(t, AccountSnapshot{Org: "org-a", Account: "alice", Bundles: [][]byte{b.Bundle}, Devices: [][]byte{b.Device},
			Slots: [][]byte{b.Descriptor}, Pins: []PinSnapshot{{Record: b.Pins, Sealed: b.PinsSealed, AccountKeyVersion: 1}},
			AccountWrap: b.AccountWrap, AccountWrapRecord: b.AccountWrapRecord, InboxWrap: b.InboxWrap}), payload)
		return err
	}
	identity, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if enroll(identity, f.Payload) == nil {
		t.Fatal("unlocked records signed by a substituted identity")
	}
	// The same records open under a payload that pins them: only the pin refused them.
	pinned := append(bytes.Clone(f.Payload[:129]), IdentityFingerprint(1, identity.Public().Bytes())...)
	if err := enroll(identity, pinned); err != nil {
		t.Fatal("control:", err)
	}
}

func TestCollectionRefusesTamperedRecords(t *testing.T) {
	a := loadFixture(t).unlock(t)
	for name, change := range map[string]func(*webFixture){
		"chain":            func(f *webFixture) { flipLast(f.Calendar.Chain[0]) },
		"chain head":       func(f *webFixture) { flipLast(f.Calendar.Chain[len(f.Calendar.Chain)-1]) },
		"another chain":    func(f *webFixture) { f.Calendar.Chain = f.Tasks.Chain },
		"another id":       func(f *webFixture) { f.Calendar.ID = f.Tasks.ID },
		"wrap record":      func(f *webFixture) { flipLast(f.Calendar.WrapRecord) },
		"wrapped seed":     func(f *webFixture) { flipLast(f.Calendar.WrappedSeed) },
		"another's wrap":   func(f *webFixture) { f.Calendar.WrappedSeed = f.Tasks.WrappedSeed },
		"grant":            func(f *webFixture) { flipLast(f.Calendar.Grants[0]) },
		"unpinned contact": func(f *webFixture) { f.Calendar.Contacts["carol"] = ContactChains{f.Other.Bundles, f.Other.Devices} },
	} {
		f := loadFixture(t)
		change(f)
		if _, err := a.OpenCollection(f.Calendar); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
	f := loadFixture(t)
	other, err := Unlock(toJSON(t, f.Other), f.OtherPayload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.OpenCollection(f.Tasks); err == nil {
		t.Fatal("another account opened the collection")
	}
	flipLast(f.Calendar.Metadata)
	c, err := a.OpenCollection(f.Calendar)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Metadata(); err == nil {
		t.Fatal("opened changed metadata")
	}
}

func TestItemRefusesTampering(t *testing.T) {
	f := loadFixture(t)
	c, err := f.unlock(t).OpenCollection(f.Calendar)
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*PersonalItem){
		"sealed":       func(i *PersonalItem) { flipLast(i.Sealed) },
		"no parts":     func(i *PersonalItem) { i.Sealed = nil },
		"uid":          func(i *PersonalItem) { i.UID = "event-2" },
		"another item": func(i *PersonalItem) { i.Sealed = f.Task.Sealed },
		"time": func(i *PersonalItem) {
			i.Skeleton = strings.Replace(i.Skeleton, "20261220T120000Z", "20261220T110000Z", 1)
		},
	} {
		item := loadFixture(t).Event
		change(&item)
		if view, err := c.ReadItem(item); err == nil {
			t.Errorf("%s: opened as %v", name, view)
		}
	}
}
