package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// shedVerifier makes srv's password checks report password.ErrBusy while shed is set, and
// run password.Verify otherwise.
func shedVerifier(srv *api.Server) *atomic.Bool {
	var shed atomic.Bool
	shed.Store(true)
	api.SetPasswordVerifierForTest(srv, func(plaintext, encoded string) (bool, error) {
		if shed.Load() {
			return false, password.ErrBusy
		}
		return password.Verify(plaintext, encoded)
	})
	return &shed
}

func createLocalUser(t *testing.T, st store.Store, id, name string) *store.User {
	t.Helper()
	hash, err := testPasswordHash()
	if err != nil {
		t.Fatal(err)
	}
	user := &store.User{ID: id, Username: name, PasswordHash: hash, Role: "user", Status: "active", SSOProvider: "local"}
	if err := st.Users().CreateUser(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	return user
}

// password.ErrBusy is the server declining to derive, not a wrong password: the library asks
// for 503 and no strike. A 401 here told a user with the right password it was wrong and spent
// their account window. Unknown names and exhausted windows must shed the same way, so every
// sign-in answers alike under load.
func TestShedPasswordCheckAnswers503AndIsNotAStrike(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	createLocalUser(t, st, "usr_frank", "frank")
	createLocalUser(t, st, "usr_heidi", "heidi")
	shed := shedVerifier(srv)
	request := func(peer, name, pass string) (*http.Request, []byte) {
		body, _ := json.Marshal(map[string]string{"username": name, "password": pass})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = peer
		return req, body
	}
	once := func(peer, name, pass string) *httptest.ResponseRecorder {
		req, _ := request(peer, name, pass)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	// The real budget is shared with every parallel test, so these honour Retry-After.
	settled := func(peer, name, pass string) *httptest.ResponseRecorder {
		req, body := request(peer, name, pass)
		return serveLogin(srv, req, body)
	}
	isShed := func(w *httptest.ResponseRecorder) bool {
		return w.Code == http.StatusServiceUnavailable && w.Header().Get("Retry-After") != ""
	}

	// More shed checks than the account window (10) admits, all under the per-client 20/min.
	const peer = "198.51.100.7:41000"
	for i := 1; i <= 12; i++ {
		if w := once(peer, "frank", testPassword); !isShed(w) {
			t.Fatalf("known name, shed check %d: %d %q %s", i, w.Code, w.Header().Get("Retry-After"), w.Body.String())
		}
	}
	for i := 1; i <= 3; i++ {
		if w := once(peer, "nobody", testPassword); !isShed(w) {
			t.Fatalf("unknown name, shed check %d: %d %s; must match the known name's 503", i, w.Code, w.Body.String())
		}
	}
	shed.Store(false)
	if w := settled(peer, "frank", testPassword); w.Code != http.StatusOK {
		t.Fatalf("sign-in after shed checks: %d %s; shed checks were counted as failures", w.Code, w.Body.String())
	}
	if w := settled(peer, "nobody", testPassword); w.Code != http.StatusUnauthorized {
		t.Fatalf("unknown name once the budget is free: %d %s", w.Code, w.Body.String())
	}

	// An exhausted account window costs a check against the dummy hash, so it sheds like the
	// rest instead of answering 401 while an unknown name answers 503.
	const other = "198.51.100.8:41000"
	for i := 1; i <= 10; i++ {
		if w := settled(other, "heidi", "WrongPass123!"); w.Code != http.StatusUnauthorized {
			t.Fatalf("wrong password %d: %d %s", i, w.Code, w.Body.String())
		}
	}
	// Repeated shed checks at the full window refund only their own reservation, so they never
	// reopen it: afterwards both the right and a wrong password are still refused.
	shed.Store(true)
	for i := 1; i <= 5; i++ {
		if w := once(other, "heidi", testPassword); !isShed(w) {
			t.Fatalf("exhausted window, shed check %d: %d %s; must match an unknown name's 503", i, w.Code, w.Body.String())
		}
	}
	shed.Store(false)
	for _, pass := range []string{testPassword, "WrongPass123!"} {
		if w := settled(other, "heidi", pass); w.Code != http.StatusUnauthorized {
			t.Fatalf("exhausted window once the budget is free (%s): %d %s; shed checks reopened the window", pass, w.Code, w.Body.String())
		}
	}
}

// A shed check on change-password is likewise not a strike: the per-user window (5/min) is
// refunded, so a busy server cannot spend a user's attempts on a password it never checked.
func TestShedChangePasswordIsNotAStrike(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()
	user := createLocalUser(t, st, "usr_grace", "grace")
	_, token, err := auth.NewSessionManager(st, cfg.Security).IssueSession(ctx, httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/auth/login", nil), user)
	if err != nil {
		t.Fatal(err)
	}
	shed := shedVerifier(srv)
	change := func() *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"current_password": testPassword, "new_password": "ReplacementPassword456!"})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/change-password", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.RemoteAddr = "203.0.113.58:41000"
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	// More shed checks than the per-user window (5) admits, under the per-IP 10.
	for i := 1; i <= 8; i++ {
		if w := change(); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Fatalf("shed change %d: %d %q %s", i, w.Code, w.Header().Get("Retry-After"), w.Body.String())
		}
	}
	shed.Store(false)
	if w := change(); w.Code != http.StatusOK {
		t.Fatalf("change after shed checks: %d %s; shed checks were counted as strikes", w.Code, w.Body.String())
	}
}
