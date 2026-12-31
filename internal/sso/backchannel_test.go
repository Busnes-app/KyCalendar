package sso_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/sso"
)

const logoutEvent = "http://schemas.openid.net/event/backchannel-logout"

// One rejection case per logout-token rule (OpenID Connect Back-Channel Logout 1.0 §2.6).
func TestVerifyLogoutToken(t *testing.T) {
	t.Parallel()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var issuer string
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
				"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys",
				"id_token_signing_alg_values_supported": []string{"RS256"},
			})
		case "/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
				"kty": "RSA", "alg": "RS256", "kid": "fixture",
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB",
			}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer idp.Close()
	issuer = idp.URL
	ctx := context.Background()

	valid := func() map[string]any {
		return map[string]any{
			"iss": issuer, "aud": "client", "sub": "subject", "sid": "sid-1", "jti": "jti-1",
			"iat": time.Now().Unix(), "exp": time.Now().Add(2 * time.Minute).Unix(),
			"events": map[string]any{logoutEvent: map[string]any{}},
		}
	}
	typed := func() map[string]string {
		return map[string]string{"alg": "RS256", "kid": "fixture", "typ": "logout+jwt"}
	}

	for _, kind := range []string{sso.KindKyIdentity, sso.KindOIDC} {
		p := sso.NewProvider(kind, "fixture", issuer, "client", "", idp.Client())
		got, err := p.VerifyLogout(ctx, signJWT(t, key, typed(), valid()))
		if err != nil || got.SessionID != "sid-1" || got.Subject != "subject" || got.IssuedAt.IsZero() {
			t.Fatalf("%s valid token: claims=%+v error=%v", kind, got, err)
		}
	}
	p := sso.NewProvider(sso.KindKyIdentity, "fixture", issuer, "client", "", idp.Client())
	subOnly := valid()
	delete(subOnly, "sid")
	appTyped := typed()
	appTyped["typ"] = "application/logout+jwt"
	for name, raw := range map[string]string{
		"untyped subject-wide": signJWT(t, key, map[string]string{"alg": "RS256", "kid": "fixture"}, subOnly),
		"media type typ":       signJWT(t, key, appTyped, valid()),
	} {
		if _, err := p.VerifyLogout(ctx, raw); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	for name, c := range map[string]struct {
		claim any
		want  string
	}{"a reason": {"access_ended", "access_ended"}, "null": {nil, "unknown"}, "empty": {"", "unknown"}, "a number": {1, "unknown"}, "none": {}} {
		claims := valid()
		if name != "none" {
			claims["ky_reason"] = c.claim
		}
		if got, err := p.VerifyLogout(ctx, signJWT(t, key, typed(), claims)); err != nil || got.Reason != c.want {
			t.Errorf("%s: %+v %v, want the reason %q", name, got, err, c.want)
		}
	}

	for name, c := range map[string]struct {
		reason, claim any
		want          bool
	}{
		"restored": {"sign_in_again", true, true}, "false": {"sign_in_again", false, false}, "absent": {"sign_in_again", "none", false},
		"null": {"sign_in_again", nil, false}, "the word": {"sign_in_again", "true", false}, "a number": {"sign_in_again", 1, false},
		"an object": {"sign_in_again", map[string]any{"true": true}, false}, "a list": {"sign_in_again", []bool{true}, false},
		"access revoked": {"access_revoked", true, false}, "organisation": {"org_not_active", true, false}, "unknown reason": {"new", true, false},
		"null reason": {nil, true, false}, "no reason": {"none", true, false},
	} {
		claims := valid()
		if c.reason != "none" {
			claims["ky_reason"] = c.reason
		}
		if c.claim != "none" {
			claims["ky_restored"] = c.claim
		}
		if got, err := p.VerifyLogout(ctx, signJWT(t, key, typed(), claims)); err != nil || got.Restored != c.want {
			t.Errorf("ky_restored, %s: %+v %v, want %v", name, got, err, c.want)
		}
	}

	type mutation func(h map[string]string, c map[string]any) *rsa.PrivateKey
	cases := map[string]mutation{
		"foreign key":    func(h map[string]string, c map[string]any) *rsa.PrivateKey { return other },
		"wrong audience": func(h map[string]string, c map[string]any) *rsa.PrivateKey { c["aud"] = "other"; return key },
		"wrong issuer": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			c["iss"] = "https://evil.example"
			return key
		},
		"expired": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			c["exp"] = time.Now().Add(-time.Minute).Unix()
			return key
		},
		"no exp":           func(h map[string]string, c map[string]any) *rsa.PrivateKey { delete(c, "exp"); return key },
		"no iat":           func(h map[string]string, c map[string]any) *rsa.PrivateKey { delete(c, "iat"); return key },
		"nonce (ID token)": func(h map[string]string, c map[string]any) *rsa.PrivateKey { c["nonce"] = "n"; return key },
		"null nonce":       func(h map[string]string, c map[string]any) *rsa.PrivateKey { c["nonce"] = nil; return key },
		"no events":        func(h map[string]string, c map[string]any) *rsa.PrivateKey { delete(c, "events"); return key },
		"other event": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			c["events"] = map[string]any{"x": map[string]any{}}
			return key
		},
		"event not object": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			c["events"] = map[string]any{logoutEvent: "x"}
			return key
		},
		"event null": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			c["events"] = map[string]any{logoutEvent: nil}
			return key
		},
		"no sid or sub": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			delete(c, "sid")
			delete(c, "sub")
			return key
		},
		"no jti": func(h map[string]string, c map[string]any) *rsa.PrivateKey { delete(c, "jti"); return key },
		"iat in the future": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			c["iat"], c["exp"] = time.Now().Add(5*time.Minute).Unix(), time.Now().Add(7*time.Minute).Unix()
			return key
		},
		"iat too old": func(h map[string]string, c map[string]any) *rsa.PrivateKey {
			c["iat"] = time.Now().Add(-7 * time.Minute).Unix()
			return key
		},
		"JWT typ":  func(h map[string]string, c map[string]any) *rsa.PrivateKey { h["typ"] = "JWT"; return key },
		"alg none": func(h map[string]string, c map[string]any) *rsa.PrivateKey { h["alg"] = "none"; return key },
	}
	raws := map[string]string{"garbage": "not.a.jwt", "empty": "", "two parts": "a.b", "ID token": signedIDToken(t, key, issuer)}
	for name, mutate := range cases {
		h, c := typed(), valid()
		raws[name] = signJWT(t, mutate(h, c), h, c)
	}
	for name, raw := range raws {
		t.Run(name, func(t *testing.T) {
			if got, err := p.VerifyLogout(ctx, raw); !errors.Is(err, sso.ErrInvalidLogoutToken) || got != nil {
				t.Fatalf("accepted: claims=%+v error=%v", got, err)
			}
		})
	}
}

func signJWT(t *testing.T, key *rsa.PrivateKey, header map[string]string, claims map[string]any) string {
	t.Helper()
	h, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	c, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	input := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}
