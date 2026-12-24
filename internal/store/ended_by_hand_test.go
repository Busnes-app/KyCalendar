package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
)

// A sign-in ended by hand, or whose phone was removed, is told so however its session ended before. No other
// end is, and an end by hand reaches no sign-in whose credentials were checked after it: the provider's time of
// that counts, not when the sign-in reached this server.
func TestOnlyASignInEndedByHandIsToldSo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	u := &store.User{ID: "usr_h", Username: "h", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "h", SSOIssuer: "idp"}
	other := &store.User{ID: "usr_o", Username: "o", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "o", SSOIssuer: "idp"}
	seedUsers(t, st, u, other)
	now := time.Now().UTC()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	signInVerified := func(u *store.User, token string, verified, at time.Time) {
		t.Helper()
		must(st.Sessions().CreateSession(ctx, &store.Session{TokenHash: token, UserID: u.ID, CreatedAt: verified, ExpiresAt: at.Add(store.NativeSessionIdleTTL),
			HardExpiresAt: at.Add(store.NativeSessionTTL), Native: true, SSOSID: "sid-" + token}, u.Credentials()))
		must(st.Sessions().BindNativeSessionDevice(ctx, token, "dev-"+token))
	}
	signIn := func(u *store.User, token string, at time.Time) { t.Helper(); signInVerified(u, token, at, at) }
	told := func(when, token string, want store.NativeSessionEnd) {
		t.Helper()
		if end, err := st.Sessions().NativeSessionEnded(ctx, token, now); err != nil || end != want {
			t.Errorf("%s: %s: %v %v, want %v", when, token, end, err, want)
		}
	}
	day := 24 * time.Hour
	signIn(u, "old", now.Add(-20*day))                                         // idle for too long
	signInVerified(u, "older", now.Add(-22*day-time.Second), now.Add(-21*day)) // signed in here without a new check
	signInVerified(u, "slower clock", now.Add(-22*day), now.Add(-23*day))
	signIn(u, "removed", now.Add(-15*day))
	signIn(u, "new", now)
	signIn(other, "others", now.Add(-20*day))
	must(st.Sessions().CleanExpiredSessions(ctx))
	for _, tok := range []string{"old", "older", "slower clock", "removed", "others"} {
		told("expired", tok, store.NativeSessionExpired)
	}
	must(st.E2EE().MarkDeviceRevoked(ctx, store.OrgOf(u), u.ID, "dev-removed"))
	told("the phone removed", "removed", store.NativeSignedOutByHand)
	told("another phone removed", "old", store.NativeSessionExpired)

	must(st.Sessions().DeleteSession(ctx, "new"))
	must(st.Sessions().EndSSOSubject(ctx, "idp", "h", "", now.Add(-22*day), now.Add(time.Minute), store.EndByHand))
	told("every login up to then", "older", store.NativeSignedOutByHand)
	told("every login up to then", "slower clock", store.NativeSessionExpired)
	told("every login up to then", "old", store.NativeSessionExpired)
	must(st.Sessions().EndSSOSubject(ctx, "idp", "h", "another-org", now, now.Add(time.Minute), store.EndByHand))
	must(st.Sessions().EndSSOSession(ctx, "sid-old", "another-org", now.Add(time.Minute), store.EndByHand))
	told("a logout for another organisation", "old", store.NativeSessionExpired)
	must(st.Sessions().EndSSOSession(ctx, "sid-old", store.OrgOf(u), now.Add(time.Minute), store.EndByHand))
	told("this login", "old", store.NativeSignedOutByHand)
	told("another login", "new", store.NativeSessionRevoked)
	told("another account", "others", store.NativeSessionExpired)
	must(st.Sessions().EndSSOSession(ctx, "sid-old", "", now.Add(time.Minute), store.EndRevoked))
	told("a later end for a reason", "old", store.NativeSignedOutByHand)

	// Signed in at the provider before the logout, but here only after it was sent.
	must(st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "between", UserID: other.ID, CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		HardExpiresAt: now.Add(store.NativeSessionTTL), Native: true}, other.Credentials()))
	must(st.Sessions().EndSSOSubject(ctx, "idp", "o", "", now.Add(-30*time.Second), now.Add(time.Minute), store.EndByHand))
	told("ended by this logout", "between", store.NativeSignedOutByHand)
	told("ended by this logout", "others", store.NativeSignedOutByHand)

	signIn(u, "role", now)
	must(st.Users().RevokeSSOUser(ctx, u.ID, false))
	told("a changed role", "role", store.NativeSessionRevoked)
	signIn(u, "backup", now)
	must(st.ResetAfterRestore(ctx))
	told("a restore", "backup", store.NativeSessionRevoked)
	told("ended by hand before the backup", "old", store.NativeSignedOutByHand)
	told("removed before the backup", "removed", store.NativeSignedOutByHand)
	must(st.Sessions().EndSSOSession(ctx, "sid-backup", "", now.Add(time.Minute), store.EndByHand))
	told("ended by hand after the restore", "backup", store.NativeSignedOutByHand)
}
