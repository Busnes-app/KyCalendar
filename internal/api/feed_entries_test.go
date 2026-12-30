package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/feed"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// entries makes w's outside calendar one event per summary, with the UIDs e-0, e-1 and so on.
func (w *p6World) entries(summaries ...string) {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Outside//EN\r\n")
	for i, s := range summaries {
		if s != "" {
			fmt.Fprintf(&b, "BEGIN:VEVENT\r\nUID:e-%d\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261215T090000Z\r\nDTEND:20261215T100000Z\r\nSUMMARY:%s\r\nEND:VEVENT\r\n", i, s)
		}
	}
	b.WriteString("END:VCALENDAR\r\n")
	w.feed.mu.Lock()
	defer w.feed.mu.Unlock()
	w.feed.body = b.String()
	w.feed.etag = fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(w.feed.body)))
}

// byUID are calID's stored entries by UID, and the worker keys they are under.
func (w *p6World) byUID(calID string) (map[string]*store.CalendarObject, map[string]string) {
	w.t.Helper()
	objs, keys := map[string]*store.CalendarObject{}, map[string]string{}
	for _, o := range w.objects(calID) {
		parts, err := contentkey.DecodePartsV2(o.Sealed)
		if err != nil {
			w.t.Fatal(err)
		}
		objs[o.UID], keys[o.UID] = o, parts[0].WorkerKey
	}
	return objs, keys
}

func (w *p6World) storedWorkerKeys(calID string) (ids []string) {
	w.t.Helper()
	rows, err := w.raw().QueryContext(w.ctx, `SELECT id FROM worker_keys WHERE calendar_id = '`+calID+`'`)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			w.t.Fatal(err)
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// A refresh writes the entries that changed. The others keep their copy, version and place in the change
// feed, and the worker key they are under; a key goes with its last entry.
func TestARefreshWritesOnlyWhatChanged(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("cal_p6_entries")
	ck := w.createFeedCalendar(w.alice, calID, "Feed", "")
	w.entries("one", "two", "three", "four")
	if rec := w.subscribe(w.alice, map[string]any{"calendar_id": calID, "url": w.link}); rec.Code != http.StatusCreated {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body)
	}
	step := func(what string, written []string, want map[string]string) {
		t.Helper()
		before, _ := w.byUID(calID)
		_, seq, _, err := w.st.E2EE().ChangesSincePaged(w.ctx, w.env.org, calID, 0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if sub := w.refresh(calID); sub.Error != "" {
			t.Fatalf("%s: %+v", what, sub)
		}
		changes, _, _, err := w.st.E2EE().ChangesSincePaged(w.ctx, w.env.org, calID, seq, 1000)
		if err != nil || len(changes) != len(written) {
			t.Errorf("%s: %d changes %v, want %d", what, len(changes), err, len(written))
		}
		after, keys := w.byUID(calID)
		if len(after) != len(want) {
			t.Errorf("%s: %d entries, want %d", what, len(after), len(want))
		}
		for uid, summary := range want {
			o := after[uid]
			if o == nil {
				t.Errorf("%s: %s is gone", what, uid)
				continue
			}
			same := before[uid] != nil && before[uid].ETag == o.ETag && bytes.Equal(before[uid].Sealed, o.Sealed)
			if same == slices.Contains(written, uid) {
				t.Errorf("%s: %s stayed as it was: %v", what, uid, same)
			}
			if ics, err := w.open(w.alice, calID, o.Name, ck); err != nil || !strings.Contains(ics, "SUMMARY:"+summary+"\r\n") {
				t.Errorf("%s: %s reads %q %v, want %q", what, uid, ics, err, summary)
			}
		}
		used := slices.Compact(slices.Sorted(maps.Values(keys)))
		if got := w.storedWorkerKeys(calID); !slices.Equal(got, used) {
			t.Errorf("%s: worker keys %v, the entries are under %v", what, got, used)
		}
	}
	w.entries("one", "TWO", "three", "four")
	step("one changed", []string{"e-1"}, map[string]string{"e-0": "one", "e-1": "TWO", "e-2": "three", "e-3": "four"})
	w.entries("one", "TWO", "three", "", "five")
	step("one gone, one new", []string{"e-3", "e-4"}, map[string]string{"e-0": "one", "e-1": "TWO", "e-2": "three", "e-4": "five"})
	w.entries("one", "TWO", "three")
	step("only one gone", []string{"e-4"}, map[string]string{"e-0": "one", "e-1": "TWO", "e-2": "three"})
	w.entries("ONE", "two", "THREE")
	step("all changed", []string{"e-0", "e-1", "e-2"}, map[string]string{"e-0": "ONE", "e-1": "two", "e-2": "THREE"})
	w.entries("ONE", "two", "THREE")
	step("nothing changed", nil, map[string]string{"e-0": "ONE", "e-1": "two", "e-2": "THREE"})

	// An entry that is not what the refresh stored is not kept: all are sealed again, under one key.
	lost := &marksThenChange{Store: w.st, change: func() {
		if _, err := w.raw().ExecContext(w.ctx, `UPDATE calendar_objects SET feed_mark = 'other' WHERE uid = 'e-0' AND calendar_id = '`+calID+`'`); err != nil {
			t.Error(err)
		}
	}}
	api.SetStoreForTest(w.srv, lost)
	w.entries("ONE", "two again", "THREE")
	step("one changed meanwhile", []string{"e-0", "e-1", "e-2"}, map[string]string{"e-0": "ONE", "e-1": "two again", "e-2": "THREE"})
	if lost.asked != 1 {
		t.Errorf("the marks were read %d times, want once", lost.asked)
	}
	if keys := w.storedWorkerKeys(calID); len(keys) != 1 {
		t.Errorf("%d worker keys, want one", len(keys))
	}
}

// marksThenChange is a store in which something changes right after a refresh read the entries' marks.
type marksThenChange struct {
	store.Store
	change func()
	asked  int
}

type marksThenChangeCalendars struct {
	store.CalendarStore
	s *marksThenChange
}

func (s *marksThenChange) Calendars() store.CalendarStore {
	return marksThenChangeCalendars{s.Store.Calendars(), s}
}

func (c marksThenChangeCalendars) SubscriptionMarks(ctx context.Context, id string) (map[string]string, error) {
	m, err := c.CalendarStore.SubscriptionMarks(ctx, id)
	c.s.asked++
	c.s.change()
	return m, err
}

// otherServer is a second server on w's database: on PostgreSQL with connections of its own. On SQLite, where
// only one process runs, on the one connection they share, as the loop and the requests of that process do.
func (w *p6World) otherServer() *api.Server {
	w.t.Helper()
	st := w.st
	if w.db.Driver == "postgres" {
		var err error
		if st, err = store.Open(w.ctx, w.db); err != nil {
			w.t.Fatal(err)
		}
		w.t.Cleanup(func() { st.Close() })
		if err := st.ServeCells([]string{"us-east-1"}); err != nil {
			w.t.Fatal(err)
		}
	}
	other := api.NewServer(w.env.cfg, st)
	api.SetFeedClientForTest(other, w.client)
	return other
}

// Several servers on one database, and a refresh by hand beside them, load a due link once.
func TestTwoServersLoadALinkOnce(t *testing.T) {
	w := newP6World(t)
	other := w.otherServer()

	const links = 6
	past := time.Now().Add(-2 * time.Minute)
	due := map[string]string{} // calendar by path
	for i := range links {
		id := api.CalendarIDForTest(fmt.Sprintf("cal_p6_two_%d", i))
		w.createFeedCalendar(w.alice, id, "Feed", "")
		path := fmt.Sprintf("&n=%d", i)
		if rec := w.subscribe(w.alice, map[string]any{"calendar_id": id, "url": w.link + path}); rec.Code != http.StatusCreated {
			t.Fatalf("subscribe: %d %s", rec.Code, rec.Body)
		}
		sub, err := w.st.Calendars().GetSubscription(w.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		sub.CheckedAt, sub.NextCheckAt = &past, past
		if err := w.st.Calendars().RecordSubscriptionCheck(w.ctx, sub); err != nil {
			t.Fatal(err)
		}
		due[path] = id
	}
	before := w.feed.hits
	w.feed.served = func() { time.Sleep(50 * time.Millisecond) }
	refresh := func(srv *api.Server, id string) int {
		path := "/api/calendars/" + id + "/refresh"
		return e2eeReq(t, srv, w.alice.sess, "POST", path, nil, w.alice.proof("POST", path)).Code
	}
	var wg sync.WaitGroup
	for _, srv := range []*api.Server{w.srv, other} {
		wg.Go(func() { srv.RefreshDueSubscriptions(w.ctx) })
	}
	for _, id := range due {
		wg.Go(func() {
			if code := refresh(other, id); code != http.StatusOK && code != http.StatusTooManyRequests {
				t.Errorf("refresh by hand: %d, want 200 or 429", code)
			}
		})
	}
	wg.Wait()
	if n := w.feed.hits - before; n != links {
		t.Errorf("%d links were loaded %d times, want once each", links, n)
	}
}

// A refresh by hand that gets no place says so and asks to come back; the link has no failure for it.
func TestARefreshWithoutAPlaceIsAskedToComeBack(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("cal_p6_busy")
	w.createFeedCalendar(w.alice, calID, "Feed", "")
	if rec := w.subscribe(w.alice, map[string]any{"calendar_id": calID, "url": w.link}); rec.Code != http.StatusCreated {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body)
	}
	if _, err := w.raw().ExecContext(w.ctx, `UPDATE calendar_subscriptions SET checked_at = NULL`); err != nil {
		t.Fatal(err)
	}
	api.SetStoreForTest(w.srv, busyStore{w.st})
	path := "/api/calendars/" + calID + "/refresh"
	rec := e2eeReq(t, w.srv, w.alice.sess, "POST", path, nil, w.alice.proof("POST", path))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "60" || !strings.Contains(rec.Body.String(), `"unavailable"`) ||
		!strings.Contains(rec.Body.String(), feed.ErrBusy.Error()) {
		t.Errorf("%d %v %s, want 503 with Retry-After", rec.Code, rec.Header(), rec.Body)
	}
	if sub, err := w.st.Calendars().GetSubscription(w.ctx, calID); err != nil || sub.Failures != 0 || sub.Error != "" {
		t.Errorf("recorded %+v %v, want no failure", sub, err)
	}
	if claim, err := w.st.Calendars().ClaimSubscriptionCheck(w.ctx, calID, time.Now().Add(time.Minute), time.Now().Add(time.Second)); err != nil || claim == "" {
		t.Errorf("the next try: %q %v, want the claim released", claim, err)
	}
}

// busyStore answers for the last question before a fetch as if there had been no place.
type busyStore struct{ store.Store }

type busyCalendars struct{ store.CalendarStore }

func (s busyStore) Calendars() store.CalendarStore { return busyCalendars{s.Store.Calendars()} }

func (busyCalendars) SubscriptionPaused(context.Context, string) (bool, error) {
	return false, feed.ErrBusy
}

// A write that waits too long for another one of its organisation, as a large calendar's first load can be, is
// answered 503 and stores nothing; sent again as it was, it is stored.
func TestASaveDuringALongWriteCanBeRepeated(t *testing.T) {
	w := newP6World(t)
	if w.db.Driver == "sqlite" {
		t.Skip("PostgreSQL only: hosted servers have a limit on the wait")
	}
	calID := api.CalendarIDForTest("cal_long_write")
	w.createFeedCalendar(w.alice, calID, "Mine", "")
	path := objectPath(calID, "e1")
	body := map[string]any{"skeleton": e2eeV2Skel("e1"), "sealed": e2eeMustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase,
		Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("mine")})}
	save := func() *httptest.ResponseRecorder {
		h := w.alice.proof("PUT", path)
		h["If-None-Match"] = "*"
		return e2eeReq(t, w.srv, w.alice.sess, "PUT", path, body, h)
	}
	hold, err := w.raw().BeginTx(w.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback()
	if _, err := hold.ExecContext(w.ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "calendar-total:"+string(w.env.org)); err != nil {
		t.Fatal(err)
	}
	if rec := save(); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), `"unavailable"`) {
		t.Errorf("during the other write: %d %s", rec.Code, rec.Body)
	}
	if n := len(w.objects(calID)); n != 0 {
		t.Errorf("%d entries after a 503", n)
	}
	if err := hold.Rollback(); err != nil {
		t.Fatal(err)
	}
	if rec := save(); rec.Code != http.StatusCreated {
		t.Errorf("again: %d %s", rec.Code, rec.Body)
	}
}

// A refresh that waits too long for another write of its organisation stores nothing and is no failure of the
// link: by hand it is answered 503, and the loop comes again with its next run.
func TestARefreshDuringALongWriteIsNoFailure(t *testing.T) {
	w := newP6World(t)
	if w.db.Driver == "sqlite" {
		t.Skip("PostgreSQL only: hosted servers have a limit on the wait")
	}
	calID := api.CalendarIDForTest("cal_feed_long_write")
	w.createFeedCalendar(w.alice, calID, "Feed", "")
	w.entries("one")
	if rec := w.subscribe(w.alice, map[string]any{"calendar_id": calID, "url": w.link}); rec.Code != http.StatusCreated {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body)
	}
	w.entries("two")
	if _, err := w.raw().ExecContext(w.ctx, `UPDATE calendar_subscriptions SET checked_at = NULL, next_check_at = '2026-01-01'`); err != nil {
		t.Fatal(err)
	}
	hold, err := w.raw().BeginTx(w.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback()
	if _, err := hold.ExecContext(w.ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "calendar-total:"+string(w.env.org)); err != nil {
		t.Fatal(err)
	}
	path := "/api/calendars/" + calID + "/refresh"
	if rec := e2eeReq(t, w.srv, w.alice.sess, "POST", path, nil, w.alice.proof("POST", path)); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "60" {
		t.Errorf("by hand during the other write: %d %v %s, want 503", rec.Code, rec.Header(), rec.Body)
	}
	if sub, err := w.st.Calendars().GetSubscription(w.ctx, calID); err != nil || sub.Failures != 0 || sub.Error != "" || sub.CheckedAt == nil {
		t.Errorf("recorded %+v %v, want no failure", sub, err)
	}
	if err := hold.Rollback(); err != nil {
		t.Fatal(err)
	}
	before, _ := w.byUID(calID)
	w.srv.RefreshDueSubscriptions(w.ctx)
	after, _ := w.byUID(calID)
	if before["e-0"].ETag == after["e-0"].ETag {
		t.Error("the loop's next run didn't store the change")
	}
}
