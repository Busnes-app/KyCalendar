package booking

import (
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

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

// What Plain lets a booking's event carry: what Event writes, and what the server changes on its
// readable half afterwards (Move, its scheduler). Each stands there once, but for the attendees.
var (
	plainProps = []string{ical.PropUID, ical.PropDateTimeStamp, ical.PropCreated, ical.PropLastModified, ical.PropSequence,
		ical.PropDateTimeStart, ical.PropDateTimeEnd, ical.PropSummary, ical.PropDescription, ical.PropOrganizer, ical.PropAttendee,
		ical.PropStatus, ical.PropTransparency, TypeProp}
	plainParams = map[string][]string{
		ical.PropDateTimeStart: {ical.ParamTimezoneID}, ical.PropDateTimeEnd: {ical.ParamTimezoneID},
		ical.PropOrganizer: addressParams, ical.PropAttendee: addressParams,
	}
	addressParams = []string{ical.ParamCommonName, ical.ParamParticipationStatus, ical.ParamRSVP, ical.ParamRole,
		ical.ParamCalendarUserType, "SCHEDULE-AGENT", "SCHEDULE-STATUS"}
	zoneProps = []string{ical.PropTimezoneID}
	ruleProps = []string{ical.PropDateTimeStart, ical.PropTimezoneOffsetFrom, ical.PropTimezoneOffsetTo, ical.PropTimezoneName}
)

// Plain reports whether cal, a booking opened by the member it was made with, is what Event makes:
// one event at one time with its text and its two people, and the time zones it names. The
// visitor's browser seals it and the server can't look inside, so a repetition, an alarm, an
// attachment, a link or anything else in it was put there by somebody, never by a booking page.
// A meeting's room (calendar.SetConference) is let in where room says the server added one. Its text is
// one value each, without control characters: a CR alone is a line's end to some programs, though not
// to the decoder it was read with.
func Plain(cal *ical.Calendar, room bool) bool {
	if !only(cal.Props, []string{ical.PropVersion, ical.PropProductID, ical.PropCalendarScale}, nil) {
		return false
	}
	events := 0
	for _, c := range cal.Children {
		switch c.Name {
		case ical.CompEvent:
			events++
			props, params := plainProps, plainParams
			if room {
				props = append(slices.Clone(props), "CONFERENCE", "X-KY-ROOM")
				params = maps.Clone(params)
				params["CONFERENCE"] = []string{ical.ParamValue, "FEATURE", "LABEL"}
			}
			if len(c.Children) > 0 || !only(c.Props, props, params) {
				return false
			}
		case ical.CompTimezone:
			if !only(c.Props, zoneProps, nil) {
				return false
			}
			for _, rule := range c.Children {
				if rule.Name != ical.CompTimezoneStandard && rule.Name != ical.CompTimezoneDaylight || len(rule.Children) > 0 || !only(rule.Props, ruleProps, nil) {
					return false
				}
			}
		default:
			return false
		}
	}
	return events == 1
}

// only reports whether props has no property but names, each at most once (an attendee twice: the
// member and the visitor), no parameter but those listed for it, no control character anywhere, and one
// text in what holds text.
func only(props ical.Props, names []string, params map[string][]string) bool {
	for name, ps := range props {
		most := 1
		if name == ical.PropAttendee {
			most = 2
		}
		if !slices.Contains(names, name) || len(ps) > most {
			return false
		}
		for _, p := range ps {
			if strings.ContainsFunc(p.Value, control) {
				return false
			}
			if name == ical.PropSummary || name == ical.PropDescription {
				if texts, err := p.TextList(); err != nil || len(texts) != 1 {
					return false
				}
			}
			for param, values := range p.Params {
				if !slices.Contains(params[name], param) || slices.ContainsFunc(values, func(v string) bool { return strings.ContainsFunc(v, control) }) {
					return false
				}
			}
		}
	}
	return true
}

// control is a control character iCalendar has no place for in a line: all but the tab.
func control(r rune) bool { return r != '\t' && unicode.IsControl(r) }
