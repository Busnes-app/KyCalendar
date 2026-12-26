package clientitip

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calpart"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// What arrives by ordinary mail (KyPost's docs/calendar-sealed-send-v2.md, section 8). Nobody signed it with
// a key this client knows: who sent it, and what KyPost checked (Proof), is only said. So nothing of it reaches
// an event or its state before the person has decided.

// MailIn is a calendar message that came by mail and that KyPost sealed at its edge to this account's inbox key.
type MailIn struct {
	Fields   contentkey.KyPostInbound
	Skeleton []byte // as the server stored it
	Sealed   []byte
	Arrived  time.Time
}

// openMail opens a mailed message and cuts its skeleton again. One that isn't the stored one was changed on the
// way, and nothing of it counts.
func (e *Env) openMail(in MailIn) (*calpart.Object, skelFields, *skeleton.Pair, error) {
	f := in.Fields
	if f.Account != e.Account || f.Org != e.Org || f.Cell != e.Cell {
		return nil, skelFields{}, nil, ErrNotYours
	}
	kp := e.inboxKey(f.InboxKeyVersion)
	if kp == nil {
		return nil, skelFields{}, nil, ErrNotYours
	}
	raw, err := contentkey.OpenKyPostInbound(kp, f, in.Sealed)
	if err != nil {
		return nil, skelFields{}, nil, ErrEnvelope
	}
	o, code := calpart.Parse(context.Background(), raw, f.Method)
	if code != calpart.None {
		return nil, skelFields{}, nil, ErrEnvelope
	}
	if sk, code := o.Skeleton(context.Background()); code != calpart.None || !bytes.Equal(sk, in.Skeleton) {
		return nil, skelFields{}, nil, ErrEnvelope
	}
	sf, err := readSkeleton(in.Skeleton)
	if err != nil {
		return nil, skelFields{}, nil, err
	}
	t, err := time.Parse(dtstampLayout, sf.stamp)
	if err != nil || in.Arrived.IsZero() {
		return nil, skelFields{}, nil, ErrEnvelope
	}
	if at := in.Arrived.UTC().Truncate(time.Second); t.After(at) {
		t = at // a clock that is ahead doesn't hold up what comes later
	}
	return o, sf, &skeleton.Pair{Sequence: sf.seq, DTStamp: t}, nil
}

// What an answer by mail means for the account's event.
const (
	MailOffered = "offered"  // the organizer decides
	MailHistory = "history"  // shown, and never offered
	MailOneDate = "one_date" // for one date of a series
	MailOld     = "old"      // not newer than the last one from this guest: drop it
)

// MailAnswer is an answer that came by mail, on the organizer's copy.
type MailAnswer struct {
	Outcome         string
	Address, Answer string
	Current         bool // about the event as it is, not an earlier time or place
	// Object and State are the copy with it, set only when the organizer accepted it.
	Object []byte
	State  skeleton.State
}

// OpenMailAnswer reads an answer that came by mail. It files nothing, unless the organizer takes one that is
// offered (accept): it is theirs then, as if they had set it (SetAnswer). Only somebody told by mail answers by
// mail, and an answer they signed stays.
func (e *Env) OpenMailAnswer(in MailIn, cp Copy, accept bool) (*MailAnswer, error) {
	o, sf, pair, err := e.openMail(in)
	if err != nil {
		return nil, err
	}
	out := &MailAnswer{Outcome: MailHistory, Address: o.Attendee, Answer: o.PartStat()}
	if o.Method != itip.MethodReply || o.Attendee != in.Fields.From || !answers(out.Answer) {
		return nil, ErrEnvelope
	}
	self, _ := itip.ParseAddress(e.Address)
	who, ok := itip.ParseAddress(normalize(o.Attendee))
	if !ok || cp.Base == nil {
		return out, nil
	}
	cal, err := wholeEvent(cp.Base)
	if err != nil {
		return nil, err
	}
	// Every guest knows the UID, and an answer to somebody else, passed on, is still signed as it was.
	if org, ok := itip.Organizer(cal); !ok || org != self || normalize(o.Organizer) != normalize(string(self)) || uidOf(cal) != sf.uid {
		return out, nil
	}
	st := cp.State.Clone()
	inst := st.Instance("")
	g := inst.Guest(string(who))
	if guests, _ := itip.Guests(cal); g.Removed || itip.Ended(cal) || !slices.Contains(guests, who) {
		return out, nil
	}
	if g.Told != skeleton.ToldOutside || g.Answer != nil && g.Answer.By == "" {
		return out, nil
	}
	if sf.rid != "" {
		out.Outcome = MailOneDate
		return out, nil
	}
	n, newest := g.Newest(), uint64(itip.Sequence(cal))
	if n != nil {
		newest = n.Sequence
		if sf.seq == 0 && newest > 0 { // some programs never name the version
			out.Current = !n.Cancel && g.Unmoved() && inst.Moved <= n.Since
			pair.Sequence = newest
		} else {
			out.Current = !n.Cancel && sf.seq >= max(n.Since, inst.Moved) && slices.ContainsFunc(g.Versions, func(v skeleton.GuestVersion) bool { return v.Sequence == sf.seq })
		}
	}
	pair.Sequence = min(pair.Sequence, newest) // a version nobody sent doesn't hold up what comes later
	if inst.ApplyReply(string(who), *pair, false) == skeleton.Ignore {
		out.Current = false
		// Written before the organizer decided: they see it when it says something they haven't seen.
		if a := g.Answer; a == nil || a.By != skeleton.AnswerOrganizer || a.PartStat == out.Answer || g.Earlier != nil && g.Earlier.PartStat == out.Answer {
			out.Outcome = MailOld
		}
		return out, nil
	}
	out.Outcome = MailOffered
	if accept {
		out.State = st
		out.Object, err = fileAnswer(cal, inst, who, out.Answer)
	}
	return out, err
}

// SetAnswer sets a guest's answer on the account's own event, as the organizer heard it in some other way. Nobody
// is told.
func (e *Env) SetAnswer(object []byte, state skeleton.State, guest, answer string) (*GuestPlan, error) {
	self, _ := itip.ParseAddress(e.Address)
	cal, err := e.ownEvent(object, self)
	if err != nil {
		return nil, err
	}
	who, ok := itip.ParseAddress(normalize(guest))
	if !ok || cal == nil || !answers(answer) {
		return nil, ErrPlan
	}
	if itip.Ended(cal) {
		return nil, ErrEnded
	}
	if guests, _ := itip.Guests(cal); !slices.Contains(guests, who) {
		return nil, skeleton.ErrNotAttendee
	}
	plan := &GuestPlan{Unchanged: true, State: state.Clone()}
	in := plan.State.Instance("")
	// As of now: whatever the guest wrote before is older, and whatever they write later isn't.
	pair := skeleton.Pair{Sequence: uint64(itip.Sequence(cal)), DTStamp: skeleton.NextDTStamp(e.now(), nil)}
	if n := in.Guest(string(who)).Newest(); n != nil {
		pair.Sequence = n.Sequence // what they write from now on is about this one
	}
	for _, r := range in.Replies {
		if u := r.Unsigned; r.Address == skeleton.NormalizeAddress(string(who)) && u != nil && !pair.After(u) {
			pair = skeleton.Pair{Sequence: u.Sequence, DTStamp: skeleton.NextDTStamp(pair.DTStamp, u)}
		}
	}
	in.ApplyReply(string(who), pair, false)
	plan.Object, err = fileAnswer(cal, in, who, answer)
	return plan, err
}

// fileAnswer files answer as the organizer's own, about the event as it is.
func fileAnswer(cal *ical.Calendar, in *skeleton.InstanceState, who itip.Address, answer string) ([]byte, error) {
	g := in.Guest(string(who))
	if g.Answer != nil && g.Answer.PartStat != answer {
		g.Earlier = g.Answer
	}
	g.Answer = &skeleton.GuestAnswer{PartStat: answer, Sequence: uint64(itip.Sequence(cal)), Named: true, By: skeleton.AnswerOrganizer}
	if itip.SetPartstat(cal, "", who, answer) != nil {
		return nil, ErrPlan
	}
	return encodeCal(cal)
}

func answers(partstat string) bool {
	return slices.Contains([]string{"ACCEPTED", "TENTATIVE", "DECLINED"}, partstat)
}

// OpenMailInvitation reads an invitation, a change or a cancellation that came by mail against the account's copy
// of the event. It files nothing: whether anything of it is filed is always the person's decision, and a copy is
// touched only by a mail from who invited by mail, addressed to this account.
func (e *Env) OpenMailInvitation(in MailIn, cp Copy) (*Invitation, error) {
	o, sf, pair, err := e.openMail(in)
	if err != nil {
		return nil, err
	}
	if o.Method == itip.MethodReply {
		return nil, ErrEnvelope
	}
	self, _ := itip.ParseAddress(e.Address)
	org := normalize(o.Organizer)
	out := &Invitation{Organizer: org, Source: "mail", State: cp.State.Clone(),
		Answerable: o.Recorded(in.Fields.From, calpart.Proof(in.Fields.Proof))}
	cal, err := wholeEvent(o.ICS)
	if err != nil {
		return nil, err
	}
	msg := onlyGuestProps(cal)
	keepStamp(msg, cal)
	if out.Shown, err = encodeCal(msg); err != nil {
		return nil, err
	}
	guests, err := itip.Guests(msg)
	named := err == nil && slices.Contains(guests, self)
	var have *ical.Calendar
	if cp.Base != nil {
		if have, err = wholeEvent(cp.Base); err != nil {
			return nil, err
		}
	}
	inst := out.State.Instance("")
	if held := latest(inst); held != nil {
		// The same version and time again is no news, but a cancellation still ends what it cancels.
		same := !pair.After(&held.Pair) && !held.After(pair)
		if held.After(pair) || same && (o.Method != itip.MethodCancel || held.Method == itip.MethodCancel) {
			out.Outcome = InvitationOld
			return out, nil
		}
	}
	out.Outcome = InvitationBeside
	from, known := itip.Address(""), have == nil
	if have != nil {
		from, known = itip.Organizer(have)
		known = known && byMail(inst) && normalize(string(from)) == org
	}
	if !named || !known || o.Organizer != in.Fields.From || org == normalize(string(self)) {
		return out, nil
	}
	next, _, err := out.next(sf.method, msg, have, cp.Foreign, self)
	if err != nil {
		return nil, err
	}
	id := in.Fields.EventID
	if _, before := ByMail(cp.State); !out.Answerable && !before {
		id = mailUnrecorded
	}
	inst.Unsigned = &skeleton.Message{Pair: *pair, MessageID: id, Method: sf.method, SkeletonHash: contentkey.SkeletonHash(in.Skeleton)}
	out.Object, err = encodeCal(next)
	return out, err
}

// latest is the newest message the copy holds.
func latest(in *skeleton.InstanceState) *skeleton.Message {
	if in.Signed != nil && (in.Unsigned == nil || in.Signed.After(&in.Unsigned.Pair)) {
		return in.Signed
	}
	return in.Unsigned
}
