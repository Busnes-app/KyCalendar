package api

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/store"
)

type LoginRequest struct {
	Username     string `json:"username"`
	Password     string `json:"password"`
	CaptchaToken string `json:"captcha_token,omitempty"`
}

func (s *Server) handlePoWChallenge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	challenge, err := auth.GeneratePoWChallenge(s.config.Captcha.DifficultyPoW, s.config.Security.SessionSecret)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to generate PoW challenge")
		return
	}

	s.writeJSON(w, http.StatusOK, challenge)
}

// loginDummy is the hash unknown and password-less names, and exhausted account windows,
// verify against. It is minted on first use and kept only once minted, so a mint shed under
// load is tried again next time.
var loginDummy struct {
	mu   sync.Mutex
	hash string
}

func loginDummyHash() (string, error) {
	loginDummy.mu.Lock()
	defer loginDummy.mu.Unlock()
	if loginDummy.hash != "" {
		return loginDummy.hash, nil
	}
	h, err := password.Hash(crypto.RandomHex(32))
	if err != nil {
		return "", err
	}
	loginDummy.hash = h
	return h, nil
}

// writeAuthBusy answers a password check the derivation budget shed (password.ErrBusy): the
// server saying "not now", not the user getting the password wrong.
func (s *Server) writeAuthBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	s.writeError(w, http.StatusServiceUnavailable, "Authentication temporarily unavailable")
}

// failLogin answers a sign-in that cannot succeed after one derivation against loginDummyHash,
// through the same s.verifyPassword as a real check, so it costs what a wrong password costs
// and sheds the same way: 503 when the budget is full, else 401. A shed check calls refund.
func (s *Server) failLogin(w http.ResponseWriter, pass string, refund func()) {
	stored, err := loginDummyHash()
	if err == nil {
		_, err = s.verifyPassword(pass, stored)
	}
	if errors.Is(err, password.ErrBusy) {
		refund()
		s.writeAuthBusy(w)
		return
	}
	s.writeError(w, http.StatusUnauthorized, "Invalid credentials")
}

// unknownNameKey stands in for an account ID in the window of a name without one. Names match in any
// case, as accounts do, and only a keyed hash of what was typed is stored.
func (s *Server) unknownNameKey(name string) string {
	key := s.nonceCookieKey() // without a SessionSecret: this server's own
	if secret := s.config.Security.SessionSecret; secret != "" {
		key = hex.EncodeToString(crypto.DeriveKey([]byte(secret), "kycalendar-login-name-v1"))
	}
	return "~" + crypto.ComputeHMACSHA256([]byte(strings.ToLower(name)), key)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	// A database that cannot answer, here or below, is 503 and no failed sign-in, for every name alike.
	if ok, err := s.tryPerIP(r, "login", 20, time.Minute); err != nil {
		s.writeUnavailable(w, err)
		return
	} else if !ok {
		s.writeError(w, http.StatusTooManyRequests, "Too many login attempts")
		return
	}

	var req LoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || req.Password == "" {
		s.writeError(w, http.StatusBadRequest, "Username and password are required")
		return
	}

	// Verify PoW CAPTCHA if enabled
	if s.config.Captcha.Provider == "pow" {
		var failed error
		if req.CaptchaToken == "" || !auth.VerifyPoWSolution(req.CaptchaToken, s.config.Security.SessionSecret, s.powSpender(r.Context(), &failed)) {
			if failed != nil {
				s.writeUnavailable(w, failed)
				return
			}
			s.writeError(w, http.StatusForbidden, "Security check failed. Please complete the CAPTCHA puzzle.")
			return
		}
	}

	user, err := s.store.Users().GetUserByUsername(r.Context(), req.Username)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.writeUnavailable(w, err)
		return
	}
	// Every failure is the same 401 and costs one password derivation, so neither body nor time
	// tells an unknown, password-less or disabled account from a wrong password.
	known := err == nil && user.PasswordHash != ""
	// Failures per account and client address (IPv6 by /64), so a stranger cannot keep someone
	// else locked out; a correct password for an active account is refunded. An exhausted window answers like a wrong
	// password, so the limit does not reveal which accounts exist. On PostgreSQL any other name has
	// the same window, so it costs the same statements, full or not, and fails the same way; the
	// memory of a SQLite server cannot fail and keeps to real accounts, or a flood of names fills it.
	refund, allowed := noRefund, true
	if known || s.shared != nil {
		accountKey := "login:"
		if known {
			accountKey += user.ID
		} else {
			accountKey += s.unknownNameKey(req.Username)
		}
		if refund, allowed, err = s.tryAccountAttempt(r.Context(), accountKey+"@"+s.limitIP(r), 10, 15*time.Minute); err != nil {
			s.writeUnavailable(w, err)
			return
		}
	}
	if !known || !allowed {
		s.failLogin(w, req.Password, refund)
		return
	}
	ok, err := s.verifyPassword(req.Password, user.PasswordHash)
	if errors.Is(err, password.ErrBusy) {
		// The server shed the derivation; the guess was never checked, so it is not a strike.
		refund()
		s.writeAuthBusy(w)
		return
	}
	if err != nil || !ok {
		s.writeError(w, http.StatusUnauthorized, "Invalid credentials")
		return
	}
	// Not refunded: a disabled account's window fills like any other name's, whatever the password.
	if user.Status != "active" || (!user.OrgActive && !user.OrgUnknown) {
		s.writeError(w, http.StatusUnauthorized, "Invalid credentials")
		return
	}
	refund()
	if user.OrgUnknown {
		s.writeUnavailable(w, auth.ErrOrgUnknown)
		return
	}

	// Issue active session
	_, _, err = s.sessions.IssueSession(r.Context(), w, r, user)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}

	_ = s.store.Audit().LogAudit(r.Context(), &store.AuditRecord{
		UserID:   user.ID,
		Action:   "auth.login",
		Resource: "session",
	})

	s.writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"user":          user,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if err := s.sessions.RevokeSession(r.Context(), w, r); err != nil {
		// Every presented session still works: no cookie changed, and this is no sign-out.
		log.Printf("[API] logout: store unavailable: %s", store.Cause(err))
		w.Header().Set("Retry-After", "5")
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Not signed out yet: " + s.config.Server.AppName + " is temporarily unavailable; try again", "code": "unavailable"})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"logged_out": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	user, sess, err := s.sessions.AuthenticateRequest(r)
	if errors.Is(err, auth.ErrOrgNotActive) {
		// Not signed out: the session works again with the org. The page offers a new sign-in, for an
		// export, and a browser that lost the token couldn't start it.
		s.sessions.RestoreCSRF(w, r)
		s.writeAPIError(w, errOrgNotServing)
		return
	}
	if err != nil && !auth.SignedOut(err) {
		s.writeUnavailable(w, err)
		return
	}
	if errors.Is(err, auth.ErrDeviceRevoked) {
		// The app must tell a revoked phone (Tier 1R: wipe it) from a lapsed sign-in.
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Device has been revoked", "code": "device_revoked"})
		return
	}
	if err != nil {
		restored, err := s.signInRestored(r)
		if err != nil {
			s.writeUnavailable(w, err)
			return
		}
		// The sign-in form that follows needs a CSRF token bound to this browser.
		s.sessions.IssuePreSession(w)
		if restored { // the page keeps its calendar key
			s.writeAPIError(w, errSignInRestored)
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]bool{"authenticated": false})
		return
	}
	s.sessions.RefreshCSRF(w, r, sess)

	me := map[string]any{"authenticated": true, "user": user}
	if sess.ExportOnly {
		leaving, err := s.store.OrgLeaving(r.Context(), store.OrgOf(user))
		if err != nil {
			s.writeUnavailable(w, err)
			return
		}
		me["exportOnly"] = true    // this sign-in may only read, for an export (auth.exportOnlyRoutes)
		me["orgLeaving"] = leaving // why: the org is due for deletion, or else its plan is paused
	}
	s.writeJSON(w, http.StatusOK, me)
}
