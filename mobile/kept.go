package mobile

import (
	"bytes"
	"encoding/json"
	"errors"
	"runtime"
	"sync"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
)

// runKept is runWithin for the calls about kept keys: they fail with one of the fixed words of
// clientcore.Refusal, which the app picks its message by, and "failed" for everything else.
func runKept[T any](in [][]byte, op func() (T, error)) (T, error) {
	why := clientcore.RefusedFailed
	out, err := runWithin(clientcore.MaxAccountInput, in, func() (T, error) {
		out, err := op()
		errors.As(err, &why)
		return out, err
	})
	if err != nil {
		return out, why
	}
	return out, nil
}

// KeptRecords are the two records Account.Keep makes for the app to seal and store. The app never
// reads them.
type KeptRecords struct {
	mu             sync.Mutex
	keys           []byte // nil once taken or closed
	floor, leftOut []byte
}

// Keep makes the records OpenKept needs to open the calendars again after a restart: of every
// calendar now open from the account, one handle each. floor is the record kept so far, empty only
// when there is none. If the account doesn't follow it, Keep fails with "account" and makes nothing.
func (a *Account) Keep(floor []byte) (*KeptRecords, error) {
	defer runtime.KeepAlive(a)
	return runKept([][]byte{floor}, func() (*KeptRecords, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.core == nil {
			return nil, errFailed
		}
		var open []*clientcore.Collection
		for c := range a.calendars {
			open = append(open, c.core)
		}
		kept, err := a.core.Keep(open, floor)
		if err != nil {
			return nil, err
		}
		r := &KeptRecords{keys: kept.Keys, floor: kept.Floor}
		clearOnCollect(r, kept.Keys)
		if r.leftOut, err = json.Marshal(kept.LeftOut); err != nil {
			r.Close()
			return nil, err
		}
		return r, nil
	})
}

// Follows checks the floor of an earlier sign-in against the account as it was unlocked now: it
// fails with "account" when the account is another one or its records are older. A calendar that is
// older than the floor doesn't fail here; Keep leaves it out.
func (a *Account) Follows(floor []byte) error {
	defer runtime.KeepAlive(a)
	_, err := runKept([][]byte{floor}, func() (struct{}, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.core == nil {
			return struct{}{}, errFailed
		}
		return struct{}{}, a.core.Follows(floor)
	})
	return err
}

// TakeKeys returns the keys record and clears Go's copy; a second call fails. It holds calendar
// keys: Kotlin seals it under Android Keystore and zeroes its own copy.
func (r *KeptRecords) TakeKeys() ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.keys == nil {
		return nil, errFailed
	}
	out := bytes.Clone(r.keys)
	clear(r.keys)
	r.keys = nil
	return out, nil
}

// Floor is the floor record. It holds no secret; the app stores it before the keys.
func (r *KeptRecords) Floor() []byte { return bytes.Clone(r.floor) }

// LeftOut is a JSON object of the open calendars without a kept key, each ID with its fixed word:
// "shared" or "older".
func (r *KeptRecords) LeftOut() []byte { return bytes.Clone(r.leftOut) }

// Close clears the keys record if it was never taken.
func (r *KeptRecords) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.keys)
	r.keys = nil
}

// KeptAccount opens calendars from the kept keys, without the member's keyring payload. It holds
// no account key. Close clears the kept keys and the key of every Calendar opened from it.
type KeptAccount struct {
	handles
	core *clientcore.KeptAccount // nil once closed
}

// OpenKept verifies the served account records (JSON, clientcore.AccountSnapshot, without its
// wraps and pins) against the stored floor and opens the kept keys. It zeroes keys before it
// returns, whether or not it succeeds, as UnlockAccount does with the payload.
func OpenKept(served, floor, keys []byte) (*KeptAccount, error) {
	defer clear(keys)
	return runKept([][]byte{served, floor, keys}, func() (*KeptAccount, error) {
		core, err := clientcore.OpenKept(served, floor, keys)
		if err != nil {
			return nil, err
		}
		k := &KeptAccount{core: core}
		runtime.AddCleanup(k, func(c *clientcore.KeptAccount) { c.Wipe() }, core)
		return k, nil
	})
}

// OpenCalendar verifies a served calendar (JSON, clientcore.CollectionSnapshot) and opens it with
// its kept keys, for reading only.
func (k *KeptAccount) OpenCalendar(served []byte) (*Calendar, error) {
	defer runtime.KeepAlive(k)
	return runKept([][]byte{served}, func() (*Calendar, error) {
		var row clientcore.CollectionSnapshot
		if err := json.Unmarshal(served, &row); err != nil {
			return nil, err
		}
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.core == nil {
			return nil, errFailed
		}
		core, err := k.core.OpenCollection(row)
		if err != nil {
			return nil, err
		}
		return k.add(core), nil
	})
}

// Floor is the new floor record: the account as verified now, and each calendar whose records
// verified since, refused or not. The app stores it before it shows anything of them, and after a
// refusal.
func (k *KeptAccount) Floor() ([]byte, error) {
	defer runtime.KeepAlive(k)
	return runKept(nil, func() ([]byte, error) {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.core == nil {
			return nil, errFailed
		}
		return k.core.Floor()
	})
}

// Close clears the kept keys and closes every calendar opened from them.
func (k *KeptAccount) Close() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.closeAll()
	if k.core != nil {
		k.core.Wipe()
		k.core = nil
	}
}
