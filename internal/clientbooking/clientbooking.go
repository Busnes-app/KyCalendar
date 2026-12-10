// Package clientbooking is the booking page's half of E2EE booking (spec EE14): it runs in the
// visitor's browser as WebAssembly and seals the visitor's name and note before anything reaches
// KyCalendar. The server stores only ciphertext and the visitor's email.
//
// A booking makes two secrets, both here: the access token, which authorizes manage requests
// and of which the server stores only the SHA-256, and the copy key, which opens the booker copy
// and travels only in the manage link's URL fragment. KyCalendar is never sent the copy key or
// the manage link: the link goes only into the payload sealed to KyPost's pinned sending key.
package clientbooking

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/booking"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// Secrets stay in the browser: the manage link is shown to the visitor and mailed only inside
// the KyPost payload.
type Secrets struct {
	UID, Token, CopyKey, Link string
}

// ErrInput is a name, note, address or page the booking can't be made from.
var ErrInput = errors.New("clientbooking: invalid input")

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// AccessHash is what the server stores for an access token: the hex SHA-256 of its 64
// characters.
func AccessHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// Prepare seals a booking of start for the visitor (email, name, note) to s and to KyPost's
// sending key mail, which the caller takes from contentkey.KyPostSendingKeys, never from a
// server. duration is the booking type's length.
func Prepare(s booking.Seal, mail contentkey.KyPostKey, start time.Time, duration time.Duration, email, name, note string, now time.Time) (booking.SealedHold, Secrets, error) {
	name, err1 := booking.CleanName(name)
	note, err2 := booking.CleanNote(note)
	email = strings.ToLower(strings.TrimSpace(email))
	zone, err3 := time.LoadLocation(s.Zone)
	if errors.Join(err1, err2, err3) != nil || email == "" || s.Org == "" || s.CalendarID == "" || s.KeyVersion == 0 ||
		s.KeyVersion > 1<<31 || !strings.HasSuffix(s.ManagePrefix, "/book/m#") || duration <= 0 {
		return booking.SealedHold{}, Secrets{}, ErrInput
	}
	uid, err := randomHex(16)
	if err != nil {
		return booking.SealedHold{}, Secrets{}, err
	}
	token, err := randomHex(32)
	if err != nil {
		return booking.SealedHold{}, Secrets{}, err
	}
	cp, copyKey, err := contentkey.SealBookingCopy(s.Org, uid, name, note)
	if err != nil {
		return booking.SealedHold{}, Secrets{}, err
	}
	sec := Secrets{UID: uid, Token: token, CopyKey: copyKey, Link: s.ManagePrefix + uid + "." + token + "." + copyKey}
	slot := booking.Interval{Start: start.UTC(), End: start.UTC().Add(duration)}
	cal, err := booking.Event(uid, s.TypeID, s.Title, s.Organizer, email, name, note, sec.Link, zone, slot, now)
	if err != nil {
		return booking.SealedHold{}, Secrets{}, ErrInput
	}
	var raw bytes.Buffer
	if err := ical.NewEncoder(&raw).Encode(cal); err != nil {
		return booking.SealedHold{}, Secrets{}, err
	}
	_, base, err := skeleton.SplitV2(raw.Bytes(), "booking")
	if err != nil {
		return booking.SealedHold{}, Secrets{}, err
	}
	plain, err := skeleton.EncodeBase(base, 0)
	if err != nil {
		return booking.SealedHold{}, Secrets{}, err
	}
	wk, err := contentkey.NewWorkerKey()
	if err != nil {
		return booking.SealedHold{}, Secrets{}, err
	}
	v := uint32(s.KeyVersion)
	wrap, err := wk.WrapForV2(s.Org, s.CalendarID, v, s.PublicKey)
	if err != nil {
		return booking.SealedHold{}, Secrets{}, ErrInput
	}
	p, err := wk.SealV2(s.Org, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "booking"}, s.CalendarID, v, uid, plain)
	if err != nil {
		return booking.SealedHold{}, Secrets{}, err
	}
	parts, err := contentkey.EncodePartsV2([]contentkey.PartV2{p})
	if err != nil {
		return booking.SealedHold{}, Secrets{}, err
	}
	hold, err := wk.SealBookingHold(s.Org, s.CalendarID, v, uid, name, note)
	if err != nil {
		return booking.SealedHold{}, Secrets{}, err
	}
	sealedMail, err := contentkey.SealBookingMail(s.Org, uid, mail, name, note, sec.Link)
	if err != nil {
		return booking.SealedHold{}, Secrets{}, err
	}
	return booking.SealedHold{Start: slot.Start.Format(time.RFC3339), Email: email, UID: uid, KeyVersion: s.KeyVersion, WorkerID: wk.ID,
		WorkerWrap: wrap, Hold: hold, Parts: parts, Copy: cp, AccessHash: AccessHash(token), Mail: sealedMail,
		MailKeyVersion: mail.Version}, sec, nil
}

// ParseLink reads a manage link's fragment: UID, access token and copy key.
func ParseLink(link string) (uid, token, copyKey string, ok bool) {
	_, frag, found := strings.Cut(link, "#")
	f := strings.Split(frag, ".")
	if !found || len(f) != 3 || !lowerHex(f[0], 32) || !lowerHex(f[1], 64) || len(f[2]) != contentkey.CopyKeyLen {
		return "", "", "", false
	}
	return f[0], f[1], f[2], true
}

func lowerHex(s string, n int) bool {
	return len(s) == n && strings.Trim(s, "0123456789abcdef") == ""
}

// Remail is the manage page's payload for a reschedule or cancel: the booker copy opened with the
// link's copy key and sealed again to KyPost with the same link. The server gets only the token
// and this ciphertext.
func Remail(org, link string, copy []byte, mail contentkey.KyPostKey) ([]byte, error) {
	uid, _, copyKey, ok := ParseLink(link)
	if !ok {
		return nil, ErrInput
	}
	name, note, err := contentkey.OpenBookingCopy(org, uid, copyKey, copy)
	if err != nil {
		return nil, err
	}
	return contentkey.SealBookingMail(org, uid, mail, name, note, link)
}
