// Package calpart reads and writes the calendar objects that KyPost and KyCalendar hand each other for
// guests outside Krotri (docs of KyPost-Server, calendar-sealed-send-v2.md): what may leave (2a), the
// words of the mail around it (3d), and the readable skeleton of what arrives (4.4). skeleton.go,
// outgoing.go and mailtext.go are the same files in both repositories (skeleton.go as of KyPost-Server 2e2a4e61, with
// component.loose, which only outgoing.go needs); KyPost also finds the object in
// a mail and checks who signed it.
package calpart

import (
	"bytes"
	"context"
	"net/mail"
	"strings"
)

// Code says why no part was taken. It is all that may be logged or counted.
type Code string

const (
	None        Code = "" // no calendar part in the mail
	TooLarge    Code = "too_large"
	Unreadable  Code = "unreadable"
	NotAMeeting Code = "not_a_meeting"
	Busy        Code = "busy" // the time for the work ran out
)

// Bounds of an object (contract 4.2a).
const (
	MaxObject     = 256 << 10
	maxLevels     = 4
	maxComponents = 500
	maxParamValue = 1 << 10
	maxEvents     = 100
	MaxSkeleton   = 64 << 10
	maxAddress    = 254
)

// Object is the calendar object of a mail, checked for its shape but not for its sender.
type Object struct {
	Method    string // REQUEST, CANCEL or REPLY
	UID       string // as written
	Organizer string // bare address, small letters
	Attendee  string // of a REPLY: who answers, bare address, small letters
	ICS       []byte // in the one form of 4.2a: UTF-8, CRLF, one line end at the end
	root      *component
}

// Proof is how far KyPost checked who sent a mail (contentkey.ProofSender and the others).
type Proof string

const (
	Sender       Proof = "sender"
	SenderPartly Proof = "sender_partly"
)

// Parse reads an object in the plain form.
func Parse(ctx context.Context, ics []byte, method string) (*Object, Code) {
	if len(ics) > MaxObject {
		return nil, TooLarge
	}
	return meeting(ctx, ics, method, false)
}

// ReadSkeleton reads a skeleton somebody else cut. One that isn't in the exact form Skeleton gives, or
// that says more than it may, is NotAMeeting.
func ReadSkeleton(ctx context.Context, skeleton []byte, method string) (*Object, Code) {
	if len(skeleton) > MaxSkeleton {
		return nil, TooLarge
	}
	o, code := meeting(ctx, skeleton, method, true)
	if code != None {
		return nil, code
	}
	if again, code := o.Skeleton(ctx); code != None || !bytes.Equal(again, skeleton) {
		return nil, NotAMeeting
	}
	return o, None
}

// meeting parses ics and checks that it is one iTIP message about one meeting. An answer's skeleton
// doesn't say who answers.
func meeting(ctx context.Context, ics []byte, method string, skeleton bool) (*Object, Code) {
	root, code := parse(ctx, ics)
	if code != None {
		return nil, code
	}
	m := root.values("METHOD")
	if len(m) != 1 || !strings.EqualFold(m[0], method) || method != "REQUEST" && method != "CANCEL" && method != "REPLY" {
		return nil, NotAMeeting
	}
	o := &Object{Method: method, ICS: ics, root: root}
	events := 0
	for _, c := range root.children {
		if c.name == "VTIMEZONE" {
			continue
		}
		uid, organizer := c.values("UID"), c.values("ORGANIZER")
		if c.name == "VEVENT" && (len(uid) > 1 || len(organizer) > 1) {
			return nil, Unreadable
		}
		if events++; c.name != "VEVENT" || events > maxEvents || len(uid) != 1 || strings.TrimSpace(uid[0]) == "" || len(organizer) != 1 {
			return nil, NotAMeeting
		}
		address := mailto(organizer[0])
		if address == "" || events > 1 && (uid[0] != o.UID || address != o.Organizer) {
			return nil, NotAMeeting
		}
		o.UID, o.Organizer = uid[0], address
		if method == "REPLY" && events > 1 {
			return nil, NotAMeeting
		}
		if method == "REPLY" && !skeleton {
			attendee := c.values("ATTENDEE")
			if len(attendee) != 1 {
				return nil, NotAMeeting
			}
			if o.Attendee = mailto(attendee[0]); o.Attendee == "" {
				return nil, NotAMeeting
			}
		}
	}
	if events == 0 {
		return nil, NotAMeeting
	}
	return o, None
}

// PartStat is what a REPLY answers, in capitals.
func (o *Object) PartStat() string {
	for _, c := range o.root.children {
		if c.name == "VEVENT" {
			return strings.ToUpper(c.first("ATTENDEE").param("PARTSTAT"))
		}
	}
	return ""
}

// mailto is the bare address of a CAL-ADDRESS in small letters, "" when it isn't a plain one. It
// takes what itip.ParseAddress takes, and of that only ASCII.
func mailto(value string) string {
	value = strings.TrimSpace(value)
	if len(value) < 7 || !strings.EqualFold(value[:7], "mailto:") || !BareAddress(value[7:]) {
		return ""
	}
	return lowerASCII(value[7:])
}

// BareAddress reports whether a is one address without a name, quotes, spaces or controls.
func BareAddress(a string) bool {
	if len(a) > maxAddress || strings.Count(a, "@") != 1 ||
		strings.ContainsFunc(a, func(r rune) bool { return r <= ' ' || r >= 0x7f || strings.ContainsRune(`<>()[],;:"\`, r) }) {
		return false
	}
	parsed, err := mail.ParseAddress(a)
	return err == nil && parsed.Address == a && parsed.Name == ""
}

func lowerASCII(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}
