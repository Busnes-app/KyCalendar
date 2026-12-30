package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"

	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

const directorySecret = "directory-test-secret-0123456789abcdef"

// directoryWorld is a multi-tenant server with alice signed in through KyIdentity in org-a.
func directoryWorld(t *testing.T) (*Server, *store.User, *http.Cookie) {
	t.Helper()
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active", "org-staff": "active"})
	s.config.SSO.Enabled = true
	s.config.SSO.KySignOnHMACSecret = directorySecret
	idp.extra = map[string]any{"org_id": "org-a"}
	cookie := ssoSession(ssoLogin(t, s, idp, "alice", "sid-alice"))
	alice, err := s.store.Users().GetUserBySSO(context.Background(), "kysignon", "alice")
	if err != nil || cookie == nil || !signedIn(s, cookie) {
		t.Fatalf("alice: %+v %v", alice, err)
	}
	return s, alice, cookie
}

// directoryEvent posts one signed SCIM User body as KyIdentity's connector does.
func directoryEvent(t *testing.T, s *Server, event, id string, body map[string]any) int {
	t.Helper()
	return directoryEventIn(t.Context(), t, s, event, id, body)
}

func directoryEventIn(ctx context.Context, t *testing.T, s *Server, event, id string, body map[string]any) int {
	t.Helper()
	return directoryEventAt(ctx, t, s, time.Now(), event, id, body)
}

// directoryEventAt is a delivery signed at at.
func directoryEventAt(ctx context.Context, t *testing.T, s *Server, at time.Time, event, id string, body map[string]any) int {
	t.Helper()
	raw, _ := json.Marshal(body)
	h, err := syncauth.Sign([]byte(directorySecret), at, event, id, raw)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/sso/kysignon/sync", bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/scim+json")
	h.Apply(r)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w.Code
}

func scimBody(sub, org string, active bool, name string) map[string]any {
	b := map[string]any{"id": sub, "active": active, "displayName": name, "roles": []any{},
		"emails": []any{map[string]any{"value": name + "@private.example", "type": "work", "primary": true}, map[string]any{"value": name + "@example.com", "type": "mailbox", "primary": false}}, "meta": map[string]any{"version": `W/"1"`}}
	if org != "" {
		b["org_id"] = org
	}
	return b
}

// Profile changes apply only with the account's own org; another org or none changes nothing
// and is audited. A replayed event is acknowledged and not applied again.
func TestTenantDirectoryProfileNeedsTheAccountsOrg(t *testing.T) {
	s, alice, cookie := directoryWorld(t)
	ctx := context.Background()
	name := func() string {
		u, err := s.store.Users().GetUserByID(ctx, alice.ID)
		if err != nil {
			t.Fatal(err)
		}
		return u.DisplayName + " " + u.Email
	}
	if code := directoryEvent(t, s, "user.updated", "e1", scimBody("alice", "org-a", true, "ally")); code != http.StatusNoContent || name() != "ally ally@example.com" {
		t.Fatalf("own org: %d, profile %q", code, name())
	}
	for i, org := range []string{"org-b", ""} {
		if code := directoryEvent(t, s, "user.updated", "e-other-"+string(rune('a'+i)), scimBody("alice", org, true, "mallory")); code != http.StatusNoContent || name() != "ally ally@example.com" {
			t.Errorf("org %q: %d, profile %q", org, code, name())
		}
	}
	got := strings.Join(auditDetails(t, s, "sso.webhook_org_mismatch"), "|")
	if !strings.Contains(got, "org=org-a token_org=org-b") || !strings.Contains(got, "reason=no_org") {
		t.Errorf("audit: %s", got)
	}
	if code := directoryEventAt(ctx, t, s, time.Now().Add(time.Second), "user.updated", "e2", scimBody("alice", "org-a", true, "alice2")); code != http.StatusNoContent {
		t.Fatal(code)
	}
	if code := directoryEvent(t, s, "user.updated", "e1", scimBody("alice", "org-a", true, "ally")); code != http.StatusNoContent || name() != "alice2 alice2@example.com" {
		t.Errorf("replay: %d, profile %q", code, name())
	}
	if !signedIn(s, cookie) {
		t.Error("a profile change ended alice's session")
	}
}

// Removals apply whatever the body's org: a KyIdentity bug that drops or garbles org_id never
// leaves a removed person signed in. Only an erasure naming the account's own org deletes data.
func TestTenantDirectoryRemovalsAlwaysApply(t *testing.T) {
	for _, c := range []struct {
		event, org string
		active     bool
		deleted    bool
	}{
		{"user.updated", "org-b", false, false},
		{"user.deactivated", "", false, false},
		{"user.deleted", "org-a", false, false}, // removal from the directory keeps the data
		{"user.erased", "org-b", false, false},
		{"user.erased", "org-a", false, true}, // Delete everything
	} {
		t.Run(c.event+" "+c.org, func(t *testing.T) {
			s, alice, cookie := directoryWorld(t)
			if code := directoryEvent(t, s, c.event, "e1", scimBody("alice", c.org, c.active, "alice")); code != http.StatusNoContent {
				t.Fatalf("%d", code)
			}
			if signedIn(s, cookie) {
				t.Error("still signed in")
			}
			u, err := s.store.Users().GetUserByID(context.Background(), alice.ID)
			switch {
			case c.deleted && err == nil:
				t.Errorf("not deleted: %+v", u)
			case !c.deleted && (err != nil || u.Status != "inactive"):
				t.Errorf("want kept and inactive: %+v %v", u, err)
			}
		})
	}
}

// An event refused before it was applied is forgotten by the replay guard, so KyIdentity's retry
// under the same event ID is applied rather than acknowledged as a duplicate.
func TestTenantDirectoryRetryAfterARefusalIsApplied(t *testing.T) {
	s, alice, cookie := directoryWorld(t)
	bad := scimBody("alice", "org-a", false, "alice")
	delete(bad, "active") // refused: an update must say whether the account is active
	if code := directoryEvent(t, s, "user.updated", "e1", bad); code != http.StatusBadRequest {
		t.Fatalf("refusal: %d", code)
	}
	if code := directoryEvent(t, s, "user.updated", "e1", scimBody("alice", "org-a", false, "alice")); code != http.StatusNoContent || signedIn(s, cookie) {
		t.Fatalf("retry: %d, signed in %v", code, signedIn(s, cookie))
	}
	if u, _ := s.store.Users().GetUserByID(context.Background(), alice.ID); u.Status != "inactive" {
		t.Errorf("the retry was not applied: %+v", u)
	}
}

// A replayed removal is applied again: a retry that raced a first delivery which then failed must
// not be acknowledged as done.
func TestTenantDirectoryReplayedRemovalApplies(t *testing.T) {
	s, alice, _ := directoryWorld(t)
	ctx := context.Background()
	if code := directoryEvent(t, s, "user.deactivated", "e1", scimBody("alice", "org-a", false, "alice")); code != http.StatusNoContent {
		t.Fatal(code)
	}
	alice.Status = "active" // as if the first delivery had not landed
	if err := s.store.Users().UpdateUser(ctx, alice); err != nil {
		t.Fatal(err)
	}
	if code := directoryEvent(t, s, "user.deactivated", "e1", scimBody("alice", "org-a", false, "alice")); code != http.StatusNoContent {
		t.Fatalf("replay: %d", code)
	}
	if u, _ := s.store.Users().GetUserByID(ctx, alice.ID); u.Status != "inactive" {
		t.Errorf("a replayed removal was not applied: %+v", u)
	}
}

// A replayed active update still ends a stored administrator's sessions (the body cannot carry
// app roles), and never rewrites the profile.
func TestTenantDirectoryReplayedUpdateStillRevokesAnAdmin(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-staff": "active"})
	s.config.SSO.Enabled, s.config.SSO.KySignOnHMACSecret = true, directorySecret
	idp.extra, idp.roles = map[string]any{"org_id": "org-staff"}, []string{access.AdminAppRole}
	ctx := context.Background()
	first := ssoSession(ssoLogin(t, s, idp, "staffer", "sid-1"))
	staffer, err := s.store.Users().GetUserBySSO(ctx, "kysignon", "staffer")
	if err != nil || staffer.Role != "admin" || first == nil {
		t.Fatalf("staffer: %+v %v", staffer, err)
	}
	if code := directoryEvent(t, s, "user.updated", "e1", scimBody("staffer", "org-staff", true, "first")); code != http.StatusNoContent || signedIn(s, first) {
		t.Fatalf("update: %d, signed in %v", code, signedIn(s, first))
	}
	second := ssoSession(ssoLogin(t, s, idp, "staffer", "sid-2")) // as if the first delivery had not landed
	if second == nil || !signedIn(s, second) {
		t.Fatal("second sign-in")
	}
	if err := s.store.Users().UpdateKySignOnProfile(ctx, staffer.ID, "newer", "newer@example.com", 1); err != nil {
		t.Fatal(err)
	}
	if code := directoryEvent(t, s, "user.updated", "e1", scimBody("staffer", "org-staff", true, "first")); code != http.StatusNoContent || signedIn(s, second) {
		t.Errorf("replay: %d, administrator still signed in %v", code, signedIn(s, second))
	}
	if u, _ := s.store.Users().GetUserByID(ctx, staffer.ID); u.DisplayName != "newer" {
		t.Errorf("a replay rewrote the profile: %+v", u)
	}
}

// A removal reaches an account of the bound issuer whatever provider row it is, such as a SCIM
// row a KyIdentity login adopted.
func TestTenantDirectoryRemovalReachesEveryProvider(t *testing.T) {
	s, _, _ := directoryWorld(t)
	ctx := context.Background()
	bound, err := sso.Bound(ctx, s.store.Settings())
	if err != nil {
		t.Fatal(err)
	}
	scim := &store.User{ID: "usr_scimrow", Username: "scimrow", Role: "user", Status: "active", SSOProvider: "scim", SSOSubject: "scim-sub", SSOIssuer: bound, OrgID: "org-a"}
	if err := s.store.Users().CreateUser(ctx, scim); err != nil {
		t.Fatal(err)
	}
	if code := directoryEvent(t, s, "user.deactivated", "e1", scimBody("scim-sub", "org-a", false, "x")); code != http.StatusNoContent {
		t.Fatal(code)
	}
	if u, _ := s.store.Users().GetUserByID(ctx, scim.ID); u.Status != "inactive" {
		t.Errorf("a SCIM row of the bound issuer kept access: %+v", u)
	}
}

// An MFA reset ends sessions and keeps the account active; the directory never creates or
// activates an account; a bad signature is refused.
func TestTenantDirectoryNeverGrants(t *testing.T) {
	s, alice, cookie := directoryWorld(t)
	ctx := context.Background()
	if code := directoryEvent(t, s, "user.mfa_reset", "e1", scimBody("alice", "", true, "alice")); code != http.StatusNoContent || signedIn(s, cookie) {
		t.Fatalf("mfa reset: %d, signed in %v", code, signedIn(s, cookie))
	}
	if u, _ := s.store.Users().GetUserByID(ctx, alice.ID); u.Status != "active" {
		t.Errorf("mfa reset deactivated: %+v", u)
	}
	if code := directoryEvent(t, s, "user.created", "e2", scimBody("bob", "org-a", true, "bob")); code != http.StatusNoContent {
		t.Fatalf("unknown account: %d", code)
	}
	if _, err := s.store.Users().GetUserBySSO(ctx, "kysignon", "bob"); err == nil {
		t.Error("the directory created an account")
	}
	if err := s.store.Users().RevokeSSOUser(ctx, alice.ID, true); err != nil {
		t.Fatal(err)
	}
	if code := directoryEvent(t, s, "user.updated", "e4", scimBody("alice", "org-a", true, "alice")); code != http.StatusNoContent {
		t.Fatal(code)
	}
	if u, _ := s.store.Users().GetUserByID(ctx, alice.ID); u.Status != "inactive" {
		t.Errorf("the directory activated an account that it had not ended: %+v", u)
	}

	raw, _ := json.Marshal(scimBody("alice", "org-a", false, "alice"))
	h, _ := syncauth.Sign([]byte("another-secret-0123456789abcdefghij"), time.Now(), "user.deactivated", "e5", raw)
	r := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/sync", bytes.NewReader(raw))
	h.Apply(r)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("bad signature: %d", w.Code)
	}
}

// A second factor reset ends what was signed in up to its time, or within a minute after it by this server's
// clock: a late delivery leaves a newer sign-in alone. Without a proper time it ends everything.
func TestTenantDirectoryResetSparesNewerSignIns(t *testing.T) {
	s, alice, cookie := directoryWorld(t)
	reset := time.Now().Add(-time.Hour).Truncate(time.Second)
	for i, c := range []struct {
		at     any
		signed time.Duration
		stays  bool
	}{
		{reset.Unix(), 2 * time.Minute, true}, {reset.Unix(), 30 * time.Second, false}, {reset.Unix(), 0, false}, {reset.Unix(), -time.Hour, false},
		{nil, 2 * time.Minute, false}, {fmt.Sprint(reset.Unix()), 2 * time.Minute, false}, {0, 2 * time.Minute, false}, {float64(reset.Unix()) + .5, 2 * time.Minute, false},
	} {
		if _, err := rawSQL(t, s).Exec(`DELETE FROM sessions`); err != nil {
			t.Fatal(err)
		}
		if err := s.store.Sessions().CreateSession(t.Context(), &store.Session{TokenHash: crypto.SHA256Hex([]byte(cookie.Value)), UserID: alice.ID, CreatedAt: reset.Add(c.signed).UTC(), ExpiresAt: time.Now().Add(time.Hour)}, store.Credentials{}); err != nil {
			t.Fatal(err)
		}
		body := scimBody("alice", "org-a", true, "alice")
		if c.at != nil {
			body["ky_event_at"] = c.at
		}
		if code := directoryEvent(t, s, "user.mfa_reset", fmt.Sprint("r", i), body); code != http.StatusNoContent || signedIn(s, cookie) != c.stays {
			t.Errorf("%v, signed in %s after: %d, stays %v", c.at, c.signed, code, signedIn(s, cookie))
		}
	}
}

// Failure preserves content for retry while taking the erased account's access away.
type refusedErasureStore struct{ store.Store }
type refusedErasureUsers struct{ store.UserStore }

func (s refusedErasureStore) Users() store.UserStore { return refusedErasureUsers{s.Store.Users()} }
func (u refusedErasureUsers) DeleteUser(context.Context, string) error {
	return fmt.Errorf("handover refused")
}

func TestTenantDirectoryFailedErasureStillRevokes(t *testing.T) {
	s, alice, cookie := directoryWorld(t)
	original := s.store
	s.store = refusedErasureStore{original}
	if code := directoryEvent(t, s, "user.erased", "erase-retry", scimBody("alice", "org-a", false, "alice")); code != http.StatusServiceUnavailable {
		t.Fatalf("failed erasure: %d", code)
	}
	if signedIn(s, cookie) {
		t.Fatal("erased account kept its session after handover failure")
	}
	u, err := original.Users().GetUserByID(context.Background(), alice.ID)
	if err != nil || u.Status != "inactive" || u.Username != "removed:"+alice.ID || u.DisplayName != "" || u.Email != "" {
		t.Fatalf("account not kept, inactive and without a name: %+v %v", u, err)
	}
	s.store = original
	// Neither access nor the name comes back with an event that arrives before the retry.
	if code := directoryEvent(t, s, "user.updated", "late", scimBody("alice", "org-a", true, "alice")); code != http.StatusNoContent {
		t.Fatalf("a late update: %d", code)
	}
	if u, err = original.Users().GetUserByID(context.Background(), alice.ID); err != nil || u.Status != "inactive" || u.Username != "removed:"+alice.ID || u.DisplayName != "" || u.Email != "" {
		t.Fatalf("a late update changed the account: %+v %v", u, err)
	}
	if code := directoryEvent(t, s, "user.erased", "erase-retry", scimBody("alice", "org-a", false, "alice")); code != http.StatusNoContent {
		t.Fatalf("retry: %d", code)
	}
	if _, err := original.Users().GetUserByID(context.Background(), alice.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("retry left the account: %v", err)
	}
}
