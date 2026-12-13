package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/sso"
)

func TestHostedKeyringLoginStart(t *testing.T) {
	base, idp := multiTenantSignIn(t, "org-staff", nil)
	cfg := *base.config
	cfg.Tenancy.Multi = true
	s := NewServer(&cfg, base.store)
	t.Cleanup(s.Close)
	s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kycalendar", "", idp.Client()))
	const path = "/api/sso/kysignon/login"
	seed, err := xwing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	pk := base64.RawURLEncoding.EncodeToString(seed.Public().Bytes())
	start := func(method, route, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, route, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		for _, c := range cookies {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	if got := start("GET", path+"?keyring_pk="+pk, ""); got.Code != 400 || len(got.Result().Cookies()) != 0 {
		t.Errorf("GET with a handoff key: %d", got.Code)
	}
	for _, tc := range []struct{ key, landing string }{{"", "/"}, {"invalid", "/"}, {pk, "//outside.test"}, {pk, "/#/tasks"}, {pk, "/api/settings"}} {
		body, _ := json.Marshal(map[string]string{"keyring_pk": tc.key, "return_to": tc.landing})
		if got := start("POST", path, string(body)); got.Code != 400 || len(got.Result().Cookies()) != 0 {
			t.Errorf("invalid input: %d", got.Code)
		}
	}
	body, _ := json.Marshal(map[string]any{"keyring_pk": pk, "return_to": "/calendar", "auto": true})
	got := start("POST", path, string(body))
	var result struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
	if got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &result) != nil || got.Header().Get("Cache-Control") != "no-store" || got.Header().Get("Location") != "" {
		t.Fatalf("POST status %d, expected no-store JSON", got.Code)
	}
	target, err := url.Parse(result.AuthorizeURL)
	if err != nil || target.Query().Get("keyring_pk") != pk || !strings.HasPrefix(result.AuthorizeURL, idp.URL+"/authorize?") || target.Query().Get("code_challenge_method") != "S256" {
		t.Fatal("authorize response did not bind recipient and PKCE")
	}
	if repeated := start("POST", path, string(body), got.Result().Cookies()...); repeated.Code != http.StatusConflict {
		t.Errorf("repeated automatic start: %d", repeated.Code)
	}
}
