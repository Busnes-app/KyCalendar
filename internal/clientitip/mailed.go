package clientitip

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/calpart"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// What arrives by ordinary mail (KyPost's docs/calendar-sealed-send-v2.md, section 8). Nobody signed it with
// a key this client knows. At best the domain it came from signed the mail, which KyPost checked (Proof).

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
	MailCounts  = "counts"   // the guest's own answer to the event as it is
	MailOffered = "offered"  // the organizer decides: nobody proved who sent it, or it is about an earlier time
	MailHistory = "history"  // shown, and never offered
	MailOneDate = "one_date" // for a date the series doesn't have, or has no more: shown, and never offered
	MailOld     = "old"      // not newer than the last one from this guest: drop it
)

// MailAnswer is an answer that came by mail, on the organizer's copy.
type MailAnswer struct {
	Outcome         string
	Address, Answer string
	Date            string // the one date of a series it is for, as calendar.Expand names it
	// Object and State are the copy with it, nil when there is nothing to file.
	Object []byte
	State  skeleton.State
}

// OpenMailAnswer reads an answer that came by mail. With accept, the organizer takes one that is offered: it
// is theirs then, as if they had set it (SetAnswer).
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
	if guests, _ := itip.Guests(cal); st.Instance("").Guest(string(who)).Removed || itip.Ended(cal) || !slices.Contains(guests, who) {
		return out, nil
	}
	var rid string
	if sf.rid != "" {
		// Other programs write the date in their own way, in UTC for one.
		sk, err := itip.Decode(in.Skeleton)
		if err != nil {
			return nil, ErrEnvelope
		}
		key, _ := calendar.OccurrenceKey(cal, events(sk)[0].Props.Get(ical.PropRecurrenceID))
		if rid, err = calendar.RecurrenceValue(cal, key); err != nil || dateKey(cal, rid) != key {
			out.Outcome = MailOneDate
			return out, nil
		}
		out.Date = key
	}
	st.Instance(rid).Guest(string(who))
	inst, on := st.Instance(""), st.Instance(rid) // both are there: neither moves the other
	g, at := inst.Guest(string(who)), on.Guest(string(who))
	moved := max(inst.Moved, on.Moved)
	n, seq := g.Newest(), sf.seq
	counts := in.Fields.Proof == contentkey.ProofSender && n != nil && !n.Cancel
	if n != nil && seq == 0 && n.Sequence > 0 { // some programs never name the version
		counts = counts && g.Unmoved() && moved <= n.Since
		seq, pair.Sequence = n.Since, n.Sequence
	} else {
		counts = counts && seq >= max(n.Since, moved) && slices.ContainsFunc(g.Versions, func(v skeleton.GuestVersion) bool { return v.Sequence == seq })
	}
	if on.ApplyReply(string(who), *pair, false) == skeleton.Ignore {
		a := skeleton.GuestAnswer{PartStat: out.Answer, Sequence: seq, Named: true, By: skeleton.AnswerMail}
		if at.Answer == nil || at.Answer.By != skeleton.AnswerOrganizer || at.Earlier != nil && *at.Earlier == a {
			out.Outcome = MailOld
			return out, nil
		}
		at.Earlier = &a // written before the organizer decided
		out.Object, out.State = cp.Base, st
		return out, nil
	}
	if counts {
		before := at.Answer
		if heard(&st, rid, string(who), skeleton.GuestAnswer{PartStat: out.Answer, Sequence: seq, Named: true, By: skeleton.AnswerMail}) {
			if before != nil && before.By == skeleton.AnswerOrganizer && before.PartStat != out.Answer {
				at.Earlier = before // the page says what it replaced
			}
			out.Outcome = MailCounts
			out.Object, err = answered(cal, st, rid, who)
			out.State = st
			return out, err
		}
	}
	out.Outcome = MailOffered
	if accept {
		out.Object, out.State, err = e.setAnswer(cal, cp.State, rid, who, out.Answer)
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
	plan := &GuestPlan{Unchanged: true}
	plan.Object, plan.State, err = e.setAnswer(cal, state, "", who, answer)
	return plan, err
}

// setAnswer files answer, for date rid or "" for the series, as the organizer's own, about the newest version and as
// of now: whatever the guest wrote before doesn't replace it, and whatever they write later does.
func (e *Env) setAnswer(cal *ical.Calendar, state skeleton.State, rid string, who itip.Address, answer string) ([]byte, skeleton.State, error) {
	if guests, _ := itip.Guests(cal); !slices.Contains(guests, who) {
		return nil, nil, skeleton.ErrNotAttendee
	}
	st := state.Clone()
	seq := uint64(itip.Sequence(cal))
	pair := skeleton.Pair{Sequence: seq, DTStamp: skeleton.NextDTStamp(e.now(), nil)}
	if n := st.Instance("").Guest(string(who)).Newest(); n != nil {
		pair.Sequence = n.Sequence // what they write from now on is about this one
	}
	in := st.Instance(rid)
	for _, r := range in.Replies {
		if u := r.Unsigned; r.Address == skeleton.NormalizeAddress(string(who)) && u != nil && !pair.After(u) {
			pair = skeleton.Pair{Sequence: u.Sequence, DTStamp: skeleton.NextDTStamp(pair.DTStamp, u)}
		}
	}
	in.ApplyReply(string(who), pair, false)
	g := in.Guest(string(who))
	if g.Answer != nil && g.Answer.PartStat != answer {
		g.Earlier = g.Answer
	}
	g.Answer = &skeleton.GuestAnswer{PartStat: answer, Sequence: seq, Named: true, By: skeleton.AnswerOrganizer}
	raw, err := answered(cal, st, rid, who)
	return raw, st, err
}

func answers(partstat string) bool {
	return slices.Contains([]string{"ACCEPTED", "TENTATIVE", "DECLINED"}, partstat)
}

// answered is cal with what st says of who's answers, on date rid if it was changed, or on the series and all its
// changed dates for "": one answered on its own, or moved since, keeps what it has.
func answered(cal *ical.Calendar, st skeleton.State, rid string, who itip.Address) ([]byte, error) {
	for _, d := range itip.Dates(cal) {
		if rid == "" || d == rid {
			answer := "NEEDS-ACTION"
			if a, _, _ := st.AnswerOn(d, string(who)); a != nil {
				answer = a.PartStat
			}
			itip.Record(cal, d, who, answer)
		}
	}
	return encodeCal(cal)
}

// OpenMailInvitation reads an invitation, a change or a cancellation that came by mail against the account's copy
// of the event. It files nothing. A copy is touched only by a mail from who invited by mail, addressed to this
// account, and by itself only when Proven; a new invitation is always the person's decision.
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
	out := &Invitation{Organizer: org, Source: "mail", State: cp.State.Clone(), Proven: in.Fields.Proof == contentkey.ProofSender,
		Answerable: o.Recorded(in.Fields.From, calpart.Proof(in.Fields.Proof))}
	cal, err := wholeEvent(o.ICS)
	if err != nil {
		return nil, err
	}
	if !itip.OneList(cal) {
		return nil, ErrRepeats // their program can have other guests for one date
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
