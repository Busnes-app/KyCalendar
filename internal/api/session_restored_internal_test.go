package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// back is what KyIdentity's logout says when only its restore ended the login.
var back = map[string]any{"ky_restored": true}

func newHostedPauseWorld(t *testing.T) *pauseWorld {
	w := newPauseWorld(t)
	w.s.config.Tenancy.Multi = true
	return w
}

// browserAsks sends the browser's session cookie, and a bearer token if there is one.
func (w *pauseWorld) browserAsks(path, bearer string) (int, map[string]any) {
	w.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.AddCookie(w.web)
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	w.s.ServeHTTP(rec, r)
	got := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		w.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
	}
	return rec.Code, got
}

// keepsKey checks what the page goes by: its key stays only if the answers say that KyIdentity was restored.
func (w *pauseWorld) keepsKey(when string, want bool) {
	w.Helper()
	wantStatus, code := http.StatusUnauthorized, "session_revoked"
	if want {
		// Never a 401 or authenticated: false, on which a page from before this answer deletes its key.
		wantStatus, code = http.StatusForbidden, "session_restored"
	}
	for _, path := range []string{"/api/calendars", "/api/booking-types"} {
		if status, got := w.browserAsks(path, ""); status != wantStatus || got["code"] != code {
			w.Errorf("%s: %s: %d %v, want %d %s", when, path, status, got, wantStatus, code)
		}
	}
	status, got := w.browserAsks("/api/auth/me", "")
	if want && (status != wantStatus || got["code"] != code || got["authenticated"] != nil) ||
		!want && (status != http.StatusOK || got["authenticated"] != false || len(got) != 1) {
		w.Errorf("%s: /api/auth/me: %d %v, want restored %v", when, status, got, want)
	}
}

// A browser keeps its calendar key only after a logout whose verified token says so, and not once anything
// stricter ended the login or the account, in either order.
func TestOnlyARestoreLetsTheBrowserKeepItsKey(t *testing.T) {
	var w *pauseWorld
	restored := func(sid string) { w.Helper(); w.deliver(w.logout(sid, "sign_in_again", back)) }
	stricter := map[string]func(sid string){
		"access revoked":            func(sid string) { w.deliver(w.logout(sid, "access_revoked")) },
		"access revoked, all":       func(string) { w.deliver(w.logout("", "access_revoked")) },
		"access revoked, with both": func(sid string) { w.deliver(w.logout(sid, "access_revoked", back)) },
		"signed out":                func(sid string) { w.deliver(w.logout(sid, "")) },
		"sign in again":             func(sid string) { w.deliver(w.logout(sid, "sign_in_again")) },
		"an unknown reason":         func(sid string) { w.deliver(w.logout(sid, "something_new", back)) },
		"the word true":             func(sid string) { w.deliver(w.logout(sid, "sign_in_again", map[string]any{"ky_restored": "true"})) },
		"signed out here": func(string) {
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r.AddCookie(w.web)
			if err := w.s.sessions.RevokeSession(t.Context(), httptest.NewRecorder(), r); err != nil {
				t.Fatal(err)
			}
		},
		"disabled": func(string) {
			w.update("user.updated", false, "access_ended")
			w.update("user.updated", true, "")
		},
	}
	for name, end := range stricter {
		w = newHostedPauseWorld(t)
		for _, subject := range []bool{false, true} {
			w.signIn()
			sid := w.sid("web")
			if subject {
				sid = ""
			}
			restored(sid)
			w.keepsKey(name+": restored", true)
			w.keepsKey(name+": asked again", true)
			restored(sid)
			w.keepsKey(name+": told again", true)
			end(w.sid("web"))
			w.keepsKey(name+", after the restore", false)
			restored(sid)
			w.keepsKey(name+", and a late copy", false)

			w.signIn()
			end(w.sid("web"))
			w.keepsKey(name, false)
			restored(w.sid("web"))
			w.keepsKey(name+", before the restore", false)
		}
	}
	w = newHostedPauseWorld(t)
	w.deliver(w.logout(w.sid("phone"), "sign_in_again", back))
	w.want("the phone's login", 200, "", 401, "session_expired")
	restored(w.sid("web"))
	w.keepsKey("the browser's login", true)
	if status, got := w.browserAsks("/api/calendars", w.phone); status != http.StatusUnauthorized || got["code"] != "session_expired" {
		t.Errorf("a phone's token beside the cookie: %d %v", status, got)
	}
	if status, got := w.browserAsks("/api/calendars", "unknown"); status != http.StatusUnauthorized || got["code"] != "session_revoked" {
		t.Errorf("an unknown token beside the cookie: %d %v", status, got)
	}
	if status, got := w.browserAsks("/api/auth/me", "unknown"); status != http.StatusOK || len(got) != 1 || got["authenticated"] != false {
		t.Errorf("an unknown token beside the cookie: /api/auth/me: %d %v", status, got)
	}
	w.s.config.Tenancy.Multi = false
	if status, got := w.browserAsks("/api/auth/me", ""); status != http.StatusOK || len(got) != 1 || got["authenticated"] != false {
		t.Errorf("self-hosted, with a note: %d %v", status, got)
	}
	w.s.config.Tenancy.Multi = true
	w.signIn()
	w.works("signed in again")
}

// Another provider says nothing about a restore, and no browser of a self-hosted server holds a key.
func TestOnlyAHostedServerWithKyIdentityNotesARestore(t *testing.T) {
	for name, c := range map[string]struct {
		kind string
		self bool
		want bool
	}{"hosted": {sso.KindKyIdentity, false, true}, "another provider": {sso.KindOIDC, false, false}, "self-hosted": {sso.KindKyIdentity, true, false}} {
		w := newHostedPauseWorld(t)
		p := sso.NewProvider(c.kind, "Acme", w.idp.URL, "kc", "", w.idp.Client())
		p.Binding = w.s.signin.Load().Binding
		w.s.signin.Store(p)
		w.s.config.Tenancy.Multi = !c.self
		w.deliver(w.logout(w.sid("web"), "sign_in_again", back))
		if c.self {
			if status, got := w.browserAsks("/api/calendars", ""); status != http.StatusUnauthorized || got["code"] != nil {
				t.Errorf("%s: %d %v", name, status, got)
			}
			w.s.config.Tenancy.Multi = true
		}
		w.keepsKey(name, c.want)
	}
}

type notesDown struct{ store.Store }

func (d notesDown) Sessions() store.SessionStore { return notesDownSessions{d.Store.Sessions()} }

type notesDownSessions struct{ store.SessionStore }

func (notesDownSessions) SignInRestored(context.Context, string, time.Time) (bool, error) {
	return false, errors.New("injected")
}

// Not knowing is no answer: the page neither drops its key nor takes itself for signed out.
func TestAnUnknownEndIsUnavailable(t *testing.T) {
	w := newHostedPauseWorld(t)
	w.deliver(w.logout(w.sid("web"), "sign_in_again", back))
	w.s.store = notesDown{w.s.store}
	for _, path := range []string{"/api/calendars", "/api/auth/me"} {
		if status, got := w.browserAsks(path, ""); status != http.StatusServiceUnavailable || got["authenticated"] != nil {
			t.Errorf("%s: %d %v, want 503", path, status, got)
		}
	}
}

// idle makes the browser's sign-in one that nobody used for longer than a session may be idle, hours old by
// now, and runs the daily clean-up.
func (w *pauseWorld) idle(hours int) {
	w.Helper()
	made := w.clock().UTC().Add(-time.Duration(hours) * time.Hour)
	res, err := rawSQL(w.T, w.s).Exec(`UPDATE sessions SET created_at = $1, expires_at = $2, hard_expires_at = $3 WHERE NOT native`,
		made, made.Add(8*time.Hour), made.Add(24*time.Hour))
	if err != nil {
		w.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		w.Fatalf("%d browser sessions (%v), want 1", n, err)
	}
	if err := w.s.store.Sessions().CleanExpiredSessions(w.Context()); err != nil {
		w.Fatal(err)
	}
}

// A browser that was away while the servers stood still keeps its key as well, within the day after its
// sign-in. It must not ask before the logout is there: then it hears that its sign-in is over.
func TestAnIdleBrowserKeepsItsKeyAfterARestore(t *testing.T) {
	for name, c := range map[string]struct {
		hours int
		first func(*pauseWorld)
		want  bool
	}{
		"9 hours":                       {9, func(*pauseWorld) {}, true},
		"25 hours":                      {25, func(*pauseWorld) {}, false},
		"9 hours, after a plain logout": {9, func(w *pauseWorld) { w.deliver(w.logout(w.sid("web"), "sign_in_again")) }, false},
		"9 hours, asked before it":      {9, func(w *pauseWorld) { w.keepsKey("before the logout", false) }, false},
		"9 hours, after another organization's logout": {9, func(w *pauseWorld) {
			for _, more := range []map[string]any{nil, back} {
				if r := postLogout(w.s, w.logoutNaming("org-b", w.sid("web"), "sign_in_again", more, map[string]any{"sub": "nobody"})); r.Code == http.StatusOK {
					w.Errorf("a token of another organization: %d %s", r.Code, r.Body)
				}
			}
		}, true},
	} {
		for _, bySID := range []bool{true, false} {
			w := newHostedPauseWorld(t)
			w.idle(c.hours)
			c.first(w)
			sid := ""
			if bySID {
				sid = w.sid("web")
			}
			w.deliver(w.logout(sid, "sign_in_again", back))
			w.keepsKey(name, c.want)
		}
	}
}
