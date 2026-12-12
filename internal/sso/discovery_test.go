package sso_test

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/sso"
)

func goodDoc(issuer string) map[string]any {
	return map[string]any{
		"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token",
		"jwks_uri": issuer + "/keys", "code_challenge_methods_supported": []string{"plain", "S256"},
	}
}

// tlsIssuer serves doc(issuer) as the discovery document of an httptest TLS server.
func tlsIssuer(t *testing.T, doc func(issuer string) map[string]any) *httptest.Server {
	t.Helper()
	var ts *httptest.Server
	ts = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(doc(ts.URL))
	}))
	t.Cleanup(ts.Close)
	return ts
}

// trusting is a guarded client that trusts httptest's certificate. httptest binds loopback, so
// tests that need a successful dial pass an allow-all policy.
func trusting(ts *httptest.Server, policy sso.AddrPolicy) *http.Client {
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	return sso.NewGuardedClient(policy, pool)
}

func allowAll(netip.Addr) error { return nil }

func TestDiscoverAcceptsAnExactHTTPSIssuer(t *testing.T) {
	t.Parallel()
	ts := tlsIssuer(t, goodDoc)
	p, err := sso.Discover(context.Background(), trusting(ts, allowAll), ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	if p.Endpoint().AuthURL != ts.URL+"/authorize" {
		t.Fatalf("endpoint %+v", p.Endpoint())
	}
}

func TestDiscoverRefusals(t *testing.T) {
	t.Parallel()
	good := tlsIssuer(t, goodDoc)
	wrongIssuer := tlsIssuer(t, func(string) map[string]any { return goodDoc("https://other.example") })
	noS256 := tlsIssuer(t, func(issuer string) map[string]any {
		d := goodDoc(issuer)
		delete(d, "code_challenge_methods_supported")
		return d
	})
	httpEndpoint := func(field string) *httptest.Server {
		return tlsIssuer(t, func(issuer string) map[string]any {
			d := goodDoc(issuer)
			d[field] = "http" + strings.TrimPrefix(d[field].(string), "https")
			return d
		})
	}
	httpAuth, httpToken, httpKeys := httpEndpoint("authorization_endpoint"), httpEndpoint("token_endpoint"), httpEndpoint("jwks_uri")
	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, good.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(redirect.Close)

	for _, tc := range []struct {
		name, issuer string
		client       *http.Client
		want         string
	}{
		{"plain http", "http://" + good.Listener.Addr().String(), trusting(good, allowAll), "https://"},
		{"issuer mismatch", wrongIssuer.URL, trusting(wrongIssuer, allowAll), `"https://other.example"`},
		{"no S256", noS256.URL, trusting(noS256, allowAll), "S256"},
		{"redirect", redirect.URL, trusting(redirect, allowAll), "redirect"},
		{"http authorization endpoint", httpAuth.URL, trusting(httpAuth, allowAll), "authorization_endpoint"},
		{"http token endpoint", httpToken.URL, trusting(httpToken, allowAll), "token_endpoint"},
		{"http jwks", httpKeys.URL, trusting(httpKeys, allowAll), "jwks_uri"},
		{"loopback", good.URL, trusting(good, sso.RefuseLocal), "loopback or link-local"},
		{"cloud metadata", "https://169.254.169.254", trusting(good, sso.RefuseLocal), "loopback or link-local"},
		{"link-local v6", "https://[fe80::1]", trusting(good, sso.RefuseLocal), "loopback or link-local"},
		{"mapped metadata", "https://[::ffff:169.254.169.254]", trusting(good, sso.RefuseLocal), "loopback or link-local"},
		{"nat64 metadata", "https://[64:ff9b::169.254.169.254]", trusting(good, sso.RefuseLocal), "loopback or link-local"},
		{"ipv4-compatible loopback", "https://[::127.0.0.1]", trusting(good, sso.RefuseLocal), "loopback or link-local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := sso.Discover(context.Background(), tc.client, tc.issuer)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error mentioning %q", err, tc.want)
			}
		})
	}
}

// A name and a mapped address that reach loopback are refused at the dial, after DNS: the
// server never sees a request.
func TestDiscoverRefusesLoopbackAfterResolution(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	t.Cleanup(ts.Close)
	port := ts.Listener.Addr().(*net.TCPAddr).Port
	for _, host := range []string{"localhost", "[::ffff:127.0.0.1]", "127.0.0.1"} {
		issuer := "https://" + net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
		_, err := sso.Discover(context.Background(), trusting(ts, sso.RefuseLocal), issuer)
		if err == nil || !strings.Contains(err.Error(), "loopback or link-local") {
			t.Fatalf("%s: got %v", issuer, err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("%d requests reached the server", n)
	}
}

// A discovery document may name endpoints elsewhere; the client refuses any that is not https.
func TestGuardedClientRefusesPlainHTTP(t *testing.T) {
	t.Parallel()
	plain := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(plain.Close)
	if _, err := sso.NewGuardedClient(allowAll, nil).Get(plain.URL); err == nil {
		t.Fatal("an http:// request went through")
	}
}

func TestGuardedDialPreservesAddress(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"::ffff:1.1.1.1", "2603:1026::5efe:101:101", "2603:1026::200:5efe:101:101", "1.1.1.1"} {
		want := netip.MustParseAddr(host)
		client := sso.NewGuardedClient(func(a netip.Addr) error {
			if a != want {
				t.Errorf("policy got %s, want %s", a, want)
			}
			if a.Is6() {
				if err := sso.RefuseLocal(a); err != nil {
					return err
				}
				return errors.New("unexpectedly admitted IPv6 destination")
			}
			return sso.ErrAddressRefused
		}, nil)
		_, err := client.Get("https://" + net.JoinHostPort(host, "443"))
		if !errors.Is(err, sso.ErrAddressRefused) {
			t.Errorf("%s: got %v, want address refusal", host, err)
		}
	}
}

func TestRefuseLocal(t *testing.T) {
	t.Parallel()
	for addr, refused := range map[string]bool{
		"127.0.0.1": true, "::1": true, "169.254.169.254": true, "fe80::1": true, "::ffff:127.0.0.1": true, "::ffff:169.254.169.254": true,
		"0.0.0.0": true, "0.1.2.3": true, "224.0.0.1": true, "fd00:ec2::254": true, "fd00:ec2::254%eth0": true, "100.100.100.200": true,
		"64:ff9b::a00:5": true, "64:ff9b::169.254.169.254": true, "64:ff9b:1::a00:5": true,
		"2002:a00:5::1": true, "2002:a9fe:a9fe::1": true, "::a00:5": true, "::127.0.0.1": true,
		"::ffff:0:a00:5": true, "2001:0:4136:e378:8000:63bf:f5ff:fffa": true,
		"::ffff:1.1.1.1": true, "::ffff:10.0.0.5": true, "1.1.1.1": false,
		"2603:1026::5efe:101:101": true, "2603:1026::200:5efe:101:101": true,
		"fd00::5efe:a00:5%eth0": true, "2603:1026::1:5efe:101:101": false,
		"10.0.0.5": false, "192.168.1.2": false, "172.16.0.1": false, "100.64.0.1": false, "fd00::1": false, "203.0.113.7": false, "2001:4860:4860::8888": false,
	} {
		if err := sso.RefuseLocal(netip.MustParseAddr(addr)); (err != nil) != refused {
			t.Errorf("%s: refused=%v, want %v", addr, err != nil, refused)
		}
	}
	if err := sso.RefuseLocal(netip.Addr{}); err == nil {
		t.Error("RefuseLocal(invalid) = nil, want refused")
	}
}
