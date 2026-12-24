package scim_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/scim"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// SCIM says how somebody is now, so its creation takes a disabling back that came before the account, but
// never a deletion.
func TestSCIMCreateAfterARemoval(t *testing.T) {
	h, st, token := scimWithStore(t)
	inAMinute := store.DirectoryOrder{Revision: time.Now().Unix() + 60, Signed: time.Now().Add(time.Minute)} // whatever the second
	for _, tc := range []struct {
		subject, active string
		final           bool
		want            int
	}{{"off", "true", false, http.StatusCreated}, {"still-off", "false", false, http.StatusCreated}, {"gone", "true", true, http.StatusForbidden}, {"gone", "false", true, http.StatusForbidden}} {
		scope, err := scim.Scope(t.Context(), st.Settings())
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Users().EndUnknownSubject(t.Context(), scope.Issuer, tc.subject, store.DefaultOrg, tc.final, inAMinute); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/scim/v2/Users", strings.NewReader(`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"userName":"`+tc.subject+`","externalId":"`+tc.subject+`","active":`+tc.active+`}`))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/scim+json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s active=%s: %d %s", tc.subject, tc.active, w.Code, w.Body)
		}
	}
}

// Removed before they had an account, created inactive by SCIM, activated and deleted again: the account went
// on from the old end, which keeps nobody out any more once the account is gone.
func TestSCIMDeletionAfterAnOldRemoval(t *testing.T) {
	h, st, token := scimWithStore(t)
	scope, err := scim.Scope(t.Context(), st.Settings())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Users().EndUnknownSubject(t.Context(), scope.Issuer, "ann", store.DefaultOrg, false, store.DirectoryOrder{Revision: 1, Signed: time.Now()}); err != nil {
		t.Fatal(err)
	}
	signIn := func() error {
		return st.Users().CreateUser(t.Context(), &store.User{ID: "usr_ann", Username: "ann", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "ann", SSOIssuer: scope.Issuer})
	}
	if err := signIn(); !errors.Is(err, store.ErrSubjectEnded) {
		t.Fatal(err)
	}
	do := func(method, path, body string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, "/scim/v2/Users"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/scim+json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body)
		}
		return w.Body.String()
	}
	const person = `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"userName":"ann","externalId":"ann","active":`
	do(http.MethodPost, "", person+`false}`, http.StatusCreated)
	u, err := st.Users().GetUserBySSO(t.Context(), "scim", "ann")
	if err != nil {
		t.Fatal(err)
	}
	do(http.MethodPut, "/"+u.ID, person+`true}`, http.StatusOK)
	do(http.MethodDelete, "/"+u.ID, "", http.StatusNoContent)
	if err := signIn(); err != nil {
		t.Fatalf("after SCIM deleted the account: %v", err)
	}
}

// A deleted person's account that is still here: SCIM can neither create them again nor activate it.
func TestSCIMNeverGivesADeletedPersonBack(t *testing.T) {
	h, st, token := scimWithStore(t)
	scope, err := scim.Scope(t.Context(), st.Settings())
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(st.Users().CreateUser(t.Context(), &store.User{ID: "usr_ann", Username: "ann", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "ann", SSOIssuer: scope.Issuer}),
		st.Users().EndSSOUser(t.Context(), "usr_ann", store.DirectoryOrder{Revision: 1, Signed: time.Now(), Deleted: true})); err != nil {
		t.Fatal(err)
	}
	const schema = `{"schemas":["urn:ietf:params:scim:`
	const person = schema + `schemas:core:2.0:User"],"userName":"ann","externalId":"ann","active":true}`
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "", person}, {http.MethodPut, "/usr_ann", person},
		{http.MethodPatch, "/usr_ann", schema + `api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","path":"active","value":true}]}`},
	} {
		r := httptest.NewRequest(tc.method, "/scim/v2/Users"+tc.path, strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/scim+json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "The directory deleted this person") {
			t.Errorf("%s: %d %s", tc.method, w.Code, w.Body)
		}
	}
	if u, err := st.Users().GetUserByID(t.Context(), "usr_ann"); err != nil || u.Status != "inactive" || u.Username != "removed:usr_ann" {
		t.Fatalf("%+v %v", u, err)
	}
}

// fasterSignIn makes the account of a first sign-in under way just before the directory's own write about
// somebody without one.
type fasterSignIn struct {
	store.Store
	account *store.User
}
type fasterSignInUsers struct {
	store.UserStore
	f *fasterSignIn
}

func (f *fasterSignIn) Users() store.UserStore { return fasterSignInUsers{f.Store.Users(), f} }

func (u fasterSignInUsers) signIn(ctx context.Context) error {
	if u.f.account == nil {
		return nil
	}
	account := u.f.account
	u.f.account = nil
	return u.UserStore.CreateUser(ctx, account)
}

func (u fasterSignInUsers) CreateDirectoryUser(ctx context.Context, user *store.User, at *store.DirectoryOrder) error {
	return errors.Join(u.signIn(ctx), u.UserStore.CreateDirectoryUser(ctx, user, at))
}

// SCIM's creation beside the person's first sign-in: that sign-in's account is adopted, in the same request.
// A second creation finds one that SCIM has already.
func TestSCIMCreateBesideAFirstSignIn(t *testing.T) {
	_, st, _ := scimWithStore(t)
	scope, err := scim.Scope(t.Context(), st.Settings())
	if err != nil {
		t.Fatal(err)
	}
	faster := &fasterSignIn{Store: st}
	srv := scim.NewServer(faster, config.SCIMConfig{Enabled: true, BearerToken: "t"}, "http://localhost:8080")
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux.Handle)
	create := func(username, externalID, active string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/scim/v2/Users", strings.NewReader(`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"userName":"`+username+`","externalId":"`+externalID+`","active":`+active+`}`))
		r.Header.Set("Authorization", "Bearer t")
		r.Header.Set("Content-Type", "application/scim+json")
		w := httptest.NewRecorder()
		srv.AuthMiddleware(mux).ServeHTTP(w, r)
		return w
	}
	for _, tc := range []struct{ subject, active, status string }{{"ann", "true", "active"}, {"ben", "false", "inactive"}} {
		faster.account = &store.User{ID: "usr_" + tc.subject, Username: tc.subject, Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: tc.subject, SSOIssuer: scope.Issuer}
		if w := create(tc.subject, tc.subject, tc.active); w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"usr_`+tc.subject+`"`) {
			t.Fatalf("%s: %d %s", tc.subject, w.Code, w.Body)
		}
		if u, err := st.Users().GetUserBySSO(t.Context(), "kysignon", tc.subject); err != nil || u.Status != tc.status {
			t.Fatalf("%s: %+v %v", tc.subject, u, err)
		}
	}
	if w := create("cleo", "cleo", "true"); w.Code != http.StatusCreated {
		t.Fatal(w.Code, w.Body)
	}
	if w := create("cleo-renamed", "cleo", "true"); w.Code != http.StatusConflict {
		t.Fatalf("a second account for one person: %d %s", w.Code, w.Body)
	}
	if n, err := st.Users().CountUsers(t.Context()); err != nil || n != 3 {
		t.Fatalf("%d accounts %v", n, err)
	}
}
