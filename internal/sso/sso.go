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
	Issuer            string `json:"-"`
	Subject           string `json:"sub"`
	Email             string `json:"email"`
	EmailVerified     bool   `json:"-"` // the ID token's email_verified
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
	// ExportOnly is KyIdentity's export_only: the org is deletion_scheduled and this sign-in may
	// only export (tenancy spec, Export).
	ExportOnly            bool          `json:"-"`
	CalendarKeyringClient bool          `json:"-"`
	Handoff               *HandoffClaim `json:"-"`
}

// SSOState represents ephemeral state held during OAuth/OIDC authorization flow.
type SSOState struct {
	State        string    `json:"state"`
	Verifier     string    `json:"verifier"`
	Provider     string    `json:"provider"`
	RedirectBack string    `json:"redirect_back"`
	CreatedAt    time.Time `json:"created_at"`
}
