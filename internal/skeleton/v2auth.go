package skeleton

import (
	"errors"

	"github.com/emersion/go-ical"
)

// Scheduling authorization on a copy (E2EE spec EE8): only the authorised signer moves an event,
// and a copy is bound to its organizer.

var (
	// ErrOrganizers is a message whose components name more than one ORGANIZER.
	ErrOrganizers = errors.New("skeleton: a scheduling message names more than one ORGANIZER")
	// ErrUIDTaken is a message whose ORGANIZER isn't the ORGANIZER of the copy's base: it is
	// refused and alerts, as uid_taken.
	ErrUIDTaken = errors.New("skeleton: uid_taken: the message's ORGANIZER isn't the copy's")
	// ErrOtherEvent is a message whose UID isn't the copy's.
	ErrOtherEvent = errors.New("skeleton: the message is about another event than the copy")
	// ErrNotOrganizer is a signed organizer message whose signer isn't the ORGANIZER's account.
	ErrNotOrganizer = errors.New("skeleton: an organizer message signed by another account")
	// ErrNotAttendee is a REPLY for an address that isn't an ATTENDEE of the copy's base there,
	// or one signed by another account than that attendee's.
	ErrNotAttendee = errors.New("skeleton: a REPLY from an account that isn't that ATTENDEE")
)

// Incoming is a scheduling message as the recipient's client verified it.
type Incoming struct {
	Method       string // REQUEST, ADD, CANCEL or REPLY
	Skeleton     []byte // the envelope's readable skeleton
	Signer       string // the verified signer's account; "" for an unsigned message
	Attendee     string // REPLY: the address it answers for
	RecurrenceID string // REPLY: the instance it answers ("" for the series)
}

// Authorize decides whether m may act on a copy whose base iCalendar is base (nil for no copy
// yet). accountOf resolves an address normalized as for account lookup to its account, "" for
// none. An unsigned message passes here and is ordered as unsigned (ApplyMessage); a signed one
// from anyone but the authorised signer is refused.
func Authorize(base []byte, m Incoming, accountOf func(address string) string) error {
	skel, err := decode(m.Skeleton)
	if err != nil {
		return err
	}
	org, err := organizerOf(skel.Component)
	if err != nil {
		return err
	}
	var copyCal *ical.Calendar
	if base != nil {
		if copyCal, err = decode(base); err != nil {
			return err
		}
		have, err := organizerOf(copyCal.Component)
		if err != nil {
			return err
		}
		if have != org {
			return ErrUIDTaken
		}
		if uidOf(copyCal.Component) != uidOf(skel.Component) {
			return ErrOtherEvent
		}
	}
	if m.Method != "REPLY" {
		if m.Signer != "" && (org == "" || accountOf(org) != m.Signer) {
			return ErrNotOrganizer
		}
		return nil
	}
	a := NormalizeAddress(m.Attendee)
	if m.Signer != "" && accountOf(a) != m.Signer {
		return ErrNotAttendee
	}
	if copyCal == nil || !attendeeOf(copyCal.Component, m.RecurrenceID, a) {
		return ErrNotAttendee // a REPLY never adds an ATTENDEE
	}
	return nil
}

// uidOf is the UID of cal's first VEVENT or VTODO.
func uidOf(cal *ical.Component) string {
	for _, c := range cal.Children {
		if c.Name == ical.CompEvent || c.Name == ical.CompToDo {
			if p := c.Props.Get(ical.PropUID); p != nil {
				return p.Value
			}
			return ""
		}
	}
	return ""
}

// organizerOf is the one ORGANIZER of cal's VEVENTs and VTODOs, normalized; more than one is
// refused, overrides included.
func organizerOf(cal *ical.Component) (string, error) {
	org, seen := "", false
	for _, c := range cal.Children {
		if c.Name != ical.CompEvent && c.Name != ical.CompToDo {
			continue
		}
		o := ""
		ps := c.Props[ical.PropOrganizer]
		if len(ps) > 1 {
			return "", ErrOrganizers
		}
		if len(ps) == 1 {
			o = NormalizeAddress(ps[0].Value)
		}
		if seen && o != org {
			return "", ErrOrganizers
		}
		org, seen = o, true
	}
	return org, nil
}

// attendeeOf reports whether address is an ATTENDEE of the component for rid, or of the master
// when there is no override for it.
func attendeeOf(cal *ical.Component, rid, address string) bool {
	var comp, master *ical.Component
	for _, c := range cal.Children {
		if c.Name != ical.CompEvent && c.Name != ical.CompToDo {
			continue
		}
		switch recurrenceID(c) {
		case rid:
			comp = c
		case "":
			master = c
		}
	}
	if comp == nil {
		comp = master
	}
	if comp == nil {
		return false
	}
	for _, p := range comp.Props[ical.PropAttendee] {
		if NormalizeAddress(p.Value) == address {
			return true
		}
	}
	return false
}

// ReplyMatches reports whether a signed reply's PARTSTAT is the one the skeleton shows for that
// attendee at rid: one that differs is flagged (EE8).
func ReplyMatches(skeleton []byte, rid, attendee, partstat string) (bool, error) {
	cal, err := decode(skeleton)
	if err != nil {
		return false, err
	}
	a := NormalizeAddress(attendee)
	for _, c := range cal.Children {
		if (c.Name != ical.CompEvent && c.Name != ical.CompToDo) || recurrenceID(c) != rid {
			continue
		}
		for _, p := range c.Props[ical.PropAttendee] {
			if NormalizeAddress(p.Value) == a {
				return p.Params.Get(ical.ParamParticipationStatus) == partstat, nil
			}
		}
	}
	return false, nil
}
