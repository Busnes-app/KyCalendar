//go:build js && wasm

package main

import (
	"strings"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/clientitip"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// Messages in the scheduling inbox that came by ordinary mail: no colleague signed them. KyPost may have signed how it
// knows the sender (clientitip.MailIn).

func (w *guestWork) mailIn() (clientitip.MailIn, error) {
	r := &w.req.Inbox
	about, err := itip.Decode([]byte(r.Skeleton))
	if err != nil || r.ID == "" {
		return clientitip.MailIn{}, errInput
	}
	for _, ev := range about.Events() {
		if uid, _ := ev.Props.Text("UID"); uid != w.item.UID {
			return clientitip.MailIn{}, errInput // it is about another event than the one served with it
		}
	}
	in := clientitip.MailIn{Skeleton: []byte(r.Skeleton), Sealed: r.Sealed, Arrived: r.CreatedAt, Fields: contentkey.KyPostInbound{
		Cell: w.req.Cell, Org: w.a.Org, Account: w.a.Account, From: r.MailFrom, Method: r.Method, EventID: r.MessageID,
		InboxKeyVersion: r.InboxKeyVersion, InboxKeyHash: r.InboxKeyHash, Proof: r.Proof}}
	if s := r.Signed; s != nil {
		in.Signed = &clientitip.MailSignature{KeyVersion: s.KeyVersion, ArrivedAt: s.ArrivedAt, Signature: s.Signature}
	}
	return in, nil
}

// openMailed is openInboxItem for one that came by mail: trust is "mail" and mailFrom its sender. An answer has
// outcome (a clientitip.Mail…) and current, an invitation answerable. date is the one date either is about.
func (w *guestWork) openMailed() (any, error) {
	in, err := w.mailIn()
	if err != nil {
		return nil, err
	}
	out := map[string]any{"trust": "mail", "mailFrom": in.Fields.From}
	if in.Fields.Method == itip.MethodReply {
		a, err := w.env.OpenMailAnswer(in, w.copy, false)
		if err != nil {
			return guestProblem(err)
		}
		out["kind"], out["guest"], out["answer"], out["outcome"], out["current"] = "answer", a.Address, a.Answer, a.Outcome, a.Current
		if a.Date != "" {
			out["date"] = a.Date
		}
		return out, nil
	}
	inv, err := w.env.OpenMailInvitation(in, w.copy)
	if err != nil {
		return guestProblem(err)
	}
	out["kind"], out["outcome"], out["organizer"], out["answerable"] = "invitation", inv.Outcome, strings.TrimPrefix(inv.Organizer, "mailto:"), inv.Answerable
	shown := inv.Shown
	if inv.Outcome == clientitip.InvitationCancel && w.opened == nil && inv.Object != nil {
		shown = inv.Object // a mark: this calendar never had the event, and shows no title of it
	}
	if inv.Date != "" {
		out["date"] = inv.Date
	}
	out["event"], err = clientcore.EventView(w.item.UID, w.item.Zone, shown)
	return out, err
}

// fileMailed is fileInboxItem for one that came by mail. Without the person's decision (Unconfirmed) it files only what
// clientitip lets count by itself, which KyPost signed for: an answer about the event as it is, and the mark of a
// cancellation. drop, for one that is no news, needs none either.
func (w *guestWork) fileMailed() (any, error) {
	in, err := w.mailIn()
	if err != nil {
		return nil, err
	}
	if in.Fields.Method == itip.MethodReply {
		if w.opened != nil && !w.opened.HolderOnly() {
			return nil, errInput // like every other change of the account's own event
		}
		a, err := w.env.OpenMailAnswer(in, w.copy, w.req.Unconfirmed)
		switch {
		case err != nil:
			return guestProblem(err)
		case a.Outcome == clientitip.MailOld:
			return map[string]any{"drop": true}, nil
		case a.Object != nil:
			return w.finish(&clientitip.GuestPlan{Object: a.Object, State: a.State, Unchanged: true}, skeleton.Holder, nil)
		case a.Outcome == clientitip.MailOffered:
			return map[string]any{"ask": true}, nil
		}
		return map[string]any{"beside": true}, nil
	}
	inv, err := w.env.OpenMailInvitation(in, w.copy)
	switch {
	case err != nil:
		return guestProblem(err)
	case inv.Outcome == clientitip.InvitationOld:
		return map[string]any{"drop": true}, nil
	case inv.Object == nil:
		return map[string]any{"beside": true}, nil
	}
	if !w.req.Unconfirmed && !inv.Proven {
		return map[string]any{"ask": true}, nil
	}
	if err := w.env.FoldTarget(w.col.Chain.ID, w.col.Chain, inv.Organizer, w.item.UID); err != nil {
		return nil, err
	}
	return w.answer(inv.Object, inv.State, inv.Source, false)
}

// setGuestAnswer sets the answer of the guest To names on the account's own event, as the organizer heard it.
func setGuestAnswer(in [][]byte) (any, error) {
	w, err := openGuests(in)
	if err != nil {
		return nil, err
	}
	defer w.close()
	if w.opened == nil || !w.opened.HolderOnly() || len(w.req.To) != 1 {
		return nil, errInput
	}
	plan, err := w.env.SetAnswer(w.copy.Base, w.copy.State, w.req.To[0], w.req.Answer)
	return w.finish(plan, skeleton.Holder, err)
}
