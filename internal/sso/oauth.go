package sso

import (
	"context"
	"crypto/fips140"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/Busnes-app/ky-primitives/ssoroute"
	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type oauthFlow struct {
	issuer       string
	clientID     string
	clientSecret string
	client       *http.Client // nil: the default transport
	*discovery
}

// discovery is the issuer's discovered provider and ID-token verifier (with its key cache). A
// flow re-made for a re-read secret shares it, so no request repeats discovery or the key fetch.
type discovery struct {
	mu       sync.Mutex
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
}

func newOAuthFlow(issuer, clientID, clientSecret string, client *http.Client) *oauthFlow {
	return &oauthFlow{issuer: issuer, clientID: clientID, clientSecret: clientSecret, client: client, discovery: &discovery{}}
}

// withSecret is f with another client secret and the same discovery.
func (f *oauthFlow) withSecret(secret string) *oauthFlow {
	return &oauthFlow{issuer: f.issuer, clientID: f.clientID, clientSecret: secret, client: f.client, discovery: f.discovery}
}

// withClient routes discovery, the token exchange and key fetches through f.client: go-oidc and
// oauth2 both read it from the context's oauth2.HTTPClient value.
func (f *oauthFlow) withClient(ctx context.Context) context.Context {
	if f.client != nil {
		ctx = oidc.ClientContext(ctx, f.client)
	}
	return strongOIDCContext(ctx)
}

func (f *oauthFlow) getProvider(ctx context.Context) (*oidc.Provider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.provider != nil {
		return f.provider, nil
	}
	if fips140.Enabled() {
		if err := requireOIDCHTTPS(f.issuer); err != nil {
			return nil, err
		}
	}
	ctx = f.withClient(ctx)
	provider, err := oidc.NewProvider(ctx, f.issuer)
	if err != nil {
		return nil, err
	}
	var metadata struct {
		Issuer                           string   `json:"issuer"`
		JWKSURI                          string   `json:"jwks_uri"`
		IDTokenSigningAlgValuesSupported []string `json:"id_token_signing_alg_values_supported"`
	}
	if err := provider.Claims(&metadata); err != nil {
		return nil, err
	}
	if fips140.Enabled() {
		if err := requireOIDCHTTPS(provider.Endpoint().AuthURL, provider.Endpoint().TokenURL, metadata.JWKSURI); err != nil {
			return nil, err
		}
	}
	algs, err := supportedSigningAlgs(metadata.IDTokenSigningAlgValuesSupported)
	if err != nil {
		return nil, err
	}
	client := http.DefaultClient
	if configured, ok := ctx.Value(oauth2.HTTPClient).(*http.Client); ok {
		client = configured
	}
	jwksClient := *client
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	jwksClient.Transport = strongJWKSTransport{base: transport}
	if jwksClient.Timeout == 0 {
		jwksClient.Timeout = 20 * time.Second
	}
	issuer := metadata.Issuer
	if issuer == "" {
		issuer = f.issuer
	}
	// Initialize with discovery under the same lock; remoteJWKSKeySet keeps
	// caching and rotation behind strongJWKSTransport while retaining RFC 9964
	// ML-DSA-65 AKP keys that coreos/go-oidc v3.21.0's RemoteKeySet skips.
	keySet := newRemoteJWKSKeySet(metadata.JWKSURI, &jwksClient, algs)
	f.verifier = oidc.NewVerifier(issuer, keySet, &oidc.Config{
		ClientID:             f.clientID,
		SupportedSigningAlgs: algs,
	})
	f.provider = provider
	return provider, nil
}

// allowedOIDCSigningAlgs mirrors coreos/go-oidc's asymmetric allowlist plus RFC 9964 ML-DSA-65.
var allowedOIDCSigningAlgs = map[string]bool{
	"ML-DSA-65": true,
	oidc.RS256:  true,
	oidc.RS384:  true,
	oidc.RS512:  true,
	oidc.ES256:  true,
	oidc.ES384:  true,
	oidc.ES512:  true,
	oidc.PS256:  true,
	oidc.PS384:  true,
	oidc.PS512:  true,
	oidc.EdDSA:  true,
}

func supportedSigningAlgs(advertised []string) ([]string, error) {
	if len(advertised) == 0 {
		return []string{oidc.RS256}, nil
	}
	seen := make(map[string]struct{}, len(advertised))
	out := make([]string, 0, len(advertised))
	for _, alg := range advertised {
		if !allowedOIDCSigningAlgs[alg] {
			continue
		}
		if _, dup := seen[alg]; dup {
			continue
		}
		seen[alg] = struct{}{}
		out = append(out, alg)
	}
	if len(out) == 0 {
		return nil, errors.New("OIDC provider advertises no supported asymmetric signing algorithms")
	}
	return out, nil
}

func (f *oauthFlow) config(ctx context.Context, redirectURI string) (*oauth2.Config, *oidc.Provider, error) {
	if f.issuer == "" || f.clientID == "" {
		return nil, nil, ErrProviderDisabled
	}
	provider, err := f.getProvider(ctx)
	if err != nil {
		return nil, nil, err
	}
	return &oauth2.Config{ClientID: f.clientID, ClientSecret: f.clientSecret, Endpoint: provider.Endpoint(), RedirectURL: redirectURI, Scopes: []string{oidc.ScopeOpenID, "profile", "email"}}, provider, nil
}

func (f *oauthFlow) authCodeURL(ctx context.Context, redirectURI, state, verifier, nonce string, fresh bool, loginHint string) (string, error) {
	config, _, err := f.config(ctx, redirectURI)
	if err != nil {
		return "", err
	}
	opts := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("nonce", nonce)}
	if fresh {
		opts = append(opts, oauth2.SetAuthURLParam("max_age", "0"), oauth2.SetAuthURLParam("prompt", "login"))
	}
	authorize := config.AuthCodeURL(state, opts...)
	if loginHint != "" {
		if hinted, err := ssoroute.WithLoginHint(authorize, loginHint); err == nil {
			return hinted, nil
		}
	}
	return authorize, nil
}

// nativeAuthCodeURL is the authorize URL for a native Android flow (Android design §3.2, C-1):
// the app holds the PKCE verifier and sends only its S256 challenge. A fresh flow also asks for
// a new interaction with MFA (prompt=login, max_age=0, acr_values=urn:kysignon:acr:mfa), the
// shape a reset accepts (KyIdentity's native reset assurance contract, K-0).
func (f *oauthFlow) nativeAuthCodeURL(ctx context.Context, redirectURI, state, challenge, nonce string, fresh bool) (string, error) {
	config, _, err := f.config(ctx, redirectURI)
	if err != nil {
		return "", err
	}
	opts := []oauth2.AuthCodeOption{
		oauth2.SetAuthURLParam("code_challenge", challenge),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
		oauth2.SetAuthURLParam("nonce", nonce),
	}
	if fresh {
		opts = append(opts, oauth2.SetAuthURLParam("max_age", "0"), oauth2.SetAuthURLParam("prompt", "login"),
			oauth2.SetAuthURLParam("acr_values", MFAACR))
	}
	return config.AuthCodeURL(state, opts...), nil
}

func (f *oauthFlow) exchange(ctx context.Context, code, verifier, redirectURI, expectedNonce string) (*IdentityClaims, error) {
	config, _, err := f.config(ctx, redirectURI)
	if err != nil {
		return nil, err
	}
	token, err := config.Exchange(f.withClient(ctx), code, oauth2.VerifierOption(verifier))
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) && re.ErrorCode == "invalid_grant" {
			return nil, fmt.Errorf("%w: %w", ErrCodeExpired, err)
		}
		return nil, err
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		return nil, errors.New("missing id_token in token response")
	}
	idToken, err := f.verifier.Verify(f.withClient(ctx), rawIDToken)
	if err != nil || expectedNonce == "" || idToken.Nonce != expectedNonce {
		return nil, ErrInvalidIDToken
	}
	return claimsFromIDToken(idToken)
}

func requireOIDCHTTPS(endpoints ...string) error {
	for _, raw := range endpoints {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			return errors.New("strong-crypto mode requires HTTPS OIDC issuer and endpoints without URL credentials")
		}
	}
	return nil
}

// Preserve the caller's roots and destination policy while refusing redirects
// from any discovery/token/key request in the supported process profile.
func strongOIDCContext(ctx context.Context) context.Context {
	if !fips140.Enabled() {
		return ctx
	}
	client := http.DefaultClient
	if configured, ok := ctx.Value(oauth2.HTTPClient).(*http.Client); ok {
		client = configured
	}
	copy := *client
	copy.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("OIDC redirects are refused in strong-crypto mode")
	}
	if copy.Timeout == 0 {
		copy.Timeout = 20 * time.Second
	}
	return oidc.ClientContext(ctx, &copy)
}

// authTime is the auth_time claim (seconds since the epoch) as a time; zero when absent.
func authTime(sec float64) time.Time {
	if sec <= 0 {
		return time.Time{}
	}
	return time.Unix(int64(sec), 0).UTC()
}

func claimsFromIDToken(idToken *oidc.IDToken) (*IdentityClaims, error) {
	var raw struct {
		Sub               string        `json:"sub"`
		SID               string        `json:"sid"`
		Email             string        `json:"email"`
		EmailVerified     any           `json:"email_verified"` // a boolean; some IdPs send "true"
		MailboxAddress    string        `json:"mailbox_address"`
		Name              string        `json:"name"`
		PreferredUsername string        `json:"preferred_username"`
		Roles             any           `json:"roles"`
		AuthTime          float64       `json:"auth_time"`
		OrgID             string        `json:"org_id"`
		ExportOnly        bool          `json:"export_only"`
		Handoff           *HandoffClaim `json:"keyring_handoff"`
		ACR               string        `json:"acr"`
		AMR               []string      `json:"amr"`
		SignOnMethod      string        `json:"signon_method"`
	}
	if err := idToken.Claims(&raw); err != nil || raw.Sub == "" {
		return nil, ErrInvalidIDToken
	}
	username := raw.PreferredUsername
	if username == "" {
		username = raw.Email
	}
	if username == "" {
		username = raw.Sub
	}
	// The global `role` claim is deliberately not read: it is never a KyCalendar admin.
	return &IdentityClaims{Issuer: idToken.Issuer, Subject: raw.Sub, Email: raw.Email, EmailVerified: raw.EmailVerified == true || raw.EmailVerified == "true", MailboxAddress: raw.MailboxAddress, Name: raw.Name, PreferredUsername: username, Roles: access.RoleValues(raw.Roles), SessionID: raw.SID, IssuedAt: idToken.IssuedAt, AuthTime: authTime(raw.AuthTime), OrgID: raw.OrgID, ExportOnly: raw.ExportOnly, Handoff: raw.Handoff, ACR: raw.ACR, AMR: raw.AMR, SignOnMethod: raw.SignOnMethod}, nil
}
