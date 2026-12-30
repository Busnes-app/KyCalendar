package mobile

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// webAccount is what the browser module enrolled, shared and sealed (clientcore's testdata).
type webAccount struct {
	Payload         []byte
	Account         clientcore.AccountSnapshot
	Calendar, Tasks clientcore.CollectionSnapshot
	Event, Task     clientcore.PersonalItem
	OtherPayload    []byte
	Other           clientcore.AccountSnapshot
}

func loadWebAccount(t *testing.T) *webAccount {
	t.Helper()
	raw, err := os.ReadFile("../internal/clientcore/testdata/web-account.json")
	if err != nil {
		t.Fatal(err)
	}
	f := &webAccount{}
	if err := json.Unmarshal(raw, f); err != nil {
		t.Fatal(err)
	}
	return f
}

func asJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (f *webAccount) open(t *testing.T) (*Account, *Calendar) {
	t.Helper()
	a, err := UnlockAccount(asJSON(t, f.Account), bytes.Clone(f.Payload))
	if err != nil {
		t.Fatal(err)
	}
	c, err := a.OpenCalendar(asJSON(t, f.Calendar))
	if err != nil {
		t.Fatal(err)
	}
	return a, c
}

func TestAccountReadsWhatTheWebSealed(t *testing.T) {
	f := loadWebAccount(t)
	payload := bytes.Clone(f.Payload)
	a, err := UnlockAccount(asJSON(t, f.Account), payload)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if !bytes.Equal(payload, make([]byte, len(payload))) {
		t.Fatal("unlock left the payload, with its signing seeds, in place")
	}
	if a.DefaultCalendarID() != "personal-alice" || len(strings.Fields(a.SafetyNumber())) != 6 {
		t.Fatalf("account: %q %q", a.DefaultCalendarID(), a.SafetyNumber())
	}
	if a.Address() != "mailto:alice@example.test" {
		t.Fatalf("address %q", a.Address())
	}
	for _, want := range []struct {
		row         clientcore.CollectionSnapshot
		item        clientcore.PersonalItem
		name, title string
	}{{f.Calendar, f.Event, "Calendar", "Dentist"}, {f.Tasks, f.Task, "Tasks", "Pay rent"}} {
		c, err := a.OpenCalendar(asJSON(t, want.row))
		if err != nil {
			t.Fatal(err)
		}
		if name, err := c.Name(); err != nil || name != want.name {
			t.Fatalf("name %q %v", name, err)
		}
		out, err := c.OpenObject(asJSON(t, want.item))
		var view struct{ Title string }
		if err != nil || json.Unmarshal(out, &view) != nil || view.Title != want.title {
			t.Fatalf("object %s %v", out, err)
		}
		// Another calendar's object doesn't open under this one's key.
		wrong := f.Task
		if want.name == "Tasks" {
			wrong = f.Event
		}
		if _, err := c.OpenObject(asJSON(t, wrong)); err != errFailed {
			t.Fatalf("another calendar's object: %v", err)
		}
	}
}

func TestAccountRefusesTamperingAndTheWrongAccount(t *testing.T) {
	for name, change := range map[string]func(*webAccount){
		"bundle":        func(f *webAccount) { f.Account.Bundles[0][len(f.Account.Bundles[0])-1] ^= 1 },
		"account wrap":  func(f *webAccount) { f.Account.AccountWrap[0] ^= 1 },
		"pins":          func(f *webAccount) { f.Account.Pins[0].Sealed[0] ^= 1 },
		"wrong payload": func(f *webAccount) { f.Payload = f.OtherPayload },
		"wrong records": func(f *webAccount) { f.Account = f.Other },
		"short payload": func(f *webAccount) { f.Payload = f.Payload[:128] },
	} {
		f := loadWebAccount(t)
		change(f)
		a, err := UnlockAccount(asJSON(t, f.Account), f.Payload)
		if err != errFailed || a != nil {
			t.Errorf("%s: unlocked (%v)", name, err)
		}
		if !bytes.Equal(f.Payload, make([]byte, len(f.Payload))) {
			t.Errorf("%s: a refused unlock left the payload in place", name)
		}
	}
	f := loadWebAccount(t)
	a, c := f.open(t)
	defer a.Close()
	other, err := UnlockAccount(asJSON(t, f.Other), f.OtherPayload)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.OpenCalendar(asJSON(t, f.Tasks)); err != errFailed {
		t.Fatalf("another account opened the calendar: %v", err)
	}
	item := loadWebAccount(t).Event
	item.Sealed[len(item.Sealed)-1] ^= 1
	if _, err := c.OpenObject(asJSON(t, item)); err != errFailed {
		t.Fatalf("changed object: %v", err)
	}
	row := loadWebAccount(t).Calendar
	row.Chain[0][len(row.Chain[0])-1] ^= 1
	if _, err := a.OpenCalendar(asJSON(t, row)); err != errFailed {
		t.Fatalf("changed chain: %v", err)
	}
	row = loadWebAccount(t).Calendar
	row.Metadata[len(row.Metadata)-1] ^= 1
	renamed, err := a.OpenCalendar(asJSON(t, row))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := renamed.Name(); err != errFailed {
		t.Fatalf("changed metadata: %v", err)
	}
	if _, err := a.OpenCalendar(make([]byte, clientcore.MaxAccountInput+1)); err != errFailed {
		t.Fatalf("oversized input: %v", err)
	}
}

func TestObjectLimits(t *testing.T) {
	f := loadWebAccount(t)
	a, c := f.open(t)
	defer a.Close()
	// Trailing spaces keep it the same valid object, so only its size can be refused.
	pad := func(size int) []byte {
		b := asJSON(t, f.Event)
		return append(b, bytes.Repeat([]byte(" "), size-len(b))...)
	}
	if _, err := c.OpenObject(pad(clientcore.MaxObjectInput)); err != nil {
		t.Fatal("refused an object at the limit:", err)
	}
	if _, err := c.OpenObject(pad(clientcore.MaxObjectInput + 1)); err != errFailed {
		t.Fatalf("oversized object: %v", err)
	}
	item := f.Event
	item.WorkerKeys = make([]clientcore.WorkerKey, clientcore.MaxWorkerKeys)
	if _, err := c.OpenObject(asJSON(t, item)); err != nil {
		t.Fatal("refused 16 worker keys:", err)
	}
	item.WorkerKeys = append(item.WorkerKeys, clientcore.WorkerKey{})
	if _, err := c.OpenObject(asJSON(t, item)); err != errFailed {
		t.Fatalf("17 worker keys: %v", err)
	}
}

func TestAccountCloseClearsEveryKey(t *testing.T) {
	f := loadWebAccount(t)
	a, c := f.open(t)
	closed, err := a.OpenCalendar(asJSON(t, f.Tasks))
	if err != nil {
		t.Fatal(err)
	}
	seed, key, closedKey := a.core.AccountSeed, c.core.Key, closed.core.Key
	closed.Close()
	if *closedKey != (contentkey.CalendarKey{}) {
		t.Fatal("Calendar.Close kept its key")
	}
	if _, err := closed.OpenObject(asJSON(t, f.Task)); err != errFailed {
		t.Fatalf("closed calendar opened an object: %v", err)
	}
	if _, err := c.OpenObject(asJSON(t, f.Event)); err != nil {
		t.Fatal("closing one calendar closed another:", err)
	}
	a.Close()
	if !bytes.Equal(seed, make([]byte, 32)) || *key != (contentkey.CalendarKey{}) {
		t.Fatal("Account.Close kept a key")
	}
	if _, err := a.OpenCalendar(asJSON(t, f.Calendar)); err != errFailed {
		t.Fatalf("closed account opened a calendar: %v", err)
	}
	if _, err := c.Name(); err != errFailed {
		t.Fatalf("name after Close: %v", err)
	}
	if _, err := c.OpenObject(asJSON(t, f.Event)); err != errFailed {
		t.Fatalf("object after Close: %v", err)
	}
	// Closing again, in any order, is harmless.
	c.Close()
	closed.Close()
	a.Close()
	// gobind's empty constructors make handles that hold nothing.
	(&Calendar{}).Close()
	if _, err := (&Calendar{}).Name(); err != errFailed {
		t.Fatalf("empty calendar: %v", err)
	}
	(&Account{}).Close()
	if _, err := (&Account{}).OpenCalendar(asJSON(t, f.Calendar)); err != errFailed {
		t.Fatalf("empty account: %v", err)
	}
}

func TestAccountCloseDuringReads(t *testing.T) {
	f := loadWebAccount(t)
	a, c := f.open(t)
	item := asJSON(t, f.Event)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 50 {
				if out, err := c.OpenObject(item); err == nil && !bytes.Contains(out, []byte("Dentist")) {
					t.Errorf("a read raced Close: %s", out)
				}
			}
		})
	}
	a.Close()
	wg.Wait()
	if _, err := c.OpenObject(item); err != errFailed {
		t.Fatal("read after Close")
	}
}

// A new exported method is a deliberate change here. None gives a key out but KeptRecords.TakeKeys.
func TestHandlesExportWhatTheyShould(t *testing.T) {
	for v, want := range map[any][]string{
		&Account{}:     {"Address", "Close", "DefaultCalendarID", "Follows", "Keep", "OpenCalendar", "SafetyNumber", "WriterRegistration"},
		&Calendar{}:    {"Close", "Name", "OpenObject", "SealDeleteOccurrence", "SealEditEvent", "SealEditTask", "SealNewEvent", "SealNewTask", "WriteRefusal"},
		&KeptRecords{}: {"Close", "Floor", "LeftOut", "TakeKeys"},
		&KeptAccount{}: {"Close", "Floor", "OpenCalendar"},
	} {
		var got []string
		typ := reflect.TypeOf(v)
		for i := range typ.NumMethod() {
			got = append(got, typ.Method(i).Name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%v exports %v", typ, got)
		}
	}
}
