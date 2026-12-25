package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/kypost"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// What the organizer's page asks KyPost through this server about guests outside Krotri (KyPost's
// docs/calendar-sealed-send-v2.md, sections 6 and 7). Nothing of it is kept here.

// Questions one person may ask in an hour. KyPost has its own limits; these keep a page that asks in a
// loop away from it.
const (
	mailRecipientsPerUser = 60
	mailMissedPerUser     = 12
)

// mailCaller is who user is at KyPost, or false after an answer was written: guests outside are off, the
// account has no mailbox side, or it asked more than limit times this hour.
func (s *Server) mailCaller(w http.ResponseWriter, r *http.Request, what string, limit int) (kypost.User, bool) {
	user := sessionUser(r.Context())
	if s.config.Tenancy.Invitations != config.InvitationsOutside {
		s.writeGuestError(w, errInvitationsOff)
		return kypost.User{}, false
	}
	who, ok := scheduling.KyPostUser(user)
	if !ok || user.Role != "user" {
		s.writeMailError(w, kypost.ErrNotConnected)
		return who, false
	}
	if !s.allowAccountAttempt(r.Context(), what+user.ID, limit, itipWindow) {
		s.writeMailError(w, kypost.Later{Code: "rate_limited"})
		return who, false
	}
	var err error
	if who.OrgID, err = store.PeerOrg(r.Context(), s.store, user); err != nil {
		s.writeUnavailable(w, err)
		return who, false
	}
	return who, true
}

// handleMailRecipients tells the page, for each address, whether it is outside Krotri, before anything
// is sent. It is a hint: KyPost decides again when it sends.
func (s *Server) handleMailRecipients(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Recipients []string `json:"recipients"`
	}
	if !decodeE2EEJSON(w, r, &req) {
		return
	}
	bad := len(req.Recipients) == 0 || len(req.Recipients) > kypost.MaxRecipients
	for i, a := range req.Recipients {
		to, ok := itip.ParseAddress("mailto:" + a)
		bad = bad || !ok
		req.Recipients[i] = to.Email()
	}
	if bad {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Give 1 to 25 mail addresses", "code": "bad_body"})
		return
	}
	who, ok := s.mailCaller(w, r, "mail-recipients:", mailRecipientsPerUser)
	if !ok {
		return
	}
	out, err := s.kypost.AskRecipients(r.Context(), "kycal-recipients-"+uuid.NewString(), kypost.RecipientsRequest{User: who, Recipients: req.Recipients})
	if err != nil {
		s.writeMailError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

// handleMailMissed tells how many calendar mails for this person KyPost couldn't hand over in the last
// 30 days. KyPost answers that beside the state of a message, so it is asked about one that doesn't exist.
func (s *Server) handleMailMissed(w http.ResponseWriter, r *http.Request) {
	who, ok := s.mailCaller(w, r, "mail-missed:", mailMissedPerUser)
	if !ok {
		return
	}
	id := uuid.NewString()
	out, err := s.kypost.AskStates(r.Context(), "kycal-states-"+id, kypost.StatesRequest{User: who, MessageIDs: []string{id}})
	if err != nil {
		s.writeMailError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]int{"missed": out.Missed})
}

// writeMailError passes on what KyPost's refusal means for the person.
func (s *Server) writeMailError(w http.ResponseWriter, err error) {
	var refused kypost.Refused
	var later kypost.Later
	status, code, msg := http.StatusServiceUnavailable, "unavailable", "Mail can't be reached right now. Try again later."
	switch {
	case errors.As(err, &later) && (later.Code == "rate_limited" || later.Code == "key_lookup_limit"):
		status, code, msg = http.StatusTooManyRequests, later.Code, "Too many questions. Try again later."
	case errors.As(err, &refused) && refused.Code == "external_send_blocked":
		status, code, msg = http.StatusForbidden, refused.Code, "Your organization can't send mail to people outside yet"
	case errors.As(err, &refused) && refused.Code == "sending_off":
		status, code, msg = http.StatusConflict, refused.Code, "Sending calendar mail is switched off in your mail settings"
	case errors.As(err, &refused), errors.Is(err, kypost.ErrNotConnected):
		status, code, msg = http.StatusNotFound, "mail_off", "People outside can't be invited from this account"
	}
	s.writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

// AskMail asks KyPost what became of the mail it has (scheduling.AskMail).
func (s *Server) AskMail(ctx context.Context) error {
	if s.sched == nil {
		return nil
	}
	return s.sched.AskMail(ctx)
}
