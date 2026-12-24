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
