package store_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
)

func nativeFlow(state string, created time.Time) *store.NativeFlow {
	return &store.NativeFlow{StateHash: state, Nonce: "n", CodeChallenge: "c", KeyringPKHash: "k",
		CreatedAt: created, ExpiresAt: created.Add(store.NativeFlowTTL)}
}

// A flow is spent once and never after its expiry.
func TestNativeFlowSingleUse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t).Sessions()
	now := time.Now().UTC()
	if err := create(st, nativeFlow("s1", now), now); err != nil {
		t.Fatal(err)
	}
	if f, err := st.ConsumeNativeFlow(ctx, "s1", now); err != nil || f.Nonce != "n" || !f.CreatedAt.Equal(now.Truncate(time.Millisecond)) {
		t.Fatalf("consume: %+v %v", f, err)
	}
	if _, err := st.ConsumeNativeFlow(ctx, "s1", now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("consumed twice: %v", err)
	}
	if err := create(st, nativeFlow("s2", now), now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ConsumeNativeFlow(ctx, "s2", now.Add(store.NativeFlowTTL)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("consumed after expiry: %v", err)
	}
}

func create(st store.SessionStore, f *store.NativeFlow, now time.Time) error {
	_, err := st.CreateNativeFlow(context.Background(), f, now, nil, false)
	return err
}

// At the cell-wide cap only a flow the caller names (an over-represented prefix's, most crowded
// first) that is at least a minute old is evicted; any other flow, such as a sign-in waiting on
// MFA, stays. With nothing to evict, a caller within its fair share is admitted above the cap,
// up to twice it; anyone else is refused.
func TestNativeFlowCapAndEviction(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t).Sessions()
	defer store.SetMaxNativeFlowsForTest(3)()
	now := time.Now().UTC()
	old := now.Add(-5 * time.Minute)
	for _, state := range []string{"genuine", "flood-a", "flood-b"} {
		if err := create(st, nativeFlow(state, old), old); err != nil {
			t.Fatal(err)
		}
	}
	// A caller over its fair share naming nothing: refused, and nothing evicted.
	if _, err := st.CreateNativeFlow(ctx, nativeFlow("x1", now), now, nil, false); !errors.Is(err, store.ErrNativeFlowQuota) {
		t.Fatalf("an over-share caller was admitted at the cap: %v", err)
	}
	// Victims named in order: a missing one is skipped, the first existing old one goes.
	evicted, err := st.CreateNativeFlow(ctx, nativeFlow("x2", now), now, func() []string { return []string{"gone", "flood-b", "flood-a"} }, false)
	if err != nil || evicted != "flood-b" {
		t.Fatalf("evicted %q: %v", evicted, err)
	}
	// A named flow younger than a minute is not evicted.
	if _, err := st.CreateNativeFlow(ctx, nativeFlow("x3", now), now, func() []string { return []string{"x2"} }, false); !errors.Is(err, store.ErrNativeFlowQuota) {
		t.Fatalf("a fresh flow was evicted: %v", err)
	}
	// A caller within its fair share gets in above the cap, up to twice it.
	for i := range 3 {
		if _, err := st.CreateNativeFlow(ctx, nativeFlow(fmt.Sprintf("fair%d", i), now), now, nil, true); err != nil {
			t.Fatalf("fair caller %d: %v", i, err)
		}
	}
	if _, err := st.CreateNativeFlow(ctx, nativeFlow("fair3", now), now, nil, true); !errors.Is(err, store.ErrNativeFlowQuota) {
		t.Fatalf("admitted past twice the cap: %v", err)
	}
	for _, state := range []string{"genuine", "flood-a", "x2"} {
		if _, err := st.ConsumeNativeFlow(ctx, state, now); err != nil {
			t.Fatalf("%s was evicted: %v", state, err)
		}
	}
}

// Every delete of a native session leaves a tombstone, whatever the path: a sign-out, the
// account's sessions ending, or the account going. A session deleted while live reads as
// revoked; one past its deadline as expired. Browser sessions leave none.
func TestNativeSessionTombstones(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	full := newTestStore(t)
	st := full.Sessions()
	u := &store.User{ID: "usr_n", Username: "n", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "n", SSOIssuer: "idp"}
	seedUsers(t, full, u)
	now := time.Now().UTC()
	create := func(token string, native bool) {
		t.Helper()
		if err := st.CreateSession(ctx, &store.Session{TokenHash: token, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
			HardExpiresAt: now.Add(2 * time.Hour), Native: native}, u.Credentials()); err != nil {
			t.Fatal(err)
		}
	}
	end := func(token string, at time.Time) store.NativeSessionEnd {
		t.Helper()
		e, err := st.NativeSessionEnded(ctx, token, at)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	create("browser", false)
	create("signout", true)
	create("all-1", true)
	if err := st.DeleteSession(ctx, "browser"); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteSession(ctx, "signout"); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteUserSessions(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if end("browser", now) != store.NativeSessionUnknown {
		t.Fatal("a browser session left a tombstone")
	}
	for _, tok := range []string{"signout", "all-1"} {
		// A revoke stays a revoke, even once the session's old deadline has passed.
		if end(tok, now) != store.NativeSessionRevoked || end(tok, now.Add(3*time.Hour)) != store.NativeSessionRevoked {
			t.Fatalf("%s: not revoked", tok)
		}
	}
	if end("never", now) != store.NativeSessionUnknown {
		t.Fatal("an unknown token has a tombstone")
	}
	create("expires", true)
	if deleted, err := st.DeleteExpiredSession(ctx, "expires", now.Add(time.Hour)); err != nil || !deleted {
		t.Fatalf("expire: %v %v", deleted, err)
	}
	if end("expires", now.Add(time.Hour)) != store.NativeSessionExpired {
		t.Fatal("an expired session reads as revoked")
	}
	// The sweeper's expiry, too.
	if err := st.CreateSession(ctx, &store.Session{TokenHash: "swept", UserID: u.ID, CreatedAt: now.Add(-3 * time.Hour),
		ExpiresAt: now.Add(-time.Hour), HardExpiresAt: now.Add(-time.Minute), Native: true}, u.Credentials()); err != nil {
		t.Fatal(err)
	}
	if err := st.CleanExpiredSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if end("swept", now) != store.NativeSessionExpired {
		t.Fatal("a swept session reads as revoked")
	}
	// The account's state now decides first: only a disabled or removed one has ended.
	create("cascade", true)
	for _, c := range []struct {
		status string
		want   store.NativeSessionEnd
	}{{"inactive", store.NativeAccountEnded}, {store.AccountPaused, store.NativeSessionRevoked}, {"active", store.NativeSessionRevoked}} {
		u.Status = c.status
		if err := full.Users().UpdateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		if got := end("signout", now); got != c.want {
			t.Errorf("signed out, account %s: %v, want %v", c.status, got, c.want)
		}
	}
	if err := full.Users().DeleteUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := store.RowCountForTest(full, "native_session_tombstones", "user_id = 'usr_n'"); err != nil || n != 0 {
		t.Errorf("%d tombstones still name the deleted account (%v)", n, err)
	}
	for _, tok := range []string{"cascade", "signout", "swept"} {
		if got := end(tok, now); got != store.NativeAccountEnded {
			t.Errorf("%s after the account was deleted: %v", tok, got)
		}
	}
}

// A switch of the sign-in provider disables its accounts, and a restore brings back old account
// states. Neither says that a person's account ended, now or after a switch back; one disabled
// before the switch did end.
func TestASwitchOrARestoreNeverEndsAnAccount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	full := newTestStore(t)
	now := time.Now().UTC()
	people := map[string]*store.User{}
	for _, name := range []string{"working", "paused", "disabled"} {
		u := &store.User{ID: "usr_" + name, Username: name, Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: name, SSOIssuer: "kyidentity https://a.example"}
		seedUsers(t, full, u)
		people[name] = u
		for _, tok := range []string{name + "-old", name + "-live"} {
			if err := full.Sessions().CreateSession(ctx, &store.Session{TokenHash: tok, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(time.Hour), Native: true}, u.Credentials()); err != nil {
				t.Fatal(err)
			}
		}
		if err := full.Sessions().DeleteSession(ctx, name+"-old"); err != nil {
			t.Fatal(err)
		}
	}
	if err := full.Users().PauseSSOUser(ctx, people["paused"].ID, store.DirectoryOrder{Revision: 1}); err != nil {
		t.Fatal(err)
	}
	if err := full.Users().RevokeSSOUser(ctx, people["disabled"].ID, true); err != nil {
		t.Fatal(err)
	}
	want := func(when string, disabled store.NativeSessionEnd) {
		t.Helper()
		for name := range people {
			end := store.NativeSessionRevoked
			if name == "disabled" {
				end = disabled
			}
			for _, tok := range []string{name + "-old", name + "-live"} {
				if got, err := full.Sessions().NativeSessionEnded(ctx, tok, now); err != nil || got != end {
					t.Errorf("%s: %s: %v %v, want %v", when, tok, got, err, end)
				}
			}
		}
	}
	if n, err := full.Users().BindSignIn(ctx, store.System, store.SignInBinding{Disable: []string{"kysignon"}}, map[string]string{"signin_bound": "kyidentity https://b.example"}); err != nil || n != 2 {
		t.Fatalf("switch: %d %v", n, err)
	}
	want("switched", store.NativeAccountEnded)
	if _, err := full.Users().BindSignIn(ctx, store.System, store.SignInBinding{}, map[string]string{"signin_bound": "kyidentity https://a.example"}); err != nil {
		t.Fatal(err)
	}
	want("switched back", store.NativeAccountEnded)
	if err := full.ResetAfterRestore(ctx); err != nil {
		t.Fatal(err)
	}
	want("restored", store.NativeSessionRevoked)
}

// Concurrent starts at the cap never overfill it: admission is serialized across the cell.
func TestNativeFlowCapUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	full := newTestStore(t)
	st := full.Sessions()
	defer store.SetMaxNativeFlowsForTest(5)()
	now := time.Now().UTC()
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- create(st, nativeFlow(fmt.Sprintf("c%d", i), now), now)
		}()
	}
	wg.Wait()
	close(errs)
	admitted := 0
	for err := range errs {
		switch {
		case err == nil:
			admitted++
		case !errors.Is(err, store.ErrNativeFlowQuota):
			t.Fatalf("unexpected error: %v", err)
		}
	}
	live := 0
	for i := range 20 {
		if _, err := st.ConsumeNativeFlow(ctx, fmt.Sprintf("c%d", i), now); err == nil {
			live++
		}
	}
	if admitted != 5 || live != 5 {
		t.Fatalf("admitted %d, stored %d, cap 5", admitted, live)
	}
}

// Eviction candidates cost a scan of the replica's tracker, so they're asked for only at the cap.
func TestNativeFlowAsksForVictimsOnlyAtTheCap(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t).Sessions()
	defer store.SetMaxNativeFlowsForTest(2)()
	now := time.Now().UTC()
	asked := 0
	prefer := func() []string { asked++; return nil }
	for i := range 2 {
		if _, err := st.CreateNativeFlow(ctx, nativeFlow(fmt.Sprintf("u%d", i), now), now, prefer, true); err != nil {
			t.Fatal(err)
		}
	}
	if asked != 0 {
		t.Fatalf("asked for victims %d times below the cap", asked)
	}
	if _, err := st.CreateNativeFlow(ctx, nativeFlow("at-cap", now), now, prefer, true); err != nil || asked != 1 {
		t.Fatalf("at the cap: asked %d, %v", asked, err)
	}
}

// Only a native session binds to a device, and only once.
func TestBindNativeSessionDevice(t *testing.T) {
	ctx := context.Background()
	full := newTestStore(t)
	st := full.Sessions()
	u := &store.User{ID: "usr_b", Username: "b", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "b", SSOIssuer: "idp"}
	seedUsers(t, full, u)
	now := time.Now().UTC()
	for _, s := range []*store.Session{
		{TokenHash: "native", UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour), Native: true},
		{TokenHash: "browser", UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
	} {
		if err := st.CreateSession(ctx, s, u.Credentials()); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.BindNativeSessionDevice(ctx, "browser", "d1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a browser session was bound: %v", err)
	}
	if err := st.BindNativeSessionDevice(ctx, "native", ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bound to no device: %v", err)
	}
	if err := st.BindNativeSessionDevice(ctx, "native", "d1"); err != nil {
		t.Fatal(err)
	}
	if err := st.BindNativeSessionDevice(ctx, "native", "d2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a bound session was rebound: %v", err)
	}
	if s, err := st.GetSession(ctx, "native"); err != nil || s.DeviceID != "d1" {
		t.Fatalf("session: %+v %v", s, err)
	}
}
