package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
)

func nativeFlow(state, leaf, mid, agg string, now time.Time) *store.NativeFlow {
	return &store.NativeFlow{StateHash: state, Nonce: "n", CodeChallenge: "c", KeyringPKHash: "k",
		PrefixLeaf: leaf, PrefixMid: mid, PrefixAgg: agg, CreatedAt: now, ExpiresAt: now.Add(store.NativeFlowTTL)}
}

// A flow is spent once and never after its expiry; one address prefix can't hold more than
// its quota of pending flows, and a full prefix leaves others unaffected.
func TestNativeFlowSingleUseAndQuota(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t).Sessions()
	now := time.Now().UTC()
	leaf, mid, agg := store.NativePrefixHierarchy("192.0.2.7")
	if leaf != "v4:192.0.2.7/32" || mid != "v4:192.0.2.0/24" || agg != mid {
		t.Fatalf("prefixes %s %s %s", leaf, mid, agg)
	}
	if err := st.CreateNativeFlow(ctx, nativeFlow("s1", leaf, mid, agg, now), now); err != nil {
		t.Fatal(err)
	}
	if f, err := st.ConsumeNativeFlow(ctx, "s1", now); err != nil || f.Nonce != "n" {
		t.Fatalf("consume: %+v %v", f, err)
	}
	if _, err := st.ConsumeNativeFlow(ctx, "s1", now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("consumed twice: %v", err)
	}
	if err := st.CreateNativeFlow(ctx, nativeFlow("s2", leaf, mid, agg, now), now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ConsumeNativeFlow(ctx, "s2", now.Add(store.NativeFlowTTL)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("consumed after expiry: %v", err)
	}
	// s2 is still pending at now, so 99 more fill this address's quota of 100.
	for i := range 99 {
		if err := st.CreateNativeFlow(ctx, nativeFlow(fmt.Sprintf("q%d", i), leaf, mid, agg, now), now); err != nil {
			t.Fatalf("flow %d: %v", i, err)
		}
	}
	if err := st.CreateNativeFlow(ctx, nativeFlow("over", leaf, mid, agg, now), now); !errors.Is(err, store.ErrNativeFlowQuota) {
		t.Fatalf("the 101st flow from one address: %v", err)
	}
	ol, om, oa := store.NativePrefixHierarchy("2001:db8::1")
	if err := st.CreateNativeFlow(ctx, nativeFlow("other", ol, om, oa, now), now); err != nil {
		t.Fatalf("another prefix refused: %v", err)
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
		if end(tok, now) != store.NativeSessionRevoked {
			t.Fatalf("%s: not revoked", tok)
		}
		if end(tok, now.Add(time.Hour)) != store.NativeSessionExpired {
			t.Fatalf("%s: not expired after its idle deadline", tok)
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
	create("cascade", true)
	if err := full.Users().DeleteUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if end("cascade", now) != store.NativeSessionRevoked {
		t.Fatal("deleting the account left no tombstone")
	}
}

// The IPv4 /24 aggregate holds at most 500 pending flows, whatever the single addresses.
func TestNativeFlowAggregateQuota(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t).Sessions()
	now := time.Now().UTC()
	for i := range 500 {
		leaf := fmt.Sprintf("v4:leaf-%d", i)
		if err := st.CreateNativeFlow(ctx, nativeFlow(fmt.Sprintf("a%d", i), leaf, "v4:block", "v4:block", now), now); err != nil {
			t.Fatalf("flow %d: %v", i, err)
		}
	}
	if err := st.CreateNativeFlow(ctx, nativeFlow("over", "v4:leaf-new", "v4:block", "v4:block", now), now); !errors.Is(err, store.ErrNativeFlowQuota) {
		t.Fatalf("the 501st flow in one /24: %v", err)
	}
}

// At the eviction threshold the oldest flow of the most over-represented prefix goes, but only
// once it is a minute old. With nothing to evict, a caller under its fair share is still
// admitted (the threshold is soft) and one over it is refused.
func TestNativeFlowEviction(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t).Sessions()
	defer store.SetMaxNativeFlowsForTest(6)()
	now := time.Now().UTC()
	old := now.Add(-2 * time.Minute)
	// Five old flows from one /24, three from one address (over its fair share of two), and one
	// from elsewhere: six, the threshold.
	for i, leaf := range []string{"v4:x1", "v4:x1", "v4:x1", "v4:x2", "v4:x3"} {
		if err := st.CreateNativeFlow(ctx, nativeFlow(fmt.Sprintf("x%d", i), leaf, "v4:xblock", "v4:xblock", old), old); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.CreateNativeFlow(ctx, nativeFlow("y0", "v4:y1", "v4:yblock", "v4:yblock", old), old); err != nil {
		t.Fatal(err)
	}
	// A newcomer evicts the oldest flow of the over-represented address (x0 by state order).
	if err := st.CreateNativeFlow(ctx, nativeFlow("z0", "v4:z1", "v4:zblock", "v4:zblock", now), now); err != nil {
		t.Fatalf("newcomer at the threshold: %v", err)
	}
	if _, err := st.ConsumeNativeFlow(ctx, "x0", now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the crowded block's oldest flow survived: %v", err)
	}
	if _, err := st.ConsumeNativeFlow(ctx, "y0", now); err != nil {
		t.Fatalf("the lone flow was evicted: %v", err)
	}

	// Fresh flows can't be evicted: fill to the threshold with flows under a minute old.
	fresh := newTestStore(t).Sessions()
	// f0-f2 share an address, so they would be eviction victims if they were old enough.
	for i, leaf := range []string{"v4:fa", "v4:fa", "v4:fa", "v4:fb", "v4:fc", "v4:fd"} {
		if err := fresh.CreateNativeFlow(ctx, nativeFlow(fmt.Sprintf("f%d", i), leaf, "v4:fblock", "v4:fblock", now), now); err != nil {
			t.Fatal(err)
		}
	}
	if err := fresh.CreateNativeFlow(ctx, nativeFlow("new", "v4:n1", "v4:nblock", "v4:nblock", now), now); err != nil {
		t.Fatalf("a caller under its fair share was refused above the soft threshold: %v", err)
	}
	for i := range 2 {
		if err := fresh.CreateNativeFlow(ctx, nativeFlow(fmt.Sprintf("n%d", i), "v4:n1", "v4:nblock", "v4:nblock", now), now); i == 1 && !errors.Is(err, store.ErrNativeFlowQuota) {
			t.Fatalf("a caller over its fair share was admitted: %v", err)
		}
	}
	if _, err := fresh.ConsumeNativeFlow(ctx, "f0", now); err != nil {
		t.Fatalf("a fresh flow was evicted: %v", err)
	}
}
