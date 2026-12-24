package scheduling

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/kypost"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// SealedSender hands KyPost a payload a client sealed to its sending key (EE10): a
// *kypost.Client or *kypost.Link. A KyPostSender that isn't one can't send sealed mail.
type SealedSender interface {
	SendSealed(ctx context.Context, req kypost.SealedRequest) error
}

// errBookingRoute is a booking mail row (EE14) while KyPost's booking-mail route isn't wired
// here: the row is retried, its payload untouched, until it expires.
var errBookingRoute = errors.New("kypost booking-mail route not available")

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
		return errPermanent{"unknown_recipient"} // an envelope never becomes mail
	}
	if err != nil {
		return err
	}
	if store.OrgOf(recipient) != org || recipient.Role == "admin" || recipient.ID != recipientAccount(m, rec, to, recipient) {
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
		return errPermanent{"unknown_recipient"} // gone or disabled since
	}
	if errors.Is(err, store.ErrInvalidSkeleton) || errors.Is(err, store.ErrInvalidParts) {
		return errPermanent{"bad_record"}
	}
	if err == nil && m.Kind == store.OutboxEnvelope && len(rec.Field("completes")) == 0 {
		s.autoTentativeSealed(ctx, recipient, item)
	}
	return err
}

// recipientAccount is the account m is for, whoever holds its address to now: the one its record
// names. A message without content, to a colleague without an inbox key, names only the address;
// its row says whom it was checked for (a row from before migration 63 says nothing).
func recipientAccount(m *store.OutboxMessage, rec contentkey.Record, to itip.Address, holder *store.User) string {
	field := "recipient account"
	if rec.Type == contentkey.TypeReply {
		field = "organizer account"
	}
	if id := string(rec.Field(field)); id != string(to) {
		return id
	}
	return cmp.Or(m.RecipientID, holder.ID)
}

// sendSealed hands KyPost the sealed payload with the fields the client bound: the sender's own
// account and address, the row's recipient, method, message ID, key version and expiry. KyPost
// answers 2xx (sent or duplicate: delivered), a refusal about the payload itself or 410 (the
// payload is deleted, kypost.SealedFinal), or anything else (retried until the expiry).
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
	err = ks.SendSealed(ctx, kypost.SealedRequest{User: who, Cell: m.Cell, SenderAccount: sender.ID, From: from.Email(),
		Recipient: to.Email(), Method: m.Method, MessageID: m.MessageID, KeyVersion: m.KeyVersion, Expires: m.ExpiresAt.Unix(),
		Sealed: m.Sealed})
	var refused kypost.Refused
	if errors.Is(err, kypost.ErrNotConnected) {
		return errNoTransport
	}
	if errors.As(err, &refused) {
		if !kypost.SealedFinal(refused) {
			return err // send_paused, a sync lag or an unknown code: retried until the expiry
		}
		return errPermanent{"kypost_" + refused.Code}
	}
	return err
}
