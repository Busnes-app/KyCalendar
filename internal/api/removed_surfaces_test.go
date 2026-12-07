package api_test

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/api"
)

// Option 2 Cleanup-2a: server-side CalDAV, app passwords, and server-side MCP are removed across
// all modes (not just hosted mode).
func TestRemovedCalDAVAppPasswordsAndMCPSurfaces(t *testing.T) {
	t.Parallel()
	srv, _, _ := setupTestServer(t)
	routes := api.RoutesForTest(srv)

	removed := []string{
		"/dav/",
		"/.well-known/caldav",
		"GET /api/app-passwords",
		"POST /api/app-passwords",
		"DELETE /api/app-passwords/{id}",
		"PATCH /api/app-passwords/{id}",
		"/mcp",
		"GET /agent/skills/kycalendar/SKILL.md",
	}
	for _, r := range removed {
		if slices.Contains(routes, r) {
			t.Errorf("removed route %q is still registered on server mux", r)
		}
	}

	// Removed API routes must return 404 (not 401/403/405/200).
	for _, probe := range [][2]string{
		{"GET", "/api/app-passwords"},
		{"POST", "/api/app-passwords"},
		{"DELETE", "/api/app-passwords/ap_1"},
		{"PATCH", "/api/app-passwords/ap_1"},
	} {
		req := httptest.NewRequest(probe[0], probe[1], nil)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s %s: got %d, want 404", probe[0], probe[1], w.Code)
		}
	}

	// Bare "/" and CalDAV discovery paths must never redirect to /dav/ or serve WebDAV/Basic auth.
	for _, probe := range [][2]string{
		{"PROPFIND", "/"},
		{"REPORT", "/"},
		{"PROPFIND", "/.well-known/caldav"},
		{"GET", "/.well-known/caldav"},
		{"PROPFIND", "/dav/"},
		{"GET", "/dav/"},
	} {
		req := httptest.NewRequest(probe[0], probe[1], nil)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code == http.StatusPermanentRedirect || w.Code == http.StatusMovedPermanently || strings.Contains(w.Header().Get("Location"), "caldav") || strings.Contains(w.Header().Get("Location"), "/dav") {
			t.Errorf("%s %s: unexpectedly redirected to CalDAV (%d %q)", probe[0], probe[1], w.Code, w.Header().Get("Location"))
		}
		if w.Code == http.StatusMultiStatus {
			t.Errorf("%s %s: unexpectedly served WebDAV 207 Multi-Status", probe[0], probe[1])
		}
		if strings.Contains(strings.ToLower(w.Header().Get("WWW-Authenticate")), "basic") {
			t.Errorf("%s %s: unexpectedly advertised Basic auth (%q)", probe[0], probe[1], w.Header().Get("WWW-Authenticate"))
		}
	}

	// Agent skill document and MCP endpoint must not be served.
	req := httptest.NewRequest("GET", "/agent/skills/kycalendar/SKILL.md", nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if strings.Contains(w.Body.String(), "name: kycalendar") {
		t.Errorf("GET /agent/skills/kycalendar/SKILL.md still serves the removed agent skill")
	}

	req = httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code == http.StatusUnauthorized || strings.Contains(w.Body.String(), `"jsonrpc"`) {
		t.Errorf("POST /mcp still appears mounted (%d %s)", w.Code, w.Body.String())
	}
}
