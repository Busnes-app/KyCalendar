package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/store"
)

const (
	SessionCookieName = "ky_session"
	CSRFCookieName    = "ky_csrf"
	HeaderCSRF        = "X-CSRF-Token"
	// PreSessionCookieName carries the random value a signed-out browser's CSRF token is bound
	// to, so sign-in is protected before a session exists.
	PreSessionCookieName = "ky_presession"
)

// CSRF token bindings. A token names what it is bound to, so a pre-session token never passes
// for a session one.
const (
	csrfSession    = "session:"
	csrfPreSession = "presession:"
)

var ErrPasswordChangeRequired = errors.New("password change required")

// ErrExportOnly is a request of an export-only session (store.Session.ExportOnly) to a route
// other than the export routes.
var ErrExportOnly = errors.New("export-only session")

// ExportOnlyTTL caps an export-only session: KyIdentity gives such a sign-in no refresh token,
// and one download needs minutes.
const ExportOnlyTTL = time.Hour

// SessionTouchInterval debounces sliding idle updates so ordinary bursts of API requests do not
// rewrite the session row on every request.
const SessionTouchInterval = 5 * time.Minute

// touchInterval bounds the idle-slide debounce to half of idleTTL when a stricter idle timeout
// is configured, so active sessions with idleTTL <= SessionTouchInterval still slide before expiry.
func touchInterval(idleTTL time.Duration) time.Duration {
	if half := idleTTL / 2; half < SessionTouchInterval {
		return half
	}
	return SessionTouchInterval
}

// exportOnlyRoutes are the mounted patterns an export-only session may reach, each only by its own
// method: who am I, sign out, taking over the key the sign-in brought, and what a browser reads to
// open and export the member's calendars. Everything else is refused, every write above all.
var exportOnlyRoutes = map[string]string{
	"/api/auth/me":                       http.MethodGet,
	"/api/auth/logout":                   http.MethodPost,
	"GET /api/auth/session":              http.MethodGet,
	"POST /api/auth/sso/keyring-binding": http.MethodPost,

	"GET /api/e2ee/v1/calendars":                       http.MethodGet,
	"GET /api/e2ee/v1/calendars/{id}/changes":          http.MethodGet,
	"GET /api/e2ee/v1/calendars/{id}/objects":          http.MethodGet,
	"GET /api/e2ee/v1/calendars/{id}/objects/{name}":   http.MethodGet,
	"GET /api/e2ee/v1/calendars/{id}/chains/{kind}":    http.MethodGet,
	"GET /api/e2ee/v1/accounts/me/slots":               http.MethodGet,
	"GET /api/e2ee/v1/accounts/me/wraps":               http.MethodGet,
	"GET /api/e2ee/v1/accounts/{userId}/chains/{kind}": http.MethodGet,
}

// exportOnlyRoute goes by the pattern the mux matched, so a route is closed until it is named above.
func exportOnlyRoute(r *http.Request) bool {
	method, ok := exportOnlyRoutes[r.Pattern]
	return ok && r.Method == method
}

// SignedOut reports whether an AuthenticateRequest error means no valid session. Any other
// error is the store failing to answer, which must never read as signed out.
func SignedOut(err error) bool {
	return errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrSessionExpired) || errors.Is(err, ErrSessionRevoked) || errors.Is(err, ErrAccountRevoked) || errors.Is(err, ErrSignedOutByHand) ||
		errors.Is(err, ErrNativeWriteRefused) || errors.Is(err, ErrDeviceRevoked) // no session for this request; authenticate answers 403
}

// ErrNativeWriteRefused: an unsafe request from a native session outside nativeWriteRoute. A
// native bearer token alone never writes (Android design §5.1): its writes go through the E2EE
// sync API, which demands the device's proof.
var ErrNativeWriteRefused = errors.New("native session write needs a device proof")

// ErrOrgUnknown: the account's org is store.OrgUnknown (KyIdentity's last answer serves but is
// too old, or a restore's first poll has not answered). The session, its device and keys stay;
// the caller answers 503 until a poll decides. Not SignedOut.
var ErrOrgUnknown = errors.New("org state unknown until KyIdentity answers")

// ErrOrgNotActive: the account's org is store.OrgStopped, or this app is off for the person
// (store.AccountPaused). The session stays and works again once that ends; the caller answers 403
// org_not_active. Not SignedOut.
var ErrOrgNotActive = errors.New("org is not active")

// nativeWriteRoute is an unsafe route a native session may reach: sign-out, the keyring-binding
// claim, and the E2EE sync API, where requireE2EE refuses any native write without a proof (a device's, or a phone writer's).
func nativeWriteRoute(r *http.Request) bool {
	p := r.URL.Path
	return p == "/api/auth/logout" || p == "/api/auth/sso/keyring-binding" || strings.HasPrefix(p, "/api/e2ee/v1/")
}

// ErrDeviceRevoked: a native session whose bound device was revoked. Every request but sign-out
// fails (Android design §5.1, C-1b): a revoked phone's token reads nothing new.
var ErrDeviceRevoked = errors.New("session device revoked")

// ErrSessionRevoked: a native bearer token whose session was deleted while still live. The app
// keeps its device and signs in again (Android design §3.3 Tier 2).
var ErrSessionRevoked = errors.New("session revoked")

// ErrAccountRevoked: a native bearer token whose account is disabled or removed, or whose organisation is
// gone for good (store.NativeAccountEnded). An app may erase its copy for this and ErrSignedOutByHand only.
var ErrAccountRevoked = errors.New("account revoked")

// ErrSignedOutByHand: a native bearer token whose login somebody ended on purpose, or whose phone was
// removed (store.NativeSignedOutByHand).
var ErrSignedOutByHand = errors.New("signed out by hand")

// IssueNativeSession mints a bearer session for the native Android exchange (C-1). It sets no
// cookie: the raw token goes to the app in the exchange response. The session has the native
// caps (store.NativeSessionTTL hard, store.NativeSessionIdleTTL idle), is dated from
// authenticatedAt, and records mfaAt when the sign-in met the fresh-MFA contract.
func (sm *SessionManager) IssueNativeSession(ctx context.Context, user *store.User, binding, sid string, tokenIssuedAt, authenticatedAt time.Time, mfaAt *time.Time, handoff *store.CalendarHandoff) (*store.Session, string, error) {
	now := sm.now().UTC()
	rawToken := crypto.RandomHex(32)
	sess := &store.Session{
		TokenHash:     crypto.SHA256Hex([]byte(rawToken)),
		Handoff:       handoff,
		TokenIssuedAt: tokenIssuedAt,
		UserID:        user.ID,
		CreatedAt:     authenticatedAt.UTC(),
		ExpiresAt:     now.Add(store.NativeSessionIdleTTL),
		HardExpiresAt: now.Add(store.NativeSessionTTL),
		SSOSID:        sid,
		Native:        true,
		MFAAt:         mfaAt,
	}
	creds := user.Credentials()
	creds.Binding = binding
	if err := sm.store.Sessions().CreateSession(ctx, sess, creds); err != nil {
		return nil, "", err
	}
	return sess, rawToken, nil
}

// nativeEnd is the answer to a native token whose session is gone or expired, from its tombstone and the
// account's state now; unknown when it has no tombstone.
func (sm *SessionManager) nativeEnd(ctx context.Context, tokenHash string, unknown error) error {
	end, err := sm.store.Sessions().NativeSessionEnded(ctx, tokenHash, sm.now().UTC())
	switch {
	case err != nil:
		return err
	case end == store.NativeAccountEnded:
		return ErrAccountRevoked
	case end == store.NativeSignedOutByHand:
		return ErrSignedOutByHand
	case end == store.NativeEndUnknown:
		return ErrOrgUnknown
	case end == store.NativeSessionRevoked:
		return ErrSessionRevoked
	case end == store.NativeSessionExpired:
		return store.ErrSessionExpired
	}
	return unknown
}

type SessionManager struct {
	store  store.Store
	config config.SecurityConfig
	// Now is the clock for session issuance, expiry checks, and idle sliding; nil uses time.Now.
	Now func() time.Time
}

func (sm *SessionManager) now() time.Time {
	if sm.Now != nil {
		return sm.Now()
	}
	return time.Now()
}

func NewSessionManager(st store.Store, cfg config.SecurityConfig) *SessionManager {
	return &SessionManager{
		store:  st,
		config: cfg,
	}
}

// IssueSession creates an active session for credentials verified just now and writes the
// HttpOnly cookie + CSRF token.
func (sm *SessionManager) IssueSession(ctx context.Context, w http.ResponseWriter, r *http.Request, user *store.User) (*store.Session, string, error) {
	return sm.IssueSSOSession(ctx, w, r, user, "", "", sm.now(), false, false)
}

// IssueSSOSession is IssueSession for an SSO login the provider names by sid, dated by the ID
// token's issuedAt, so a back-channel logout for that sid or subject ends it. unproven marks a
// date that is not when credentials were given (see store.Session), and exportOnly a session
// held to the export routes for at most ExportOnlyTTL. It fails with
// store.ErrSSOSessionEnded when the provider already ended that login.
// A non-empty binding must still be the stored sign-in binding and the account's when the
// session is written (store.ErrBindingChanged otherwise).
func (sm *SessionManager) IssueSSOSession(ctx context.Context, w http.ResponseWriter, r *http.Request, user *store.User, binding, sid string, issuedAt time.Time, unproven, exportOnly bool) (*store.Session, string, error) {
	return sm.IssueSSOSessionWithHandoff(ctx, w, r, user, binding, sid, time.Time{}, issuedAt, unproven, exportOnly, nil)
}

// IssueSSOSessionWithHandoff commits the callback binding before exposing the session cookie. The directory's
// removal of the person ends a login whose ID token is from before it: tokenIssuedAt is the token's iat.
func (sm *SessionManager) IssueSSOSessionWithHandoff(ctx context.Context, w http.ResponseWriter, r *http.Request, user *store.User, binding, sid string, tokenIssuedAt, issuedAt time.Time, unproven, exportOnly bool, handoff *store.CalendarHandoff) (*store.Session, string, error) {
	now := sm.now().UTC()
	authenticatedAt := issuedAt.UTC()
	rawToken := crypto.RandomHex(32)
	tokenHash := crypto.SHA256Hex([]byte(rawToken))

	absTTL := sm.config.SessionTTL
	if absTTL <= 0 {
		absTTL = config.DefaultSessionTTL
	}
	if exportOnly {
		absTTL = min(absTTL, ExportOnlyTTL)
	}
	hardExpiresAt := now.Add(absTTL)
	expiresAt := hardExpiresAt
	if !exportOnly && sm.config.SessionIdleTTL > 0 {
		if idleExp := now.Add(sm.config.SessionIdleTTL); idleExp.Before(expiresAt) {
			expiresAt = idleExp
		}
	}

	sess := &store.Session{
		TokenHash:     tokenHash,
		Handoff:       handoff,
		TokenIssuedAt: tokenIssuedAt,
		UserID:        user.ID,
		// Decision #2: never persist raw IP addresses or User-Agents on active sessions.
		UserAgent:     "",
		IPAddress:     "",
		CreatedAt:     authenticatedAt,
		ExpiresAt:     expiresAt,
		HardExpiresAt: hardExpiresAt,
		SSOSID:        sid,
		Unproven:      unproven,
		ExportOnly:    exportOnly,
	}

	creds := user.Credentials()
	creds.Binding = binding
	if err := sm.store.Sessions().CreateSession(ctx, sess, creds); err != nil {
		return nil, "", err
	}

	maxAge, until := 0, sess.HardExpiresAt
	if sm.config.SessionIdleTTL > 0 {
		maxAge = max(1, int(absTTL/time.Second))
	}
	if exportOnly {
		maxAge, until = 0, time.Time{} // people export from borrowed browsers: it ends with the browser, or with the hour
	}

	// Set HttpOnly session cookie
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    rawToken,
		Path:     "/",
		Expires:  until,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})

	sm.writeCSRFCookie(w, SessionCSRFToken(sm.config.SessionSecret, rawToken), until, maxAge)
	sm.clearCookie(w, PreSessionCookieName, true)

	return sess, rawToken, nil
}

// csrfToken is the CSRF token for binding: HMAC-SHA256 under DeriveKey(sessionSecret,
// "kycalendar:csrf"). Only the server, or a page that was handed the token, can know it.
func csrfToken(sessionSecret, binding string) string {
	return crypto.ComputeHMACSHA256([]byte(binding), csrfKey(sessionSecret))
}

func csrfKey(sessionSecret string) string {
	return string(crypto.DeriveKey([]byte(sessionSecret), "kycalendar:csrf"))
}

// SessionCSRFToken is the CSRF token of the session whose raw cookie value is rawSession.
func SessionCSRFToken(sessionSecret, rawSession string) string {
	return csrfToken(sessionSecret, csrfSession+rawSession)
}

// PreSessionCSRFToken is the CSRF token of the pre-session cookie value preSession.
func PreSessionCSRFToken(sessionSecret, preSession string) string {
	return csrfToken(sessionSecret, csrfPreSession+preSession)
}

// ValidateCSRF reports whether the X-CSRF-Token header is the token of the presented session
// cookie, compared in constant time. The ky_csrf cookie is never consulted: a token minted for
// another session, or a cookie/header pair planted by an attacker, does not match.
func (sm *SessionManager) ValidateCSRF(r *http.Request) bool {
	return sm.validCSRF(r, SessionCookieName, csrfSession)
}

// ValidatePreSessionCSRF is ValidateCSRF for sign-in: the header must be the token of
// the presented pre-session cookie or, for a browser that still holds a session, of that session.
func (sm *SessionManager) ValidatePreSessionCSRF(r *http.Request) bool {
	return sm.validCSRF(r, PreSessionCookieName, csrfPreSession) || sm.validCSRF(r, SessionCookieName, csrfSession)
}

func (sm *SessionManager) validCSRF(r *http.Request, cookieName, binding string) bool {
	cookie, err := r.Cookie(cookieName)
	header := r.Header.Get(HeaderCSRF)
	if err != nil || cookie.Value == "" || header == "" {
		return false
	}
	return crypto.VerifyHMACSHA256([]byte(binding+cookie.Value), csrfKey(sm.config.SessionSecret), header)
}

// RefreshCSRF rewrites the ky_csrf cookie for the presented session cookie, so a browser that
// lost the cookie, or holds one from before tokens were bound, gets the right token back.
func (sm *SessionManager) RefreshCSRF(w http.ResponseWriter, r *http.Request, sess *store.Session) {
	if sess.ExportOnly {
		sm.RestoreCSRF(w, r)
		return
	}
	if cookie, err := r.Cookie(SessionCookieName); err == nil && cookie.Value != "" {
		exp := sess.HardExpiresAt
		if exp.IsZero() {
			exp = sess.ExpiresAt
		}
		maxAge := 0
		if sm.config.SessionIdleTTL > 0 {
			rem := exp.Sub(sm.now().UTC())
			if sm.config.SessionTTL > 0 && rem > sm.config.SessionTTL {
				rem = sm.config.SessionTTL
			}
			maxAge = max(1, int(rem/time.Second))
		}
		sm.writeCSRFCookie(w, SessionCSRFToken(sm.config.SessionSecret, cookie.Value), exp, maxAge)
	}
}

// RestoreCSRF is RefreshCSRF for the browser's lifetime: for an export-only session, whose cookies end with
// the browser, and for a presented session cookie that is refused but kept (ErrOrgNotActive), which needs the
// token to sign in again.
func (sm *SessionManager) RestoreCSRF(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(SessionCookieName); err == nil && cookie.Value != "" {
		sm.writeCSRFCookie(w, SessionCSRFToken(sm.config.SessionSecret, cookie.Value), time.Time{}, 0)
	}
}

// IssuePreSession gives a signed-out browser a fresh random pre-session cookie (HttpOnly) and
// the CSRF token bound to it. It holds no server state and authorizes nothing but the sign-in
// steps. A fresh value each time means a value an attacker planted is replaced, not adopted.
func (sm *SessionManager) IssuePreSession(w http.ResponseWriter) {
	value := crypto.RandomHex(32)
	http.SetCookie(w, &http.Cookie{
		Name:     PreSessionCookieName,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})
	sm.writeCSRFCookie(w, PreSessionCSRFToken(sm.config.SessionSecret, value), time.Time{}, 0)
}

// writeCSRFCookie sets the ky_csrf cookie the SPA reads into the X-CSRF-Token header. A zero
// expires and maxAge makes it a browser-session cookie.
func (sm *SessionManager) writeCSRFCookie(w http.ResponseWriter, token string, expires time.Time, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     CSRFCookieName,
		Value:    token,
		Path:     "/",
		Expires:  expires,
		MaxAge:   maxAge,
		HttpOnly: false, // Read by JS to put into X-CSRF-Token header
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})
}

func (sm *SessionManager) clearCookie(w http.ResponseWriter, name string, httpOnly bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		HttpOnly: httpOnly,
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})
}

// AuthenticateRequest extracts the session token from cookie or Authorization header and returns the user.
func (sm *SessionManager) AuthenticateRequest(r *http.Request) (*store.User, *store.Session, error) {
	var rawToken string

	// 1. Check Bearer token header
	authHeader := r.Header.Get("Authorization")
	if strings.HasPrefix(authHeader, "Bearer ") {
		rawToken = strings.TrimPrefix(authHeader, "Bearer ")
	}

	// 2. Fallback to HttpOnly cookie
	if rawToken == "" {
		if cookie, err := r.Cookie(SessionCookieName); err == nil && cookie.Value != "" {
			rawToken = cookie.Value
		}
	}

	if rawToken == "" {
		return nil, nil, store.ErrNotFound
	}

	tokenHash := crypto.SHA256Hex([]byte(rawToken))
	bearer := strings.HasPrefix(authHeader, "Bearer ") && rawToken == strings.TrimPrefix(authHeader, "Bearer ")

	// ended is the answer for a session that is gone or expired. An app's account may have been disabled
	// since the read, so nativeEnd looks again.
	ended := func(err error) error {
		if bearer && (errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrSessionExpired)) {
			return sm.nativeEnd(r.Context(), tokenHash, err)
		}
		return err
	}

	var sess *store.Session
	var user *store.User
	var err error
	joinedSnapshot := false
	installerManaged := false
	if sqlStore, ok := sm.store.(*store.SQLStore); ok {
		sess, user, installerManaged, err = sqlStore.GetSessionWithUser(r.Context(), tokenHash)
		joinedSnapshot = true
	} else {
		sess, err = sm.store.Sessions().GetSession(r.Context(), tokenHash)
	}
	if err != nil {
		return nil, nil, ended(err)
	}
	now := sm.now().UTC()
	hardExp := sess.HardExpiresAt
	if hardExp.IsZero() {
		hardExp = sess.ExpiresAt
	}
	if !now.Before(sess.ExpiresAt) || !now.Before(hardExp) {
		deleted, delErr := sm.store.Sessions().DeleteExpiredSession(r.Context(), tokenHash, now)
		if delErr != nil {
			return nil, nil, delErr
		}
		if deleted {
			return nil, nil, ended(store.ErrSessionExpired)
		}
		// Another request may have extended expires_at concurrently; reload once.
		if sqlStore, ok := sm.store.(*store.SQLStore); ok {
			sess, user, installerManaged, err = sqlStore.GetSessionWithUser(r.Context(), tokenHash)
		} else {
			sess, err = sm.store.Sessions().GetSession(r.Context(), tokenHash)
		}
		if err != nil {
			return nil, nil, ended(err)
		}
		now = sm.now().UTC()
		hardExp = sess.HardExpiresAt
		if hardExp.IsZero() {
			hardExp = sess.ExpiresAt
		}
		if !now.Before(sess.ExpiresAt) || !now.Before(hardExp) {
			return nil, nil, ended(store.ErrSessionExpired)
		}
	}

	if !joinedSnapshot {
		user, err = sm.store.Users().GetUserByID(r.Context(), sess.UserID)
		if err != nil {
			return nil, nil, err
		}
	}
	allowed := true
	if !joinedSnapshot || installerManaged {
		allowed, err = sm.store.InstallerUserAllowed(r.Context(), user)
		if err != nil {
			return nil, nil, err // unavailable: the session stays
		}
	}
	// A session of a deleted org (tenancy spec D6) ends as an inactive account's does. One of an org
	// that stopped, also on an old answer, or of a paused person is refused and kept
	// (ErrOrgNotActive); so is one whose org's state is unknown (ErrOrgUnknown). An export-only one
	// is for an org that may still export (OrgExportable): it ends when the org serves again.
	org, withdrawn := store.OrgStopped, sess.ExportOnly && user.OrgActive
	switch {
	case user.OrgDeleted:
		org = store.OrgDeleted
	case sess.ExportOnly:
		if org, err = sm.store.OrgExportable(r.Context(), store.OrgOf(user)); err != nil {
			return nil, nil, err
		}
	case user.OrgActive:
		org = store.OrgServing
	case user.OrgUnknown:
		org = store.OrgUnknown
	}
	paused := user.Status == store.AccountPaused
	if !allowed || user.Status != "active" && !paused || org == store.OrgDeleted || withdrawn {
		err := sm.store.Sessions().DeleteSession(r.Context(), tokenHash)
		if sess.Native && err != nil {
			return nil, nil, err // unavailable: how it ended is not on record yet
		}
		if sess.Native {
			return nil, nil, sm.nativeEnd(r.Context(), tokenHash, ErrSessionRevoked)
		}
		return nil, nil, store.ErrNotFound
	}
	if paused || org == store.OrgStopped {
		return nil, nil, ErrOrgNotActive
	}
	if org == store.OrgUnknown {
		return nil, nil, ErrOrgUnknown
	}

	// When sessions and users were fetched in separate queries for a local account, recheck the
	// session so a concurrent password change cannot leave an old session paired with a cleared
	// must_change_password flag. The joined SQL snapshot reads both rows atomically, and SSO
	// accounts have no local password change.
	if !joinedSnapshot && user.SSOProvider == "local" {
		if _, err := sm.store.Sessions().GetSession(r.Context(), tokenHash); err != nil {
			return nil, nil, ended(err)
		}
	}

	if sess.ExportOnly && !exportOnlyRoute(r) {
		return nil, nil, ErrExportOnly
	}
	// An unbound native session sits outside device revocation: it has no device to revoke. It
	// can't sign either (requireE2EE answers device_binding_required), so it can't enroll one;
	// enrollment binds the session in the same commit that adds the device (C-2), and a session
	// revoke or sign-out everywhere ends an unbound one.
	if sess.Native && sess.DeviceID != "" && r.URL.Path != "/api/auth/logout" {
		revoked, err := sm.store.E2EE().IsDeviceRevoked(r.Context(), store.OrgOf(user), user.ID, sess.DeviceID)
		if err != nil {
			return nil, nil, err
		}
		if revoked {
			return nil, nil, ErrDeviceRevoked
		}
	}
	if sess.Native && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions && !nativeWriteRoute(r) {
		return nil, nil, ErrNativeWriteRefused
	}
	// A restricted session never authorizes product operations or private settings.
	if user.MustChangePassword && !((r.Method == http.MethodGet && r.URL.Path == "/api/auth/me") || (r.Method == http.MethodPost && (r.URL.Path == "/api/auth/change-password" || r.URL.Path == "/api/auth/logout"))) {
		return nil, nil, ErrPasswordChangeRequired
	}
	idleTTL := sm.config.SessionIdleTTL
	if sess.Native {
		idleTTL = store.NativeSessionIdleTTL
	}
	if !sess.ExportOnly && idleTTL > 0 {
		rawNewExpires := now.Add(idleTTL)
		newExpires := rawNewExpires
		if newExpires.After(hardExp) {
			newExpires = hardExp
		}
		if newExpires.After(sess.ExpiresAt) && rawNewExpires.Sub(sess.ExpiresAt) >= touchInterval(idleTTL) {
			if err := sm.store.Sessions().TouchSession(r.Context(), tokenHash, now, newExpires); err == nil {
				sess.ExpiresAt = newExpires
			}
		}
	}
	return user, sess, nil
}

// CookieSessionOver reports whether the presented session cookie names no session any more. One that is
// there but doesn't serve this request (a stopped org's, an export-only one) is not over, and any other
// error is not knowing. Of several such cookies only the first is ever looked up, so they are not over.
func (sm *SessionManager) CookieSessionOver(r *http.Request) (bool, error) {
	cookies := r.CookiesNamed(SessionCookieName)
	if len(cookies) != 1 {
		return len(cookies) == 0, nil
	}
	r = r.Clone(r.Context())
	r.Header.Del("Authorization") // AuthenticateRequest would go by a bearer token instead
	_, _, err := sm.AuthenticateRequest(r)
	if errors.Is(err, store.ErrNotFound) {
		// Also the answer when only something about the account is missing, or its session could not be deleted.
		if _, err = sm.store.Sessions().GetSession(r.Context(), crypto.SHA256Hex([]byte(cookies[0].Value))); err == nil {
			return false, errors.New("the session is there, but its account is not known")
		}
	}
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrSessionExpired):
		return true, nil
	case err == nil, SignedOut(err), errors.Is(err, ErrOrgNotActive), errors.Is(err, ErrExportOnly), errors.Is(err, ErrPasswordChangeRequired):
		return false, nil
	}
	return false, err
}

// RevokeSession ends every session the request presents (a bearer token and the session cookie
// together, in one statement), then clears the session cookie and hands the browser a
// pre-session, so the sign-in form that follows has a CSRF token. When the delete fails it
// touches no cookie and returns the error: those sessions still work, so nothing may report a
// sign-out.
func (sm *SessionManager) RevokeSession(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
	var hashes []string
	if raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && raw != "" {
		hashes = append(hashes, crypto.SHA256Hex([]byte(raw)))
	}
	if cookie, err := r.Cookie(SessionCookieName); err == nil && cookie.Value != "" {
		hashes = append(hashes, crypto.SHA256Hex([]byte(cookie.Value)))
	}
	if err := sm.store.Sessions().DeleteSession(ctx, hashes...); err != nil {
		return err
	}

	sm.clearCookie(w, SessionCookieName, true)
	sm.IssuePreSession(w)

	return nil
}
