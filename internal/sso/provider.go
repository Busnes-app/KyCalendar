package sso

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky-primitives/suitedir"

	"github.com/Busnes-app/kycalendar/internal/crypto"
)

// Provider is the live sign-in provider. Saving sign-in settings replaces it whole; ID is new on
// every build for per-process caches, while Fingerprint identifies (kind, issuer, clientID)
// deterministically across replicas.
type Provider struct {
	CredentialFile string // immutable after construction; managed credentials are re-read per flow
	Kind           string // KindKyIdentity or KindOIDC
	DisplayName    string
	ID             string
	Fingerprint    string
	Binding        string // Settings.Identity: what the accounts it signs in are stamped with
	flow           *oauthFlow
	emailDomains   emailDomainCache
}

// NewProvider builds a provider; a nil client uses the default transport.
func NewProvider(kind, displayName, issuer, clientID, secret string, client *http.Client) *Provider {
	return &Provider{
		Kind:        kind,
		DisplayName: displayName,
		ID:          crypto.RandomHex(8),
		Fingerprint: crypto.SHA256Hex([]byte(kind + "\x00" + issuer + "\x00" + clientID))[:16],
		Binding:     kind + " " + issuer,
		flow:        newOAuthFlow(issuer, clientID, secret, client),
	}
}

// CalendarKeyringIssuer identifies the configured hosted Calendar relying party.
func (p *Provider) CalendarKeyringIssuer() string {
	if p.Kind == KindKyIdentity && p.flow.clientID == "kycalendar" {
		return p.flow.issuer
	}
	return ""
}

// AuthURL is the authorization request with PKCE S256 and the nonce. fresh asks the provider to
// check the user's credentials again (max_age=0, prompt=login), for a step-up.
func (p *Provider) AuthURL(ctx context.Context, redirectURI, state, verifier, nonce string, fresh bool, loginHint string) (string, error) {
	flow, err := p.currentFlow()
	if err != nil {
		return "", err
	}
	return flow.authCodeURL(ctx, redirectURI, state, verifier, nonce, fresh, loginHint)
}

// NativeAuthURL is AuthURL for a native app that holds its own PKCE verifier and sends only the
// S256 challenge (see oauthFlow.nativeAuthCodeURL).
func (p *Provider) NativeAuthURL(ctx context.Context, redirectURI, state, challenge, nonce string, fresh bool) (string, error) {
	flow, err := p.currentFlow()
	if err != nil {
		return "", err
	}
	return flow.nativeAuthCodeURL(ctx, redirectURI, state, challenge, nonce, fresh)
}

// Exchange redeems the code and returns the verified claims, labelled with the account provider.
func (p *Provider) Exchange(ctx context.Context, code, verifier, redirectURI, nonce string) (*IdentityClaims, error) {
	flow, err := p.currentFlow()
	if err != nil {
		return nil, err
	}
	claims, err := flow.exchange(ctx, code, verifier, redirectURI, nonce)
	if err != nil {
		return nil, err
	}
	return p.stamp(claims), nil
}

// VerifyLogout verifies a back-channel logout token this provider signed for this client.
// Every token failure is ErrInvalidLogoutToken; any other error means the provider is unusable.
func (p *Provider) VerifyLogout(ctx context.Context, raw string) (*LogoutClaims, error) {
	flow, err := p.currentFlow()
	if err != nil {
		return nil, err
	}
	return flow.verifyLogout(ctx, raw)
}

// stamp sets the account provider. Only KyIdentity's roles mean anything here: an oidc
// provider's roles are dropped, so no outside IdP can make an administrator. An oidc provider's
// email is kept only when the token says it is verified: many IdPs let users type any email,
// and the email is who they invite and answer as.
func (p *Provider) stamp(c *IdentityClaims) *IdentityClaims {
	c.Provider = p.accountProvider()
	if p.Kind != KindKyIdentity {
		c.Roles = nil
		c.Handoff = nil
		if !c.EmailVerified {
			c.Email = ""
		}
	}
	return c
}

// accountProvider is users.sso_provider for this provider's accounts.
func (p *Provider) accountProvider() string {
	if p.Kind == KindKyIdentity {
		return "kysignon"
	}
	return "oidc"
}

// CheckCredential is ErrCredential when the managed credential file can't be read now.
func (p *Provider) CheckCredential() error {
	_, err := p.currentFlow()
	return err
}

func (p *Provider) currentFlow() (*oauthFlow, error) {
	if p.CredentialFile == "" {
		return p.flow, nil
	}
	secret, err := applysetup.Secret(p.CredentialFile)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCredential, err)
	}
	return p.flow.withSecret(secret), nil
}

// SuiteDirectory is a client for KyIdentity's suite directory under this provider's own client
// credentials (re-read for an installer-managed provider) and transport. Only a KyIdentity
// provider has one.
func (p *Provider) SuiteDirectory() (*suitedir.Client, error) {
	if p.Kind != KindKyIdentity {
		return nil, errors.New("sso: the suite directory is KyIdentity's")
	}
	flow, err := p.currentFlow()
	if err != nil {
		return nil, err
	}
	return &suitedir.Client{Issuer: flow.issuer, ClientID: flow.clientID, ClientSecret: flow.clientSecret, HTTP: flow.client}, nil
}
