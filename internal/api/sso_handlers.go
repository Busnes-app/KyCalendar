package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky-primitives/ssoroute"
	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/kymessages"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
	"golang.org/x/oauth2"
)

var (
	errNothingToExport = errors.New("no account here to export")
	errNotProvisioned  = errors.New("user account not provisioned")
	errAccountInactive = errors.New("account is not active")
	// errUsernameTaken: a different account already holds the IdP username. Never linked by name.
	errUsernameTaken = errors.New("username already used by another account")
	errOtherIssuer   = errors.New("account belongs to another sign-in provider")
	// Multi-tenant only (tenancy spec, Identity binding): a token naming no org, an org that does
	// not serve, or a known account's token naming another org.
	errNoOrg       = errors.New("sign-in token names no org")
	errOrgMismatch = errors.New("sign-in token names another org")
)

// errOrgNotServing answers a sign-in, or a session, whose org is not active or whose person this
// app is off for (auth.ErrOrgNotActive).
var errOrgNotServing = &apiError{status: http.StatusForbidden, code: "org_not_active", msg: "Your organisation is not active on this service"}

// nonceCookieKey derives the HMAC key for ky_nonce_<state> from the shared SessionSecret so
// OIDC callbacks can land on any replica; an empty SessionSecret falls back to a per-server key.
func (s *Server) nonceCookieKey() string {
	if s.config != nil && s.config.Security.SessionSecret != "" {
		return hex.EncodeToString(crypto.DeriveKey([]byte(s.config.Security.SessionSecret), "kycalendar-oidc-nonce-v1"))
	}
	s.nonceFallbackOnce.Do(func() { s.nonceFallback = crypto.RandomHex(32) })
	return s.nonceFallback
}

func (s *Server) nonceCookieMAC(state, value string) string {
	return crypto.ComputeHMACSHA256([]byte(state+"|"+value), s.nonceCookieKey())
}

// orgAdmits reads org's state, waiting once for a poll if it does not serve: nil when it serves,
// auth.ErrOrgNotActive when it stopped, auth.ErrOrgUnknown when its state is still unknown.
func (s *Server) orgAdmits(ctx context.Context, org store.OrgID, state func(context.Context, store.OrgID) (store.OrgState, error)) error {
	st, err := state(ctx, org)
	if err == nil && st != store.OrgServing {
		s.awaitOrg(ctx, org)
		st, err = state(ctx, org)
	}
	switch {
	case err != nil:
		return err
	case st == store.OrgUnknown:
		return auth.ErrOrgUnknown
	case st != store.OrgServing:
		return auth.ErrOrgNotActive
	}
	return nil
}

// upsertSSOUser maps a verified login through the provider bound as binding onto a local user,
// which must carry that binding (new rows are stamped with it). A KyIdentity login's admin grant
// follows the token's `roles` claim on every login; any other provider's users are everyday. A
// change revokes every grant in the role write's own transaction (SetSSORole).
func (s *Server) upsertSSOUser(ctx context.Context, claims *sso.IdentityClaims, binding string) (*store.User, error) {
	user, err := s.findOrCreateSSOUser(ctx, claims, binding)
	if errors.Is(err, store.ErrSubjectExists) { // made meanwhile, by another sign-in or the directory
		user, err = s.findOrCreateSSOUser(ctx, claims, binding)
	}
	return user, err
}

func (s *Server) findOrCreateSSOUser(ctx context.Context, claims *sso.IdentityClaims, binding string) (*store.User, error) {
	ten, err := s.store.Tenancy(ctx)
	if err != nil {
		return nil, err
	}
	org := store.OrgID(claims.OrgID)
	if ten.Multi {
		if org == "" {
			s.auditSSORefusal(ctx, "", "reason=no_org") // no subject: audits carry no personal identifier
			return nil, errNoOrg
		}
		if err := s.orgAdmits(ctx, org, s.store.OrgState); err != nil {
			return nil, err
		}
	}
	// The org comes only from the verified token, and never moves an account (users.org_id is
	// immutable): a known account's token naming another org is a KyIdentity bug or a forgery.
	sameOrg := func(u *store.User) error {
		if ten.Multi && store.OrgOf(u) != org {
			s.auditSSORefusal(ctx, u.ID, "reason=org_mismatch org="+string(store.OrgOf(u))+" token_org="+string(org))
			return errOrgMismatch
		}
		return nil
	}
	// D7: in multi-tenant mode only the staff org's accounts may be administrators.
	admin := access.IsAdmin(claims.Roles) && (!ten.Multi || org == ten.Staff)
	managed, allowed, ownershipErr := s.store.InstallerIdentity(ctx, claims.Issuer, claims.Subject)
	if ownershipErr != nil {
		return nil, ownershipErr
	}
	if managed {
		if !allowed || claims.Provider != "kysignon" {
			return nil, errNotProvisioned
		}
		user, err := s.store.Users().GetUserBySSO(ctx, "kysignon", claims.Subject)
		if err != nil {
			return nil, err
		}
		if user.SSOIssuer != binding {
			return nil, errOtherIssuer
		}
		if err := sameOrg(user); err != nil {
			return nil, err
		}
		if user.Status == store.AccountPaused {
			return nil, auth.ErrOrgNotActive
		}
		if (user.Role == "admin") != admin {
			if err = s.store.Users().RevokeSSOUser(ctx, user.ID, true); err != nil {
				return nil, err
			}
			return nil, errNotProvisioned
		}
		return user, nil
	}
	role := "user"
	if claims.Provider == "kysignon" && admin {
		role = "admin"
	}
	user, err := s.store.Users().GetUserBySSO(ctx, claims.Provider, claims.Subject)
	if errors.Is(err, store.ErrNotFound) && claims.Provider == "kysignon" {
		// KyIdentity's SCIM externalId is this sub: a provisioned user is the same person.
		user, err = s.store.Users().GetUserBySSO(ctx, "scim", claims.Subject)
	}
	if errors.Is(err, store.ErrNotFound) {
		if !s.config.SSO.AutoProvision {
			return nil, errNotProvisioned
		}
		user = &store.User{
			ID:          fmt.Sprintf("usr_%s", crypto.RandomHex(12)),
			Username:    claims.PreferredUsername,
			Email:       claims.Email,
			DisplayName: claims.Name,
			Role:        role,
			Status:      "active",
			SSOProvider: claims.Provider,
			SSOSubject:  claims.Subject,
			SSOIssuer:   binding,
		}
		if ten.Multi {
			user.OrgID, user.Email = org, "" // never the sign-in address: setMailbox gives it one
		}
		create := s.store.Users().CreateUser
		if s.shared != nil { // PostgreSQL: another server may have saved a new binding since the check
			create = s.store.Users().CreateSSOUser
		}
		if err := create(ctx, user); errors.Is(err, store.ErrAlreadyExists) && !errors.Is(err, store.ErrSubjectExists) {
			return nil, errUsernameTaken
		} else if errors.Is(err, store.ErrSubjectEnded) {
			return nil, errAccountInactive
		} else if err != nil {
			return nil, err
		}
		if ten.Multi {
			return user, s.signInMailbox(ctx, user, claims)
		}
		return user, nil
	}
	if err != nil {
		return nil, err
	}
	if user.Status == store.AccountPaused {
		return nil, auth.ErrOrgNotActive
	}
	if user.Status != "active" {
		return nil, errAccountInactive
	}
	// The row belongs to the binding it was provisioned under. Re-activation (SCIM) does not move
	// it, so a later issuer's colliding sub never takes it over; an unstamped row is no issuer's.
	if user.SSOIssuer == "" || user.SSOIssuer != binding {
		return nil, errOtherIssuer
	}
	if err := sameOrg(user); err != nil {
		return nil, err
	}
	recheck := "" // SQLite: signinMu already holds every save out
	if s.shared != nil {
		recheck = binding // PostgreSQL: another server may have saved a new binding since the check
	}
	// A generic OIDC account's email follows the token at every sign-in: verified, or none. An
	// account made before verification was checked loses an unverified email here.
	if claims.Provider == "oidc" && user.Email != claims.Email {
		if err := s.store.Users().SetOIDCEmail(ctx, user.ID, claims.Email, recheck); err != nil {
			return nil, err
		}
		user.Email = claims.Email
	}
	if ten.Multi {
		if err := s.signInMailbox(ctx, user, claims); err != nil {
			return nil, err
		}
	}
	if user.Role == role {
		return user, nil
	}
	// Role only (a status read above may be stale), with the grants revoked in the same
	// transaction, row first: no old session runs under the new role. A failed promotion changes
	// nothing; a failed demotion still revokes the grants below.
	if err := s.store.Users().SetSSORole(ctx, user.ID, role, recheck); errors.Is(err, store.ErrNotFound) {
		return nil, errAccountInactive
	} else if err != nil {
		// A demotion fails closed: the role stays, but the administrator's grants do not.
		if user.Role == "admin" {
			if rerr := s.store.Users().RevokeSSOUser(ctx, user.ID, false); rerr != nil {
				log.Printf("sso: revoking %s after a failed demotion failed", user.ID)
			}
		}
		return nil, err
	}
	from := user.Role
	user.Role = role
	_ = s.store.Audit().LogAudit(ctx, &store.AuditRecord{UserID: user.ID, Action: "sso.role_changed", Resource: user.ID, Details: "from=" + from + " to=" + role})
	return user, nil
}

// setMailbox sets the calendar address of a multi-tenant account: the person's mailbox address, as KyIdentity's
// token or directory names it, and their username and display name where given. The address is what others find
// and invite them by, what their keys are signed for and what their mail goes out from, so the address they sign
// in with never stands in for it. Without one the account keeps what it has, a new one none, and its keys wait
// (store.ErrNoAddress). One that another account has is refused and recorded (store.ErrAddressTaken); the rest is
// saved. So is a username, and the account then goes by its ID (store.ErrAlreadyExists). tokenAt and revision as
// in store.UpdateHostedProfile.
func (s *Server) setMailbox(ctx context.Context, u *store.User, username, displayName, address string, tokenAt, revision int64) error {
	if validEmail(address) != nil {
		address = ""
	}
	if username == "" && displayName == "" && address == "" {
		return nil
	}
	now, err := s.store.Users().UpdateHostedProfile(ctx, u.ID, username, displayName, strings.ToLower(address), tokenAt, revision)
	for action, taken := range map[string]error{"sso.address_refused": store.ErrAddressTaken, "sso.username_refused": store.ErrAlreadyExists} {
		if errors.Is(err, taken) {
			_ = s.store.Audit().LogAudit(ctx, &store.AuditRecord{UserID: u.ID, Action: action, Resource: u.ID, Details: "reason=taken"})
		}
	}
	switch {
	case errors.Is(err, store.ErrNotFound): // not a KyIdentity row, or a deleted person's
		return nil
	case err == nil:
		u.Email = now
	}
	return err
}

// signInMailbox is setMailbox for a sign-in, which an address or username somebody else has doesn't stop: the
// directory's update brings it once that person has theirs. A token that finishes late takes back nothing the
// directory changed since. The address they sign in with is no username: a token without one falls back to it.
func (s *Server) signInMailbox(ctx context.Context, u *store.User, claims *sso.IdentityClaims) error {
	username := claims.PreferredUsername
	if username == u.Username || username == claims.Email && !strings.EqualFold(username, claims.MailboxAddress) {
		username = ""
	}
	if username == "" && strings.EqualFold(claims.MailboxAddress, u.Email) {
		return nil
	}
	err := s.setMailbox(ctx, u, username, "", claims.MailboxAddress, max(claims.IssuedAt.Unix(), 1), 0)
	if profileTaken(err) {
		return nil
	}
	return err
}

// profileTaken: setMailbox saved what it could, but another account has the address or the username.
func profileTaken(err error) bool {
	return errors.Is(err, store.ErrAddressTaken) || errors.Is(err, store.ErrAlreadyExists)
}

func (s *Server) handleKySignOnLogin(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	web := q.Has("return_to")
	returnTo := webSSOLanding(q.Get("return_to"))
	stepUp := q.Get("step_up") == "1"
	retry := q.Get("retry") == "1"
	var keyringPK string
	keyedStart := s.hosted() && r.Method == http.MethodPost
	if s.hosted() && q.Has(keyringhandoff.Param) {
		s.writeError(w, http.StatusBadRequest, "Use the sign-in form to start a keyring handoff")
		return
	}
	if keyedStart {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		var start struct {
			ReturnTo  string `json:"return_to"`
			PublicKey string `json:"keyring_pk"`
			Auto      bool   `json:"auto"`
			StepUp    bool   `json:"step_up"`
		}
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err != nil || media != "application/json" || r.URL.RawQuery != "" || dec.Decode(&start) != nil || dec.Decode(new(any)) != io.EOF ||
			keyringhandoff.ValidatePublicKey(start.PublicKey) != nil || start.ReturnTo == "" || strings.Contains(start.ReturnTo, "#") || webSSOLanding(start.ReturnTo) != start.ReturnTo {
			s.writeError(w, http.StatusBadRequest, "Invalid keyring sign-in request")
			return
		}
		web, returnTo, keyringPK, stepUp, retry = true, start.ReturnTo, start.PublicKey, start.StepUp, !start.Auto
	}
	if web {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		key, now := s.webSSOLoopKey(), time.Now()
		var marker string
		if c, err := r.Cookie(webSSOCookie); err == nil {
			marker = c.Value
			if marker == "" {
				marker = "invalid"
			}
		}
		if !retry && !ssoroute.ShouldAutoRedirect(key, marker, now, false) {
			if keyedStart {
				s.writeError(w, http.StatusConflict, "Sign in again to continue")
				return
			}
			webSSOError(w, r, returnTo, stepUp)
			return
		}
		marker, _ = ssoroute.NewLoopMarker(key, now)
		writeWebSSOLoopCookie(w, marker, int(ssoroute.LoopWindow/time.Second))
	}
	p := s.signin.Load()
	if keyedStart && (p == nil || p.CalendarKeyringIssuer() == "") {
		s.writeError(w, http.StatusServiceUnavailable, "Calendar keyring sign-in is unavailable")
		return
	}
	if p == nil {
		if web {
			webSSOError(w, r, returnTo, stepUp)
			return
		}
		s.writeError(w, http.StatusNotFound, "Single sign-on is not configured")
		return
	}
	var loginHint string
	if web {
		loginHint = q.Get("login_hint")
	}
	state := crypto.RandomHex(16)
	if web {
		state = "web-" + state
	}
	nonce := crypto.RandomHex(16)
	verifier := oauth2.GenerateVerifier()

	redirectURI := fmt.Sprintf("%s/api/sso/kysignon/callback", s.config.Server.AppURL)
	// A step-up (?step_up=1, the sign-in after signing out) asks the provider to check the
	// credentials again; the callback then needs an auth_time from after this request.
	authURL, err := p.AuthURL(r.Context(), redirectURI, state, verifier, nonce, stepUp, loginHint)
	if err != nil {
		log.Printf("sso: %s authorization URL failed: %s", p.Kind, sso.Cause(err))
		if web && !keyedStart {
			webSSOError(w, r, returnTo, stepUp)
			return
		}
		if errors.Is(err, sso.ErrCredential) {
			s.writeUnavailableFor(w, sso.ErrCredential.Error())
			return
		}
		s.writeError(w, http.StatusBadGateway, "The sign-in provider could not be reached")
		return
	}

	if keyedStart {
		authURL, err = keyringhandoff.WithKeyringPK(authURL, keyringPK)
		if err != nil || !sameOrigin(authURL, p.CalendarKeyringIssuer()) {
			s.writeError(w, http.StatusBadGateway, "Invalid keyring authorization endpoint")
			return
		}
	}

	// Store verifier in short-lived cookie
	http.SetCookie(w, &http.Cookie{
		Name:     "ky_pkce_" + state,
		Value:    verifier,
		Path:     "/",
		MaxAge:   300,
		HttpOnly: true,
		Secure:   s.config.Security.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
	// The nonce cookie carries the provider's fingerprint: a callback after a provider swap fails,
	// while a callback on another replica with the same provider succeeds. A step-up adds when it
	// started. A MAC over the state and value ends it.
	value := p.Fingerprint + "." + nonce
	if stepUp {
		value += "." + strconv.FormatInt(time.Now().Unix(), 10)
	}
	if web {
		value += "~" + base64.RawURLEncoding.EncodeToString([]byte(returnTo))
		if keyedStart {
			value += "~" + keyringPK
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "ky_nonce_" + state,
		Value:    value + "." + s.nonceCookieMAC(state, value),
		Path:     "/api/sso/kysignon/callback",
		MaxAge:   300,
		HttpOnly: true,
		Secure:   s.config.Security.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})

	if keyedStart {
		s.writeJSON(w, http.StatusOK, map[string]string{"authorizeUrl": authURL})
		return
	}
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *Server) handleKySignOnCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	code, state := q.Get("code"), q.Get("state")
	_, markerErr := r.Cookie(webSSOCookie)
	web := strings.HasPrefix(state, "web-") || markerErr == nil
	returnTo, stepUp := "/", false
	fail := func(status int, msg string) {
		if web {
			webSSOError(w, r, returnTo, stepUp)
			return
		}
		s.writeError(w, status, msg)
	}
	// unavailable answers a step this server failed: 503, or the browser flow's page with Try again.
	// why is logged: fixed text, since the cause may name the account.
	unavailable := func(why string) {
		if web {
			log.Printf("[API] unavailable: %s", why)
			webSSOError(w, r, returnTo, stepUp)
			return
		}
		s.writeUnavailableFor(w, why)
	}
	cookie, err := r.Cookie("ky_pkce_" + state)
	if err != nil || cookie.Value == "" {
		fail(http.StatusBadRequest, "Invalid or expired SSO state")
		return
	}
	verifier := cookie.Value
	nonceCookie, err := r.Cookie("ky_nonce_" + state)
	if err != nil || nonceCookie.Value == "" {
		fail(http.StatusBadRequest, "Invalid or expired SSO nonce")
		return
	}

	value, mac := nonceCookie.Value, ""
	if i := strings.LastIndexByte(value, '.'); i >= 0 {
		value, mac = value[:i], value[i+1:]
	}
	if !crypto.VerifyHMACSHA256([]byte(state+"|"+value), s.nonceCookieKey(), mac) {
		fail(http.StatusBadRequest, "Invalid or expired SSO nonce")
		return
	}
	p := s.signin.Load()
	var keyringPK string
	value, encodedReturn, web := strings.Cut(value, "~")
	if web {
		encodedReturn, keyringPK, _ = strings.Cut(encodedReturn, "~")
		decoded, err := base64.RawURLEncoding.DecodeString(encodedReturn)
		if err == nil {
			returnTo = webSSOLanding(string(decoded))
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
	}
	providerTag, rest, _ := strings.Cut(value, ".")
	nonce, started, stepUp := strings.Cut(rest, ".")
	if web && (code == "" || q.Has("error")) {
		fail(http.StatusUnauthorized, "Sign-in failed")
		return
	}
	if p == nil || p.Fingerprint == "" || providerTag != p.Fingerprint || nonce == "" {
		fail(http.StatusBadRequest, "Sign-in settings changed while you were signing in; start again")
		return
	}
	redirectURI := fmt.Sprintf("%s/api/sso/kysignon/callback", s.config.Server.AppURL)
	claims, err := p.Exchange(r.Context(), code, verifier, redirectURI, nonce)
	if errors.Is(err, sso.ErrCredential) {
		unavailable(sso.ErrCredential.Error())
		return
	}
	if err != nil {
		log.Printf("sso: %s code exchange failed: %s", p.Kind, sso.Cause(err))
		fail(http.StatusUnauthorized, "Sign-in failed")
		return
	}

	// A save may have rebound sign-in during the exchange. Holding the read lock until the session
	// is issued keeps the next save out until this login is done.
	s.signinMu.RLock()
	defer s.signinMu.RUnlock()
	if s.signin.Load() != p {
		fail(http.StatusBadRequest, "Sign-in settings changed while you were signing in; start again")
		return
	}
	// Another replica may have saved new settings: never write an account under a binding the
	// database no longer holds.
	if current, err := s.signinCurrent(r.Context(), p); err != nil {
		if web {
			webSSOError(w, r, returnTo, stepUp)
		} else {
			s.writeUnavailable(w, err)
		}
		return
	} else if !current {
		go s.refreshSignIn(context.WithoutCancel(r.Context()))
		fail(http.StatusBadRequest, "Sign-in settings changed while you were signing in; start again")
		return
	}
	upsert := s.upsertSSOUser
	if claims.ExportOnly {
		upsert = s.exportOnlyUser
	}
	user, err := upsert(withAuditIPHash(r.Context(), s.hashIP(r)), claims, p.Binding)
	switch {
	case errors.Is(err, store.ErrBindingChanged):
		go s.refreshSignIn(context.WithoutCancel(r.Context()))
		fail(http.StatusBadRequest, "Sign-in settings changed while you were signing in; start again")
		return
	case errors.Is(err, errNothingToExport):
		if web {
			webSSONoAccount(w, r)
			return
		}
		fail(http.StatusForbidden, "You have no calendars here to export")
		return
	case errors.Is(err, errNotProvisioned):
		fail(http.StatusForbidden, "User account not provisioned")
		return
	case errors.Is(err, errAccountInactive):
		fail(http.StatusForbidden, "Account is not active")
		return
	case errors.Is(err, errOtherIssuer):
		log.Print("sso: sign-in refused: the account belongs to another sign-in provider") // a subject can be a name or an address
		fail(http.StatusForbidden, "This account belongs to a previous sign-in provider")
		return
	case errors.Is(err, errNoOrg):
		fail(http.StatusForbidden, "Your sign-in did not name your organisation; ask your administrator")
		return
	case errors.Is(err, errOrgMismatch):
		fail(http.StatusForbidden, "This account belongs to another organisation; ask your administrator")
		return
	case errors.Is(err, auth.ErrOrgNotActive):
		if web {
			webSSOError(w, r, returnTo, stepUp)
		} else {
			s.writeAPIError(w, errOrgNotServing)
		}
		return
	case errors.Is(err, auth.ErrOrgUnknown):
		if web {
			webSSOError(w, r, returnTo, stepUp)
		} else {
			s.writeUnavailable(w, err)
		}
		return
	case errors.Is(err, errUsernameTaken):
		log.Print("sso: sign-in refused: username belongs to another account")
		fail(http.StatusConflict, "Another KyCalendar account already uses this username; an administrator must rename it on the People screen")
		return
	case err != nil:
		unavailable("sso: provisioning failed")
		return
	}

	// The session is dated from when the user last gave the provider their credentials, so a
	// silent sign-in on a live provider session is not a step-up. A step-up must have an
	// auth_time from after it started (a minute's leeway for the provider's clock). Without an
	// auth_time the session is dated from iat, for the logout fences, and marked unproven: no
	// step-up.
	verified := claims.IssuedAt
	if !claims.AuthTime.IsZero() {
		verified = claims.AuthTime
	}
	if stepUp {
		start, err := strconv.ParseInt(started, 10, 64)
		// The cookie's five minutes are the browser's to keep: a start older than that, from a
		// signed cookie kept back, is refused here too.
		if err != nil || time.Since(time.Unix(start, 0)) > 5*time.Minute || claims.AuthTime.IsZero() || claims.AuthTime.Before(time.Unix(start, 0).Add(-time.Minute)) {
			log.Printf("sso: step-up refused: the provider did not report a fresh sign-in (auth_time %v)", claims.AuthTime)
			fail(http.StatusUnauthorized, "Your sign-in provider did not ask for your password again, so this sign-in cannot confirm it is you")
			return
		}
	}
	binding := "" // SQLite: signinMu already holds every save out
	if s.shared != nil {
		binding = p.Binding
	}
	var handoff *store.CalendarHandoff
	if keyringPK != "" {
		if !s.hosted() || p.CalendarKeyringIssuer() != claims.Issuer || claims.Issuer == "" ||
			(claims.Handoff != nil && claims.Handoff.OrgID != claims.OrgID) {
			fail(http.StatusUnauthorized, "Invalid Calendar sign-in")
			return
		}
		expected := claims.OrgID != s.config.Tenancy.StaffOrg && user.Role == "user"
		handoff = &store.CalendarHandoff{Binding: keyringhandoff.Binding{
			HandoffExpected: expected, Issuer: claims.Issuer, OrgID: claims.OrgID, UserID: claims.Subject, ClientID: "kycalendar",
			RedirectURI: redirectURI, Code: code, Nonce: nonce, KeyringPK: keyringPK,
		}, Delivered: expected && !claims.ExportOnly && claims.Handoff != nil && claims.Handoff.Delivered && claims.Handoff.KeyVersion == 1}
	}
	_, _, err = s.sessions.IssueSSOSessionWithHandoff(r.Context(), w, r, user, binding, ssoSID(p, claims.SessionID), verified, claims.AuthTime.IsZero(), claims.ExportOnly, handoff)
	if errors.Is(err, store.ErrBindingChanged) {
		go s.refreshSignIn(context.WithoutCancel(r.Context()))
		fail(http.StatusBadRequest, "Sign-in settings changed while you were signing in; start again")
		return
	}
	if errors.Is(err, store.ErrSSOSessionEnded) {
		fail(http.StatusUnauthorized, "This sign-in was ended at the provider; start again")
		return
	}
	if err != nil {
		unavailable("sso: session creation failed")
		return
	}

	if web {
		writeWebSSOLoopCookie(w, "", -1)
	}
	if claims.ExportOnly {
		returnTo = "/" // the page shows the export, the one thing this sign-in may do
	}
	if web {
		w.Header().Set("Location", returnTo)
		w.WriteHeader(http.StatusFound)
		return
	}
	http.Redirect(w, r, "/", http.StatusFound)
}

// exportOnlyUser is the existing account a KyIdentity export_only sign-in names (tenancy spec,
// Export): multi-tenant mode only, and only while its org may export (store.OrgExportable), waiting once for
// the poll if the mirror has not caught up. It never creates an account or grants a role, and
// a token naming an org in any other state is refused, so an export_only token never gets an
// ordinary session, whatever the mirror says.
func (s *Server) exportOnlyUser(ctx context.Context, claims *sso.IdentityClaims, binding string) (*store.User, error) {
	ten, err := s.store.Tenancy(ctx)
	if err != nil {
		return nil, err
	}
	if !ten.Multi {
		return nil, errNotProvisioned
	}
	org := store.OrgID(claims.OrgID)
	if org == "" {
		s.auditSSORefusal(ctx, "", "reason=no_org export_only")
		return nil, errNoOrg
	}
	if err := s.orgAdmits(ctx, org, s.store.OrgExportable); err != nil {
		return nil, err
	}
	var u *store.User
	for _, provider := range []string{"kysignon", "scim"} { // KyIdentity's SCIM externalId is this sub
		got, err := s.store.Users().GetUserBySSO(ctx, provider, claims.Subject)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if err == nil {
			u = got
			break
		}
	}
	switch {
	case u == nil:
		return nil, errNothingToExport
	case u.SSOIssuer != binding:
		return nil, errOtherIssuer
	case store.OrgOf(u) != org:
		s.auditSSORefusal(ctx, u.ID, "reason=org_mismatch export_only org="+string(store.OrgOf(u))+" token_org="+string(org))
		return nil, errOrgMismatch
	case u.Status == store.AccountPaused:
		return nil, auth.ErrOrgNotActive
	case u.Status != "active":
		return nil, errAccountInactive
	}
	return u, nil
}

func (s *Server) handleKySignOnSyncWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	if ten, err := s.store.Tenancy(r.Context()); err != nil {
		s.directoryUnavailable(w, "store failed")
		return
	} else if ten.Multi {
		s.handleTenantDirectory(w, r)
		return
	}
	sig := r.Header.Get("X-KySignOn-Signature")
	if sig == "" {
		sig = r.Header.Get("X-Signature-SHA256")
	}

	// The running configuration says so too: without its record the event is still a managed one.
	if _, err := s.store.Settings().GetSetting(r.Context(), store.InstallerConfigKey); err == nil || (errors.Is(err, store.ErrNotFound) && s.config.InstallerSSO != nil) {
		s.handleInstallerDirectory(w, r)
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		s.directoryUnavailable(w, "store failed")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.directoryBodyFailed(w, err, "Failed to read request body")
		return
	}

	if err := s.kysignon.HandleSyncWebhook(r.Context(), body, sig); err != nil {
		var refused kymessages.Refused
		if errors.Is(err, kymessages.ErrRetry) || errors.Is(err, kymessages.ErrNotConnected) || errors.As(err, &refused) {
			s.directoryUnavailable(w, "meeting clean-up failed")
			return
		}
		// Anything but a refusal is this server's: the same delivery may apply when sent again.
		switch {
		case errors.Is(err, sso.ErrWebhookRefused):
			s.writeError(w, http.StatusUnauthorized, err.Error())
		case errors.Is(err, sso.ErrWebhookCredential):
			s.directoryUnavailable(w, "credential unavailable")
		case errors.Is(err, store.ErrAlreadyExists):
			s.directoryUnavailable(w, "name held by another account here")
		default:
			s.directoryUnavailable(w, "store failed")
		}
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]bool{"synced": true})
}

// ssoLogoutFence outlives the 5-minute login cookies, so a logout that lands while the browser
// is still finishing that login ends it too.
const ssoLogoutFence = 10 * time.Minute

// ssoSID is sessions.sso_sid for a login of p: a sid is unique only within its issuer, so one
// provider's logout never ends, or fences, another's login. "" stays "" (no sid, no fence).
func ssoSID(p *sso.Provider, sid string) string {
	if sid == "" {
		return ""
	}
	return p.Binding + " " + sid
}

// handleBackchannelLogout is the OpenID Connect Back-Channel Logout receiver: the live provider
// POSTs a signed logout_token when a login ends there, and every local session of it ends here.
// KyIdentity's ky_reason says why: org_not_active waits until this server knows the org's state, then
// ends nothing if the org or the person is off here, else it ends sessions as expired, as
// sign_in_again does. An unknown one revokes. None from KyIdentity: somebody ended the login on purpose, and its
// phone is told so (store.EndByHand); none from another provider says nothing, and revokes.
func (s *Server) handleBackchannelLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p := s.signin.Load()
	if p == nil {
		s.writeError(w, http.StatusNotFound, "Single sign-on is not configured")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	claims, err := p.VerifyLogout(r.Context(), r.PostFormValue("logout_token"))
	if errors.Is(err, sso.ErrInvalidLogoutToken) {
		s.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if err != nil {
		log.Printf("sso: %s back-channel logout: provider unusable: %s", p.Kind, sso.Cause(err))
		s.writeError(w, http.StatusBadGateway, "The sign-in provider could not be reached")
		return
	}
	org, refused, err := s.logoutOrgRefused(r.Context(), s.hashIP(r), p, claims)
	if err != nil {
		log.Print("sso: back-channel logout failed: organisation check")
		s.writeError(w, http.StatusInternalServerError, "logout failed")
		return
	} else if refused {
		s.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	keep := claims.Reason == store.ReasonOrgNotActive
	if keep {
		// An export-only sign-in never waits for a return, whatever this server knows of the org: KyIdentity
		// makes new ones for as long as it allows the export. Before the poll, which may fail, and the ledger:
		// the token names only what began before it, so a second time changes nothing.
		sid := ""
		if claims.SessionID != "" {
			sid = ssoSID(p, claims.SessionID)
		}
		if err := s.store.Sessions().EndExportSignIns(r.Context(), sid, p.Binding, claims.Subject, claims.IssuedAt.Add(time.Second), time.Now().Add(ssoLogoutFence)); err != nil {
			log.Print("sso: back-channel logout failed: ending the export sign-ins")
			s.writeError(w, http.StatusInternalServerError, "logout failed")
			return
		}
		err := s.refreshStoppedOrg(r.Context(), store.OrgID(claims.OrgID))
		if err == nil {
			keep, err = s.logoutAlreadyRefused(r.Context(), p, claims)
		}
		if err != nil {
			log.Print("sso: back-channel logout waits: the organisation's status is not known")
			w.Header().Set("Retry-After", "30")
			s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "The organisation's status is not known yet; send this again", "code": "unavailable"})
			return
		}
	}
	// The ledger is written before anything else changes, so a token is applied at most once.
	spent := sha256.Sum256([]byte(p.Binding + "\x00" + claims.JWTID))
	fresh, err := s.store.Coordination().SpendChallenge(r.Context(), "logout:"+base64.RawURLEncoding.EncodeToString(spent[:]), claims.ReplayUntil.UnixMilli())
	if err != nil {
		log.Print("sso: back-channel logout failed: replay check")
		s.writeError(w, http.StatusInternalServerError, "logout failed")
		return
	}
	if !fresh {
		_ = s.store.Audit().LogAudit(r.Context(), &store.AuditRecord{Action: "auth.sso_logout_replayed", Resource: "session", IPAddress: s.hashIP(r)})
		s.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if keep { // the org or the person's pause decides who is refused; nothing else is revoked
		_ = s.store.Audit().LogAudit(r.Context(), &store.AuditRecord{Action: "auth.sso_backchannel_logout", Resource: "session", Details: "reason=" + claims.Reason})
		w.WriteHeader(http.StatusOK)
		return
	}
	fenceUntil := time.Now().Add(ssoLogoutFence)
	how := store.EndRevoked
	switch claims.Reason {
	case "":
		if p.Kind == sso.KindKyIdentity { // another provider never says why, also when a login only timed out
			how = store.EndByHand
		}
	case "sign_in_again", store.ReasonOrgNotActive: // KyIdentity was restored, or its stop is not known here
		how = store.EndExpired
	case "access_revoked": // somebody ended the login on purpose, in words
		how = store.EndByHand
	}
	if claims.SessionID != "" {
		err = s.store.Sessions().EndSSOSession(r.Context(), ssoSID(p, claims.SessionID), org, fenceUntil, how)
	} else {
		// By this provider's binding, as at login, so another provider's accounts are untouched.
		// iat has whole-second precision: round up so a login from that second ends too.
		err = s.store.Sessions().EndSSOSubject(r.Context(), p.Binding, claims.Subject, org, claims.IssuedAt.Add(time.Second), fenceUntil, how)
	}
	if err != nil {
		log.Print("sso: back-channel logout failed: ending the sessions")
		s.writeError(w, http.StatusInternalServerError, "logout failed")
		return
	}
	_ = s.store.Audit().LogAudit(r.Context(), &store.AuditRecord{Action: "auth.sso_backchannel_logout", Resource: "session"})
	w.WriteHeader(http.StatusOK)
}

// logoutAlreadyRefused reports whether the org or the person an org_not_active logout names is refused
// here anyway, so their sign-ins can wait for the return. If both still look active, the person's own
// update is late or lost, and keeping the sign-in would keep it working.
//
// A limit the owner accepted on 23 Dec 2026: a sign-in kept because the org is stopped works again when
// the org returns, even if the person lost KyCalendar meanwhile (it was turned off for everyone, or for
// them) and that update has not arrived. Turned off for the org, the org itself stays stopped. The delay
// is that of any directory update: KyIdentity sends one within seconds, or about a minute when its worker
// finds the change, and repeats a failed one after 30 seconds, then at doubling intervals of at most 30
// minutes, until it is delivered. One it can't deliver, refused for good or its connector held, waits for
// its administrator. A mark on the person would not do: KyIdentity sends no update per person when an org
// stops or returns, so nothing would lift it, and an ordinary suspension would lock everybody out.
func (s *Server) logoutAlreadyRefused(ctx context.Context, p *sso.Provider, claims *sso.LogoutClaims) (bool, error) {
	ten, err := s.store.Tenancy(ctx)
	if err != nil {
		return false, err
	}
	if ten.Multi {
		switch st, err := s.store.OrgState(ctx, store.OrgID(claims.OrgID)); {
		case err != nil:
			return false, err
		case st == store.OrgUnknown:
			return false, errors.New("organisation status unknown")
		case st != store.OrgServing:
			return true, nil
		}
	}
	var u *store.User
	if claims.SessionID != "" {
		id, err := s.store.Sessions().SSOSessionUser(ctx, ssoSID(p, claims.SessionID))
		if err != nil {
			return false, err
		}
		if id != "" {
			if u, err = s.store.Users().GetUserByID(ctx, id); err != nil && !errors.Is(err, store.ErrNotFound) {
				return false, err
			}
		}
	}
	if u == nil && claims.Subject != "" {
		if u, err = s.directoryAccount(ctx, p.Binding, claims.Subject); err != nil {
			return false, err
		}
	}
	return u != nil && u.Status != "active", nil
}

// logoutOrgRefused, in multi-tenant mode, refuses a logout token whose org_id is missing or is
// not the org of an account it names, by sub or by a live session's sid, before anything
// changes; the refusal is audited auth.sso_org_mismatch. A token naming no local account ends
// nothing but its fences, so it passes. The org is the one whose ended sign-ins the logout may still reach,
// "" for any in single-tenant mode.
func (s *Server) logoutOrgRefused(ctx context.Context, ipHash string, p *sso.Provider, claims *sso.LogoutClaims) (store.OrgID, bool, error) {
	ten, err := s.store.Tenancy(ctx)
	if err != nil || !ten.Multi {
		return "", false, err
	}
	refuse := func(userID, details string) (store.OrgID, bool, error) {
		_ = s.store.Audit().LogAudit(ctx, &store.AuditRecord{UserID: userID, Action: "auth.sso_org_mismatch", Resource: "session", Details: details, IPAddress: ipHash})
		return "", true, nil
	}
	if claims.OrgID == "" {
		return refuse("", "reason=no_org")
	}
	var named []*store.User
	if claims.Subject != "" {
		u, err := s.store.Users().GetUserBySSO(ctx, "kysignon", claims.Subject)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", false, err
		}
		if u != nil {
			named = append(named, u)
		}
	}
	if claims.SessionID != "" {
		id, err := s.store.Sessions().SSOSessionUser(ctx, ssoSID(p, claims.SessionID))
		if err != nil {
			return "", false, err
		}
		if id != "" {
			u, err := s.store.Users().GetUserByID(ctx, id)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return "", false, err
			}
			if u != nil {
				named = append(named, u)
			}
		}
	}
	for _, u := range named {
		if store.OrgOf(u) != store.OrgID(claims.OrgID) {
			return refuse(u.ID, "org="+string(store.OrgOf(u))+" token_org="+claims.OrgID)
		}
	}
	return store.OrgID(claims.OrgID), false, nil
}

func (s *Server) handleSAMLMetadata(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write([]byte(s.saml.GenerateMetadata()))
}

type auditIPHashKey struct{}

func withAuditIPHash(ctx context.Context, ipHash string) context.Context {
	if ipHash == "" {
		return ctx
	}
	return context.WithValue(ctx, auditIPHashKey{}, ipHash)
}

func auditIPHashFrom(ctx context.Context) string {
	v, _ := ctx.Value(auditIPHashKey{}).(string)
	return v
}

// auditSSORefusal records a refused multi-tenant sign-in. userID is the account it named, or ""
// when there is none (a platform row).
func (s *Server) auditSSORefusal(ctx context.Context, userID, details string) {
	if err := s.store.Audit().LogAudit(ctx, &store.AuditRecord{UserID: userID, Action: "auth.sso_refused", Resource: "user", Details: details, IPAddress: auditIPHashFrom(ctx)}); err != nil {
		log.Printf("sso: auditing a refused sign-in: %s", store.Cause(err))
	}
}
