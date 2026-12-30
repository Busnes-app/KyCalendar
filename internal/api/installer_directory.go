package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/store"
	protocol "github.com/elimity-com/scim"
)

// directoryUnavailable answers a directory delivery this server cannot take now, for a reason of
// its own: 503, so KyIdentity sends the same one again. why is logged: fixed text, since the cause
// may name the person.
func (s *Server) directoryUnavailable(w http.ResponseWriter, why string) {
	log.Printf("[SSO] directory delivery not applied: %s", why)
	w.Header().Set("Retry-After", "5")
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Directory unavailable", "code": "unavailable"})
}

// directoryBodyFailed answers a delivery whose body did not arrive whole: 400 when it is too large,
// otherwise the connection failed or timed out and it may be sent again.
func (s *Server) directoryBodyFailed(w http.ResponseWriter, err error, tooLarge string) {
	var large *http.MaxBytesError
	if err == nil || errors.As(err, &large) {
		s.writeError(w, http.StatusBadRequest, tooLarge)
		return
	}
	s.directoryUnavailable(w, "body not received")
}

// eventTime is a directory event's ky_event_at, KyIdentity's time of the change in whole seconds, the same
// at every attempt. Zero when there is none, or something else: then no time spares anything.
func eventTime(v any) time.Time {
	n, ok := v.(float64)
	if !ok || n < 1 || n != math.Trunc(n) || n > 1<<40 {
		return time.Time{}
	}
	return time.Unix(int64(n), 0)
}

// directoryMessage reads and checks a single-tenant delivery, or answers it. secret names the key, or why
// there is none.
func (s *Server) directoryMessage(w http.ResponseWriter, r *http.Request, secret func() (key []byte, missing string)) (raw []byte, event syncauth.Event, ok bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, (64<<10)+1))
	if err != nil || len(raw) > 64<<10 {
		s.directoryBodyFailed(w, err, "Invalid directory body")
		return nil, event, false
	}
	key, missing := secret()
	if missing == "" && len(key) < syncauth.MinKeyBytes {
		missing = "credential unavailable"
	}
	if missing != "" {
		s.directoryUnavailable(w, missing)
		return nil, event, false
	}
	if event, err = syncauth.Verify(key, syncauth.FromRequest(r), raw, syncauth.Options{}); err != nil {
		s.writeError(w, http.StatusUnauthorized, "Invalid directory signature")
		return nil, event, false
	}
	return raw, event, true
}

func (s *Server) handleInstallerDirectory(w http.ResponseWriter, r *http.Request) {
	raw, event, ok := s.directoryMessage(w, r, func() ([]byte, string) {
		if !s.config.SSO.Enabled || s.config.SSO.KySignOnIssuer == "" || s.config.InstallerSSO == nil {
			return nil, "setup missing"
		}
		secret, err := applysetup.Secret(s.config.InstallerSSO.DirectorySecretFile)
		if err != nil {
			return nil, "credential unavailable"
		}
		return []byte(secret), ""
	})
	if !ok {
		return
	}
	var attrs protocol.ResourceAttributes
	if json.Unmarshal(raw, &attrs) != nil {
		s.writeError(w, 400, "Invalid directory resource")
		return
	}
	subject, _ := attrs["id"].(string)
	active, hasActive := attrs["active"].(bool)
	meta, _ := attrs["meta"].(map[string]any)
	version, _ := meta["version"].(string)
	revision := strings.TrimSuffix(strings.TrimPrefix(version, `W/"`), `"`)
	if version != `W/"`+revision+`"` || subject == "" || len(subject) > 256 || ((event.Type == "user.updated" || event.Type == "user.created" || event.Type == "user.mfa_reset") && !hasActive) {
		s.writeError(w, 400, "Invalid directory identity or revision")
		return
	}
	reason, _ := attrs["ky_reason"].(string)
	admin := false
	if roles, ok := attrs["roles"].([]any); ok {
		for _, item := range roles {
			role, _ := item.(map[string]any)
			if role["value"] == "kycalendar.admin" {
				admin = true
			}
		}
	}
	sum := sha256.Sum256(append([]byte(event.Type+"\x00"), raw...))
	digest := hex.EncodeToString(sum[:])
	if err := s.store.ApplyInstallerDirectory(r.Context(), s.config.SSO.KySignOnIssuer, subject, event.Type, revision, digest, active, admin, reason, eventTime(attrs["ky_event_at"])); err != nil {
		switch {
		case errors.Is(err, store.ErrDirectoryRefused):
			s.writeError(w, 422, "Directory revision or assigned identity refused") // it can never apply
		case errors.Is(err, store.ErrDirectoryState):
			s.directoryUnavailable(w, "retained state unreadable")
		default:
			s.directoryUnavailable(w, "store failed")
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}
func (s *Server) handleInstallerNetwork(w http.ResponseWriter, r *http.Request) {
	trusted := auth.TrustedPeer(r, s.config.Security.TrustedProxies)
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if trusted {
		switch r.Header.Get("X-Forwarded-Proto") {
		case "https", "http":
			scheme = r.Header.Get("X-Forwarded-Proto")
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, 200, map[string]any{"clientIp": auth.ClientIP(r, s.config.Security.TrustedProxies), "proxyHeadersTrusted": trusted, "scheme": scheme})
}
