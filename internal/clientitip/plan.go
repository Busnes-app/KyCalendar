package clientitip

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// Kind is what a planned message carries.
type Kind int

const (
	// KindEnvelope is a signed envelope: readable skeleton, content sealed to an inbox key.
	KindEnvelope Kind = iota + 1
	// KindSkeletonOnly is a signed envelope with no content, for an unenrolled internal
	// recipient (EE23). The content waits in the organizer's own copy.
	KindSkeletonOnly
	// KindReply is an attendee's reply: skeleton-only PARTSTAT, a signed reply record and an
	// optional COMMENT sealed to the organizer's inbox key (EE8).
	KindReply
	// KindKyPost is plain iMIP for an external recipient, sealed to KyPost's pinned sending key
	// (EE10). KyCalendar's server can't open it.
	KindKyPost
)

// Message is one planned outbox row. Nothing in it is readable content except Skeleton, which is
// EE3's readable set.
type Message struct {
	Kind                      Kind
	To                        Recipient
	Method, UID, RecurrenceID string
	Pair                      skeleton.Pair
	// MessageID is random and is also the outbox dedupe key: never derived from content (EE10).
	MessageID string
	Skeleton  []byte // the readable skeleton as sent; nil for KyPost
	Record    []byte // the encoded envelope or reply record; nil for KyPost
	Sealed    []byte // envelope ciphertext, COMMENT ciphertext, or KyPost ciphertext
	KyPost    *contentkey.KyPostMail
	// Notice is shown to the sender before sending, for external mail (EE10).
	Notice string
}

// Pending is a sending device's local record of a skeleton-only message (EE8, EE23): only that
// device may complete it, and only while the copy's content, skeleton and pair still match. A
// web session keeps none, so its skeleton-only messages are never completed.
type Pending struct {
	DeviceID                    string // the sending device: only it completes
	Recipient, RecipientAddress string
	MessageID, Method           string
	UID, RecurrenceID           string
	Pair                        skeleton.Pair
	Skeleton                    []byte
	SkeletonHash                []byte
	Content                     []byte // the KYB2 base the completion seals
	Object                      []byte // the merged object it was planned from
}

// Plan is what one edit sends.
type Plan struct {
	Messages []Message
	// State is the copy's scheduling state after sending: Sent moves, and every skeleton-only
	// message is listed as awaiting (it says what is pending and authorises nothing).
	State skeleton.State
	// Pending is this device's local completion records: verified devices only, never web-keyring.
	Pending []Pending
	// NotSetUp lists internal recipients who haven't set up encryption.
	NotSetUp []string
	// Refused lists recipients who got nothing: a key-change block, a forked chain, or no
	// pinned KyPost key for external mail. A refused internal recipient never gets mail.
	Refused []string
}

// Edit is one write of the user's own object.
type Edit struct {
	// Old and New are the merged object before and after (nil Old: create; nil New: delete).
	// They come from MergeV2, so an address only the skeleton carries is already left out.
	Old, New []byte
	State    skeleton.State
	// Flagged are addresses a merge flagged (EE4(6)): they get nothing unless Approved, which
	// the user sets explicitly after seeing them.
	Flagged, Approved []string
	// Only, when set, limits the messages to these recipients (a re-send).
	Only []string
}

var (
	// ErrPlan is an edit the planner can't send as it stands.
	ErrPlan = errors.New("clientitip: the edit can't be scheduled")
	// ErrNoSender is a client with no verified bundle of its own to send under.
	ErrNoSender = errors.New("clientitip: no verified bundle of the sending account")
)

// NewMessageID is a random message ID: 128 bits, URL-safe.
func NewMessageID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func (e *Env) ownBundle() (contentkey.Record, bool) {
	a := e.Dir[e.Account]
	if a == nil || a.Bundles == nil {
		return contentkey.Record{}, false
	}
	return a.Bundles.Head()
}

func (e *Env) sign(r contentkey.Record) (contentkey.Record, error) {
	if e.Device == nil {
		return r, nil // an unverified web session signs nothing
	}
	err := r.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: e.Account, Version: e.Device.DeviceID}, e.Device.DeviceSign)
	return r, err
}

func decodeCal(b []byte) (*ical.Calendar, error) {
	if b == nil {
		return nil, nil
	}
	return itip.Decode(b)
}

func encodeCal(c *ical.Calendar) ([]byte, error) {
	var buf bytes.Buffer
	if err := ical.NewEncoder(&buf).Encode(c); err != nil {
		return nil, ErrPlan
	}
	return buf.Bytes(), nil
}

func events(c *ical.Calendar) []*ical.Component {
	var out []*ical.Component
	for _, ch := range c.Children {
		if ch.Name == ical.CompEvent || ch.Name == ical.CompToDo {
			out = append(out, ch)
		}
	}
	return out
}

func ridOf(c *ical.Component) string {
	if p := c.Props.Get(ical.PropRecurrenceID); p != nil {
		return p.Value
	}
	return ""
}

// messageRID is the message's RECURRENCE-ID: empty for the whole series, or the one instance
// every component names.
func messageRID(c *ical.Calendar) string {
	evs := events(c)
	if len(evs) == 0 {
		return ""
	}
	rid := ridOf(evs[0])
	for _, ev := range evs[1:] {
		if ridOf(ev) != rid {
			return ""
		}
	}
	return rid
}

func sequenceOf(c *ical.Calendar) uint64 {
	var top uint64
	for _, ev := range events(c) {
		if p := ev.Props.Get(ical.PropSequence); p != nil {
			if n, err := strconv.ParseUint(p.Value, 10, 64); err == nil {
				top = max(top, n)
			}
		}
	}
	return top
}

func uidOf(c *ical.Calendar) string {
	for _, ev := range events(c) {
		if p := ev.Props.Get(ical.PropUID); p != nil {
			return p.Value
		}
	}
	return ""
}

// PlanEdit plans every message an edit produces (EE8). It reuses only itip.Outgoing's pure
// rules, takes recipients from the merged object, resolves each through the pinned directory,
// signed rosters and the signed domain list (EE23), seals and signs, and fails closed: a
// recipient it can't resolve or seal to gets no content.
func (e *Env) PlanEdit(ed Edit) (*Plan, error) {
	self, ok := itip.ParseAddress(e.Address)
	if !ok {
		return nil, ErrPlan
	}
	oldCal, err := decodeCal(ed.Old)
	if err != nil {
		return nil, ErrPlan
	}
	newCal, err := decodeCal(ed.New)
	if err != nil {
		return nil, ErrPlan
	}
	now := e.now()
	msgs, err := itip.Outgoing(self, oldCal, newCal, now)
	if err != nil {
		return nil, ErrPlan
	}
	st := ed.State.Clone()
	plan := &Plan{}
	for _, m := range msgs {
		rid := messageRID(m.Calendar)
		in := st.Instance(rid)
		stamp := skeleton.NextDTStamp(now, in.Sent)
		for _, ev := range events(m.Calendar) {
			ev.Props.SetDateTime(ical.PropDateTimeStamp, stamp)
		}
		pair := skeleton.Pair{Sequence: sequenceOf(m.Calendar), DTStamp: stamp}
		raw, err := encodeCal(m.Calendar)
		if err != nil {
			return nil, err
		}
		sk, base, err := skeleton.SplitV2(raw, skeleton.Signed(e.Account))
		if err != nil {
			return nil, ErrPlan
		}
		content, err := skeleton.EncodeBase(base, calendar.MaxObjectSize)
		if err != nil {
			return nil, ErrPlan
		}
		uid := uidOf(m.Calendar)
		for _, to := range m.Recipients {
			addr := skeleton.NormalizeAddress(string(to))
			if slices.Contains(ed.Flagged, addr) && !slices.Contains(ed.Approved, addr) {
				continue // never sent to an address the user hasn't approved (EE4(6))
			}
			if ed.Only != nil && !slices.ContainsFunc(ed.Only, func(o string) bool { return normalize(o) == addr }) {
				continue
			}
			r := e.Classify(addr)
			var out *Message
			switch {
			case r.Class == Refused:
				plan.Refused = append(plan.Refused, addr)
				continue
			case m.Method == itip.MethodReply:
				out, err = e.reply(r, m.Calendar, sk, uid, rid, pair, raw)
			case r.Class == External:
				out, err = e.external(r, m.Method, uid, rid, pair, raw, false)
			default:
				out, err = e.envelope(r, m.Method, uid, rid, pair, sk, content, "")
			}
			if err != nil {
				return nil, err
			}
			if out == nil {
				plan.Refused = append(plan.Refused, addr)
				continue
			}
			plan.Messages = append(plan.Messages, *out)
			// Any later message to a recipient supersedes its earlier skeleton-only one.
			in.Awaiting = slices.DeleteFunc(in.Awaiting, func(a skeleton.Awaiting) bool {
				return a.Recipient == addr || (r.Account != "" && a.Recipient == r.Account)
			})
			if out.Kind == KindSkeletonOnly {
				plan.NotSetUp = append(plan.NotSetUp, addr)
				who := r.Account
				if who == "" {
					who = addr // no account yet
				}
				in.Awaiting = append(in.Awaiting, skeleton.Awaiting{Recipient: who, MessageID: out.MessageID,
					SkeletonHash: contentkey.SkeletonHash(sk)})
				if e.completes() {
					plan.Pending = append(plan.Pending, Pending{DeviceID: e.Device.DeviceID, Recipient: r.Account, RecipientAddress: addr,
						MessageID: out.MessageID, Method: m.Method, UID: uid, RecurrenceID: rid, Pair: pair, Skeleton: sk,
						SkeletonHash: contentkey.SkeletonHash(sk), Content: content, Object: slices.Clone(ed.New)})
				}
			}
		}
		pc := pair
		in.Sent = &pc
	}
	plan.State = st
	return plan, nil
}

// normalize is an address as for account lookup; a bare addr-spec is taken as mailto.
func normalize(a string) string {
	a = strings.TrimSpace(a)
	if !strings.Contains(a, ":") {
		a = "mailto:" + a
	}
	return skeleton.NormalizeAddress(a)
}

// envelope seals and signs one envelope; completes names the skeleton-only message a
// completion completes.
func (e *Env) envelope(r Recipient, method, uid, rid string, pair skeleton.Pair, sk, content []byte, completes string) (*Message, error) {
	id, err := NewMessageID()
	if err != nil {
		return nil, err
	}
	env := contentkey.Envelope{Org: e.Org, SenderAccount: e.Account, RecipientAccount: r.Account,
		Method: method, UID: uid, RecurrenceID: rid, Sequence: pair.Sequence,
		DTStamp: pair.DTStamp.UTC().Format(dtstampLayout), Provenance: "client",
		SkeletonHash: contentkey.SkeletonHash(sk), MessageID: id, Completes: completes}
	if b, ok := e.ownBundle(); ok {
		h := b.Hash()
		env.SenderBundleHash = h[:]
	} else if e.Device != nil {
		return nil, ErrNoSender
	}
	out := &Message{To: r, Method: method, UID: uid, RecurrenceID: rid, Pair: pair, MessageID: id, Skeleton: sk}
	var rec contentkey.Record
	switch r.Class {
	case Internal:
		if env.RecipientAccount == "" {
			return nil, ErrPlan
		}
		rec, out.Sealed, err = contentkey.SealEnvelope(env, r.InboxVersion, r.InboxKey, content)
		out.Kind = KindEnvelope
	case Unenrolled:
		if env.RecipientAccount == "" {
			env.RecipientAccount = r.Address // no account yet: the server holds it for the address
		}
		rec, err = env.Record(nil)
		out.Kind = KindSkeletonOnly
	default:
		return nil, ErrPlan
	}
	if err != nil {
		return nil, err
	}
	if rec, err = e.sign(rec); err != nil {
		return nil, err
	}
	out.Record = rec.Encode()
	return out, nil
}

const dtstampLayout = "20060102T150405Z"

// external seals plain iMIP to the cell's newest pinned KyPost sending key (EE10). With no
// valid pinned key the recipient gets nothing (nil), never mail sealed to a server-served key.
func (e *Env) external(r Recipient, method, uid, rid string, pair skeleton.Pair, imip []byte, changed bool) (*Message, error) {
	keys := e.kypost().SendingKeys(e.Cell, e.now())
	if len(keys) == 0 {
		return nil, nil
	}
	id, err := NewMessageID()
	if err != nil {
		return nil, err
	}
	self, _ := itip.ParseAddress(e.Address)
	to, _ := itip.ParseAddress(r.Address)
	mail, ct, err := contentkey.SealKyPostMail(contentkey.KyPostMail{Cell: e.Cell, Org: e.Org, SenderAccount: e.Account,
		Sender: self.Email(), Recipient: to.Email(), Class: contentkey.ClassOutside, Method: method, MessageID: id,
		Expires: uint64(e.now().Add(contentkey.KyPostMailTTL).Unix())}, keys[0], imip, changed)
	if err != nil {
		return nil, err
	}
	return &Message{Kind: KindKyPost, To: r, Method: method, UID: uid, RecurrenceID: rid, Pair: pair, MessageID: id,
		Sealed: ct, KyPost: &mail, Notice: "Details go to " + domainOf(r.Address) + " by ordinary email."}, nil
}

// reply plans an attendee's REPLY (EE8): skeleton-only PARTSTAT with a reply record signed by a
// verified device, and an optional COMMENT sealed to the organizer's inbox key, never readable by
// the organizer calendar's other holders. External organizers get iMIP through KyPost.
func (e *Env) reply(r Recipient, msg *ical.Calendar, sk []byte, uid, rid string, pair skeleton.Pair, raw []byte) (*Message, error) {
	if r.Class == External {
		return e.external(r, itip.MethodReply, uid, rid, pair, raw, false)
	}
	partstat, comment := "", ""
	for _, ev := range events(msg) {
		for _, p := range ev.Props[ical.PropAttendee] {
			if skeleton.NormalizeAddress(p.Value) == e.Address {
				partstat = p.Params.Get(ical.ParamParticipationStatus)
			}
		}
		if p := ev.Props.Get(ical.PropComment); p != nil {
			comment = p.Value
		}
	}
	if partstat == "" {
		return nil, ErrPlan
	}
	id, err := NewMessageID()
	if err != nil {
		return nil, err
	}
	stamp := pair.DTStamp.UTC().Format(dtstampLayout)
	var bh []byte
	if b, ok := e.ownBundle(); ok {
		h := b.Hash()
		bh = h[:]
	} else if e.Device != nil {
		return nil, ErrNoSender
	}
	organizer := r.Account
	if organizer == "" {
		organizer = r.Address
	}
	out := &Message{Kind: KindReply, To: r, Method: itip.MethodReply, UID: uid, RecurrenceID: rid, Pair: pair, MessageID: id, Skeleton: sk}
	var inboxVer []byte
	var commentHash []byte
	if r.Class == Internal {
		inboxVer = []byte(strconv.FormatUint(r.InboxVersion, 10))
		if comment != "" {
			aad := contentkey.CommentAAD(e.Org, e.Account, organizer, uid, rid, pair.Sequence, stamp)
			if out.Sealed, commentHash, err = contentkey.SealComment(r.InboxKey, aad, []byte(comment)); err != nil {
				return nil, err
			}
		}
	}
	rec, err := contentkey.NewRecord(contentkey.TypeReply, e.Org, []byte(e.Account), bh, []byte(organizer), inboxVer,
		[]byte(uid), []byte(rid), []byte(strconv.FormatUint(pair.Sequence, 10)), []byte(stamp), []byte(partstat), commentHash)
	if err != nil {
		return nil, err
	}
	if rec, err = e.sign(rec); err != nil {
		return nil, err
	}
	out.Record = rec.Encode()
	return out, nil
}
