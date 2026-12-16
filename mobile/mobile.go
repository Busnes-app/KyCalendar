// Package mobile is the Calendar client core for Android, built with
// `gomobile bind -target=android -javapkg org.kysecurity.calendar.gocore ./mobile`.
//
// It is a thin adapter over internal/clientcore and the Go client packages: Kotlin implements
// none of the Calendar formats (Android design §3.1). Arguments are bounded and copied, failures
// cross the boundary as one generic error, and secrets live in handles whose Close clears them.
// Heap copies made by the runtime or by gomobile's own marshalling can't be guaranteed erased.
// No server package may import it (cmd/server forbiddenImportPrefixes).
package mobile

import (
	"bytes"
	"errors"
	"strings"
	"sync"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// errFailed is the only error Kotlin sees, so no detail about a refused input or key leaks
// into logs or crash reports.
var errFailed = errors.New("calendar operation failed")

// lockedHook runs inside KeyHandle.OpenHandoff while the handle's lock is held. Tests replace it
// to hold an operation open; it does nothing in production.
var lockedHook = func() {}

func run[T any](in [][]byte, op func() (T, error)) (T, error) {
	var zero T
	if !clientcore.Bounded(in...) {
		return zero, errFailed
	}
	out, err := op()
	if err != nil {
		return zero, errFailed
	}
	return out, nil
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
		return &GeneratedKey{seed: seed, public: public}, nil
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

// KeyHandle holds one X-Wing seed for as long as Kotlin keeps it open. Each operation derives
// the key from the seed and drops it, so Close leaves no seed in Go's buffer. Kotlin may call it
// from several threads: Close waits for a running operation and every later one fails.
type KeyHandle struct {
	mu   sync.Mutex
	seed []byte
}

// NewKeyHandle copies seed into a new handle. Kotlin zeroes its own copy afterwards.
func NewKeyHandle(seed []byte) (*KeyHandle, error) {
	return run([][]byte{seed}, func() (*KeyHandle, error) {
		h := &KeyHandle{seed: bytes.Clone(seed)}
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
		return &Split{skeleton: skel, base: base}, nil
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
		if version < 1 {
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
