package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func woken(ch <-chan struct{}, within time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(within):
		return false
	}
}

// drain empties a wake channel, ListenWakes' start-up signal included.
func drain(ch <-chan struct{}) {
	for woken(ch, 300*time.Millisecond) {
	}
}

// A committed sign-in save on one replica wakes the other at once; a refused one, and a save
// in another schema, wake nobody.
func TestWakeReachesEveryReplicaOnCommit(t *testing.T) {
	onPostgres(t)
	_, a, b := openTwice(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.ListenWakes(ctx)
	ch := b.Wake(store.WakeSignIn)
	if !woken(ch, 5*time.Second) {
		t.Fatal("a listener that starts does not signal the waiters")
	}
	drain(ch)
	drain(b.Wake(store.WakeOutbox))

	if err := a.Settings().SetSetting(ctx, "signin_label", "Work"); err != nil {
		t.Fatal(err)
	}
	if !woken(ch, 2*time.Second) {
		t.Fatal("a sign-in save on replica A did not wake replica B")
	}
	if woken(b.Wake(store.WakeOutbox), 300*time.Millisecond) {
		t.Fatal("a sign-in save woke the outbox")
	}

	other, err := store.Open(ctx, testdb.Config(t)) // another schema on the same database
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.Settings().SetSetting(ctx, "signin_label", "Elsewhere"); err != nil {
		t.Fatal(err)
	}
	if err := a.Settings().SetSetting(ctx, "site_theme", "patina"); err != nil {
		t.Fatal(err)
	}
	if woken(ch, time.Second) {
		t.Fatal("another schema's save, or a setting that is not sign-in, woke the sign-in follow")
	}
}

// On SQLite the waiter is in the writing process: a save signals it directly.
func TestWakeSignalsInProcessOnSQLite(t *testing.T) {
	if testdb.Config(t).Driver != "sqlite" {
		t.Skip("SQLite only")
	}
	s := newTestStore(t)
	if err := s.Settings().SetSetting(context.Background(), "signin_label", "Work"); err != nil {
		t.Fatal(err)
	}
	if !woken(s.Wake(store.WakeSignIn), time.Second) {
		t.Fatal("a sign-in save did not signal its own process")
	}
}

// A write that queues a scheduling message wakes the deliveries, on every replica on
// PostgreSQL; a write refused with its messages, and one that queues none, wake nobody.
func TestQueuedMessageWakesTheDeliveries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := testdb.Seeded(t)
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	waiter := st // SQLite: the writing process
	if cfg.Driver == "postgres" {
		if waiter, err = store.Open(ctx, cfg); err != nil { // another replica
			t.Fatal(err)
		}
		defer waiter.Close()
		go waiter.ListenWakes(ctx)
		woken(waiter.Wake(store.WakeOutbox), 5*time.Second) // listening
	}
	o := outboxObject(t, st, "alice")
	ch := waiter.Wake(store.WakeOutbox)
	drain(ch)
	if _, err := st.Calendars().PutObjectPlanned(ctx, o, "", false, store.OwnerLimits{MaxBytes: 10}, plan(row("big", "usr_alice", 100))); err == nil {
		t.Fatal("the over-quota write was stored")
	}
	if _, err := st.Calendars().PutObjectPlanned(ctx, o, "", false, store.OwnerLimits{}, plan()); err != nil {
		t.Fatal(err)
	}
	if woken(ch, 500*time.Millisecond) {
		t.Fatal("a refused write, or one queuing nothing, woke the deliveries")
	}
	if _, err := st.Calendars().PutObjectPlanned(ctx, o, "", false, store.OwnerLimits{}, plan(row("m1", "usr_alice", 10))); err != nil {
		t.Fatal(err)
	}
	if !woken(ch, 2*time.Second) {
		t.Fatal("a queued message did not wake the deliveries")
	}
}
