package clientitip

import (
	"bytes"
	"errors"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

var (
	// ErrEnvelope is an envelope whose record, skeleton or content doesn't hold together: it is
	// dropped and alerts.
	ErrEnvelope = errors.New("clientitip: envelope refused")
	// ErrNotYours is an envelope sealed to an inbox key that isn't the recipient's own current
	// one ("someone sealed to a key that isn't yours", Launch trust).
	ErrNotYours = errors.New("clientitip: envelope sealed to a key that isn't yours")
	// ErrCompletion is a completion that names no signed skeleton-only message the copy holds at
	// its pair, method and skeleton hash, or one not signed by the ORGANIZER's device.
	ErrCompletion = errors.New("clientitip: completion refused")
	// ErrNotFoldTarget is an inbox part in a calendar EE8 doesn't let it fold into: it is
	// neither folded nor uploaded under that calendar's key, and alerts.
	ErrNotFoldTarget = errors.New("clientitip: not a fold target for this envelope")
)

// Inbound is one envelope as the server served it (an inbox part or a scheduling-inbox row).
type Inbound struct {
	Record   []byte
	Sealed   []byte // nil for a skeleton-only envelope
	Skeleton []byte
	// ReceivedAfterEnding: the client learned of the signer's revocation before this arrived.
	ReceivedAfterEnding bool
}

// Copy is the recipient's existing copy of the event: its base iCalendar (nil for none), scheduling
// state, and where all of its content came from ("mail" if that isn't one source).
type Copy struct {
	Base   []byte
	State  skeleton.State
	Source skeleton.Source
	// Foreign: its text is marked as not the holder's (clientcore.Origin). A message about the event
	// takes none of it along, as what is filed then no longer carries that mark.
	Foreign bool
}

// Received is what an envelope does to a copy.
type Received struct {
	// Signer is the authorised signer's account; empty for an unsigned or wrongly signed
	// envelope, which is shown as untrusted (EE4(4)).
	Signer     string
	Outcome    skeleton.Outcome
	Completion bool
	// Content is the opened KYB2 base, nil for a skeleton-only envelope or when nothing applies.
	Content []byte
	// Source is the trust source a fold gives the content: Signed(signer), or for an unsigned
	// envelope one of the untrusted labels, "mail" unless it says booking, feed, room or meeting.
	// It is never Holder or a signed source without a verified signature.
	Source skeleton.Source
	State  skeleton.State
}

type skelFields struct {
	method, uid, rid, stamp string
	seq                     uint64
	organizer               string
}

func readSkeleton(sk []byte) (skelFields, error) {
	cal, err := itip.Decode(sk)
	if err != nil {
		return skelFields{}, ErrEnvelope
	}
	var f skelFields
	if p := cal.Props.Get(ical.PropMethod); p != nil {
		f.method = p.Value
	}
	f.uid, f.rid, f.seq = uidOf(cal), messageRID(cal), sequenceOf(cal)
	evs := events(cal)
	if len(evs) == 0 {
		return skelFields{}, ErrEnvelope
	}
	for _, ev := range evs {
		p := ev.Props.Get(ical.PropDateTimeStamp)
		if p == nil {
			return skelFields{}, ErrEnvelope
		}
		if f.stamp == "" || p.Value > f.stamp {
			f.stamp = p.Value
		}
		if o := ev.Props.Get(ical.PropOrganizer); o != nil {
			f.organizer = skeleton.NormalizeAddress(o.Value)
		}
	}
	return f, nil
}

// accountOf resolves an address to the account whose verified bundle names it: none when no
// bundle or several do.
func (e *Env) accountOf(addr string) string {
	if ids := e.accountsFor(normalize(addr)); len(ids) == 1 {
		return ids[0]
	}
	return ""
}

// verifySender returns the sender's account when the record carries a valid signature by one of
// its devices and names one of its accepted bundles; "" otherwise.
func (e *Env) verifySender(r contentkey.Record, accountField, bundleField string, afterEnding bool) string {
	acct := string(r.Field(accountField))
	a := e.Dir[acct]
	if acct == "" || a == nil || a.Devices == nil || a.Bundles == nil || len(r.Sigs) != 1 {
		return ""
	}
	if a.Devices.VerifyLive(r, afterEnding) != nil {
		return ""
	}
	bh := r.Field(bundleField)
	if len(bh) != 32 {
		return ""
	}
	if _, ok := a.Bundles.Accepted[[32]byte(bh)]; !ok {
		return ""
	}
	return acct
}

func (e *Env) inboxKey(version uint64) *contentkey.KeyPair {
	if e.Device != nil && e.Device.InboxVer == version {
		return e.Device.InboxKey
	}
	return e.InboxKeys[version]
}

// Receive checks an envelope and orders it on the copy (EE8):
//   - the record must be this org's envelope to this account (or, skeleton-only, to its address
//     before it had an account), its skeleton hash the skeleton's, and its method, UID,
//     RECURRENCE-ID, SEQUENCE and DTSTAMP the skeleton's;
//   - a sealed one must name this account's own inbox key and open under it;
//   - only a valid signature by the authorised signer makes it trusted; anything else is shown
//     as untrusted and never changes what a signed message set;
//   - a completion applies only to the signed skeleton-only message the copy holds, signed by a
//     currently valid device of its ORGANIZER;
//   - otherwise RFC 5546's (SEQUENCE, DTSTAMP) order on the copy decides.
func (e *Env) Receive(in Inbound, cp Copy) (*Received, error) {
	rec, err := contentkey.DecodeRecord(in.Record)
	if err != nil || rec.Type != contentkey.TypeEnvelope || rec.Scope != e.Org {
		return nil, ErrEnvelope
	}
	to := string(rec.Field("recipient account"))
	if to != e.Account && (in.Sealed != nil || to != e.Address) {
		return nil, ErrEnvelope
	}
	if !bytes.Equal(rec.Field("skeleton hash"), contentkey.SkeletonHash(in.Skeleton)) {
		return nil, ErrEnvelope
	}
	sf, err := readSkeleton(in.Skeleton)
	if err != nil {
		return nil, err
	}
	method := string(rec.Field("method"))
	stamp := string(rec.Field("DTSTAMP"))
	if sf.method != method || sf.uid != string(rec.Field("UID")) || sf.rid != string(rec.Field("RECURRENCE-ID")) ||
		sf.seq != rec.FieldInt("SEQUENCE") || sf.stamp != stamp || method == "REPLY" {
		return nil, ErrEnvelope
	}
	t, err := time.Parse(dtstampLayout, stamp)
	if err != nil {
		return nil, ErrEnvelope
	}
	pair := skeleton.Pair{Sequence: sf.seq, DTStamp: t}
	var content []byte
	if in.Sealed != nil {
		a := e.Dir[e.Account]
		if a == nil || contentkey.CheckIncomingEnvelope(rec, e.Account, a.Bundles) != nil {
			return nil, ErrNotYours
		}
		kp := e.inboxKey(rec.FieldInt("recipient inbox key version"))
		if kp == nil {
			return nil, ErrNotYours
		}
		if content, err = contentkey.OpenEnvelope(kp, rec, in.Sealed); err != nil {
			return nil, ErrEnvelope
		}
	} else if len(rec.Field("ciphertext hash")) != 0 {
		return nil, ErrEnvelope
	}
	signer := e.verifySender(rec, "sender account", "sender bundle hash", in.ReceivedAfterEnding)
	if err := skeleton.Authorize(cp.Base, skeleton.Incoming{Method: method, Skeleton: in.Skeleton, Signer: signer}, e.accountOf); err != nil {
		if !errors.Is(err, skeleton.ErrNotOrganizer) {
			return nil, err
		}
		signer = "" // signed, but not by the ORGANIZER: untrusted, never authorised
	}
	out := &Received{Signer: signer, State: cp.State.Clone()}
	out.Source = unsignedSource(rec.Field("provenance"))
	if signer != "" {
		out.Source = skeleton.Signed(signer)
	}
	inst := out.State.Instance(sf.rid)
	if c := string(rec.Field("completes")); c != "" {
		// Only the ORGANIZER's currently valid device signs a completion.
		if signer == "" || in.Sealed == nil || e.verifySender(rec, "sender account", "sender bundle hash", true) == "" ||
			!inst.Completes(c, pair, method, rec.Field("skeleton hash")) {
			return nil, ErrCompletion
		}
		out.Outcome, out.Completion, out.Content = skeleton.Apply, true, content
		return out, nil
	}
	out.Outcome = inst.ApplyMessage(skeleton.Message{Pair: pair, MessageID: string(rec.Field("message ID")), Method: method,
		SkeletonHash: rec.Field("skeleton hash")}, signer != "")
	if out.Outcome != skeleton.Ignore {
		out.Content = content
	}
	return out, nil
}

// unsignedSource is the trust source an envelope with no verified signature gets: its
// provenance only when that is one of the untrusted labels, otherwise "mail". An unsigned
// envelope never names itself Holder or Signed(account): anyone holding the public inbox key
// can write one (EE4(4)).
func unsignedSource(provenance []byte) skeleton.Source {
	switch p := string(provenance); p {
	case "mail", "booking", "feed", "room", "meeting":
		return skeleton.Source(p)
	}
	return "mail"
}

// FoldTarget decides whether an inbox part the server placed in calendarID may be folded and
// uploaded under that calendar's key (EE8): only a calendar this account owns (record #1 of its
// verified chain is the account's own `create`, signed as owner) that is its pinned default
// calendar, has a verified head listing it as sole holder, or is the calendar its pin store
// records for this (ORGANIZER, UID). A co-holder's stub with the same UID makes no calendar a
// target: only the pin store's `event-calendar` entry, which only a verified client sets, does.
func (e *Env) FoldTarget(calendarID string, chain *contentkey.KeyChain, organizer, uid string) error {
	if chain == nil || chain.ID != calendarID {
		return ErrNotFoldTarget
	}
	owned, sole := chain.FoldFacts(e.Account)
	if !owned || e.Pins == nil {
		return ErrNotFoldTarget
	}
	if def, ok := e.Pins.DefaultCalendar(e.Account); ok && def == calendarID {
		return nil
	}
	if sole {
		return nil
	}
	if ec, ok := e.Pins.EventCalendar(e.accountOf(organizer), uid); ok && ec == calendarID {
		return nil
	}
	return ErrNotFoldTarget
}

// ReplyIn is a reply as the organizer's client receives it.
type ReplyIn struct {
	Record   []byte // nil for a skeleton-only reply from mail (the KyPost RSVP card)
	Comment  []byte // COMMENT ciphertext, if any
	Skeleton []byte
	Attendee string // the address it answers for
	// ReceivedAfterEnding: the client learned of the signer's revocation before this arrived.
	ReceivedAfterEnding bool
}

// ReplyResult is what a reply does on the organizer's copy.
type ReplyResult struct {
	Signer  string // the attendee's account when validly signed
	Outcome skeleton.Outcome
	// Flagged: a signed PARTSTAT that differs from the skeleton's (tampering). An unsigned
	// reply's skeleton PARTSTAT is never flagged: it is shown as "answered from mail".
	Flagged bool
	// PartStat is the answer: a signed reply's record, an unsigned one's skeleton.
	PartStat string
	// Comment is the opened COMMENT. It belongs in the organizer's own account-sealed store,
	// never in a part or base of a calendar other holders read (EE8).
	Comment []byte
	State   skeleton.State
}

// ReceiveReply checks and orders a reply on the organizer's copy (EE8): only the attendee it
// answers for signs it, only an ATTENDEE already in the copy's base answers, and replies are
// ordered per attendee.
func (e *Env) ReceiveReply(in ReplyIn, cp Copy) (*ReplyResult, error) {
	sf, err := readSkeleton(in.Skeleton)
	if err != nil || sf.method != "REPLY" {
		return nil, ErrEnvelope
	}
	t, err := time.Parse(dtstampLayout, sf.stamp)
	if err != nil {
		return nil, ErrEnvelope
	}
	addr := normalize(in.Attendee)
	out := &ReplyResult{State: cp.State.Clone()}
	var rec contentkey.Record
	if in.Record != nil {
		if rec, err = contentkey.DecodeRecord(in.Record); err != nil || rec.Type != contentkey.TypeReply || rec.Scope != e.Org ||
			string(rec.Field("organizer account")) != e.Account || string(rec.Field("UID")) != sf.uid ||
			string(rec.Field("RECURRENCE-ID")) != sf.rid || rec.FieldInt("SEQUENCE") != sf.seq || string(rec.Field("DTSTAMP")) != sf.stamp {
			return nil, ErrEnvelope
		}
		out.Signer = e.verifySender(rec, "attendee account", "attendee bundle hash", in.ReceivedAfterEnding)
		if out.Signer != "" && e.accountOf(addr) != out.Signer {
			out.Signer = ""
		}
	}
	if err := skeleton.Authorize(cp.Base, skeleton.Incoming{Method: "REPLY", Skeleton: in.Skeleton, Signer: out.Signer,
		Attendee: addr, RecurrenceID: sf.rid}, e.accountOf); err != nil {
		return nil, err
	}
	if out.Signer != "" {
		match, err := skeleton.ReplyMatches(in.Skeleton, sf.rid, addr, string(rec.Field("PARTSTAT")))
		if err != nil {
			return nil, ErrEnvelope
		}
		out.Flagged, out.PartStat = !match, string(rec.Field("PARTSTAT"))
		if len(in.Comment) > 0 {
			kp := e.inboxKey(rec.FieldInt("organizer inbox key version"))
			if kp == nil {
				return nil, ErrNotYours
			}
			if out.Comment, err = contentkey.OpenComment(kp, rec, in.Comment); err != nil {
				return nil, ErrEnvelope
			}
		}
	}
	out.Outcome = out.State.Instance(sf.rid).ApplyReply(addr, skeleton.Pair{Sequence: sf.seq, DTStamp: t}, out.Signer != "")
	return out, nil
}

// MailIn is an invitation that came from outside by mail and that KyPost sealed at its edge to
// this account's inbox key (KyPost's docs/calendar-sealed-send-v2.md, section 4.5): the readable
// skeleton KyPost cut, and the whole object as mailed, sealed.
type MailIn struct {
	Fields   contentkey.KyPostInbound
	Method   string
	Skeleton []byte // as the server stored it
	Sealed   []byte
}

// MailOpened is a mailed invitation as this client read it.
type MailOpened struct {
	Skeleton []byte // the client's own split of the opened object
	Content  []byte // its KYB2 base
	// ServerDiffers: the stored skeleton isn't the client's split. The client's split is shown;
	// the stored one is the server's, not the sender's.
	ServerDiffers bool
}

// OpenMail opens a sealed mailed invitation with this account's inbox key and splits it itself.
// Everything in it came from outside: it is untrusted mail whatever it claims (EE8).
func (e *Env) OpenMail(in MailIn) (*MailOpened, error) {
	f := in.Fields
	if f.Account != e.Account || f.Org != e.Org || f.Cell != e.Cell {
		return nil, ErrNotYours
	}
	kp := e.inboxKey(f.InboxKeyVersion)
	if kp == nil {
		return nil, ErrNotYours
	}
	obj, err := contentkey.OpenKyPostInbound(kp, f, in.Sealed)
	if err != nil {
		return nil, ErrEnvelope
	}
	sk, base, err := skeleton.SplitV2(obj, "mail")
	if err != nil {
		return nil, ErrEnvelope
	}
	content, err := skeleton.EncodeBase(base, 0)
	if err != nil {
		return nil, ErrEnvelope
	}
	return &MailOpened{Skeleton: sk, Content: content, ServerDiffers: !bytes.Equal(sk, in.Skeleton)}, nil
}

// ReceiveMail orders a mailed REQUEST or CANCEL on the copy. It is never signed: it never
// changes what a signed message set, and it is shown as mail.
func (e *Env) ReceiveMail(in MailIn, cp Copy) (*Received, *MailOpened, error) {
	op, err := e.OpenMail(in)
	if err != nil {
		return nil, nil, err
	}
	sf, err := readSkeleton(op.Skeleton)
	if err != nil {
		return nil, nil, err
	}
	if sf.method != in.Method || (sf.method != "REQUEST" && sf.method != "CANCEL") {
		return nil, nil, ErrEnvelope
	}
	t, err := time.Parse(dtstampLayout, sf.stamp)
	if err != nil {
		return nil, nil, ErrEnvelope
	}
	if err := skeleton.Authorize(cp.Base, skeleton.Incoming{Method: sf.method, Skeleton: op.Skeleton}, e.accountOf); err != nil &&
		!errors.Is(err, skeleton.ErrNotOrganizer) {
		return nil, nil, err
	}
	out := &Received{Source: "mail", State: cp.State.Clone()}
	inst := out.State.Instance(sf.rid)
	out.Outcome = inst.ApplyMessage(skeleton.Message{Pair: skeleton.Pair{Sequence: sf.seq, DTStamp: t},
		MessageID: in.Fields.EventID, Method: sf.method, SkeletonHash: contentkey.SkeletonHash(op.Skeleton)}, false)
	if out.Outcome != skeleton.Ignore {
		out.Content = op.Content
	}
	return out, op, nil
}
