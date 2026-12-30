package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

const calendarCapLabel = "kycalendar/initial-setup-cap/v1"

func (s *Server) handleClaimCalendarHandoff(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, session := s.authenticate(w, r)
	if user == nil {
		return
	}
	// A browser session claims with its cookie; a native session (C-1) with its bearer token.
	if session.Native {
		if hasSessionCookie(r) || !bearerRequest(r) {
			s.writeError(w, http.StatusForbidden, "Native session required")
			return
		}
	} else if !hasSessionCookie(r) || r.Header.Get("Authorization") != "" {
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
	aad, err := keyringhandoff.MarshalTranscript(calendarCapLabel, b.OrgID, b.UserID, b.Code, b.KeyringPK)
	if err != nil {
		return nil, err
	}
	cap, err := store.EnrollmentCapability(s.config.Security.SessionSecret, nonce, b.OrgID, b.UserID, sessionID, b.KeyringPK, b.Code)
	if err != nil {
		return nil, err
	}
	defer clear(cap)
	return contentkey.SealEnrollmentCapability(raw, aad, cap)
}

const enrollWebPattern = "POST /api/e2ee/v1/accounts/me/enroll"

func (s *Server) handleEnrollWebAccount(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !hasSessionCookie(r) || r.Header.Get("Authorization") != "" {
		s.writeError(w, http.StatusForbidden, "Browser session required")
		return
	}
	var request struct {
		Batch contentkey.WebEnrollment `json:"batch"`
		contentkey.EnrollmentCommitment
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, e2eeMaxBody))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		s.writeError(w, http.StatusBadRequest, "Invalid enrollment batch")
		return
	}
	user := sessionUser(r.Context())
	err := s.store.E2EE().EnrollWebAccount(r.Context(), store.OrgOf(user), user.ID, sessionOf(r.Context()).TokenHash, s.config.Security.SessionSecret, &request.Batch, request.EnrollmentCommitment, s.config.Calendar.MaxCalendarsPerUser)
	if errors.Is(err, store.ErrEnrollmentProof) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Calendar setup authorization required", "code": "enrollment_proof_required"})
		return
	}
	if errors.Is(err, store.ErrNoAddress) {
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "Your mailbox address isn't set up yet", "code": "no_address"})
		return
	}
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	if user.Role == "user" {
		h := sha256.Sum256(request.Batch.Bundle)
		s.notifyEnrolled(user, h[:])
	}
	s.writeJSON(w, http.StatusCreated, map[string]string{"status": "enrolled"})
}

const keyringCopyPattern = "PUT /api/e2ee/v1/accounts/me/keyring"

// handleReplaceKeyringCopy stores the account's seeds sealed under the keyring key of a new sign-in, for a
// browser that still opens the copy here with the key before it. The proof covers which copy it replaces and
// with what, and the web device's signing key is in that copy: a session alone can't replace it.
func (s *Server) handleReplaceKeyringCopy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	device := proofDevice(r.Context())
	if !hasSessionCookie(r) || r.Header.Get("Authorization") != "" || device.kind != contentkey.ClientWebKeyring {
		s.writeError(w, http.StatusForbidden, "Browser session required")
		return
	}
	const what = "store your key again"
	if !s.requireStepUp(w, r, what) {
		return
	}
	var request struct {
		Replaces []byte `json:"replaces"` // SHA-256 of the copy this one was made from
		Wrapped  []byte `json:"wrapped"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, e2eeMaxBody))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF || len(request.Replaces) != sha256.Size {
		s.writeError(w, http.StatusBadRequest, "Invalid keyring copy")
		return
	}
	user := sessionUser(r.Context())
	err := s.store.E2EE().ReplaceKeyringCopy(r.Context(), store.OrgOf(user), store.KeyringCopy{
		UserID: user.ID, SessionID: sessionOf(r.Context()).TokenHash, SignerDevice: device.id,
		SignedInSince: time.Now().Add(-stepUpWindow), Replaces: [sha256.Size]byte(request.Replaces), Wrapped: request.Wrapped,
	})
	switch {
	case errors.Is(err, store.ErrSignInAgain):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Sign in again to " + what, "code": "reauth_required"})
	case errors.Is(err, store.ErrKeyringMoved):
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "Your key was stored again meanwhile", "code": "keyring_changed"})
	case err != nil:
		s.writeE2EEStoreError(w, err)
	default:
		_ = s.store.Audit().LogAudit(r.Context(), &store.AuditRecord{UserID: user.ID, Action: "e2ee.keyring_stored_again",
			Resource: user.ID, IPAddress: s.hashIP(r), CreatedAt: time.Now().UTC()})
		w.WriteHeader(http.StatusNoContent)
	}
}
