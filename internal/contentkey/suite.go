// Package contentkey holds client-side E2EE format v2 keys, signed records, chains,
// pin store, device lifecycle planners, and KCP2 sealed part formats
// (docs/CONTENT-ENCRYPTION-FORMAT.md; design: docs/superpowers/specs/2026-11-29-calendar-client-e2ee-design.md).
// It has no store, HTTP or iCalendar code and runs as WebAssembly in browsers (EE5).
package contentkey

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/Busnes-app/ky-primitives/xwing"
)

const (
	// SeedBytes is the length of every key seed: an account's, a calendar's or a worker key.
	SeedBytes = xwing.SeedBytes
	nonceSize = 12
)

// ErrOpen is every failure to open sealed bytes: a wrong key, a wrong binding or tampering.
var ErrOpen = errors.New("contentkey: cannot open")

// SealEnrollmentCapability seals Calendar's one-use setup value to a browser's
// public handoff key using the suite's versioned X-Wing packet.
func SealEnrollmentCapability(recipient, aad, capability []byte) ([]byte, error) {
	pk, err := xwing.ParsePublicKey(recipient)
	if err != nil {
		return nil, err
	}
	return xwing.Seal(pk, append([]byte("kycalendar/initial-setup-cap/v1\x00"), aad...), aad, capability)
}

// KeyPair is an X-Wing key pair kept as its 32-byte seed.
type KeyPair struct {
	priv xwing.PrivateKey
}

// NewKeyPair makes a key pair from a fresh random seed.
func NewKeyPair() (*KeyPair, error) {
	priv, err := xwing.Generate()
	if err != nil {
		return nil, err
	}
	return &KeyPair{priv: priv}, nil
}

// KeyPairFromSeed rebuilds the key pair a seed names.
func KeyPairFromSeed(seed []byte) (*KeyPair, error) {
	priv, err := xwing.FromSeed(seed)
	if err != nil {
		return nil, err
	}
	return &KeyPair{priv: priv}, nil
}

// Seed is the 32 bytes the key pair is rebuilt from.
func (k *KeyPair) Seed() []byte { return k.priv.Seed() }

// PublicKey is the serialized X-Wing public key.
func (k *KeyPair) PublicKey() []byte { return k.priv.Public().Bytes() }

func parsePublicKey(b []byte) (xwing.PublicKey, error) {
	pub, err := xwing.ParsePublicKey(b)
	if err != nil {
		return xwing.PublicKey{}, fmt.Errorf("contentkey: not an X-Wing public key: %w", err)
	}
	return pub, nil
}

// CalendarKey is one calendar's key (EE2): a 32-byte seed that gives an X-Wing key pair, to which
// a worker seals without any secret, and an AES-256-GCM key for holder writes.
type CalendarKey struct {
	calendarID string
	version    uint32 // a rotation adds a version and keeps the old ones (EE9)
	seed       [SeedBytes]byte
	aes        [SeedBytes]byte
	pair       *KeyPair
}

// NewCalendarKey makes version of calendarID's key from a fresh random seed.
func NewCalendarKey(calendarID string, version uint32) (*CalendarKey, error) {
	seed, err := random()
	if err != nil {
		return nil, err
	}
	return CalendarKeyFromSeed(calendarID, version, seed[:])
}

// CalendarKeyFromSeed rebuilds version of calendarID's key from its seed.
func CalendarKeyFromSeed(calendarID string, version uint32, seed []byte) (*CalendarKey, error) {
	if len(seed) != SeedBytes {
		return nil, fmt.Errorf("contentkey: seed must be %d bytes", SeedBytes)
	}
	kemSeed, err := derive(seed, nil, "kycalendar content v1 calendar kem")
	if err != nil {
		return nil, err
	}
	pair, err := KeyPairFromSeed(kemSeed[:])
	if err != nil {
		return nil, err
	}
	c := &CalendarKey{calendarID: calendarID, version: version, pair: pair}
	copy(c.seed[:], seed)
	if c.aes, err = derive(seed, nil, "kycalendar content v1 calendar aes"); err != nil {
		return nil, err
	}
	return c, nil
}

// Wipe zeroes this key's seed and AES key and drops its X-Wing key, whose expanded form inside
// crypto/hpke is left to the garbage collector. The key must not be used afterwards.
func (c *CalendarKey) Wipe() {
	if c.pair != nil {
		*c.pair = KeyPair{}
	}
	*c = CalendarKey{}
}

// Version is which version of the calendar's key this is.
func (c *CalendarKey) Version() uint32 { return c.version }

// Seed returns a copy of the seed CalendarKeyFromSeed rebuilds this key from. The caller clears it.
func (c *CalendarKey) Seed() []byte { return bytes.Clone(c.seed[:]) }

// PublicKey is the calendar's X-Wing public key, as calendar_keys stores it.
func (c *CalendarKey) PublicKey() []byte { return c.pair.PublicKey() }

// Matches reports whether stored is this calendar's own public key.
func (c *CalendarKey) Matches(stored []byte) bool { return bytes.Equal(c.PublicKey(), stored) }

// bind is the AAD for one use: each field length-prefixed, so no two field lists share bytes.
func bind(fields ...string) []byte {
	var b []byte
	for _, f := range fields {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return b
}

func derive(secret, salt []byte, info string) ([SeedBytes]byte, error) {
	var k [SeedBytes]byte
	out, err := hkdf.Key(sha256.New, secret, salt, info, SeedBytes)
	copy(k[:], out)
	return k, err
}

func random() ([SeedBytes]byte, error) {
	var k [SeedBytes]byte
	_, err := rand.Read(k[:])
	return k, err
}

// sealAES is nonce ‖ AES-256-GCM(key, aad, plaintext), with a random nonce.
func sealAES(key [SeedBytes]byte, aad, plaintext []byte) ([]byte, error) {
	g, err := gcm(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return g.Seal(nonce, nonce, plaintext, aad), nil
}

func openAES(key [SeedBytes]byte, aad, sealed []byte) ([]byte, error) {
	g, err := gcm(key)
	if err != nil {
		return nil, err
	}
	if len(sealed) < nonceSize+g.Overhead() {
		return nil, ErrOpen
	}
	out, err := g.Open(nil, sealed[:nonceSize], sealed[nonceSize:], aad)
	if err != nil {
		return nil, ErrOpen
	}
	return out, nil
}

func gcm(key [SeedBytes]byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// sealTo preserves content v1's enc ‖ ciphertext framing. The shared helper owns the
// fixed X-Wing/HKDF-SHA256/AES-256-GCM suite; only its leading version byte is omitted.
func sealTo(pub xwing.PublicKey, info string, aad, plaintext []byte) ([]byte, error) {
	sealed, err := xwing.Seal(pub, []byte(info), aad, plaintext)
	if err != nil {
		return nil, err
	}
	return sealed[1:], nil
}

func openWith(priv xwing.PrivateKey, info string, aad, sealed []byte) ([]byte, error) {
	// Restore the helper's framing in a new buffer, leaving the caller's bytes untouched.
	framed := make([]byte, 1, 1+len(sealed))
	framed[0] = xwing.Version
	out, err := xwing.Open(priv, []byte(info), aad, append(framed, sealed...))
	if err != nil {
		return nil, ErrOpen
	}
	return out, nil
}
