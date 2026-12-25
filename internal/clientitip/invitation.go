package clientitip

import (
	"errors"
	"slices"
	"strings"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// The guest's half, and the answers an organizer files.

// maxSealed bounds what one message may bring, sealed, as the server does (internal/api maxGuestMessage).
const maxSealed = MaxGuestText + 4<<10

// ErrNotInvited is an invitation that doesn't name the account it was sent to.
var ErrNotInvited = errors.New("clientitip: the invitation is for somebody else")

// What an envelope means for the copy the account has.
const (
	InvitationNew    = "new"    // the first about this event
	InvitationUpdate = "update" // newer than the copy
	InvitationAgain  = "again"  // newer than a cancellation or a removal: nothing comes back by itself
	InvitationCancel = "cancel" // called off, or no longer invited
	InvitationOld    = "old"    // not newer: drop it
	InvitationBeside = "beside" // can't be confirmed, beside a copy that was: only shown
)

// Invitation is an opened REQUEST or CANCEL.
type Invitation struct {
	Outcome   string
	Signer    string // "" when nobody this client can check signed it
	Organizer string // normalized
	TimesOnly bool   // sent without title and text
	// Object is the copy as it would be filed, before an answer, and State and Source what goes with
	// it; nil for InvitationOld and InvitationBeside. Shown is the message itself.
	Object, Shown []byte
	State         skeleton.State
	Source        skeleton.Source
	// Of one that came by mail (OpenMailInvitation): Proven says that its sender's own domain signed for all of
	// it, Answerable that KyPost takes an answer to it.
	Proven, Answerable bool
}

// OpenInvitation opens one envelope from the scheduling inbox against the account's copy of the event
// (an empty Copy for none). It files nothing.
func (e *Env) OpenInvitation(in Inbound, cp Copy) (*Invitation, error) {
	if len(in.Sealed) > maxSealed {
		return nil, ErrEnvelope
	}
	r, err := e.Receive(in, cp)
	if err != nil {
		return nil, err
	}
	if r.Completion {
		return nil, ErrCompletion // hosted browsers send the details as a new message
	}
	f, err := readSkeleton(in.Skeleton)
	if err != nil {
		return nil, err
	}
	if _, ok := itip.ParseAddress(f.organizer); !ok {
		return nil, ErrEnvelope // it is nobody's event
	}
	out := &Invitation{Signer: r.Signer, Organizer: f.organizer, State: r.State, Source: r.Source, TimesOnly: in.Sealed == nil}
	if r.Outcome == skeleton.Ignore {
		out.Outcome = InvitationOld
		return out, nil
	}
	shown := in.Skeleton
	if !out.TimesOnly {
		m, err := skeleton.MergeV2(in.Skeleton, []skeleton.LayerV2{{Layer: skeleton.Layer{Base: true, Seq: 1, Plaintext: r.Content}, Source: r.Source}}, nil)
		if err != nil || len(m.Flags) != 0 {
			return nil, ErrEnvelope
		}
		b, err := skeleton.DecodeBase(r.Content)
		if err != nil || !skeleton.SameTimesV2(in.Skeleton, b.ICal) {
			return nil, ErrEnvelope
		}
		shown = m.ICal
	}
	cal, err := wholeEvent(shown)
	if err != nil {
		return nil, err
	}
	msg := onlyGuestProps(cal) // whatever else a sender puts in stays out of this calendar
	keepStamp(msg, cal)
	if out.Shown, err = encodeCal(msg); err != nil {
		return nil, err
	}
	self, _ := itip.ParseAddress(e.Address)
	guests, err := itip.Guests(msg)
	if err != nil || !slices.Contains(guests, self) {
		return nil, ErrNotInvited
	}
	var have *ical.Calendar
	if cp.Base != nil {
		if have, err = wholeEvent(cp.Base); err != nil {
			return nil, err
		}
	}
	next, kept, err := out.next(f.method, msg, have, cp.Foreign, self)
	if err != nil {
		return nil, err
	}
	if kept && cp.Source != out.Source {
		// A signature covers what its message said, never text that was here before.
		// ponytail: the whole copy loses its name, the signed times too; a source per item when a page shows them apart.
		out.Source = "mail"
	}
	// Nothing unconfirmed changes a copy that was confirmed, nor brings it back after its end.
	if r.Outcome == skeleton.ShowBeside {
		out.Outcome = InvitationBeside
		return out, nil
	}
	out.Object, err = encodeCal(next)
	return out, err
}

// next sets the outcome of msg on have (nil for no copy) and returns the copy as it would be then, and whether
// text of have's stayed in it, whoever wrote that. Nothing of a foreign copy stays (Copy.Foreign).
func (out *Invitation) next(method string, msg, have *ical.Calendar, foreign bool, self itip.Address) (next *ical.Calendar, kept bool, err error) {
	over := have != nil && itip.Ended(have)
	stays := have // what of the copy goes on in the next one
	if foreign {
		stays = nil
	}
	switch {
	case method == itip.MethodCancel:
		out.Outcome = InvitationCancel
		if stays == nil {
			next = markOf(msg)
			break
		}
		next, kept = stays, true
		setText(next, ical.PropStatus, "CANCELLED")
		setSequence(next, max(itip.Sequence(have), itip.Sequence(msg)))
	case method != itip.MethodRequest || itip.Ended(msg):
		return nil, false, ErrEnvelope
	case have == nil || over:
		out.Outcome = InvitationNew
		if over {
			out.Outcome = InvitationAgain
		}
		next, err = itip.AttendeeCopy(msg, nil, self)
	default:
		out.Outcome = InvitationUpdate
		if out.TimesOnly && stays != nil {
			keepText(msg, stays)
			kept = true
		}
		next, err = itip.AttendeeCopy(msg, stays, self)
	}
	if err != nil {
		return nil, false, ErrEnvelope
	}
	return next, kept, nil
}

// keepStamp copies DTSTAMP, which onlyGuestProps leaves to a message's sender.
func keepStamp(to, from *ical.Calendar) {
	for _, src := range events(from) {
		if p := src.Props.Get(ical.PropDateTimeStamp); p != nil {
			for _, ev := range events(to) {
				ev.Props.Set(&ical.Prop{Name: p.Name, Value: p.Value, Params: ical.Params{}})
			}
		}
	}
}

// keepText gives msg, which came without any, the text of the copy the account has.
func keepText(msg, have *ical.Calendar) {
	for _, src := range events(have) {
		for _, name := range []string{ical.PropSummary, ical.PropDescription, ical.PropLocation, ical.PropURL, "CONFERENCE"} {
			for _, ev := range events(msg) {
				if ps, ok := src.Props[name]; ok {
					ev.Props[name] = slices.Clone(ps)
				}
			}
		}
	}
}

// markOf is what stays in place of a meeting that ended or was removed (itip.Mark): enough to know an
// older message about it, and nothing about what it was.
func markOf(cal *ical.Calendar) *ical.Calendar {
	out := onlyGuestProps(cal)
	out.Children = events(out) // without its time zones
	for _, ev := range events(out) {
		for name := range ev.Props {
			switch name {
			case ical.PropUID, ical.PropSequence, ical.PropDateTimeStart, ical.PropOrganizer:
			default:
				ev.Props.Del(name)
			}
		}
		if org := ev.Props.Get(ical.PropOrganizer); org != nil {
			org.Params = ical.Params{}
		}
		ev.Props.SetText(ical.PropStatus, "CANCELLED")
	}
	keepStamp(out, cal)
	return out
}

// AnswerEdit is what the account does with its own copy of somebody's event: an opened invitation's
// Object, or the copy as stored.
type AnswerEdit struct {
	Object []byte
	State  skeleton.State
	// Answer is ACCEPTED, TENTATIVE or DECLINED; "" keeps the copy's and tells nobody.
	Answer string
	// Remove leaves only a mark: the event goes, and doesn't come back by itself. For a meeting that
	// wasn't called off that is DECLINED.
	Remove bool
	// Quiet doesn't tell the organizer.
	Quiet bool
}

// PlanAnswer plans an answer or a removal. The organizer is the only one told.
func (e *Env) PlanAnswer(a AnswerEdit) (*GuestPlan, error) {
	self, ok := itip.ParseAddress(e.Address)
	if !ok {
		return nil, ErrPlan
	}
	cal, err := wholeEvent(a.Object)
	if err != nil {
		return nil, err
	}
	org, ok := itip.Organizer(cal)
	if !ok || org == self {
		return nil, ErrPlan
	}
	plan := &GuestPlan{State: a.State.Clone()}
	in := plan.State.Instance("")
	answer := a.Answer
	if itip.Ended(cal) {
		if answer != "" {
			return nil, ErrEnded
		}
	} else if a.Remove {
		answer = "DECLINED"
	}
	next := cal
	if answer != "" {
		if err := itip.SetPartstat(next, "", self, answer); err != nil {
			return nil, ErrPlan
		}
		if a.Quiet {
			id, err := NewMessageID()
			if err != nil {
				return nil, err
			}
			plan.NotTold = []Untold{{string(org), id}}
		} else if err := e.answer(plan, in, next, self, org); err != nil {
			return nil, err
		}
	}
	if a.Remove {
		next = markOf(next)
	}
	plan.Object, err = encodeCal(next)
	return plan, err
}

func (e *Env) answer(plan *GuestPlan, in *skeleton.InstanceState, cal *ical.Calendar, self, org itip.Address) error {
	to, err := e.recipients(plan, string(org))
	if err != nil || len(plan.Refused) > 0 {
		return err
	}
	// The reply is told from a copy without an answer, so the same answer can be sent again.
	before, err := decodeEncoded(cal)
	if err != nil {
		return err
	}
	for _, ev := range events(before) {
		for _, p := range ev.Props[ical.PropAttendee] {
			if x, _ := itip.ParseAddress(p.Value); x == self {
				p.Params.Set(ical.ParamParticipationStatus, "NEEDS-ACTION")
			}
		}
	}
	stamp := skeleton.NextDTStamp(e.now(), in.Sent)
	msgs, err := itip.Outgoing(self, before, cal, stamp)
	if err != nil || len(msgs) != 1 || msgs[0].Method != itip.MethodReply {
		return ErrPlan
	}
	raw, err := encodeCal(msgs[0].Calendar)
	if err != nil {
		return err
	}
	sk, _, err := skeleton.SplitV2(raw, skeleton.Signed(e.Account))
	if err != nil {
		return ErrPlan
	}
	pair := skeleton.Pair{Sequence: sequenceOf(msgs[0].Calendar), DTStamp: stamp}
	var msg *Message
	switch {
	case to[0].Class != External:
		msg, err = e.reply(to[0], msgs[0].Calendar, sk, uidOf(cal), "", pair, raw)
	case byMail(in) && in.Unsigned.MessageID == mailUnrecorded:
		return ErrNoRecord
	case byMail(in):
		msg, err = e.mailAnswer(to[0], cal, self, org, pair)
	default: // a colleague who left: what was encrypted until now doesn't go out as mail
		plan.Refused = []string{string(org)}
		return nil
	}
	if err != nil {
		return err
	}
	plan.Messages, in.Sent = []Message{*msg}, &pair
	return nil
}

func decodeEncoded(cal *ical.Calendar) (*ical.Calendar, error) {
	raw, err := encodeCal(cal)
	if err != nil {
		return nil, err
	}
	return wholeEvent(raw)
}

// FiledReply is an answer on the organizer's copy.
type FiledReply struct {
	Address, Answer string
	Signer          string // the guest's account, "" when nobody this client can check signed it
	Old             bool   // not newer than the last one from this guest: drop it
	Counts          bool   // for the event as it is now
	Object          []byte
	State           skeleton.State
}

// FileReply files a guest's answer on the account's own event. An answer nobody signed, one from a
// guest whose key changed and one to an earlier time or place are kept beside the answer that counts.
func (e *Env) FileReply(in ReplyIn, cp Copy, trusted bool) (*FiledReply, error) {
	self, _ := itip.ParseAddress(e.Address)
	cal, err := e.ownEvent(cp.Base, self)
	if err != nil {
		return nil, err
	}
	if cal == nil {
		return nil, skeleton.ErrNotAttendee
	}
	if _, ok := itip.Organizer(cal); !ok {
		return nil, skeleton.ErrNotAttendee // the last guest was removed while this was under way
	}
	if _, err := wholeEvent(in.Skeleton); err != nil || len(in.Comment) > maxSealed {
		return nil, ErrEnvelope
	}
	f, err := readSkeleton(in.Skeleton)
	if err != nil {
		return nil, err
	}
	r, err := e.ReceiveReply(in, cp)
	if err != nil {
		return nil, err
	}
	answer := strings.ToUpper(r.PartStat)
	if r.Signer == "" {
		answer = answerOf(in.Skeleton, in.Attendee)
	}
	if !slices.Contains([]string{"ACCEPTED", "TENTATIVE", "DECLINED"}, answer) || f.rid != "" {
		return nil, ErrEnvelope
	}
	addr := normalize(in.Attendee)
	out := &FiledReply{Address: addr, Answer: answer, Signer: r.Signer, Old: r.Outcome == skeleton.Ignore, Object: cp.Base, State: r.State}
	if out.Old {
		return out, nil
	}
	a := skeleton.GuestAnswer{PartStat: answer, Sequence: f.seq, Named: true}
	if out.Signer == "" || !trusted {
		a.By = skeleton.AnswerUnconfirmed
	}
	guest := out.State.Instance("").Guest(addr)
	if itip.Ended(cal) {
		guest.Earlier = &a // called off: there is nothing left to come to
		return out, nil
	}
	if out.Counts = guest.Answered(a); !out.Counts {
		return out, nil
	}
	who, _ := itip.ParseAddress(addr)
	if err := itip.SetPartstat(cal, "", who, answer); err != nil {
		return nil, ErrPlan
	}
	out.Object, err = encodeCal(cal)
	return out, err
}

func answerOf(sk []byte, attendee string) string {
	cal, err := itip.Decode(sk)
	if err != nil {
		return ""
	}
	who, _ := itip.ParseAddress(normalize(attendee))
	return itip.Answer(cal, who)
}

// Discard leaves a mark in place of the account's own event that was called off. Whoever hasn't heard
// so stays untold.
func (e *Env) Discard(object []byte, state skeleton.State) (*GuestPlan, error) {
	self, _ := itip.ParseAddress(e.Address)
	cal, err := e.ownEvent(object, self)
	if err != nil {
		return nil, err
	}
	if cal == nil || !itip.Shared(cal) || !itip.Ended(cal) {
		return nil, ErrPlan
	}
	if _, ok := itip.Organizer(cal); !ok {
		return nil, ErrPlan
	}
	plan := &GuestPlan{State: state.Clone()}
	guests, _ := itip.Guests(cal)
	for _, a := range guests {
		id, err := NewMessageID()
		if err != nil {
			return nil, err
		}
		plan.NotTold = append(plan.NotTold, Untold{string(a), id})
	}
	plan.State.Instance("").Guests = nil
	plan.Object, err = encodeCal(markOf(cal))
	return plan, err
}
