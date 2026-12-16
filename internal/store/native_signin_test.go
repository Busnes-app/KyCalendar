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
	if err := st.CreateNativeFlow(ctx, nativeFlow("s1", now), now); err != nil {
		t.Fatal(err)
	}
	if f, err := st.ConsumeNativeFlow(ctx, "s1", now); err != nil || f.Nonce != "n" || !f.CreatedAt.Equal(now.Truncate(time.Millisecond)) {
		t.Fatalf("consume: %+v %v", f, err)
	}
	if _, err := st.ConsumeNativeFlow(ctx, "s1", now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("consumed twice: %v", err)
	}
	if err := st.CreateNativeFlow(ctx, nativeFlow("s2", now), now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ConsumeNativeFlow(ctx, "s2", now.Add(store.NativeFlowTTL)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("consumed after expiry: %v", err)
	}
}

// At the cell-wide cap the oldest flow at least a minute old is evicted, oldest first whatever
// the state order; with every flow younger, a new flow is refused and none is evicted.
func TestNativeFlowCapAndEviction(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t).Sessions()
	defer store.SetMaxNativeFlowsForTest(3)()
	now := time.Now().UTC()
	// State order runs against age: "a" is the youngest of the old flows, "c" the oldest.
	for _, f := range []struct {
		state string
		age   time.Duration
	}{{"a", 2 * time.Minute}, {"b", 3 * time.Minute}, {"c", 4 * time.Minute}} {
		if err := st.CreateNativeFlow(ctx, nativeFlow(f.state, now.Add(-f.age)), now.Add(-f.age)); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []string{"c", "b"} {
		state := fmt.Sprintf("new%d", i)
		if err := st.CreateNativeFlow(ctx, nativeFlow(state, now), now); err != nil {
			t.Fatalf("newcomer %d at the cap: %v", i, err)
		}
		if _, err := st.ConsumeNativeFlow(ctx, want, now); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("eviction %d spared the oldest flow %s: %v", i, want, err)
		}
	}
	// Left: a (2 minutes old), new0 and new1 (fresh). One more evicts a, then nothing is old.
	if err := st.CreateNativeFlow(ctx, nativeFlow("new2", now), now); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateNativeFlow(ctx, nativeFlow("new3", now), now); !errors.Is(err, store.ErrNativeFlowQuota) {
		t.Fatalf("a flow under a minute old was evicted: %v", err)
	}
	for _, state := range []string{"new0", "new1", "new2"} {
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
	create("cascade", true)
	if err := full.Users().DeleteUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if end("cascade", now) != store.NativeSessionRevoked {
		t.Fatal("deleting the account left no tombstone")
	}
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
			errs <- st.CreateNativeFlow(ctx, nativeFlow(fmt.Sprintf("c%d", i), now), now)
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
