package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
)

// The directory frees a deleted person's username at once, and the same person may come back under it
// with a new ID. They then get an empty account of their own, in whichever organization. The deleted
// one keeps its calendars and the name people knew.
func TestADeletedPersonsUsernameIsFree(t *testing.T) {
	const name = "anna@example.com"
	for _, tc := range []struct {
		kind, eventOrg, org string
		displayName, shown  string // before and after the deletion
	}{
		{"user.deleted", "org-a", "org-a", "Anna", "Anna"},
		{"user.deleted", "org-a", "org-b", "", name},
		{"user.deleted", "org-b", "org-a", "", name}, // a removal applies whatever its organization
		{"user.erased", "org-a", "org-a", "Anna", "-"},
		{"user.erased", "org-a", "org-b", "", "-"},
		{"user.erased", "org-b", "org-a", "Anna", "Anna"}, // another organization's deletes no data
		{"user.erased", "org-b", "org-b", "", ""},
	} {
		t.Run(fmt.Sprintf("%s for %s, back in %s, named %q", tc.kind, tc.eventOrg, tc.org, tc.displayName), func(t *testing.T) {
			ctx := t.Context()
			s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active", "org-b": "active", "org-staff": "active"})
			s.config.SSO.Enabled = true
			s.config.SSO.KySignOnHMACSecret = directorySecret
			signIn := func(sub, org, displayName string) *httptest.ResponseRecorder {
				t.Helper()
				idp.extra = map[string]any{"org_id": org, "preferred_username": name, "name": displayName}
				return ssoLogin(t, s, idp, sub, "sid-"+sub)
			}
			row := func(sub string) *store.User {
				t.Helper()
				u, err := s.store.Users().GetUserBySSO(ctx, "kysignon", sub)
				if err != nil {
					t.Fatalf("%s: %v", sub, err)
				}
				return u
			}
			calendars := func(c *http.Cookie) string {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, "/api/calendars", nil)
				r.AddCookie(c)
				w := httptest.NewRecorder()
				s.ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Fatalf("calendars: %d %s", w.Code, w.Body)
				}
				return w.Body.String()
			}
			now := time.Now().Truncate(time.Second).Add(-time.Minute)
			reason := ""
			event := func(kind, org string, version int, active bool, displayName string) {
				t.Helper()
				b := scimBody("anna-1", org, active, displayName)
				b["userName"], b["meta"] = name, map[string]any{"version": fmt.Sprintf(`W/"%d"`, version)}
				if reason != "" {
					b["ky_reason"] = reason
				}
				if kind == "user.deleted" || kind == "user.erased" {
					b = map[string]any{"id": "anna-1", "org_id": org, "active": false, "meta": b["meta"]}
				}
				if code := directoryEventAt(ctx, t, s, now.Add(time.Duration(version)*time.Second), kind, fmt.Sprintf("e%d", version), b); code != http.StatusNoContent {
					t.Fatalf("%s v%d: %d", kind, version, code)
				}
			}

			if c := ssoSession(signIn("anna-1", "org-a", tc.displayName)); c == nil {
				t.Fatal("the first account cannot sign in")
			}
			old := row("anna-1")
			if err := s.store.Calendars().CreateCalendar(ctx, &store.Calendar{ID: "cal_old", OwnerKind: "user", OwnerID: old.ID, Slug: "old", Name: "Old"}, 0); err != nil {
				t.Fatal(err)
			}

			// Disabled, the app switched off or lost, and enabled again: the same name and the same calendars.
			for i, why := range []string{"", "access_ended", "org_not_active", "something new"} {
				reason = why
				event("user.updated", "org-a", 1+i, false, tc.displayName)
				if u := row("anna-1"); u.Status == "active" || u.Username != name || u.DisplayName != tc.displayName {
					t.Fatalf("%q: %+v", why, u)
				}
			}
			reason = ""
			event("user.updated", "org-a", 9, true, tc.displayName)
			c := ssoSession(signIn("anna-1", "org-a", tc.displayName))
			if c == nil || !strings.Contains(calendars(c), "cal_old") || row("anna-1").Username != name {
				t.Fatal("an enabling did not give everything back")
			}

			// The new account signs in before the deletion has arrived: refused, and nothing is made.
			if w := signIn("anna-2", tc.org, "Anna"); ssoSession(w) != nil {
				t.Fatalf("before the deletion: %d", w.Code)
			}
			if _, err := s.store.Users().GetUserBySSO(ctx, "kysignon", "anna-2"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("before the deletion: %v", err)
			}
			// The order of a real removal: disabled first, deleted later.
			event("user.updated", "org-a", 13, false, tc.displayName)
			event(tc.kind, tc.eventOrg, 14, false, "")
			former := func(when string) {
				t.Helper()
				u, err := s.store.Users().GetUserByID(ctx, old.ID)
				if tc.shown == "-" {
					if !errors.Is(err, store.ErrNotFound) {
						t.Fatalf("%s: the erased account is still there: %+v %v", when, u, err)
					}
					return
				}
				if err != nil || u.Status != "inactive" || u.Username != "removed:"+old.ID || u.DisplayName != tc.shown {
					t.Fatalf("%s: %+v %v", when, u, err)
				}
				if _, err := s.store.Calendars().GetCalendarBySlug(ctx, "user", old.ID, "old"); err != nil {
					t.Fatalf("%s: the calendar is gone: %v", when, err)
				}
			}
			former("deleted")
			c = ssoSession(signIn("anna-2", tc.org, "Anna"))
			if c == nil {
				t.Fatal("the new account cannot sign in")
			}
			back := row("anna-2")
			if back.ID == old.ID || back.Username != name || string(back.OrgID) != tc.org {
				t.Fatalf("the new account: %+v", back)
			}
			if got := calendars(c); strings.Contains(got, "cal_old") {
				t.Fatalf("the new account sees the old one's calendar: %s", got)
			}

			// The deletion again, new and repeated, and a late disabling that still names the person.
			event(tc.kind, tc.eventOrg, 14, false, "")
			event(tc.kind, tc.eventOrg, 15, false, "")
			event("user.updated", "org-a", 13, false, "Late")
			event("user.updated", "org-a", 16, false, tc.displayName)
			former("repeated")
			if u := row("anna-2"); u.Username != name || u.Status != "active" || !signedIn(s, c) {
				t.Fatalf("a repeated deletion changed the new account: %+v", u)
			}
			if ssoSession(signIn("anna-1", "org-a", "Anna")) != nil && tc.shown != "-" {
				t.Fatal("the deleted account signs in again")
			}
		})
	}
}

// Nobody can take the name a deleted person's account gets, so a deletion always finds it free. IDs are
// no secret: the bare ID is an ordinary username, and somebody who has it stops no deletion.
func TestTheNameOfADeletedAccountIsReserved(t *testing.T) {
	ctx := t.Context()
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active", "org-staff": "active"})
	s.config.SSO.Enabled = true
	s.config.SSO.KySignOnHMACSecret = directorySecret
	signIn := func(sub, name string) *store.User {
		t.Helper()
		idp.extra = map[string]any{"org_id": "org-a", "preferred_username": name}
		_ = ssoLogin(t, s, idp, sub, "sid-"+sub)
		u, err := s.store.Users().GetUserBySSO(ctx, "kysignon", sub)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		return u
	}
	anna := signIn("anna", "anna")
	if anna == nil {
		t.Fatal("no account")
	}
	reserved := "Removed:" + anna.ID
	if u := signIn("ben", reserved); u != nil {
		t.Fatalf("signed up under a reserved name: %+v", u)
	}
	for _, provider := range []string{"local", "scim", "kysignon"} {
		err := s.store.Users().CreateUser(ctx, &store.User{ID: "usr_" + provider, Username: reserved, Role: "user", Status: "active", SSOProvider: provider, SSOSubject: provider})
		if !errors.Is(err, store.ErrAlreadyExists) {
			t.Fatalf("%s: %v", provider, err)
		}
	}
	if u := signIn("cleo", anna.ID); u == nil {
		t.Fatal("the bare ID is an ordinary name")
	}
	if code := directoryEvent(t, s, "user.deleted", "e1", scimBody("anna", "org-a", false, "")); code != http.StatusNoContent {
		t.Fatalf("the deletion: %d", code)
	}
	if u, err := s.store.Users().GetUserByID(ctx, anna.ID); err != nil || u.Username != "removed:"+anna.ID || u.DisplayName == "" {
		t.Fatalf("%+v %v", u, err)
	}
}

// KyIdentity repeats an event it got no answer for, so an old one may arrive late, twice, or together
// with a newer one. What the newest says always stands at the end.
func TestDirectoryEventsRepeatedLateAndAtOnce(t *testing.T) {
	s, _, _ := directoryWorld(t)
	now := time.Now().Truncate(time.Second)
	// send returns nothing to stop the test on: it also runs beside others.
	send := func(kind, id, sub string, active bool, version, at int) {
		t.Helper()
		b := scimBody(sub, "org-a", active, sub)
		b["meta"] = map[string]any{"version": fmt.Sprintf(`W/"%d"`, version)}
		if code := directoryEventAt(t.Context(), t, s, now.Add(time.Duration(at)*time.Second), kind, id, b); code != http.StatusNoContent {
			t.Errorf("%s: %d", id, code)
		}
	}
	is := func(what, sub, want string) {
		t.Helper()
		got := "none"
		if u, err := s.store.Users().GetUserBySSO(t.Context(), "kysignon", sub); err == nil {
			got = u.Status
		}
		if got != want {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}
	// A first attempt still runs while its repeat and something newer arrive.
	for round := range 40 {
		v, at := 1000+10*round, 4*round
		id := func(k string) string { return fmt.Sprintf("%s-%d", k, round) }
		send("user.updated", id("on"), "alice", true, v, at-200)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, event := range []func(){
			func() { send("user.updated", id("old"), "alice", true, v+1, at-199) },
			func() { send("user.updated", id("old"), "alice", true, v+1, at-199) },
			func() { send("user.updated", id("new"), "alice", false, v+2, at-198) },
		} {
			wg.Go(func() { <-start; event() })
		}
		close(start)
		wg.Wait()
		is(id("at once"), "alice", "inactive")
		send("user.updated", id("new"), "alice", false, v+2, at-198)
		is(id("repeated"), "alice", "inactive")
	}
	send("user.updated", "e10", "alice", true, 2000, -30)
	send("user.updated", "e10", "alice", true, 2000, -29) // repeated, signed anew
	is("a repeat", "alice", "active")
	send("user.updated", "e12", "alice", false, 2002, -26)
	send("user.updated", "e11", "alice", true, 2001, -28)
	is("a late update", "alice", "inactive")
	send("user.updated", "e20", "alice", true, 2010, -24)
	is("enabled again", "alice", "active")
	send("user.mfa_reset", "r21", "alice", true, 2011, -23)
	send("user.updated", "e22", "alice", false, 2012, -20)
	send("user.mfa_reset", "r21-new", "alice", false, 2013, -19) // moved behind the disabling
	is("a moved reset", "alice", "inactive")
	send("user.updated", "n31", "newbie", false, 2031, -15)
	send("user.created", "n30", "newbie", true, 2030, -16)
	is("a late create after a disabling", "newbie", "none")
	send("user.erased", "x30", "alice", false, 2040, -10)
	send("user.updated", "x29", "alice", true, 2039, -12)
	send("user.updated", "x40", "alice", true, 2041, -5)
	is("an update after an erasure", "alice", "none")
}
