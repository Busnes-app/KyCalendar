//go:build js && wasm

package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/clientitip"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// Events with guests. Every operation takes the calendar's snapshot, the item as served (sealed and
// skeleton empty for none yet) and a guestRequest, and writes nothing itself. Its answer is one of
//
//	{steps, body, notSetUp}  the pin writes, sent first and in order, then body as the PUT of
//	                         …/objects/<name>/guests. A retry sends the same body, byte for byte
//	{refused}                nothing may go to these people, and nothing went to anybody: their security key
//	                         changed, or it isn't clear whose address it is
//	{mail}                   what people outside would get by ordinary mail (clientitip.MailPreview). Nothing went
//	                         to anybody: the same request with it as Approved sends it
//	{full}                   no room for another person in the pins
//	{problem}                a code from guestProblem, or not_holders (answerGuests)
//	{ask}                    the person decides first (fileInboxItem)
//	{drop}, {beside}         nothing to file: an old message, or one that is only shown

type guestRequest struct {
	Binding  string
	Pins     []pinSnapshot
	Contacts map[string]contactChains // of everybody the operation is about, as served
	Named    map[string]string        // the account the server's directory names for each address asked about
	// ExpectPartsVersion is passed on; Delivered and Failed are the message IDs the server says that about.
	ExpectPartsVersion *int64
	Delivered, Failed  []string
	// Outside are the addresses the servers call outside, Approved the mails the person has seen (clientitip.Env).
	Outside  []string
	Approved []clientitip.MailPreview
	// Cell is the organization's Krotri Mail cell as the server names it. It chooses among the pinned keys, and is
	// bound into every mail to and from KyPost.
	Cell string

	// saveGuests: Fields make a new event (calendar.EventFields), Edit changes the stored one
	// (clientcore.EventEdit; none if only the guests change), Cancel calls it off.
	Fields, Edit    json.RawMessage `json:",omitempty"`
	Cancel          bool
	Guests, NotTold []string
	// Date is one date of a repeating event, as calendar.Expand names it. saveGuests with Cancel calls only it
	// off; answerGuests answers for only it.
	Date string
	// remindGuests
	To []string
	// answerGuests and fileInboxItem (clientitip.AnswerEdit), and setGuestAnswer
	Answer        string
	Remove, Quiet bool
	// Undo: answerGuests takes back what a cancellation by mail marked, everywhere or on Date.
	Undo bool

	Inbox inboxItem
	// Auto: no person asked for it. Unconfirmed: they did, knowing that nobody can say who sent it.
	Auto, Unconfirmed bool
}

// inboxItem is a scheduling-inbox row as the server lists it.
type inboxItem struct {
	ID       string `json:"id"`
	Method   string `json:"method"`
	Skeleton string `json:"skeleton"`
	Record   []byte `json:"envelope_record"`
	Sealed   []byte `json:"sealed"`
	// Of a mailed one (clientitip.MailIn).
	MailFrom        string    `json:"mail_from"`
	Proof           string    `json:"proof"`
	MessageID       string    `json:"message_id"`
	InboxKeyVersion uint64    `json:"inbox_key_version"`
	InboxKeyHash    string    `json:"inbox_key_hash"`
	CreatedAt       time.Time `json:"created_at"`
	// Signed is what KyPost signed it with, nil when it signed nothing.
	Signed *struct {
		KeyVersion uint64 `json:"key_version"`
		ArrivedAt  uint64 `json:"arrived_at"`
		Signature  []byte `json:"signature"`
	} `json:"signed"`
}

// guestWork is one operation's opened inputs.
type guestWork struct {
	*pinWriter
	col    *clientcore.Collection
	item   personalItem
	opened *clientcore.OpenedItem // nil for no copy yet
	copy   clientitip.Copy
	req    guestRequest
	size   int
	dir    contentkey.Directory // everybody served, changed identities too
	named  map[string]string    // guestRequest.Named, by clientitip.MemberAddress
	env    *clientitip.Env
}

func openGuests(in [][]byte) (*guestWork, error) {
	a := &activeAccount
	w := &guestWork{size: len(in[0]) + len(in[2])}
	if json.Unmarshal(in[2], &w.req) != nil {
		return nil, errInput
	}
	if b, err := hex.DecodeString(w.req.Binding); err != nil || len(b) != 32 {
		return nil, errInput
	}
	var err error
	if w.col, w.item, err = personalInputs(in); err != nil || w.col.Owner != a.Account || w.item.Component != ical.CompEvent ||
		len(w.item.UID) > 255 || strings.ContainsAny(w.item.UID, "\r\n") {
		return nil, errInput
	}
	if len(w.item.Sealed) != 0 || w.item.Skeleton != "" {
		if w.opened, err = w.col.OpenItem(w.item); err != nil {
			return nil, err
		}
		if w.copy, err = w.opened.Copy(); err != nil {
			w.opened.Clear()
			return nil, err
		}
		w.copy.State = clientitip.Settle(w.copy.State, w.req.Delivered, w.req.Failed)
	}
	w.pinWriter = &pinWriter{a: a, binding: w.req.Binding}
	if err := w.openPins(); err != nil {
		w.close()
		return nil, err
	}
	return w, nil
}

func (w *guestWork) openPins() (err error) {
	if w.dev, err = w.a.device(); err != nil {
		return err
	}
	w.dir, w.chains = w.a.Contacts(w.req.Contacts)
	w.named = map[string]string{}
	for email, id := range w.req.Named {
		addr := clientitip.MemberAddress(email)
		if other, ok := w.named[addr]; ok && other != id {
			id = "" // two answers about one address name nobody
		}
		w.named[addr] = id
	}
	if err := w.open(w.req.Pins); err != nil {
		return err
	}
	return w.look()
}

// look makes the scheduling rules' view from the pins as they are now.
func (w *guestWork) look() error {
	env, err := w.a.GuestEnv(w.dev, w.dir, w.state, time.Now)
	if err != nil {
		return err
	}
	env.Meet, env.Outside, env.Approved = w.meet, w.req.Outside, w.req.Approved
	env.Cell, env.KyPost = w.req.Cell, releasePins()
	if w.env == nil {
		w.env = env
	} else {
		*w.env = *env // a plan that is being made goes on with it
	}
	return nil
}

func (w *guestWork) close() {
	if w.opened != nil {
		w.opened.Clear()
	}
	clear(w.copy.Base)
}

// names reports whether bundle is of somebody with the address addr.
func names(bundle contentkey.Record, addr itip.Address) bool {
	return clientitip.MemberAddress(string(bundle.Field("email"))) == string(addr)
}

// accountAt is the served account at addr, "" for none: the directory names it for addr, and so does its bundle.
func (w *guestWork) accountAt(addr itip.Address) string {
	id := w.named[string(addr)]
	if ac := w.dir[id]; ac != nil && id != w.a.Account {
		if head, ok := ac.Bundles.Head(); ok && names(head, addr) {
			return id
		}
	}
	return ""
}

var errFull = errors.New("no room for another contact")

// blocked reports whether nothing may go to addr, looking at everybody served: somebody with this address has
// another identity than the one remembered or accepted, or it isn't clear whose address it is. A bundle's
// address is only its owner's word, so one that the directory doesn't name for addr stops it, also when whom
// it names has no identity yet. A chain that can't be verified is asked for its address too: that can only
// stop a message.
func (w *guestWork) blocked(addr itip.Address) bool {
	for id, served := range w.req.Contacts {
		ac := w.dir[id]
		if id == w.a.Account {
			continue
		}
		if ac == nil {
			if slices.ContainsFunc(served.Bundles, func(b []byte) bool {
				r, err := contentkey.DecodeRecord(b)
				return err == nil && r.Type == contentkey.TypeBundle && names(r, addr)
			}) {
				return true
			}
			continue
		}
		if head, _ := ac.Bundles.Head(); names(head, addr) {
			if w.named[string(addr)] != id || clientcore.Trust(w.state, id, ac) == clientcore.TrustChanged {
				return true
			}
		}
	}
	return false
}

// meet remembers the identities of the people at addrs that this account sees for the first time, all of them
// or, when nothing may go to one, none (clientitip.Env.Meet).
func (w *guestWork) meet(addrs []string) (refused []string, err error) {
	var heads []contentkey.Record
	for _, s := range addrs {
		addr, _ := itip.ParseAddress(s)
		if w.blocked(addr) {
			refused = append(refused, s)
			continue
		}
		id := w.accountAt(addr)
		if r := w.env.Classify(s); id == "" && r.Class == clientitip.Internal && r.Account != w.a.Account {
			refused = append(refused, s) // sealed to an identity that nothing here would remember
			continue
		}
		if id == "" || clientcore.Trust(w.state, id, w.dir[id]) != clientcore.TrustNew {
			continue
		}
		head, _ := w.dir[id].Bundles.Head()
		if !slices.ContainsFunc(heads, func(h contentkey.Record) bool { return h.Hash() == head.Hash() }) {
			heads = append(heads, head)
		}
	}
	if len(refused) > 0 || len(heads) == 0 {
		return refused, nil
	}
	if len(w.state.ContactBundles())+len(heads) > maxContacts {
		return nil, errFull
	}
	if err := w.firstUse(heads...); err != nil {
		return nil, err
	}
	return nil, w.look()
}

func (w *guestWork) person(id string) (map[string]any, error) {
	head, _ := w.dir[id].Bundles.Head()
	m, err := shownMember(w.a.Org, id, string(head.Field("email")), head)
	if err != nil {
		return nil, err
	}
	if known := clientcore.PinnedAddress(w.state, id); known != "" && clientitip.MemberAddress(known) != clientitip.MemberAddress(string(head.Field("email"))) {
		m["knownEmail"] = known // the address they were accepted under
	}
	if clientcore.AddressTaken(w.state, id, string(head.Field("email"))) {
		m["taken"] = true // comparing a number can't settle whose address it is (confirmContact)
	}
	m["trust"] = clientcore.Trust(w.state, id, w.dir[id])
	return m, nil
}

// guestPeople says who the people served in Contacts are, for a page that shows whose identity was compared:
// {people}, each as person gives them. Somebody whose keys can't be verified isn't in it.
func guestPeople(in [][]byte) (any, error) {
	w, err := openGuests(in)
	if err != nil {
		return nil, err
	}
	defer w.close()
	people := []any{}
	for _, id := range slices.Sorted(maps.Keys(w.dir)) {
		if id == w.a.Account {
			continue
		}
		who, err := w.person(id)
		if err != nil {
			return nil, err
		}
		people = append(people, who)
	}
	return map[string]any{"people": people}, nil
}

func (w *guestWork) refused(addrs []string) (any, error) {
	out := []any{}
	for _, s := range addrs {
		addr, _ := itip.ParseAddress(s)
		who := map[string]any{"email": addr.Email()}
		if id := w.accountAt(addr); id != "" {
			var err error
			if who, err = w.person(id); err != nil {
				return nil, err
			}
		}
		out = append(out, who)
	}
	return map[string]any{"refused": out}, nil
}

func guestProblem(err error) (any, error) {
	for code, is := range map[string]error{"too_many_guests": clientitip.ErrTooManyGuests, "text_too_long": clientitip.ErrTextTooLong,
		"event_repeats": clientitip.ErrRepeats, "event_ended": clientitip.ErrEnded, "no_guests": clientitip.ErrNoGuests, "not_invited": clientitip.ErrNotInvited,
		"not_yours": clientitip.ErrNotYours, "not_attendee": skeleton.ErrNotAttendee, "uid_taken": skeleton.ErrUIDTaken,
		"no_date":      clientitip.ErrNoDate,
		"not_mailable": clientitip.ErrNotMailable, "mail_off": clientitip.ErrNoMail, "no_record": clientitip.ErrNoRecord} {
		if errors.Is(err, is) {
			return map[string]any{"problem": code}, nil
		}
	}
	if errors.Is(err, errFull) {
		return map[string]any{"full": true}, nil
	}
	return nil, err
}

type wireMessage struct {
	Recipient      string    `json:"recipient"`
	Method         string    `json:"method"`
	UID            string    `json:"uid"`
	RecurrenceID   string    `json:"recurrence_id,omitempty"`
	MessageID      string    `json:"message_id"`
	Skeleton       string    `json:"skeleton,omitempty"`
	EnvelopeRecord []byte    `json:"envelope_record,omitempty"`
	Sealed         []byte    `json:"sealed,omitempty"`
	KyPost         *wireMail `json:"kypost,omitempty"`
}

// wireMail is what KyPost needs to open a message to somebody outside; it is bound into it.
type wireMail struct {
	Cell       string `json:"cell"`
	KeyVersion uint64 `json:"key_version"`
	Class      string `json:"class"`
	Expires    uint64 `json:"expires"`
}

type wireUntold struct {
	Recipient string `json:"recipient"`
	MessageID string `json:"message_id"`
}

// guestBody is the body of PUT …/objects/<name>/guests (internal/api e2eePutGuestsRequest).
type guestBody struct {
	Skeleton           string        `json:"skeleton"`
	Sealed             []byte        `json:"sealed"`
	ExpectPartsVersion *int64        `json:"expect_parts_version,omitempty"`
	FoldInboxID        string        `json:"fold_inbox_id,omitempty"`
	Messages           []wireMessage `json:"messages,omitempty"`
	NotTold            []wireUntold  `json:"not_told,omitempty"`
	GuestsUnchanged    bool          `json:"guests_unchanged,omitempty"`
}

// finish seals plan's event as src's and puts everything into one request. The pins hold from now on.
func (w *guestWork) finish(plan *clientitip.GuestPlan, src skeleton.Source, err error) (any, error) {
	if err != nil {
		return guestProblem(err)
	}
	if len(plan.Refused) > 0 {
		return w.refused(plan.Refused)
	}
	if len(plan.Mail) > 0 {
		mails := []any{}
		for _, m := range plan.Mail {
			mails = append(mails, map[string]any{"address": m.Address, "subject": m.Subject, "text": m.Text, "was_inside": m.WasInside, "event": m.Event})
		}
		return map[string]any{"mail": mails}, nil
	}
	defer clear(plan.Object)
	body, err := sealGuests(w.col, w.item.UID, w.opened, plan, src)
	if err != nil {
		return nil, err
	}
	body.ExpectPartsVersion, body.FoldInboxID = w.req.ExpectPartsVersion, w.req.Inbox.ID
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	if len(w.signed) > 0 && !withinBudget(w.size, w.steps) {
		return guestProblem(errFull)
	}
	notSetUp := []any{}
	for _, addr := range plan.NotSetUp {
		notSetUp = append(notSetUp, strings.TrimPrefix(addr, "mailto:"))
	}
	w.keep() // last: it wipes the calendar's key
	return map[string]any{"steps": w.steps, "body": string(raw), "notSetUp": notSetUp}, nil
}

func onWire(m clientitip.Message) wireMessage {
	wire := wireMessage{Recipient: m.To.Address, Method: m.Method, UID: m.UID, RecurrenceID: m.RecurrenceID, MessageID: m.MessageID,
		Skeleton: string(m.Skeleton), EnvelopeRecord: m.Record, Sealed: m.Sealed}
	if k := m.KyPost; k != nil {
		wire.KyPost = &wireMail{k.Cell, k.KeyVersion, k.Class, k.Expires}
	}
	return wire
}

func sealGuests(col *clientcore.Collection, uid string, opened *clientcore.OpenedItem, plan *clientitip.GuestPlan, src skeleton.Source) (*guestBody, error) {
	seq := uint64(1)
	if opened != nil {
		if seq = opened.LastSeq + 1; seq == 0 {
			return nil, errInput
		}
	}
	state, err := skeleton.EncodeState(plan.State)
	if err != nil {
		return nil, err
	}
	guests, err := skeleton.EncodeGuests(plan.State)
	if err != nil {
		return nil, err
	}
	sk, sealed, err := sealBaseFrom(col, uid, seq, plan.Object, src, state, guests)
	if err != nil {
		return nil, err
	}
	body := &guestBody{Skeleton: string(sk), Sealed: sealed, GuestsUnchanged: plan.Unchanged}
	for _, m := range plan.Messages {
		body.Messages = append(body.Messages, onWire(m))
	}
	for _, u := range plan.NotTold {
		body.NotTold = append(body.NotTold, wireUntold{u.Address, u.MessageID})
	}
	return body, nil
}

// saveGuests saves the account's own event with its guests, and tells them.
func saveGuests(in [][]byte) (any, error) {
	w, err := openGuests(in)
	if err != nil {
		return nil, err
	}
	defer w.close()
	r := &w.req
	edit := clientitip.GuestEdit{Old: w.copy.Base, Guests: r.Guests, NotTold: r.NotTold, State: w.copy.State}
	switch {
	case r.Date != "" && (!r.Cancel || w.opened == nil):
		err = errInput
	case w.opened == nil && len(r.Fields) > 0 && !r.Cancel:
		edit.New, err = newEventObject(w.item.UID, r.Fields)
	case w.opened == nil || len(r.Fields) > 0 || !w.opened.HolderOnly():
		err = errInput
	case r.Date != "":
		edit.New, err = clientcore.DeleteOccurrence(bytes.Clone(w.copy.Base), r.Date, time.Now())
	case r.Cancel:
	case len(r.Edit) > 0:
		edit.New, err = clientcore.EditEvent(bytes.Clone(w.copy.Base), r.Edit, time.Now())
	default:
		edit.New = bytes.Clone(w.copy.Base)
	}
	if errors.Is(err, calendar.ErrNoSuchOccurrence) {
		return guestProblem(clientitip.ErrNoDate) // another browser took it away
	} else if err != nil {
		return nil, errInput
	}
	defer clear(edit.New)
	plan, err := w.env.PlanGuests(edit)
	return w.finish(plan, skeleton.Holder, err)
}

func guestsOf(object []byte) []itip.Address {
	cal, err := itip.Decode(object)
	if err != nil {
		return nil
	}
	guests, _ := itip.Guests(cal)
	return guests
}

func organizerOf(object []byte) itip.Address {
	cal, err := itip.Decode(object)
	if err != nil {
		return ""
	}
	org, _ := itip.Organizer(cal)
	return org
}

// remindGuests sends To the account's own event as it is now, once more.
func remindGuests(in [][]byte) (any, error) {
	w, err := openGuests(in)
	if err != nil {
		return nil, err
	}
	defer w.close()
	if w.opened == nil || !w.opened.HolderOnly() {
		return nil, errInput
	}
	plan, err := w.env.Remind(bytes.Clone(w.copy.Base), w.copy.State, w.req.To)
	return w.finish(plan, skeleton.Holder, err)
}

// discardGuests puts a mark in place of the account's own event that was called off.
func discardGuests(in [][]byte) (any, error) {
	w, err := openGuests(in)
	if err != nil {
		return nil, err
	}
	defer w.close()
	if w.opened == nil || !w.opened.HolderOnly() {
		return nil, errInput
	}
	plan, err := w.env.Discard(w.copy.Base, w.copy.State)
	return w.finish(plan, skeleton.Holder, err)
}

// answerGuests answers with, or removes, the account's stored copy of somebody else's event, or takes the mark of a
// cancellation by mail off it.
func answerGuests(in [][]byte) (any, error) {
	w, err := openGuests(in)
	if err != nil {
		return nil, err
	}
	defer w.close()
	if w.opened == nil || (w.req.Answer == "" && !w.req.Remove && !w.req.Undo) || w.req.Date != "" && w.req.Remove {
		return nil, errInput
	}
	// The answer is sealed with the event's text, under the newest key: text that isn't the holder's would
	// lose the note that says so. Removing leaves only a mark.
	if w.copy.Foreign && !w.req.Remove {
		return map[string]any{"problem": "not_holders"}, nil
	}
	return w.answer(w.copy.Base, w.copy.State, w.opened.Source(), false)
}

// answer plans an answer to object's organizer. With first, when something is filed that they signed and
// this account sees them for the first time, it remembers them also when nothing goes to them.
func (w *guestWork) answer(object []byte, state skeleton.State, src skeleton.Source, first bool) (any, error) {
	r := &w.req
	if first {
		if refused, err := w.meet([]string{string(organizerOf(object))}); err != nil {
			return guestProblem(err)
		} else if len(refused) > 0 {
			return w.refused(refused)
		}
	}
	plan, err := w.env.PlanAnswer(clientitip.AnswerEdit{Object: object, State: state, Answer: r.Answer, Remove: r.Remove, Quiet: r.Quiet, Date: r.Date, Undo: r.Undo})
	return w.finish(plan, src, err)
}

// inboxMessage is an inbox item, opened and nothing done with it.
type inboxMessage struct {
	invitation *clientitip.Invitation
	reply      *clientitip.FiledReply
	attendee   itip.Address
	signer     string // the account that signed it, "" for nobody this browser can name
	changed    bool   // signed with another key than the one remembered: signer isn't who they were
}

// isOld reports a message that isn't newer than what is filed already.
func (m *inboxMessage) isOld() bool {
	return m.invitation != nil && m.invitation.Outcome == clientitip.InvitationOld || m.reply != nil && m.reply.Old
}

// namedSigner is the account a message's record names as its signer, before any signature is checked.
func namedSigner(raw []byte) string {
	rec, err := contentkey.DecodeRecord(raw)
	switch {
	case err != nil:
	case rec.Type == contentkey.TypeEnvelope:
		return string(rec.Field("sender account"))
	case rec.Type == contentkey.TypeReply:
		return string(rec.Field("attendee account"))
	}
	return ""
}

func (w *guestWork) message() (*inboxMessage, error) {
	r := &w.req.Inbox
	if r.ID == "" || r.MailFrom != "" {
		return nil, errInput // openMailed and fileMailed
	}
	about, err := itip.Decode([]byte(r.Skeleton))
	if err != nil || slices.ContainsFunc(about.Events(), func(ev ical.Event) bool { uid, _ := ev.Props.Text(ical.PropUID); return uid != w.item.UID }) {
		return nil, errInput // it is about another event than the one served with it
	}
	m := &inboxMessage{}
	open := func(env *clientitip.Env) (string, error) {
		if r.Method == itip.MethodReply {
			guests := guestsOf([]byte(r.Skeleton))
			if len(guests) != 1 {
				return "", clientitip.ErrEnvelope
			}
			m.attendee = guests[0]
			var err error
			// The signing device must still be on the list now: when it signed can't be known.
			if m.reply, err = env.FileReply(clientitip.ReplyIn{Record: r.Record, Comment: r.Sealed, Skeleton: []byte(r.Skeleton),
				Attendee: string(m.attendee), ReceivedAfterEnding: true}, w.copy, true); err != nil {
				return "", err
			}
			return m.reply.Signer, nil
		}
		var err error
		if m.invitation, err = env.OpenInvitation(clientitip.Inbound{Record: r.Record, Sealed: r.Sealed, Skeleton: []byte(r.Skeleton), ReceivedAfterEnding: true}, w.copy); err != nil {
			return "", err
		}
		return m.invitation.Signer, nil
	}
	// Whoever's identity changed isn't in env, so what they signed is opened as unsigned there. First only
	// with them, whoever else has the address: they signed it or they didn't.
	if id := namedSigner(r.Record); w.dir[id] != nil && w.env.Dir[id] == nil {
		only := *w.env
		only.Dir = contentkey.Directory{w.a.Account: w.dir[w.a.Account], id: w.dir[id]}
		who, err := open(&only)
		if err != nil {
			return nil, err // also a good signature over a comment that doesn't open: it isn't nobody's message
		}
		if m.signer, m.changed = who, who != ""; m.changed && m.reply != nil {
			return m, nil // as they signed it, not as the server tells it
		}
	}
	signed := *m
	who, err := open(w.env)
	if err != nil {
		return nil, err
	}
	if !m.changed {
		m.signer = who
	} else if m.isOld() != signed.isOld() {
		// Its signature says whether it is old. If it isn't, it is shown, not lost, until the person decides.
		m.invitation = signed.invitation
		if inv := m.invitation; inv.Outcome != clientitip.InvitationOld {
			inv.Outcome, inv.Object = clientitip.InvitationBeside, nil
		}
	}
	return m, nil
}

func (w *guestWork) trust(m *inboxMessage) string {
	if m.signer == "" {
		return "unconfirmed"
	}
	return clientcore.Trust(w.state, m.signer, w.dir[m.signer])
}

// openInboxItem returns what a client shows of a message in the scheduling inbox: kind (invitation or
// answer), trust (a clientcore.Trust… or "unconfirmed"), from (who signed it, with their safety number),
// and for an invitation outcome (a clientitip.Invitation…), the event and whether only its times came.
func openInboxItem(in [][]byte) (any, error) {
	w, err := openGuests(in)
	if err != nil {
		return nil, err
	}
	defer w.close()
	if w.req.Inbox.MailFrom != "" {
		return w.openMailed()
	}
	m, err := w.message()
	if err != nil {
		return guestProblem(err)
	}
	out := map[string]any{"trust": w.trust(m)}
	if m.signer != "" {
		if out["from"], err = w.person(m.signer); err != nil {
			return nil, err
		}
	}
	if m.reply != nil {
		out["kind"], out["guest"], out["answer"], out["old"] = "answer", m.attendee.Email(), m.reply.Answer, m.isOld()
		if m.reply.Date != "" {
			out["date"] = m.reply.Date
		}
		return out, nil
	}
	inv := m.invitation
	out["kind"], out["outcome"], out["organizer"], out["timesOnly"] = "invitation", inv.Outcome, strings.TrimPrefix(inv.Organizer, "mailto:"), inv.TimesOnly
	if inv.Shown != nil {
		if out["event"], err = clientcore.EventView(w.item.UID, w.item.Zone, inv.Shown); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// fileInboxItem files a message from the scheduling inbox in this calendar: a guest's answer on the
// account's own event, or somebody's invitation or cancellation, with an answer if there is one. It does
// by itself (Auto) only what a remembered person signed or KyPost proved the sender of, and never brings back what ended.
func fileInboxItem(in [][]byte) (any, error) {
	w, err := openGuests(in)
	if err != nil {
		return nil, err
	}
	defer w.close()
	if w.req.Auto && (w.req.Answer != "" || w.req.Remove || w.req.Unconfirmed) || w.req.Date != "" || w.req.Undo {
		return nil, errInput // a person's decisions; and a message is answered for all dates
	}
	if w.req.Inbox.MailFrom != "" {
		return w.fileMailed()
	}
	m, err := w.message()
	if err != nil {
		return guestProblem(err)
	}
	trust := w.trust(m)
	switch {
	case m.isOld():
		return map[string]any{"drop": true}, nil
	case trust == clientcore.TrustChanged: // before anything else: what they signed isn't lost
		who, err := w.person(m.signer)
		return map[string]any{"refused": []any{who}}, err
	case m.invitation != nil && m.invitation.Outcome == clientitip.InvitationBeside:
		return map[string]any{"beside": true}, nil
	case trust == "unconfirmed" && !w.req.Unconfirmed, w.req.Auto && trust != clientcore.TrustKnown && trust != clientcore.TrustVerified,
		w.req.Auto && m.invitation != nil && m.invitation.Outcome == clientitip.InvitationAgain:
		return map[string]any{"ask": true}, nil
	}
	if m.reply != nil {
		if !w.opened.HolderOnly() {
			return nil, errInput // like every other change of the account's own event
		}
		if trust == clientcore.TrustNew {
			if refused, err := w.meet([]string{string(m.attendee)}); err != nil {
				return guestProblem(err)
			} else if len(refused) > 0 {
				return w.refused(refused)
			}
		}
		return w.finish(&clientitip.GuestPlan{Object: bytes.Clone(m.reply.Object), State: m.reply.State, Unchanged: true}, skeleton.Holder, nil)
	}
	inv := m.invitation
	// Not where somebody else could read it: the server chose nothing here, but neither did the person.
	if err := w.env.FoldTarget(w.col.Chain.ID, w.col.Chain, inv.Organizer, w.item.UID); err != nil {
		return nil, err
	}
	return w.answer(inv.Object, inv.State, inv.Source, trust == clientcore.TrustNew)
}

// moveMark seals the mark of an ended event (itip.Mark) again for another calendar of the account's own,
// before the one it is in is deleted: in[2] is that calendar's snapshot. The answer is {body}.
func moveMark(in [][]byte) (any, error) {
	from, item, err := personalInputs(in)
	if err != nil || from.Owner != activeAccount.Account || item.Component != ical.CompEvent {
		return nil, errInput
	}
	opened, err := from.OpenItem(item)
	if err != nil {
		return nil, err
	}
	defer opened.Clear()
	cal, err := itip.Decode(opened.Merged.ICal)
	if err != nil || !itip.Mark(cal) {
		return nil, errInput
	}
	cp, err := opened.Copy()
	if err != nil {
		return nil, err
	}
	src := opened.Source()
	to, _, err := activeAccount.ItemInputs(in[2], in[1]) // may wipe from
	if err != nil || to.Owner != activeAccount.Account {
		return nil, errInput
	}
	body, err := sealGuests(to, item.UID, nil, &clientitip.GuestPlan{Object: cp.Base, State: cp.State}, src)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(body)
	return map[string]any{"body": string(raw)}, err
}
