package api

import (
	"context"
	"crypto/fips140"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

func TestWebSSOReturn(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active"})
	idp.extra = map[string]any{"org_id": "org-a"}
	settings := httptest.NewRecorder()
	s.ServeHTTP(settings, httptest.NewRequest("GET", "/api/settings", nil))
	if !strings.Contains(settings.Body.String(), `"sso_required":true`) {
		t.Fatalf("missing hosted sign-in setting: %s", settings.Body.String())
	}

	for _, tc := range []struct{ name, target, want string }{
		{"deep link", "/?view=week#/tasks", "/?view=week#/tasks"},
		{"off site", "https://outside.example/tasks", "/"},
		{"network path", "//outside.example/tasks", "/"},
		{"not an app page", "/api/sso/kysignon/login", "/"},
		{"normalized API path", "/calendar/../api/settings", "/"},
		{"sign-in page", "/login", "/"},
		{"too large for nonce cookie", "/" + strings.Repeat("a", 1024), "/"},
		{"encoded query and fragment", "/calendar?q=next%20week#tasks", "/calendar?q=next%20week#tasks"},
		{"encoded path separator", "/calendar%2Fday", "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := "/api/sso/kysignon/login?" + url.Values{"return_to": {tc.target}}.Encode()
			login := httptest.NewRecorder()
			s.ServeHTTP(login, httptest.NewRequest("GET", start, nil))
			u, err := url.Parse(login.Header().Get("Location"))
			if err != nil || login.Code != http.StatusFound || u.Path != "/authorize" {
				t.Fatalf("did not reach OIDC: %d %s (%v)", login.Code, login.Body.String(), err)
			}
			idp.nonce, idp.sub = u.Query().Get("nonce"), "alice"
			cb := httptest.NewRequest("GET", "/api/sso/kysignon/callback?code=c&state="+u.Query().Get("state"), nil)
			for _, c := range login.Result().Cookies() {
				cb.AddCookie(c)
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, cb)
			if w.Code != http.StatusFound || w.Header().Get("Location") != tc.want || ssoSession(w) == nil {
				t.Fatalf("callback: %d %q %s (want redirect to %q with a session)", w.Code, w.Header().Get("Location"), w.Body.String(), tc.want)
			}
		})
	}
}

func TestWebSSOStopsAndRetries(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", nil)
	const start = "/api/sso/kysignon/login?return_to=%2F%23%2Ftasks"
	get := func(path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		for _, c := range cookies {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	assertError := func(w *httptest.ResponseRecorder, returnTo string) {
		t.Helper()
		u, err := url.Parse(w.Header().Get("Location"))
		if err != nil || w.Code != http.StatusFound || u.Path != "/login" || u.Query().Get("sso_error") != "1" || u.Query().Get("return_to") != returnTo || ssoSession(w) != nil {
			t.Fatalf("expected sign-in error without session: %d %s (%v)", w.Code, w.Header().Get("Location"), err)
		}
	}
	first := get(start)
	u, err := url.Parse(first.Header().Get("Location"))
	if err != nil || u.Path != "/authorize" || u.Query().Get("state") == "" {
		t.Fatalf("expected first OIDC attempt: %v %v", u, err)
	}
	cookies := first.Result().Cookies()
	assertError(get(start, cookies...), "/#/tasks")
	var marker *http.Cookie
	for _, c := range cookies {
		if c.Name == webSSOCookie {
			marker = c
		}
	}
	if marker == nil || !strings.HasPrefix(marker.Name, "__Host-") || !marker.Secure || !marker.HttpOnly || marker.Path != "/" || marker.SameSite != http.SameSiteLaxMode || marker.MaxAge != 60 {
		t.Errorf("unexpected loop marker: %v", marker)
	}
	assertError(get(start, &http.Cookie{Name: webSSOCookie, Value: "invalid"}), "/#/tasks")
	assertError(get("/api/sso/kysignon/callback?error=access_denied&state="+u.Query().Get("state"), cookies...), "/#/tasks")
	assertError(get("/api/sso/kysignon/callback?error=access_denied", cookies...), "/")
	assertError(get("/api/sso/kysignon/callback?error=access_denied&state="+u.Query().Get("state")), "/")
	if w := get(start+"&retry=1", cookies...); w.Code != http.StatusFound || !strings.HasPrefix(w.Header().Get("Location"), idp.URL+"/authorize?") {
		t.Fatalf("explicit retry did not reach OIDC: %d %s", w.Code, w.Header().Get("Location"))
	}
}

type noSignInRouteUsers struct{ store.Store }

func (noSignInRouteUsers) Users() store.UserStore { panic("sign-in routing must not read accounts") }

func TestEmailFirstSignInRoutesByDomain(t *testing.T) {
	s, _ := davInternalServer(t)
	idp := newSigningIdP(t)
	var lookups atomic.Int32
	idp.suite = func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		id, secret, ok := r.BasicAuth()
		if !ok || id != "kc" || secret != "directory-key" || r.URL.RawQuery != "" || r.Method != "GET" {
			t.Error("directory call did not use only the configured client credentials")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"domains":["suite.example","xn--bcher-kva.example"]}`)
	}
	p := sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kc", "directory-key", idp.Client())
	s.signin.Store(p)
	settings := httptest.NewRecorder()
	s.ServeHTTP(settings, httptest.NewRequest("GET", "/api/settings", nil))
	if settings.Code != http.StatusOK || strings.Contains(settings.Body.String(), `"signin_email_first":false`) {
		t.Fatalf("directory domains should enable email-first: %d %s", settings.Code, settings.Body.String())
	}

	createUsers(t, s, &store.User{ID: "usr_alice", Username: "alice", Email: "alice@suite.example", Role: "user", Status: "active", SSOProvider: "local"})
	s.store = noSignInRouteUsers{s.store}
	post := func(email string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("POST", "/api/auth/signin-route", strings.NewReader(fmt.Sprintf(`{"email":%q}`, email))))
		return w
	}
	browser := httptest.NewRequest("POST", "/api/auth/signin-route", strings.NewReader(`{"email":"alice@suite.example"}`))
	browser.Header.Set("Sec-Fetch-Site", "same-origin")
	csrf := httptest.NewRecorder()
	s.ServeHTTP(csrf, browser)
	if csrf.Code != http.StatusForbidden {
		t.Fatalf("browser route accepted without pre-session CSRF: %d", csrf.Code)
	}
	first := post("alice@SUITE.example")
	unknown := post("never-provisioned@suite.example")
	if first.Code != http.StatusOK || first.Body.String() != "{\"method\":\"sso\"}\n" || unknown.Code != first.Code || unknown.Body.String() != first.Body.String() {
		t.Fatalf("same-domain routing: %d %s vs %d %s", first.Code, first.Body.String(), unknown.Code, unknown.Body.String())
	}
	if w := post("alice@sub.suite.example"); w.Code != http.StatusOK || w.Body.String() != "{\"method\":\"password\"}\n" {
		t.Fatalf("non-SSO domain: %d %s", w.Code, w.Body.String())
	}
	if w := post("alice@BÜCHER.example."); w.Code != http.StatusOK || w.Body.String() != first.Body.String() {
		t.Errorf("normalized directory domain: %d %s", w.Code, w.Body.String())
	}
	for _, tc := range []struct{ hint, want string }{
		{"alice+work@suite.example", "alice+work@suite.example"},
		{"alice@BÜCHER.example.", "alice@BÜCHER.example."},
		{strings.Repeat("a", 255), ""},
	} {
		login := httptest.NewRecorder()
		q := url.Values{"return_to": {"/"}, "login_hint": {tc.hint}}
		s.ServeHTTP(login, httptest.NewRequest("GET", "/api/sso/kysignon/login?"+q.Encode(), nil))
		u, err := url.Parse(login.Header().Get("Location"))
		if err != nil || login.Code != http.StatusFound || u.Path != "/authorize" || u.Query().Get("login_hint") != tc.want {
			t.Errorf("unexpected OAuth login_hint: %d %v (%v)", login.Code, u, err)
		}
	}

	// An office behind one address: the four routes above plus the rest of the
	// KY_RATE_LIMIT_SSO_START_PER_MINUTE default (300) pass; the next is refused.
	routed := 4
	for routed < 1000 {
		w := post("alice@suite.example")
		if w.Code == http.StatusTooManyRequests {
			break
		}
		if w.Code != http.StatusOK {
			t.Fatalf("within sign-in-route rate budget: %d %s", w.Code, w.Body.String())
		}
		routed++
	}
	if routed != config.DefaultSSOStartPerMinute {
		t.Fatalf("sign-in-route admitted %d from one address, want %d", routed, config.DefaultSSOStartPerMinute)
	}
	// Password sign-in keeps its own 20-a-minute per-address window.
	if w := httptest.NewRecorder(); true {
		s.ServeHTTP(w, httptest.NewRequest("POST", "/api/auth/login", strings.NewReader(`{"username":"nobody","password":"wrong-password"}`)))
		if w.Code == http.StatusTooManyRequests {
			t.Fatal("password sign-in shared the routing budget")
		}
	}
	if n := lookups.Load(); n != 1 {
		t.Errorf("settings and routing should share one directory read, got %d", n)
	}
}

func TestSelfHostedUpgradeKeepsManualSSO(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"older directory", "", http.StatusNotFound},
		{"no suite domains", `{"domains":[]}`, http.StatusOK},
		{"directory unavailable", "", http.StatusServiceUnavailable},
		{"malformed policy", `{"domains":null}`, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := davInternalServer(t)
			idp := newSigningIdP(t)
			idp.suite = func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}
			if _, _, err := s.bindAccounts(context.Background(), kyidentityAt(idp.URL)); err != nil {
				t.Fatal(err)
			}
			s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kc", "fixture-secret", idp.Client()))
			settings := httptest.NewRecorder()
			s.ServeHTTP(settings, httptest.NewRequest("GET", "/api/settings", nil))
			var mode struct {
				Name       string `json:"signin_name"`
				EmailFirst *bool  `json:"signin_email_first"`
			}
			if err := json.Unmarshal(settings.Body.Bytes(), &mode); err != nil || settings.Code != http.StatusOK || mode.Name != "KyIdentity" || mode.EmailFirst == nil || *mode.EmailFirst {
				t.Errorf("expected password prompt and manual SSO: %d %s", settings.Code, settings.Body.String())
			}
			route := httptest.NewRecorder()
			s.ServeHTTP(route, httptest.NewRequest("POST", "/api/auth/signin-route", strings.NewReader(`{"email":"alice@suite.example"}`)))
			if route.Code != http.StatusOK || route.Body.String() != "{\"method\":\"password\"}\n" {
				t.Errorf("an open email-first screen must also fall back: %d %s", route.Code, route.Body.String())
			}
			login := httptest.NewRecorder()
			s.ServeHTTP(login, httptest.NewRequest("GET", "/api/sso/kysignon/login?return_to=%2F", nil))
			u, err := url.Parse(login.Header().Get("Location"))
			if err != nil || login.Code != http.StatusFound || u.Path != "/authorize" {
				t.Fatalf("manual SSO did not start: %d %s (%v)", login.Code, login.Body.String(), err)
			}
			idp.nonce, idp.sub = u.Query().Get("nonce"), "alice"
			cb := httptest.NewRequest("GET", "/api/sso/kysignon/callback?code=c&state="+u.Query().Get("state"), nil)
			for _, c := range login.Result().Cookies() {
				cb.AddCookie(c)
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, cb)
			if w.Code != http.StatusFound || w.Header().Get("Location") != "/" || ssoSession(w) == nil {
				t.Fatalf("manual SSO did not issue a session: %d %q %s", w.Code, w.Header().Get("Location"), w.Body.String())
			}
		})
	}
}

func TestLegacyHTTPProviderKeepsManualSSO(t *testing.T) {
	s, _ := davInternalServer(t)
	idp := signingIdPFixture(t, false)
	s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kc", "fixture-secret", nil))
	settings := httptest.NewRecorder()
	s.ServeHTTP(settings, httptest.NewRequest("GET", "/api/settings", nil))
	if !strings.Contains(settings.Body.String(), `"signin_name":"KyIdentity"`) || !strings.Contains(settings.Body.String(), `"signin_email_first":false`) {
		t.Fatalf("settings should leave legacy manual SSO available: %s", settings.Body.String())
	}
	route := httptest.NewRecorder()
	s.ServeHTTP(route, httptest.NewRequest("POST", "/api/auth/signin-route", strings.NewReader(`{"email":"alice@suite.example"}`)))
	if route.Code != http.StatusNotFound {
		t.Fatalf("legacy HTTP provider must not fetch domains: %d %s", route.Code, route.Body.String())
	}
	if !fips140.Enabled() {
		login := httptest.NewRecorder()
		s.ServeHTTP(login, httptest.NewRequest("GET", "/api/sso/kysignon/login?return_to=/", nil))
		if login.Code != http.StatusFound || !strings.HasPrefix(login.Header().Get("Location"), idp.URL+"/authorize?") {
			t.Fatalf("manual HTTP SSO: %d %s", login.Code, login.Header().Get("Location"))
		}
	}
}

// The sign-in routing step's office capacity leaves password sign-in alone: password login
// still answers 429 at exactly its 20th-plus-one attempt a minute from one address, whether the
// routing budget was spent first or not, and spending password attempts leaves routing its 300.
// An allowlisted office network routes on its office budget before its per-address window, and
// neither routing nor the cookie-based SSO start stores the address or its hash.
func TestSignInRouteOfficeCapacity(t *testing.T) {
	s, _ := davInternalServer(t)
	idp := newSigningIdP(t)
	idp.suite = func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"domains":["suite.example"]}`)
	}
	s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kc", "directory-key", idp.Client()))
	do := func(peer, method, target, body string) int {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.RemoteAddr = peer
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w.Code
	}
	route := func(peer string) int {
		return do(peer, "POST", "/api/auth/signin-route", `{"email":"alice@suite.example"}`)
	}
	login := func(peer string, i int) int {
		return do(peer, "POST", "/api/auth/login", fmt.Sprintf(`{"username":"nobody-%d","password":"wrong-password"}`, i))
	}
	spendRoutes := func(peer string, want int) {
		t.Helper()
		for i := range want {
			if code := route(peer); code != http.StatusOK {
				t.Fatalf("%s route %d: %d", peer, i+1, code)
			}
		}
		if code := route(peer); code != http.StatusTooManyRequests {
			t.Fatalf("%s route %d: %d, want 429", peer, want+1, code)
		}
	}
	spendLogins := func(peer string) {
		t.Helper()
		for i := range 20 {
			if code := login(peer, i); code == http.StatusTooManyRequests {
				t.Fatalf("%s password attempt %d refused under its 20", peer, i+1)
			}
		}
		if code := login(peer, 20); code != http.StatusTooManyRequests {
			t.Fatalf("%s password attempt 21: %d, want 429", peer, code)
		}
	}
	const routedFirst, loggedFirst, office = "198.51.100.40:4000", "198.51.100.41:4000", "203.0.113.5:4000"
	spendRoutes(routedFirst, config.DefaultSSOStartPerMinute)
	spendLogins(routedFirst)
	spendLogins(loggedFirst)
	spendRoutes(loggedFirst, config.DefaultSSOStartPerMinute)

	// An office network spends the shared office budget (300 a minute) first, then its own window.
	s.config.Security.RateLimitExemptNetworks = "203.0.113.0/24"
	s.exemptStored = "\x00reload"
	s.reloadExempt(t.Context())
	spendRoutes(office, officeBudget+config.DefaultSSOStartPerMinute)

	// The web SSO start keeps its state in the signed cookie.
	start := httptest.NewRequest("GET", "/api/sso/kysignon/login?return_to=%2F", nil)
	start.RemoteAddr = routedFirst
	w := httptest.NewRecorder()
	s.ServeHTTP(w, start)
	if w.Code != http.StatusFound || len(w.Result().Cookies()) == 0 {
		t.Fatalf("web SSO start: %d, %d cookies", w.Code, len(w.Result().Cookies()))
	}
	// Nothing about routing reaches the shared database windows (PostgreSQL), and the in-memory
	// routing window is keyed by the rotating hash, never the address.
	for _, peer := range []string{routedFirst, loggedFirst, office} {
		ip, _, _ := strings.Cut(peer, ":")
		if s.shared != nil {
			for _, k := range []string{ip, s.ipHasher.HashBucket(ip), s.ipHasher.Hash(ip)} {
				if hits, _, err := s.shared.AttemptHits(t.Context(), "ip:signin-route:"+k); err != nil || hits != 0 {
					t.Fatalf("shared routing window for %s: %d hits (%v)", peer, hits, err)
				}
			}
		}
		s.attemptsMu.Lock()
		for key := range s.attempts {
			if strings.HasPrefix(key, "signin-route:") && (strings.Contains(key, ip) || !strings.HasPrefix(key, "signin-route:iph_")) {
				t.Errorf("in-memory routing window %q is not keyed by the rotating hash", key)
			}
		}
		s.attemptsMu.Unlock()
	}
}
