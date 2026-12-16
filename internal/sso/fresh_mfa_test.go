package sso

import (
	"testing"
	"time"
)

// FreshMFA is KyIdentity's native reset assurance contract (K-0) read from verified claims.
func TestFreshMFA(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		c    IdentityClaims
		want bool
	}{
		{"totp", IdentityClaims{ACR: MFAACR, AMR: []string{"pwd", "otp", "mfa"}, AuthTime: now}, true},
		{"push", IdentityClaims{ACR: MFAACR, AMR: []string{"pwd", "urn:kysignon:amr:push", "mfa"}, AuthTime: now}, true},
		{"passkey only", IdentityClaims{ACR: MFAACR, AMR: []string{"urn:kysignon:amr:webauthn", "mfa"}, AuthTime: now}, true},
		{"recovery", IdentityClaims{ACR: "urn:kysignon:acr:recovery", AMR: []string{"pwd", "urn:kysignon:amr:recovery"}, AuthTime: now}, false},
		{"recovery under an mfa acr", IdentityClaims{ACR: MFAACR, AMR: []string{"pwd", "otp", "urn:kysignon:amr:recovery", "mfa"}, AuthTime: now}, false},
		{"password", IdentityClaims{ACR: "urn:kysignon:acr:password", AMR: []string{"pwd"}, AuthTime: now}, false},
		{"mfa acr, no factor", IdentityClaims{ACR: MFAACR, AMR: []string{"pwd", "mfa"}, AuthTime: now}, false},
		{"factor without mfa", IdentityClaims{ACR: MFAACR, AMR: []string{"pwd", "otp"}, AuthTime: now}, false},
		{"device sign-on", IdentityClaims{ACR: MFAACR, AMR: []string{"hwk", "user", "mfa", "urn:kysignon:amr:push"}, AuthTime: now, SignOnMethod: "device"}, false},
		{"no auth_time", IdentityClaims{ACR: MFAACR, AMR: []string{"pwd", "otp", "mfa"}}, false},
	} {
		if got := tc.c.FreshMFA(); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}
