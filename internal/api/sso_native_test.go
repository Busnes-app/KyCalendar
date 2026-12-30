package api

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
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
	if a := auditDetails(t, h.s, "sso.native_login"); len(a) != 1 {
		t.Fatalf("native sign-in audits: %v", a)
	}
	sess, err := h.st.Sessions().GetSession(t.Context(), crypto.SHA256Hex([]byte(got.Token)))
	if err != nil || !sess.Native || sess.MFAAt == nil || sess.MFAAt.Unix() != now.Unix() {
		t.Fatalf("session: %+v %v", sess, err)
	}
	// Native caps (design C-1: 30 days hard, 14 days idle), not the hosted browser ceiling.
	const day = 24 * time.Hour
	if d := time.Until(sess.HardExpiresAt); d < 30*day-time.Hour || d > 30*day {
		t.Fatalf("hard expiry in %v", d)
	}
	if d := time.Until(sess.ExpiresAt); d < 14*day-time.Hour || d > 14*day {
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
		KeyringPK string `json:"keyring_pk"`
	}
	if claim.Code != 200 || json.Unmarshal(claim.Body.Bytes(), &binding) != nil || binding.KeyringPK != st.pk {
		t.Fatalf("bearer keyring binding: %d %s", claim.Code, claim.Body.String())
	}

	if err := h.st.Sessions().DeleteSession(t.Context(), crypto.SHA256Hex([]byte(got.Token))); err != nil {
		t.Fatal(err)
	}
	w := h.do("GET", "/api/auth/session", nil, bearer(got.Token))
	if w.Code != 401 || !strings.Contains(w.Body.String(), `"session_revoked"`) {
		t.Fatalf("revoked session: %d %s", w.Code, w.Body.String())
	}

	// Idle: use within 14 days slides the window; 14 idle days end the session.
	const day = 24 * time.Hour
	start := time.Now()
	clock := start
	h.s.sessions.Now = func() time.Time { return clock }
	defer func() { h.s.sessions.Now = nil }()
	st = h.start(false)
	h.signIn(st, "member", []string{"pwd", "otp", "mfa"}, start)
	got = decodeNative(t, h.exchange(st, st.verifier, st.pk))
	hash := crypto.SHA256Hex([]byte(got.Token))
	for _, at := range []time.Duration{13 * day, 26 * day, 30*day - time.Hour} {
		clock = start.Add(at)
		if w := h.do("GET", "/api/auth/session", nil, bearer(got.Token)); w.Code != 200 {
			t.Fatalf("used after %v: %d %s", at, w.Code, w.Body.String())
		}
		// Each use slides the idle deadline to 14 days on, never past the 30-day hard cap.
		sess, err := h.st.Sessions().GetSession(t.Context(), hash)
		want := clock.Add(14 * day)
		if hard := start.Add(30 * day); want.After(hard) {
			want = hard
		}
		if err != nil || sess.ExpiresAt.Sub(want).Abs() > time.Minute {
			t.Fatalf("after %v the idle deadline is %v, want %v (%v)", at, sess.ExpiresAt, want, err)
		}
	}
	// Hard: still within 14 idle days of the last use, but past 30 days from sign-in.
	clock = start.Add(30*day + time.Hour)
	if w := h.do("GET", "/api/auth/session", nil, bearer(got.Token)); w.Code != 401 || !strings.Contains(w.Body.String(), `"session_expired"`) {
		t.Fatalf("past the hard cap: %d %s", w.Code, w.Body.String())
	}
	clock = start
	st = h.start(false)
	h.signIn(st, "member", []string{"pwd", "otp", "mfa"}, start)
	got = decodeNative(t, h.exchange(st, st.verifier, st.pk))
	clock = start.Add(14*day + time.Hour)
	w = h.do("GET", "/api/auth/session", nil, bearer(got.Token))
	if w.Code != 401 || !strings.Contains(w.Body.String(), `"session_expired"`) {
		t.Fatalf("idle 14 days: %d %s", w.Code, w.Body.String())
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

// No address, and nothing derived from one, reaches the database from the native routes: the
// flow row holds hashes and times only, and the routes' rate limits never use the shared
// database windows (hosted IP privacy).
func TestNativeRoutesStoreNoAddress(t *testing.T) {
	h := newNativeHarness(t)
	st := h.start(false)
	h.signIn(st, "member", []string{"pwd", "otp", "mfa"}, time.Now())
	decodeNative(t, h.exchange(st, st.verifier, st.pk))
	h.start(false)
	driver := "sqlite"
	if h.s.config.Database.Driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, h.s.config.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT * FROM native_signin_flows`)
	if err != nil {
		t.Fatal(err)
	}
	cols, _ := rows.Columns()
	want := []string{"state_hash", "nonce", "code_challenge", "keyring_pk_hash", "fresh", "created_ms", "expires_ms"}
	if strings.Join(cols, ",") != strings.Join(want, ",") {
		t.Fatalf("native_signin_flows columns %v", cols)
	}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			if str, ok := v.(string); ok && strings.Contains(str, "192.0.2") {
				t.Fatalf("%s holds an address: %q", cols[i], str)
			}
		}
	}
	rows.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM security_windows WHERE key LIKE '%sso-native%' OR key LIKE '%192.0.2%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("native rate limits reached the shared windows: %d %v", n, err)
	}
	// A refused sign-in (no organisation) is audited, without an address either.
	st = h.start(false)
	h.signIn(st, "orgless", []string{"pwd", "otp", "mfa"}, time.Now())
	delete(h.idp.extra, "org_id")
	delete(h.idp.extra, "keyring_handoff")
	if w := h.exchange(st, st.verifier, st.pk); w.Code != http.StatusForbidden {
		t.Fatalf("orgless sign-in: %d %s", w.Code, w.Body.String())
	}
	var audits int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_records WHERE action IN ('sso.native_login', 'auth.sso_refused')`).Scan(&audits); err != nil || audits < 2 {
		t.Fatalf("native audits: %d %v", audits, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_records WHERE action IN ('sso.native_login', 'auth.sso_refused') AND ip_address <> ''`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("native audits hold an address hash: %d %v", n, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE native AND (ip_address <> '' OR user_agent <> '')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("native sessions hold an address: %d %v", n, err)
	}
}

// The per-address quota counts in memory under rotating iphash tokens: 100 starts per address
// (or IPv6 /64), 500 per IPv4 /24, 400 per IPv6 /56 and 1000 per /48; expired starts free their
// places, a refunded start doesn't count, and no key names the address.
func TestNativeQuota(t *testing.T) {
	h := newNativeHarness(t)
	s := h.s
	now := time.Now()
	exp := now.Add(store.NativeFlowTTL)
	keys, limits, v6 := s.nativeQuotaKeys("192.0.2.7")
	if limits != [3]int{100, 500, 500} || v6 {
		t.Fatalf("IPv4 limits %v", limits)
	}
	for _, k := range keys {
		if strings.Contains(k, "192.0.2") || !strings.Contains(k, "iph_") {
			t.Fatalf("quota key %q", k)
		}
	}
	if _, l6, is6 := s.nativeQuotaKeys("2001:db8::1"); l6 != [3]int{100, 400, 1000} || !is6 {
		t.Fatalf("IPv6 limits %v", l6)
	}
	n := 0
	start := func(q *nativeQuota, ip string, at time.Time) (func(), bool) {
		n++
		k, l, six := s.nativeQuotaKeys(ip)
		return q.admit(fmt.Sprintf("h%d", n), k, l, six, at, at.Add(store.NativeFlowTTL))
	}
	q := &nativeQuota{}
	var last func()
	for i := range 100 {
		release, ok := start(q, "192.0.2.7", now)
		if !ok {
			t.Fatalf("flow %d refused", i)
		}
		last = release
	}
	if _, ok := start(q, "192.0.2.7", now); ok {
		t.Fatal("the 101st flow from one address was admitted")
	}
	last()
	if _, ok := start(q, "192.0.2.7", now); !ok {
		t.Fatal("a refunded start still counted")
	}
	if _, ok := start(q, "192.0.2.7", exp.Add(time.Second)); !ok {
		t.Fatal("expired flows did not free their places")
	}
	q = &nativeQuota{}
	for i := range 500 {
		if _, ok := start(q, fmt.Sprintf("198.51.100.%d", i%100+1), now); !ok {
			t.Fatalf("aggregate flow %d refused", i)
		}
	}
	if _, ok := start(q, "198.51.100.200", now); ok {
		t.Fatal("the 501st flow in one /24 was admitted")
	}
	if _, ok := start(q, "203.0.113.9", now); !ok {
		t.Fatal("another /24 was refused")
	}
	q = &nativeQuota{}
	for i := range 400 {
		if _, ok := start(q, fmt.Sprintf("2001:db8:0:%x::1", i%200), now); !ok {
			t.Fatalf("IPv6 flow %d refused", i)
		}
	}
	if _, ok := start(q, "2001:db8:0:ff::2", now); ok {
		t.Fatal("the 401st flow in one /56 was admitted")
	}
}

// At the cell cap, the flows offered for eviction are only those of prefixes over their fair
// share and at least a minute old, most crowded first and oldest first: a lone sign-in waiting
// on MFA is never offered.
func TestNativeQuotaVictims(t *testing.T) {
	h := newNativeHarness(t)
	now := time.Now()
	old := now.Add(-5 * time.Minute)
	q := &nativeQuota{}
	add := func(hash, ip string, at time.Time) {
		k, l, v6 := h.s.nativeQuotaKeys(ip)
		if _, ok := q.admit(hash, k, l, v6, at, at.Add(store.NativeFlowTTL)); !ok {
			t.Fatalf("%s refused", hash)
		}
	}
	add("genuine", "203.0.113.5", old) // one person, signing in
	add("flood-3", "192.0.2.9", old.Add(2*time.Second))
	add("flood-1", "192.0.2.9", old)
	add("flood-2", "192.0.2.9", old.Add(time.Second))
	add("flood-new", "192.0.2.9", now) // too young to evict
	k, _, v6 := h.s.nativeQuotaKeys("198.51.100.1")
	if !q.underFair(k, v6) {
		t.Fatal("a new address isn't under its fair share")
	}
	if k, _, v6 := h.s.nativeQuotaKeys("192.0.2.9"); q.underFair(k, v6) {
		t.Fatal("the flooding address is under its fair share")
	}
	got := q.victims(now, store.NativeFlowMinEvictAge)
	if strings.Join(got, ",") != "flood-1,flood-2,flood-3" {
		t.Fatalf("victims %v", got)
	}
	q.evicted("flood-1")
	if got := q.victims(now, store.NativeFlowMinEvictAge); strings.Join(got, ",") != "flood-2,flood-3" {
		t.Fatalf("an evicted flow was offered again: %v", got)
	}
}

// A full tracker forgets the oldest flow of its most crowded prefix rather than refusing every
// start on the replica.
func TestNativeQuotaShedsInsteadOfBlocking(t *testing.T) {
	h := newNativeHarness(t)
	defer func(n int) { nativeQuotaFlows = n }(nativeQuotaFlows)
	nativeQuotaFlows = 10
	now := time.Now()
	q := &nativeQuota{}
	for i := range 10 {
		k, l, v6 := h.s.nativeQuotaKeys("192.0.2.9")
		if _, ok := q.admit(fmt.Sprintf("flood-%d", i), k, l, v6, now, now.Add(store.NativeFlowTTL)); !ok {
			t.Fatalf("flood %d refused", i)
		}
	}
	k, l, v6 := h.s.nativeQuotaKeys("203.0.113.5")
	if _, ok := q.admit("genuine", k, l, v6, now, now.Add(store.NativeFlowTTL)); !ok {
		t.Fatal("a full tracker refused a new address")
	}
	if len(q.flows) != 10 || q.flows["flood-0"] != nil || q.flows["genuine"] == nil {
		t.Fatalf("shed the wrong flow: %d flows, flood-0 kept %v", len(q.flows), q.flows["flood-0"] != nil)
	}
}

// A native bearer token alone writes nothing: every unsafe route outside sign-out, the
// keyring-binding claim and the proof-checked E2EE API refuses it (Android design §5.1).
func TestNativeTokenWritesNothingWithoutAProof(t *testing.T) {
	h := newNativeHarness(t)
	st := h.start(false)
	h.signIn(st, "member", []string{"pwd", "otp", "mfa"}, time.Now())
	token := decodeNative(t, h.exchange(st, st.verifier, st.pk)).Token
	allowed := map[string]bool{"/api/auth/logout": true, "/api/auth/sso/keyring-binding": true,
		// Method-less read-only routes: the public settings and the app shell answer any method
		// with what a GET returns, writing nothing.
		"/api/settings": true, "/": true, "/api/auth/me": true}
	for _, pattern := range h.s.patterns {
		method, path, found := strings.Cut(pattern, " ")
		if !found {
			method, path = "POST", pattern
		}
		if !isUnsafeMethod(method) || allowed[path] {
			continue
		}
		path = regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(path, "x")
		w := h.do(method, path, map[string]any{}, bearer(token))
		if w.Code >= 200 && w.Code < 300 {
			t.Errorf("%s %s accepted a native token without a proof: %d", method, path, w.Code)
			continue
		}
		// A route that wants a session answers the native token with the refusal itself, not
		// with some later validation error; a public route answers it as it answers anyone.
		anon := h.do(method, path, map[string]any{}, nil)
		want := "verified_device_required"
		if pattern == "POST /api/e2ee/v1/accounts/me/phone-writer" {
			// Its proof is in its body (TestPhoneWriterRegistrationIsRefused); this account has no signer yet to give one.
			want = "enrollment_required"
		}
		if anon.Code == http.StatusUnauthorized && (w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), want)) {
			t.Errorf("%s %s: %d %s, want 403 %s", method, path, w.Code, w.Body.String(), want)
		}
	}
	// The routes a stolen token would want, refused as such rather than by validation.
	for _, route := range []string{"POST /api/booking-types", "PUT /api/booking-types/x", "DELETE /api/booking-types/x",
		"POST /api/booking-types/x/rotate", "PUT /api/presence/me", "POST /api/suite/chat", "POST /api/presence",
		"PUT /api/e2ee/v1/calendars/c1/objects/o1"} {
		method, path, _ := strings.Cut(route, " ")
		if w := h.do(method, path, map[string]any{}, bearer(token)); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "verified_device_required") {
			t.Errorf("%s: %d %s", route, w.Code, w.Body.String())
		}
	}
	if w := h.do("POST", "/api/auth/logout", nil, bearer(token)); w.Code >= 400 {
		t.Fatalf("sign-out refused: %d %s", w.Code, w.Body.String())
	}
}

// The staff org gets no native session, and no account is written for it. (Administrators
// outside the staff org can't arise through hosted sign-in; TestNativeMember holds that rule.)
func TestNativeExchangeRefusesStaffOrg(t *testing.T) {
	h := newNativeHarness(t)
	refused := func(name string, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 || strings.Contains(w.Body.String(), `"token"`) {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	// A staff-org account with no admin role: the org alone refuses it.
	st := h.start(false)
	h.signIn(st, "staffer", []string{"pwd", "otp", "mfa"}, time.Now())
	h.idp.extra["org_id"] = "org-staff"
	h.idp.extra["keyring_handoff"] = map[string]any{"org_id": "org-staff", "delivered": false, "key_version": 1}
	refused("staff org", h.exchange(st, st.verifier, st.pk))
	// Refused before any account write.
	if _, err := h.st.Users().GetUserBySSO(t.Context(), "kysignon", "staffer"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the refused staff sign-in provisioned an account: %v", err)
	}
}

func TestNativeMember(t *testing.T) {
	member := &store.User{Role: "user", OrgID: "org-a"}
	if !nativeMember(member, "org-a", "org-staff") {
		t.Fatal("a member was refused")
	}
	for name, tc := range map[string]struct {
		u   *store.User
		org string
	}{
		"administrator": {&store.User{Role: "admin", OrgID: "org-a"}, "org-a"},
		"staff token":   {member, "org-staff"},
		"staff account": {&store.User{Role: "user", OrgID: "org-staff"}, "org-a"},
	} {
		if nativeMember(tc.u, tc.org, "org-staff") {
			t.Errorf("%s admitted", name)
		}
	}
}

// A sign-in for an export only never becomes an app's session, which could do more.
func TestNativeExchangeRefusesExportOnly(t *testing.T) {
	h := newNativeHarness(t)
	st := h.start(false)
	h.signIn(st, "alice", nil, time.Now())
	h.idp.extra["export_only"] = true
	if w := h.exchange(st, st.verifier, st.pk); w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "token") {
		t.Fatalf("export_only: %d %s", w.Code, w.Body)
	}
}

// A refused code answers like KyMessages (400 code_expired) so the app's copied code restarts;
// any other exchange failure is a plain 401.
func TestNativeExchangeCodeExpired(t *testing.T) {
	h := newNativeHarness(t)
	for _, tc := range []struct {
		oauthErr string
		status   int
		expired  bool
	}{{"invalid_grant", http.StatusBadRequest, true}, {"server_error", http.StatusUnauthorized, false}} {
		st := h.start(false)
		h.signIn(st, "member", []string{"pwd", "otp", "mfa"}, time.Now())
		h.idp.tokenError = tc.oauthErr
		w := h.exchange(st, st.verifier, st.pk)
		h.idp.tokenError = ""
		if w.Code != tc.status || strings.Contains(w.Body.String(), `"code_expired"`) != tc.expired {
			t.Fatalf("%s: %d %s", tc.oauthErr, w.Code, w.Body.String())
		}
	}
}

// A provider's error text (which can quote personal data) never reaches the logs.
func TestNativeExchangeLogsNoProviderText(t *testing.T) {
	h := newNativeHarness(t)
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	for _, oauthErr := range []string{"server_error", "invalid_grant"} {
		st := h.start(false)
		h.signIn(st, "member", []string{"pwd", "otp", "mfa"}, time.Now())
		h.idp.tokenError = oauthErr
		h.exchange(st, st.verifier, st.pk)
		h.idp.tokenError = ""
	}
	if strings.Contains(buf.String(), "MARKER-PII") || strings.Contains(buf.String(), "alice@example.test") {
		t.Fatalf("provider text logged: %s", buf.String())
	}
}

// A start whose flow can't be stored (here, the cell-wide cap with nothing old enough to evict)
// is refunded: it doesn't count against the address.
func TestNativeStartRefundsAnUnstoredFlow(t *testing.T) {
	h := newNativeHarness(t)
	defer store.SetMaxNativeFlowsForTest(0)()
	w := h.do("POST", "/api/sso/kysignon/native/start", map[string]any{
		"keyring_pk": keyringKey(t), "code_challenge": s256Challenge(strings.Repeat("v", 43)), "code_challenge_method": "S256"}, nil)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("start at a full cap: %d %s", w.Code, w.Body.String())
	}
	h.s.nativeQuota.mu.Lock()
	flows := len(h.s.nativeQuota.flows)
	h.s.nativeQuota.mu.Unlock()
	if flows != 0 {
		t.Fatalf("an unstored start still counts: %d flows", flows)
	}
}

// While org-a's state is unknown (its last answer older than store.OrgFresh, or a restore not yet
// answered), sign-in waits: the native exchange and the sign-in callback answer 503, not that
// the org is inactive, and no account is written. A fresh answer lets the same person in.
func TestSignInWaitsWhileTheOrgIsUnknown(t *testing.T) {
	h := newNativeHarness(t)
	for _, stale := range []string{
		fmt.Sprintf(`UPDATE orgs SET seen_at = seen_at - %d WHERE id = 'org-a'`, int(store.OrgFresh.Seconds())+1),
		`UPDATE orgs SET status = 'stale' WHERE id = 'org-a'`,
	} {
		if _, err := rawSQL(t, h.s).Exec(stale); err != nil {
			t.Fatal(err)
		}
		st := h.start(false)
		h.signIn(st, "nina", nil, time.Now())
		if w := h.exchange(st, st.verifier, st.pk); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || strings.Contains(w.Body.String(), `"token"`) {
			t.Errorf("%s: native exchange %d %s", stale, w.Code, w.Body.String())
		}
		h.idp.extra, h.idp.roles = map[string]any{"aud": "kycalendar", "org_id": "org-a"}, nil
		if w := ssoLogin(t, h.s, h.idp, "nina", "sid-nina"); w.Code != http.StatusServiceUnavailable || ssoSession(w) != nil {
			t.Errorf("%s: sign-in callback %d %s", stale, w.Code, w.Body.String())
		}
		if _, err := h.st.Users().GetUserBySSO(t.Context(), "kysignon", "nina"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s: a waiting sign-in provisioned an account: %v", stale, err)
		}
		if _, err := rawSQL(t, h.s).Exec(fmt.Sprintf(`UPDATE orgs SET status = 'active', seen_at = %d WHERE id = 'org-a'`, time.Now().Unix())); err != nil {
			t.Fatal(err)
		}
	}
	st := h.start(false)
	h.signIn(st, "nina", nil, time.Now())
	decodeNative(t, h.exchange(st, st.verifier, st.pk))
}

// An app's sign-in is refused as a browser's is when its ID token is from before a final removal, although
// the account is active again; a token from after it signs in.
func TestNativeSignInFromBeforeARemoval(t *testing.T) {
	h := newNativeHarness(t)
	ctx := t.Context()
	signIn := func() *httptest.ResponseRecorder {
		st := h.start(false)
		h.signIn(st, "alice", nil, time.Now())
		return h.exchange(st, st.verifier, st.pk)
	}
	decodeNative(t, signIn())
	alice, err := h.st.Users().GetUserBySSO(ctx, "kysignon", "alice")
	if err != nil {
		t.Fatal(err)
	}
	removed := time.Now()
	h.idp.onToken = func() {
		h.idp.onToken = nil
		if err := h.st.Users().BoundTo(alice.SSOIssuer).EndSSOUser(ctx, alice.ID, store.DirectoryOrder{Revision: 1 << 50, Signed: removed, Final: true}); err != nil {
			t.Error(err)
		}
		if err := h.st.Users().UpdateUser(ctx, alice); err != nil {
			t.Error(err)
		}
	}
	h.idp.iat = removed
	if w := signIn(); w.Code != http.StatusUnauthorized {
		t.Fatalf("a token from before the removal: %d %s", w.Code, w.Body)
	}
	h.idp.iat = removed.Add(time.Second)
	decodeNative(t, signIn())
}
