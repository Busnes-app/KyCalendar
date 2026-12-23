package sso

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"slices"

	"golang.org/x/oauth2"
)

// ErrCredential: this server can't read its own client credential file. Nothing reached the provider,
// so the same step may be sent again.
var ErrCredential = errors.New("the client credential could not be read")

// oauthCodes are the token endpoint's error codes (RFC 6749 section 5.2) and the two that
// providers borrow from section 4.1.2.1. Any other code is the provider's own text.
var oauthCodes = []string{"invalid_request", "invalid_client", "invalid_grant", "unauthorized_client",
	"unsupported_grant_type", "invalid_scope", "server_error", "temporarily_unavailable"}

// Cause says for the log why a step with the provider failed: fixed text, with the HTTP status and
// a known OAuth error code where the token endpoint refused. Never log the error itself: it can
// quote the provider's answer, and with that a name or an address.
func Cause(err error) string {
	var refused *oauth2.RetrieveError
	if errors.As(err, &refused) && refused.Response != nil {
		cause := fmt.Sprintf("the token endpoint answered HTTP %d", refused.Response.StatusCode)
		if slices.Contains(oauthCodes, refused.ErrorCode) {
			cause += " " + refused.ErrorCode
		}
		return cause
	}
	for _, known := range []error{ErrCredential, ErrProviderDisabled, ErrInvalidIDToken, ErrAddressRefused, errRedirect, errNotHTTPS, context.DeadlineExceeded} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	var untrusted *tls.CertificateVerificationError
	if errors.As(err, &untrusted) {
		return "the provider's TLS certificate is not trusted"
	}
	return "the provider could not be reached or its answer could not be used"
}
