package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Busnes-app/ky-primitives/syncauth"

	"github.com/Busnes-app/kycalendar/internal/kymessages"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// retiredDirectorySignature says that r is signed in the first directory format: the bare lowercase hex
// HMAC-SHA256 of the body.
func retiredDirectorySignature(r *http.Request) bool {
	sig := r.Header.Get(syncauth.HeaderSignature)
	if sig == "" {
		sig = r.Header.Get("X-Signature-SHA256")
	}
	if len(sig) != 64 {
		return false
	}
	for _, c := range sig {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// handleConfiguredDirectory is the directory receiver of a single-tenant install that was set up by hand:
// KyIdentity's syncauth-signed SCIM User bodies under KY_KYSIGNON_HMAC_SECRET. There is no installer record
// to apply them to, so sso.KySignOnClient does. The first format is refused for good, before its body
// is read. An event it applies or ignores answers 200, a fault of this server 503.
//
// No replay guard: every event is applied by its number and signing time, or can be applied twice.
func (s *Server) handleConfiguredDirectory(w http.ResponseWriter, r *http.Request) {
	if retiredDirectorySignature(r) {
		s.writeJSON(w, http.StatusGone, map[string]string{"error": "Update KyIdentity: this directory format is no longer accepted", "code": "directory_format_retired"})
		return
	}
	raw, event, ok := s.directoryMessage(w, r, func() ([]byte, string) { return []byte(s.config.SSO.KySignOnHMACSecret), "" })
	if !ok {
		return
	}
	var in directoryUser
	if json.Unmarshal(raw, &in) != nil || in.ID == "" || len(in.ID) > 256 {
		s.writeError(w, http.StatusBadRequest, "Invalid directory resource")
		return
	}
	active := in.Active != nil && *in.Active
	switch event.Type {
	case "user.created", "user.updated":
		if in.Active == nil || active && (in.UserName == "" || in.revision() == 0) {
			s.writeError(w, http.StatusBadRequest, "Invalid directory resource")
			return
		}
	case "user.deactivated", "user.deleted", "user.erased", "user.mfa_reset":
	default:
		s.writeError(w, http.StatusBadRequest, "Unsupported directory event")
		return
	}

	err := s.kysignon.ApplyDirectory(r.Context(), sso.DirectoryEvent{
		Type: event.Type, Subject: in.ID, Active: active, Paused: !active && in.Reason == store.ReasonOrgNotActive,
		Username: in.UserName, Email: in.primaryEmail(), DisplayName: in.DisplayName,
		Order: store.DirectoryOrder{Revision: in.revision(), Signed: event.At}, At: eventTime(in.EventAt),
	})
	var refused kymessages.Refused
	switch {
	case err == nil:
		s.writeJSON(w, http.StatusOK, map[string]bool{"synced": true})
	case errors.Is(err, kymessages.ErrRetry), errors.Is(err, kymessages.ErrNotConnected), errors.As(err, &refused):
		s.directoryUnavailable(w, "meeting clean-up failed")
	case errors.Is(err, store.ErrAlreadyExists):
		s.directoryUnavailable(w, "name held by another account here")
	case errors.Is(err, store.ErrOutOfOrder): // a current one is sent again, signed anew
		s.directoryUnavailable(w, "directory update out of order")
	default:
		s.directoryUnavailable(w, "store failed")
	}
}
