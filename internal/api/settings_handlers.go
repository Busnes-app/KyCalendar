package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Busnes-app/kycalendar/internal/appversion"
	"github.com/Busnes-app/kycalendar/internal/backup"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/store"
)

type ThemeUpdateRequest struct {
	Theme string `json:"theme"`
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	ten, err := s.store.Tenancy(r.Context())
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	theme, _ := s.store.Settings().GetSetting(r.Context(), "site_theme")
	if theme == "" {
		theme = "patina"
	}

	// Public tier: what the login screen needs before a session exists.
	out := map[string]any{
		"app_name":         s.config.Server.AppName,
		"app_url":          s.config.Server.AppURL,
		"theme":            theme,
		"captcha_provider": s.config.Captcha.Provider,
		"sso_enabled":      s.config.SSO.Enabled,
		"scheduling":       s.sched != nil,
		// The sign-in brand line names busnes.app LLC only where it runs the install.
		"operated_by_busnes": s.config.Server.OperatedByBusnes,
	}
	if ten.Multi {
		w.Header().Set("Cache-Control", "no-store")
		out["sso_required"] = true
	}
	user, _, err := s.sessions.AuthenticateRequest(r)
	// The login screen shows SSO only for a live provider with SSO enabled.
	if p := s.signin.Load(); p != nil && s.config.SSO.Enabled {
		out["signin_name"] = p.DisplayName
		if issuer := p.CalendarKeyringIssuer(); ten.Multi && issuer != "" {
			out["keyring_issuer"] = issuer
		}
		if !ten.Multi && err != nil {
			w.Header().Set("Cache-Control", "no-store")
			if len(p.EmailDomains(r.Context())) == 0 {
				out["signin_email_first"] = false
			}
		}
	}
	if err != nil {
		s.writeJSON(w, http.StatusOK, out)
		return
	}

	out["scim_enabled"] = s.config.SCIM.Enabled
	out["db_driver"] = s.config.Database.Driver
	out["version"] = appversion.String()
	out["meetings"] = s.meetingsFor(user)
	out["resource_approver"] = s.isResourceApprover(r.Context(), user)
	if s.hosted() {
		// Mail to and from people outside is sealed for this Krotri Mail cell. Without it the page has no such mail.
		if cell, err := s.store.OrgCell(r.Context(), store.OrgOf(user)); err == nil && cell != "" {
			out["mail_cell"] = cell
		}
	}
	if s.hosted() && s.config.Tenancy.Sharing {
		out["sharing"] = true // the page then offers to share a calendar; refuseNewShare decides about each
	}
	if s.hosted() && s.config.Tenancy.Invites() {
		out["invitations"] = true // the page then offers to add guests; checkGuests decides about each
		if s.config.Tenancy.Invitations == config.InvitationsOutside {
			out["invitations_outside"] = true
		}
	}

	// extra_settings holds secrets such as the SCIM bearer token. The KyRecovery pairing
	// token is sealed at rest and never leaves the process in either form: an admin can see
	// that a recovery URL is set, never the token that authenticates to it.
	if user.Role == "admin" {
		settings, err := s.store.Settings().GetAllSettings(r.Context())
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to load settings")
			return
		}
		// By prefix, not by literal: the lib owns the token's key name, and a future
		// spelling must not leak by default. The sign-in client secret never leaves either.
		for k := range settings {
			if strings.HasPrefix(k, "installer.") || strings.HasPrefix(k, "kyrecovery_token") || strings.HasPrefix(k, "signin_client_secret") || hiddenSettings[k] {
				delete(settings, k)
			}
		}
		out["extra_settings"] = settings
	}

	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSetTheme(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req ThemeUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Theme == "" {
		s.writeError(w, http.StatusBadRequest, "Invalid theme")
		return
	}

	if err := s.store.Settings().SetSetting(r.Context(), "site_theme", req.Theme); err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to save theme")
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]string{"theme": req.Theme})
}

// hiddenSettings never leave the server: the replicas' configuration fingerprint and the
// sealed recovery key record.
var hiddenSettings = map[string]bool{config.ReplicaConfigSetting: true, backup.RecoveryKeyRecordSetting: true}
