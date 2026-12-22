package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// partlyDown is a store whose sign-in statements fail one kind at a time.
type partlyDown struct {
	store.Store
	driver                                 string
	lookup, issue, change, captcha, window atomic.Bool
	windowKey                              string       // window fails for the keys that start with it
	sessions                               atomic.Int32 // from the nth session lookup on, all fail; 0: none
	taken, refused                         atomic.Int32 // counters taken for an account, and found full
}

func (p *partlyDown) Driver() string               { return p.driver }
func (p *partlyDown) Users() store.UserStore       { return downUsers{p.Store.Users(), p} }
func (p *partlyDown) Sessions() store.SessionStore { return downSessions{p.Store.Sessions(), p} }
func (p *partlyDown) Coordination() store.CoordinationStore {
	return downWindows{p.Store.Coordination(), p}
}

type downUsers struct {
	store.UserStore
	p *partlyDown
}

func (u downUsers) GetUserByUsername(ctx context.Context, name string) (*store.User, error) {
	if u.p.lookup.Load() {
		return nil, errInjected
	}
	return u.UserStore.GetUserByUsername(ctx, name)
}

func (u downUsers) CompletePasswordChange(ctx context.Context, id, old, hash, ip string) error {
	if u.p.change.Load() {
		return errInjected
	}
	return u.UserStore.CompletePasswordChange(ctx, id, old, hash, ip)
}

type downSessions struct {
	store.SessionStore
	p *partlyDown
}

func (s downSessions) GetSession(ctx context.Context, hash string) (*store.Session, error) {
	if n := s.p.sessions.Load(); n == 1 {
		return nil, errInjected
	} else if n > 1 {
		s.p.sessions.Add(-1)
	}
	return s.SessionStore.GetSession(ctx, hash)
}

func (s downSessions) CreateSession(ctx context.Context, sess *store.Session, c store.Credentials) error {
	if s.p.issue.Load() {
		return errInjected
	}
	return s.SessionStore.CreateSession(ctx, sess, c)
}

type downWindows struct {
	store.CoordinationStore
	p *partlyDown
}

func (w downWindows) TakeAttempt(ctx context.Context, key string, limit int, window time.Duration) (int64, time.Duration, bool, error) {
	if strings.HasPrefix(key, "acct:login:") {
		w.p.taken.Add(1)
	}
	if w.p.window.Load() && strings.HasPrefix(key, w.p.windowKey) {
		return 0, 0, false, errInjected
	}
	gen, left, ok, err := w.CoordinationStore.TakeAttempt(ctx, key, limit, window)
	if err == nil && !ok {
		w.p.refused.Add(1)
	}
	return gen, left, ok, err
}

func (w downWindows) SpendChallenge(ctx context.Context, salt string, expiresMs int64) (bool, error) {
	if w.p.captcha.Load() {
		return false, errInjected
	}
	return w.CoordinationStore.SpendChallenge(ctx, salt, expiresMs)
}

func signInOnce(srv http.Handler, peer, name, pass, captcha string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"username": name, "password": pass, "captcha_token": captcha})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = peer
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

// A database that cannot answer a sign-in is 503, never a wrong password or too many attempts, and
// spends none of the account's ten. The right password, a wrong one, an unknown name and an account
// without a password get the same answer after the same work, so it tells no accounts apart.
func TestSignInWhileTheDatabaseFailsIs503ForEveryName(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, driver string
		down         func(*partlyDown) *atomic.Bool
		key          string
	}{
		{"the user lookup, SQLite", "sqlite", func(p *partlyDown) *atomic.Bool { return &p.lookup }, ""},
		{"the user lookup, PostgreSQL", "postgres", func(p *partlyDown) *atomic.Bool { return &p.lookup }, ""},
		{"the account's counter", "postgres", func(p *partlyDown) *atomic.Bool { return &p.window }, "acct:login:"},
		{"the address's counter", "postgres", func(p *partlyDown) *atomic.Bool { return &p.window }, "ip:login:"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, st, cfg := setupTestServer(t)
			p := &partlyDown{Store: st, driver: c.driver, windowKey: c.key}
			srv := api.NewServer(cfg, p)
			t.Cleanup(srv.Close)
			createLocalUser(t, st, "usr_ivan", "ivan")
			if err := st.Users().CreateUser(context.Background(), &store.User{ID: "usr_judy", Username: "judy", Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
				t.Fatal(err)
			}
			var derived atomic.Int32
			api.SetPasswordVerifierForTest(srv, func(plaintext, _ string) (bool, error) {
				derived.Add(1)
				return plaintext == testPassword, nil
			})
			down := c.down(p)
			down.Store(true)
			var first string
			for i := range 12 { // more than the account's ten, under the address's twenty
				who := [][2]string{{"ivan", testPassword}, {"ivan", "WrongPass123!"}, {"nobody", testPassword}, {"judy", testPassword}}[i%4]
				w := signInOnce(srv, "198.51.100.20:4000", who[0], who[1], "")
				waits(t, who[0], w)
				if first == "" {
					first = w.Body.String()
				}
				if w.Body.String() != first {
					t.Errorf("%s answers %q, the first name %q", who[0], w.Body.String(), first)
				}
			}
			for range 8 { // nothing but the right name
				waits(t, "ivan", signInOnce(srv, "198.51.100.21:4000", "ivan", "WrongPass123!", ""))
			}
			if n := derived.Load(); n != 0 {
				t.Errorf("%d password checks for sign-ins the database never answered", n)
			}
			down.Store(false)
			for _, peer := range []string{"198.51.100.20:4000", "198.51.100.21:4000"} {
				if w := signInOnce(srv, peer, "ivan", testPassword, ""); w.Code != http.StatusOK {
					t.Errorf("sign-in from %s once it answers: %d %s", peer, w.Code, w.Body.String())
				}
			}
		})
	}
}

// On PostgreSQL every name takes one counter in the database, so its failure or its cost tells no
// accounts apart; unknown names never run out of theirs, as before.
func TestSignInCountsEveryNameAlike(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	p := &partlyDown{Store: st, driver: "postgres"}
	srv := api.NewServer(cfg, p)
	t.Cleanup(srv.Close)
	createLocalUser(t, st, "usr_ivan", "ivan")
	api.SetPasswordVerifierForTest(srv, func(string, string) (bool, error) { return false, nil })
	for _, name := range []string{"ivan", "nobody", "somebody"} {
		p.taken.Store(0)
		if w := signInOnce(srv, "198.51.100.22:4000", name, "WrongPass123!", ""); w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body.String())
		}
		if n := p.taken.Load(); n != 1 {
			t.Errorf("%s took %d counters, want 1", name, n)
		}
	}
	for range 11 { // past an account's ten: a full counter costs a second statement
		signInOnce(srv, "198.51.100.22:4000", "nobody", "WrongPass123!", "")
	}
	if n := p.refused.Load(); n != 0 {
		t.Errorf("unknown names found their counter full %d times", n)
	}
}

// The right password with no session to show for it, and a solved puzzle the database cannot mark as
// used, are 503 too.
func TestSignInSessionAndPuzzleFailuresAre503(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	cfg.Captcha.Provider, cfg.Captcha.DifficultyPoW = "pow", 10
	p := &partlyDown{Store: st, driver: "postgres"}
	srv := api.NewServer(cfg, p)
	t.Cleanup(srv.Close)
	createLocalUser(t, st, "usr_ivan", "ivan")
	api.SetPasswordVerifierForTest(srv, func(plaintext, _ string) (bool, error) { return plaintext == testPassword, nil })
	const peer = "198.51.100.23:4000"
	solve := func() string { return solvePoW(t, srv) }
	p.captcha.Store(true)
	token := solve()
	waits(t, "a solved puzzle", signInOnce(srv, peer, "ivan", testPassword, token))
	if w := signInOnce(srv, peer, "ivan", testPassword, "not a solution"); w.Code != http.StatusForbidden {
		t.Errorf("a wrong solution: %d %s", w.Code, w.Body.String())
	}
	p.captcha.Store(false)
	p.issue.Store(true)
	for range 11 { // refunded: more than the account's ten
		waits(t, "the right password", signInOnce(srv, peer, "ivan", testPassword, solve()))
	}
	p.issue.Store(false)
	if w := signInOnce(srv, peer, "ivan", testPassword, solve()); w.Code != http.StatusOK {
		t.Errorf("once it answers: %d %s", w.Code, w.Body.String())
	}
}

// Changing a password and confirming a recent sign-in follow the same rule: neither a failed session
// lookup nor a failed counter reads as signed out, a wrong password or too many attempts.
func TestPasswordChangeAndStepUpWhileTheDatabaseFailsAre503(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	p := &partlyDown{Store: st, driver: "postgres"}
	srv := api.NewServer(cfg, p)
	t.Cleanup(srv.Close)
	user := createLocalUser(t, st, "usr_ivan", "ivan")
	_, token, err := auth.NewSessionManager(st, cfg.Security).IssueSession(t.Context(), httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/auth/login", nil), user)
	if err != nil {
		t.Fatal(err)
	}
	peer := 30
	change := func() *httptest.ResponseRecorder {
		peer++ // the address's own ten a minute are not under test
		req := httptest.NewRequest(http.MethodPost, "/api/auth/change-password", strings.NewReader(`{"current_password":"`+testPassword+`","new_password":"ReplacementPassword456!"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.RemoteAddr = "198.51.100." + string(rune('0'+peer/10)) + string(rune('0'+peer%10)) + ":4000"
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	p.sessions.Store(1)
	waits(t, "change, session lookup", change())
	p.sessions.Store(0)
	p.window.Store(true)
	for _, p.windowKey = range []string{"ip:password-change:", "acct:password-change:"} {
		waits(t, "change, counter "+p.windowKey, change())
	}
	p.window.Store(false)
	p.change.Store(true)
	for range 6 { // given back: more than the account's five
		waits(t, "change, write", change())
	}
	p.change.Store(false)
	if w := change(); w.Code != http.StatusOK {
		t.Errorf("change once it answers: %d %s", w.Code, w.Body.String())
	}

	admin := loginAs(t, srv, st, "root", "admin")
	stepUp := func() *httptest.ResponseRecorder {
		return call(t, srv, http.MethodPost, "/api/admin/users/usr_ivan/disable", "", admin)
	}
	// The request looks its session up several times, last for the step-up: whichever lookup fails.
	for n := int32(1); ; n++ {
		p.sessions.Store(n)
		w := stepUp()
		if w.Code == http.StatusOK || w.Code == http.StatusNoContent {
			if n < 3 {
				t.Errorf("only %d session lookups: the step-up's was not reached", n-1)
			}
			break
		}
		if waits(t, "step-up", w); t.Failed() || n == 10 {
			t.Fatalf("session lookup %d failing", n)
		}
	}
}
