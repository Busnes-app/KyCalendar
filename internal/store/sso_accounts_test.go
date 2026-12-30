package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func TestBindSignInDisablesSSOAccounts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	ky := &store.User{ID: "usr_ky", Username: "ky", Role: "admin", Status: "active", SSOProvider: "kysignon", SSOSubject: "s1"}
	sc := &store.User{ID: "usr_sc", Username: "sc", Role: "user", Status: "active", SSOProvider: "scim", SSOSubject: "s2"}
	oi := &store.User{ID: "usr_oi", Username: "oi", Role: "user", Status: "active", SSOProvider: "oidc", SSOSubject: "s3"}
	lo := &store.User{ID: "usr_lo", Username: "lo", Role: "admin", Status: "active", SSOProvider: "local"}
	off := &store.User{ID: "usr_off", Username: "off", Role: "user", Status: "inactive", SSOProvider: "kysignon", SSOSubject: "s4"}
	seedUsers(t, st, ky, sc, oi, lo, off)
	for _, u := range []*store.User{ky, sc, oi, lo} {
		seedSession(t, st, u)
	}
	if err := st.Users().PauseSSOUser(ctx, sc.ID, store.DirectoryOrder{Revision: 1}); err != nil { // a paused person is one of them
		t.Fatal(err)
	}
	if err := st.Calendars().CreateCalendar(ctx, &store.Calendar{ID: "cal_ky", OwnerKind: "user", OwnerID: ky.ID, Slug: "default", Name: "Calendar"}, 0); err != nil {
		t.Fatal(err)
	}
	providers := []string{"kysignon", "scim"}
	if n, err := st.Users().CountSSOAccounts(ctx, providers); err != nil || n != 2 {
		t.Fatalf("count: %d %v, want 2", n, err)
	}
	if n, err := st.Users().BindSignIn(ctx, store.System, store.SignInBinding{Disable: providers}, nil); err != nil || n != 2 {
		t.Fatalf("disable: %d %v, want 2", n, err)
	}
	for _, u := range []*store.User{ky, sc, oi, lo, off} {
		got, _ := st.Users().GetUserByID(ctx, u.ID)
		_, sessErr := st.Sessions().GetSession(ctx, "tok_"+u.ID)
		hit := u == ky || u == sc || u == off
		if (got.Status == "inactive") != hit || (u != off && errors.Is(sessErr, store.ErrNotFound) != hit) {
			t.Errorf("%s: status %s, session %v; disabled want %v", u.ID, got.Status, sessErr, hit)
		}
	}
	if _, err := st.Calendars().GetCalendarByID(ctx, "cal_ky"); err != nil {
		t.Errorf("calendar did not survive: %v", err)
	}
	if n, err := st.Users().BindSignIn(ctx, store.System, store.SignInBinding{Disable: providers}, nil); err != nil || n != 0 {
		t.Fatalf("second run: %d %v, want 0", n, err)
	}
	if n, err := st.Users().BindSignIn(ctx, store.System, store.SignInBinding{}, nil); err != nil || n != 0 {
		t.Fatalf("empty list: %d %v, want 0", n, err)
	}
}

// Local accounts are never SSO accounts, whatever list the caller passes.
func TestBindSignInNeverTouchesLocal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	lo := &store.User{ID: "usr_lo", Username: "lo", Role: "admin", Status: "active", SSOProvider: "local"}
	seedUsers(t, st, lo)
	seedSession(t, st, lo)
	local := []string{"local"}
	if n, err := st.Users().CountSSOAccounts(ctx, local); err != nil || n != 0 {
		t.Fatalf("count local: %d %v, want 0", n, err)
	}
	if n, err := st.Users().BindSignIn(ctx, store.System, store.SignInBinding{Disable: local}, nil); err != nil || n != 0 {
		t.Fatalf("disable local: %d %v, want 0", n, err)
	}
	got, _ := st.Users().GetUserByID(ctx, lo.ID)
	if _, err := st.Sessions().GetSession(ctx, "tok_"+lo.ID); got.Status != "active" || err != nil {
		t.Fatalf("local account: status %s, session %v; want untouched", got.Status, err)
	}
}

// The binding and the settings are one write: settings land with it, and on Postgres an invalid
// value rolls back the disable too.
func TestBindSignInIsOneWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	ky := &store.User{ID: "usr_ky", Username: "ky", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "s1"}
	seedUsers(t, st, ky)
	if err := st.Settings().SetSetting(ctx, "a", "1"); err != nil {
		t.Fatal(err)
	}
	if testdb.Config(t).Driver == "postgres" {
		if _, err := st.Users().BindSignIn(ctx, store.System, store.SignInBinding{Disable: []string{"kysignon"}}, map[string]string{"b": "\xff"}); err == nil {
			t.Fatal("invalid UTF-8 was stored")
		}
		if u, _ := st.Users().GetUserByID(ctx, ky.ID); u.Status != "active" {
			t.Fatal("a failed bind kept the disable")
		}
	}
	n, err := st.Users().BindSignIn(ctx, store.System, store.SignInBinding{Disable: []string{"kysignon"}}, map[string]string{"a": "", "b": "2", "never": ""})
	if err != nil || n != 1 {
		t.Fatalf("bind: %d %v", n, err)
	}
	all, err := st.Settings().GetAllSettings(ctx)
	// tenancy_mode is the store's own row, written when it opened.
	if all[store.TenancySetting] == "single" {
		delete(all, store.TenancySetting)
	}
	if err != nil || len(all) != 1 || all["b"] != "2" {
		t.Fatalf("settings %v %v, want only b=2", all, err)
	}
}

// SetSSORole writes only the role, and only on an active SSO account.
func TestSetSSORoleTouchesOnlyActiveSSORoles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	ky := &store.User{ID: "usr_ky", Username: "ky", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "s1"}
	off := &store.User{ID: "usr_off", Username: "off", Role: "user", Status: "inactive", SSOProvider: "kysignon", SSOSubject: "s2"}
	lo := &store.User{ID: "usr_lo", Username: "lo", Role: "user", Status: "active", SSOProvider: "local"}
	seedUsers(t, st, ky, off, lo)
	if err := st.Users().SetSSORole(ctx, ky.ID, "admin", ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{off.ID, lo.ID, "usr_missing"} {
		if err := st.Users().SetSSORole(ctx, id, "admin", ""); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s: %v, want ErrNotFound", id, err)
		}
	}
	for id, want := range map[string]string{ky.ID: "admin active", off.ID: "user inactive", lo.ID: "user active"} {
		if got, _ := st.Users().GetUserByID(ctx, id); got.Role+" "+got.Status != want {
			t.Errorf("%s: %s %s, want %s", id, got.Role, got.Status, want)
		}
	}
}

// The directory webhook's writes only take access away: neither sets a row active, and neither
// reaches a local account; the profile write reaches only kysignon rows.
func TestWebhookWritesNeverActivate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	off := &store.User{ID: "usr_off", Username: "off", Role: "user", Status: "inactive", SSOProvider: "kysignon", SSOSubject: "s1"}
	on := &store.User{ID: "usr_on", Username: "on", Role: "admin", Status: "active", SSOProvider: "kysignon", SSOSubject: "s2"}
	sc := &store.User{ID: "usr_sc", Username: "sc", Role: "user", Status: "active", SSOProvider: "scim", SSOSubject: "s3"}
	lo := &store.User{ID: "usr_lo", Username: "lo", Role: "admin", Status: "active", SSOProvider: "local"}
	seedUsers(t, st, off, on, sc, lo)
	for _, u := range []*store.User{on, sc, lo} {
		seedSession(t, st, u)
	}
	for _, deactivate := range []bool{false, true} {
		if err := st.Users().RevokeSSOUser(ctx, off.ID, deactivate); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Users().UpdateKySignOnProfile(ctx, off.ID, "Off", "off@example", 0); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.Users().GetUserByID(ctx, off.ID); got.Status != "inactive" || got.DisplayName != "Off" {
		t.Fatalf("inactive row: %+v", got)
	}
	if err := st.Users().RevokeSSOUser(ctx, on.ID, false); err != nil {
		t.Fatal(err)
	}
	got, _ := st.Users().GetUserByID(ctx, on.ID)
	if _, err := st.Sessions().GetSession(ctx, "tok_"+on.ID); !errors.Is(err, store.ErrNotFound) || got.Status != "active" || got.Role != "admin" {
		t.Fatalf("revoke without deactivate: %+v session %v", got, err)
	}
	if err := st.Users().RevokeSSOUser(ctx, sc.ID, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.Users().GetUserByID(ctx, sc.ID); got.Status != "inactive" {
		t.Fatalf("scim row not deactivated: %+v", got)
	}
	if err := st.Users().RevokeSSOUser(ctx, lo.ID, true); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("local revoke: %v, want ErrNotFound", err)
	}
	for _, id := range []string{sc.ID, lo.ID, "usr_missing"} {
		if err := st.Users().UpdateKySignOnProfile(ctx, id, "X", "x@example", 0); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("profile write to %s: %v, want ErrNotFound", id, err)
		}
	}
	if got, _ := st.Users().GetUserByID(ctx, lo.ID); got.Status != "active" || got.DisplayName != "" {
		t.Fatalf("local account touched: %+v", got)
	}
	if _, err := st.Sessions().GetSession(ctx, "tok_"+lo.ID); err != nil {
		t.Fatalf("local session revoked: %v", err)
	}
}

// SetSSORole and UpdateSCIMUser revoke with the write, row first: UpdateSCIMUser only when role
// or status changed. A removal of access lands even if the profile write fails; a grant of
// access with a failing profile write changes nothing.
func TestSSOAccessWritesRevokeInTheSameTransaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	eve := &store.User{ID: "usr_eve", Username: "eve", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "e1"}
	dan := &store.User{ID: "usr_dan", Username: "dan", Role: "user", Status: "active", SSOProvider: "scim", SSOSubject: "d1"}
	loc := &store.User{ID: "usr_loc", Username: "loc", Role: "user", Status: "active", SSOProvider: "local"}
	seedUsers(t, st, eve, dan, loc)
	for _, u := range []*store.User{eve, dan, loc} {
		seedSession(t, st, u)
	}
	grants := func(id string) int {
		if _, err := st.Sessions().GetSession(ctx, "tok_"+id); err == nil {
			return 1
		}
		return 0
	}

	if err := st.Users().SetSSORole(ctx, eve.ID, "admin", ""); err != nil || grants(eve.ID) != 0 {
		t.Fatalf("SetSSORole: %v, %d grants left", err, grants(eve.ID))
	}
	if err := st.Users().SetSSORole(ctx, loc.ID, "admin", ""); !errors.Is(err, store.ErrNotFound) || grants(loc.ID) != 1 {
		t.Fatalf("SetSSORole on a local account: %v, %d grants", err, grants(loc.ID))
	}

	// A profile-only change keeps the grants.
	edited := *dan
	edited.DisplayName = "Dan D"
	if err := st.Users().UpdateSCIMUser(ctx, unbound, &edited, "user", "active"); err != nil || grants(dan.ID) != 1 {
		t.Fatalf("profile change: %v, %d grants", err, grants(dan.ID))
	}
	// A refused write (an exact duplicate username) changes nothing, the access change included.
	clash := edited
	clash.Username, clash.Role = "eve", "admin"
	if err := st.Users().UpdateSCIMUser(ctx, unbound, &clash, "user", "active"); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("duplicate username: %v", err)
	}
	if u, _ := st.Users().GetUserByID(ctx, dan.ID); u.Role != "user" || u.Username != "dan" || grants(dan.ID) != 1 {
		t.Fatalf("a refused write changed %+v, %d grants", u, grants(dan.ID))
	}
	// A deactivation fails closed: it lands with its revocation even when the profile write fails.
	off := edited
	off.Status, off.Username = "inactive", "eve"
	if err := st.Users().UpdateSCIMUser(ctx, unbound, &off, "user", "active"); !errors.Is(err, store.ErrAlreadyExists) || grants(dan.ID) != 0 {
		t.Fatalf("deactivation with a clashing name: %v, %d grants left", err, grants(dan.ID))
	}
	if u, _ := st.Users().GetUserByID(ctx, dan.ID); u.Status != "inactive" || u.Username != "dan" {
		t.Fatalf("after the failed profile write: %+v", u)
	}
	off.Username = "dan"
	if err := st.Users().UpdateSCIMUser(ctx, unbound, &off, "user", "inactive"); err != nil {
		t.Fatalf("deactivation: %v", err)
	}
	if u, _ := st.Users().GetUserByID(ctx, dan.ID); u.Status != "inactive" || u.DisplayName != "Dan D" || u.SSOProvider != "scim" {
		t.Fatalf("after deactivation: %+v", u)
	}
	// Without a clash a mixed change lands whole: deactivate and promote, then reactivate and demote.
	mixed := off
	mixed.Role = "admin"
	if err := st.Users().UpdateSCIMUser(ctx, unbound, &mixed, "user", "inactive"); err != nil {
		t.Fatalf("deactivate and promote: %v", err)
	}
	if u, _ := st.Users().GetUserByID(ctx, dan.ID); u.Status != "inactive" || u.Role != "admin" {
		t.Fatalf("after deactivate and promote: %+v", u)
	}
	mixed.Status, mixed.Role = "active", "user"
	if err := st.Users().UpdateSCIMUser(ctx, unbound, &mixed, "admin", "inactive"); err != nil {
		t.Fatalf("reactivate and demote: %v", err)
	}
	if u, _ := st.Users().GetUserByID(ctx, dan.ID); u.Status != "active" || u.Role != "user" {
		t.Fatalf("after reactivate and demote: %+v", u)
	}
	localEdit := *loc
	localEdit.Role = "admin"
	if err := st.Users().UpdateSCIMUser(ctx, unbound, &localEdit, "user", "active"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("UpdateSCIMUser on a local account: %v", err)
	}
	if u, _ := st.Users().GetUserByID(ctx, loc.ID); u.Role != "user" {
		t.Fatalf("a local account changed: %+v", u)
	}
}

// EndSSOUser with Final ends an account for good, unless it is active by something newer. A profile from a
// message with a lower number than the recorded one is not written.
func TestEndSSOUserFinalAndProfileOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	ann := &store.User{ID: "usr_ann", Username: "ann", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "s1"}
	seedUsers(t, st, ann)
	seedSession(t, st, ann)
	at := func(revision, second int64) store.DirectoryOrder {
		return store.DirectoryOrder{Revision: revision, Signed: time.Unix(second, 0), Final: true}
	}
	is := func(when, status, name string, session bool) {
		t.Helper()
		u, err := st.Users().GetUserByID(ctx, ann.ID)
		_, gone := st.Sessions().GetSession(ctx, "tok_"+ann.ID)
		if err != nil || u.Status != status || u.DisplayName != name || (gone == nil) != session {
			t.Fatalf("%s: %+v %v, session %v", when, u, err, gone)
		}
	}
	if err := st.Users().ResumeSSOUser(ctx, ann.ID, at(20, 200)); err != nil {
		t.Fatal(err)
	}
	if err := st.Users().UpdateKySignOnProfile(ctx, ann.ID, "Late", "late@example", 19); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a profile with a lower number: %v, want ErrNotFound", err)
	}
	if err := st.Users().UpdateKySignOnProfile(ctx, ann.ID, "Ann", "ann@example", 20); err != nil {
		t.Fatal(err)
	}
	if err := st.Users().ResumeSSOUser(ctx, ann.ID, at(15, 210)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an older activation of an active account, signed anew: %v, want ErrNotFound", err)
	}
	if err := st.Users().EndSSOUser(ctx, ann.ID, at(10, 100)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a late end: %v, want ErrNotFound", err)
	}
	is("a late end", "active", "Ann", true)
	if err := st.Users().EndSSOUser(ctx, ann.ID, at(30, 300)); err != nil {
		t.Fatal(err)
	}
	is("ended", "inactive", "Ann", false)
	if err := st.Users().ResumeSSOUser(ctx, ann.ID, at(40, 400)); err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	is("an activation after it", "inactive", "Ann", false)
	if err := st.Users().EndSSOUser(ctx, ann.ID, at(35, 500)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an older end, signed anew: %v, want ErrNotFound", err)
	}
	if err := st.Users().PauseSSOUser(ctx, ann.ID, at(35, 510)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an older pause, signed anew: %v, want ErrNotFound", err)
	}
	if err := st.Users().ResumeSSOUser(ctx, ann.ID, at(35, 520)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an older activation, signed anew: %v, want ErrNotFound", err)
	}
	if err := st.Users().UpdateKySignOnProfile(ctx, ann.ID, "Late", "late@example", 35); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("its profile: %v, want ErrNotFound", err)
	}
	if err := st.Users().EndSSOUser(ctx, ann.ID, at(50, 600)); err != nil {
		t.Fatalf("a newer end: %v", err)
	}
	is("ended again", "inactive", "Ann", false)
}
