package contentkey

import (
	"encoding/base64"
	"errors"

	"github.com/Busnes-app/ky-primitives/xwing"
)

// Booking pages (E2EE spec EE14). The visitor's browser seals everything a booking holds:
//   - the hold: bind(name, note) as one base part under a worker key wrapped to the host
//     calendar's newest key version, with booking provenance and the booking's UID in its AAD;
//   - the event content, a base part under the same worker key;
//   - the booker copy: bind(name, note) under a random booking key, which is wrapped under the
//     copy key that travels only in the manage link's URL fragment;
//   - the mail payload, bind(UID, name, note, manage link), sealed to KyPost's pinned sending key.
//
// The server stores these as ciphertext and checks only their shape.

const (
	infoV2BookingMail   = "kycalendar/e2ee/v2/booking-mail"
	aadV2BookingCopy    = "kycalendar/e2ee/v2/booking-copy"
	aadV2BookingCopyKey = "kycalendar/e2ee/v2/booking-copy-key"
)

// Limits a server puts on what a booking page sends.
const (
	MaxBookingParts = 32 << 10 // the hold or the event parts, each
	MaxBookingCopy  = 4 << 10
	MaxBookingMail  = 8 << 10
	MaxBookingWrap  = 2 << 10
)

// ErrBooking is a booking payload that is malformed or doesn't belong to the booking.
var ErrBooking = errors.New("contentkey: booking payload refused")

// BookingMailAAD is bind(org_id, UID): the payload opens only for that booking.
func BookingMailAAD(org, uid string) []byte { return bindB(s2b(org), s2b(uid)) }

// SealBookingMail seals bind(UID, name, note, manage link) to a pinned KyPost sending key. The
// caller takes key from KyPostPins.SendingKeys, never from a server.
func SealBookingMail(org, uid string, key KyPostKey, name, note, link string) ([]byte, error) {
	if org == "" || uid == "" || link == "" || key.Version == 0 {
		return nil, ErrBooking
	}
	pub, err := parsePublicKey(key.PublicKey)
	if err != nil {
		return nil, err
	}
	return xwing.Seal(pub, s2b(infoV2BookingMail), BookingMailAAD(org, uid), bindB(s2b(uid), s2b(name), s2b(note), s2b(link)))
}

// OpenBookingMail is KyPost's side: the payload's name, note and manage link, refused unless it
// holds exactly four fields and its UID is the booking's. Here for tests and vectors.
func OpenBookingMail(kp *KeyPair, org, uid string, sealed []byte) (name, note, link string, err error) {
	if kp == nil {
		return "", "", "", ErrBooking
	}
	pt, err := xwing.Open(kp.priv, s2b(infoV2BookingMail), BookingMailAAD(org, uid), sealed)
	if err != nil {
		return "", "", "", ErrOpen
	}
	f, err := unbind(pt, 4)
	if err != nil || string(f[0]) != uid {
		return "", "", "", ErrBooking
	}
	return string(f[1]), string(f[2]), string(f[3]), nil
}

// CopyKeyLen is a copy key's length in the manage link: 32 bytes, base64url without padding.
const CopyKeyLen = 43

// SealBookingCopy is the booker copy of name and note and the copy key that opens it.
func SealBookingCopy(org, uid, name, note string) (sealed []byte, copyKey string, err error) {
	bk, err := random()
	if err != nil {
		return nil, "", err
	}
	ck, err := random()
	if err != nil {
		return nil, "", err
	}
	wrapped, err := sealAES(ck, bindB(s2b(aadV2BookingCopyKey), s2b(org), s2b(uid)), bk[:])
	if err != nil {
		return nil, "", err
	}
	body, err := sealAES(bk, bindB(s2b(aadV2BookingCopy), s2b(org), s2b(uid)), bindB(s2b(name), s2b(note)))
	if err != nil {
		return nil, "", err
	}
	return bindB(wrapped, body), base64.RawURLEncoding.EncodeToString(ck[:]), nil
}

// OpenBookingCopy opens a booker copy with the copy key from the manage link's fragment.
func OpenBookingCopy(org, uid, copyKey string, sealed []byte) (name, note string, err error) {
	raw, err := base64.RawURLEncoding.DecodeString(copyKey)
	if err != nil || len(raw) != SeedBytes || len(copyKey) != CopyKeyLen {
		return "", "", ErrOpen
	}
	var ck, bk [SeedBytes]byte
	copy(ck[:], raw)
	f, err := unbind(sealed, 2)
	if err != nil {
		return "", "", ErrOpen
	}
	k, err := openAES(ck, bindB(s2b(aadV2BookingCopyKey), s2b(org), s2b(uid)), f[0])
	if err != nil || len(k) != SeedBytes {
		return "", "", ErrOpen
	}
	copy(bk[:], k)
	pt, err := openAES(bk, bindB(s2b(aadV2BookingCopy), s2b(org), s2b(uid)), f[1])
	if err != nil {
		return "", "", ErrOpen
	}
	v, err := unbind(pt, 2)
	if err != nil {
		return "", "", ErrOpen
	}
	return string(v[0]), string(v[1]), nil
}

// SealBookingHold seals bind(name, note) as the hold: one base part under w at version, with
// booking provenance and uid in its AAD.
func (w *WorkerKey) SealBookingHold(org, calendarID string, version uint32, uid, name, note string) ([]byte, error) {
	p, err := w.SealV2(org, PartV2{Kind: PartBase, Seq: 1, Provenance: "booking"}, calendarID, version, uid, bindB(s2b(name), s2b(note)))
	if err != nil {
		return nil, err
	}
	return EncodePartsV2([]PartV2{p})
}

// OpenBookingHold opens a hold with c, the worker key's wrap given by wrapped.
func (c *CalendarKey) OpenBookingHold(org, uid string, sealed, wrapped []byte) (name, note string, err error) {
	parts, err := DecodePartsV2(sealed)
	if err != nil || len(parts) != 1 {
		return "", "", ErrOpen
	}
	pt, err := c.OpenV2(org, parts[0], uid, func(string) ([]byte, error) { return wrapped, nil })
	if err != nil {
		return "", "", ErrOpen
	}
	f, err := unbind(pt, 2)
	if err != nil {
		return "", "", ErrOpen
	}
	return string(f[0]), string(f[1]), nil
}

// BookingParts reports whether sealed, as a server that can't open it sees it, is a booking's
// part list: one base part (Seq 1) under worker key id at version with booking provenance,
// within MaxBookingParts.
func BookingParts(sealed []byte, workerID string, version uint64) bool {
	if len(sealed) == 0 || len(sealed) > MaxBookingParts {
		return false
	}
	parts, err := DecodePartsV2(sealed)
	if err != nil || len(parts) != 1 {
		return false
	}
	p := parts[0]
	return p.Kind == PartBase && p.Seq == 1 && !p.KeepAlarms && p.Ref == RefWorker && p.WorkerKey == workerID &&
		p.KeyVersion == version && p.Provenance == "booking"
}
