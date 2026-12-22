package sso

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// Cause names what went wrong and repeats nothing the provider or a wrapped error says.
func TestCauseIsFixedText(t *testing.T) {
	const generic = "the provider could not be reached or its answer could not be used"
	refused := func(status int, code string) error {
		return fmt.Errorf("%w: %w", ErrCodeExpired, &oauth2.RetrieveError{Response: &http.Response{StatusCode: status}, ErrorCode: code, ErrorDescription: "person@example.org", Body: []byte("person@example.org")})
	}
	for _, c := range []struct {
		err  error
		want string
	}{
		{refused(400, "invalid_grant"), "the token endpoint answered HTTP 400 invalid_grant"},
		{refused(401, "invalid_client"), "the token endpoint answered HTTP 401 invalid_client"},
		{refused(500, ""), "the token endpoint answered HTTP 500"},
		{refused(400, "person@example.org"), "the token endpoint answered HTTP 400"},
		{&url.Error{Op: "Post", URL: "https://person@example.org", Err: fmt.Errorf("%w: 127.0.0.1", ErrAddressRefused)}, "address refused"},
		{&url.Error{Op: "Post", URL: "https://person@example.org", Err: context.DeadlineExceeded}, "context deadline exceeded"},
		{ErrInvalidIDToken, "invalid ID token"},
		{errors.New("502 Bad Gateway: person@example.org"), generic},
	} {
		if got := Cause(c.err); got != c.want {
			t.Errorf("Cause(%v) = %q, want %q", c.err, got, c.want)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	untrusted := NewProvider(KindOIDC, "Acme", srv.URL, "kc", "", &http.Client{})
	if _, err := untrusted.Exchange(ctx, "c", "v", "https://app.example/cb", "n"); Cause(err) != "the provider's TLS certificate is not trusted" {
		t.Errorf("an untrusted certificate: %q (%v)", Cause(err), err)
	}
	managed := NewProvider(KindOIDC, "Acme", srv.URL, "kc", "", srv.Client())
	managed.CredentialFile = filepath.Join(t.TempDir(), "missing")
	if _, err := managed.Exchange(ctx, "c", "v", "https://app.example/cb", "n"); Cause(err) != errCredential.Error() {
		t.Errorf("an unreadable credential: %q (%v)", Cause(err), err)
	}
}
