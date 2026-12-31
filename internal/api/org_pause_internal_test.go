package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// pauseWorld is a multi-tenant server where alice of org-a is signed in by browser and by phone,
// and a KyIdentity whose answer about org-a the test sets.
type pauseWorld struct {
	*testing.T
	s        *Server
	idp      *signingIdP
	list     *orgList
	alice    *store.User
	web      *http.Cookie
	phone    string // bearer token
	signIns  int    // names the logins: sid-web-1, sid-phone-1
	revision int
	events   int
	signed   time.Time      // when the last directory update was signed
	versions map[string]int // the directory revision of each event, by ID: a repeat has its first one's
}

func newPauseWorld(t *testing.T) *pauseWorld {
	t.Helper()
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-staff": "active"})
	s.config.SSO.Enabled, s.config.SSO.KySignOnHMACSecret = true, directorySecret
	w := &pauseWorld{T: t, s: s, idp: idp, list: &orgList{}, versions: map[string]int{}}
	idp.suite = w.list.serve
	w.kyIdentitySays("active")
	s.SyncOrgs(t.Context())
	w.signIn()
	return w
}

// clock is ahead by two seconds a sign-in, so that a logout of the logins before does not cover it.
func (w *pauseWorld) clock() time.Time {
	return time.Now().Add(time.Duration(2*w.signIns) * time.Second)
}

// signIn is alice signing in on both.
func (w *pauseWorld) signIn() {
	w.Helper()
	w.signIns++
	w.idp.extra = map[string]any{"org_id": "org-a"}
	w.web = ssoSession(ssoLoginAt(w.T, w.s, w.idp, "alice", w.sid("web"), w.clock()))
	alice, err := w.s.store.Users().GetUserBySSO(w.Context(), "kysignon", "alice")
	if err != nil || w.web == nil {
		w.Fatalf("alice: %+v %v", alice, err)
	}
	w.alice, w.phone = alice, crypto.RandomHex(32)
	now := w.clock().UTC()
	if err := w.s.store.Sessions().CreateSession(w.Context(), &store.Session{TokenHash: crypto.SHA256Hex([]byte(w.phone)), UserID: alice.ID, CreatedAt: now,
		ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(time.Hour), Native: true, SSOSID: ssoSID(w.s.signin.Load(), w.sid("phone"))}, alice.Credentials()); err != nil {
		w.Fatal(err)
	}
}

// sid names alice's newest login by who ("web" or "phone").
func (w *pauseWorld) sid(who string) string { return fmt.Sprintf("sid-%s-%d", who, w.signIns) }

// kyIdentitySays makes status KyIdentity's next answer about org-a, with further JSON fields.
func (w *pauseWorld) kyIdentitySays(status string, fields ...string) {
	w.revision++
	w.list.set(0, fmt.Sprintf(`{"id":"org-a","status":%q,"revision":%d,"enabled":true,"quotas":{}%s}`, status, w.revision, strings.Join(fields, "")))
	w.list.mu.Lock()
	w.list.revision = strconv.Itoa(w.revision)
	w.list.mu.Unlock()
}

func (w *pauseWorld) reads() int { return len(w.list.requests()) }

// want checks the browser and the phone on two routes each.
func (w *pauseWorld) want(when string, web int, webCode string, phone int, phoneCode string) {
	w.Helper()
	if web == http.StatusUnauthorized && w.s.hosted() {
		webCode = "session_revoked" // whatever ended it: the page drops its cached key on this code only
	}
	// The app goes by the two E2EE routes before it erases anything; a working sign-in needs a device there.
	paths := []string{"/api/calendars", "/api/booking-types"}
	if phone != 200 {
		paths = append(paths, "/api/e2ee/v1/calendars", "/api/e2ee/v1/accounts/me/wraps")
	}
	for _, path := range paths {
		browser := httptest.NewRequest(http.MethodGet, path, nil)
		browser.AddCookie(w.web)
		bearer := httptest.NewRequest(http.MethodGet, path, nil)
		bearer.Header.Set("Authorization", "Bearer "+w.phone)
		for _, c := range []struct {
			who  string
			req  *http.Request
			want int
			code string
		}{{"browser", browser, web, webCode}, {"phone", bearer, phone, phoneCode}} {
			rec := httptest.NewRecorder()
			w.s.ServeHTTP(rec, c.req)
			var got struct{ Code string }
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			if rec.Code != c.want || c.code != "" && got.Code != c.code {
				w.Errorf("%s: the %s on %s: %d %s, want %d %s", when, c.who, path, rec.Code, rec.Body, c.want, c.code)
			}
		}
	}
}

func (w *pauseWorld) works(when string) { w.Helper(); w.want(when, 200, "", 200, "") }
func (w *pauseWorld) paused(when string) {
	w.Helper()
	w.want(when, 403, "org_not_active", 403, "org_not_active")
}
func (w *pauseWorld) revoked(when string) { w.Helper(); w.want(when, 401, "", 401, "session_revoked") }

// expired: the sign-ins are over, but a phone keeps its copy and asks for a new one.
func (w *pauseWorld) expired(when string) {
	w.Helper()
	w.want(when, 401, "", 401, "session_expired")
}

// waiting: the organisation is deleted and its purge has yet to begin, so a phone keeps its token and asks again.
func (w *pauseWorld) waiting(when string) { w.Helper(); w.want(when, 401, "", 503, "") }

// signedOut: somebody ended the phone's sign-in on purpose, so it may erase, as in ended.
func (w *pauseWorld) signedOut(when string) { w.Helper(); w.want(when, 401, "", 401, "device_revoked") }

// ended: the account is disabled or gone.
func (w *pauseWorld) ended(when string) { w.Helper(); w.want(when, 401, "", 401, "account_revoked") }

// logout is KyIdentity's logout token for alice, of sid or of every login, with ky_reason reason.
func (w *pauseWorld) logout(sid, reason string, more ...map[string]any) string {
	w.Helper()
	return w.logoutNaming("org-a", sid, reason, more...)
}

// logoutNaming is that token for an org, with more claims; "" leaves the claim out.
func (w *pauseWorld) logoutNaming(org, sid, reason string, more ...map[string]any) string {
	w.Helper()
	claims := map[string]any{"iss": w.idp.URL, "aud": "kc", "sub": "alice", "jti": rand.Text(),
		"iat": w.clock().Unix(), "exp": w.clock().Add(2 * time.Minute).Unix(),
		"events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}}}
	if org != "" {
		claims["org_id"] = org
	}
	if sid != "" {
		claims["sid"] = sid
	}
	if reason != "" {
		claims["ky_reason"] = reason
	}
	for _, m := range more {
		maps.Copy(claims, m)
	}
	return w.idp.sign(w.T, "logout+jwt", claims)
}

func (w *pauseWorld) deliver(token string) {
	w.Helper()
	if r := postLogout(w.s, token); r.Code != http.StatusOK {
		w.Fatalf("logout: %d %s", r.Code, r.Body)
	}
}

// sign is when KyIdentity signs its next directory update: at least a second after the last one.
func (w *pauseWorld) sign() time.Time {
	w.signed = w.signed.Add(time.Second)
	if now := time.Now(); now.After(w.signed) {
		w.signed = now
	}
	return w.signed
}

// update is KyIdentity's directory update for alice.
func (w *pauseWorld) update(event string, active bool, reason string) {
	w.Helper()
	w.events++
	w.updateAs(fmt.Sprintf("pause-%d", w.events), event, active, reason)
}

func (w *pauseWorld) updateAs(id, event string, active bool, reason string) {
	w.Helper()
	w.updateNaming("org-a", id, event, active, reason)
}

func (w *pauseWorld) updateNaming(org, id, event string, active bool, reason string) {
	w.Helper()
	body := w.updateBody(org, id, active, reason)
	if code := directoryEventAt(w.Context(), w.T, w.s, w.sign(), event, id, body); code != http.StatusNoContent {
		w.Fatalf("%s active=%v %s: %d", event, active, reason, code)
	}
}

func (w *pauseWorld) updateBody(org, id string, active bool, reason string) map[string]any {
	body := scimBody("alice", org, active, "alice")
	if w.versions[id] == 0 {
		w.versions[id] = len(w.versions) + 1
	}
	body["meta"] = map[string]any{"version": fmt.Sprintf(`W/"%d"`, w.versions[id])}
	if reason != "" {
		body["ky_reason"] = reason
	}
	return body
}

// A suspended organisation, or one whose deletion is scheduled, is refused as org_not_active and its
// sign-ins work again when it is back. Someone disabled meanwhile is told that the account ended, and
// a phone may erase. A deleted organisation's phones hear nothing final until its purge begins
// (TestAPhoneLearnsOnlyFromTheFinalPurge).
func TestASuspendedOrgsSignInsPauseAndComeBack(t *testing.T) {
	w := newPauseWorld(t)
	w.works("before")
	for _, status := range []string{"suspended", "deletion_scheduled"} {
		w.kyIdentitySays(status)
		w.s.SyncOrgs(t.Context())
		w.paused(status)
		me := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
		me.AddCookie(w.web)
		if rec := httptest.NewRecorder(); true {
			w.s.ServeHTTP(rec, me)
			cookies := rec.Result().Cookies()
			if rec.Code != http.StatusForbidden || rec.Header().Get("Cache-Control") != "no-store" || len(cookies) != 1 || cookies[0].Name != auth.CSRFCookieName {
				t.Fatalf("%s: /api/auth/me: %d %s, cookies %v", status, rec.Code, rec.Body, cookies)
			}
			// It keeps the session and hands out the token to sign in again with, which the browser may have lost.
			again := httptest.NewRequest(http.MethodPost, "/", nil)
			again.AddCookie(w.web)
			again.Header.Set(auth.HeaderCSRF, cookies[0].Value)
			if !w.s.sessions.ValidateCSRF(again) {
				t.Errorf("%s: the token is not this session's", status)
			}
		}
		w.kyIdentitySays("active")
		w.s.SyncOrgs(t.Context())
		w.works("after " + status)
	}
	if got := auditDetails(t, w.s, "platform.org_stopped"); len(got) != 2 {
		t.Errorf("audit rows of the two stops: %q", got)
	}

	w.kyIdentitySays("suspended")
	w.s.SyncOrgs(t.Context())
	w.update("user.updated", false, "access_ended")
	w.ended("disabled while suspended")

	d := newPauseWorld(t)
	d.kyIdentitySays("suspended")
	d.s.SyncOrgs(t.Context())
	d.kyIdentitySays("deleted")
	d.s.SyncOrgs(t.Context())
	d.waiting("deleted")
	first := d.phone
	now, late := time.Now().UTC(), crypto.RandomHex(32) // a sign-in whose session was written just after the deletion
	if err := d.s.store.Sessions().CreateSession(t.Context(), &store.Session{TokenHash: crypto.SHA256Hex([]byte(late)), UserID: d.alice.ID, CreatedAt: now,
		ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(time.Hour), Native: true}, d.alice.Credentials()); err != nil {
		t.Fatal(err)
	}
	d.phone = late
	d.waiting("signed in while it was deleted")
	d.update("user.updated", false, "access_ended")
	d.ended("disabled in a deleted organisation")
	d.alice.Status = "active"
	if err := d.s.store.Users().UpdateUser(t.Context(), d.alice); err != nil {
		t.Fatal(err)
	}
	if err := d.s.store.PurgeOrg(t.Context(), "org-staff", "org-a"); err != nil {
		t.Fatal(err)
	}
	d.ended("purged")
	d.phone = first
	d.ended("purged, signed out before")

	x := newPauseWorld(t) // disabled by a write that left the session behind
	x.alice.Status = "inactive"
	if err := x.s.store.Users().UpdateUser(t.Context(), x.alice); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/api/calendars", nil)
	r.Header.Set("Authorization", "Bearer "+x.phone)
	rec := httptest.NewRecorder()
	if x.s.ServeHTTP(rec, r); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "account_revoked") {
		t.Errorf("disabled with a session left: %d %s", rec.Code, rec.Body)
	}
}

// Nothing before an organisation's final purge tells a phone to erase: not a scheduled deletion, not its
// cancellation, not the deletion itself, which it can't be told of either: signed out now, it would never
// ask again. Once the purge has recorded that it began, it hears
// account_revoked, whatever is listed later and wherever the purge stops.
func TestAPhoneLearnsOnlyFromTheFinalPurge(t *testing.T) {
	w := newPauseWorld(t)
	poll := func(status string) {
		w.kyIdentitySays(status)
		w.s.SyncOrgs(t.Context())
	}
	purge := func() error { return w.s.store.PurgeOrg(t.Context(), "org-staff", "org-a") }
	without := func(table string) { // a purge that fails at table
		t.Helper()
		db := rawSQL(t, w.s)
		if _, err := db.Exec(`ALTER TABLE ` + table + ` RENAME TO away`); err != nil {
			t.Fatal(err)
		}
		if err := purge(); err == nil {
			t.Fatalf("purged without %s", table)
		}
		if _, err := db.Exec(`ALTER TABLE away RENAME TO ` + table); err != nil {
			t.Fatal(err)
		}
	}
	poll("deletion_scheduled")
	w.paused("scheduled")
	w.s.PurgeDeletedOrgs(t.Context())
	w.paused("scheduled, after a purge run")
	poll("active")
	w.works("cancelled")
	poll("deletion_scheduled")
	poll("deleted")
	w.waiting("deleted")
	without("audit_records")
	w.waiting("a purge that could not begin")
	without("calendars")
	w.ended("purge begun")
	poll("active")
	w.ended("listed as active during the purge")
	if err := purge(); err != nil {
		t.Fatal(err)
	}
	w.ended("purged")
	w.phone = crypto.RandomHex(32)
	w.want("another token", 401, "", 401, "")
	r := httptest.NewRequest(http.MethodGet, "/api/calendars", nil)
	r.Header.Set("Authorization", "Bearer "+w.phone)
	rec := httptest.NewRecorder()
	if w.s.ServeHTTP(rec, r); strings.Contains(rec.Body.String(), "account_revoked") {
		t.Errorf("a token nobody was given: %d %s", rec.Code, rec.Body)
	}
}

// A restored server forgets whose an ended sign-in was, but not of which organisation: when KyIdentity
// reports it deleted, the purge tells its phones. An operator's own purge never does, also if KyIdentity had
// only scheduled the deletion.
func TestARestoredServersPurgeTellsPhonesOnlyForKyIdentity(t *testing.T) {
	for who, want := range map[string]string{"KyIdentity": "account_revoked", "operator": "session_revoked",
		"operator, deletion scheduled before": "session_revoked"} {
		w := newPauseWorld(t)
		w.idp.suite = func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/suite/erased" { // read before the orgs after a restore: nobody
				fmt.Fprint(rw, `{"subjects":[]}`)
				return
			}
			w.list.serve(rw, r)
		}
		if strings.Contains(who, "scheduled") {
			w.kyIdentitySays("deletion_scheduled")
			w.s.SyncOrgs(t.Context())
		}
		if err := w.s.store.ResetAfterRestore(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.want(who+": restored", 401, "", 401, "session_revoked")
		if who == "KyIdentity" {
			w.kyIdentitySays("deleted")
			w.s.SyncOrgs(t.Context())
		} else if err := w.s.store.TombstoneOrg(t.Context(), "org-staff", "org-a"); err != nil {
			t.Fatal(err)
		}
		if who == "KyIdentity" {
			w.waiting(who + ": deleted")
		} else {
			w.revoked(who + ": deleted")
		}
		if err := w.s.store.PurgeOrg(t.Context(), "org-staff", "org-a"); err != nil {
			t.Fatal(err)
		}
		w.want(who+": purged", 401, "", 401, want)
		if err := w.s.store.ResetAfterRestore(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.want(who+": purged and restored again", 401, "", 401, want)
	}
}

// An operator deletes the organisation here before KyIdentity has reported it. If KyIdentity does so before
// the data is purged, its phones are told after all.
func TestKyIdentitysDeletionCountsAfterAnOperators(t *testing.T) {
	w := newPauseWorld(t)
	if err := w.s.store.ResetAfterRestore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := w.s.store.TombstoneOrg(t.Context(), "org-staff", "org-a"); err != nil {
		t.Fatal(err)
	}
	w.revoked("deleted by an operator")
	if err := w.s.store.ApplyOrgs(t.Context(), "org-staff", []store.MirroredOrg{{ID: "org-a", Status: "active", Revision: 99, Enabled: true, Quotas: `{}`}}, 99); err != nil {
		t.Fatal(err)
	}
	w.revoked("and listed as active")
	if err := w.s.store.ApplyOrgs(t.Context(), "org-staff", []store.MirroredOrg{{ID: "org-a", Status: "deleted", Revision: 100, Quotas: `{}`}}, 100); err != nil {
		t.Fatal(err)
	}
	w.waiting("reported deleted")
	if err := w.s.store.TombstoneOrg(t.Context(), "org-staff", "org-a"); err != nil {
		t.Fatal(err)
	}
	if err := w.s.store.PurgeOrg(t.Context(), "org-staff", "org-a"); err != nil {
		t.Fatal(err)
	}
	w.ended("purged")
}

// A purge begins only while KyIdentity still says deleted: one restored to before the deletion, one that
// refuses a cursor from before its restore and one that is away all stop it, and no phone is told.
func TestAPurgeAsksKyIdentityOnceMore(t *testing.T) {
	w := newPauseWorld(t)
	w.kyIdentitySays("deleted")
	w.s.SyncOrgs(t.Context())
	w.waiting("deleted")
	held := func(when string) {
		t.Helper()
		w.s.PurgeDeletedOrgs(t.Context())
		w.waiting(when)
		if _, err := w.s.store.Users().GetUserByID(t.Context(), w.alice.ID); err != nil {
			t.Fatalf("%s: alice's account: %v", when, err)
		}
	}
	deleted := w.list.orgs
	w.list.revision = ""
	w.list.set(http.StatusConflict, deleted)
	held("the cursor is refused")
	w.list.set(0, "")
	held("no longer listed")
	w.list.set(0, strings.Replace(deleted, `"deleted"`, `"suspended"`, 1))
	held("suspended, as after a restore")
	signin := w.s.signin.Swap(nil)
	held("no KyIdentity")
	w.s.signin.Store(signin)
	w.list.set(0, deleted)
	w.s.PurgeDeletedOrgs(t.Context())
	w.ended("still deleted")
	if n, err := strconv.Atoi(w.list.requests()[w.reads()-1]); err != nil || n != w.revision-1 {
		t.Errorf("asked from revision %d (%v), want %d", n, err, w.revision-1)
	}
}

// Disabling an account ends an expired sign-in too: whether the phone was told of the expiry before or
// not, and also when the cleanup had removed the session, it then hears that the account ended.
func TestAnExpiredSignInOfADisabledAccountEnds(t *testing.T) {
	for _, before := range []string{"no request", "a request", "the cleanup"} {
		w := newPauseWorld(t)
		phone := crypto.RandomHex(32)
		past := time.Now().UTC().Add(-time.Minute)
		if err := w.s.store.Sessions().CreateSession(t.Context(), &store.Session{TokenHash: crypto.SHA256Hex([]byte(phone)), UserID: w.alice.ID, CreatedAt: past.Add(-time.Hour),
			ExpiresAt: past, HardExpiresAt: past, Native: true, SSOSID: ssoSID(w.s.signin.Load(), "sid-expired")}, w.alice.Credentials()); err != nil {
			t.Fatal(err)
		}
		answers := func(code string) {
			t.Helper()
			for _, path := range []string{"/api/calendars", "/api/booking-types"} {
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("Authorization", "Bearer "+phone)
				rec := httptest.NewRecorder()
				var got struct{ Code string }
				if w.s.ServeHTTP(rec, r); rec.Code != http.StatusUnauthorized || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Code != code {
					t.Errorf("%s: %s: %d %s, want 401 %s", before, path, rec.Code, rec.Body, code)
				}
			}
		}
		switch before {
		case "a request":
			answers("session_expired")
		case "the cleanup":
			if err := w.s.store.Sessions().CleanExpiredSessions(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		w.update("user.updated", false, "access_ended")
		answers("account_revoked")
	}
}

// The logouts KyIdentity sends for a suspended organisation end nothing. They wait until this server
// knows the status. One that arrives after the resume finds nothing off and ends the sign-in as
// expired. The same logout without the reason ends what was kept, as done by hand.
func TestALogoutForAStoppedOrgEndsNothing(t *testing.T) {
	w := newPauseWorld(t)
	first := w.logout(w.sid("phone"), store.ReasonOrgNotActive)
	w.list.set(http.StatusBadGateway, "")
	if r := postLogout(w.s, first); r.Code != http.StatusServiceUnavailable || r.Header().Get("Retry-After") == "" {
		t.Fatalf("status unreadable: %d %s", r.Code, r.Body)
	}
	w.works("status unreadable")

	w.kyIdentitySays("suspended")
	w.deliver(first)
	w.paused("the same logout, sent again")

	reads := w.reads()
	w.deliver(w.logout(w.sid("web"), store.ReasonOrgNotActive))
	if n := w.reads() - reads; n != 0 {
		t.Errorf("%d reads for an organisation already known as stopped", n)
	}

	w.kyIdentitySays("active")
	w.s.SyncOrgs(t.Context())
	w.deliver(w.logout(w.sid("web"), store.ReasonOrgNotActive))
	w.want("a late logout after the resume", 401, "", 200, "")
	w.deliver(w.logout("", store.ReasonOrgNotActive))
	w.expired("a late logout of every sign-in after the resume")

	w.signIn()
	w.works("signed in again")
	w.deliver(w.logout("", ""))
	w.signedOut("the logout without a reason")
	if err := w.s.store.Users().RevokeSSOUser(t.Context(), w.alice.ID, true); err != nil {
		t.Fatal(err)
	}
	w.ended("signed out first, disabled later")
	for status, want := range map[string]int{"stale": http.StatusServiceUnavailable, "suspended": http.StatusUnauthorized, "active": http.StatusUnauthorized} {
		if _, err := rawSQL(t, w.s).Exec(fmt.Sprintf(`UPDATE orgs SET status = '%s' WHERE id = 'org-a'`, status)); err != nil {
			t.Fatal(err)
		}
		code := map[int]string{503: "unavailable", 401: "account_revoked"}[want]
		w.want("disabled, organisation "+status, 401, "", want, code)
	}
	if _, err := rawSQL(t, w.s).Exec(`UPDATE orgs SET status = 'active' WHERE id = 'org-a'`); err != nil {
		t.Fatal(err)
	}
	if err := w.s.store.Users().EnableKyIdentityUser(t.Context(), store.System, w.alice.ID, w.alice.SSOIssuer); err != nil {
		t.Fatal(err)
	}
	w.signedOut("enabled again") // known limit: the disabling itself may have sent that logout
	if err := w.s.store.Users().RevokeSSOUser(t.Context(), w.alice.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := rawSQL(t, w.s).Exec(`UPDATE native_session_tombstones SET user_id = ''`); err != nil {
		t.Fatal(err)
	}
	w.signedOut("a sign-in that ended before the server knew whose it was")
}

// A login that somebody ended on purpose, a lost phone's for example, is told as that, also when its session
// had ended for another reason before, and nothing later takes it back. KyIdentity says so with "access_revoked" or
// without a reason.
func TestAPhoneSignedOutByHandIsTold(t *testing.T) {
	for _, hand := range []string{"", "access_revoked"} {
		for _, subject := range []bool{false, true} {
			for _, before := range []string{"nothing", "an expiry the phone was told", "an expiry the cleanup found", "a stop", "a stop not known here", "an unknown reason"} {
				w := newPauseWorld(t)
				end := func(reason string) {
					w.Helper()
					if subject {
						w.deliver(w.logout("", reason))
						return
					}
					w.deliver(w.logout(w.sid("web"), reason))
					w.deliver(w.logout(w.sid("phone"), reason))
				}
				name := fmt.Sprintf("%q after %s, subject-wide %t", hand, before, subject)
				switch before {
				case "an expiry the phone was told":
					end("sign_in_again")
					w.expired(name)
				case "an expiry the cleanup found":
					end("sign_in_again")
					if err := w.s.store.Sessions().CleanExpiredSessions(t.Context()); err != nil {
						t.Fatal(err)
					}
				case "a stop":
					w.kyIdentitySays("suspended")
					end(store.ReasonOrgNotActive)
					w.paused(name)
				case "a stop not known here":
					end(store.ReasonOrgNotActive)
					w.expired(name)
				case "an unknown reason":
					end("something_new")
					w.revoked(name)
				}
				end(hand)
				w.signedOut(name)
				end("sign_in_again")
				end("something_new")
				w.update("user.updated", true, "")
				w.signedOut(name + ", and a later reason")
				w.update("user.updated", false, "")
				w.ended(name + ", then disabled")
			}
		}
	}
	w := newPauseWorld(t) // another login's logout, and the phone's own
	w.deliver(w.logout(w.sid("web"), ""))
	w.want("the browser signed out", 401, "", 200, "")
	r := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	r.Header.Set("Authorization", "Bearer "+w.phone)
	rec := httptest.NewRecorder()
	if w.s.ServeHTTP(rec, r); rec.Code != http.StatusOK {
		t.Fatalf("the phone signs out: %d %s", rec.Code, rec.Body)
	}
	w.revoked("the phone's own sign-out")
}

// Only KyIdentity says why a login ended. Another provider's logout, which never does, may as well be a timeout.
func TestOnlyKyIdentitysLogoutMeansByHand(t *testing.T) {
	for kind, told := range map[string]string{sso.KindKyIdentity: "device_revoked", sso.KindOIDC: "session_revoked"} {
		for _, subject := range []bool{false, true} {
			w := newPauseWorld(t)
			live := w.s.signin.Load()
			p := sso.NewProvider(kind, "Acme", w.idp.URL, "kc", "", w.idp.Client())
			p.Binding = live.Binding // the same logins
			w.s.signin.Store(p)
			sid := w.sid("phone")
			if subject {
				sid = ""
			}
			w.deliver(w.logout(sid, ""))
			if code, got := w.asks("/api/calendars"); code != 401 || got != told {
				t.Errorf("%s, subject-wide %t: %d %s, want %s", kind, subject, code, got, told)
			}
		}
	}
}

// asks is what the phone hears on path.
func (w *pauseWorld) asks(path string) (int, string) {
	w.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Header.Set("Authorization", "Bearer "+w.phone)
	rec := httptest.NewRecorder()
	w.s.ServeHTTP(rec, r)
	var got struct{ Code string }
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	return rec.Code, got.Code
}

// A logout of the whole account goes by when the provider checked the credentials, also for a sign-in that
// reached this server only after the logout was issued and had ended before the logout came.
func TestALogoutReachesASignInThatEndedBeforeIt(t *testing.T) {
	for name, c := range map[string]struct {
		verified time.Duration // from the logout's issue
		told     string
	}{"checked before": {-5 * time.Hour, "device_revoked"}, "checked after": {5 * time.Second, "session_revoked"}} {
		w := newPauseWorld(t)
		issued := time.Now().Add(-time.Minute).Truncate(time.Second)
		w.phone = crypto.RandomHex(32)
		token, now := crypto.SHA256Hex([]byte(w.phone)), time.Now().UTC()
		if err := w.s.store.Sessions().CreateSession(t.Context(), &store.Session{TokenHash: token, UserID: w.alice.ID, CreatedAt: issued.Add(c.verified).UTC(),
			ExpiresAt: now.Add(store.NativeSessionIdleTTL), HardExpiresAt: now.Add(store.NativeSessionTTL), Native: true}, w.alice.Credentials()); err != nil {
			t.Fatal(err)
		}
		if err := w.s.store.Sessions().DeleteSession(t.Context(), token); err != nil {
			t.Fatal(err)
		}
		w.deliver(w.idp.sign(t, "logout+jwt", map[string]any{"iss": w.idp.URL, "aud": "kc", "sub": "alice", "org_id": "org-a", "jti": rand.Text(),
			"iat": issued.Unix(), "exp": issued.Add(2 * time.Minute).Unix(), "events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}}}))
		if code, told := w.asks("/api/calendars"); code != 401 || told != c.told {
			t.Errorf("%s the logout: %d %s, want %s", name, code, told, c.told)
		}
	}
}

// An ended sign-in is told only by a logout that names its organisation, and one from before the server
// recorded whose it was and when it began is never told: its phone keeps its copy.
func TestALogoutReachesOnlyEndedSignInsItKnows(t *testing.T) {
	w := newPauseWorld(t)
	sid := w.sid("phone")
	w.deliver(w.logout("", "sign_in_again"))
	w.expired("a harmless logout")
	naming := func(org string) string {
		now := time.Now()
		return w.idp.sign(t, "logout+jwt", map[string]any{"iss": w.idp.URL, "aud": "kc", "sid": sid, "org_id": org, "jti": rand.Text(), "iat": now.Unix(),
			"exp": now.Add(time.Minute).Unix(), "events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}}})
	}
	w.deliver(naming("org-staff"))
	w.expired("a logout for another organisation")
	w.deliver(naming("org-a"))
	w.signedOut("a logout for theirs")

	for _, c := range []struct {
		before string
		clear  string
		told   func(string)
	}{
		{"migration 65", "sid_hash = '', device_id = '', created_at = NULL", w.expired},
		{"migration 61", "user_id = '', sid_hash = '', device_id = '', created_at = NULL, revoked = TRUE", w.revoked},
	} {
		w.signIn()
		w.deliver(w.logout("", "sign_in_again"))
		w.expired("before " + c.before)
		if _, err := rawSQL(t, w.s).Exec(`UPDATE native_session_tombstones SET by_hand = FALSE, ` + c.clear); err != nil {
			t.Fatal(err)
		}
		w.deliver(w.logout(w.sid("phone"), ""))
		w.deliver(w.logout("", ""))
		if err := w.s.store.E2EE().MarkDeviceRevoked(t.Context(), store.OrgOf(w.alice), w.alice.ID, "phone"); err != nil {
			t.Fatal(err)
		}
		c.told("ended before " + c.before)
	}
}

// A removed phone is refused while its session lives and told the same once it has ended. The browser's
// question who is signed in names no ended sign-in.
func TestARemovedPhoneIsToldAlsoAfterItsSession(t *testing.T) {
	w := newPauseWorld(t)
	want := func(when, path string, code int, told string) {
		t.Helper()
		if c, got := w.asks(path); c != code || got != told {
			t.Errorf("%s: %s: %d %q, want %d %q", when, path, c, got, code, told)
		}
	}
	if err := w.s.store.Sessions().BindNativeSessionDevice(t.Context(), crypto.SHA256Hex([]byte(w.phone)), "phone"); err != nil {
		t.Fatal(err)
	}
	if err := w.s.store.E2EE().MarkDeviceRevoked(t.Context(), store.OrgOf(w.alice), w.alice.ID, "phone"); err != nil {
		t.Fatal(err)
	}
	want("removed", "/api/calendars", 403, "device_revoked")
	want("removed", "/api/auth/me", 403, "device_revoked")
	w.deliver(w.logout(w.sid("phone"), "something_new"))
	want("removed, then ended", "/api/calendars", 401, "device_revoked")
	want("removed, then ended", "/api/auth/me", 200, "")
}

// A logout whose sign-ins could not be ended is spent. KyIdentity signs a new token for each attempt, and
// that one ends them.
func TestALogoutThatFailedIsRepeatedWithANewToken(t *testing.T) {
	w := newPauseWorld(t)
	down := &ssoDown{Store: w.s.store, step: "logout"}
	w.s.store = down
	first := w.logout(w.sid("phone"), "")
	for _, want := range []int{http.StatusInternalServerError, http.StatusBadRequest} {
		if r := postLogout(w.s, first); r.Code != want {
			t.Fatalf("%d %s, want %d", r.Code, r.Body, want)
		}
	}
	down.step = ""
	w.deliver(w.logout(w.sid("phone"), ""))
	if code, told := w.asks("/api/calendars"); code != 401 || told != "device_revoked" {
		t.Errorf("after the repeat: %d %s", code, told)
	}
}

// waiting returns once n calls of the function wait in its select.
func waiting(t *testing.T, n int, function string) {
	t.Helper()
	buf := make([]byte, 8<<20)
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
		found := 0
		for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			state, stack, _ := strings.Cut(g, "\n")
			frame, _, _ := strings.Cut(stack, "\n")
			if strings.Contains(state, "[select") && strings.Contains(frame, function+"(") {
				found++
			}
		}
		if found == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d calls wait in %s, want %d", found, function, n)
		}
	}
}

// Many logouts of one suspension share the status read, but never one that was already running when
// they arrived: its answer may be older than the suspension. Each read is answered once all of them
// wait for it, so the machine's speed doesn't matter.
func TestLogoutsOfAStoppedOrgShareALaterRead(t *testing.T) {
	defer func(w time.Duration) { orgAskWait = w }(orgAskWait)
	orgAskWait = 2 * time.Minute
	w := newPauseWorld(t)
	reached, release := make(chan struct{}, 99), make(chan struct{})
	answerAll := sync.OnceFunc(func() { close(release) })
	defer answerAll()
	var reads atomic.Int32
	w.idp.suite = func(rw http.ResponseWriter, r *http.Request) {
		n := reads.Add(1)
		reached <- struct{}{}
		<-release
		if n == 1 { // began before the suspension
			fmt.Fprint(rw, `{"orgs":[]}`)
			return
		}
		fmt.Fprint(rw, `{"orgs":[{"id":"org-a","status":"suspended","revision":9,"enabled":true,"quotas":{}}]}`)
	}
	tokens := make([]string, 20)
	for i := range tokens {
		tokens[i] = w.logout("", store.ReasonOrgNotActive)
	}
	var wg sync.WaitGroup
	wg.Go(func() { w.s.SyncOrgs(context.Background()) })
	<-reached
	for _, token := range tokens {
		wg.Go(func() {
			if r := postLogout(w.s, token); r.Code != http.StatusOK {
				t.Errorf("logout: %d %s", r.Code, r.Body)
			}
		})
	}
	waiting(t, len(tokens), "refreshStoppedOrg")
	release <- struct{}{}
	select {
	case <-reached: // they all left the first read before the second began
	case <-time.After(time.Minute):
		t.Fatal("no read began after the one that ran")
	}
	waiting(t, len(tokens), "refreshStoppedOrg")
	answerAll()
	wg.Wait()
	if n := reads.Load(); n != 2 {
		t.Errorf("%d reads, want the one that ran and one more", n)
	}
	w.paused("after the logouts")
}

// The app is turned off for a person, and their own update is late or lost: the organisation and the
// person still look active here. The logout then ends the sign-in it names, as expired, so that nothing
// goes on working and no phone erases its copy.
func TestAStopNotKnownHereExpiresTheSignIn(t *testing.T) {
	for _, subject := range []bool{false, true} {
		stop := func(w *pauseWorld) {
			w.Helper()
			if subject {
				w.deliver(w.logout("", store.ReasonOrgNotActive))
				return
			}
			w.deliver(w.logout(w.sid("web"), store.ReasonOrgNotActive))
			w.deliver(w.logout(w.sid("phone"), store.ReasonOrgNotActive))
		}
		w := newPauseWorld(t)
		sid := w.sid("web")
		stop(w)
		w.expired(fmt.Sprint("the person's update is missing, subject-wide ", subject))
		if r := ssoLogin(t, w.s, w.idp, "alice", sid); !subject && ssoSession(r) != nil {
			t.Error("a callback of the ended sign-in still signed in")
		}
		w.update("user.updated", false, store.ReasonOrgNotActive)
		w.expired("the late update")
		w.update("user.updated", true, "")
		w.expired("the old sign-ins after the return")

		w = newPauseWorld(t) // the update came first: everything is kept
		w.update("user.updated", false, store.ReasonOrgNotActive)
		stop(w)
		w.paused("the logout after the update")
		w.update("user.updated", true, "")
		w.works("resumed")
	}
	// A token may name the sid alone. A status that can't be judged yet is no stop.
	w := newPauseWorld(t)
	p := w.s.signin.Load()
	bySID := &sso.LogoutClaims{SessionID: w.sid("phone"), OrgID: "org-a"}
	if keep, err := w.s.logoutAlreadyRefused(t.Context(), p, bySID); keep || err != nil {
		t.Errorf("active, by sid: keep %t, %v", keep, err)
	}
	w.update("user.updated", false, store.ReasonOrgNotActive)
	if keep, err := w.s.logoutAlreadyRefused(t.Context(), p, bySID); !keep || err != nil {
		t.Errorf("paused, by sid: keep %t, %v", keep, err)
	}
	if _, err := rawSQL(t, w.s).Exec(`UPDATE orgs SET status = 'stale' WHERE id = 'org-a'`); err != nil {
		t.Fatal(err)
	}
	if keep, err := w.s.logoutAlreadyRefused(t.Context(), p, bySID); keep || err == nil {
		t.Errorf("status unknown: keep %t, %v", keep, err)
	}
}

// After a restore KyIdentity asks everyone to sign in again: the phone's session ends as expired, so
// it keeps its data. A reason this server does not know revokes.
func TestALogoutThatAsksForANewSignInExpires(t *testing.T) {
	for _, subject := range []bool{false, true} {
		w := newPauseWorld(t)
		sid := func() string {
			if subject {
				return "" // every login of alice
			}
			return w.sid("phone")
		}
		w.deliver(w.logout(w.sid("web"), "sign_in_again"))
		w.deliver(w.logout(sid(), "sign_in_again"))
		w.want(fmt.Sprint("subject-wide ", subject), 401, "", 401, "session_expired")
		w.signIn()
		w.works("signed in again")
		w.deliver(w.logout(w.sid("web"), "something_new"))
		w.deliver(w.logout(sid(), "something_new"))
		w.revoked("an unknown reason")
	}
}

// Turning the app off for an organisation reaches this server as an inactive update of each person.
// With that reason the person is refused and keeps everything; the next active update lifts it. An
// update that says their own access ended revokes, also from a pause.
func TestADirectoryUpdatePausesOrEndsAPerson(t *testing.T) {
	w := newPauseWorld(t)
	status := func() string {
		u, err := w.s.store.Users().GetUserByID(t.Context(), w.alice.ID)
		if err != nil {
			t.Fatal(err)
		}
		return u.Status
	}
	w.updateAs("off", "user.updated", false, store.ReasonOrgNotActive)
	w.paused("app off")
	if status() != store.AccountPaused {
		t.Fatalf("status %q", status())
	}
	if r := ssoLogin(t, w.s, w.idp, "alice", "sid-new"); r.Code != http.StatusForbidden || ssoSession(r) != nil {
		t.Errorf("sign-in while paused: %d %s", r.Code, r.Body)
	}
	if err := w.s.store.Users().EnableKyIdentityUser(t.Context(), store.System, w.alice.ID, w.alice.SSOIssuer); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("an administrator lifted the pause: %v", err)
	}
	w.updateAs("on", "user.updated", true, "")
	w.works("app on")
	w.update("user.updated", false, store.ReasonOrgNotActive)
	w.updateAs("on", "user.updated", true, "") // a replay
	w.paused("a replayed active update")
	w.update("user.updated", false, "access_ended")
	w.ended("access ended after the pause")
	w.update("user.updated", false, store.ReasonOrgNotActive)
	if status() != "inactive" {
		t.Errorf("a later pause gave an inactive person status %q", status())
	}

	for _, c := range []struct {
		event, reason string
	}{{"user.updated", ""}, {"user.updated", "something_new"}, {"user.deactivated", store.ReasonOrgNotActive}, {"user.deleted", store.ReasonOrgNotActive}} {
		w := newPauseWorld(t)
		w.update(c.event, false, c.reason)
		w.ended(c.event + " " + c.reason)
	}
}

// dropped is a replay guard under which a delivery fails right after its ID is recorded, and the ID
// can't be released either.
type dropped struct {
	syncauth.Forgetter
	fail func()
}

func (d dropped) Check(id string, at time.Time) error {
	defer d.fail()
	return d.Forgetter.Check(id, at)
}

func (dropped) Forget(string) {}

// A delivery sent again counts as a replay, also when the first one failed after its ID was recorded.
// It is applied if nothing newer was: a lifted pause isn't lost, and an old update changes nothing.
func TestAPauseFollowsTheNewestUpdate(t *testing.T) {
	w := newPauseWorld(t)
	w.updateAs("off", "user.updated", false, store.ReasonOrgNotActive)
	guard := w.s.directoryReplay
	failing, cancel := context.WithCancel(t.Context())
	w.s.directoryReplay = dropped{guard, cancel}
	if code := directoryEventAt(failing, t, w.s, w.sign(), "user.updated", "on", w.updateBody("org-a", "on", true, "")); code != http.StatusServiceUnavailable {
		t.Fatalf("the first delivery: %d", code)
	}
	w.s.directoryReplay = guard
	w.paused("the first delivery failed")
	w.updateAs("on", "user.updated", true, "")
	w.works("the same update again")

	w.updateAs("off", "user.updated", false, store.ReasonOrgNotActive)
	w.works("the old pause again")
	w.updateAs("off-2", "user.updated", false, store.ReasonOrgNotActive)
	w.updateAs("on", "user.updated", true, "")
	w.paused("the old activation again")

	w.versions["paired again"] = 100 // a new connector goes on above, as KyIdentity numbers by time
	if code := directoryEventAt(t.Context(), t, w.s, w.sign(), "user.updated", "paired again", w.updateBody("org-a", "paired again", true, "")); code != http.StatusNoContent {
		t.Fatalf("the new connector's update: %d", code)
	}
	w.works("the new connector's update")

	// Its secret is a new one too, so what the old connector signed can't pause anyone again.
	w.s.config.SSO.KySignOnHMACSecret = "the-secret-of-the-connector-that-was-paired-again"
	if code := directoryEventIn(t.Context(), t, w.s, "user.updated", "off-2", w.updateBody("org-a", "off-2", false, store.ReasonOrgNotActive)); code != http.StatusUnauthorized {
		t.Fatalf("the old connector's pause: %d, want 401", code)
	}
	w.works("the old connector's pause")
}

// A pause signed later counts whatever its number. An exact copy of an older delivery can then have the
// higher number, but not the newer signature.
func TestACopyOfAnOlderUpdateChangesNothing(t *testing.T) {
	w := newPauseWorld(t)
	send := func(at time.Time, id string, active bool, reason string) {
		t.Helper()
		if code := directoryEventAt(t.Context(), t, w.s, at, "user.updated", id, w.updateBody("org-a", id, active, reason)); code != http.StatusNoContent {
			t.Fatalf("%s: %d", id, code)
		}
	}
	now := time.Now()
	w.versions["off"], w.versions["on"], w.versions["renamed"], w.versions["off again"], w.versions["on again"] = 90, 91, 1, 2, 3
	send(now.Add(-time.Minute), "off", false, store.ReasonOrgNotActive)
	w.paused("off")
	send(now.Add(-30*time.Second), "on", true, "")
	w.works("the lift")
	send(now.Add(-20*time.Second), "renamed", true, "") // nothing to lift, so a lower number counts too
	send(now.Add(-time.Minute), "off", false, store.ReasonOrgNotActive)
	w.works("a copy of the old pause")

	send(now, "off again", false, store.ReasonOrgNotActive)
	guard := w.s.directoryReplay
	failing, cancel := context.WithCancel(t.Context())
	w.s.directoryReplay = dropped{guard, cancel}
	if code := directoryEventAt(failing, t, w.s, now, "user.updated", "on again", w.updateBody("org-a", "on again", true, "")); code != http.StatusServiceUnavailable {
		t.Fatalf("the first delivery: %d", code)
	}
	w.s.directoryReplay = guard
	for _, at := range []time.Duration{-time.Second, 0} {
		if code := directoryEventAt(t.Context(), t, w.s, now.Add(at), "user.updated", "on again", w.updateBody("org-a", "on again", true, "")); code != http.StatusServiceUnavailable {
			t.Fatalf("a copy signed %s from the pause: %d, want 503", at, code)
		}
		w.paused(fmt.Sprintf("a copy signed %s from the pause", at))
	}
	send(now.Add(30*time.Second), "on again", true, "") // KyIdentity signs each retry anew
	w.works("the retry")
}

// A pause signed later counts whatever its number, so an activation from before it that arrives late can have
// the higher revision. It was signed before the pause, or in the same second, and doesn't lift it.
// The answer is 503: the late one never comes again, and a current activation, from a replica of KyIdentity
// whose clock is behind or right after the pause, is signed anew at the next attempt, at least 30 seconds
// later.
func TestALiftIsSignedLaterThanThePause(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	w := newPauseWorld(t)
	send := func(id string, revision int, at time.Duration, active bool, want int) {
		t.Helper()
		w.versions[id] = revision
		reason := ""
		if !active {
			reason = store.ReasonOrgNotActive
		}
		body := w.updateBody("org-a", id, active, reason)
		body["displayName"] = "Alice " + id
		if code := directoryEventAt(t.Context(), t, w.s, now.Add(at), "user.updated", id, body); code != want {
			t.Fatalf("%s: %d, want %d", id, code, want)
		}
	}
	named := func(want string) {
		t.Helper()
		if u, err := w.s.store.Users().GetUserByID(t.Context(), w.alice.ID); err != nil || u.DisplayName != want {
			t.Errorf("the name is %q %v, want %q", u.DisplayName, err, want)
		}
	}
	const applied, again = http.StatusNoContent, http.StatusServiceUnavailable
	send("before", 80, -4*time.Minute, true, applied)
	send("off", 3, -time.Minute, false, applied) // signed later, so its number doesn't matter
	send("late on", 91, -2*time.Minute, true, again)
	w.paused("a late activation from before the pause")
	send("late on", 91, -time.Minute, true, again)
	w.paused("a late activation signed in the pause's second")
	named("Alice before")

	send("late off", 90, -3*time.Minute, false, applied) // a late pause doesn't make way for it either
	send("late on", 91, -2*time.Minute, true, again)
	w.paused("a late activation after a late pause")

	send("on", 92, 0, true, applied)
	w.works("the lift")
	named("Alice on")

	send("off again", 93, 0, false, applied)
	send("on again", 94, -5*time.Second, true, again) // its replica's clock is five seconds behind
	w.paused("a lift from a clock that is behind")
	send("on again", 94, 25*time.Second, true, applied) // the next attempt
	w.works("the same lift, signed anew")
	named("Alice on again")

	send("off at once", 95, 30*time.Second, false, applied)
	send("on at once", 96, 30*time.Second, true, again)
	w.paused("a return in the pause's second")
	send("on at once", 96, 60*time.Second, true, applied)
	w.works("the same return, signed anew")
}

// KyIdentity sends a person's updates in order: an activation answered 503 is sent again, signed anew,
// before the pause that follows it. If one came after the pause all the same, its number is below the
// pause's, so it lifts nothing however late it is signed, also after a late pause with a lower number.
func TestAnActivationFromBeforeThePauseNeverLiftsIt(t *testing.T) {
	now := time.Now()
	w := newPauseWorld(t)
	send := func(ctx context.Context, id string, revision int, at time.Duration, active bool, want int) {
		t.Helper()
		w.versions[id] = revision
		reason := ""
		if !active {
			reason = store.ReasonOrgNotActive
		}
		body := w.updateBody("org-a", id, active, reason)
		body["displayName"] = "Alice " + id
		if code := directoryEventAt(ctx, t, w.s, now.Add(at), "user.updated", id, body); code != want {
			t.Fatalf("%s: %d, want %d", id, code, want)
		}
	}
	named := func(want string) {
		t.Helper()
		if u, err := w.s.store.Users().GetUserByID(t.Context(), w.alice.ID); err != nil || u.DisplayName != want {
			t.Errorf("the name is %q %v, want %q", u.DisplayName, err, want)
		}
	}
	const applied, again = http.StatusNoContent, http.StatusServiceUnavailable
	guard := w.s.directoryReplay
	failing, cancel := context.WithCancel(t.Context())
	w.s.directoryReplay = dropped{guard, cancel}
	send(failing, "on", 11, -4*time.Minute, true, again)
	w.s.directoryReplay = guard
	directoryReplay{guard}.Forget("on") // as after any other 503
	send(t.Context(), "on", 11, -3*time.Minute, true, applied)
	w.works("the activation, sent again")
	named("Alice on")
	send(t.Context(), "off", 12, -2*time.Minute, false, applied)
	w.paused("the pause that waited for it")
	send(t.Context(), "on", 11, -4*time.Minute, true, applied) // its first attempt, held up on the way
	w.paused("a copy of the activation's first attempt")

	send(t.Context(), "older on", 10, -time.Minute, true, again)
	w.paused("an activation from before the pause, signed after it")
	send(t.Context(), "older off", 9, -50*time.Second, false, applied)
	send(t.Context(), "older on", 10, -40*time.Second, true, again)
	w.paused("the same after a late pause with a lower number")
	named("Alice on")

	send(t.Context(), "on again", 13, 0, true, applied)
	w.works("the next activation")
	named("Alice on again")
	send(t.Context(), "renamed", 5, time.Second, true, applied) // nothing to lift: the signature decides
	named("Alice renamed")
}

// The first delivery of an update can arrive after a newer one: KyIdentity drops an attempt it got no
// answer to when the state changes again, and the lost one comes in late. It changes nothing.
func TestALateFirstDeliveryChangesNothing(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	type event struct {
		revision int
		at       time.Duration
		active   bool
	}
	for _, c := range []struct {
		name          string
		first, second event
		applies       bool
	}{
		{"a pause signed and numbered before", event{12, 0, true}, event{11, -time.Minute, false}, false},
		{"an activation signed and numbered before", event{12, 0, false}, event{11, -time.Minute, true}, false},
		{"a pause numbered before in the same second", event{12, 0, true}, event{11, 0, false}, false},
		{"an activation numbered before in the same second", event{12, 0, false}, event{11, 0, true}, false},
		{"a pause numbered after in the same second", event{11, 0, true}, event{12, 0, false}, true},
		{"a pause signed after a new pairing began at 1", event{90, -time.Minute, true}, event{1, 0, false}, true},
		{"an activation signed and numbered after", event{90, -time.Minute, false}, event{91, 0, true}, true},
		{"an activation signed after, both without a usable number", event{-1, -time.Minute, false}, event{-1, 0, true}, true},
	} {
		w := newPauseWorld(t)
		send := func(id, name string, e event) {
			t.Helper()
			w.versions[id] = e.revision
			reason := ""
			if !e.active {
				reason = store.ReasonOrgNotActive
			}
			body := w.updateBody("org-a", id, e.active, reason)
			body["displayName"] = name
			if code := directoryEventAt(t.Context(), t, w.s, now.Add(e.at), "user.updated", id, body); code != http.StatusNoContent {
				t.Fatalf("%s: %s: %d", c.name, id, code)
			}
		}
		send("first", "Alice First", c.first)
		before, err := w.s.store.Users().GetUserByID(t.Context(), w.alice.ID)
		if err != nil {
			t.Fatal(err)
		}
		send("second", "Alice Second", c.second)
		if c.second.active == c.applies {
			w.works(c.name)
		} else {
			w.paused(c.name)
		}
		if u, err := w.s.store.Users().GetUserByID(t.Context(), w.alice.ID); err != nil || !c.applies && u.DisplayName != before.DisplayName {
			t.Errorf("%s: the name is %q %v, was %q", c.name, u.DisplayName, err, before.DisplayName)
		}
	}
}

// An account from before the columns has neither a number nor a time. Its first update applies, also as
// a retry of a delivery that failed.
func TestTheFirstPauseOfAnAccountMayBeARetry(t *testing.T) {
	w := newPauseWorld(t)
	guard := w.s.directoryReplay
	failing, cancel := context.WithCancel(t.Context())
	w.s.directoryReplay = dropped{guard, cancel}
	if code := directoryEventIn(failing, t, w.s, "user.updated", "off", w.updateBody("org-a", "off", false, store.ReasonOrgNotActive)); code != http.StatusServiceUnavailable {
		t.Fatalf("the first delivery: %d", code)
	}
	w.s.directoryReplay = guard
	w.works("the first delivery failed")
	w.updateAs("off", "user.updated", false, store.ReasonOrgNotActive)
	w.paused("the retry")
}

// A stop pauses only the accounts of the organisation it names. One that names another, or none, takes
// the way every mismatch takes: the logout is refused and changes nothing, the update is a removal, and
// an activation doesn't lift a pause.
func TestAStopForAnotherOrgPausesNobody(t *testing.T) {
	for _, org := range []string{"org-b", ""} {
		w := newPauseWorld(t)
		for _, sid := range []string{"", w.sid("phone")} {
			if r := postLogout(w.s, w.logoutNaming(org, sid, store.ReasonOrgNotActive)); r.Code != http.StatusBadRequest {
				t.Errorf("logout naming %q: %d %s", org, r.Code, r.Body)
			}
		}
		w.works("a refused logout")
		w.updateNaming(org, "stop", "user.updated", false, store.ReasonOrgNotActive)
		w.ended("a stop for another organisation")

		w = newPauseWorld(t)
		w.update("user.updated", false, store.ReasonOrgNotActive)
		w.updateNaming(org, "active", "user.updated", true, "")
		w.paused("another organisation's activation")
		w.updateNaming(org, "stop", "user.updated", false, store.ReasonOrgNotActive)
		w.ended("a stop for another organisation while paused")
		w.update("user.updated", true, "")
		w.expired("an activation of its own organisation after that")
	}
}

// A session that may only export, and the sign-in for one, wait out a suspension unless KyIdentity allows
// the export meanwhile. The session ends when the organisation serves again.
func TestAnExportSessionWaitsOutASuspension(t *testing.T) {
	w := newPauseWorld(t)
	w.s.config.Tenancy.Invitations = config.InvitationsPlan // it is offered nobody to invite
	now, token := time.Now().UTC(), crypto.RandomHex(32)
	if err := w.s.store.Sessions().CreateSession(t.Context(), &store.Session{TokenHash: crypto.SHA256Hex([]byte(token)), UserID: w.alice.ID, CreatedAt: now,
		ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(time.Hour), ExportOnly: true}, w.alice.Credentials()); err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct {
		status, fields string
		signIn, want   int
	}{
		{"deletion_scheduled", ``, 302, 200},
		{"suspended", ``, 403, 403},
		{"suspended", `,"export":true`, 302, 200},
		{"suspended", `,"export":"true"`, 403, 403},
		{"suspended", `,"export":true`, 302, 200},
		{"suspended", `,"export":false`, 403, 403},
		{"deletion_scheduled", ``, 302, 200},
		{"active", `,"export":true`, 403, 401},
		{"suspended", `,"export":true`, 302, 401},
	} {
		w.kyIdentitySays(c.status, c.fields)
		w.s.SyncOrgs(t.Context())
		w.idp.extra = map[string]any{"org_id": "org-a", "export_only": true}
		if r := ssoLoginAt(t, w.s, w.idp, "alice", "sid-new", w.clock()); r.Code != c.signIn {
			t.Errorf("export sign-in, %s%s: %d %.200s, want %d", c.status, c.fields, r.Code, r.Body, c.signIn)
		}
		if c.signIn == http.StatusFound { // a new export sign-in of someone who is paused as well
			if err := w.s.store.Users().PauseSSOUser(t.Context(), w.alice.ID, store.DirectoryOrder{Revision: int64(2*i + 1), Signed: time.Unix(int64(2*i+1), 0)}); err != nil {
				t.Fatal(err)
			}
			if r := ssoLoginAt(t, w.s, w.idp, "alice", "sid-export", w.clock()); r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "org_not_active") {
				t.Errorf("export sign-in while paused: %d %s", r.Code, r.Body)
			}
			if err := w.s.store.Users().ResumeSSOUser(t.Context(), w.alice.ID, store.DirectoryOrder{Revision: int64(2*i + 2), Signed: time.Unix(int64(2*i+2), 0)}); err != nil {
				t.Fatal(err)
			}
		}
		r := httptest.NewRequest(http.MethodGet, "/api/e2ee/v1/calendars", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		w.s.ServeHTTP(rec, r)
		if rec.Code != c.want {
			t.Errorf("%s%s: %d %.200s, want %d", c.status, c.fields, rec.Code, rec.Body, c.want)
		}
		r.URL.Path = "/api/settings"
		rec = httptest.NewRecorder()
		w.s.ServeHTTP(rec, r)
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "invitations") {
			t.Errorf("%s: settings %d %s", c.status, rec.Code, rec.Body)
		}
	}
}

// A stop ends the export sign-ins it names at once, also while this server still believes that the export is
// allowed, and one under way with them. Ordinary sign-ins wait for the return as before.
func TestAStopEndsTheExportSignInsItNames(t *testing.T) {
	for _, bySubject := range []bool{false, true} {
		w := newPauseWorld(t)
		w.kyIdentitySays("suspended", `,"export":true`)
		w.s.SyncOrgs(t.Context())
		export := func(sid string, iat time.Time) *http.Cookie {
			w.idp.extra = map[string]any{"org_id": "org-a", "export_only": true}
			return ssoSession(ssoLoginAt(t, w.s, w.idp, "alice", sid, iat))
		}
		began := w.clock()
		named, other := export("sid-export", began), export("sid-other", began.Add(time.Minute))
		if named == nil || other == nil || !signedIn(w.s, named) {
			t.Fatal("no export sign-in")
		}
		sid := "sid-export"
		if bySubject {
			sid = ""
		}
		w.deliver(w.logout(sid, store.ReasonOrgNotActive))
		if signedIn(w.s, named) || !signedIn(w.s, other) {
			t.Fatalf("by subject %t: the named one works: %t, another one: %t", bySubject, signedIn(w.s, named), signedIn(w.s, other))
		}
		if export("sid-export", began) != nil {
			t.Errorf("by subject %t: an export sign-in under way came through", bySubject)
		}
		if export("sid-new", began.Add(time.Minute)) == nil {
			t.Errorf("by subject %t: a later export sign-in was refused", bySubject)
		}
		w.paused("a stop")
		w.kyIdentitySays("active")
		w.s.SyncOrgs(t.Context())
		w.works("the return")
		w.idp.extra = map[string]any{"org_id": "org-a"}
		if ssoSession(ssoLoginAt(t, w.s, w.idp, "alice", "sid-export", began)) == nil {
			t.Errorf("by subject %t: an ordinary sign-in under way was refused", bySubject)
		}
	}
}

// A single-tenant server knows no organisation status and reads none: only the person decides.
func TestALogoutForAStoppedOrgInSingleMode(t *testing.T) {
	s, _ := davInternalServer(t)
	idp := newSigningIdP(t)
	idp.roles = nil
	list := &orgList{}
	idp.suite = list.serve
	if _, _, err := s.bindAccounts(t.Context(), kyidentityAt(idp.URL)); err != nil {
		t.Fatal(err)
	}
	s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kc", "", idp.Client()))
	cookie := ssoSession(ssoLogin(t, s, idp, "alice", "sid-1"))
	w := &pauseWorld{T: t, s: s, idp: idp}
	alice, err := s.store.Users().GetUserBySSO(t.Context(), "kysignon", "alice")
	if err != nil {
		t.Fatal(err)
	}
	status := func(to string) {
		t.Helper()
		if _, err := rawSQL(t, s).Exec(`UPDATE users SET status = '` + to + `' WHERE id = '` + alice.ID + `'`); err != nil {
			t.Fatal(err)
		}
	}
	status(store.AccountPaused)
	w.deliver(w.logout("sid-1", store.ReasonOrgNotActive))
	status("active")
	if !signedIn(s, cookie) {
		t.Fatal("the sign-in of a paused person was not kept")
	}
	w.deliver(w.logout("sid-1", store.ReasonOrgNotActive))
	if signedIn(s, cookie) || len(list.requests()) != 0 {
		t.Fatalf("nobody is paused: signed in %v, %d reads", signedIn(s, cookie), len(list.requests()))
	}
}

// A pause that commits after a worker picked a row neither closes the room nor drops the status: both
// wait for the return.
func TestAPauseUnderAWorkerLosesNothing(t *testing.T) {
	ctx := context.Background()
	m := newMeetRig(t)
	m.create(t, map[string]any{"meeting": true})
	m.clock = m.clock.Add(time.Minute)
	rooms, err := m.s.store.Calendars().DueMeetings(ctx, meetingNow(), meetingBatch)
	if err != nil || len(rooms) != 1 {
		t.Fatalf("due rooms: %v %v", rooms, err)
	}
	if err := m.s.store.Users().PauseSSOUser(ctx, m.org.ID, store.DirectoryOrder{Revision: 1}); err != nil {
		t.Fatal(err)
	}
	if err := m.s.syncMeeting(ctx, rooms[0]); err != nil || len(m.km.seen()) != 0 {
		t.Fatalf("paused: %v, calls %+v", err, m.km.seen())
	}
	if err := m.s.store.Users().ResumeSSOUser(ctx, m.org.ID, store.DirectoryOrder{Revision: 2, Signed: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}
	if m.sync(); methods(m.km.seen()) != "PUT" {
		t.Fatalf("resumed: calls %+v", m.km.seen())
	}

	p := newPresenceRig(t)
	p.put(t, "own", time.Hour, 2*time.Hour)
	if err := p.s.store.Calendars().RefreshPresence(ctx, meetingNow()); err != nil {
		t.Fatal(err)
	}
	p.clock = p.clock.Add(time.Minute)
	pushes, err := p.s.store.Calendars().DuePresence(ctx, meetingNow(), 10)
	if err != nil || len(pushes) != 1 {
		t.Fatalf("due statuses: %v %v", pushes, err)
	}
	if err := p.s.store.Users().PauseSSOUser(ctx, p.ann.ID, store.DirectoryOrder{Revision: 1}); err != nil {
		t.Fatal(err)
	}
	if err := p.s.pushPresence(ctx, pushes[0]); err != nil || len(p.calls()) != 0 {
		t.Fatalf("paused: %v, calls %+v", err, p.calls())
	}
	if err := p.s.store.Users().ResumeSSOUser(ctx, p.ann.ID, store.DirectoryOrder{Revision: 2, Signed: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}
	if p.s.SyncPresence(ctx); len(p.calls()) != 1 {
		t.Fatalf("resumed: calls %+v", p.calls())
	}
}

// A pause keeps the sign-ins it names. After a restore of KyIdentity the same ones can be told to sign in
// again: they end as expired, by their sid or as one of all, whether the person or the whole organisation
// is paused, so the phone keeps its copy.
func TestAPausedSignInCanBeAskedToSignInAgain(t *testing.T) {
	for name, pause := range map[string]func(*pauseWorld){
		"person": func(w *pauseWorld) { w.update("user.updated", false, store.ReasonOrgNotActive) },
		"organisation": func(w *pauseWorld) {
			w.kyIdentitySays("suspended")
			w.s.SyncOrgs(w.Context())
		},
	} {
		for _, subject := range []bool{false, true} {
			t.Run(fmt.Sprint(name, ", subject-wide ", subject), func(t *testing.T) {
				w := newPauseWorld(t)
				pause(w)
				w.deliver(w.logout(w.sid("web"), store.ReasonOrgNotActive))
				w.deliver(w.logout(w.sid("phone"), store.ReasonOrgNotActive))
				w.paused("paused, sign-ins kept")
				if subject {
					w.deliver(w.logout("", "sign_in_again"))
				} else {
					w.deliver(w.logout(w.sid("web"), "sign_in_again"))
					w.deliver(w.logout(w.sid("phone"), "sign_in_again"))
				}
				w.expired("asked to sign in again while paused")
				w.kyIdentitySays("active")
				w.s.SyncOrgs(t.Context())
				w.update("user.updated", true, "")
				w.expired("and after the pause")
				w.signIn()
				w.works("signed in again")
			})
		}
	}
}

// syncQuestionStore asks answer, when set, whether the organisations are kept in step.
type syncQuestionStore struct {
	store.Store
	answer atomic.Pointer[func() (bool, error)]
}

func (s *syncQuestionStore) OrgsSyncLate(ctx context.Context) (bool, error) {
	if answer := s.answer.Load(); answer != nil {
		return (*answer)()
	}
	return s.Store.OrgsSyncLate(ctx)
}

// A hosted server stays ready while its organisations are not kept in step, and says so.
func TestReadyzNamesALateOrgSync(t *testing.T) {
	w := newPauseWorld(t)
	ask := func() string {
		w.s.ready.mu.Lock()
		w.s.ready.checked = time.Time{}
		w.s.ready.mu.Unlock()
		rec := httptest.NewRecorder()
		w.s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		return fmt.Sprint(rec.Code, " ", strings.TrimSpace(rec.Body.String()))
	}
	want := func(when, body string) {
		t.Helper()
		for _, cached := range []bool{false, true} {
			got := ask()
			if cached {
				rec := httptest.NewRecorder()
				w.s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
				got = fmt.Sprint(rec.Code, " ", strings.TrimSpace(rec.Body.String()))
			}
			if got != "200 "+body {
				t.Errorf("%s (cached %t): %s, want 200 %s", when, cached, got, body)
			}
		}
	}
	forget := func(q string) {
		t.Helper()
		if _, err := rawSQL(t, w.s).Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	const well, failing = `{"status":"ready"}`, `{"status":"ready","tenancy_sync":"failing"}`
	w.s.config.Tenancy.Multi = true
	forget(`DELETE FROM server_settings WHERE key = 'tenancy_orgs_synced_at'`)
	want("just started, before the first listing", well)
	w.s.ready.started = time.Now().Add(-store.OrgsSyncLateAfter)
	// The question has no answer: never a word of its own, and never a change of the last one.
	question := &syncQuestionStore{Store: w.s.store}
	w.s.store = question
	release := make(chan struct{})
	defer close(release)
	fails := func() (bool, error) { return true, errors.New("fixture") }
	hangs := func() (bool, error) { <-release; return false, nil } // whatever its context says
	unanswered := func(when, body string) {
		t.Helper()
		question.answer.Store(&fails)
		want(when+", the question fails", body)
		question.answer.Store(&hangs)
		want(when+", the question hangs", body)
		question.answer.Store(nil)
	}
	unanswered("nothing known yet", well) // though it is late
	w.s.SyncOrgs(t.Context())
	want("fresh", well)
	forget(`UPDATE server_settings SET value = '1' WHERE key = 'tenancy_orgs_synced_at'`)
	unanswered("known as fresh", well)
	want("late", failing)
	w.s.SyncOrgs(t.Context())
	unanswered("known as late", failing) // though it is in step again
	want("in step again", well)
	forget(`DELETE FROM server_settings WHERE key = 'tenancy_orgs_synced_at'`)
	want("never", failing)
	w.s.config.Tenancy.Multi = false
	want("self-hosted", well)
}
