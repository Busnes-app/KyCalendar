package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"

	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// Native Android sign-in (Calendar Android design §3.2, work item C-1). The app runs Wave 3's
// flow under the kycalendar client: it starts here with an ephemeral keyring public key and a
// PKCE challenge, signs in through an allow-listed Custom Tab, receives the code on the verified
// App Link /auth/android/callback and exchanges it here for a bearer session. The wire shape
// matches KyMessages-Native's native routes, so the app's keyring code ports unchanged.

const (
	nativeStartPattern    = "POST /api/sso/kysignon/native/start"
	nativeExchangePattern = "POST /api/sso/kysignon/native/exchange"
	androidCallbackPath   = "/auth/android/callback"
	androidAssetLinksPath = "/.well-known/assetlinks.json"
)

const androidFallbackScript = `history.replaceState(null,"",location.pathname);`

var androidFallbackCSP = func() string {
	sum := sha256.Sum256([]byte(androidFallbackScript))
	return "default-src 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
		"'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
}()

const androidFallbackHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>Return to Calendar</title>
</head>
<body>
<main>
  <h1>Sign-in did not open the app</h1>
  <p>Return to Calendar and try signing in again.</p>
</main>
<script>` + androidFallbackScript + `</script>
</body>
</html>
`

func validPKCEChallenge(c string) bool {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(c)
	return err == nil && len(raw) == sha256.Size
}

func validPKCEVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-._~", r)) {
			return false
		}
	}
	return true
}

func s256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

// nativeRequest admits only the app: no browser headers and no session cookie, so a page can't
// drive these routes with the visitor's ambient credentials.
func (s *Server) nativeRequest(w http.ResponseWriter, r *http.Request) bool {
	if browserRequest(r) || hasSessionCookie(r) {
		s.writeError(w, http.StatusForbidden, "Native sign-in is for the Calendar app")
		return false
	}
	return true
}

// nativeProvider is the live sign-in provider when it can run Calendar's keyring flow: a
// KyIdentity provider for the kycalendar client on a hosted cell.
func (s *Server) nativeProvider() *sso.Provider {
	p := s.signin.Load()
	if !s.hosted() || p == nil || p.CalendarKeyringIssuer() == "" {
		return nil
	}
	return p
}

// handleNativeStart stores a pending flow (only hashes of the state and keyring key) under
// in-memory per-address quotas and returns KyIdentity's authorize URL. fresh asks for prompt=login,
// max_age=0 and MFA: the sign-in a reset needs.
func (s *Server) handleNativeStart(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	p := s.nativeProvider()
	if p == nil {
		s.writeError(w, http.StatusNotFound, "Native sign-in is unavailable")
		return
	}
	if !s.nativeRequest(w, r) {
		return
	}
	if !s.allowNativeIP(r, "sso-native-start", nativeIPPerMinute, time.Minute) {
		s.limited(w)
		return
	}
	var req struct {
		KeyringPK           string `json:"keyring_pk"`
		CodeChallenge       string `json:"code_challenge"`
		CodeChallengeMethod string `json:"code_challenge_method"`
		Fresh               bool   `json:"fresh"`
	}
	if !decodeStrict(w, r, &req) || keyringhandoff.ValidatePublicKey(req.KeyringPK) != nil ||
		req.CodeChallengeMethod != "S256" || !validPKCEChallenge(req.CodeChallenge) {
		s.writeError(w, http.StatusBadRequest, "Invalid sign-in request")
		return
	}
	state, nonce, now := crypto.RandomHex(32), crypto.RandomHex(32), time.Now().UTC()
	redirectURI := s.config.Server.AppURL + androidCallbackPath
	authURL, err := p.NativeAuthURL(r.Context(), redirectURI, state, req.CodeChallenge, nonce, req.Fresh)
	if err == nil {
		authURL, err = keyringhandoff.WithKeyringPK(authURL, req.KeyringPK)
	}
	if errors.Is(err, sso.ErrCredential) {
		s.writeUnavailableFor(w, sso.ErrCredential.Error())
		return
	}
	if err != nil || !sameOrigin(authURL, p.CalendarKeyringIssuer()) {
		// Provider errors can quote its response; logs carry only the category.
		log.Printf("sso: native authorization URL unavailable")
		s.writeError(w, http.StatusBadGateway, "The sign-in provider could not be reached")
		return
	}
	keys, limits, v6 := s.nativeQuotaKeys(s.requestIP(r))
	stateHash := crypto.SHA256Hex([]byte(state))
	underFair := s.nativeQuota.underFair(keys, v6)
	refund, ok := s.nativeQuota.admit(stateHash, keys, limits, v6, now, now.Add(store.NativeFlowTTL))
	if !ok {
		w.Header().Set("Retry-After", "60")
		s.limited(w)
		return
	}
	evicted, err := s.store.Sessions().CreateNativeFlow(r.Context(), &store.NativeFlow{
		StateHash: stateHash, Nonce: nonce, CodeChallenge: req.CodeChallenge,
		KeyringPKHash: crypto.SHA256Hex([]byte(req.KeyringPK)), Fresh: req.Fresh,
		CreatedAt: now, ExpiresAt: now.Add(store.NativeFlowTTL),
	}, now, func() []string { return s.nativeQuota.victims(now, store.NativeFlowMinEvictAge) }, underFair)
	if evicted != "" {
		s.nativeQuota.evicted(evicted)
	}
	if err != nil {
		refund() // no flow was stored, so the start doesn't count
	}
	if errors.Is(err, store.ErrNativeFlowQuota) {
		w.Header().Set("Retry-After", "60")
		s.limited(w)
		return
	}
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"authorize_url": authURL, "state": state})
}

// nativeMember is who may hold a native session: an ordinary member outside the staff org.
// Hosted sign-in already derives the role from the token, so an administrator outside the
// staff org shouldn't occur; this holds the rule wherever the role came from.
func nativeMember(u *store.User, org, staffOrg string) bool {
	return u.Role == "user" && org != staffOrg && string(store.OrgOf(u)) != staffOrg
}

// nativeRefusal maps an account refusal from upsertSSOUser to the answer the app shows.
func nativeRefusal(err error) (int, string) {
	switch {
	case errors.Is(err, store.ErrBindingChanged):
		return http.StatusBadRequest, "Sign-in settings changed while you were signing in; start again"
	case errors.Is(err, errNotProvisioned):
		return http.StatusForbidden, "User account not provisioned"
	case errors.Is(err, errAccountInactive):
		return http.StatusForbidden, "Account is not active"
	case errors.Is(err, errOtherIssuer):
		return http.StatusForbidden, "This account belongs to a previous sign-in provider"
	case errors.Is(err, errNoOrg):
		return http.StatusForbidden, "Your sign-in did not name your organisation; ask your administrator"
	case errors.Is(err, errOrgMismatch):
		return http.StatusForbidden, "This account belongs to another organisation; ask your administrator"
	case errors.Is(err, auth.ErrOrgNotActive):
		return http.StatusForbidden, "Organization is suspended or inactive"
	case errors.Is(err, errUsernameTaken):
		return http.StatusConflict, "Another KyCalendar account already uses this username; an administrator must rename it"
	}
	return 0, "" // the database, not a refusal
}

// handleNativeExchange consumes the flow, checks PKCE and the keyring key against it, redeems
// the code with KyIdentity, provisions the account as the browser callback does, and mints a
// native bearer session with the keyring binding for this sign-in.
func (s *Server) handleNativeExchange(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	p := s.nativeProvider()
	if p == nil {
		s.writeError(w, http.StatusNotFound, "Native sign-in is unavailable")
		return
	}
	if !s.nativeRequest(w, r) {
		return
	}
	if !s.allowNativeIP(r, "sso-native-exchange", nativeIPPerMinute, time.Minute) {
		s.limited(w)
		return
	}
	var req struct {
		Code         string `json:"code"`
		State        string `json:"state"`
		CodeVerifier string `json:"code_verifier"`
		KeyringPK    string `json:"keyring_pk"`
	}
	if !decodeStrict(w, r, &req) || req.Code == "" || len(req.Code) > 512 || req.State == "" || len(req.State) > 128 ||
		!validPKCEVerifier(req.CodeVerifier) || keyringhandoff.ValidatePublicKey(req.KeyringPK) != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid sign-in exchange request")
		return
	}
	if p.CheckCredential() != nil { // before the flow is spent, so the same exchange works later
		s.writeUnavailableFor(w, sso.ErrCredential.Error())
		return
	}
	flow, err := s.store.Sessions().ConsumeNativeFlow(r.Context(), crypto.SHA256Hex([]byte(req.State)), time.Now().UTC())
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Invalid or expired sign-in state")
		return
	}
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	if subtle.ConstantTimeCompare([]byte(s256Challenge(req.CodeVerifier)), []byte(flow.CodeChallenge)) != 1 ||
		subtle.ConstantTimeCompare([]byte(crypto.SHA256Hex([]byte(req.KeyringPK))), []byte(flow.KeyringPKHash)) != 1 {
		s.writeError(w, http.StatusBadRequest, "Sign-in verification failed")
		return
	}
	redirectURI := s.config.Server.AppURL + androidCallbackPath
	claims, err := p.Exchange(r.Context(), req.Code, req.CodeVerifier, redirectURI, flow.Nonce)
	if errors.Is(err, sso.ErrCodeExpired) {
		// KyMessages' answer, so the app's copied keyring code branches alike.
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Authorization code expired; try again", "code": "code_expired"})
		return
	}
	if errors.Is(err, sso.ErrCredential) {
		s.writeUnavailableFor(w, sso.ErrCredential.Error())
		return
	}
	if err != nil {
		log.Printf("sso: native code exchange failed") // the provider's error text stays out of logs
		s.writeError(w, http.StatusUnauthorized, "Suite sign-in failed; try again")
		return
	}
	if claims.ExportOnly || claims.Issuer == "" || claims.Issuer != p.CalendarKeyringIssuer() ||
		(claims.Handoff != nil && claims.Handoff.OrgID != claims.OrgID) {
		s.writeError(w, http.StatusUnauthorized, "Invalid Calendar sign-in")
		return
	}
	// The app is for members: platform staff and administrators sign in on the web, with its
	// shorter session ceiling.
	if claims.OrgID == s.config.Tenancy.StaffOrg {
		s.writeError(w, http.StatusForbidden, "This account signs in on the web")
		return
	}

	s.signinMu.RLock()
	defer s.signinMu.RUnlock()
	if s.signin.Load() != p {
		s.writeError(w, http.StatusBadRequest, "Sign-in settings changed while you were signing in; start again")
		return
	}
	if current, err := s.signinCurrent(r.Context(), p); err != nil {
		s.writeUnavailable(w, err)
		return
	} else if !current {
		go s.refreshSignIn(context.WithoutCancel(r.Context()))
		s.writeError(w, http.StatusBadRequest, "Sign-in settings changed while you were signing in; start again")
		return
	}
	// Refusal audits carry no address hash on this route (hosted IP privacy).
	user, err := s.upsertSSOUser(r.Context(), claims, p.Binding)
	if errors.Is(err, auth.ErrOrgUnknown) {
		s.writeUnavailable(w, err)
		return
	}
	if err != nil {
		status, msg := nativeRefusal(err)
		if status == 0 {
			s.writeUnavailableFor(w, "sso: native provisioning failed") // the cause may name the account
			return
		}
		s.writeError(w, status, msg)
		return
	}
	if !nativeMember(user, claims.OrgID, s.config.Tenancy.StaffOrg) {
		s.writeError(w, http.StatusForbidden, "This account signs in on the web")
		return
	}
	verified := claims.IssuedAt
	if !claims.AuthTime.IsZero() {
		verified = claims.AuthTime
	}
	// Only a flow that asked for a fresh MFA sign-in, answered with one, records it: a reset
	// checks this time (design §4.4 check 1).
	var mfaAt *time.Time
	if flow.Fresh && claims.FreshMFA() && !claims.AuthTime.Before(flow.CreatedAt.Add(-time.Minute)) {
		t := claims.AuthTime.UTC()
		mfaAt = &t
	}
	expected := true // a member outside the staff org, as checked above
	handoff := &store.CalendarHandoff{Binding: keyringhandoff.Binding{
		HandoffExpected: expected, Issuer: claims.Issuer, OrgID: claims.OrgID, UserID: claims.Subject, ClientID: "kycalendar",
		RedirectURI: redirectURI, Code: req.Code, Nonce: flow.Nonce, KeyringPK: req.KeyringPK,
	}, Delivered: expected && claims.Handoff != nil && claims.Handoff.Delivered && claims.Handoff.KeyVersion == 1}
	binding := ""
	if s.shared != nil {
		binding = p.Binding
	}
	sess, raw, err := s.sessions.IssueNativeSession(r.Context(), user, binding, ssoSID(p, claims.SessionID), claims.IssuedAt, verified, mfaAt, handoff)
	switch {
	case errors.Is(err, store.ErrBindingChanged):
		go s.refreshSignIn(context.WithoutCancel(r.Context()))
		s.writeError(w, http.StatusBadRequest, "Sign-in settings changed while you were signing in; start again")
		return
	case errors.Is(err, store.ErrSSOSessionEnded):
		s.writeError(w, http.StatusUnauthorized, "This sign-in was ended at the provider; start again")
		return
	case err != nil:
		s.writeUnavailableFor(w, "sso: native session creation failed")
		return
	}
	// No address: a success audit names the account only (hosted IP privacy).
	if err := s.store.Audit().LogAudit(r.Context(), &store.AuditRecord{UserID: user.ID, Action: "sso.native_login", Resource: "session"}); err != nil {
		log.Printf("sso: auditing a native sign-in: %s", store.Cause(err))
	}
	proofBinding, err := s.webProofBinding(sess.TokenHash)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"token":            raw,
		"user_id":          user.ID,
		"org_id":           string(store.OrgOf(user)),
		"subject":          user.SSOSubject,
		"handoff_expected": expected,
		"fresh_mfa":        mfaAt != nil,
		"proof_binding":    proofBinding,
	})
}

// handleAndroidCallbackFallback is the page a browser shows when Android did not hand the App
// Link to the app. It never reads the code, never mints a session, and clears #kh= at once.
func (s *Server) handleAndroidCallbackFallback(w http.ResponseWriter, r *http.Request) {
	if !s.hosted() {
		http.NotFound(w, r)
		return
	}
	noStore(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Content-Security-Policy", androidFallbackCSP)
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, androidFallbackHTML)
}

// handleAndroidAssetLinks serves KY_ANDROID_ASSETLINKS_JSON with no redirect, or 404.
func (s *Server) handleAndroidAssetLinks(w http.ResponseWriter, r *http.Request) {
	raw := s.config.Server.AndroidAssetLinks
	if !s.hosted() || raw == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, raw)
}
