package booking

import (
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/itip"
)

// Hosted booking pages (E2EE spec EE14): the wire shapes the page and the server share, and the
// event both build. The sealing itself is internal/clientbooking's, in the visitor's browser.

// Seal is what a hosted booking page (GET /api/book/{slug}) gives the browser to seal to: the
// host calendar's newest key version and public key, and the booking type's public fields.
type Seal struct {
	Org          string `json:"org_id"`
	Cell         string `json:"cell"`
	CalendarID   string `json:"calendar_id"`
	KeyVersion   uint64 `json:"key_version"`
	PublicKey    []byte `json:"public_key"`
	ChainSeq     uint64 `json:"chain_seq"` // the calendar chain's head, for a page that checks it
	ChainHead    []byte `json:"chain_head"`
	TypeID       string `json:"type_id"`
	Title        string `json:"title"`
	Organizer    string `json:"organizer"` // the host's address, an addr-spec
	Zone         string `json:"zone"`
	ManagePrefix string `json:"manage_prefix"` // https://host/book/m#
}

// SealedHold is the body of a hosted POST /api/book/{slug}/hold: ciphertext, the email the
// confirmation link goes to, and the slot.
type SealedHold struct {
	Start          string `json:"start"`
	Email          string `json:"email"`
	UID            string `json:"uid"`
	KeyVersion     uint64 `json:"key_version"`
	WorkerID       string `json:"worker_id"`
	WorkerWrap     []byte `json:"worker_wrap"`
	Hold           []byte `json:"hold"`
	Parts          []byte `json:"parts"`
	Copy           []byte `json:"copy"`
	AccessHash     string `json:"access_hash"`
	Mail           []byte `json:"mail"`
	MailKeyVersion uint64 `json:"mail_key_version"`
}

// Event is the host's event for a booking, as both the browser (with name, note and link) and
// the server (with none of them, for the skeleton) build it.
func Event(uid, typeID, title, organizer, email, name, note, link string, zone *time.Location, slot Interval, now time.Time) (*ical.Calendar, error) {
	cal := Booked(uid, typeID, title, name, note, link, zone, slot, now)
	if err := itip.SetAttendees(cal, itip.Address("mailto:"+organizer), []itip.Address{itip.Address("mailto:" + email)}); err != nil {
		return nil, err
	}
	if name != "" {
		NameAttendee(cal, email, name)
	}
	return cal, nil
}
