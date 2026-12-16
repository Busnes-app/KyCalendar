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
