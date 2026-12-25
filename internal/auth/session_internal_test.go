package auth

import (
	"net/http/httptest"
	"testing"
)

// An export-only session goes by the matched pattern and its one method: an address that only looks
// like an open one, or another method on it, stays closed.
func TestExportOnlyRoutes(t *testing.T) {
	for _, c := range []struct {
		method, pattern string
		want            bool
	}{
		{"GET", "/api/auth/me", true}, {"POST", "/api/auth/logout", true}, {"GET", "/api/auth/logout", false},
		{"GET", "GET /api/e2ee/v1/calendars", true}, {"HEAD", "GET /api/e2ee/v1/calendars", false}, {"POST", "POST /api/e2ee/v1/calendars", false},
		{"GET", "GET /api/calendars", false}, {"GET", "GET /api/export", false}, {"GET", "", false},
	} {
		r := httptest.NewRequest(c.method, "/api/e2ee/v1/calendars", nil)
		r.Pattern = c.pattern
		if got := exportOnlyRoute(r); got != c.want {
			t.Errorf("%s on %q: %v, want %v", c.method, c.pattern, got, c.want)
		}
	}
}
