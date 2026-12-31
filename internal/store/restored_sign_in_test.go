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

// ended fails unless the session answers as an expired one.
func (w *restoredWorld) ended(when, token string) {
	w.t.Helper()
	if _, _, _, err := w.GetSessionWithUser(w.t.Context(), token); !errors.Is(err, ErrSessionExpired) {
		w.t.Errorf("%s: %q: %v, want expired", when, token, err)
	}
}

// Only the end of a login by a restore leaves a note, for a live web sign-in of that login. Asking, a second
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
		w.ended("asked", kept)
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
		for _, token := range []string{"phone", "export", "idle", "over", "later"} {
			w.restored("no live web sign-in of that login", token, false)
		}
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
