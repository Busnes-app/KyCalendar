// Package mobile is the Calendar client core for Android, built with
// `gomobile bind -target=android -javapkg org.kysecurity.calendar.gocore ./mobile`.
//
// It is a thin adapter over internal/clientcore and the Go client packages: Kotlin implements
// none of the Calendar formats (Android design §3.1). Arguments are bounded and copied, failures
// cross the boundary as one generic error or a fixed word (clientcore.Refusal), and secrets live in handles whose Close clears them.
// Heap copies made by the runtime or by gomobile's own marshalling can't be guaranteed erased.
// No server package may import it (cmd/server forbiddenImportPrefixes).
package mobile

import (
	"bytes"
	"errors"
	"runtime"
	"strings"
	"sync"
	"time"
	// Zone rules ship inside the AAR, so ExpandSkeleton never depends on the phone's own copy.
	// Each adapter embeds its own (cmd/calendarwasm too), so clientcore stays free of them.
	_ "time/tzdata"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
)

// errFailed is the only error Kotlin sees besides the fixed words of clientcore.Refusal, so no detail about a refused input or key leaks
// into logs or crash reports.
var errFailed = errors.New("calendar operation failed")

// lockedHook runs inside KeyHandle.OpenHandoff while the handle's lock is held. Tests replace it
// to hold an operation open; it does nothing in production.
var lockedHook = func() {}

// maxName bounds the org and account strings Kotlin passes in.
const maxName = 1 << 10

// run bounds the inputs, maps every failure to errFailed and turns a panic into errFailed, so
// nothing crashes the app process or carries detail across the boundary.
func run[T any](in [][]byte, op func() (T, error)) (out T, err error) {
	return runWithin(clientcore.MaxInput, in, op)
}

// runWithin is run with another bound on each input.
func runWithin[T any](limit int, in [][]byte, op func() (T, error)) (out T, err error) {
	defer func() {
		if recover() != nil {
			var zero T
			out, err = zero, errFailed
		}
	}()
	var zero T
	for _, b := range in {
		if len(b) > limit {
			return zero, errFailed
		}
	}
	out, err = op()
	if err != nil {
		return zero, errFailed
	}
	return out, nil
}

// clearOnCollect is the backstop for a handle Kotlin forgets to Close: once the handle is
// unreachable, the garbage collector's cleanup clears its secret buffer.
func clearOnCollect[T any](owner *T, buf []byte) {
	runtime.AddCleanup(owner, func(b []byte) { clear(b) }, buf)
}

// GeneratedKey is a fresh X-Wing key pair. Kotlin takes the seed once, wraps it under Android
// Keystore and zeroes its own copy.
type GeneratedKey struct {
	mu           sync.Mutex
	seed, public []byte
}

// GenerateKey makes a fresh Calendar X-Wing key pair.
func GenerateKey() (*GeneratedKey, error) {
	return run(nil, func() (*GeneratedKey, error) {
		seed, public, err := clientcore.GenerateKeyPair()
		if err != nil {
			return nil, err
		}
		g := &GeneratedKey{seed: seed, public: public}
		clearOnCollect(g, seed)
		return g, nil
	})
}

// PublicKey is the encoded X-Wing public key.
func (g *GeneratedKey) PublicKey() []byte { return bytes.Clone(g.public) }

// TakeSeed returns the seed and clears Go's copy; a second call fails.
func (g *GeneratedKey) TakeSeed() ([]byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.seed == nil {
		return nil, errFailed
	}
	out := bytes.Clone(g.seed)
	clear(g.seed)
	g.seed = nil
	return out, nil
}

// Close clears the seed if it was never taken.
func (g *GeneratedKey) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	clear(g.seed)
	g.seed = nil
}

// KeyHandle holds one X-Wing seed for as long as Kotlin keeps it open, and Close clears that
// buffer. Each operation derives an X-Wing key from the seed. The derived key (a copy of the
// seed and its expanded form inside ky-primitives and crypto/hpke) can't be cleared from here:
// it is left to the garbage collector, within Wave 3 §3.2's limits. Kotlin may call a handle
// from several threads: Close waits for a running operation and every later one fails.
type KeyHandle struct {
	mu   sync.Mutex
	seed []byte
}

// NewKeyHandle copies seed into a new handle. Kotlin zeroes its own copy afterwards.
func NewKeyHandle(seed []byte) (*KeyHandle, error) {
	return run([][]byte{seed}, func() (*KeyHandle, error) {
		h := &KeyHandle{seed: bytes.Clone(seed)}
		clearOnCollect(h, h.seed)
		if _, err := h.publicKey(); err != nil {
			h.Close()
			return nil, err
		}
		return h, nil
	})
}

func (h *KeyHandle) publicKey() ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.seed == nil {
		return nil, errFailed
	}
	key, err := contentkey.KeyPairFromSeed(h.seed)
	if err != nil {
		return nil, err
	}
	return key.PublicKey(), nil
}

// PublicKey is the encoded X-Wing public key for the handle's seed.
func (h *KeyHandle) PublicKey() ([]byte, error) {
	return run(nil, h.publicKey)
}

// OpenHandoff opens an X-Wing sealed handoff addressed to this handle's key.
func (h *KeyHandle) OpenHandoff(info, aad, sealed []byte) ([]byte, error) {
	return run([][]byte{info, aad, sealed}, func() ([]byte, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		lockedHook()
		if h.seed == nil {
			return nil, errFailed
		}
		return clientcore.OpenHandoff(h.seed, info, aad, sealed)
	})
}

// Close clears the seed. Every later operation on the handle fails.
func (h *KeyHandle) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	clear(h.seed)
	h.seed = nil
}

// Split is a holder's object split into its readable skeleton and its plaintext base.
type Split struct {
	mu             sync.Mutex
	skeleton, base []byte
}

// SplitObject splits a holder's iCalendar object (EE3).
func SplitObject(ics []byte) (*Split, error) {
	return run([][]byte{ics}, func() (*Split, error) {
		skel, base, err := clientcore.SplitObject(ics)
		if err != nil {
			return nil, err
		}
		sp := &Split{skeleton: skel, base: base}
		clearOnCollect(sp, base)
		return sp, nil
	})
}

// Skeleton is the part the server can read.
func (s *Split) Skeleton() []byte { return bytes.Clone(s.skeleton) }

// Base is the plaintext content to seal.
func (s *Split) Base() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return bytes.Clone(s.base)
}

// Close clears the plaintext base.
func (s *Split) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.base)
	s.base = nil
}

// IdentitySafetyNumber is the displayed safety number for an identity key: six five-digit
// groups separated by spaces.
func IdentitySafetyNumber(org, account string, version int64, identityKey []byte) (string, error) {
	return run([][]byte{identityKey}, func() (string, error) {
		if version < 1 || len(org) > maxName || len(account) > maxName {
			return "", errFailed
		}
		n, err := contentkey.IdentitySafetyNumber(org, account, uint64(version), identityKey)
		if err != nil {
			return "", err
		}
		g := n.Groups()
		return strings.Join(g[:], " "), nil
	})
}

// ExpandSkeleton expands a readable skeleton's events over [fromMillis, toMillis) for a viewer in
// zone (an IANA name) and returns JSON occurrences (clientcore.Occurrence). Kotlin lays them out
// and never reads the format itself. self is the viewer's own address (Account.Address): only with
// it does an occurrence say that they declined it; "" when the app doesn't have it.
func ExpandSkeleton(skeleton []byte, fromMillis, toMillis int64, zone, self string) ([]byte, error) {
	return run([][]byte{skeleton}, func() ([]byte, error) {
		return clientcore.ExpandSkeleton(bytes.Clone(skeleton), time.UnixMilli(fromMillis), time.UnixMilli(toMillis), zone, itip.Address(self))
	})
}

// splitAndClear splits a freshly built plaintext object into a Split handle and clears the
// object: only the handle keeps the content to seal.
func splitAndClear(ics []byte, err error) (*Split, error) {
	defer clear(ics)
	if err != nil {
		return nil, err
	}
	skel, base, err := clientcore.SplitObject(ics)
	if err != nil {
		return nil, err
	}
	sp := &Split{skeleton: skel, base: base}
	clearOnCollect(sp, base)
	return sp, nil
}

// NewEvent builds a new event from the editor's fields (JSON, calendar.EventFields) and returns
// it split for sealing (EE3).
func NewEvent(fields []byte, nowMillis int64) (*Split, error) {
	return run([][]byte{fields}, func() (*Split, error) {
		return splitAndClear(clientcore.NewEvent(bytes.Clone(fields), time.UnixMilli(nowMillis)))
	})
}

// EditEvent applies the editor's edit (JSON, clientcore.EventEdit) to an opened event object and
// returns the result split for sealing.
func EditEvent(ics, edit []byte, nowMillis int64) (*Split, error) {
	return run([][]byte{ics, edit}, func() (*Split, error) {
		return splitAndClear(clientcore.EditEvent(bytes.Clone(ics), bytes.Clone(edit), time.UnixMilli(nowMillis)))
	})
}

// DeleteOccurrence removes one occurrence of an opened recurring event and returns the result
// split for sealing. A nil Split with no error means it was the last occurrence: delete the
// whole object instead.
func DeleteOccurrence(ics []byte, recurrenceID string, nowMillis int64) (*Split, error) {
	return run([][]byte{ics, []byte(recurrenceID)}, func() (*Split, error) {
		out, err := clientcore.DeleteOccurrence(bytes.Clone(ics), recurrenceID, time.UnixMilli(nowMillis))
		if errors.Is(err, clientcore.ErrDeleteWhole) {
			return nil, nil
		}
		return splitAndClear(out, err)
	})
}

// NewTask builds a new task from the editor's fields (JSON, tasks.Fields) and returns it split
// for sealing (EE3).
func NewTask(fields []byte, nowMillis int64) (*Split, error) {
	return run([][]byte{fields}, func() (*Split, error) {
		return splitAndClear(clientcore.NewTask(bytes.Clone(fields), time.UnixMilli(nowMillis)))
	})
}

// EditTask applies the editor's fields (JSON, tasks.Fields) to an opened task object for a viewer
// in zone and returns the result split for sealing.
func EditTask(ics, fields []byte, zone string, nowMillis int64) (*Split, error) {
	return run([][]byte{ics, fields, []byte(zone)}, func() (*Split, error) {
		return splitAndClear(clientcore.EditTask(bytes.Clone(ics), bytes.Clone(fields), zone, time.UnixMilli(nowMillis)))
	})
}
