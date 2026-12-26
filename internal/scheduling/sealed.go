package scheduling

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/kypost"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// SealedSender hands KyPost a payload a client sealed to its sending key (EE10): a
// *kypost.Client or *kypost.Link. A KyPostSender that isn't one can't send sealed mail.
type SealedSender interface {
	SendSealed(ctx context.Context, req kypost.SealedRequest) (outcome string, err error)
	AskStates(ctx context.Context, id string, req kypost.StatesRequest) (kypost.States, error)
}

// errBookingRoute is a booking mail row (EE14) while KyPost's booking-mail route isn't wired
// here: the row is retried, its payload untouched, until it expires.
var errBookingRoute = errors.New("kypost booking-mail route not available")

// errRecipientPaused: the recipient is paused (store.AccountPaused); the row is retried.
var errRecipientPaused = errors.New("recipient_paused")

// deliverSealed delivers a client-sealed row (E2EE P5). The server reads its skeleton and record
// fields, never its content:
//   - an envelope or reply goes to the recipient account's scheduling inbox in the sender's org,
//     where free/busy reads its skeleton and the account's client files it (EE8, EE23);
//   - KyPost mail goes to KyPost's sealed route exactly as the client sealed it (EE10).
//
// Nothing here falls back to plaintext or to another recipient.
func (s *Scheduler) deliverSealed(ctx context.Context, m *store.OutboxMessage, sender *store.User) error {
	if m.Kind == store.OutboxBooking {
		return errBookingRoute
	}
	to, ok := itip.ParseAddress(m.Recipient)
	if !ok {
		return errPermanent{"bad_recipient"}
	}
	if m.Kind == store.OutboxKyPost {
		return s.sendSealed(ctx, m, sender, to)
	}
	rec, err := contentkey.DecodeRecord(m.EnvelopeRecord)
	if err != nil {
		return errPermanent{"bad_record"}
	}
	org := store.OrgOf(sender)
	recipient, err := s.Store.Users().CalendarUser(ctx, org, to.Email())
	if errors.Is(err, store.ErrNotFound) {
		return s.notReceiving(ctx, m, rec, to, org) // an envelope never becomes mail
	}
	if err != nil {
		return err
	}
	if store.OrgOf(recipient) != org || recipient.Role == "admin" || recipient.ID != recipientAccount(m, rec, to) {
		return errPermanent{"unknown_recipient"} // or the address is another account's now
	}
	item := &store.SchedulingInboxItem{
		ID: "inb_" + uuid.NewString(), UserID: recipient.ID, SenderID: sender.ID, Method: m.Method,
		UID: string(rec.Field("UID")), RecurrenceID: string(rec.Field("RECURRENCE-ID")), MessageID: m.MessageID,
		Skeleton: m.Body, EnvelopeRecord: m.EnvelopeRecord, Sealed: m.Sealed, Provenance: "client",
	}
	err = s.Store.E2EE().PutSchedulingInbox(ctx, org, item)
	if errors.Is(err, store.ErrQuotaExceeded) {
		return fmt.Errorf("inbox_full: %w", err) // retried until the payload's expiry
	}
	if errors.Is(err, store.ErrNotFound) {
		return s.notReceiving(ctx, m, rec, to, org)
	}
	if errors.Is(err, store.ErrInvalidSkeleton) || errors.Is(err, store.ErrInvalidParts) {
		return errPermanent{"bad_record"}
	}
	if err == nil && m.Kind == store.OutboxEnvelope && len(rec.Field("completes")) == 0 {
		s.autoTentativeSealed(ctx, recipient, item)
	}
	return err
}

// notReceiving is the outcome for a message whose recipient isn't active. An account that is only
// paused gets it later, within the payload's lifetime: a pause and its end reach each account of an
// organization on their own, so the sender's may be over first. Anything else is final.
func (s *Scheduler) notReceiving(ctx context.Context, m *store.OutboxMessage, rec contentkey.Record, to itip.Address, org store.OrgID) error {
	u, err := s.Store.Users().GetUserByID(ctx, recipientAccount(m, rec, to))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil && u.Status == store.AccountPaused && store.OrgOf(u) == org {
		return errRecipientPaused
	}
	return errPermanent{"unknown_recipient"}
}

// recipientAccount is the account m is for, whoever holds its address: the one its record names, or,
// if that names only the address (a message without content, to a colleague without an inbox key),
// the one its row says it was checked for. It is "", so nobody, for such a row from before migration 63.
func recipientAccount(m *store.OutboxMessage, rec contentkey.Record, to itip.Address) string {
	field := "recipient account"
	if rec.Type == contentkey.TypeReply {
		field = "organizer account"
	}
	if id := string(rec.Field(field)); id != string(to) {
		return id
	}
	return m.RecipientID
}

// sendSealed hands KyPost the sealed payload with the fields the client bound: the sender's own
// account and address, the row's recipient, method, message ID, key version and expiry. KyPost
// answers that the mail left (delivered), that it has the message (errWithMail), or a refusal: each
// deletes the payload here. Anything else is retried until the expiry.
func (s *Scheduler) sendSealed(ctx context.Context, m *store.OutboxMessage, sender *store.User, to itip.Address) error {
	ks, ok := s.KyPost.(SealedSender)
	if s.KyPost == nil || !ok {
		return errNoTransport
	}
	if m.ExpiresAt == nil || !s.now().Before(*m.ExpiresAt) {
		return errPermanent{"expired"}
	}
	who, ok := KyPostUser(sender)
	if !ok {
		return errPermanent{"no_kypost_account"}
	}
	var err error
	if who.OrgID, err = store.PeerOrg(ctx, s.Store, sender); err != nil {
		return err
	}
	from, ok, err := Address(ctx, s.Store, sender)
	if err != nil {
		return err
	}
	if !ok {
		return errPermanent{"sender_no_address"}
	}
	outcome, err := ks.SendSealed(ctx, kypost.SealedRequest{User: who, Cell: m.Cell, SenderAccount: sender.ID, From: from.Email(),
		Recipient: to.Email(), Class: m.Class, Method: m.Method, MessageID: m.MessageID, KeyVersion: m.KeyVersion, Expires: m.ExpiresAt.Unix(),
		Sealed: m.Sealed})
	var refused kypost.Refused
	switch {
	case errors.Is(err, kypost.ErrNotConnected):
		// KyIdentity links KyPost, and unlinks it while it can't say: the payload waits for its expiry.
		return kypost.Later{Code: "not_connected"}
	case errors.As(err, &refused):
		return errPermanent{"kypost_" + refused.Code}
	case err == nil && outcome != kypost.OutcomeSent:
		return errWithMail
	}
	return err
}

// errWithMail: KyPost has the message and tries by itself. The content is deleted here, and AskMail asks
// what became of it.
var errWithMail = errors.New("with_mail")

const (
	// mailStateEvery is how often KyPost is asked about a message it has.
	mailStateEvery = 5 * time.Minute
	// mailStateGiveUp is how long after a message's expiry its end is still asked for, when KyPost
	// answers nothing at all; it keeps every end for 30 days.
	mailStateGiveUp = 7 * 24 * time.Hour
	mailStateBatch  = 1000
)

// AskMail asks KyPost what became of the messages it has, and records the ends. It returns the first
// failure of the database; a sender whose question fails is asked about again later, and everybody when
// KyPost gives no answer at all.
func (s *Scheduler) AskMail(ctx context.Context) error {
	ks, ok := s.KyPost.(SealedSender)
	if s.KyPost == nil || !ok {
		return nil
	}
	due, err := s.Store.Calendars().MailOutbox(ctx, s.now(), mailStateBatch)
	if err != nil {
		return err
	}
	for len(due) > 0 && ctx.Err() == nil {
		n := 1
		for n < len(due) && n < kypost.MaxStates && due[n].SenderID == due[0].SenderID {
			n++
		}
		ends, err := s.mailStates(ctx, ks, due[:n])
		if err != nil && errors.Is(err, errStore) {
			return err
		}
		for _, m := range due[:n] {
			status, why := store.OutboxWithMail, ""
			switch end := ends[m.MessageID]; end.State {
			case "handed_over":
				status = "delivered"
			case "expired":
				status = "expired"
			case "failed":
				status, why = "failed", "kypost_"+end.Code
			case "unknown":
				status, why = "failed", "kypost_uncertain"
			default:
				if s.now().After(m.ExpiresAt.Add(mailStateGiveUp)) {
					status, why = "failed", "kypost_uncertain"
				}
			}
			if err := s.Store.Calendars().FinishOutbox(ctx, m.ID, status, s.now().Add(mailStateEvery), why); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		var later kypost.Later
		if errors.Is(err, kypost.ErrRetry) && !errors.As(err, &later) {
			return nil
		}
		due = due[n:]
	}
	return nil
}

// errStore marks a failed lookup here, not at KyPost.
var errStore = errors.New("store")

// mailStates is KyPost's answer for msgs, all of one sender, by message ID.
func (s *Scheduler) mailStates(ctx context.Context, ks SealedSender, msgs []*store.OutboxMessage) (map[string]kypost.State, error) {
	sender, err := s.Store.Users().GetUserByID(ctx, msgs[0].SenderID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.Join(errStore, err)
	}
	who, ok := KyPostUser(sender)
	if !ok {
		return nil, nil
	}
	if who.OrgID, err = store.PeerOrg(ctx, s.Store, sender); err != nil {
		return nil, errors.Join(errStore, err)
	}
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.MessageID
	}
	answer, err := ks.AskStates(ctx, "kycal-states-"+uuid.NewString(), kypost.StatesRequest{User: who, MessageIDs: ids})
	if err != nil {
		return nil, err
	}
	out := make(map[string]kypost.State, len(answer.States))
	for _, st := range answer.States {
		out[st.MessageID] = st
	}
	return out, nil
}
