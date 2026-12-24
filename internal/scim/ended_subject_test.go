package scim_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/scim"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// SCIM says how somebody is now, so its creation takes a disabling back that came before the account, but
// never a deletion.
func TestSCIMCreateAfterARemoval(t *testing.T) {
	h, st, token := scimWithStore(t)
	for _, tc := range []struct {
		subject, active string
		final           bool
		want            int
	}{{"off", "true", false, http.StatusCreated}, {"still-off", "false", false, http.StatusCreated}, {"gone", "true", true, http.StatusForbidden}, {"gone", "false", true, http.StatusForbidden}} {
		scope, err := scim.Scope(t.Context(), st.Settings())
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Users().EndUnknownSubject(t.Context(), scope.Issuer, tc.subject, store.DefaultOrg, tc.final, store.DirectoryOrder{Revision: 1}); err != nil {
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

func (u fasterSignInUsers) CreateUser(ctx context.Context, user *store.User) error {
	return errors.Join(u.signIn(ctx), u.UserStore.CreateUser(ctx, user))
}

func (u fasterSignInUsers) EndUnknownSubject(ctx context.Context, issuer, subject string, org store.OrgID, final bool, at store.DirectoryOrder) error {
	return errors.Join(u.signIn(ctx), u.UserStore.EndUnknownSubject(ctx, issuer, subject, org, final, at))
}

func (u fasterSignInUsers) ReviveUnknownSubject(ctx context.Context, issuer, subject string, at store.DirectoryOrder) error {
	return errors.Join(u.signIn(ctx), u.UserStore.ReviveUnknownSubject(ctx, issuer, subject, at))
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
