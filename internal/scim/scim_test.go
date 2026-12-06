package scim_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/scim"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func setupSCIMServer(t *testing.T) (*scim.Server, *http.ServeMux, string) {
	t.Helper()
	st, err := store.Open(context.Background(), testdb.Seeded(t))
	if err != nil {
		t.Fatalf("failed to open test store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	token := "scim-secret-bearer-token"
	srv := scim.NewServer(st, config.SCIMConfig{
		Enabled:     true,
		BearerToken: token,
	}, "http://localhost:8080")

	mux := http.NewServeMux()
	srv.RegisterRoutes(mux.Handle)
	return srv, mux, token
}

func TestSCIMUserLifecycle(t *testing.T) {
	t.Parallel()
	srv, mux, token := setupSCIMServer(t)
	handler := srv.AuthMiddleware(mux)

	// 1. Create SCIM User
	userPayload := map[string]any{
		"schemas":     []string{scim.SchemaUser},
		"userName":    "scim_alice",
		"displayName": "Alice SCIM",
		"active":      true,
		"emails": []map[string]any{
			{"value": "scim_alice@busnes.app", "primary": true},
		},
	}
	body, _ := json.Marshal(userPayload)

	req := httptest.NewRequest("POST", "/scim/v2/Users", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", w.Code, w.Body.String())
	}

	var created struct {
		ID       string `json:"id"`
		UserName string `json:"userName"`
		Active   bool   `json:"active"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	if created.UserName != "scim_alice" || !created.Active {
		t.Errorf("unexpected created SCIM user: %+v", created)
	}

	// 2. Query SCIM Users
	req = httptest.NewRequest("GET", "/scim/v2/Users?filter=userName%20eq%20%22scim_alice%22", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", w.Code)
	}

	var listResp struct {
		TotalResults int `json:"totalResults"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &listResp)
	if listResp.TotalResults != 1 {
		t.Errorf("expected 1 user result, got %d", listResp.TotalResults)
	}

	// 3. Patch SCIM User (Deactivate)
	patchPayload := map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "replace", "path": "active", "value": false},
		},
	}
	patchBody, _ := json.Marshal(patchPayload)
	req = httptest.NewRequest("PATCH", "/scim/v2/Users/"+created.ID, bytes.NewReader(patchBody))
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK after patch, got %d: %s", w.Code, w.Body.String())
	}

	var patched struct {
		Active bool `json:"active"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &patched)
	if patched.Active {
		t.Errorf("expected user to be deactivated after patch")
	}

	// 4. Delete SCIM User
	req = httptest.NewRequest("DELETE", "/scim/v2/Users/"+created.ID, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected 204 No Content, got %d", w.Code)
	}
}

func TestSCIMAuthEnforcement(t *testing.T) {
	t.Parallel()
	srv, mux, _ := setupSCIMServer(t)
	handler := srv.AuthMiddleware(mux)

	// Missing token -> 401
	req := httptest.NewRequest("GET", "/scim/v2/Users", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized for missing token, got %d", w.Code)
	}
}

func TestSCIMDeactivationRevokesAppPasswords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Seeded(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	token := "scim-secret-bearer-token"
	srv := scim.NewServer(st, config.SCIMConfig{Enabled: true, BearerToken: token}, "http://localhost:8080")
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux.Handle)
	handler := srv.AuthMiddleware(mux)

	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_ap", Username: "ap_user", Role: "user", Status: "active", SSOProvider: "scim"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppPasswords().Create(ctx, store.Seed, &store.AppPassword{Scope: store.ScopeDAV, ID: "pw1", UserID: "usr_ap", Label: "phone", Hash: "h"}, 0); err != nil {
		t.Fatal(err)
	}

	patch, _ := json.Marshal(map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
	})
	req := httptest.NewRequest("PATCH", "/scim/v2/Users/usr_ap", bytes.NewReader(patch))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", w.Code, w.Body.String())
	}
	if list, _ := st.AppPasswords().ListByUser(ctx, "usr_ap"); len(list) != 0 {
		t.Fatalf("app passwords survived deactivation: %d", len(list))
	}
}

func scimDo(t *testing.T, h http.Handler, token, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r *bytes.Reader
	if body == nil {
		r = bytes.NewReader(nil)
	} else {
		raw, _ := json.Marshal(body)
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// An IdP removes the admin role by sending no roles; the user must drop to everyday and lose
// every grant, or a deprovisioned administrator keeps the backup routes.
func TestSCIMRemovingRolesDemotesAdmin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Seeded(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	token := "scim-secret-bearer-token"
	srv := scim.NewServer(st, config.SCIMConfig{Enabled: true, BearerToken: token}, "http://localhost:8080")
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux.Handle)
	handler := srv.AuthMiddleware(mux)

	cases := map[string]func(id string) (string, any){
		"put empty roles": func(id string) (string, any) {
			return "PUT", map[string]any{"schemas": []string{scim.SchemaUser}, "userName": id, "active": true, "roles": []any{}}
		},
		"put without roles": func(id string) (string, any) {
			return "PUT", map[string]any{"schemas": []string{scim.SchemaUser}, "userName": id, "active": true}
		},
		"patch remove roles": func(string) (string, any) {
			return "PATCH", map[string]any{"schemas": []string{scim.SchemaPatchOp}, "Operations": []map[string]any{{"op": "remove", "path": "roles"}}}
		},
		"patch remove filtered role": func(string) (string, any) {
			return "PATCH", map[string]any{"schemas": []string{scim.SchemaPatchOp}, "Operations": []map[string]any{{"op": "remove", "path": `roles[value eq "admin"]`}}}
		},
		"patch remove urn roles": func(string) (string, any) {
			return "PATCH", map[string]any{"schemas": []string{scim.SchemaPatchOp}, "Operations": []map[string]any{{"op": "remove", "path": scim.SchemaUser + ":roles"}}}
		},
		"patch replace empty roles": func(string) (string, any) {
			return "PATCH", map[string]any{"schemas": []string{scim.SchemaPatchOp}, "Operations": []map[string]any{{"op": "replace", "path": "roles", "value": []any{}}}}
		},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			id := "usr_" + strings.ReplaceAll(name, " ", "_")
			if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: id, Role: "admin", Status: "active", SSOProvider: "scim"}); err != nil {
				t.Fatal(err)
			}
			if err := st.AppPasswords().Create(ctx, store.Seed, &store.AppPassword{Scope: store.ScopeDAV, ID: "pw_" + id, UserID: id, Label: "x", Hash: "h"}, 0); err != nil {
				t.Fatal(err)
			}
			method, body := req(id)
			if w := scimDo(t, handler, token, method, "/scim/v2/Users/"+id, body); w.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", method, w.Code, w.Body.String())
			}
			u, _ := st.Users().GetUserByID(ctx, id)
			if u.Role != "user" {
				t.Fatalf("role %q after removing roles", u.Role)
			}
			if list, _ := st.AppPasswords().ListByUser(ctx, id); len(list) != 0 {
				t.Fatal("grants survived the demotion")
			}
		})
	}
}

// eq is an exact, case-insensitive match on the named attribute; a substring hit would let an
// IdP update the wrong account.
func TestSCIMEqFilterIsExact(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Seeded(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	token := "scim-secret-bearer-token"
	srv := scim.NewServer(st, config.SCIMConfig{Enabled: true, BearerToken: token}, "http://localhost:8080")
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux.Handle)
	handler := srv.AuthMiddleware(mux)
	for _, u := range []*store.User{
		{ID: "usr_devops", Username: "devops", DisplayName: "ops", Email: "ops@example.com", Role: "user", Status: "active", SSOProvider: "scim"},
		{ID: "usr_ops", Username: "Ops", DisplayName: "Operations", Role: "user", Status: "active", SSOProvider: "scim"},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	ids := func(filter string) []string {
		w := scimDo(t, handler, token, "GET", "/scim/v2/Users?filter="+url.QueryEscape(filter), nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", filter, w.Code, w.Body.String())
		}
		var page struct{ Resources []struct{ ID string } }
		_ = json.Unmarshal(w.Body.Bytes(), &page)
		var out []string
		for _, r := range page.Resources {
			out = append(out, r.ID)
		}
		return out
	}
	for filter, want := range map[string]string{
		`userName eq "ops"`:                       "usr_ops",
		`displayName eq "ops"`:                    "usr_devops",
		`emails.value eq "OPS@example.com"`:       "usr_devops",
		`userName eq "%"`:                         "",
		`userName eq "devops" or userName eq "x"`: "invalid",
	} {
		if want == "invalid" {
			if w := scimDo(t, handler, token, "GET", "/scim/v2/Users?filter="+url.QueryEscape(filter), nil); w.Code != http.StatusBadRequest {
				t.Errorf("%s: want 400, got %d", filter, w.Code)
			}
			continue
		}
		got := strings.Join(ids(filter), ",")
		if got != want {
			t.Errorf("%s: got %q want %q", filter, got, want)
		}
	}
}

func TestSCIMAdminNeedsTheAppRole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Seeded(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	token := "scim-secret-bearer-token"
	srv := scim.NewServer(st, config.SCIMConfig{Enabled: true, BearerToken: token}, "http://localhost:8080")
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux.Handle)
	handler := srv.AuthMiddleware(mux)

	for value, want := range map[string]string{"kycalendar.admin": "admin", "admin": "user", "kypost.admin": "user"} {
		name := "u_" + strings.NewReplacer(".", "_").Replace(value)
		body := map[string]any{"schemas": []string{scim.SchemaUser}, "userName": name, "active": true,
			"roles": []any{map[string]any{"value": value, "primary": true}}}
		if w := scimDo(t, handler, token, "POST", "/scim/v2/Users", body); w.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", value, w.Code, w.Body.String())
		}
		u, err := st.Users().GetUserByUsername(ctx, name)
		if err != nil || u.Role != want {
			t.Fatalf("roles %q: role %q, want %q (%v)", value, u.Role, want, err)
		}
	}
}

// Deactivation revokes app passwords and keeps the personal calendar; reactivation finds it.
func TestSCIMDeactivationKeepsCalendars(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Seeded(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	token := "scim-secret-bearer-token"
	srv := scim.NewServer(st, config.SCIMConfig{Enabled: true, BearerToken: token}, "http://localhost:8080")
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux.Handle)
	handler := srv.AuthMiddleware(mux)

	id := "usr_dana"
	if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: "dana", Role: "user", Status: "active", SSOProvider: "scim"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Calendars().CreateCalendar(ctx, &store.Calendar{ID: "cal_dana", OwnerKind: "user", OwnerID: id, Slug: "default", Name: "Calendar"}, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.AppPasswords().Create(ctx, store.Seed, &store.AppPassword{Scope: store.ScopeDAV, ID: "pw_dana", UserID: id, Label: "phone", Hash: "h"}, 0); err != nil {
		t.Fatal(err)
	}
	patch := func(active bool) {
		body := map[string]any{"schemas": []string{scim.SchemaPatchOp}, "Operations": []map[string]any{{"op": "replace", "path": "active", "value": active}}}
		if w := scimDo(t, handler, token, "PATCH", "/scim/v2/Users/"+id, body); w.Code != http.StatusOK {
			t.Fatalf("PATCH active=%v: %d %s", active, w.Code, w.Body.String())
		}
	}
	patch(false)
	if u, _ := st.Users().GetUserByID(ctx, id); u.Status != "inactive" {
		t.Fatalf("status %q after deactivation", u.Status)
	}
	if list, _ := st.AppPasswords().ListByUser(ctx, id); len(list) != 0 {
		t.Fatal("deactivation kept the app passwords")
	}
	patch(true)
	if _, err := st.Calendars().GetCalendarBySlug(ctx, "user", id, "default"); err != nil {
		t.Fatalf("the personal calendar did not survive deactivation: %v", err)
	}
}

// A user who signed in through KySignOn first is the same person SCIM provisions later:
// KyIdentity's externalId is the ID token's sub. Create adopts the row instead of failing.
func TestSCIMCreateAdoptsKySignOnUser(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Seeded(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	token := "scim-secret-bearer-token"
	srv := scim.NewServer(st, config.SCIMConfig{Enabled: true, BearerToken: token}, "http://localhost:8080")
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux.Handle)
	handler := srv.AuthMiddleware(mux)

	id := "usr_yan"
	if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: "yan", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "sub-y", SSOIssuer: "kyidentity https://a.example"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppPasswords().Create(ctx, store.Seed, &store.AppPassword{Scope: store.ScopeDAV, ID: "pw_yan", UserID: id, Label: "phone", Hash: "h"}, 0); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"schemas": []string{scim.SchemaUser}, "userName": "yan.k", "externalId": "sub-y", "displayName": "Yan K", "active": true,
		"roles": []any{map[string]any{"value": "kycalendar.admin"}}}

	// Under another binding (or none), yan's row is another issuer's: never adopted, 409.
	for _, bound := range []string{"kyidentity https://b.example", ""} {
		if err := st.Settings().SetSetting(ctx, "signin_bound", bound); err != nil {
			t.Fatal(err)
		}
		if w := scimDo(t, handler, token, "POST", "/scim/v2/Users", body); w.Code != http.StatusConflict {
			t.Fatalf("bound %q: adoption of another issuer's row: %d %s, want 409", bound, w.Code, w.Body.String())
		}
		if u, _ := st.Users().GetUserByID(ctx, id); u.Username != "yan" || u.Role != "user" {
			t.Fatalf("bound %q: a refused adoption changed the row: %+v", bound, u)
		}
		if _, total, _ := st.Users().ListUsers(ctx, 0, 10, store.UserFilter{}); total != 1 {
			t.Fatalf("bound %q: a refused adoption created a row: %d users", bound, total)
		}
	}

	// Under yan's own binding the provisioned user is the same person.
	if err := st.Settings().SetSetting(ctx, "signin_bound", "kyidentity https://a.example"); err != nil {
		t.Fatal(err)
	}
	w := scimDo(t, handler, token, "POST", "/scim/v2/Users", body)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	if created.ID != id {
		t.Fatalf("created %q, want the existing %q", created.ID, id)
	}
	if _, total, _ := st.Users().ListUsers(ctx, 0, 10, store.UserFilter{}); total != 1 {
		t.Fatalf("a second user exists: %d users", total)
	}
	u, err := st.Users().GetUserByID(ctx, id)
	if err != nil || u.Username != "yan.k" || u.DisplayName != "Yan K" || u.Role != "admin" || u.SSOProvider != "kysignon" {
		t.Fatalf("SCIM attributes not applied: %+v %v", u, err)
	}
	if u.SSOIssuer != "kyidentity https://a.example" {
		t.Fatalf("adoption restamped the row to %q", u.SSOIssuer)
	}
	if err := st.Settings().SetSetting(ctx, "signin_bound", "kyidentity https://b.example"); err != nil {
		t.Fatal(err)
	}

	// A new row is stamped with the current binding.
	w = scimDo(t, handler, token, "POST", "/scim/v2/Users", map[string]any{"schemas": []string{scim.SchemaUser}, "userName": "zed", "externalId": "sub-z", "active": true})
	if w.Code != http.StatusCreated {
		t.Fatalf("create zed: %d %s", w.Code, w.Body.String())
	}
	if z, err := st.Users().GetUserBySSO(ctx, "scim", "sub-z"); err != nil || z.SSOIssuer != "kyidentity https://b.example" {
		t.Fatalf("new SCIM row: %+v %v, want the current binding", z, err)
	}
	if list, _ := st.AppPasswords().ListByUser(ctx, id); len(list) != 0 {
		t.Fatal("the role change kept the app passwords")
	}
}

// Access removal fails closed: a deactivation or demotion whose profile write fails (here a
// userName another row holds) still lands with every grant revoked, and SCIM gets the error.
// A change that grants access is all or nothing: it fails with the profile and changes nothing.
func TestSCIMAccessChangeWithAFailingProfileWrite(t *testing.T) {
	t.Parallel()
	user := func(active bool, roles ...string) map[string]any {
		body := map[string]any{"schemas": []string{scim.SchemaUser}, "userName": "taken", "active": active}
		if len(roles) > 0 {
			body["roles"] = []any{map[string]any{"value": roles[0]}}
		}
		return body
	}
	cases := []struct {
		name, role, status string
		method             string
		body               any
		wantRole, wantStat string
		revoked            bool
	}{
		{"put deactivation", "user", "active", "PUT", user(false), "user", "inactive", true},
		{"patch deactivation", "user", "active", "PATCH", map[string]any{"schemas": []string{scim.SchemaPatchOp}, "Operations": []map[string]any{
			{"op": "replace", "path": "active", "value": false}, {"op": "replace", "path": "userName", "value": "taken"}}}, "user", "inactive", true},
		{"put demotion", "admin", "active", "PUT", user(true), "user", "active", true},
		{"put promotion", "user", "active", "PUT", user(true, "kycalendar.admin"), "user", "active", false},
		{"put activation", "user", "inactive", "PUT", user(true), "user", "inactive", false},
		// Mixed changes split by direction: the removal lands with the revocation, the grant only
		// with the rest of the request, which fails.
		{"put deactivation with promotion", "user", "active", "PUT", user(false, "kycalendar.admin"), "user", "inactive", true},
		{"put reactivation with demotion", "admin", "inactive", "PUT", user(true), "user", "inactive", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, st, token := scimWithStore(t)
			ctx := context.Background()
			if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_taken", Username: "taken", Role: "user", Status: "active", SSOProvider: "scim", SSOSubject: "t1"}); err != nil {
				t.Fatal(err)
			}
			if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_dan", Username: "dan", Role: tc.role, Status: "active", SSOProvider: "scim", SSOSubject: "d1"}); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "tok_dan", UserID: "usr_dan", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, store.Credentials{PasswordHash: ""}); err != nil {
				t.Fatal(err)
			}
			if err := st.AppPasswords().Create(ctx, store.Seed, &store.AppPassword{Scope: store.ScopeDAV, ID: "pw_dan", UserID: "usr_dan", Label: "phone", Hash: "h"}, 0); err != nil {
				t.Fatal(err)
			}
			if tc.status != "active" {
				if err := st.Users().RevokeSSOUser(ctx, "usr_dan", true); err != nil {
					t.Fatal(err)
				}
			}
			w := scimDo(t, h, token, tc.method, "/scim/v2/Users/usr_dan", tc.body)
			if w.Code != http.StatusConflict {
				t.Fatalf("%d %s, want 409 for the username clash", w.Code, w.Body.String())
			}
			u, _ := st.Users().GetUserByID(ctx, "usr_dan")
			if u.Role != tc.wantRole || u.Status != tc.wantStat || u.Username != "dan" {
				t.Fatalf("after the failed request: %s/%s %q, want %s/%s \"dan\"", u.Role, u.Status, u.Username, tc.wantRole, tc.wantStat)
			}
			_, sessErr := st.Sessions().GetSession(ctx, "tok_dan")
			list, _ := st.AppPasswords().ListByUser(ctx, "usr_dan")
			if gone := errors.Is(sessErr, store.ErrNotFound) && len(list) == 0; tc.revoked && !gone {
				t.Fatalf("access removal left grants: session %v, %d app passwords", sessErr, len(list))
			}
			if tc.status == "active" && !tc.revoked && (sessErr != nil || len(list) != 1) {
				t.Fatalf("a refused grant revoked: session %v, %d app passwords", sessErr, len(list))
			}
		})
	}
}
