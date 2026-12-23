package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// handleChangePassword changes a local account's password, a forced replacement or the user's
// own choice, after checking the current one. All sessions and app passwords are revoked
// atomically with the password update; the user signs in again afterward.
func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	user, _ := s.authenticate(w, r)
	if user == nil {
		return
	}
	if user.SSOProvider != "local" {
		s.writeError(w, http.StatusConflict, "Your sign-in provider looks after your password")
		return
	}
	if ok, err := s.tryPerIP(r, "password-change", 10, time.Minute); err != nil {
		s.writeUnavailable(w, err)
		return
	} else if !ok {
		s.writeError(w, http.StatusTooManyRequests, "Too many password change attempts")
		return
	}
	// The per-user window is refunded when verification is shed (as sign-in does), so a busy
	// server cannot spend a user's attempts on passwords it never checked. The per-IP window
	// stays charged.
	refund, allowed, err := s.tryAccountAttempt(r.Context(), "password-change:"+user.ID, 5, time.Minute)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	if !allowed {
		s.writeError(w, http.StatusTooManyRequests, "Too many password change attempts")
		return
	}
	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if len(req.CurrentPassword) > 1024 || len(req.NewPassword) > 1024 {
		s.writeError(w, http.StatusBadRequest, "Password is too long")
		return
	}
	if err := auth.ValidatePassword(req.NewPassword); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.CurrentPassword == req.NewPassword {
		s.writeError(w, http.StatusBadRequest, "Choose a different password")
		return
	}
	ok, err := s.verifyPassword(req.CurrentPassword, user.PasswordHash)
	if errors.Is(err, password.ErrBusy) {
		refund() // never checked, so not a strike
		s.writeAuthBusy(w)
		return
	}
	if err != nil || !ok {
		s.writeError(w, http.StatusUnauthorized, "Current password is incorrect")
		return
	}
	hash, err := password.Hash(req.NewPassword)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to secure password")
		return
	}
	if err := s.store.Users().CompletePasswordChange(r.Context(), user.ID, user.PasswordHash, hash, ""); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusConflict, "Account changed; sign in again")
			return
		}
		refund() // the current password was right and nothing changed
		s.writeUnavailable(w, err)
		return
	}
	_ = s.sessions.RevokeSession(r.Context(), w, r)
	s.writeJSON(w, http.StatusOK, map[string]bool{"password_changed": true, "login_required": true})
}
