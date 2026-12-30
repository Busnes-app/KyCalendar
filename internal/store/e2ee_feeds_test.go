package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// A hosted subscription attaches only to the owner's own empty, client-created calendar, and a
// sealed refresh stores only parts under its one worker key at the calendar's newest version
// ("Outside calendars", EE9(5), P6).
func TestE2EEHostedSubscriptionGuards(t *testing.T) {
	t.Parallel()
	st, u, cal := setupE2EEStore(t)
	ctx := context.Background()
	cs := st.Calendars()
	sub := func() *store.Subscription {
		return &store.Subscription{URLSealed: "sealed", URLHost: "feed.example", NextCheckAt: time.Now().Add(time.Hour)}
	}
	if err := cs.AttachSubscription(ctx, store.DefaultOrg, "u_other", cal.ID, sub(), 10); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("attach to another owner's calendar: %v", err)
	}
	if err := cs.AttachSubscription(ctx, "org-other", u.ID, cal.ID, sub(), 10); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("attach across orgs: %v", err)
	}
	if err := cs.AttachSubscription(ctx, store.DefaultOrg, u.ID, cal.ID, sub(), 10); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if err := cs.AttachSubscription(ctx, store.DefaultOrg, u.ID, cal.ID, sub(), 10); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("attach twice: %v", err)
	}

	org, version, pub, err := cs.SubscriptionSealTarget(ctx, cal.ID)
	if err != nil || org != store.DefaultOrg || version != 1 || len(pub) == 0 {
		t.Fatalf("seal target: %s v%d %v", org, version, err)
	}
	wk, err := contentkey.NewWorkerKey()
	if err != nil {
		t.Fatal(err)
	}
	obj := func(p contentkey.PartV2) []*store.CalendarObject {
		b, err := contentkey.EncodePartsV2([]contentkey.PartV2{p})
		if err != nil {
			t.Fatal(err)
		}
		return []*store.CalendarObject{{Name: "f1.ics", Component: "VEVENT", UID: "f1", Data: v2Skel("f1"), Sealed: b}}
	}
	under := func(w *contentkey.WorkerKey, v uint32, prov string) contentkey.PartV2 {
		p, err := w.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: prov}, cal.ID, v, "f1", []byte("x"))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	wrap := store.WorkerWrap{ID: wk.ID, Version: 1, Wrapped: []byte("wrapped")}
	other, _ := contentkey.NewWorkerKey()
	ck, _ := contentkey.CalendarKeyFromSeed(cal.ID, 1, bytes.Repeat([]byte{1}, 32))
	calPart, _ := ck.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "feed"}, "f1", []byte("x"))
	for name, objs := range map[string][]*store.CalendarObject{
		"another worker key":  obj(under(other, 1, "feed")),
		"a calendar-key part": obj(calPart),
		"another provenance":  obj(under(wk, 1, "client")),
	} {
		if err := cs.ReplaceSealedSubscription(ctx, u.ID, cal.ID, objs, store.OwnerLimits{}, wrap, "m"); !errors.Is(err, store.ErrInvalidParts) {
			t.Errorf("%s: %v, want ErrInvalidParts", name, err)
		}
	}
	if err := cs.ReplaceSealedSubscription(ctx, u.ID, cal.ID, obj(under(wk, 1, "feed")), store.OwnerLimits{}, store.WorkerWrap{ID: wk.ID, Version: 1}, "m"); !errors.Is(err, store.ErrInvalidParts) {
		t.Errorf("no wrap: %v", err)
	}
	stale := store.WorkerWrap{ID: wk.ID, Version: 2, Wrapped: []byte("wrapped")}
	if err := cs.ReplaceSealedSubscription(ctx, u.ID, cal.ID, obj(under(wk, 2, "feed")), store.OwnerLimits{}, stale, "m"); !errors.Is(err, store.ErrRotateRequired) {
		t.Errorf("a version the calendar doesn't have: %v, want ErrRotateRequired", err)
	}
	if err := cs.ReplaceSealedSubscription(ctx, u.ID, cal.ID, obj(under(wk, 1, "feed")), store.OwnerLimits{}, wrap, "m"); err != nil {
		t.Fatalf("replace: %v", err)
	}
	got, err := cs.WorkerWraps(ctx, cal.ID, []string{wk.ID, other.ID})
	if err != nil || len(got) != 1 || got[wk.ID].Version != 1 || string(got[wk.ID].Wrapped) != "wrapped" {
		t.Fatalf("worker wraps: %+v %v", got, err)
	}
	// The next run's key replaces this one in the same write.
	next := store.WorkerWrap{ID: other.ID, Version: 1, Wrapped: []byte("next")}
	if err := cs.ReplaceSealedSubscription(ctx, u.ID, cal.ID, obj(under(other, 1, "feed")), store.OwnerLimits{}, next, "m"); err != nil {
		t.Fatal(err)
	}
	if got, _ := cs.WorkerWraps(ctx, cal.ID, []string{wk.ID, other.ID}); len(got) != 1 || got[other.ID].ID != other.ID {
		t.Fatalf("after the next run: %+v", got)
	}
	// Deleting the calendar takes its row, then its worker's key. A refresh takes them in that order too:
	// while it waits for the row it holds no key, so the two never wait for each other.
	if os.Getenv("KY_TEST_POSTGRES_DSN") != "" {
		db, _ := store.DBForTest(st)
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM calendars WHERE id = $1 FOR UPDATE`, cal.ID); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- cs.ReplaceSealedSubscription(ctx, u.ID, cal.ID, obj(under(wk, 1, "feed")), store.OwnerLimits{}, wrap, "m")
		}()
		for waiting, end := 0, time.Now().Add(10*time.Second); waiting == 0; time.Sleep(10 * time.Millisecond) {
			if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event IN ('transactionid', 'tuple')`).Scan(&waiting); err != nil || time.Now().After(end) {
				t.Fatalf("the refresh didn't wait for the calendar: %v", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM worker_keys WHERE calendar_id = $1 FOR UPDATE NOWAIT`, cal.ID); err != nil {
			t.Errorf("a refresh holds the key while it waits for the calendar: %v", err)
		}
		tx.Rollback()
		if err := <-done; err != nil {
			t.Errorf("the refresh after it: %v", err)
		}
	}
	// A calendar with objects can't be attached; detach leaves the calendar.
	if err := cs.DetachSubscription(ctx, u.ID, cal.ID); err != nil {
		t.Fatal(err)
	}
	if err := cs.AttachSubscription(ctx, store.DefaultOrg, u.ID, cal.ID, sub(), 10); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("attach to a calendar with objects: %v", err)
	}
}

// A hosted refresh stores at most MaxSealedSubscription, counted as the org is charged for it. One byte
// more is refused before anything changes: the events, their worker key, the mark and the change feed
// stay, also those of a calendar that is already larger. It is never "storage is full".
func TestSealedSubscriptionSizeLimit(t *testing.T) {
	st, u, cal := setupE2EEStore(t)
	ctx := context.Background()
	cs := st.Calendars()
	db, q := store.DBForTest(st)
	if err := cs.AttachSubscription(ctx, store.DefaultOrg, u.ID, cal.ID, &store.Subscription{URLSealed: "sealed", URLHost: "feed.example", NextCheckAt: time.Now().Add(time.Hour)}, 10); err != nil {
		t.Fatal(err)
	}
	wk, err := contentkey.NewWorkerKey()
	if err != nil {
		t.Fatal(err)
	}
	const limit = 48 << 20 // written out: the limit must not move with its constant
	// content is 64 objects that count size bytes in all.
	content := func(size int) []*store.CalendarObject {
		t.Helper()
		seal := func(uid string, plain int) *store.CalendarObject {
			p, err := wk.SealV2(string(store.DefaultOrg), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "feed"}, cal.ID, 1, uid, make([]byte, plain))
			if err != nil {
				t.Fatal(err)
			}
			b, err := contentkey.EncodePartsV2([]contentkey.PartV2{p})
			if err != nil {
				t.Fatal(err)
			}
			return &store.CalendarObject{Name: uid + ".ics", Component: "VEVENT", UID: uid, Data: v2Skel(uid), Sealed: b}
		}
		var objs []*store.CalendarObject
		total := 0
		for i := range 64 {
			uid := fmt.Sprintf("f%02d", i)
			o := seal(uid, 1000)
			want := size / 64
			if i == 63 {
				want = size - total
			}
			o = seal(uid, 1000+want-len(o.Data)-len(o.Sealed))
			total += len(o.Data) + len(o.Sealed)
			objs = append(objs, o)
		}
		if total != size {
			t.Fatalf("content counts %d, want %d", total, size)
		}
		return objs
	}
	charged := func() (n int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, q(`SELECT bytes FROM org_usage WHERE org_id = ?`), string(store.DefaultOrg)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	replace := func(size int, wrapped, mark string) error {
		return cs.ReplaceSealedSubscription(ctx, u.ID, cal.ID, content(size), store.OwnerLimits{}, store.WorkerWrap{ID: wk.ID, Version: 1, Wrapped: []byte(wrapped)}, mark)
	}
	stored := func() string {
		t.Helper()
		objs, err := cs.ListObjects(ctx, cal.ID)
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		for _, o := range objs {
			fmt.Fprintln(h, o.Name, o.ETag, sha256.Sum256(o.Data), sha256.Sum256(o.Sealed))
		}
		sub, err := cs.GetSubscription(ctx, cal.ID)
		if err != nil {
			t.Fatal(err)
		}
		wraps, err := cs.WorkerWraps(ctx, cal.ID, []string{wk.ID})
		if err != nil {
			t.Fatal(err)
		}
		_, seq, _, err := st.E2EE().ChangesSincePaged(ctx, store.DefaultOrg, cal.ID, 0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%d objects %x, %d bytes, wrap %s, mark %s, seq %d", len(objs), h.Sum(nil), charged(), wraps[wk.ID].Wrapped, sub.FeedMark, seq)
	}
	refused := func(what string) {
		t.Helper()
		before := stored()
		if err := replace(limit+1, "new", "new"); !errors.Is(err, store.ErrSubscriptionTooLarge) || errors.Is(err, store.ErrQuotaExceeded) {
			t.Fatalf("%s: one byte over the limit: %v, want ErrSubscriptionTooLarge", what, err)
		}
		if after := stored(); after != before {
			t.Errorf("%s: a refused refresh changed the copy:\n%s\n%s", what, before, after)
		}
	}

	was := charged()
	refused("empty")
	if err := replace(limit, "first", "first"); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	if got := charged() - was; got != limit {
		t.Fatalf("the org was charged %d bytes, want %d", got, limit)
	}
	refused("at the limit")

	// A calendar stored before the limit existed can be larger.
	if _, err := db.ExecContext(ctx, q(`INSERT INTO calendar_objects (calendar_id, name, uid, etag, data, first_start, last_end, modified_at, component, org_id, sealed, plain_size)
SELECT calendar_id, 'old.ics', 'old', 'old', data, first_start, last_end, modified_at, component, org_id, sealed, plain_size FROM calendar_objects WHERE calendar_id = ? AND name = 'f00.ics'`), cal.ID); err != nil {
		t.Fatal(err)
	}
	if got := charged() - was; got <= limit {
		t.Fatalf("the larger calendar counts %d", got)
	}
	refused("already larger")
	if objs, err := cs.ListObjects(ctx, cal.ID); err != nil || len(objs) != 65 {
		t.Fatalf("the larger calendar lists %d objects, %v", len(objs), err)
	}
	if err := replace(limit-1, "next", "next"); err != nil {
		t.Fatalf("back under the limit: %v", err)
	}
}

// The limit is for hosted servers, where a storage grant is asked for; a self-hosted refresh has none.
func TestPlainSubscriptionHasNoSizeLimit(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	u := &store.User{ID: "u_plain", Username: "plain", Email: "plain@example.com", Role: "user", Status: "active", SSOProvider: "local"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	cal := &store.Calendar{ID: "cal_plain", OwnerKind: "user", OwnerID: u.ID, Slug: "s-1", Name: "Feed"}
	if err := st.Calendars().CreateSubscribedCalendar(ctx, cal, &store.Subscription{URLSealed: "x", URLHost: "feed.example"}, 0, 0); err != nil {
		t.Fatal(err)
	}
	var objs []*store.CalendarObject
	for i := range 49 {
		uid := fmt.Sprintf("p%02d", i)
		objs = append(objs, &store.CalendarObject{Name: uid + ".ics", Component: "VEVENT", UID: uid, Data: bytes.Repeat([]byte("x"), 1<<20)})
	}
	if err := st.Calendars().ReplaceSubscriptionObjects(ctx, cal.OwnerID, cal.ID, objs, store.OwnerLimits{}, nil); err != nil {
		t.Fatalf("49 MiB on a self-hosted server: %v", err)
	}
}
