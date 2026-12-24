package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func ssoPerson(id, subject, status string) *User {
	return &User{ID: id, Username: id, Role: "user", Status: status, SSOProvider: "kysignon", SSOSubject: subject, SSOIssuer: "iss"}
}

// What the directory said last about somebody without an account decides whether they get one: by its
// number and by when it was signed, as for an account.
func TestTheDirectorysLastWordAboutAnUnknownPerson(t *testing.T) {
	const active, ended, final = "active", "ended", "final"
	type say struct {
		what             string
		revision, signed int64
		replay           bool
		want             error
	}
	for name, tc := range map[string]struct {
		says  []say
		state string
	}{
		"nothing but an activation":      {[]say{{active, 5, 5, false, nil}}, active},
		"disabled":                       {[]say{{ended, 5, 5, false, nil}}, ended},
		"enabled again":                  {[]say{{ended, 5, 5, false, nil}, {active, 6, 6, false, nil}}, active},
		"an older activation":            {[]say{{ended, 5, 5, false, nil}, {active, 4, 4, false, nil}}, ended},
		"older, signed anew":             {[]say{{ended, 5, 5, false, nil}, {active, 4, 6, false, ErrOutOfOrder}}, ended},
		"newer, signed too early":        {[]say{{ended, 5, 5, false, nil}, {active, 6, 5, false, ErrOutOfOrder}}, ended},
		"a copy of an older activation":  {[]say{{ended, 5, 5, false, nil}, {active, 4, 6, true, nil}}, ended},
		"a retry of the enabling":        {[]say{{ended, 5, 5, false, nil}, {active, 6, 6, true, nil}}, active},
		"a late disabling":               {[]say{{ended, 5, 5, false, nil}, {active, 7, 7, false, nil}, {ended, 6, 6, false, nil}}, active},
		"disabled twice":                 {[]say{{ended, 5, 5, false, nil}, {active, 7, 7, false, nil}, {ended, 8, 8, false, nil}}, ended},
		"an older disabling comes later": {[]say{{ended, 8, 8, false, nil}, {ended, 5, 5, false, nil}, {active, 7, 9, false, ErrOutOfOrder}}, ended},
		"deleted":                        {[]say{{final, 5, 5, false, nil}, {active, 9, 9, false, nil}}, final},
		"deleted after a disabling":      {[]say{{ended, 5, 5, false, nil}, {final, 6, 6, false, nil}, {ended, 7, 7, false, nil}, {active, 9, 9, false, nil}}, final},
		"a deletion that comes late":     {[]say{{ended, 5, 5, false, nil}, {active, 7, 7, false, nil}, {final, 6, 6, false, nil}}, final},
	} {
		t.Run(name, func(t *testing.T) {
			eachDialect(t, func(t *testing.T, s *SQLStore) {
				ctx, users := t.Context(), s.Users()
				for i, e := range tc.says {
					at := DirectoryOrder{Revision: e.revision, Signed: time.Unix(1700000000+e.signed, 0), Replay: e.replay}
					var err error
					if e.what == active {
						err = users.ReviveUnknownSubject(ctx, "iss", "sub", at)
					} else {
						err = users.EndUnknownSubject(ctx, "iss", "sub", "org-new", e.what == final, at)
					}
					if !errors.Is(err, e.want) {
						t.Fatalf("event %d: %v, want %v", i, err, e.want)
					}
				}
				// Another provider's person with that ID is somebody else.
				other := ssoPerson("other", "sub", "active")
				other.SSOIssuer = "iss2"
				if err := users.CreateUser(ctx, other); err != nil {
					t.Fatal(err)
				}
				// An inactive account gives nobody access, so only what is final stops one.
				for _, status := range []string{"active", "inactive"} {
					err := users.CreateUser(ctx, ssoPerson("u-"+status, "sub", status))
					if refused := tc.state == final || tc.state == ended && status == "active"; refused != errors.Is(err, ErrSubjectEnded) || !refused && err != nil {
						t.Fatalf("%s account: %v", status, err)
					}
					if err == nil && status == "active" { // one person, one account
						if err := users.CreateUser(ctx, ssoPerson("u-again", "sub", status)); !errors.Is(err, ErrSubjectExists) {
							t.Fatalf("a second account: %v", err)
						}
						generic := ssoPerson("u-oidc", "sub", status) // a generic OIDC login's is its own
						generic.SSOProvider = "oidc"
						if err := users.CreateUser(ctx, generic); err != nil {
							t.Fatalf("a generic OIDC account: %v", err)
						}
						break
					}
				}
			})
		})
	}
}

// Nobody signs in to a deleted org, and its purge may be over: nothing is kept that nobody deletes again.
func TestAnEndInADeletedOrgIsNotKept(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := t.Context()
		if _, err := s.db.ExecContext(ctx, `INSERT INTO orgs (id, status) VALUES ('org-gone', 'deleted'), ('org-off', 'suspended')`); err != nil {
			t.Fatal(err)
		}
		for i, org := range []OrgID{"org-gone", "org-off", ""} {
			if err := s.Users().EndUnknownSubject(ctx, "iss", fmt.Sprint(i), org, true, DirectoryOrder{Revision: 1}); err != nil {
				t.Fatal(err)
			}
		}
		if got := fmt.Sprint(values(t, s, `SELECT subject FROM sso_ended_subjects ORDER BY subject`)); got != "[1 2]" {
			t.Fatal(got)
		}
	})
}

// A removal and the first sign-in at the same moment: either the account isn't made, or the removal hears
// that there is one to end. And a sign-in beside an erasure doesn't make the account anew.
func TestAnEndAndACreateAtOnce(t *testing.T) {
	eachDialectPair(t, func(t *testing.T, a, b *SQLStore) {
		ctx := context.Background()
		if a.driver != "postgres" { // one server has it alone, over one connection
			b = a
		}
		for round := range 40 {
			sub := fmt.Sprintf("sub-%d", round)
			atOnce := func(one, two func()) {
				var wg sync.WaitGroup
				start := make(chan struct{})
				for _, f := range []func(){one, two} {
					wg.Go(func() { <-start; f() })
				}
				close(start)
				wg.Wait()
			}
			var ended, created error
			atOnce(func() {
				ended = a.Users().EndUnknownSubject(ctx, "iss", sub, "org-new", false, DirectoryOrder{Revision: 1})
			}, func() { created = b.Users().CreateUser(ctx, ssoPerson("u-"+sub, sub, "active")) })
			if !(ended == nil && errors.Is(created, ErrSubjectEnded)) && !(errors.Is(ended, ErrSubjectExists) && created == nil) {
				t.Fatalf("round %d: the end: %v, the account: %v", round, ended, created)
			}

			// Two sign-ins, or one beside the directory, with different usernames: one account.
			twin := ssoPerson("twin-"+sub, "both-"+sub, "active")
			twin.SSOProvider = "scim"
			var first, second error
			atOnce(func() { first = a.Users().CreateUser(ctx, ssoPerson("both-"+sub, "both-"+sub, "active")) },
				func() { second = b.Users().CreateUser(ctx, twin) })
			if !(first == nil && errors.Is(second, ErrSubjectExists)) && !(errors.Is(first, ErrSubjectExists) && second == nil) {
				t.Fatalf("round %d: %v and %v", round, first, second)
			}

			old := ssoPerson("old-"+sub, "old-"+sub, "active")
			if err := a.Users().CreateUser(ctx, old); err != nil {
				t.Fatal(err)
			}
			again := *old
			again.ID = "again-" + sub
			var erased error
			atOnce(func() {
				erased = errors.Join(a.Users().RevokeErasedSSOUser(ctx, old.ID), a.Users().DeleteUser(ctx, old.ID))
			}, func() {
				for range 20 {
					if created = b.Users().CreateUser(ctx, &again); created == nil || errors.Is(created, ErrSubjectEnded) {
						return
					}
				}
			})
			if erased != nil || !errors.Is(created, ErrSubjectEnded) && !errors.Is(created, ErrAlreadyExists) {
				t.Fatalf("round %d: the erasure: %v, the account: %v", round, erased, created)
			}
		}
	})
}
