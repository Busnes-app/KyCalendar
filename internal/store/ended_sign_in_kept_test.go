package store

import (
	"context"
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
		for _, name := range []string{"nothing", "disabled", "deleted", "removed", "org", "disabled before"} {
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

		for _, c := range []struct {
			days int
			want map[string]NativeSessionEnd
		}{
			{0, map[string]NativeSessionEnd{"nothing": NativeSessionExpired, "disabled": NativeAccountEnded, "deleted": NativeAccountEnded, "removed": NativeSignedOutByHand, "org": NativeEndUnknown, "disabled before": NativeAccountEnded}},
			{99, map[string]NativeSessionEnd{"disabled": NativeAccountEnded, "deleted": NativeAccountEnded, "removed": NativeSignedOutByHand, "org": NativeEndUnknown}},
			{102, map[string]NativeSessionEnd{"org": NativeEndUnknown}},
		} {
			must(s.sessions.cleanNativeSignin(ctx, now.Add(time.Duration(c.days)*day)))
			for _, name := range []string{"nothing", "disabled", "deleted", "removed", "org", "disabled before"} {
				if end, err := s.sessions.NativeSessionEnded(ctx, name, now); err != nil || end != c.want[name] {
					t.Errorf("%d days later, %s: %v %v, want %v", c.days, name, end, err, c.want[name])
				}
			}
		}
	})
}
