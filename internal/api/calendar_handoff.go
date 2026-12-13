package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/store"
)

const calendarCapLabel = "kycalendar/initial-setup-cap/v1"

func enrollmentCapability(secret, nonce, org, subject, session, pk, code string) ([]byte, error) {
	input, err := keyringhandoff.MarshalTranscript(calendarCapLabel, nonce, org, subject, session, pk, code)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(input)
	return mac.Sum(nil), nil
}

func (s *Server) handleClaimCalendarHandoff(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, session := s.authenticate(w, r)
	if user == nil {
		return
	}
	if !hasSessionCookie(r) || r.Header.Get("Authorization") != "" {
		s.writeError(w, http.StatusForbidden, "Browser session required")
		return
	}
	if s.config.Security.SessionSecret == "" {
		s.writeError(w, http.StatusServiceUnavailable, "Calendar keyring unavailable")
		return
	}
	b, nonce, err := s.store.Sessions().ClaimCalendarHandoff(r.Context(), store.OrgOf(user), user.ID, session.TokenHash, time.Now())
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Calendar handoff expired")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Calendar handoff unavailable")
		return
	}
	reply := struct {
		*store.CalendarHandoff
		Sealed string `json:"enrollment_cap_sealed,omitempty"`
	}{CalendarHandoff: b}
	if nonce != "" {
		sealed, err := s.sealEnrollmentCapability(b, session.TokenHash, nonce)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Calendar handoff unavailable")
			return
		}
		reply.Sealed = base64.RawURLEncoding.EncodeToString(sealed)
	}
	s.writeJSON(w, http.StatusOK, reply)
}

func (s *Server) sealEnrollmentCapability(b *store.CalendarHandoff, sessionID, nonce string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(b.KeyringPK)
	if err != nil {
		return nil, err
	}
	pk, err := xwing.ParsePublicKey(raw)
	if err != nil {
		return nil, err
	}
	aad, err := keyringhandoff.MarshalTranscript(calendarCapLabel, b.OrgID, b.UserID, b.Code, b.KeyringPK)
	if err != nil {
		return nil, err
	}
	cap, err := enrollmentCapability(s.config.Security.SessionSecret, nonce, b.OrgID, b.UserID, sessionID, b.KeyringPK, b.Code)
	if err != nil {
		return nil, err
	}
	defer clear(cap)
	return xwing.Seal(pk, append([]byte(calendarCapLabel+"\x00"), aad...), aad, cap)
}
