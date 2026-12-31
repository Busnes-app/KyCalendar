package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

const calendarClient = "kycalendar" // the only client ID with a keyring sign-in

// browser is alice's: it keeps cookies between requests and mirrors ky_csrf, as the page does.
type browser struct {
	*pauseWorld
	jar map[string]string
	pk  string
}

// newBrowser is a hosted server and a browser that signed in there.
func newBrowser(t *testing.T) *browser {
	t.Helper()
	w := newHostedPauseWorld(t)
	p := sso.NewProvider(sso.KindKyIdentity, "KyIdentity", w.idp.URL, calendarClient, "", w.idp.Client())
	p.Binding = w.s.signin.Load().Binding
	w.s.signin.Store(p)
	key, err := xwing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	b := &browser{pauseWorld: w, jar: map[string]string{}, pk: base64.RawURLEncoding.EncodeToString(key.Public().Bytes())}
	b.me("before the first sign-in", 200, "", false)
	b.signsIn("the first sign-in")
	return b
}

func (b *browser) ask(method, path, body string, header ...string) *httptest.ResponseRecorder {
	b.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(auth.HeaderCSRF, b.jar[auth.CSRFCookieName])
	}
	for name, value := range b.jar {
		r.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	b.s.ServeHTTP(rec, r)
	for _, c := range rec.Result().Cookies() {
		if c.Value == "" || c.MaxAge < 0 {
			delete(b.jar, c.Name)
		} else {
			b.jar[c.Name] = c.Value
		}
	}
	return rec
}

func (b *browser) start(header ...string) *httptest.ResponseRecorder {
	b.Helper()
	body, _ := json.Marshal(map[string]any{"keyring_pk": b.pk, "return_to": "/calendar", "auto": false})
	return b.ask(http.MethodPost, "/api/sso/kysignon/login", string(body), header...)
}

// starts checks the answer to a sign-in start: 200, or that status with code.
func (b *browser) starts(when string, want int, code string, header ...string) {
	b.Helper()
	rec := b.start(header...)
	var got struct{ Code string }
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != want || got.Code != code {
		b.Errorf("%s: start: %d %s, want %d %q", when, rec.Code, rec.Body, want, code)
	}
}

func (b *browser) me(when string, want int, code string, signedIn bool) {
	b.Helper()
	rec := b.ask(http.MethodGet, "/api/auth/me", "")
	var got struct {
		Code          string
		Authenticated bool
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != want || got.Code != code || got.Authenticated != signedIn {
		b.Errorf("%s: /api/auth/me: %d %s, want %d %q, signed in %v", when, rec.Code, rec.Body, want, code, signedIn)
	}
}

// signsIn is the whole way to KyIdentity and back, with the cookies the browser holds.
func (b *browser) signsIn(when string) {
	b.Helper()
	rec := b.start()
	var got struct{ AuthorizeURL string }
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
		b.Fatalf("%s: start: %d %s", when, rec.Code, rec.Body)
	}
	target, err := url.Parse(got.AuthorizeURL)
	if err != nil {
		b.Fatal(err)
	}
	b.signIns++
	b.idp.sub, b.idp.sid, b.idp.iat, b.idp.nonce = "alice", b.sid("web"), b.clock(), target.Query().Get("nonce")
	b.idp.extra = map[string]any{"aud": calendarClient, "org_id": "org-a"}
	before := b.jar[auth.SessionCookieName]
	b.ask(http.MethodGet, "/api/sso/kysignon/callback?code=spent&state="+target.Query().Get("state"), "", "Sec-Fetch-Site", "cross-site")
	if now := b.jar[auth.SessionCookieName]; now == "" || now == before {
		b.Fatalf("%s: no new session", when)
	}
	b.me(when, 200, "", true)
}

// loggedOut is KyIdentity ending this browser's login.
func (b *browser) loggedOut(more map[string]any) {
	b.Helper()
	claims := map[string]any{"aud": calendarClient}
	maps.Copy(claims, more)
	b.deliver(b.logout(b.sid("web"), "sign_in_again", claims))
}

// holds plants value as the pre-session cookie, and its token as the page's.
func (b *browser) holds(value string) {
	b.jar[auth.PreSessionCookieName] = value
	b.jar[auth.CSRFCookieName] = auth.PreSessionCSRFToken(b.s.config.Security.SessionSecret, value)
}

// ownToken is the page holding its session's token.
func (b *browser) ownToken() {
	b.jar[auth.CSRFCookieName] = auth.SessionCSRFToken(b.s.config.Security.SessionSecret, b.jar[auth.SessionCookieName])
}

// A sign-in that ended at KyIdentity leaves its cookie in the browser. That one signs in again all the same,
// from the token /api/auth/me hands out.
func TestABrowserSignsInAgainAfterItsSessionEnded(t *testing.T) {
	for name, end := range map[string]func(*browser){
		"logout":     func(b *browser) { b.loggedOut(nil) },
		"never seen": func(b *browser) { b.jar[auth.SessionCookieName] = crypto.RandomHex(32) },
		"expired": func(b *browser) {
			past := time.Now().UTC().Add(-time.Minute)
			if _, err := rawSQL(t, b.s).Exec(`UPDATE sessions SET expires_at = $1, hard_expires_at = $1`, past); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBrowser(t)
			end(b)
			dead := b.jar[auth.SessionCookieName]
			b.holds("from an earlier page")
			b.starts("before the page asked", 200, "")
			b.me("ended", 200, "", false)
			if b.jar[auth.SessionCookieName] != dead {
				t.Fatal("the browser no longer sends the ended session's cookie: this test shows nothing")
			}
			b.starts("without a token", 403, "csrf_failed", auth.HeaderCSRF, "")
			b.starts("with another browser's token", 403, "csrf_failed", auth.HeaderCSRF, auth.PreSessionCSRFToken(b.s.config.Security.SessionSecret, "another"))
			b.signsIn("again")
		})
	}
}

// After a restore of KyIdentity the browser hears so as often as it asks, also with a sign-in under way in
// another tab, and signs in from there.
func TestABrowserSignsInAgainAfterARestore(t *testing.T) {
	b := newBrowser(t)
	b.loggedOut(back)
	b.me("restored", 403, "session_restored", false)
	b.me("a reload", 403, "session_restored", false)
	b.starts("left at KyIdentity", 200, "")
	b.me("another tab", 403, "session_restored", false)
	b.signsIn("again")
	b.starts("signed in", 200, "")
}

// A session that is there keeps its own token as the only one: with a pre-session's, somebody who planted that
// cookie could have the browser sign in anew.
func TestOnlyItsOwnTokenReplacesASession(t *testing.T) {
	for name, c := range map[string]struct {
		given func(*browser)
		me    int
		code  string
	}{
		"live": {func(*browser) {}, 200, ""},
		"of a stopped organization": {func(b *browser) {
			b.kyIdentitySays("suspended")
			b.s.SyncOrgs(t.Context())
		}, 403, "org_not_active"},
		"for an export": {func(b *browser) {
			b.kyIdentitySays("suspended", `,"export":true`)
			b.s.SyncOrgs(t.Context())
			if _, err := rawSQL(t, b.s).Exec(`UPDATE sessions SET export_only = $1 WHERE NOT native`, true); err != nil {
				t.Fatal(err)
			}
		}, 200, ""},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBrowser(t)
			c.given(b)
			b.holds("planted")
			b.starts("a pre-session's token", 403, "csrf_failed")
			b.starts("and an unknown bearer token", 403, "csrf_failed", "Authorization", "Bearer unknown")
			b.me("still there", c.me, c.code, c.me == 200)
			b.starts("the token from /api/auth/me", 200, "")
			b.ownToken()
			b.starts("its own token", 200, "")
		})
	}
}

// Only the first of several session cookies is looked up: an ended or empty one must not hide a live one.
func TestASecondSessionCookieIsNotOverlooked(t *testing.T) {
	b := newBrowser(t)
	const session, planted = auth.SessionCookieName + "=", "; " + auth.PreSessionCookieName + "=planted"
	live := "; " + session + b.jar[auth.SessionCookieName]
	b.holds("planted")
	unknown := session + crypto.RandomHex(32)
	b.starts("an unknown one", 200, "", "Cookie", unknown+planted)
	b.starts("an unknown one first", 403, "csrf_failed", "Cookie", unknown+live+planted)
	b.starts("an empty one", 200, "", "Cookie", session+planted)
	b.starts("an empty one first", 403, "csrf_failed", "Cookie", session+live+planted)
	b.me("still there", 200, "", true)
}

// Not knowing whether the session is over is 503, and never a start.
func TestAStartWaitsUntilTheSessionIsKnown(t *testing.T) {
	for name, c := range map[string]struct{ down, up string }{
		"no database": {`ALTER TABLE sessions RENAME TO sessions_away`, `ALTER TABLE sessions_away RENAME TO sessions`},
		"no word on the organization": {fmt.Sprintf(`UPDATE orgs SET seen_at = seen_at - %d`, int(store.OrgFresh.Seconds())+60),
			fmt.Sprintf(`UPDATE orgs SET seen_at = seen_at + %d`, int(store.OrgFresh.Seconds())+60)},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBrowser(t)
			b.holds("planted")
			exec := func(q string) {
				if _, err := rawSQL(t, b.s).Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			exec(c.down)
			b.starts("unknown", 503, "unavailable")
			b.starts("unknown, without a token", 403, "csrf_failed", auth.HeaderCSRF, "")
			exec(c.up)
			b.starts("known again", 403, "csrf_failed")
			b.me("known again", 200, "", true)
		})
	}
}

// signedOutOnly answers "signed out" for a session whose row it leaves in place.
type signedOutOnly struct {
	store.Store
	deletes bool // refuse the delete; else miss the account's installer record
}

func (d signedOutOnly) InstallerUserAllowed(ctx context.Context, u *store.User) (bool, error) {
	if !d.deletes {
		return false, store.ErrNotFound
	}
	return d.Store.InstallerUserAllowed(ctx, u)
}

func (d signedOutOnly) Sessions() store.SessionStore {
	if d.deletes {
		return noDeletes{d.Store.Sessions()}
	}
	return d.Store.Sessions()
}

type noDeletes struct{ store.SessionStore }

func (noDeletes) DeleteSession(context.Context, ...string) error { return errors.New("injected") }

// /api/auth/me says signed out also when the account's installer record is missing, or when the session of an
// account that ended could not be deleted. The session is there all the same.
func TestAStartWaitsWhileASignedOutSessionIsStillThere(t *testing.T) {
	for name, c := range map[string]struct {
		status  string
		deletes bool
		want    int // of a start once the store works again
		code    string
	}{
		"no installer record": {"active", false, 403, "csrf_failed"},
		"not deleted":         {"disabled", true, 200, ""},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBrowser(t)
			if _, err := rawSQL(t, b.s).Exec(`UPDATE users SET status = $1 WHERE id = $2`, c.status, b.alice.ID); err != nil {
				t.Fatal(err)
			}
			works := b.s.sessions
			b.s.sessions = auth.NewSessionManager(signedOutOnly{b.s.store, c.deletes}, b.s.config.Security)
			b.me("signed out", 200, "", false)
			b.starts("signed out", 503, "unavailable")
			b.s.sessions = works
			b.starts("known again", c.want, c.code)
		})
	}
}
