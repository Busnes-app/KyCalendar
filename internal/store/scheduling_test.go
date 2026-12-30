package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func outboxObject(t *testing.T, st store.Store, name string) *store.CalendarObject {
	t.Helper()
	ctx := context.Background()
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_" + name, Username: name, Email: name + "@example.com", Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	c := &store.Calendar{ID: "cal_" + name, OwnerKind: "user", OwnerID: "usr_" + name, Slug: "default", Name: "C"}
	if err := st.Calendars().CreateCalendar(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	return &store.CalendarObject{CalendarID: c.ID, Name: "m.ics", Component: "VEVENT", UID: "m", Data: []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n")}
}

func plan(rows ...*store.OutboxMessage) store.Planner {
	return func([]byte) ([]byte, []*store.OutboxMessage, error) { return nil, rows, nil }
}

func row(id, sender string, size int) *store.OutboxMessage {
	return &store.OutboxMessage{ID: id, DedupeKey: id, SenderID: sender, Method: "REQUEST", Recipient: "mailto:b@example.com", Body: make([]byte, size)}
}

// Pending bodies count against the sender's bytes and the instance total; over either, the
// write and its messages are refused together.
func TestOutboxQuotaRefusesTheWholeWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	o := outboxObject(t, st, "alice")
	lim := store.OwnerLimits{MaxBytes: 10000}
	if _, err := st.Calendars().PutObjectPlanned(ctx, o, "", false, lim, plan(row("a", "usr_alice", 6000), row("b", "usr_alice", 6000))); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("over the sender's bytes: %v", err)
	}
	if _, err := st.Calendars().GetObject(ctx, o.CalendarID, o.Name); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the refused write stored its object: %v", err)
	}
	if due, _ := st.Calendars().DueOutbox(ctx, time.Now().Add(time.Hour), 10); len(due) != 0 {
		t.Fatalf("the refused write queued %d messages", len(due))
	}
	if _, err := st.Calendars().PutObjectPlanned(ctx, o, "", false, lim, plan(row("c", "usr_alice", 4000))); err != nil {
		t.Fatalf("within the sender's bytes: %v", err)
	}
	total := store.OwnerLimits{MaxTotalBytes: 6000}
	if _, err := st.Calendars().PutObjectPlanned(ctx, o, "", false, total, plan(row("d", "usr_alice", 3000))); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("pending bodies past the instance total: %v", err)
	}
	if err := st.Calendars().DeleteObjectPlanned(ctx, o.CalendarID, o.Name, "", lim, plan(row("e", "usr_alice", 7000))); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("a delete whose cancellations do not fit: %v", err)
	}
	if _, err := st.Calendars().GetObject(ctx, o.CalendarID, o.Name); err != nil {
		t.Fatalf("the refused delete removed the object: %v", err)
	}
}

func TestOutboxFinishClearsBodyAndPrunes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	o := outboxObject(t, st, "alice")
	if _, err := st.Calendars().PutObjectPlanned(ctx, o, "", false, store.OwnerLimits{}, plan(row("a", "usr_alice", 500), row("b", "usr_alice", 500))); err != nil {
		t.Fatal(err)
	}
	if err := st.Calendars().FinishOutbox(ctx, "a", "delivered", time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	if err := st.Calendars().FinishOutbox(ctx, "b", "pending", time.Now().Add(time.Minute), "conflict"); err != nil {
		t.Fatal(err)
	}
	if n, ok := store.OutboxBodyLenForTest(st, "a"); !ok || n != 0 {
		t.Errorf("a delivered message keeps %d body bytes", n)
	}
	if n, _ := store.OutboxBodyLenForTest(st, "b"); n != 500 {
		t.Errorf("a pending retry lost its body: %d", n)
	}
	if err := st.Calendars().PruneOutbox(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.OutboxBodyLenForTest(st, "a"); ok {
		t.Error("a finished message survived the prune")
	}
	if _, ok := store.OutboxBodyLenForTest(st, "b"); !ok {
		t.Error("the prune removed a pending message")
	}
}

// Pending bodies count on every write, not only writes that queue: an ordinary PutObject past
// the instance cap because of them is refused, and the object is unchanged.
func TestPendingOutboxCountsOnEveryWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	o := outboxObject(t, st, "alice")
	if _, err := st.Calendars().PutObjectPlanned(ctx, o, "", false, store.OwnerLimits{}, plan(row("a", "usr_alice", 5000))); err != nil {
		t.Fatal(err)
	}
	other := &store.CalendarObject{CalendarID: o.CalendarID, Name: "n.ics", Component: "VEVENT", UID: "n", Data: make([]byte, 2000)}
	if _, err := st.Calendars().PutObject(ctx, other, "", false, store.OwnerLimits{MaxTotalBytes: 6000}); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("a plain write past the cap with pending bodies: %v", err)
	}
	if _, err := st.Calendars().GetObject(ctx, o.CalendarID, "n.ics"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the refused write stored its object: %v", err)
	}
	sub := &store.Calendar{ID: "cal_feed", OwnerKind: "user", OwnerID: "usr_alice", Slug: "feed", Name: "Feed", Subscribed: true}
	if err := st.Calendars().CreateSubscribedCalendar(ctx, sub, &store.Subscription{CalendarID: sub.ID, OwnerID: "usr_alice",
		URLSealed: "x", URLHost: "feed.example", NextCheckAt: time.Now()}, 0, 0); err != nil {
		t.Fatal(err)
	}
	mirrored := &store.CalendarObject{CalendarID: sub.ID, Name: "f.ics", Component: "VEVENT", UID: "f", Data: make([]byte, 2000)}
	if err := st.Calendars().ReplaceSubscriptionObjects(ctx, "usr_alice", sub.ID, []*store.CalendarObject{mirrored}, store.OwnerLimits{MaxTotalBytes: 6000}, "", nil); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("a subscription refresh past the cap with pending bodies: %v", err)
	}
	if err := st.Calendars().FinishOutbox(ctx, "a", "delivered", time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Calendars().PutObject(ctx, other, "", false, store.OwnerLimits{MaxTotalBytes: 6000}); err != nil {
		t.Fatalf("once delivered, the bodies no longer count: %v", err)
	}
}

// New invitees count in the write's transaction against one window in the database: two
// replicas together admit InviteLimit, a refused or failed write spends nothing, and a
// recipient named twice counts once.
func TestInviteLimitIsOneWindowAcrossReplicas(t *testing.T) {
	t.Parallel()
	cfg := testdb.Seeded(t)
	var replicas [2]store.Store
	for i := range replicas {
		st, err := store.Open(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		replicas[i] = st
	}
	ctx := context.Background()
	o := outboxObject(t, replicas[0], "alice")
	invite := func(st store.Store, name string, from, n int, lim store.OwnerLimits) error {
		var rows []*store.OutboxMessage
		for i := from; i < from+n; i++ {
			r := row(fmt.Sprintf("%s-%d", name, i), "usr_alice", 10)
			r.Recipient, r.NewInvitee = fmt.Sprintf("mailto:guest%d@example.net", i), true
			rows = append(rows, r)
		}
		obj := *o
		obj.Name, obj.UID = name+".ics", name
		_, err := st.Calendars().PutObjectPlanned(ctx, &obj, "", false, lim, plan(rows...))
		return err
	}
	if err := invite(replicas[0], "a", 0, 600, store.OwnerLimits{}); err != nil {
		t.Fatal(err)
	}
	if err := invite(replicas[1], "b", 600, 600, store.OwnerLimits{}); !errors.As(err, new(store.InviteLimitError)) {
		t.Fatalf("1200 invitees across two replicas: %v", err)
	}
	if err := invite(replicas[1], "c", 600, 400, store.OwnerLimits{MaxBytes: 1}); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("a write over quota: %v", err)
	}
	var twice []*store.OutboxMessage
	for _, id := range []string{"d-1", "d-2"} {
		r := row(id, "usr_alice", 10)
		r.Recipient, r.NewInvitee = "mailto:guest600@example.net", true
		twice = append(twice, r)
	}
	obj := *o
	obj.Name, obj.UID = "d.ics", "d"
	if _, err := replicas[1].Calendars().PutObjectPlanned(ctx, &obj, "", false, store.OwnerLimits{}, plan(twice...)); err != nil {
		t.Fatal(err)
	}
	if err := invite(replicas[0], "e", 601, 399, store.OwnerLimits{}); err != nil {
		t.Fatalf("1000 invitees after a refused and a failed write: %v", err)
	}
	if err := invite(replicas[0], "f", 1000, 1, store.OwnerLimits{}); !errors.As(err, new(store.InviteLimitError)) {
		t.Fatalf("invitee 1001: %v", err)
	}
	if _, err := replicas[0].Calendars().GetObject(ctx, o.CalendarID, "b.ics"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the refused write was stored: %v", err)
	}
}
