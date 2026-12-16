package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

type nativeHarness struct {
	t   *testing.T
	s   *Server
	st  store.Store
	idp *signingIdP
}

func newNativeHarness(t *testing.T) *nativeHarness {
	base, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active", "org-staff": "active"})
	cfg := *base.config
	cfg.Tenancy.Multi = true
	cfg.Tenancy.StaffOrg = "org-staff"
	cfg.Server.AndroidAssetLinks = `[{"relation":["delegate_permission/common.handle_all_urls"],"target":{"namespace":"android_app","package_name":"org.kysecurity.calendar","sha256_cert_fingerprints":["00:11"]}}]`
	s := NewServer(&cfg, base.store)
	t.Cleanup(s.Close)
	s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kycalendar", "", idp.Client()))
	return &nativeHarness{t: t, s: s, st: base.store, idp: idp}
}

func (h *nativeHarness) do(method, path string, body any, header http.Header) *httptest.ResponseRecorder {
	h.t.Helper()
	var raw string
	if body != nil {
		b, _ := json.Marshal(body)
		raw = string(b)
	}
	r := httptest.NewRequest(method, path, strings.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		r.Header[k] = v
	}
	w := httptest.NewRecorder()
	h.s.ServeHTTP(w, r)
	return w
}

func keyringKey(t *testing.T) string {
	t.Helper()
	k, err := xwing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(k.Public().Bytes())
}

type nativeStart struct {
	pk, verifier, state string
	authorize           *url.URL
}

func (h *nativeHarness) start(fresh bool) nativeStart {
	h.t.Helper()
	pk, verifier := keyringKey(h.t), strings.Repeat("v", 43)+crypto.RandomHex(4)
	w := h.do("POST", "/api/sso/kysignon/native/start", map[string]any{
		"keyring_pk": pk, "code_challenge": s256Challenge(verifier), "code_challenge_method": "S256", "fresh": fresh}, nil)
	var resp struct {
		AuthorizeURL string `json:"authorize_url"`
		State        string `json:"state"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &resp) != nil || w.Header().Get("Cache-Control") != "no-store" || len(w.Result().Cookies()) != 0 {
		h.t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}
	target, err := url.Parse(resp.AuthorizeURL)
	if err != nil {
		h.t.Fatal(err)
	}
	return nativeStart{pk: pk, verifier: verifier, state: resp.State, authorize: target}
}

func (h *nativeHarness) exchange(st nativeStart, verifier, pk string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.do("POST", "/api/sso/kysignon/native/exchange", map[string]any{
		"code": "spent", "state": st.state, "code_verifier": verifier, "keyring_pk": pk}, nil)
}

// signIn sets what the fake KyIdentity puts in the ID token for the next exchange.
func (h *nativeHarness) signIn(st nativeStart, sub string, amr []string, authTime time.Time) {
	h.idp.nonce = st.authorize.Query().Get("nonce")
	h.idp.sub = sub
	h.idp.roles = nil
	h.idp.extra = map[string]any{"aud": "kycalendar", "email": sub + "@example.test", "auth_time": authTime.Unix(),
		"org_id": "org-a", "acr": "urn:kysignon:acr:mfa", "amr": amr,
		"keyring_handoff": map[string]any{"org_id": "org-a", "delivered": true, "key_version": 1}}
	if amr == nil {
		h.idp.extra["acr"] = "urn:kysignon:acr:password"
		h.idp.extra["amr"] = []string{"pwd"}
	}
}

type nativeSession struct {
	Token        string `json:"token"`
	FreshMFA     bool   `json:"fresh_mfa"`
	ProofBinding string `json:"proof_binding"`
	Expected     bool   `json:"handoff_expected"`
}

func decodeNative(t *testing.T, w *httptest.ResponseRecorder) nativeSession {
	t.Helper()
	var out nativeSession
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Token == "" || len(w.Result().Cookies()) != 0 {
		t.Fatalf("exchange: %d %s", w.Code, w.Body.String())
	}
	return out
}

func bearer(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }

// The start route binds the app's PKCE challenge, keyring key and App Link callback into the
// authorize URL, asks for a fresh MFA sign-in only when told to, and refuses browsers.
func TestNativeStart(t *testing.T) {
	h := newNativeHarness(t)
	plain, fresh := h.start(false), h.start(true)
	for _, st := range []nativeStart{plain, fresh} {
		q := st.authorize.Query()
		if q.Get("code_challenge") != s256Challenge(st.verifier) || q.Get("code_challenge_method") != "S256" ||
			q.Get("keyring_pk") != st.pk || q.Get("redirect_uri") != h.s.config.Server.AppURL+androidCallbackPath ||
			q.Get("state") != st.state || q.Get("nonce") == "" || !strings.HasPrefix(st.authorize.String(), h.idp.URL) {
			t.Fatalf("authorize URL: %s", st.authorize)
		}
	}
	if q := plain.authorize.Query(); q.Has("prompt") || q.Has("acr_values") || q.Has("max_age") {
		t.Fatalf("a plain start asked for a fresh sign-in: %s", plain.authorize)
	}
	if q := fresh.authorize.Query(); q.Get("prompt") != "login" || q.Get("max_age") != "0" || q.Get("acr_values") != sso.MFAACR {
		t.Fatalf("a fresh start did not ask for MFA: %s", fresh.authorize)
	}
	good := map[string]any{"keyring_pk": keyringKey(t), "code_challenge": s256Challenge(strings.Repeat("v", 43)), "code_challenge_method": "S256"}
	for name, header := range map[string]http.Header{"origin": {"Origin": {"https://evil.test"}}, "fetch": {"Sec-Fetch-Site": {"cross-site"}}, "cookie": {"Cookie": {"ky_session=x"}}} {
		if w := h.do("POST", "/api/sso/kysignon/native/start", good, header); w.Code != http.StatusForbidden {
			t.Errorf("%s: a browser request started a flow: %d", name, w.Code)
		}
	}
	for name, body := range map[string]map[string]any{
		"plain method":    {"keyring_pk": good["keyring_pk"], "code_challenge": good["code_challenge"], "code_challenge_method": "plain"},
		"short challenge": {"keyring_pk": good["keyring_pk"], "code_challenge": "abc", "code_challenge_method": "S256"},
		"bad key":         {"keyring_pk": "nope", "code_challenge": good["code_challenge"], "code_challenge_method": "S256"},
		"unknown field":   {"keyring_pk": good["keyring_pk"], "code_challenge": good["code_challenge"], "code_challenge_method": "S256", "redirect_uri": "x"},
	} {
		if w := h.do("POST", "/api/sso/kysignon/native/start", body, nil); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
}

// The exchange holds the app to the verifier and keyring key it started with, spends the
// flow once, and records fresh MFA only for a fresh flow answered with a real second factor.
func TestNativeExchange(t *testing.T) {
	h := newNativeHarness(t)
	now := time.Now()

	st := h.start(true)
	h.signIn(st, "member", []string{"pwd", "otp", "mfa"}, now)
	if w := h.exchange(st, strings.Repeat("w", 43), st.pk); w.Code != http.StatusBadRequest {
		t.Fatalf("a wrong verifier exchanged: %d", w.Code)
	}
	if w := h.exchange(st, st.verifier, st.pk); w.Code != http.StatusNotFound {
		t.Fatalf("a spent flow exchanged again: %d", w.Code)
	}
	st = h.start(true)
	h.signIn(st, "member", []string{"pwd", "otp", "mfa"}, now)
	if w := h.exchange(st, st.verifier, keyringKey(t)); w.Code != http.StatusBadRequest {
		t.Fatalf("another keyring key exchanged: %d", w.Code)
	}

	st = h.start(true)
	h.signIn(st, "member", []string{"pwd", "otp", "mfa"}, now)
	got := decodeNative(t, h.exchange(st, st.verifier, st.pk))
	if !got.FreshMFA || !got.Expected || got.ProofBinding == "" {
		t.Fatalf("fresh MFA sign-in: %+v", got)
	}
	sess, err := h.st.Sessions().GetSession(t.Context(), crypto.SHA256Hex([]byte(got.Token)))
	if err != nil || !sess.Native || sess.MFAAt == nil || sess.MFAAt.Unix() != now.Unix() {
		t.Fatalf("session: %+v %v", sess, err)
	}
	// Native caps, not the hosted browser ceiling of 24 hours.
	if d := time.Until(sess.HardExpiresAt); d < store.NativeSessionTTL-time.Hour || d > store.NativeSessionTTL {
		t.Fatalf("hard expiry in %v", d)
	}
	if d := time.Until(sess.ExpiresAt); d < store.NativeSessionIdleTTL-time.Hour || d > store.NativeSessionIdleTTL {
		t.Fatalf("idle expiry in %v", d)
	}

	for name, tc := range map[string]struct {
		fresh bool
		amr   []string
		at    time.Time
	}{
		"recovery code":          {true, []string{"pwd", "urn:kysignon:amr:recovery"}, now},
		"password only":          {true, nil, now},
		"not a fresh flow":       {false, []string{"pwd", "otp", "mfa"}, now},
		"auth_time before start": {true, []string{"pwd", "otp", "mfa"}, now.Add(-time.Hour)},
	} {
		st := h.start(tc.fresh)
		h.signIn(st, "member", tc.amr, tc.at)
		got := decodeNative(t, h.exchange(st, st.verifier, st.pk))
		sess, err := h.st.Sessions().GetSession(t.Context(), crypto.SHA256Hex([]byte(got.Token)))
		if got.FreshMFA || err != nil || sess.MFAAt != nil {
			t.Errorf("%s recorded fresh MFA: %+v", name, got)
		}
	}
	if w := h.do("POST", "/api/sso/kysignon/native/exchange", map[string]any{"code": "x", "state": st.state, "code_verifier": st.verifier, "keyring_pk": st.pk},
		http.Header{"Origin": {"https://evil.test"}}); w.Code != http.StatusForbidden {
		t.Fatalf("a browser exchanged: %d", w.Code)
	}
}

// A native session authenticates by bearer token, claims its keyring binding without a cookie,
// and after it ends tells the app whether it was revoked or expired.
func TestNativeSessionLifecycle(t *testing.T) {
	h := newNativeHarness(t)
	st := h.start(false)
	h.signIn(st, "member", []string{"pwd", "otp", "mfa"}, time.Now())
	got := decodeNative(t, h.exchange(st, st.verifier, st.pk))
	if w := h.do("GET", "/api/auth/session", nil, bearer(got.Token)); w.Code != 200 || !strings.Contains(w.Body.String(), got.ProofBinding) {
		t.Fatalf("session with the bearer token: %d %s", w.Code, w.Body.String())
	}
	// A bearer token alone never writes: every native mutation needs a device proof.
	for _, route := range []string{"PUT /api/e2ee/v1/calendars/c1/objects/o1", "POST /api/e2ee/v1/calendars", "DELETE /api/e2ee/v1/accounts/me/inbox/i1"} {
		method, path, _ := strings.Cut(route, " ")
		if w := h.do(method, path, map[string]any{}, bearer(got.Token)); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "verified_device_required") {
			t.Errorf("%s without a proof: %d %s", route, w.Code, w.Body.String())
		}
	}
	claim := h.do("POST", "/api/auth/sso/keyring-binding", nil, bearer(got.Token))
	var binding struct {
		KeyringPK string `json:"public_key"`
	}
	if claim.Code != 200 || json.Unmarshal(claim.Body.Bytes(), &binding) != nil {
		t.Fatalf("bearer keyring binding: %d %s", claim.Code, claim.Body.String())
	}
	if !strings.Contains(claim.Body.String(), st.pk) {
		t.Fatalf("binding for another key: %s", claim.Body.String())
	}

	if err := h.st.Sessions().DeleteSession(t.Context(), crypto.SHA256Hex([]byte(got.Token))); err != nil {
		t.Fatal(err)
	}
	w := h.do("GET", "/api/auth/session", nil, bearer(got.Token))
	if w.Code != 401 || !strings.Contains(w.Body.String(), `"session_revoked"`) {
		t.Fatalf("revoked session: %d %s", w.Code, w.Body.String())
	}

	st = h.start(false)
	h.signIn(st, "member", []string{"pwd", "otp", "mfa"}, time.Now())
	got = decodeNative(t, h.exchange(st, st.verifier, st.pk))
	h.s.sessions.Now = func() time.Time { return time.Now().Add(store.NativeSessionIdleTTL + time.Hour) }
	defer func() { h.s.sessions.Now = nil }()
	w = h.do("GET", "/api/auth/session", nil, bearer(got.Token))
	if w.Code != 401 || !strings.Contains(w.Body.String(), `"session_expired"`) {
		t.Fatalf("expired session: %d %s", w.Code, w.Body.String())
	}
	if w := h.do("GET", "/api/auth/session", nil, bearer(crypto.RandomHex(32))); w.Code != 401 ||
		strings.Contains(w.Body.String(), "session_revoked") || strings.Contains(w.Body.String(), "session_expired") {
		t.Fatalf("unknown token: %d %s", w.Code, w.Body.String())
	}
}

// The App Link fallback never reads the code or mints a session; assetlinks.json is served as
// configured.
func TestAndroidCallbackFallbackAndAssetLinks(t *testing.T) {
	h := newNativeHarness(t)
	w := h.do("GET", androidCallbackPath+"?code=secret-code&state=s", nil, nil)
	if w.Code != 200 || len(w.Result().Cookies()) != 0 || strings.Contains(w.Body.String(), "secret-code") ||
		w.Header().Get("Content-Security-Policy") != androidFallbackCSP || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("fallback: %d %v", w.Code, w.Header())
	}
	w = h.do("GET", androidAssetLinksPath, nil, nil)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || !strings.Contains(w.Body.String(), "org.kysecurity.calendar") {
		t.Fatalf("assetlinks: %d %s", w.Code, w.Body.String())
	}
	h.s.config.Server.AndroidAssetLinks = ""
	if w := h.do("GET", androidAssetLinksPath, nil, nil); w.Code != 404 {
		t.Fatalf("unconfigured assetlinks: %d", w.Code)
	}
}
