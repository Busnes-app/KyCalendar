package sso

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"syscall"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

var (
	// ErrAddressRefused reports a destination excluded by the address policy.
	ErrAddressRefused = errors.New("address refused")
	errRedirect       = errors.New("redirect refused")
	errNotHTTPS       = errors.New("not an https URL")
)

// AddrPolicy decides whether a resolved address may be dialled.
type AddrPolicy func(netip.Addr) error

// metadataAddrs are cloud metadata services outside the link-local ranges: AWS's IPv6 endpoint
// and Alibaba's.
var metadataAddrs = []netip.Addr{netip.MustParseAddr("fd00:ec2::254"), netip.MustParseAddr("100.100.100.200")}

// localRefusedPrefixes are "this network" (0.0.0.0/8) and IPv4-translating or embedding IPv6
// prefixes that are not direct LAN addresses and could carry loopback, link-local or metadata
// destinations.
var localRefusedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network" (RFC 1122)
	netip.MustParsePrefix("::/96"),           // deprecated IPv4-compatible IPv6 (RFC 4291)
	netip.MustParsePrefix("::ffff:0:0:0/96"), // IPv4-translated / SIIT (RFC 2765)
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64 well-known prefix (RFC 6052)
	netip.MustParsePrefix("64:ff9b:1::/48"),  // NAT64 local-use prefix (RFC 8215)
	netip.MustParsePrefix("2001::/32"),       // Teredo (RFC 4380)
	netip.MustParsePrefix("2002::/16"),       // 6to4 (RFC 3056)
}

// ISATAP uses 0000:5efe or 0200:5efe at the start of the interface ID
// under any IPv6 subnet prefix (RFC 5214, section 6.1).
func isISATAP(a netip.Addr) bool {
	if !a.Is6() {
		return false
	}
	b := a.As16()
	return (b[8] == 0 || b[8] == 2) && b[9] == 0 && b[10] == 0x5e && b[11] == 0xfe
}

// RefuseLocal admits public and private LAN addresses and refuses loopback, link-local (cloud
// metadata answers at 169.254.169.254), unspecified, multicast, metadataAddrs, and
// IPv4-mapped, ISATAP and localRefusedPrefixes destinations.
func RefuseLocal(a netip.Addr) error {
	if !a.IsValid() || a.Is4In6() || isISATAP(a) {
		return ErrAddressRefused
	}
	a = a.WithZone("")
	if slices.Contains(metadataAddrs, a) || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsInterfaceLocalMulticast() || a.IsMulticast() || a.IsUnspecified() {
		return fmt.Errorf("%w: %s", ErrAddressRefused, a)
	}
	for _, p := range localRefusedPrefixes {
		if p.Contains(a) {
			return fmt.Errorf("%w: %s", ErrAddressRefused, a)
		}
	}
	return nil
}

// NewGuardedClient is the HTTP client for identity providers an admin typed in: HTTPS only, no
// redirects, no proxy, bodies capped at 1 MiB, and policy applied to the address actually dialled
// (after DNS), so a name that resolves to the metadata service is refused too. nil roots means
// the system pool.
func NewGuardedClient(policy AddrPolicy, roots *x509.CertPool) *http.Client {
	return NewGuardedClientLimit(policy, roots, 1<<20)
}

// NewGuardedClientLimit is NewGuardedClient with bodies capped at maxBody bytes.
func NewGuardedClientLimit(policy AddrPolicy, roots *x509.CertPool, maxBody int64) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		return policy(ap.Addr())
	}}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			// net.Dialer renders mapped literals as plain IPv4 before Control.
			// Check their original form here and retain Control for every dial.
			if ap, err := netip.ParseAddrPort(address); err == nil && ap.Addr().Is4In6() {
				if err := policy(ap.Addr()); err != nil {
					return nil, err
				}
			}
			return dialer.DialContext(ctx, network, address)
		},
		TLSClientConfig:        &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    10 * time.Second,
		IdleConnTimeout:        90 * time.Second,
		ResponseHeaderTimeout:  10 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
	}
	return &http.Client{
		Transport:     httpsOnly{transport, maxBody},
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect },
	}
}

// httpsOnly refuses any request that is not https, which covers endpoints a discovery document
// names as well as the issuer, and caps every response body.
type httpsOnly struct {
	next    http.RoundTripper
	maxBody int64
}

func (h httpsOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" {
		return nil, errNotHTTPS
	}
	resp, err := h.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.LimitReader(resp.Body, h.maxBody), resp.Body}
	return resp, nil
}

// Discover fetches issuer's discovery document through client and checks what sign-in relies
// on: an https issuer, the exact issuer string back, https authorization, token and JWKS
// endpoints, and PKCE S256. The error text is for the
// admin screen; it never carries the provider's response.
func Discover(ctx context.Context, client *http.Client, issuer string) (*oidc.Provider, error) {
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("the issuer must be an https:// URL with no user, query or fragment")
	}
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, client), issuer)
	if err != nil {
		return nil, discoveryError(err)
	}
	var meta struct {
		Auth    string   `json:"authorization_endpoint"`
		Token   string   `json:"token_endpoint"`
		JWKS    string   `json:"jwks_uri"`
		Methods []string `json:"code_challenge_methods_supported"`
	}
	if err := p.Claims(&meta); err != nil {
		return nil, errors.New("could not read the provider's discovery document")
	}
	for _, e := range []struct{ name, raw string }{
		{"authorization_endpoint", meta.Auth}, {"token_endpoint", meta.Token}, {"jwks_uri", meta.JWKS},
	} {
		if u, err := url.Parse(e.raw); err != nil || u.Scheme != "https" || u.Host == "" {
			return nil, fmt.Errorf("the provider's %s is not an https:// URL, which is refused", e.name)
		}
	}
	if !slices.Contains(meta.Methods, "S256") {
		return nil, errors.New("the provider does not list S256 in code_challenge_methods_supported; KyCalendar requires PKCE S256")
	}
	return p, nil
}

func discoveryError(err error) error {
	var mismatch *oidc.IssuerMismatchError
	switch {
	case errors.As(err, &mismatch) && len(mismatch.Discovered) <= 256:
		return fmt.Errorf("the provider names its issuer %q; enter exactly that", mismatch.Discovered)
	case errors.Is(err, ErrAddressRefused):
		return errors.New("the issuer resolves to a loopback or link-local address, which is refused")
	case errors.Is(err, errRedirect):
		return errors.New("the provider answered with a redirect, which is refused; enter the final issuer URL")
	case errors.Is(err, errNotHTTPS):
		return errors.New("the provider pointed at a URL that is not https, which is refused")
	}
	return errors.New("could not read a discovery document at the issuer's /.well-known/openid-configuration")
}
