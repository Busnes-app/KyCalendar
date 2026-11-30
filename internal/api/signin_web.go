package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/sso"
)

func (s *Server) handleSignInRoute(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p := s.signin.Load()
	if p == nil || !p.SupportsEmailRouting() {
		http.NotFound(w, r)
		return
	}
	if !s.allowPerIP(r, "signin-route", 20, time.Minute) {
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
	domain := emailDomain(body.Email)
	if domain == "" {
		s.writeError(w, http.StatusBadRequest, "Enter a valid email address")
		return
	}
	method := "password"
	if p.Kind == sso.KindKyIdentity {
		domains, err := p.EmailDomains(r.Context())
		if err != nil {
			s.writeError(w, http.StatusServiceUnavailable, "Couldn't check the sign-in method. Try again or use a password instead.")
			return
		}
		if slices.Contains(domains, domain) {
			method = "sso"
		}
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"method": method})
}

func emailDomain(email string) string {
	if len(email) > 255 {
		return ""
	}
	a, err := mail.ParseAddress(email)
	if err != nil || a.Address != email {
		return ""
	}
	return strings.ToLower(email[strings.LastIndexByte(email, '@')+1:])
}

const webSSOCookie = "ky_sso_web"

// A signed nonce carries this path between replicas. Limit its size before putting it in a cookie.
func signInReturnPath(raw string) string {
	if len(raw) > 1024 || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.Contains(raw, "\\") {
		return "/"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host != "" || u.Scheme != "" || strings.HasPrefix(u.Path, "//") || strings.Contains(u.Path, "\\") {
		return "/"
	}
	clean := path.Clean(u.Path)
	if clean == "/api" || strings.HasPrefix(clean, "/api/") || clean == "/login" {
		return "/"
	}
	return u.String()
}

func (s *Server) setWebSSO(w http.ResponseWriter, now time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name: webSSOCookie, Value: strconv.FormatInt(now.Unix(), 10), Path: "/",
		MaxAge: 300, HttpOnly: true, Secure: s.config.Security.CookieSecure, SameSite: http.SameSiteLaxMode,
	})
}

func recentWebSSO(r *http.Request, now time.Time) bool {
	c, err := r.Cookie(webSSOCookie)
	if err != nil {
		return false
	}
	stamp, err := strconv.ParseInt(c.Value, 10, 64)
	elapsed := now.Sub(time.Unix(stamp, 0))
	return err == nil && elapsed >= 0 && elapsed < 30*time.Second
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
