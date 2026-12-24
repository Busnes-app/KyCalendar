package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
)

// Somebody signs in for the first time, in a browser or in an app, and the directory removes them before
// they are back from it. No account comes of it. Only a removal that isn't final can be taken back, and the
// username is somebody else's to have.
func TestARemovalDuringAFirstSignIn(t *testing.T) {
	const name = "anna@example.com"
	for _, tc := range []struct {
		kind, reason, org string
		final             bool
	}{
		{"user.updated", "", "org-a", false},
		{"user.updated", "access_ended", "org-a", false},
		{"user.updated", store.ReasonOrgNotActive, "org-a", false},
		{"user.deactivated", "", "", false},
		{"user.deleted", "", "org-a", true},
		{"user.erased", "", "org-a", true},
		{"user.erased", "", "org-elsewhere", true},
	} {
		for _, app := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s %s %s app=%v", tc.kind, tc.reason, tc.org, app), func(t *testing.T) {
				ctx := t.Context()
				h := newNativeHarness(t)
				h.s.config.SSO.Enabled, h.s.config.SSO.KySignOnHMACSecret = true, directorySecret
				// begin starts a sign-in; what it returns ends it and says whether it worked.
				begin := func(sub string) func() (int, bool) {
					t.Helper()
					if app {
						st := h.start(false)
						return func() (int, bool) {
							h.signIn(st, sub, nil, time.Now())
							h.idp.extra["preferred_username"] = name
							w := h.exchange(st, st.verifier, st.pk)
							return w.Code, w.Code == http.StatusOK
						}
					}
					req := h.idp.login(t, h.s, sub)
					nonce := h.idp.nonce
					return func() (int, bool) {
						h.idp.nonce, h.idp.sub, h.idp.sid = nonce, sub, "sid-"+sub
						h.idp.extra = map[string]any{"aud": "kycalendar", "org_id": "org-a", "preferred_username": name}
						w := httptest.NewRecorder()
						h.s.ServeHTTP(w, req)
						return w.Code, ssoSession(w) != nil
					}
				}
				now := time.Now().Truncate(time.Second).Add(-time.Minute)
				event := func(kind string, version int, active bool, reason string) {
					t.Helper()
					org := tc.org
					if active { // an activation counts only for the organization the removal was kept for
						org = "org-a"
					}
					b := scimBody("anna-1", org, active, "Anna")
					b["userName"], b["meta"] = name, map[string]any{"version": fmt.Sprintf(`W/"%d"`, version)}
					if reason != "" {
						b["ky_reason"] = reason
					}
					if code := directoryEventAt(ctx, t, h.s, now.Add(time.Duration(version)*time.Second), kind, fmt.Sprintf("e%d", version), b); code != http.StatusNoContent {
						t.Fatalf("%s v%d: %d", kind, version, code)
					}
				}
				refused := func(when string, finish func() (int, bool)) {
					t.Helper()
					if code, ok := finish(); ok || code != http.StatusForbidden {
						t.Fatalf("%s: %d %v", when, code, ok)
					}
					if u, err := h.st.Users().GetUserBySSO(ctx, "kysignon", "anna-1"); !errors.Is(err, store.ErrNotFound) {
						t.Fatalf("%s: there is an account: %+v %v", when, u, err)
					}
				}

				event("user.created", 1, true, "")
				finish := begin("anna-1")
				event(tc.kind, 2, false, tc.reason)
				refused("removed meanwhile", finish)
				event(tc.kind, 2, false, tc.reason) // sent again
				refused("a new sign-in", begin("anna-1"))

				event("user.updated", 3, true, "")
				if tc.final {
					refused("an update after the deletion", begin("anna-1"))
					if code, ok := begin("anna-2")(); !ok {
						t.Fatalf("somebody else with the username: %d", code)
					}
					return
				}
				event(tc.kind, 2, false, tc.reason) // late
				if code, ok := begin("anna-1")(); !ok {
					t.Fatalf("enabled again: %d", code)
				}
				if u, err := h.st.Users().GetUserBySSO(ctx, "kysignon", "anna-1"); err != nil || u.Username != name || u.Status != "active" {
					t.Fatalf("%+v %v", u, err)
				}
			})
		}
	}
}

// Nothing the directory says about somebody without an account names them, and nothing is kept of whom it
// only ever called active.
func TestARemovalBeforeTheAccountKeepsNoName(t *testing.T) {
	s, _, _ := directoryWorld(t)
	if code := directoryEvent(t, s, "user.created", "e1", scimBody("ben", "org-a", true, "Ben")); code != http.StatusNoContent {
		t.Fatal(code)
	}
	if code := directoryEvent(t, s, "user.updated", "e2", scimBody("cleo", "org-a", false, "Cleo")); code != http.StatusNoContent {
		t.Fatal(code)
	}
	rows, err := rawSQL(t, s).Query(`SELECT subject || '|' || org_id || '|' || issuer FROM sso_ended_subjects`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		got = append(got, v)
	}
	if err := rows.Err(); err != nil || len(got) != 1 || !strings.HasPrefix(got[0], "cleo|org-a|kyidentity ") || strings.Contains(got[0], "@") {
		t.Fatalf("%q %v", got, err)
	}
}

// fasterSignIn finishes a first sign-in after the directory's receiver found no account and before it
// keeps the removal.
type fasterSignIn struct {
	store.Store
	signIn func()
}
type fasterSignInUsers struct {
	store.UserStore
	signIn func()
}

func (f fasterSignIn) Users() store.UserStore { return fasterSignInUsers{f.Store.Users(), f.signIn} }

func (f fasterSignInUsers) CreateUser(ctx context.Context, u *store.User) error {
	f.signIn()
	return f.UserStore.CreateUser(ctx, u)
}

func (f fasterSignInUsers) CreateSSOUser(ctx context.Context, u *store.User) error { // PostgreSQL's
	f.signIn()
	return f.UserStore.CreateSSOUser(ctx, u)
}

func (f fasterSignInUsers) ReviveUnknownSubject(ctx context.Context, issuer, subject string, org store.OrgID, at store.DirectoryOrder) error {
	f.signIn()
	return f.UserStore.ReviveUnknownSubject(ctx, issuer, subject, org, at)
}

func (f fasterSignInUsers) EndUnknownSubject(ctx context.Context, issuer, subject string, org store.OrgID, final bool, at store.DirectoryOrder) error {
	f.signIn()
	return f.UserStore.EndUnknownSubject(ctx, issuer, subject, org, final, at)
}

// Somebody's first two sign-ins at once, and an activation beside a first sign-in: one account, everybody
// is signed in, and the event is applied in the same delivery.
func TestAFirstSignInBesideAnother(t *testing.T) {
	for _, other := range []string{"sign-in", "user.created", "user.updated"} {
		t.Run(other, func(t *testing.T) {
			s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active", "org-staff": "active"})
			s.config.SSO.Enabled, s.config.SSO.KySignOnHMACSecret = true, directorySecret
			idp.extra = map[string]any{"org_id": "org-a", "preferred_username": "ben"}
			plain := s.store
			var c *http.Cookie
			s.store = fasterSignIn{plain, func() { s.store = plain; c = ssoSession(ssoLogin(t, s, idp, "ben", "sid-1")) }}
			if other == "sign-in" {
				if w := ssoLogin(t, s, idp, "ben", "sid-2"); ssoSession(w) == nil {
					t.Fatalf("the slower sign-in: %d %s", w.Code, w.Body)
				}
			} else if code := directoryEvent(t, s, other, "e1", scimBody("ben", "org-a", true, "Ben from the directory")); code != http.StatusNoContent {
				t.Fatal(code)
			}
			if c == nil || !signedIn(s, c) {
				t.Fatal("the faster sign-in is not signed in")
			}
			var n int
			if err := rawSQL(t, s).QueryRow(`SELECT COUNT(*) FROM users WHERE sso_subject = 'ben'`).Scan(&n); err != nil || n != 1 {
				t.Fatalf("%d accounts %v", n, err)
			}
			if u, err := plain.Users().GetUserBySSO(t.Context(), "kysignon", "ben"); err != nil || other != "sign-in" && u.DisplayName != "Ben from the directory" {
				t.Fatalf("%+v %v", u, err)
			}
		})
	}
}

func TestARemovalFindsTheAccountMadeMeanwhile(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active", "org-staff": "active"})
	s.config.SSO.Enabled, s.config.SSO.KySignOnHMACSecret = true, directorySecret
	idp.extra = map[string]any{"org_id": "org-a"}
	plain := s.store
	var c *http.Cookie
	s.store = fasterSignIn{plain, func() { s.store = plain; c = ssoSession(ssoLogin(t, s, idp, "ben", "sid-ben")) }}
	if code := directoryEvent(t, s, "user.updated", "e1", scimBody("ben", "org-a", false, "Ben")); code != http.StatusNoContent {
		t.Fatal(code)
	}
	if u, err := plain.Users().GetUserBySSO(t.Context(), "kysignon", "ben"); err != nil || u.Status != "inactive" || c == nil || signedIn(s, c) {
		t.Fatalf("%+v %v", u, err)
	}
}
