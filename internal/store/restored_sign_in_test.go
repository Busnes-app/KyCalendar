package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// restoredWorld is one person of an organisation with sign-ins by the login they belong to.
type restoredWorld struct {
	*SQLStore
	t   *testing.T
	u   *User
	now time.Time
}

func newRestoredWorld(t *testing.T, s *SQLStore) *restoredWorld {
	w := &restoredWorld{SQLStore: s, t: t, now: time.Now().UTC()}
	w.must(s.ApplyOrgs(t.Context(), "org-staff", []MirroredOrg{{ID: "org-a", Status: "active", Revision: 1, Enabled: true, Quotas: `{}`}}, 1))
	w.u = w.person("ann")
	return w
}

func (w *restoredWorld) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *restoredWorld) person(name string) *User {
	w.t.Helper()
	u := &User{ID: "usr_" + name, Username: name, Role: "user", Status: "active", OrgID: "org-a", SSOProvider: "kyidentity", SSOIssuer: "idp", SSOSubject: name}
	w.must(w.Users().CreateUser(w.t.Context(), u))
	return u
}

// signIn makes the session "<sid>" of the login sid, an hour old, with change applied. It stands for one made
// before every logout so far, so their fences don't count.
func (w *restoredWorld) signIn(sid string, change ...func(*Session)) {
	w.t.Helper()
	sess := &Session{TokenHash: sid, UserID: w.u.ID, SSOSID: sid, CreatedAt: w.now.Add(-time.Hour), ExpiresAt: w.now.Add(7 * time.Hour), HardExpiresAt: w.now.Add(23 * time.Hour)}
	for _, c := range change {
		c(sess)
	}
	for _, fences := range []string{"sso_logouts", "sso_subject_logouts"} {
		if _, err := w.db.ExecContext(w.t.Context(), "DELETE FROM "+fences); err != nil {
			w.t.Fatal(err)
		}
	}
	w.must(w.sessions.CreateSession(w.t.Context(), sess, w.u.Credentials()))
}

func (w *restoredWorld) endLogin(sid string, how LoginEnd) error {
	return w.sessions.EndSSOSession(context.Background(), sid, "org-a", w.now.Add(time.Hour), how)
}

func (w *restoredWorld) endPerson(subject string, how LoginEnd) error {
	return w.sessions.EndSSOSubject(context.Background(), "idp", subject, "org-a", w.now, w.now.Add(time.Hour), how)
}

func (w *restoredWorld) restored(when, token string, want bool) {
	w.t.Helper()
	if got, err := w.sessions.SignInRestored(w.t.Context(), token, w.now); err != nil || got != want {
		w.t.Errorf("%s: %q restored: %v %v, want %v", when, token, got, err, want)
	}
}

// gone fails unless no session is stored under token.
func (w *restoredWorld) gone(when, token string) {
	w.t.Helper()
	if _, _, _, err := w.GetSessionWithUser(w.t.Context(), token); !errors.Is(err, ErrNotFound) {
		w.t.Errorf("%s: %q: %v, want none", when, token, err)
	}
}

// Only the end of a login by a restore leaves a note, for a web sign-in of that login within its last deadline. Asking, a second
// such logout and the clean-up leave the note until the session's own last deadline.
func TestARestoredLoginLeavesItsNote(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		w := newRestoredWorld(t, s)
		for _, by := range []string{"login", "person"} {
			end := func(sid string, how LoginEnd) error {
				if by == "person" {
					return w.endPerson("ann", how)
				}
				return w.endLogin(sid, how)
			}
			// The restore comes last: any other end of all the person's logins takes the note away.
			for _, how := range []LoginEnd{EndRevoked, EndExpired, EndByHand, EndRestored} {
				sid := by + string(rune('0'+how))
				w.signIn(sid)
				w.restored("live", sid, false)
				w.must(end(sid, how))
				w.restored("by "+by, sid, how == EndRestored)
			}
		}
		kept := "person" + string(rune('0'+EndRestored))
		w.gone("asked", kept)
		w.must(w.sessions.CleanExpiredSessions(t.Context()))
		w.must(w.endPerson("ann", EndRestored))
		w.restored("asked, swept and told again", kept, true)
		for at, want := range map[time.Duration]bool{23*time.Hour - time.Second: true, 23 * time.Hour: false} {
			if got, err := w.sessions.SignInRestored(t.Context(), kept, w.now.Add(at)); err != nil || got != want {
				t.Errorf("%s later: %v %v, want %v", at, got, err, want)
			}
		}

		w.signIn("phone", func(s *Session) { s.Native = true })
		w.signIn("export", func(s *Session) { s.ExportOnly = true })
		w.signIn("idle", func(s *Session) { s.ExpiresAt = w.now.Add(-time.Minute) })
		w.signIn("over", func(s *Session) { s.ExpiresAt = w.now.Add(-time.Minute); s.HardExpiresAt = s.ExpiresAt })
		w.signIn("later", func(s *Session) { s.CreatedAt = w.now.Add(time.Minute) })
		w.must(w.endPerson("ann", EndRestored))
		for _, token := range []string{"phone", "export", "over", "later"} {
			w.restored("no web sign-in of that login that could go on", token, false)
		}
		w.restored("only idle", "idle", true)
		w.signIn("ended before")
		w.must(w.endLogin("ended before", EndExpired))
		w.must(w.endLogin("ended before", EndRestored))
		w.restored("ended for another reason before", "ended before", false)

		if _, err := s.db.ExecContext(t.Context(), s.rebind(`UPDATE restored_sign_ins SET expires_at = ? WHERE token_hash = ?`), w.now.Add(-time.Second), kept); err != nil {
			t.Fatal(err)
		}
		w.signIn("still")
		w.must(w.endLogin("still", EndRestored))
		w.must(w.sessions.CleanExpiredSessions(t.Context()))
		if n, err := RowCountForTest(s, "restored_sign_ins", "token_hash = '"+kept+"'"); err != nil || n != 0 {
			t.Errorf("%d notes past their time (%v)", n, err)
		}
		w.restored("not due yet", "still", true)
	})
}

// Whatever else ends the login, the account or the organisation takes the note away, however long after, also
// when the session itself is gone already. What ends another login, or no ordinary one, leaves it.
func TestAStricterEndTakesTheNoteAway(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		w := newRestoredWorld(t, s)
		ctx := t.Context()
		n := 0
		for name, c := range map[string]struct {
			end  func(sid string) error
			keep bool
		}{
			"the login revoked":        {end: func(sid string) error { return w.endLogin(sid, EndRevoked) }},
			"the login expired":        {end: func(sid string) error { return w.endLogin(sid, EndExpired) }},
			"the login ended by hand":  {end: func(sid string) error { return w.endLogin(sid, EndByHand) }},
			"every login revoked":      {end: func(string) error { return w.endPerson("ann", EndRevoked) }},
			"every login expired":      {end: func(string) error { return w.endPerson("ann", EndExpired) }},
			"every login by hand":      {end: func(string) error { return w.endPerson("ann", EndByHand) }},
			"signed out":               {end: func(sid string) error { return s.sessions.DeleteSession(ctx, "another", sid) }},
			"signed out everywhere":    {end: func(string) error { return s.sessions.DeleteUserSessions(ctx, w.u.ID) }},
			"a changed role":           {end: func(string) error { return s.Users().RevokeSSOUser(ctx, w.u.ID, false) }},
			"a restore of this server": {end: func(string) error { return s.ResetAfterRestore(ctx) }},
			"another login by hand":    {end: func(string) error { return w.endLogin("another", EndByHand) }, keep: true},
			"another person by hand":   {end: func(string) error { return w.endPerson("bob", EndByHand) }, keep: true},
			"the login's exports": {end: func(sid string) error {
				return s.sessions.EndExportSignIns(ctx, sid, "", "", time.Time{}, w.now.Add(time.Hour))
			}, keep: true},
			"the person's exports": {end: func(string) error {
				return s.sessions.EndExportSignIns(ctx, "", "idp", "ann", w.now, w.now.Add(time.Hour))
			}, keep: true},
		} {
			for _, swept := range []bool{false, true} {
				n++
				sid := "sid-" + string(rune('A'+n))
				w.signIn(sid)
				w.must(w.endLogin(sid, EndRestored))
				if swept {
					w.must(s.sessions.CleanExpiredSessions(ctx))
				}
				w.restored(name+", before", sid, true)
				w.must(c.end(sid))
				w.restored(name, sid, c.keep)
				w.must(w.endLogin(sid, EndRestored))
				w.restored(name+", and told of the restore again", sid, c.keep)
			}
		}

		for _, status := range []string{AccountPaused, "inactive"} {
			w.signIn("sid-" + status)
			w.must(w.endLogin("sid-"+status, EndRestored))
			if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE users SET status = ? WHERE id = ?`), status, w.u.ID); err != nil {
				t.Fatal(err)
			}
			w.restored("the account is "+status, "sid-"+status, status == AccountPaused)
			if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE users SET status = 'active' WHERE id = ?`), w.u.ID); err != nil {
				t.Fatal(err)
			}
		}

		ann := w.u
		w.u = w.person("cat")
		w.signIn("cat")
		w.must(w.endLogin("cat", EndRestored))
		w.must(s.Users().DeleteUser(ctx, w.u.ID))
		w.restored("the account erased", "cat", false)
		w.u = ann

		w.signIn("org")
		w.must(w.endLogin("org", EndRestored))
		w.must(s.ApplyOrgs(ctx, "org-staff", []MirroredOrg{{ID: "org-a", Status: "suspended", Revision: 2, Enabled: true, Quotas: `{}`}}, 2))
		w.must(s.ApplyOrgs(ctx, "org-staff", []MirroredOrg{{ID: "org-a", Status: "active", Revision: 3, Enabled: true, Quotas: `{}`}}, 3))
		w.restored("the organisation suspended and back", "org", true)
		for _, status := range []string{"deleted", "active"} {
			if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE orgs SET status = ? WHERE id = 'org-a'`), status); err != nil {
				t.Fatal(err)
			}
			w.restored("a note left while the organisation is "+status, "org", status == "active")
		}
		w.must(s.ApplyOrgs(ctx, "org-staff", []MirroredOrg{{ID: "org-a", Status: "deleted", Revision: 4, Quotas: `{}`}}, 4))
		if n, err := RowCountForTest(s, "restored_sign_ins", "token_hash = 'org'"); err != nil || n != 0 {
			t.Errorf("the organisation deleted: %d notes (%v)", n, err)
		}
		w.restored("the organisation deleted", "org", false)
	})
}

// A stricter end beside the restore's logout wins whichever comes first: both wait here for the session.
func TestAStricterEndBesideARestoreWins(t *testing.T) {
	onPostgres(t)
	eachDialectPair(t, func(t *testing.T, a, b *SQLStore) {
		if a.driver != "postgres" {
			t.Skip("SQLite has one writer")
		}
		w := newRestoredWorld(t, a)
		for name, stricter := range map[string]func(sid string) error{
			"access revoked": func(sid string) error {
				return b.sessions.EndSSOSession(context.Background(), sid, "org-a", w.now.Add(time.Hour), EndByHand)
			},
			"sign in again": func(sid string) error {
				return b.sessions.EndSSOSession(context.Background(), sid, "org-a", w.now.Add(time.Hour), EndExpired)
			},
			"signed out":     func(sid string) error { return b.sessions.DeleteSession(context.Background(), sid) },
			"a changed role": func(string) error { return b.Users().RevokeSSOUser(context.Background(), w.u.ID, false) },
		} {
			for _, restoreFirst := range []bool{false, true} {
				sid := name + map[bool]string{false: ", then restored", true: ", after restored"}[restoreFirst]
				w.signIn(sid)
				hold, err := a.beginTx(t.Context())
				w.must(err)
				if _, err := hold.ExecContext(t.Context(), `SELECT 1 FROM sessions WHERE token_hash = $1 FOR UPDATE`, sid); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 2)
				ends := []func(){func() { done <- stricter(sid) }, func() { done <- w.endLogin(sid, EndRestored) }}
				if restoreFirst {
					ends[0], ends[1] = ends[1], ends[0]
				}
				for i, end := range ends {
					go end()
					waitForBlocked(t, a, hold, i+1)
				}
				w.must(hold.Commit())
				w.must(errors.Join(<-done, <-done))
				w.restored("side by side", sid, false)
			}
		}
	})
}

// idleSignIn is signIn for a browser that nobody has used for longer than a session may be idle: made ago,
// used last then, with eight hours of idling and a day in all.
func (w *restoredWorld) idleSignIn(sid string, ago time.Duration, change ...func(*Session)) {
	w.t.Helper()
	w.signIn(sid, append([]func(*Session){func(s *Session) {
		s.CreatedAt = w.now.Add(-ago)
		s.ExpiresAt, s.HardExpiresAt = s.CreatedAt.Add(8*time.Hour), s.CreatedAt.Add(24*time.Hour)
	}}, change...)...)
}

// rows fails unless n sessions are stored under token.
func (w *restoredWorld) rows(when, token string, n int) {
	w.t.Helper()
	if got, err := RowCountForTest(w.SQLStore, "sessions", "token_hash = '"+token+"'"); err != nil || got != n {
		w.t.Errorf("%s: %d sessions %q (%v), want %d", when, got, token, err, n)
	}
}

// This server was stopped for longer than a session may be idle, and its clean-up comes before the logout, or
// another server's does. The browser keeps its key, until the day after its sign-in and no longer.
func TestAnIdleSignInWaitsForTheRestoresLogout(t *testing.T) {
	eachDialectPair(t, func(t *testing.T, a, b *SQLStore) {
		ctx := t.Context()
		w := newRestoredWorld(t, a)
		native, export := func(s *Session) { s.Native = true }, func(s *Session) { s.ExportOnly = true }
		for _, swept := range []bool{false, true} {
			for _, by := range []string{"login", "person"} {
				name := func(s string) string { return map[bool]string{false: "", true: "swept "}[swept] + by + " " + s }
				w.idleSignIn(name("9 hours"), 9*time.Hour)
				w.idleSignIn(name("25 hours"), 25*time.Hour)
				w.idleSignIn(name("no last deadline"), 9*time.Hour)
				if _, err := a.db.ExecContext(ctx, a.rebind(`UPDATE sessions SET hard_expires_at = NULL WHERE token_hash = ?`), name("no last deadline")); err != nil {
					t.Fatal(err)
				}
				w.idleSignIn(name("phone"), 9*time.Hour, native)
				w.idleSignIn(name("export"), 9*time.Hour, export)
				tokens := []string{"9 hours", "25 hours", "no last deadline", "phone", "export"}
				if swept {
					for range 2 { // the next day's changes nothing
						w.must(a.sessions.CleanExpiredSessions(ctx))
						for _, token := range tokens {
							w.rows("swept", name(token), map[bool]int{true: 1}[token == "9 hours"])
						}
					}
				}
				for _, token := range tokens {
					w.restored("before the logout", name(token), false)
				}
				if by == "person" {
					w.must(b.sessions.EndSSOSubject(ctx, "idp", "ann", "org-a", w.now, w.now.Add(time.Hour), EndRestored))
				} else {
					for _, token := range tokens {
						w.must(b.sessions.EndSSOSession(ctx, name(token), "org-a", w.now.Add(time.Hour), EndRestored))
					}
				}
				for _, token := range tokens {
					w.restored("after the logout", name(token), token == "9 hours")
				}
				w.gone("after the logout", name("9 hours"))
				for at, want := range map[time.Duration]bool{15*time.Hour - time.Second: true, 15 * time.Hour: false} {
					if got, err := b.sessions.SignInRestored(ctx, name("9 hours"), w.now.Add(at)); err != nil || got != want {
						t.Errorf("%s: %s later: %v %v, want %v", name("9 hours"), at, got, err, want)
					}
				}
			}
		}
		// Without a last deadline the idle one is the last: a live one is noted until then.
		w.signIn("no last deadline")
		if _, err := a.db.ExecContext(ctx, `UPDATE sessions SET hard_expires_at = NULL WHERE token_hash = 'no last deadline'`); err != nil {
			t.Fatal(err)
		}
		w.must(b.sessions.EndSSOSession(ctx, "no last deadline", "org-a", w.now.Add(time.Hour), EndRestored))
		for at, want := range map[time.Duration]bool{7*time.Hour - time.Second: true, 7 * time.Hour: false} {
			if got, err := a.sessions.SignInRestored(ctx, "no last deadline", w.now.Add(at)); err != nil || got != want {
				t.Errorf("no last deadline: %s later: %v %v, want %v", at, got, err, want)
			}
		}
	})
}

// A session that the clean-up keeps is over for good: no request renews it, also not on a clock that was put
// back to before its idle deadline, and it goes when its last deadline has passed.
func TestAKeptIdleSignInNeverComesBack(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		w := newRestoredWorld(t, s)
		ctx := t.Context()
		for _, token := range []string{"kept", "asked", "one", "two"} {
			w.idleSignIn(token, 9*time.Hour)
		}
		w.must(s.sessions.CleanExpiredSessions(ctx))
		back := w.now.Add(-8 * time.Hour) // an hour after the sign-in
		w.must(s.sessions.TouchSession(ctx, "kept", back, back.Add(8*time.Hour)))
		var until time.Time
		w.must(s.db.QueryRowContext(ctx, `SELECT expires_at FROM sessions WHERE token_hash = 'kept'`).Scan(&until))
		if !until.Before(w.now.AddDate(-10, 0, 0)) {
			t.Errorf("a clock put back finds it usable until %s", until)
		}
		if _, err := s.sessions.GetSession(ctx, "one"); !errors.Is(err, ErrSessionExpired) {
			t.Errorf("GetSession: %v", err)
		}
		if _, _, _, err := s.GetSessionWithUser(ctx, "two"); !errors.Is(err, ErrSessionExpired) {
			t.Errorf("GetSessionWithUser: %v", err)
		}
		if deleted, err := s.sessions.DeleteExpiredSession(ctx, "asked", back); err != nil || !deleted {
			t.Errorf("its browser asks: deleted %v (%v)", deleted, err)
		}
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE sessions SET hard_expires_at = ? WHERE token_hash = 'kept'`), w.now.Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		w.must(s.sessions.CleanExpiredSessions(ctx))
		w.rows("past its last deadline", "kept", 0)
	})
}

// Whatever ends a live sign-in ends one that the clean-up keeps, so the restore's logout after it notes nothing.
func TestEveryEndReachesAKeptIdleSignIn(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		w := newRestoredWorld(t, s)
		ctx := t.Context()
		ends := map[string]func(sid string) error{
			"signed out":               func(sid string) error { return s.sessions.DeleteSession(ctx, sid) },
			"signed out everywhere":    func(string) error { return s.sessions.DeleteUserSessions(ctx, w.u.ID) },
			"a changed role":           func(string) error { return s.Users().RevokeSSOUser(ctx, w.u.ID, false) },
			"access removed":           func(string) error { return s.Users().RevokeSSOUser(ctx, w.u.ID, true) },
			"a restore of this server": func(string) error { return s.ResetAfterRestore(ctx) },
			"erased":                   func(string) error { return s.Users().DeleteUser(ctx, w.u.ID) },
			"the organisation deleted": func(string) error {
				return s.ApplyOrgs(ctx, "org-staff", []MirroredOrg{{ID: "org-a", Status: "deleted", Revision: 9, Quotas: `{}`}}, 9)
			},
		}
		for how, name := range map[LoginEnd]string{EndRevoked: "revoked", EndExpired: "expired", EndByHand: "ended by hand"} {
			ends["the login "+name] = func(sid string) error { return w.endLogin(sid, how) }
			ends["every login "+name] = func(string) error { return w.endPerson(w.u.SSOSubject, how) }
		}
		last := "the organisation deleted" // for good, so after the others
		names := make([]string, 0, len(ends))
		for name := range ends {
			if name != last {
				names = append(names, name)
			}
		}
		for i, name := range append(names, last) {
			w.u = w.person("p" + string(rune('A'+i)))
			w.idleSignIn(name, 9*time.Hour)
			w.must(s.sessions.CleanExpiredSessions(ctx))
			w.rows(name+", before", name, 1)
			if err := ends[name](name); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			w.rows(name, name, 0)
			w.must(w.endLogin(name, EndRestored))
			w.must(w.endPerson(w.u.SSOSubject, EndRestored))
			if n, err := RowCountForTest(s, "restored_sign_ins", "token_hash = '"+name+"'"); err != nil || n != 0 {
				t.Errorf("%s, then the restore's logout: %d notes (%v)", name, n, err)
			}
		}
	})
}
