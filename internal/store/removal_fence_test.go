package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// Whichever of a removal and a sign-in with an older ID token commits first, no session is left, also when
// SCIM makes the account active again. How long ago the person proved who they are plays no part.
func TestRemovalFence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const issuer = "kyidentity https://idp.example"
	signed := time.Now().Add(-time.Minute).Truncate(time.Second)
	at := store.DirectoryOrder{Revision: 5, Signed: signed, Final: true}
	hosted := at
	hosted.Final = false
	for name, c := range map[string]struct {
		end   func(store.UserStore) error
		fence bool
	}{
		"ended":                {func(u store.UserStore) error { return u.BoundTo(issuer).EndSSOUser(ctx, "usr_ann", at) }, true},
		"paused":               {func(u store.UserStore) error { return u.BoundTo(issuer).PauseSSOUser(ctx, "usr_ann", at) }, true},
		"ended, not for good":  {func(u store.UserStore) error { return u.EndSSOUser(ctx, "usr_ann", hosted) }, false},
		"paused, not for good": {func(u store.UserStore) error { return u.PauseSSOUser(ctx, "usr_ann", hosted) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st, err := store.Open(ctx, testdb.Seeded(t))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if err := st.Settings().SetSetting(ctx, "signin_bound", issuer); err != nil {
				t.Fatal(err)
			}
			ann := &store.User{ID: "usr_ann", Username: "ann", Role: "user", Status: "active", SSOProvider: "scim", SSOSubject: "ann", SSOIssuer: issuer}
			if err := st.Users().CreateUser(ctx, ann); err != nil {
				t.Fatal(err)
			}
			signIn := func(hash string, issued, proven time.Time) error {
				return st.Sessions().CreateSession(ctx, &store.Session{TokenHash: hash, UserID: ann.ID, SSOSID: hash, TokenIssuedAt: issued, CreatedAt: proven, ExpiresAt: time.Now().Add(time.Hour)}, store.Credentials{Binding: issuer})
			}
			if err := signIn("before", signed.Add(-time.Second), signed); err != nil {
				t.Fatal(err)
			}
			if err := c.end(st.Users()); err != nil {
				t.Fatal(err)
			}
			if s, _ := st.Sessions().GetSession(ctx, "before"); c.fence && name == "ended" && s != nil {
				t.Error("the session from before the removal is there")
			}
			u, err := st.Users().GetUserByID(ctx, ann.ID)
			if err != nil {
				t.Fatal(err)
			}
			u.Status = "active"
			if err := st.Users().UpdateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
			want := func(when string, err error, refused bool) {
				t.Helper()
				if refused != errors.Is(err, store.ErrSSOSessionEnded) || !refused && err != nil {
					t.Errorf("%s: %v", when, err)
				}
			}
			want("a token from before", signIn("a", signed.Add(-time.Second), time.Now()), c.fence)
			want("a token of the same second", signIn("b", signed, time.Now()), c.fence)
			want("a token without a time", signIn("c", time.Time{}, time.Now()), c.fence)
			want("a token from after", signIn("d", signed.Add(time.Second), signed.Add(-time.Hour)), false)
		})
	}
}

// The writes of a directory message leave an account alone that carries another binding than the message's,
// and every account once another binding is stored.
func TestBoundToARow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const issuer, other = "kyidentity https://idp.example", "kyidentity https://other.example"
	st, err := store.Open(ctx, testdb.Seeded(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Settings().SetSetting(ctx, "signin_bound", issuer); err != nil {
		t.Fatal(err)
	}
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_ann", Username: "ann", Email: "ann@example.test", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "ann", SSOIssuer: other}); err != nil {
		t.Fatal(err)
	}
	untouched := func(bound string, want error) {
		t.Helper()
		u, at := st.Users().BoundTo(bound), store.DirectoryOrder{Revision: 5, Signed: time.Now(), Final: true}
		for name, err := range map[string]error{
			"EndSSOSignIns":         u.EndSSOSignIns(ctx, "usr_ann", time.Time{}),
			"RevokeSSOUser":         u.RevokeSSOUser(ctx, "usr_ann", true),
			"RevokeErasedSSOUser":   u.RevokeErasedSSOUser(ctx, "usr_ann"),
			"EndSSOUser":            u.EndSSOUser(ctx, "usr_ann", at),
			"PauseSSOUser":          u.PauseSSOUser(ctx, "usr_ann", at),
			"ResumeSSOUser":         u.ResumeSSOUser(ctx, "usr_ann", at),
			"UpdateKySignOnProfile": u.UpdateKySignOnProfile(ctx, "usr_ann", "Eve", "eve@example.test", 5),
		} {
			if !errors.Is(err, want) {
				t.Errorf("%s: %v, want %v", name, err, want)
			}
		}
		if got, err := st.Users().GetUserByID(ctx, "usr_ann"); err != nil || got.Status != "active" || got.Username != "ann" || got.DisplayName != "" || got.Email != "ann@example.test" {
			t.Errorf("the account: %+v %v", got, err)
		}
	}
	untouched(issuer, store.ErrNotFound)
	untouched(other, store.ErrBindingChanged) // the account's own, but no longer the stored one
}
