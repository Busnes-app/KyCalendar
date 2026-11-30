package api

import (
	"crypto/fips140"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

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
	idp.suite = func(w http.ResponseWriter, r *http.Request) {
		id, secret, ok := r.BasicAuth()
		if !ok || id != "kc" || secret != "directory-key" || r.URL.RawQuery != "" || r.Method != "GET" {
			t.Error("directory call did not use only the configured client credentials")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"domains":["suite.example"]}`)
	}
	p := sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kc", "directory-key", idp.Client())
	s.signin.Store(p)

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
	if w := post("alice@other.example"); w.Code != http.StatusOK || w.Body.String() != "{\"method\":\"password\"}\n" {
		t.Fatalf("non-SSO domain: %d %s", w.Code, w.Body.String())
	}
	login := httptest.NewRecorder()
	q := url.Values{"return_to": {"/"}, "login_hint": {"alice+work@suite.example"}}
	s.ServeHTTP(login, httptest.NewRequest("GET", "/api/sso/kysignon/login?"+q.Encode(), nil))
	u, err := url.Parse(login.Header().Get("Location"))
	if err != nil || login.Code != http.StatusFound || u.Query().Get("login_hint") != q.Get("login_hint") {
		t.Fatalf("missing OAuth login_hint: %d %v (%v)", login.Code, u, err)
	}

	for range 17 {
		if w := post("alice@suite.example"); w.Code != http.StatusOK {
			t.Fatalf("within sign-in-route rate budget: %d %s", w.Code, w.Body.String())
		}
	}
	if w := post("alice@suite.example"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("sign-in-route rate limit: %d", w.Code)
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
