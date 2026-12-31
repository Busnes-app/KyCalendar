package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// A logout finds a sign-in that ended long ago, and a later one finds it again: each keeps its tombstone for
// another NativeTombstoneTTL, and nobody else's.
func TestALogoutKeepsAnEndedSignInLonger(t *testing.T) {
	const day = 24 * time.Hour
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Now().UTC()
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		people := map[string]*User{}
		for _, name := range []string{"sid", "all", "other"} {
			people[name] = &User{ID: "usr_" + name, Username: name, Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: name, SSOIssuer: "idp"}
			must(s.Users().CreateUser(ctx, people[name]))
		}
		told := func(when, name string, want NativeSessionEnd) {
			t.Helper()
			if end, err := s.sessions.NativeSessionEnded(ctx, name, now); err != nil || end != want {
				t.Errorf("%s: %s: %v %v, want %v", when, name, end, err, want)
			}
		}
		logout := func(how LoginEnd) {
			t.Helper()
			must(s.sessions.EndSSOSession(ctx, "sid-sid", "", now.Add(time.Minute), how))
			must(s.sessions.EndSSOSubject(ctx, "idp", "all", "", now, now.Add(time.Minute), how))
		}
		for name, u := range people {
			hard := now.Add(-99 * day)
			must(s.sessions.CreateSession(ctx, &Session{TokenHash: name, UserID: u.ID, CreatedAt: hard.Add(-NativeSessionTTL), ExpiresAt: hard, HardExpiresAt: hard, Native: true, SSOSID: "sid-" + name}, u.Credentials()))
		}
		must(s.sessions.CleanExpiredSessions(ctx))
		logout(EndExpired)
		must(s.sessions.cleanNativeSignin(ctx, now.Add(97*day)))
		told("97 days after sign_in_again", "sid", NativeSessionExpired)
		told("97 days after sign_in_again", "all", NativeSessionExpired)
		told("97 days after another's", "other", NativeSessionUnknown)

		// So does one with a reason this version does not know, which changes nothing else.
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE native_session_tombstones SET hard_expires_at = ?`), now.Add(-97*day)); err != nil {
			t.Fatal(err)
		}
		logout(EndRevoked)
		must(s.sessions.cleanNativeSignin(ctx, now.Add(97*day)))
		told("97 days after an unknown reason", "sid", NativeSessionExpired)
		told("97 days after an unknown reason", "all", NativeSessionExpired)

		// As if those 97 days had passed: the end by hand comes now.
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE native_session_tombstones SET hard_expires_at = ?`), now.Add(-97*day)); err != nil {
			t.Fatal(err)
		}
		logout(EndByHand)
		must(s.sessions.cleanNativeSignin(ctx, now.Add(NativeTombstoneTTL-time.Hour)))
		told("nearly 100 days after the end by hand", "sid", NativeSignedOutByHand)
		told("nearly 100 days after the end by hand", "all", NativeSignedOutByHand)
		must(s.sessions.cleanNativeSignin(ctx, now.Add(NativeTombstoneTTL+time.Hour)))
		told("after 100 days", "sid", NativeSessionUnknown)
		told("after 100 days", "all", NativeSessionUnknown)

		// A sign-in that runs out later keeps its own time.
		live := people["sid"]
		must(s.sessions.CreateSession(ctx, &Session{TokenHash: "live", UserID: live.ID, CreatedAt: now, ExpiresAt: now.Add(day), HardExpiresAt: now.Add(NativeSessionTTL), Native: true, SSOSID: "sid-live"}, live.Credentials()))
		must(s.sessions.EndSSOSession(ctx, "sid-live", "", now.Add(time.Minute), EndByHand))
		must(s.sessions.cleanNativeSignin(ctx, now.Add(NativeSessionTTL+NativeTombstoneTTL-time.Hour)))
		told("a live one ended by hand", "live", NativeSignedOutByHand)

		// One that ran out long ago and that no clean-up has reached yet starts its 100 days again as well.
		gone := now.Add(-99 * day)
		for name, u := range map[string]*User{"unswept sid": live, "unswept all": people["other"]} {
			must(s.sessions.CreateSession(ctx, &Session{TokenHash: name, UserID: u.ID, CreatedAt: gone.Add(-day), ExpiresAt: gone, HardExpiresAt: gone, Native: true, SSOSID: name}, u.Credentials()))
		}
		must(s.sessions.EndSSOSession(ctx, "unswept sid", "", now.Add(time.Minute), EndExpired))
		must(s.sessions.EndSSOSubject(ctx, "idp", "other", "", now, now.Add(time.Minute), EndExpired))
		must(s.sessions.CleanExpiredSessions(ctx))
		must(s.sessions.cleanNativeSignin(ctx, now.Add(97*day)))
		told("97 days after sign_in_again", "unswept sid", NativeSessionExpired)
		told("97 days after sign_in_again", "unswept all", NativeSessionExpired)
	})
}

// The clean-up commits as it goes: what stops it leaves the work before that done, and the next day goes on
// from there. A phone's sign-in is told as expired in whichever batch it went.
func TestTheCleanUpWorksInBatches(t *testing.T) {
	defer func(n int) { cleanUpBatch = n }(cleanUpBatch)
	cleanUpBatch = 2
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Now().UTC()
		u := &User{ID: "usr_u", Username: "u", Role: "user", Status: "active"}
		if err := s.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		signIn := func(token string, ends time.Time) {
			t.Helper()
			if err := s.sessions.CreateSession(ctx, &Session{TokenHash: token, UserID: u.ID, CreatedAt: ends.Add(-time.Hour), ExpiresAt: ends, HardExpiresAt: ends, Native: true}, u.Credentials()); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 5 {
			signIn(fmt.Sprint("old ", i), now.Add(time.Duration(i-10)*time.Minute))
		}
		signIn("live", now.Add(time.Hour))
		// The newest of the five can't go.
		if _, err := s.db.ExecContext(ctx, `CREATE TABLE holds (token TEXT REFERENCES sessions(token_hash))`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO holds VALUES ('old 4')`); err != nil {
			t.Fatal(err)
		}
		count := func(when, table, where string, want int) {
			t.Helper()
			if n, err := RowCountForTest(s, table, where); err != nil || n != want {
				t.Errorf("%s: %d rows of %s where %s (%v), want %d", when, n, table, where, err, want)
			}
		}
		if err := s.sessions.CleanExpiredSessions(ctx); err == nil {
			t.Fatal("control: the last batch went through")
		}
		count("stopped", "sessions", "token_hash LIKE 'old %'", 1)
		if _, err := s.db.ExecContext(ctx, `DROP TABLE holds`); err != nil {
			t.Fatal(err)
		}
		if err := s.sessions.CleanExpiredSessions(ctx); err != nil {
			t.Fatal(err)
		}
		count("the next day", "sessions", "token_hash LIKE 'old %'", 0)
		count("the next day", "sessions", "token_hash = 'live'", 1)
		count("the next day", "native_session_tombstones", "NOT revoked", 5)
		if err := s.sessions.cleanNativeSignin(ctx, now.Add(NativeTombstoneTTL)); err != nil {
			t.Fatal(err)
		}
		count("100 days later", "native_session_tombstones", "1 = 1", 0)
	})
}

// A sign-in that a request is renewing while the clean-up runs stays, and the clean-up doesn't wait for it.
func TestTheCleanUpLeavesARenewedSignIn(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		if s.driver != "postgres" {
			t.Skip("SQLite has one connection")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		now := time.Now().UTC()
		u := &User{ID: "usr_u", Username: "u", Role: "user", Status: "active"}
		if err := s.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		for token, hard := range map[string]time.Time{"renewed": now.Add(time.Hour), "over": now.Add(-time.Second)} {
			if err := s.sessions.CreateSession(ctx, &Session{TokenHash: token, UserID: u.ID, CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(-time.Second), HardExpiresAt: hard}, u.Credentials()); err != nil {
				t.Fatal(err)
			}
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET expires_at = $1 WHERE token_hash = 'renewed'`, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := s.sessions.CleanExpiredSessions(ctx); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(values(t, s, `SELECT token_hash FROM sessions`)); got != "[renewed]" {
			t.Errorf("left: %s, want the renewed one", got)
		}
	})
}

// What somebody did about an account or a phone long after its sign-in had run out is told for
// NativeTombstoneTTL from then on, and a deleted organisation's phones wait for its purge.
func TestTheCleanUpKeepsWhatAPhoneHasYetToHear(t *testing.T) {
	const day = 24 * time.Hour
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Now().UTC()
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		exec := func(q string, args ...any) {
			t.Helper()
			_, err := s.db.ExecContext(ctx, s.rebind(q), args...)
			must(err)
		}
		for _, name := range []string{"nothing", "disabled", "deleted", "removed", "org", "org purging", "disabled before"} {
			u := &User{ID: "usr_" + name, Username: name, Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: name, SSOIssuer: "idp"}
			must(s.Users().CreateUser(ctx, u))
			hard := now.Add(-99 * day)
			must(s.sessions.CreateSession(ctx, &Session{TokenHash: name, UserID: u.ID, CreatedAt: hard.Add(-NativeSessionTTL), ExpiresAt: hard, HardExpiresAt: hard, Native: true, SSOSID: "sid-" + name}, u.Credentials()))
			must(s.sessions.BindNativeSessionDevice(ctx, name, "dev-"+name))
		}
		must(s.sessions.CleanExpiredSessions(ctx))
		must(s.Users().RevokeSSOUser(ctx, "usr_disabled", true))
		must(s.Users().DeleteUser(ctx, "usr_deleted"))
		must(s.e2ee.MarkDeviceRevoked(ctx, DefaultOrg, "usr_removed", "dev-removed"))
		must(s.Users().RevokeSSOUser(ctx, "usr_disabled before", true))
		exec(`UPDATE users SET updated_at = ? WHERE id = 'usr_disabled before'`, now.Add(-98*day))
		exec(`INSERT INTO orgs (id, status, erase_phones) VALUES ('org-gone', 'deleted', ?)`, erasePhonesOncePurging)
		exec(`UPDATE native_session_tombstones SET org_id = 'org-gone' WHERE token_hash = 'org'`)
		exec(`INSERT INTO orgs (id, status, erase_phones) VALUES ('org-going', 'deleted', ?)`, erasePhonesNow)
		exec(`UPDATE native_session_tombstones SET org_id = 'org-going' WHERE token_hash = 'org purging'`)

		for _, c := range []struct {
			days int
			want map[string]NativeSessionEnd
		}{
			{0, map[string]NativeSessionEnd{"nothing": NativeSessionExpired, "disabled": NativeAccountEnded, "deleted": NativeAccountEnded, "removed": NativeSignedOutByHand, "org": NativeEndUnknown, "org purging": NativeAccountEnded, "disabled before": NativeAccountEnded}},
			{99, map[string]NativeSessionEnd{"disabled": NativeAccountEnded, "deleted": NativeAccountEnded, "removed": NativeSignedOutByHand, "org": NativeEndUnknown, "org purging": NativeAccountEnded}},
			{102, map[string]NativeSessionEnd{"org": NativeEndUnknown, "org purging": NativeAccountEnded}},
		} {
			must(s.sessions.cleanNativeSignin(ctx, now.Add(time.Duration(c.days)*day)))
			for _, name := range []string{"nothing", "disabled", "deleted", "removed", "org", "org purging", "disabled before"} {
				if end, err := s.sessions.NativeSessionEnded(ctx, name, now); err != nil || end != c.want[name] {
					t.Errorf("%d days later, %s: %v %v, want %v", c.days, name, end, err, c.want[name])
				}
			}
		}
	})
}
