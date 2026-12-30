package mobile

import (
	"encoding/json"
	"runtime"
	"sync"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
)

// Account is a member's unlocked account, opened read-only by the code the browser runs
// (clientcore.Unlock). It holds the account key and no signing seed. Close clears that key and
// the key of every Calendar opened from it; every later call on either fails. Kotlin may call
// an account and its calendars from several threads: one lock covers them all.
type Account struct {
	handles
	core *clientcore.UnlockedAccount // nil once closed

	safetyNumber, defaultCalendarID, address string
	writer                                   *clientcore.WriterRegistration // UnlockAccountForWriting's, nil otherwise
}

// handles are the calendars opened from one Account or KeptAccount, and the lock that covers it and
// them. A Calendar points into its parent, which so stays reachable as long as the calendar does.
type handles struct {
	mu        sync.Mutex
	calendars map[*Calendar]struct{}
}

// add makes the handle for a calendar just opened. It runs under the lock.
func (h *handles) add(core *clientcore.Collection) *Calendar {
	c := &Calendar{parent: h, core: core}
	if h.calendars == nil {
		h.calendars = map[*Calendar]struct{}{}
	}
	h.calendars[c] = struct{}{}
	runtime.AddCleanup(c, func(k *clientcore.Collection) { k.Wipe() }, core)
	return c
}

// closeAll closes every calendar. It runs under the lock.
func (h *handles) closeAll() {
	for c := range h.calendars {
		c.wipe()
	}
	h.calendars = nil
}

// UnlockAccount verifies the served account records (JSON, clientcore.AccountSnapshot) against
// the member's opened keyring payload and opens the account.
//
// It is for the moment of sign-in only. The payload must never be stored to open the account
// again later: it also holds the web's signing seeds, so it is consumed: it is zeroed before
// UnlockAccount returns, whether or not it succeeds, and nothing of it is kept or returned.
// gomobile passes a Java array by reference, so this zeroes Kotlin's array as well.
func UnlockAccount(served, payload []byte) (*Account, error) {
	return unlock(served, payload, func(*clientcore.UnlockedAccount) *clientcore.WriterRegistration { return nil })
}

// unlock opens the account and lets register use the payload before it is zeroed.
func unlock(served, payload []byte, register func(*clientcore.UnlockedAccount) *clientcore.WriterRegistration) (*Account, error) {
	defer clear(payload)
	return runWithin(clientcore.MaxAccountInput, [][]byte{served, payload}, func() (*Account, error) {
		core, err := clientcore.Unlock(served, payload)
		if err != nil {
			return nil, err
		}
		core.ForKeeping = true
		a := &Account{core: core, safetyNumber: core.SafetyNumber, defaultCalendarID: core.DefaultCalendarID,
			address: string(core.Address()), writer: register(core)}
		// The backstop for an account Kotlin forgets to Close.
		runtime.AddCleanup(a, func(c *clientcore.UnlockedAccount) { c.Wipe() }, core)
		return a, nil
	})
}

// SafetyNumber is the account's own displayed safety number. It is public and stays readable.
func (a *Account) SafetyNumber() string { return a.safetyNumber }

// DefaultCalendarID is the member's personal default calendar, from the account's signed pins.
func (a *Account) DefaultCalendarID() string { return a.defaultCalendarID }

// Address is the member's own address as invitations name them, from the account's verified
// directory record, "" when it has none. It is what ExpandSkeleton takes as self.
func (a *Account) Address() string { return a.address }

// OpenCalendar verifies a served calendar (JSON, clientcore.CollectionSnapshot) and opens its
// current key into a Calendar handle.
func (a *Account) OpenCalendar(served []byte) (*Calendar, error) {
	defer runtime.KeepAlive(a) // The collector's backstop must not clear a key in use.
	return runWithin(clientcore.MaxAccountInput, [][]byte{served}, func() (*Calendar, error) {
		var row clientcore.CollectionSnapshot
		if err := json.Unmarshal(served, &row); err != nil {
			return nil, err
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.core == nil {
			return nil, errFailed
		}
		core, err := a.core.OpenCollection(row)
		if err != nil {
			return nil, err
		}
		return a.add(core), nil
	})
}

// Close clears the account key and closes every calendar opened from the account.
func (a *Account) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closeAll()
	if a.core != nil {
		a.core.Wipe()
		a.core = nil
	}
}

// Calendar is one verified calendar's key. The handle never gives the key out: only Account.Keep
// does, in the keys record the app seals and stores.
type Calendar struct {
	parent *handles               // its lock guards core
	core   *clientcore.Collection // nil once closed
}

// read runs op under the parent's lock, and fails once the calendar or its parent is closed.
func read[T any](c *Calendar, in [][]byte, op func(*clientcore.Collection) (T, error)) (T, error) {
	defer runtime.KeepAlive(c) // The collector's backstop must not clear a key in use.
	return runWithin(clientcore.MaxObjectInput, in, func() (T, error) {
		c.parent.mu.Lock()
		defer c.parent.mu.Unlock()
		if c.core == nil {
			var zero T
			return zero, errFailed
		}
		return op(c.core)
	})
}

// Name opens the calendar's sealed name, "" when nobody with the authority vouches for it.
func (c *Calendar) Name() (string, error) {
	return read(c, nil, func(core *clientcore.Collection) (string, error) {
		return core.Name()
	})
}

// OpenObject opens one served object (JSON, clientcore.PersonalItem) and returns the view the
// browser reads (clientcore.Collection.ReadItem) as JSON. The result is plaintext: Kotlin keeps
// it no longer than the screen needs it.
func (c *Calendar) OpenObject(served []byte) ([]byte, error) {
	return read(c, [][]byte{served}, func(core *clientcore.Collection) ([]byte, error) {
		item, err := clientcore.ParseItem(served)
		if err != nil {
			return nil, err
		}
		view, err := core.ReadItem(item)
		if err != nil {
			return nil, err
		}
		return json.Marshal(view)
	})
}

// Close clears the calendar's key. Its account stays open.
func (c *Calendar) Close() {
	if c.parent == nil { // An empty handle from the generated Java constructor.
		return
	}
	c.parent.mu.Lock()
	defer c.parent.mu.Unlock()
	delete(c.parent.calendars, c)
	c.wipe()
}

// wipe runs under the parent's lock.
func (c *Calendar) wipe() {
	if c.core != nil {
		c.core.Wipe()
		c.core = nil
	}
}
