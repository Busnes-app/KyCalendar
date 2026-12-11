package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
)

// Hosted startup clears out-of-office comments written before hosted mode stopped keeping them:
// the rest of the row stays, a row already cleared is untouched, and a rerun (or one after a
// crash that cleared only some rows) changes nothing more.
func TestClearOutOfOfficeComments(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	a := &store.User{ID: "usr_a", Username: "a", Role: "user", Status: "active", SSOProvider: "local"}
	b := &store.User{ID: "usr_b", Username: "b", Role: "user", Status: "active", SSOProvider: "local"}
	seedUsers(t, st, a, b)
	start := time.Unix(1_800_000_000, 0).UTC()
	set := func(u *store.User, local, remote string) {
		t.Helper()
		o := &store.OutOfOffice{UserID: u.ID, Revision: 1, Away: true, Tentative: true, Start: start, End: start.Add(time.Hour), CommentLocal: local, CommentRemote: remote}
		if ok, err := st.Users().SetOutOfOffice(ctx, o); err != nil || !ok {
			t.Fatalf("set: %v %v", ok, err)
		}
	}
	set(a, "ask Sam", "away")
	set(b, "", "away")
	for i, want := range []int64{2, 0} {
		if n, err := st.Users().ClearOutOfOfficeComments(ctx); err != nil || n != want {
			t.Fatalf("pass %d: %d %v, want %d", i, n, err, want)
		}
	}
	set(b, "later", "")
	// Partial run: a is already clear, b is not.
	if n, err := st.Users().ClearOutOfOfficeComments(ctx); err != nil || n != 1 {
		t.Fatalf("rerun: %d %v", n, err)
	}
	for _, u := range []*store.User{a, b} {
		o, err := st.Users().OutOfOffice(ctx, u.ID)
		if err != nil || o.CommentLocal != "" || o.CommentRemote != "" || !o.Away || !o.Tentative || !o.Start.Equal(start) || o.Revision != 1 {
			t.Fatalf("%s: %+v %v", u.ID, o, err)
		}
	}
}
