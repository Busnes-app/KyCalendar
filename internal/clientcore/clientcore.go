// Package clientcore holds the Calendar client operations that both client adapters call: the
// browser's syscall/js module (cmd/calendarwasm) and the Android gomobile binding (mobile).
// Every operation takes and returns bytes and plain values, so an adapter only copies across its
// own boundary. No server package may import it (cmd/server forbiddenImportPrefixes).
package clientcore

import (
	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// MaxInput bounds every byte argument an adapter passes in.
const MaxInput = calendar.MaxObjectSize

// Bounded reports whether every argument fits MaxInput.
func Bounded(in ...[]byte) bool {
	for _, b := range in {
		if len(b) > MaxInput {
			return false
		}
	}
	return true
}

// GenerateKeyPair makes a fresh Calendar X-Wing key pair and returns its seed and public key.
// The caller owns the seed and must clear it once it is wrapped. The key pair made here keeps
// its own copy of the seed and expanded key inside ky-primitives, which the garbage collector
// frees without clearing.
func GenerateKeyPair() (seed, public []byte, err error) {
	key, err := contentkey.NewKeyPair()
	if err != nil {
		return nil, nil, err
	}
	return key.Seed(), key.PublicKey(), nil
}

// OpenHandoff opens an X-Wing sealed handoff with the key derived from seed.
func OpenHandoff(seed, info, aad, sealed []byte) ([]byte, error) {
	key, err := xwing.FromSeed(seed)
	if err != nil {
		return nil, err
	}
	return xwing.Open(key, info, aad, sealed)
}

// SplitObject splits a holder's iCalendar object into its readable skeleton and the encoded
// base, which the caller seals. The base is plaintext: the caller clears it after sealing.
func SplitObject(raw []byte) (skel, base []byte, err error) {
	skel, b, err := skeleton.SplitV2(raw, skeleton.Holder)
	if err != nil {
		return nil, nil, err
	}
	base, err = skeleton.EncodeBase(b, calendar.MaxObjectSize)
	if err != nil {
		return nil, nil, err
	}
	return skel, base, nil
}
