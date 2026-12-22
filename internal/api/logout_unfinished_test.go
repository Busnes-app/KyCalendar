package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/store"
)

func alive(t *testing.T, st store.Store, session *http.Cookie) bool {
	t.Helper()
	_, err := st.Sessions().GetSession(context.Background(), crypto.SHA256Hex([]byte(session.Value)))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

// A sign-out whose delete fails is no sign-out: 503 "unavailable", no cookie touched, and the
// session still works, so a retry once the store is back really ends it.
func TestLogoutDuringAnOutageKeepsTheSessionAndItsCookies(t *testing.T) {
	t.Parallel()
	srv, f, st, _ := flakyServer(t)
	session := loginAs(t, srv, st, "erin", "user")

	f.failDeletes.Store(true)
	w := do(t, srv, http.MethodPost, "/api/auth/logout", session)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"unavailable"`) || !strings.Contains(w.Body.String(), "Not signed out yet") || w.Header().Get("Retry-After") == "" {
		t.Fatalf("failed delete: %d retry=%q %s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
	if got := w.Header().Values("Set-Cookie"); len(got) != 0 {
		t.Fatalf("an unfinished sign-out changed cookies: %q", got)
	}
	if !alive(t, st, session) {
		t.Fatal("the session ended although the delete failed")
	}
	sessionToken(t, srv, session) // still signed in

	f.failDeletes.Store(false)
	if w := do(t, srv, http.MethodPost, "/api/auth/logout", session); w.Code != http.StatusOK {
		t.Fatalf("retry: %d %s", w.Code, w.Body)
	}
	if alive(t, st, session) {
		t.Fatal("the retried sign-out left the session")
	}
}

// A bearer token and a session cookie on one sign-out both end, in one statement: never one
// cleared and reported while the other still works.
func TestLogoutEndsTheBearerAndTheCookieSessionTogether(t *testing.T) {
	t.Parallel()
	srv, f, st, _ := flakyServer(t)
	cookie := loginAs(t, srv, st, "frank", "user")
	bearer := loginAs(t, srv, st, "grace", "user")
	logout := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
		req.AddCookie(cookie)
		addCSRF(req, cookie)
		req.Header.Set("Authorization", "Bearer "+bearer.Value)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	f.failDeletes.Store(true)
	if w := logout(); w.Code != http.StatusServiceUnavailable || len(w.Header().Values("Set-Cookie")) != 0 {
		t.Fatalf("failed delete: %d %q", w.Code, w.Header().Values("Set-Cookie"))
	}
	if !alive(t, st, cookie) || !alive(t, st, bearer) {
		t.Fatal("a session ended although the delete failed")
	}
	f.failDeletes.Store(false)
	if w := logout(); w.Code != http.StatusOK {
		t.Fatalf("logout: %d %s", w.Code, w.Body)
	}
	if alive(t, st, cookie) || alive(t, st, bearer) {
		t.Fatalf("after sign-out: cookie session alive=%v, bearer session alive=%v", alive(t, st, cookie), alive(t, st, bearer))
	}
}

// A page that lost its ky_csrf cookie is told so by code, reads /api/auth/me once (which
// re-issues the token) and signs out on the retry; the check itself is never skipped.
func TestLogoutRecoversALostCSRFCookieThroughMe(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	session := loginAs(t, srv, st, "heidi", "user")
	post := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
		req.AddCookie(session)
		if token != "" {
			req.Header.Set(auth.HeaderCSRF, token)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	w := post("")
	var body struct{ Code string }
	if w.Code != http.StatusForbidden || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Code != "csrf_failed" {
		t.Fatalf("lost token: %d %s", w.Code, w.Body)
	}
	if !alive(t, st, session) {
		t.Fatal("a refused sign-out ended the session")
	}
	if w := post(sessionToken(t, srv, session)); w.Code != http.StatusOK {
		t.Fatalf("retry with the re-issued token: %d %s", w.Code, w.Body)
	}
	if alive(t, st, session) {
		t.Fatal("the retried sign-out left the session")
	}
}

// A bearer token no session has does not stop the cookie's session from ending, and one session
// presented twice (the cookie's token as the bearer too) ends once, both reported as signed out.
func TestLogoutWithAnUnknownBearerOrTheSameSessionTwice(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	for name, bearer := range map[string]func(*http.Cookie) string{
		"unknown bearer": func(*http.Cookie) string { return "not-a-session-token" },
		"same session":   func(c *http.Cookie) string { return c.Value },
	} {
		session := loginAs(t, srv, st, strings.ReplaceAll(name, " ", "-"), "user")
		req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
		req.AddCookie(session)
		addCSRF(req, session)
		req.Header.Set("Authorization", "Bearer "+bearer(session))
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "logged_out") {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
		if alive(t, st, session) {
			t.Fatalf("%s: the cookie's session still works", name)
		}
	}
}
