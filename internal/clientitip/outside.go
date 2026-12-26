package clientitip

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calpart"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// Guests outside Krotri get ordinary mail through KyPost (its docs/calendar-sealed-send-v2.md). It isn't
// end-to-end encrypted, so nothing is planned for them before the organizer has seen the mail.

var (
	// ErrNoMail is a build or an account that has no key to seal mail to KyPost with.
	ErrNoMail = errors.New("clientitip: mail to people outside isn't available")
	// ErrNoRecord: nobody proved who invited by mail, so KyPost takes no answer to them.
	ErrNoRecord = errors.New("clientitip: this invitation can't be answered from the calendar")
	// ErrNotMailable is an event that KyPost wouldn't send as it is: a time without a zone, a zone nobody defines.
	ErrNotMailable = errors.New("clientitip: this event can't be sent as ordinary mail")
)

// MailPreview is the mail one person outside would get, word for word.
type MailPreview struct {
	Address string `json:"address"` // bare
	Subject string `json:"subject"`
	Text    string `json:"text"`
	// WasInside: what they were sent about this event until now was encrypted.
	WasInside bool `json:"was_inside,omitempty"`
	// Event is the hash of the attached event (eventHash), which can say more than the text: the text names
	// only some of many dates.
	Event string `json:"event"`
}

// seen is what the organizer's approval stands for: exactly this mail to this address.
func (p MailPreview) seen(approved []MailPreview) bool { return slices.Contains(approved, p) }

// eventHash is what an event for somebody outside says, without what a second plan of the same change makes
// anew: the time stamp and, for a new event, the UID. SEQUENCE only counts.
func eventHash(out *ical.Calendar) (string, error) {
	for _, ev := range events(out) {
		for name, value := range map[string]string{ical.PropUID: "-", ical.PropDateTimeStamp: "19700101T000000Z", ical.PropSequence: "0"} {
			p := ical.NewProp(name)
			p.Value = value
			ev.Props.Set(p)
		}
	}
	raw, err := encodeCal(out)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), err
}

// outsideProps are what leaves of an event for one person (the contract's section 2a), by method.
var outsideProps = map[string]map[string]bool{
	itip.MethodRequest: requestProps(),
	itip.MethodCancel: {ical.PropUID: true, ical.PropSequence: true, ical.PropDateTimeStart: true, ical.PropDateTimeEnd: true,
		ical.PropDuration: true, ical.PropStatus: true, ical.PropSummary: true, ical.PropOrganizer: true,
		ical.PropRecurrenceRule: true, ical.PropExceptionDates: true}, // the series alone: with it every date is off
	itip.MethodReply: {ical.PropUID: true, ical.PropSequence: true, ical.PropDateTimeStart: true, ical.PropDateTimeEnd: true,
		ical.PropDuration: true, ical.PropSummary: true, ical.PropOrganizer: true, ical.PropRecurrenceID: true},
}

// requestProps is guestProps without TRANSP: the mail's text doesn't show it, so the organizer couldn't approve it.
func requestProps() map[string]bool {
	out := maps.Clone(guestProps)
	delete(out, ical.PropTransparency)
	return out
}

// forOutside is cal's event for one person outside and nobody else's name: a REQUEST or CANCEL to guest, or
// guest's own REPLY with answer.
func forOutside(cal *ical.Calendar, method string, organizer, guest itip.Address, answer string, pair skeleton.Pair) *ical.Calendar {
	if method == itip.MethodCancel {
		cal = oneEvent(cal, "")
	}
	out := onlyProperties(newestFirst(cal), outsideProps[method])
	out.Props.SetText(ical.PropMethod, method)
	for _, ev := range events(out) {
		for name, ps := range ev.Props {
			for i := range ps {
				switch name {
				case ical.PropDateTimeStart, ical.PropDateTimeEnd, ical.PropExceptionDates, ical.PropRecurrenceID, "CONFERENCE":
				default:
					ps[i].Params = ical.Params{}
				}
			}
			if name == ical.PropExceptionDates {
				slices.Reverse(ps) // the last one deleted was added last
			} else {
				ev.Props[name] = ps[:1]
			}
		}
		org := ical.NewProp(ical.PropOrganizer) // also when the last guest is gone, and it is no meeting any more
		org.Value = string(organizer)
		ev.Props.Set(org)
		who := ical.NewProp(ical.PropAttendee)
		who.Value = string(guest)
		who.Params.Set(ical.ParamParticipationStatus, answer)
		if method != itip.MethodReply {
			who.Params.Set(ical.ParamRole, "REQ-PARTICIPANT")
			who.Params.Set(ical.ParamRSVP, "TRUE")
		}
		ev.Props.Set(who)
		stamp := ical.NewProp(ical.PropDateTimeStamp)
		stamp.SetDateTime(pair.DTStamp.UTC())
		ev.Props.Set(stamp)
		if ev.Props.Get(ical.PropSequence) == nil {
			setSequence(out, 0)
		}
		switch {
		case method == itip.MethodCancel:
			ev.Props.SetText(ical.PropStatus, "CANCELLED")
		case method == itip.MethodRequest && ev.Props.Get(ical.PropStatus) == nil:
			ev.Props.SetText(ical.PropStatus, "CONFIRMED")
		}
	}
	return out
}

// newestFirst is cal with the dates changed last before the others: the mail's text names only so many.
func newestFirst(cal *ical.Calendar) *ical.Calendar {
	key := func(c *ical.Component) string {
		if p := c.Props.Get(ical.PropLastModified); p != nil && ridOf(c) != "" {
			return p.Value // in UTC, as calendar.EditOne writes it
		}
		return ""
	}
	series := oneEvent(cal, "")
	dates := slices.DeleteFunc(slices.Clone(cal.Children), func(c *ical.Component) bool { return slices.Contains(series.Children, c) })
	slices.Reverse(dates)
	slices.SortStableFunc(dates, func(a, b *ical.Component) int { return strings.Compare(key(b), key(a)) })
	series.Children = append(series.Children, dates...)
	return series
}

// oneEvent is cal with one of its events, date rid or "" for the series.
func oneEvent(cal *ical.Calendar, rid string) *ical.Calendar {
	out := &ical.Calendar{Component: &ical.Component{Name: cal.Name, Props: cal.Props}}
	for _, c := range cal.Children {
		if c.Name != ical.CompEvent || ridOf(c) == rid {
			out.Children = append(out.Children, c)
		}
	}
	return out
}

// mail plans the mail to one guest outside: what it says, and a message sealed to KyPost if the organizer has
// seen exactly that.
func (e *Env) mail(r Recipient, next *ical.Calendar, method string, m guestMessage, pair skeleton.Pair) (*Message, *MailPreview, error) {
	self, _ := itip.ParseAddress(e.Address)
	to, _ := itip.ParseAddress(r.Address)
	n := m.guest.Newest()
	changed := method == itip.MethodRequest && n != nil && !n.Cancel && m.guest.Told == skeleton.ToldOutside
	event := forOutside(next, method, self, to, "NEEDS-ACTION", pair)
	raw, out, err := outgoing(event, method, self, to)
	if err != nil {
		return nil, nil, err
	}
	hash, err := eventHash(event)
	if err != nil {
		return nil, nil, err
	}
	p := &MailPreview{Event: hash, Address: to.Email(), WasInside: m.guest.Told != "" && m.guest.Told != skeleton.ToldOutside}
	p.Subject, p.Text = out.Text(changed)
	if !p.seen(e.Approved) {
		return nil, p, nil
	}
	msg, err := e.external(r, method, uidOf(next), "", pair, raw, changed)
	if err == nil && msg == nil {
		err = ErrNoMail
	}
	return msg, p, err
}

// outgoing encodes cal and holds it to what KyPost lets out, before anything is sealed or shown.
func outgoing(cal *ical.Calendar, method string, from, to itip.Address) ([]byte, *calpart.Outgoing, error) {
	raw, err := encodeCal(cal)
	if err != nil {
		return nil, nil, err
	}
	if len(raw) > calpart.MaxOutgoing {
		return nil, nil, ErrTextTooLong
	}
	out, code := calpart.CheckOutgoing(context.Background(), raw, method, from.Email(), to.Email())
	if code != calpart.None {
		return nil, nil, ErrNotMailable
	}
	return raw, out, nil
}

// mailEvent is what the ID of a message that KyPost took from a mail starts with.
const mailEvent = "kypost-inbound-"

// mailUnrecorded is kept in place of that ID while KyPost holds no record that this account was invited: it then
// refuses the answer (the contract's 4.6).
const mailUnrecorded = mailEvent + "unrecorded"

// ByMail reports whether the organizer of a copy with this state invited the account by mail, and whether KyPost
// takes an answer to them.
func ByMail(st skeleton.State) (invited, answerable bool) {
	st = st.Clone()
	in := st.Instance("")
	return byMail(in), byMail(in) && in.Unsigned.MessageID != mailUnrecorded
}

// byMail reports whether the copy's organizer invited this account by mail and in no other way.
func byMail(in *skeleton.InstanceState) bool {
	return in.Signed == nil && in.Unsigned != nil && strings.HasPrefix(in.Unsigned.MessageID, mailEvent)
}

// mailAnswer is the account's answer to an organizer outside, for date rid or "" for the series, as they get it by mail.
func (e *Env) mailAnswer(r Recipient, cal *ical.Calendar, rid string, self, org itip.Address, pair skeleton.Pair) (*Message, error) {
	reply := forOutside(oneEvent(cal, rid), itip.MethodReply, org, self, itip.AnswerOn(cal, rid, self), pair)
	raw, _, err := outgoing(reply, itip.MethodReply, self, org)
	if errors.Is(err, ErrNotMailable) {
		// Their zone, not ours: the answer is as good without the times.
		reply.Children = events(reply)
		for _, name := range []string{ical.PropDateTimeStart, ical.PropDateTimeEnd, ical.PropDuration} {
			events(reply)[0].Props.Del(name)
		}
		if p := events(reply)[0].Props.Get(ical.PropRecurrenceID); p != nil {
			if t, err := p.DateTime(time.UTC); err == nil && p.Params.Get(ical.ParamTimezoneID) != "" {
				p.Value = t.UTC().Format("20060102T150405Z")
			}
			p.Params.Del(ical.ParamTimezoneID)
		}
		raw, _, err = outgoing(reply, itip.MethodReply, self, org)
	}
	if err != nil {
		return nil, err
	}
	msg, err := e.external(r, itip.MethodReply, uidOf(cal), "", pair, raw, false)
	if err == nil && msg == nil {
		err = ErrNoMail
	}
	return msg, err
}
