package auth

import (
	"net/http/httptest"
	"testing"
)

// An export-only session reaches only the export, who-am-i, and sign-out routes.
func TestExportOnlyRoutes(t *testing.T) {
	for route, want := range map[string]bool{
		"GET /api/export": true, "GET /api/auth/me": true, "POST /api/auth/logout": true,
		"GET /api/encryption": false, "POST /api/encryption/unlock": false,
		"POST /api/encryption/setup": false, "POST /api/encryption/end-transition": false,
		"GET /api/calendars": false, "POST /api/export": false, "GET /api/encryption/unlock": false,
	} {
		var method, path string
		for i := range route {
			if route[i] == ' ' {
				method, path = route[:i], route[i+1:]
				break
			}
		}
		if got := exportOnlyRoute(httptest.NewRequest(method, path, nil)); got != want {
			t.Errorf("%s: %v, want %v", route, got, want)
		}
	}
}
