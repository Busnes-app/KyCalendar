package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/ssoroute"
	"github.com/Busnes-app/kycalendar/internal/crypto"
)

func (s *Server) handleSignInRoute(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p := s.signin.Load()
	if p == nil || !p.SupportsEmailRouting() {
		http.NotFound(w, r)
		return
	}
	// Routing checks no credential, so its window stays in this replica's memory under an iphash
	// token (never the shared database); an allowlisted office draws on its office budget first.
	if _, office := s.officeExempt(r, "signin-route"); !office && !s.allowNativeIP(r, "signin-route", s.config.Security.SSOStartPerMinute, time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many sign-in attempts")
		return
	}
	var body struct {
		Email string `json:"email"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF {
		s.writeError(w, http.StatusBadRequest, "Enter a valid email address")
		return
	}
	method := "password"
	if ssoroute.Decide(body.Email, p.EmailDomains(r.Context())) == ssoroute.SSO {
		method = "sso"
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"method": method})
}

const webSSOCookie = "__Host-ky_sso_web"

func webSSOLanding(raw string) string {
	if len(raw) > 1024 { // The return path has to fit in the signed nonce cookie.
		return "/"
	}
	landing, ok := ssoroute.SafeReturnPath(raw)
	if !ok {
		return "/"
	}
	u, err := url.Parse(landing)
	if err != nil {
		return "/"
	}
	clean := path.Clean(u.Path)
	if clean == "/api" || strings.HasPrefix(clean, "/api/") || clean == "/login" {
		return "/"
	}
	return landing
}

func (s *Server) webSSOLoopKey() []byte {
	return crypto.DeriveKey([]byte(s.nonceCookieKey()), "kycalendar-oidc-loop-v1")
}

func writeWebSSOLoopCookie(w http.ResponseWriter, marker string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: webSSOCookie, Value: marker, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
}

// webSSONoAccount answers an export-only sign-in of somebody who has no account here: trying again
// would only come back to the same answer.
func webSSONoAccount(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, "/login?sso_error=nothing_to_export", http.StatusFound)
}

func webSSOError(w http.ResponseWriter, r *http.Request, returnTo string, stepUp bool) {
	q := url.Values{"sso_error": {"1"}, "return_to": {returnTo}}
	if stepUp {
		q.Set("step_up", "1")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, "/login?"+q.Encode(), http.StatusFound)
}
