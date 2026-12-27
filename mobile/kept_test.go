package mobile

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

func keep(t *testing.T, a *Account, floor []byte) (keys, next []byte, leftOut string) {
	t.Helper()
	r, err := a.Keep(floor)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if keys, err = r.TakeKeys(); err != nil {
		t.Fatal(err)
	}
	return keys, r.Floor(), string(r.LeftOut())
}

// After a restart the kept calendar opens and reads without the payload; the shared one doesn't.
func TestKeptKeysOpenAfterARestart(t *testing.T) {
	f := loadWebAccount(t)
	a, _ := f.open(t) // Opens the calendar shared with somebody else.
	defer a.Close()
	if _, err := a.OpenCalendar(asJSON(t, f.Tasks)); err != nil {
		t.Fatal(err)
	}
	keys, floor, leftOut := keep(t, a, nil)
	if leftOut != `{"personal-alice":"shared"}` {
		t.Fatalf("left out %s", leftOut)
	}
	if err := a.Follows(floor); err != nil {
		t.Fatal(err)
	}
	if _, again, _ := keep(t, a, floor); !bytes.Equal(again, floor) {
		t.Fatal("nothing changed, but the floor did")
	}

	served := f.Account // As a client that kept its keys asks for it: public records alone.
	served.Pins, served.AccountWrap, served.AccountWrapRecord, served.InboxWrap = nil, nil, nil, nil
	given := bytes.Clone(keys)
	k, err := OpenKept(asJSON(t, served), floor, given)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	if !bytes.Equal(given, make([]byte, len(given))) {
		t.Error("OpenKept left the keys in place")
	}
	c, err := k.OpenCalendar(asJSON(t, f.Tasks))
	if err != nil {
		t.Fatal(err)
	}
	if name, err := c.Name(); err != nil || name != "Tasks" {
		t.Errorf("name %q %v", name, err)
	}
	out, err := c.OpenObject(asJSON(t, f.Task))
	var view struct{ Title string }
	if err != nil || json.Unmarshal(out, &view) != nil || view.Title != "Pay rent" {
		t.Errorf("object %s %v", out, err)
	}
	if next, err := k.Floor(); err != nil || !bytes.Equal(next, floor) {
		t.Errorf("floor after opening what was kept: %v", err)
	}
	if c, err := k.OpenCalendar(asJSON(t, f.Calendar)); err != clientcore.RefusedNewKey || c != nil {
		t.Errorf("a calendar that wasn't kept: %v", err)
	}
	granted := f.Tasks
	granted.Grants = [][]byte{{1}}
	if _, err := k.OpenCalendar(asJSON(t, granted)); err != clientcore.RefusedShared {
		t.Errorf("a calendar shared since: %v", err)
	}
}

// Every failure crosses as one of the fixed words, and the keys are zeroed on each of them.
func TestKeptFailuresAreFixedWords(t *testing.T) {
	f := loadWebAccount(t)
	a, _ := f.open(t)
	defer a.Close()
	keys, floor, _ := keep(t, a, nil)
	other, err := UnlockAccount(asJSON(t, f.Other), bytes.Clone(f.OtherPayload))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.Follows(floor); err != clientcore.RefusedAccount {
		t.Errorf("another account follows: %v", err)
	}
	if r, err := other.Keep(floor); err != clientcore.RefusedAccount || r != nil {
		t.Errorf("another account kept: %v", err)
	}
	large := make([]byte, clientcore.MaxAccountInput+1)
	for name, tc := range map[string]struct {
		served, floor, keys []byte
		want                error
	}{
		"another account":  {asJSON(t, f.Other), floor, keys, clientcore.RefusedAccount},
		"not JSON":         {[]byte("{"), floor, keys, clientcore.RefusedFailed},
		"no floor":         {asJSON(t, f.Account), nil, keys, clientcore.RefusedFailed},
		"changed keys":     {asJSON(t, f.Account), floor, append(bytes.Clone(keys), 1), clientcore.RefusedFailed},
		"oversized served": {large, floor, keys, clientcore.RefusedFailed},
		"oversized floor":  {asJSON(t, f.Account), large, keys, clientcore.RefusedFailed},
		"oversized keys":   {asJSON(t, f.Account), floor, bytes.Repeat([]byte{1}, len(large)), clientcore.RefusedFailed},
	} {
		given := bytes.Clone(tc.keys)
		if k, err := OpenKept(tc.served, tc.floor, given); err != tc.want || k != nil {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
		if !bytes.Equal(given, make([]byte, len(given))) {
			t.Errorf("%s: the keys stay in place", name)
		}
	}
	if _, err := a.Keep(large); err != clientcore.RefusedFailed {
		t.Errorf("oversized floor: %v", err)
	}
	if err := a.Follows(nil); err != clientcore.RefusedFailed {
		t.Errorf("follows no floor: %v", err)
	}
	k, err := OpenKept(asJSON(t, f.Account), floor, keys)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	for _, b := range [][]byte{large, []byte("{")} {
		if _, err := k.OpenCalendar(b); err != clientcore.RefusedFailed {
			t.Errorf("calendar input: %v", err)
		}
	}
}

func TestKeptCloseClearsEveryKey(t *testing.T) {
	f := loadWebAccount(t)
	a, c := f.open(t)
	c.Close() // A closed calendar isn't kept.
	tasks := asJSON(t, f.Tasks)
	if _, err := a.OpenCalendar(tasks); err != nil {
		t.Fatal(err)
	}
	r, err := a.Keep(nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(r.LeftOut()) != "{}" {
		t.Errorf("left out %s", r.LeftOut())
	}
	held := r.keys
	keys, err := r.TakeKeys()
	if err != nil || !bytes.Equal(held, make([]byte, len(held))) {
		t.Fatal("TakeKeys kept a copy:", err)
	}
	if _, err := r.TakeKeys(); err == nil {
		t.Error("took the keys twice")
	}
	untaken, err := a.Keep(nil)
	if err != nil {
		t.Fatal(err)
	}
	held = untaken.keys
	untaken.Close()
	if !bytes.Equal(held, make([]byte, len(held))) {
		t.Error("KeptRecords.Close kept the keys")
	}
	if _, err := untaken.TakeKeys(); err == nil {
		t.Error("took keys after Close")
	}
	floor := r.Floor()
	a.Close()
	if _, err := a.Keep(floor); err != clientcore.RefusedFailed {
		t.Errorf("keep after Close: %v", err)
	}
	if err := a.Follows(floor); err != clientcore.RefusedFailed {
		t.Errorf("follows after Close: %v", err)
	}

	k, err := OpenKept(asJSON(t, f.Account), floor, keys)
	if err != nil {
		t.Fatal(err)
	}
	if c, err = k.OpenCalendar(tasks); err != nil {
		t.Fatal(err)
	}
	key := c.core.Key
	k.Close()
	if *key != (contentkey.CalendarKey{}) {
		t.Error("KeptAccount.Close kept a calendar's key")
	}
	if _, err := c.OpenObject(asJSON(t, f.Task)); err != errFailed {
		t.Errorf("object after Close: %v", err)
	}
	if _, err := k.OpenCalendar(tasks); err != clientcore.RefusedFailed {
		t.Errorf("calendar after Close: %v", err)
	}
	if _, err := k.Floor(); err != clientcore.RefusedFailed {
		t.Errorf("floor after Close: %v", err)
	}
	k.Close()
	r.Close()
	// gobind's empty constructors make handles that hold nothing.
	(&KeptAccount{}).Close()
	if _, err := (&KeptAccount{}).OpenCalendar(tasks); err != clientcore.RefusedFailed {
		t.Errorf("empty account: %v", err)
	}
	if _, err := (&KeptAccount{}).Floor(); err != clientcore.RefusedFailed {
		t.Errorf("empty account's floor: %v", err)
	}
	(&KeptRecords{}).Close()
	if _, err := (&KeptRecords{}).TakeKeys(); err == nil {
		t.Error("empty records gave keys")
	}
}
