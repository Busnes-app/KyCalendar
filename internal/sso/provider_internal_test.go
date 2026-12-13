package sso

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/access"
)

// Only KyIdentity's roles can make an administrator: an oidc provider's roles claim is dropped.
func TestStampKeepsRolesForKyIdentityOnly(t *testing.T) {
	t.Parallel()
	ky := NewProvider(KindKyIdentity, "KyIdentity", "https://issuer.test", "kycalendar", "", nil).stamp(&IdentityClaims{Subject: "s", Roles: []string{access.AdminAppRole}})
	if !ky.CalendarKeyringClient || ky.Provider != "kysignon" || !access.IsAdmin(ky.Roles) {
		t.Fatalf("kyidentity: %+v", ky)
	}
	oidc := NewProvider(KindOIDC, "OIDC", "https://issuer.test", "kycalendar", "", nil).stamp(&IdentityClaims{Subject: "s", Roles: []string{access.AdminAppRole}})
	if oidc.CalendarKeyringClient || oidc.Provider != "oidc" || oidc.Roles != nil {
		t.Fatalf("oidc: %+v", oidc)
	}
}

type recordingTransport struct {
	mu    sync.Mutex
	paths []string
	base  http.RoundTripper
}

func (rt *recordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.paths = append(rt.paths, r.URL.Path)
	rt.mu.Unlock()
	return rt.base.RoundTrip(r)
}

// A provider built with a client sends discovery and the token exchange through it, never
// through http.DefaultClient.
func TestProviderClientCarriesDiscoveryAndExchange(t *testing.T) {
	t.Parallel()
	var idp *httptest.Server
	idp = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "a", "token_type": "Bearer"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": idp.URL, "authorization_endpoint": idp.URL + "/authorize",
			"token_endpoint": idp.URL + "/token", "jwks_uri": idp.URL + "/keys",
		})
	}))
	t.Cleanup(idp.Close)
	rt := &recordingTransport{base: idp.Client().Transport}
	p := NewProvider(KindOIDC, "Acme", idp.URL, "kc", "", &http.Client{Transport: rt})
	if _, err := p.Exchange(context.Background(), "code", "verifier", "https://app.example/cb", "nonce"); err == nil {
		t.Fatal("an exchange with no id_token succeeded")
	}
	// oauth2 may try the token endpoint twice while it detects the auth style.
	if !slices.Contains(rt.paths, "/.well-known/openid-configuration") || !slices.Contains(rt.paths, "/token") {
		t.Fatalf("requests through the provider's client: %v, want discovery and /token", rt.paths)
	}
}

// A generic OIDC provider's email is kept only when the token says it is verified (Q3);
// KyIdentity's is always its own.
func TestStampKeepsOnlyVerifiedOIDCEmail(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind     string
		verified bool
		want     string
	}{{KindOIDC, false, ""}, {KindOIDC, true, "bob@example.com"}, {KindKyIdentity, false, "bob@example.com"}} {
		got := NewProvider(tc.kind, "provider", "https://issuer.test", "kycalendar", "", nil).stamp(&IdentityClaims{Subject: "s", Email: "bob@example.com", EmailVerified: tc.verified})
		if got.Email != tc.want {
			t.Errorf("%s, verified %v: email %q, want %q", tc.kind, tc.verified, got.Email, tc.want)
		}
	}
}
