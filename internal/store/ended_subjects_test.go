package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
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
		"an end without a number":        {[]say{{ended, 5, 5, false, nil}, {active, 7, 7, false, nil}, {ended, 0, 6, false, nil}}, ended},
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
						err = users.ReviveUnknownSubject(ctx, "iss", "sub", "org-new", at)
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
		// So with what was kept before the org was known, whatever names it now.
		at := DirectoryOrder{Revision: 2, Signed: time.Now()}
		if err := errors.Join(s.Users().EndUnknownSubject(ctx, "iss", "3", "", false, DirectoryOrder{Revision: 1}), s.Users().ReviveUnknownSubject(ctx, "iss", "3", "org-gone", at),
			s.Users().EndUnknownSubject(ctx, "iss", "2", "org-gone", true, at)); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(values(t, s, `SELECT subject FROM sso_ended_subjects ORDER BY subject`)); got != "[1]" {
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

// An account goes on from what was kept before it: a late copy of the old end doesn't end it, a new one does.
func TestAnAccountKnowsTheOrderFromBeforeIt(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx, users := t.Context(), s.Users()
		at := func(n int64) DirectoryOrder { return DirectoryOrder{Revision: n, Signed: time.Unix(1700000000+n, 0)} }
		if err := errors.Join(users.EndUnknownSubject(ctx, "iss", "ann", "org-a", false, at(5)), users.ReviveUnknownSubject(ctx, "iss", "ann", "org-a", at(7)),
			users.CreateUser(ctx, ssoPerson("ann", "ann", "active"))); err != nil {
			t.Fatal(err)
		}
		if got := values(t, s, `SELECT subject FROM sso_ended_subjects`); len(got) != 0 {
			t.Fatalf("still kept beside the account: %v", got)
		}
		if err := users.EndSSOUser(ctx, "ann", at(6)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a late copy: %v", err)
		}
		if got := fmt.Sprint(values(t, s, `SELECT status FROM users WHERE id = 'ann'`)); got != "[active]" {
			t.Fatalf("after a late copy: %s", got)
		}
		if err := users.EndSSOUser(ctx, "ann", at(8)); err != nil {
			t.Fatal(err)
		}
	})
}

// An end is the organisation's it was kept for: no other one's activation takes it back, nor one that names
// none, and no later end moves it. Where the first end named none, the next one that does counts.
func TestAnEndBelongsToItsOrg(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx, users := t.Context(), s.Users()
		at := func(n int64) DirectoryOrder { return DirectoryOrder{Revision: n, Signed: time.Unix(1700000000+n, 0)} }
		kept := func(when, want string) {
			t.Helper()
			if got := fmt.Sprint(values(t, s, `SELECT subject || ':' || org_id || ':' || state FROM sso_ended_subjects ORDER BY subject`)); got != want {
				t.Fatalf("%s: %s, want %s", when, got, want)
			}
		}
		if err := errors.Join(users.EndUnknownSubject(ctx, "iss", "ann", "org-a", false, at(1)), users.EndUnknownSubject(ctx, "iss", "ann", "org-b", false, at(2)),
			users.EndUnknownSubject(ctx, "iss", "ben", "", false, at(1)), users.EndUnknownSubject(ctx, "iss", "ben", "org-b", false, at(2))); err != nil {
			t.Fatal(err)
		}
		kept("ended", "[ann:org-a:1 ben:org-b:1]")
		for _, org := range []OrgID{"", "org-b"} {
			if err := users.ReviveUnknownSubject(ctx, "iss", "ann", org, at(9)); err != nil {
				t.Fatal(err)
			}
		}
		kept("another org's activation", "[ann:org-a:1 ben:org-b:1]")
		if err := errors.Join(users.ReviveUnknownSubject(ctx, "iss", "ann", "org-a", at(9)), users.ReviveUnknownSubject(ctx, "iss", "ben", "org-b", at(9))); err != nil {
			t.Fatal(err)
		}
		kept("their own", "[ann:org-a:0 ben:org-b:0]")
		// An activation names the org too, for its purge; also of what is final, which it doesn't take back.
		if err := errors.Join(users.EndUnknownSubject(ctx, "iss", "cleo", "", false, at(1)), users.ReviveUnknownSubject(ctx, "iss", "cleo", "org-b", at(9)),
			users.EndUnknownSubject(ctx, "iss", "dora", "", true, at(1)), users.ReviveUnknownSubject(ctx, "iss", "dora", "org-b", at(9))); err != nil {
			t.Fatal(err)
		}
		kept("the first to name an org", "[ann:org-a:0 ben:org-b:0 cleo:org-b:0 dora:org-b:2]")
	})
}

// The directory takes an end back and makes the account in one step: if there is no account, the end stands.
// And somebody who was removed isn't told that their old name belongs to somebody else now.
func TestADirectoryCreateTakesAnEndBackOnlyWithTheAccount(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx, users := t.Context(), s.Users()
		at := func(n int64) *DirectoryOrder {
			return &DirectoryOrder{Revision: n, Signed: time.Unix(1700000000+n, 0)}
		}
		if err := errors.Join(users.CreateUser(ctx, ssoPerson("taken", "somebody", "active")), s.Settings().SetSetting(ctx, "signin_bound", "iss")); err != nil {
			t.Fatal(err)
		}
		for _, subject := range []string{"scim", "webhook"} {
			if err := users.EndUnknownSubject(ctx, "iss", subject, "org-a", false, *at(5)); err != nil {
				t.Fatal(err)
			}
		}
		named := func(id, subject, name string) *User {
			u := ssoPerson(id, subject, "active")
			u.Username = name
			return u
		}
		for _, tc := range []struct {
			what string
			err  error
			want error
		}{
			{"a sign-in under a taken name", users.CreateUser(ctx, named("u1", "scim", "Taken")), ErrSubjectEnded},
			{"SCIM, taken name", users.CreateDirectoryUser(ctx, named("u1", "scim", "taken"), nil), ErrAlreadyExists},
			{"a sign-in after it", users.CreateUser(ctx, named("u1", "scim", "scim")), ErrSubjectEnded},
			{"SCIM", users.CreateDirectoryUser(ctx, named("u1", "scim", "scim"), nil), nil},
			{"the webhook, taken name", users.CreateDirectoryUser(ctx, named("u2", "webhook", "taken"), at(6)), ErrAlreadyExists},
			{"the webhook, in the same second", users.CreateDirectoryUser(ctx, named("u2", "webhook", "webhook"), at(5)), ErrOutOfOrder},
			{"the webhook, older", users.CreateDirectoryUser(ctx, named("u2", "webhook", "webhook"), at(4)), ErrOutOfOrder},
			{"a sign-in after these", users.CreateUser(ctx, named("u2", "webhook", "webhook")), ErrSubjectEnded},
			{"the webhook", users.CreateDirectoryUser(ctx, named("u2", "webhook", "webhook"), at(6)), nil},
		} {
			if !errors.Is(tc.err, tc.want) || tc.want == ErrAlreadyExists && errors.Is(tc.err, ErrSubjectExists) {
				t.Errorf("%s: %v, want %v", tc.what, tc.err, tc.want)
			}
		}
	})
}

// A restored server keeps only the deletions: whom the directory had disabled at the backup may be enabled
// since, and it doesn't say so again.
func TestARestoreForgetsWhoWasDisabled(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx, users := t.Context(), s.Users()
		now := DirectoryOrder{Revision: 1, Signed: time.Now()}
		if err := errors.Join(users.EndUnknownSubject(ctx, "iss", "disabled", "org-a", false, now), users.EndUnknownSubject(ctx, "iss", "deleted", "org-a", true, now), s.ResetAfterRestore(ctx)); err != nil {
			t.Fatal(err)
		}
		if err := users.CreateUser(ctx, ssoPerson("u1", "disabled", "active")); err != nil {
			t.Errorf("disabled at the backup: %v", err)
		}
		if err := users.CreateUser(ctx, ssoPerson("u2", "deleted", "active")); !errors.Is(err, ErrSubjectEnded) {
			t.Errorf("deleted before it: %v", err)
		}
	})
}

// What an erasure takes from the queue: a message by address alone is the erased person's if it was queued
// since they have their account and no other account of their organisation, newer or in use, had the address
// then. Their inbox goes, nobody else's.
func TestAnErasureTakesTheMessagesOfThatPerson(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx, users := t.Context(), s.Users()
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := s.db.ExecContext(ctx, s.rebind(q), args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO orgs (id, status) VALUES ('org-a', 'active'), ('org-b', 'active'), ('org-c', 'active')`)
		now := time.Now().UTC().Truncate(time.Second)
		for i, u := range []struct {
			id, status string
			org        OrgID
		}{{"older", "inactive", "org-a"}, {"ann", "active", "org-a"}, {"ben", "active", "org-b"}, {"newer", "inactive", "org-a"}, {"back", "active", "org-a"}, {"cleo", "active", "org-c"}, {"dora", "active", "org-b"}} {
			p := ssoPerson(u.id, u.id, u.status)
			p.OrgID, p.Email, p.CreatedAt = u.org, "ann@example.com", now.Add(time.Duration(i)*time.Hour)
			if err := users.CreateUser(ctx, p); err != nil {
				t.Fatal(err)
			}
			exec(`INSERT INTO scheduling_inbox (id, user_id, method, uid, message_id, skeleton, envelope_record, provenance, created_at) VALUES (?, ?, 'REQUEST', 'u', 'm', ?, ?, 'mail', ?)`, "in-"+u.id, u.id, []byte("x"), []byte("x"), now)
		}
		for _, m := range []struct {
			id    string
			org   OrgID
			hours float64
		}{{"to-older", "org-a", 0.5}, {"to-ann", "org-a", 1.5}, {"beside-ben", "org-a", 2.5}, {"to-newer", "org-a", 3.5}, {"to-ben-or-dora", "org-b", 7}} {
			exec(`INSERT INTO scheduling_outbox (id, dedupe_key, sender_id, method, recipient, body, status, next_attempt_at, created_at, recipient_id, org_id) VALUES (?, ?, 'somebody', 'REQUEST', 'mailto:Ann@example.com', ?, 'pending', ?, ?, '', ?)`,
				m.id, m.id, []byte("x"), now, now.Add(time.Duration(m.hours*float64(time.Hour))), m.org)
		}
		// Two accounts in use share org-b's address: neither erasure takes what may be the other's.
		if err := errors.Join(users.RevokeErasedSSOUser(ctx, "ann"), users.RevokeErasedSSOUser(ctx, "dora")); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(values(t, s, `SELECT id FROM scheduling_outbox ORDER BY id`)); got != "[to-ben-or-dora to-newer to-older]" {
			t.Errorf("the queue: %s", got)
		}
		if got := fmt.Sprint(values(t, s, `SELECT user_id FROM scheduling_inbox ORDER BY user_id`)); got != "[back ben cleo newer older]" {
			t.Errorf("inboxes: %s", got)
		}
		if err := users.UpdateKySignOnProfile(ctx, "ann", "Ann", "ann@example.com", 1); !errors.Is(err, ErrNotFound) {
			t.Errorf("a profile for a deleted person: %v", err)
		}
		if got := fmt.Sprint(values(t, s, `SELECT display_name || email FROM users WHERE id = 'ann'`)); got != "[]" {
			t.Errorf("the erased account's name: %s", got)
		}
	})
}

// An erasure beside the purge of the person's organisation: both take the person's row first, so neither
// waits for the other in a circle. The test holds a row that both need until both are waiting.
func TestAnErasureBesideThePurge(t *testing.T) {
	for _, tc := range []struct {
		name, held string
		purgeFirst bool
	}{
		{"the erasure first", `UPDATE sso_ended_subjects SET state = state WHERE subject = 'ann'`, false},
		{"the purge first", `UPDATE scheduling_outbox SET status = status WHERE id = 'm'`, true},
	} {
		t.Run(tc.name, func(t *testing.T) { erasureBesideThePurge(t, tc.held, tc.purgeFirst) })
	}
}

func erasureBesideThePurge(t *testing.T, held string, purgeFirst bool) {
	onPostgres(t)
	eachDialectPair(t, func(t *testing.T, a, b *SQLStore) {
		if a.driver != "postgres" {
			t.Skip("SQLite has one writer")
		}
		ctx := t.Context()
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := a.db.ExecContext(ctx, a.rebind(q), args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO orgs (id, status) VALUES ('org-gone', 'active')`)
		ann := ssoPerson("ann", "ann", "active")
		ann.OrgID = "org-gone"
		now := time.Now().UTC()
		if err := errors.Join(a.Users().CreateUser(ctx, ann), a.Sessions().CreateSession(ctx, &Session{TokenHash: "phone", UserID: "ann", CreatedAt: now, ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(time.Hour), Native: true}, ann.Credentials())); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO scheduling_outbox (id, dedupe_key, sender_id, method, recipient, body, status, next_attempt_at, created_at, recipient_id, org_id) VALUES ('m', 'm', 'ann', 'REQUEST', 'mailto:x@example.com', ?, 'pending', ?, ?, '', 'org-gone')`, []byte("x"), now, now)
		exec(`INSERT INTO sso_ended_subjects (issuer, subject, org_id, state, revision, signed) VALUES ('iss', 'ann', 'org-gone', 0, 0, 0)`)
		exec(`UPDATE orgs SET status = 'deleted' WHERE id = 'org-gone'`)

		hold, err := a.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer hold.Rollback()
		if _, err := hold.ExecContext(ctx, held); err != nil {
			t.Fatal(err)
		}
		erased, purged := make(chan error, 1), make(chan error, 1)
		both := []func(){
			func() { erased <- a.Users().RevokeErasedSSOUser(ctx, "ann") },
			func() { purged <- b.purgeRest(ctx, "org-gone", 0, 0) },
		}
		if purgeFirst {
			slices.Reverse(both)
		}
		for i, start := range both {
			go start()
			waitForBlocked(t, a, hold, i+1)
		}
		if err := hold.Rollback(); err != nil {
			t.Fatal(err)
		}
		// The erasure may find that the purge has taken the account.
		if e, p := <-erased, <-purged; p != nil || e != nil && !(purgeFirst && errors.Is(e, ErrNotFound)) {
			t.Fatalf("the erasure: %v, the purge: %v", e, p)
		}
		if got := values(t, a, `SELECT id FROM users WHERE org_id = 'org-gone'`); len(got) != 0 {
			t.Fatal(got)
		}
	})
}

// waitForBlocked waits until want others wait for the transaction hold, or for somebody who does.
func waitForBlocked(t *testing.T, s *SQLStore, hold *sql.Tx, want int) {
	t.Helper()
	var holder, n int
	if err := hold.QueryRowContext(t.Context(), `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	for range 500 {
		if err := s.db.QueryRowContext(t.Context(), `WITH RECURSIVE held(pid) AS (SELECT $1::int UNION
 SELECT a.pid FROM pg_stat_activity a JOIN held h ON h.pid = ANY(pg_blocking_pids(a.pid)) WHERE a.datname = current_database()) SELECT COUNT(*) - 1 FROM held`, holder).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%d wait, want %d", n, want)
}

// Two people of one organisation who wrote to each other are erased at once: both lock the messages in one
// order, so neither waits for the other in a circle. The test holds ann's last message until both wait.
func TestTwoErasuresAtOnce(t *testing.T) {
	onPostgres(t)
	eachDialectPair(t, func(t *testing.T, a, b *SQLStore) {
		if a.driver != "postgres" {
			t.Skip("SQLite has one writer")
		}
		ctx, now := t.Context(), time.Now().UTC()
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := a.db.ExecContext(ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO orgs (id, status) VALUES ('org-a', 'active')`)
		for _, id := range []string{"ann", "ben"} {
			p := ssoPerson(id, id, "active")
			p.OrgID, p.Email, p.CreatedAt = "org-a", id+"@example.com", now.Add(-time.Hour)
			if err := a.Users().CreateUser(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		// The first is ann's by its address alone: found apart from the others, it would come last.
		message := func(id, sender, to, toID string) {
			exec(`INSERT INTO scheduling_outbox (id, dedupe_key, sender_id, method, recipient, body, status, next_attempt_at, created_at, recipient_id, org_id) VALUES ($1, $1, $2, 'REQUEST', $3, $4, 'pending', $5, $5, $6, 'org-a')`,
				id, sender, "mailto:"+to+"@example.com", []byte("x"), now, toID)
		}
		message("m0", "ben", "ann", "")
		message("m1", "ann", "ben", "ben")
		message("m2", "ann", "ben", "ben")
		hold, err := a.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer hold.Rollback()
		if _, err := hold.ExecContext(ctx, `UPDATE scheduling_outbox SET status = status WHERE id = 'm2'`); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 2)
		for i, f := range []func() error{
			func() error { return a.Users().RevokeErasedSSOUser(ctx, "ann") },
			func() error { return b.Users().RevokeErasedSSOUser(ctx, "ben") },
		} {
			go func() { done <- f() }()
			waitForBlocked(t, a, hold, i+1)
		}
		if err := hold.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(<-done, <-done); err != nil {
			t.Fatal(err)
		}
		if got := values(t, a, `SELECT id FROM scheduling_outbox`); len(got) != 0 {
			t.Fatal(got)
		}
	})
}

// An invitation that arrives while its recipient is erased: nothing is in the inbox afterwards.
func TestNoInvitationArrivesAfterAnErasure(t *testing.T) {
	onPostgres(t)
	eachDialectPair(t, func(t *testing.T, a, b *SQLStore) {
		if a.driver != "postgres" {
			t.Skip("SQLite has one writer")
		}
		ctx := t.Context()
		if err := a.Users().CreateUser(ctx, ssoPerson("ann", "ann", "active")); err != nil {
			t.Fatal(err)
		}
		// What RevokeErasedSSOUser does, up to its commit.
		hold, err := a.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer hold.Rollback()
		if _, err := hold.ExecContext(ctx, `UPDATE users SET status = 'inactive', username = 'removed:' || id WHERE id = 'ann'`); err != nil {
			t.Fatal(err)
		}
		if _, err := hold.ExecContext(ctx, `DELETE FROM scheduling_inbox WHERE user_id = 'ann'`); err != nil {
			t.Fatal(err)
		}
		put := make(chan error, 1)
		go func() {
			put <- b.E2EE().PutSchedulingInbox(ctx, DefaultOrg, &SchedulingInboxItem{ID: "in", UserID: "ann", Method: "REPLY", UID: "u", MessageID: "m", Provenance: "mail",
				Skeleton: []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x\r\nMETHOD:REPLY\r\nBEGIN:VEVENT\r\nUID:u\r\nDTSTAMP:20261224T100000Z\r\nDTSTART:20261224T100000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")})
		}()
		waitForBlocked(t, a, hold, 1)
		if err := hold.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-put; !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		if got := values(t, a, `SELECT id FROM scheduling_inbox`); len(got) != 0 {
			t.Fatal(got)
		}
	})
}

// With another sign-in provider nobody signs in at the one before: what was kept of its people goes, also
// what was final. Any other setting keeps everything.
func TestAChangeOfTheProviderForgetsWhoWasRemovedThere(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx, users := t.Context(), s.Users()
		for _, issuer := range []string{"old", "new"} {
			if err := errors.Join(users.EndUnknownSubject(ctx, issuer, "off", "org-a", false, DirectoryOrder{Revision: 1}), users.EndUnknownSubject(ctx, issuer, "deleted", "org-a", true, DirectoryOrder{Revision: 1})); err != nil {
				t.Fatal(err)
			}
		}
		for _, tc := range []struct {
			settings map[string]string
			want     string
		}{{map[string]string{"signin_label": "x"}, "[new:deleted new:off old:deleted old:off]"}, {map[string]string{"signin_bound": "new"}, "[new:deleted new:off]"}} {
			if _, err := users.BindSignIn(ctx, System, SignInBinding{}, tc.settings); err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprint(values(t, s, `SELECT issuer || ':' || subject FROM sso_ended_subjects ORDER BY issuer, subject`)); got != tc.want {
				t.Errorf("%v: %s, want %s", tc.settings, got, tc.want)
			}
		}
	})
}

// The account of a deleted person whose data couldn't be deleted yet: neither SCIM nor an administrator
// gives it back, and SCIM's word that they are gone changes nothing of it.
func TestNobodyGivesADeletedPersonsAccountBack(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx, users := t.Context(), s.Users()
		scope := SCIMScope{Issuer: "iss", Providers: []string{"kysignon", "scim"}}
		for name, end := range map[string]func(string) error{
			"deleted": func(id string) error {
				return users.EndSSOUser(ctx, id, DirectoryOrder{Revision: 2, Signed: time.Now(), Deleted: true})
			},
			"erased": func(id string) error { return users.RevokeErasedSSOUser(ctx, id) },
		} {
			if err := errors.Join(users.CreateUser(ctx, ssoPerson(name, name, "active")), end(name)); err != nil {
				t.Fatal(err)
			}
			scim := func(status string) error {
				u := ssoPerson(name, name, status)
				u.Username, u.DisplayName, u.Email = name, "Back", "back@example.com"
				return users.UpdateSCIMUser(ctx, scope, u, "user", "inactive")
			}
			_, reattached := users.ReattachSSOUser(ctx, System, name, "another")
			for what, err := range map[string]error{"SCIM": scim("active"), "Enable": users.EnableKyIdentityUser(ctx, System, name, "iss"), "Reattach": reattached} {
				if !errors.Is(err, ErrSubjectEnded) {
					t.Errorf("%s, %s: %v", name, what, err)
				}
			}
			if err := scim("inactive"); err != nil {
				t.Errorf("%s, SCIM says so too: %v", name, err)
			}
			if u, err := users.GetUserByID(ctx, name); err != nil || u.Status != "inactive" || u.Username != "removed:"+name || u.DisplayName == "Back" || u.Email != "" || u.SSOIssuer != "iss" {
				t.Errorf("%s: %+v %v", name, u, err)
			}
			if err := users.DeleteSCIMUser(ctx, scope, name); err != nil {
				t.Errorf("%s, deleted by SCIM: %v", name, err)
			}
		}
	})
}
