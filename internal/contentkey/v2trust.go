package contentkey

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/xwing"
)

// Launch trust without a KT log (E2EE spec "Launch trust", EE10, EE18): safety numbers, the
// device-link short authentication string and the build-pinned KyPost sending keys.

// qrVersion is the leading byte of every QR payload: this encoding's version. A new
// derivation takes a new label and a new version byte.
const qrVersion = 0x01

// ErrTrust is a refused trust input: a malformed key, a commitment its reveal doesn't match,
// or a KyPost key that isn't pinned, signed by a release key, or valid now.
var ErrTrust = errors.New("contentkey: v2 trust check refused")

// SafetyNumber is a 32-byte safety-number digest (Launch trust "Safety numbers").
type SafetyNumber [32]byte

// IdentitySafetyNumber is SHA-256(bind("kycalendar/e2ee/v2/safety/identity", org_id, account
// ID, identity key version, identity public key)).
func IdentitySafetyNumber(org, account string, version uint64, identityKey []byte) (SafetyNumber, error) {
	if org == "" || account == "" {
		return SafetyNumber{}, ErrTrust
	}
	if _, err := hybridsig.ParsePublicKey(identityKey); err != nil {
		return SafetyNumber{}, ErrTrust
	}
	return sha256.Sum256(bindB([]byte("kycalendar/e2ee/v2/safety/identity"), []byte(org), []byte(account), encInt(version), identityKey)), nil
}

// ChainSafetyNumber is SHA-256(bind("kycalendar/e2ee/v2/safety/chain", chain ID, sorted list
// of head hashes)): one head, or every head of a fork. Heads may come in any order.
func ChainSafetyNumber(chainID []byte, heads [][32]byte) (SafetyNumber, error) {
	if !validChainID(chainID) || len(heads) == 0 {
		return SafetyNumber{}, ErrTrust
	}
	list, err := EncodeHashes(heads...)
	if err != nil {
		return SafetyNumber{}, ErrTrust
	}
	return sha256.Sum256(bindB([]byte("kycalendar/e2ee/v2/safety/chain"), chainID, list)), nil
}

// Groups is the displayed form: the first 30 bytes as six 5-byte big-endian integers, each
// mod 100000, written as five decimal digits.
func (s SafetyNumber) Groups() [6]string {
	var g [6]string
	for i := range g {
		var b [8]byte
		copy(b[3:], s[i*5:i*5+5])
		g[i] = fmt.Sprintf("%05d", binary.BigEndian.Uint64(b[:])%100000)
	}
	return g
}

// QR is the QR code payload: the version byte, then the whole digest.
func (s SafetyNumber) QR() []byte { return append([]byte{qrVersion}, s[:]...) }

// Device-link roles in the SAS transcript (EE18).
const (
	LinkExisting = "existing"
	LinkNew      = "new"
)

// LinkParty is one device's half of the SAS transcript (EE18).
type LinkParty struct {
	Role       string // LinkExisting or LinkNew
	DeviceID   string
	XWingKey   []byte // published X-Wing public key
	SigningKey []byte // published hybridsig public key
	ClientKind string // bridge, android, ios or verify-extension
	Nonce      [32]byte
}

func (p LinkParty) fields() [][]byte {
	return [][]byte{[]byte(p.Role), []byte(p.DeviceID), p.XWingKey, p.SigningKey, []byte(p.ClientKind), p.Nonce[:]}
}

func (p LinkParty) check() error {
	if (p.Role != LinkExisting && p.Role != LinkNew) || p.DeviceID == "" || !slices.Contains(enumClientKind, p.ClientKind) {
		return ErrTrust
	}
	if _, err := xwing.ParsePublicKey(p.XWingKey); err != nil {
		return ErrTrust
	}
	if _, err := hybridsig.ParsePublicKey(p.SigningKey); err != nil {
		return ErrTrust
	}
	return nil
}

// Commit is SHA-256(bind("kycalendar/e2ee/v2/link-commit", role, device ID, X-Wing public
// key, signing public key, client kind, nonce)): what a device sends before revealing.
func (p LinkParty) Commit() ([32]byte, error) {
	if err := p.check(); err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(bindB(append([][]byte{[]byte("kycalendar/e2ee/v2/link-commit")}, p.fields()...)...)), nil
}

// Link is one device's side of a device link. It reveals its own fields only once it holds
// the peer's commitment, and computes the SAS only from a reveal that matches it.
type Link struct {
	self       LinkParty
	peerCommit *[32]byte
}

// NewLink starts a link for self with a fresh nonce and returns its commitment to send.
func NewLink(self LinkParty) (*Link, [32]byte, error) {
	if _, err := rand.Read(self.Nonce[:]); err != nil {
		return nil, [32]byte{}, err
	}
	c, err := self.Commit()
	if err != nil {
		return nil, [32]byte{}, err
	}
	return &Link{self: self}, c, nil
}

// PeerCommitted stores the peer's commitment and returns this device's reveal. A second
// commitment is refused: the first one binds the peer.
func (l *Link) PeerCommitted(c [32]byte) (LinkParty, error) {
	if l.peerCommit != nil {
		return LinkParty{}, ErrTrust
	}
	l.peerCommit = &c
	return l.self, nil
}

// PeerRevealed checks the peer's reveal against its commitment and returns the SAS. The peer
// must hold the other role and differ in device, keys and nonce.
func (l *Link) PeerRevealed(org, account string, peer LinkParty) (SAS, error) {
	if l.peerCommit == nil {
		return SAS{}, ErrTrust
	}
	c, err := peer.Commit()
	if err != nil || subtle.ConstantTimeCompare(c[:], l.peerCommit[:]) != 1 {
		return SAS{}, ErrTrust
	}
	if l.self.Role == LinkExisting {
		return LinkSAS(org, account, l.self, peer)
	}
	return LinkSAS(org, account, peer, l.self)
}

// SAS is the device-link digest (EE18).
type SAS [32]byte

// LinkSAS is SHA-256(bind("kycalendar/e2ee/v2/link-sas", org_id, account ID, then the existing
// device's and then the new device's role, device ID, X-Wing public key, signing public key,
// client kind and nonce)).
func LinkSAS(org, account string, existing, added LinkParty) (SAS, error) {
	if org == "" || account == "" || existing.Role != LinkExisting || added.Role != LinkNew ||
		existing.check() != nil || added.check() != nil {
		return SAS{}, ErrTrust
	}
	// A device can't link to itself or to a reflection of its own fields.
	if existing.DeviceID == added.DeviceID || bytes.Equal(existing.XWingKey, added.XWingKey) ||
		bytes.Equal(existing.SigningKey, added.SigningKey) || existing.Nonce == added.Nonce {
		return SAS{}, ErrTrust
	}
	f := [][]byte{[]byte("kycalendar/e2ee/v2/link-sas"), []byte(org), []byte(account)}
	f = append(f, existing.fields()...)
	return sha256.Sum256(bindB(append(f, added.fields()...)...)), nil
}

// Digits is the displayed SAS: the first 4 bytes as a big-endian integer mod 1000000, in six
// decimal digits.
func (s SAS) Digits() string { return fmt.Sprintf("%06d", binary.BigEndian.Uint32(s[:4])%1000000) }

// QR is the SAS QR payload: the version byte, then the whole digest.
func (s SAS) QR() []byte { return append([]byte{qrVersion}, s[:]...) }

// KyPostKey is a KyPost sending key a client may seal external mail to (EE10).
type KyPostKey struct {
	Version   uint64
	PublicKey []byte
	NotAfter  uint64 // Unix seconds
}

// kypostPin is one cell's release-pinned KyPost material: its offline release-signing keys
// (by release key ID) and its signed kypost-key and kypost-arrival-key records.
type kypostPin struct {
	release  map[string][]byte
	keys     [][]byte
	arrivals [][]byte
}

// kypostPins is the build's pin file (kypost-pins.json), embedded at build time (EE10, Launch
// trust). No server response reaches it, so a client never takes a sending key from the
// KyCalendar server.
var kypostPins = releaseKyPostPins()

// KyPostSendingKeys returns the build's pinned sending keys for cell valid at now, newest
// version first.
func KyPostSendingKeys(cell string, now time.Time) []KyPostKey {
	return kypostPins.SendingKeys(cell, now)
}

// verifyKyPostKeys keeps each record signed by one of the cell's release keys and valid at now
// (not-before ≤ now < not-after, Unix seconds). Two records for one key version are both
// dropped: a release never ships two.
func verifyKyPostKeys(cell string, release map[string][]byte, recs [][]byte, now time.Time) []KyPostKey {
	var out []KyPostKey
	seen := map[uint64]int{}
	for _, b := range recs {
		k, err := verifyKyPostKey(cell, release, b, now)
		if err != nil {
			continue
		}
		seen[k.Version]++
		out = append(out, k)
	}
	out = slices.DeleteFunc(out, func(k KyPostKey) bool { return seen[k.Version] > 1 })
	slices.SortFunc(out, func(a, b KyPostKey) int { return cmp.Compare(b.Version, a.Version) })
	return out
}

// releasedRecord decodes a record of typ for cell that one of the cell's release keys signed.
func releasedRecord(typ, cell string, release map[string][]byte, b []byte) (Record, error) {
	// DecodeRecord gives both KyPost key types exactly one signature, by a kypost-release signer.
	r, err := DecodeRecord(b)
	if err != nil || r.Type != typ || r.Scope != cell {
		return Record{}, ErrTrust
	}
	pub, ok := release[r.Sigs[0].Signer.ID]
	if !ok {
		return Record{}, ErrTrust
	}
	if err := r.Verify(func(SignerRef) (*hybridsig.PublicKey, error) { return hybridsig.ParsePublicKey(pub) }); err != nil {
		return Record{}, ErrTrust
	}
	return r, nil
}

func verifyKyPostKey(cell string, release map[string][]byte, b []byte, now time.Time) (KyPostKey, error) {
	r, err := releasedRecord(TypeKyPostKey, cell, release, b)
	if err != nil {
		return KyPostKey{}, err
	}
	t := uint64(now.Unix())
	if now.Unix() < 0 || t < r.FieldInt("not-before") || t >= r.FieldInt("not-after") {
		return KyPostKey{}, ErrTrust
	}
	return KyPostKey{r.FieldInt("key version"), r.Field("public key"), r.FieldInt("not-after")}, nil
}
