package sso

import (
	"errors"
	"time"
)

var (
	ErrInvalidState       = errors.New("invalid or expired SSO state")
	ErrInvalidIDToken     = errors.New("invalid ID token")
	ErrProviderDisabled   = errors.New("SSO provider is not enabled")
	ErrInvalidLogoutToken = errors.New("invalid logout token")
)

// HandoffClaim is read only from the verified KyIdentity ID token.
type HandoffClaim struct {
	OrgID      string `json:"org_id"`
	Delivered  bool   `json:"delivered"`
	KeyVersion int    `json:"key_version"`
}

// IdentityClaims holds the unified identity extracted from any SSO provider.
type IdentityClaims struct {
	Issuer        string `json:"-"`
	Subject       string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"-"` // the ID token's email_verified
	// MailboxAddress is KyIdentity's mailbox_address, sent to a multi-tenant KyCalendar only: the person's
	// KyPost address. Email is what they sign in with, which may be a private address elsewhere.
	MailboxAddress    string `json:"-"`
	Name              string `json:"name"`
	PreferredUsername string `json:"preferred_username"`
	// Roles are the token's `roles` claim: KyIdentity app roles for this client only.
	Roles    []string `json:"roles,omitempty"`
	Provider string   `json:"provider"` // "kysignon", "oidc", "saml"
	// SessionID is the ID token's `sid`; back-channel logout names the login by it.
	SessionID string `json:"sid,omitempty"`
	// IssuedAt is the ID token's iat: when the provider vouched for this login.
	IssuedAt time.Time `json:"-"`
	// AuthTime is the ID token's auth_time: when the user last gave the provider their
	// credentials. Zero when the token has none.
	AuthTime time.Time `json:"-"`
	// OrgID is the ID token's org_id: KyIdentity sends it in multi-tenant mode only.
	OrgID string `json:"-"`
	// ExportOnly is KyIdentity's export_only: the org is leaving or suspended and this sign-in may
	// only export (tenancy spec, Export).
	ExportOnly bool          `json:"-"`
	Handoff    *HandoffClaim `json:"-"`
	// ACR and AMR are the ID token's acr and amr: how the provider authenticated this login.
	ACR string   `json:"-"`
	AMR []string `json:"-"`
	// SignOnMethod is KyIdentity's signon_method ("device" for a paired-device sign-on).
	SignOnMethod string `json:"-"`
}

// ErrCodeExpired is the provider refusing the authorization code (invalid_grant): spent,
// expired or never issued. The native app starts again.
var ErrCodeExpired = errors.New("authorization code expired")

// MFAACR is KyIdentity's ordinary-MFA authentication context.
const MFAACR = "urn:kysignon:acr:mfa"

// FreshMFA reports whether these claims meet KyIdentity's native reset assurance contract
// (K-0): acr urn:kysignon:acr:mfa, an amr that names a TOTP, push or passkey factor and "mfa",
// no recovery code, an interactive sign-in (never a paired-device sign-on) and an auth_time.
// Whether auth_time is recent enough is the caller's check.
func (c *IdentityClaims) FreshMFA() bool {
	if c.ACR != MFAACR || c.SignOnMethod != "" || c.AuthTime.IsZero() {
		return false
	}
	var factor, mfa bool
	for _, m := range c.AMR {
		switch m {
		case "otp", "urn:kysignon:amr:push", "urn:kysignon:amr:webauthn":
			factor = true
		case "mfa":
			mfa = true
		case "urn:kysignon:amr:recovery":
			return false
		}
	}
	return factor && mfa
}

// SSOState represents ephemeral state held during OAuth/OIDC authorization flow.
type SSOState struct {
	State        string    `json:"state"`
	Verifier     string    `json:"verifier"`
	Provider     string    `json:"provider"`
	RedirectBack string    `json:"redirect_back"`
	CreatedAt    time.Time `json:"created_at"`
}
