package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// linked is a hosted server on which alice subscribed calID to w.link, whose next check is due.
func linked(t *testing.T) (w *p6World, calID string) {
	w = newP6World(t)
	calID = api.CalendarIDForTest("cal_p6_link")
	w.createFeedCalendar(w.alice, calID, "Feed", "")
	w.entries("old")
	if rec := w.subscribe(w.alice, map[string]any{"calendar_id": calID, "url": w.link}); rec.Code != http.StatusCreated {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body)
	}
	w.dueNow(calID)
	return w, calID
}

func (w *p6World) dueNow(calID string) {
	w.t.Helper()
	if _, err := w.raw().ExecContext(w.ctx, `UPDATE calendar_subscriptions SET checked_at = NULL, next_check_at = '2026-01-01' WHERE calendar_id = '`+calID+`'`); err != nil {
		w.t.Fatal(err)
	}
}

// tryLinksAgain forgets how many links alice tried.
func (w *p6World) tryLinksAgain() {
	w.t.Helper()
	if w.db.Driver == "sqlite" {
		api.ForgetAttemptsForTest(w.srv)
	} else if _, err := w.raw().ExecContext(w.ctx, `DELETE FROM security_windows`); err != nil {
		w.t.Fatal(err)
	}
}

func (w *p6World) changeLink(calID, link string) *httptest.ResponseRecorder {
	path := "/api/subscriptions/" + calID
	return e2eeReq(w.t, w.srv, w.alice.sess, "PATCH", path, map[string]any{"url": link}, w.alice.proof("PATCH", path))
}

func (w *p6World) refreshByHand(calID string) *httptest.ResponseRecorder {
	path := "/api/calendars/" + calID + "/refresh"
	return e2eeReq(w.t, w.srv, w.alice.sess, "POST", path, nil, w.alice.proof("POST", path))
}

func (w *p6World) subscription(calID string) *store.Subscription {
	w.t.Helper()
	sub, err := w.st.Calendars().GetSubscription(w.ctx, calID)
	if err != nil {
		w.t.Fatal(err)
	}
	return sub
}

// free reports whether nobody holds calID's claim.
func (w *p6World) free(calID string) bool {
	w.t.Helper()
	claim, err := w.st.Calendars().ClaimSubscription(w.ctx, calID, time.Now())
	if err != nil {
		w.t.Fatal(err)
	}
	if claim != "" {
		if err := w.st.Calendars().ReleaseSubscription(w.ctx, calID, claim); err != nil {
			w.t.Fatal(err)
		}
	}
	return claim != ""
}

func comeBack(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusServiceUnavailable && rec.Header().Get("Retry-After") == "60" && strings.Contains(rec.Body.String(), `"unavailable"`)
}

// Whichever is first, a check of the old link and a change of the link never run together: a check that ends
// last would store the old link's events and validators under the new link.
func TestALinkChangeAndACheckExcludeEachOther(t *testing.T) {
	for _, byHand := range []bool{true, false} {
		w, calID := linked(t)
		before := w.subscription(calID)
		w.feed.served = func() {
			w.feed.served = nil
			if rec := w.changeLink(calID, w.link+"&new=1"); !comeBack(rec) {
				t.Errorf("a new link during a check: %d %v %s, want 503", rec.Code, rec.Header(), rec.Body)
			}
		}
		if byHand {
			if rec := w.refreshByHand(calID); rec.Code != http.StatusOK {
				t.Errorf("refresh: %d %s", rec.Code, rec.Body)
			}
		} else {
			w.srv.RefreshDueSubscriptions(w.ctx)
		}
		if got := w.subscription(calID); got.URLSealed != before.URLSealed || got.CheckedAt == nil {
			t.Errorf("after the check: %+v, want the old link, checked", got)
		}

		w.dueNow(calID)
		w.entries("new")
		hits := w.feed.hits
		w.feed.served = func() {
			w.feed.served = nil
			w.srv.RefreshDueSubscriptions(w.ctx)
			if rec := w.refreshByHand(calID); rec.Code != http.StatusTooManyRequests {
				t.Errorf("refresh while a new link loads: %d %s, want 429", rec.Code, rec.Body)
			}
			if rec := w.changeLink(calID, w.link+"&new=2"); !comeBack(rec) {
				t.Errorf("a second new link: %d %s, want 503", rec.Code, rec.Body)
			}
		}
		if rec := w.changeLink(calID, w.link+"&new=1"); rec.Code != http.StatusOK {
			t.Errorf("a new link: %d %s", rec.Code, rec.Body)
		}
		if n := w.feed.hits - hits; n != 1 {
			t.Errorf("%d fetches, want one", n)
		}
		if got := w.subscription(calID); got.URLSealed == before.URLSealed || got.ETag != w.feed.etag || !w.free(calID) {
			t.Errorf("after the change: %+v, free %v", got, w.free(calID))
		}
	}
}

// A link that doesn't load leaves the old one as it was, free for its next check.
func TestALinkThatFailsEndsItsClaim(t *testing.T) {
	w, calID := linked(t)
	before := w.subscription(calID)
	w.feed.set("", http.StatusNotFound)
	if rec := w.changeLink(calID, w.link+"&new=1"); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("%d %s, want 422", rec.Code, rec.Body)
	}
	if got := w.subscription(calID); got.URLSealed != before.URLSealed || got.ETag != before.ETag || !w.free(calID) {
		t.Errorf("%+v, free %v; want it as it was, and free", got, w.free(calID))
	}
}

// failing is a store whose next call named by at fails with err.
type failing struct {
	store.Store
	at     string
	err    error
	before func(at string)
}

type failingCalendars struct {
	store.CalendarStore
	s *failing
}

func (s *failing) Calendars() store.CalendarStore { return failingCalendars{s.Store.Calendars(), s} }

func (s *failing) call(at string) error {
	if s.before != nil {
		s.before(at)
	}
	if at != s.at {
		return nil
	}
	s.at = ""
	return s.err
}

func (c failingCalendars) AttachSubscription(ctx context.Context, org store.OrgID, owner, id string, sub *store.Subscription, most int) error {
	if err := c.s.call("attach"); err != nil {
		return err
	}
	return c.CalendarStore.AttachSubscription(ctx, org, owner, id, sub, most)
}

func (c failingCalendars) ClaimSubscription(ctx context.Context, id string, now time.Time) (store.Claim, error) {
	if err := c.s.call("claim"); err != nil {
		return "", err
	}
	return c.CalendarStore.ClaimSubscription(ctx, id, now)
}

func (c failingCalendars) ClaimSubscriptionCheck(ctx context.Context, id string, now, notAfter time.Time) (store.Claim, error) {
	if err := c.s.call("claim"); err != nil {
		return "", err
	}
	return c.CalendarStore.ClaimSubscriptionCheck(ctx, id, now, notAfter)
}

func (c failingCalendars) ReplaceSealedSubscription(ctx context.Context, owner, id string, f store.SealedFeed, lim store.OwnerLimits) error {
	if err := c.s.call("events"); err != nil {
		return err
	}
	return c.CalendarStore.ReplaceSealedSubscription(ctx, owner, id, f, lim)
}

func (c failingCalendars) ReplaceSubscriptionObjects(ctx context.Context, owner, id string, objs []*store.CalendarObject, lim store.OwnerLimits, claim store.Claim, link *store.Subscription) error {
	if err := c.s.call("events"); err != nil {
		return err
	}
	return c.CalendarStore.ReplaceSubscriptionObjects(ctx, owner, id, objs, lim, claim, link)
}

func (c failingCalendars) RecordSubscriptionCheck(ctx context.Context, sub *store.Subscription) error {
	if err := c.s.call("record"); err != nil {
		return err
	}
	return c.CalendarStore.RecordSubscriptionCheck(ctx, sub)
}

// Wherever a request about an outside calendar waits too long for another write, it is answered 503 and may
// come again; any other failure of the store is a 500, and never a 200 for an outcome that isn't on record.
// No claim stays behind, and a link that wasn't changed keeps its own events and validators.
func TestALinkRequestSaysWhenItWasNotStored(t *testing.T) {
	w, calID := linked(t)
	second := api.CalendarIDForTest("cal_p6_link_2")
	w.createFeedCalendar(w.alice, second, "Second", "")
	f := &failing{Store: w.st}
	api.SetStoreForTest(w.srv, f)
	change := func() *httptest.ResponseRecorder { return w.changeLink(calID, w.link+"&new=1") }
	refresh := func() *httptest.ResponseRecorder { return w.refreshByHand(calID) }
	create := func() *httptest.ResponseRecorder {
		return w.subscribe(w.alice, map[string]any{"calendar_id": second, "url": w.link})
	}
	for _, c := range []struct {
		what, at string
		do       func() *httptest.ResponseRecorder
	}{
		{"refresh", "claim", refresh},
		{"refresh", "events", refresh},
		{"refresh", "record", refresh},
		{"change", "claim", change},
		{"change", "events", change},
		{"create", "attach", create},
		{"create", "events", create},
	} {
		for _, long := range []bool{true, false} {
			w.dueNow(calID)
			w.entries(c.what, c.at, map[bool]string{true: "long", false: "refused"}[long])
			sub, events := w.subscription(calID), w.objects(calID)
			f.at, f.err = c.at, errors.New("refused")
			if long {
				f.err = &pgconn.PgError{Code: "55P03"}
			}
			rec := c.do()
			// The link's own failure is what a refresh shows: its events were not stored, and that is on record.
			want := http.StatusInternalServerError
			if c.what == "refresh" && c.at == "events" {
				want = http.StatusOK
			}
			if long && !comeBack(rec) || !long && rec.Code != want {
				t.Errorf("%s, %s, lock time-out %v: %d %v %s", c.what, c.at, long, rec.Code, rec.Header(), rec.Body)
			}
			if f.at != "" {
				t.Errorf("%s, %s: never asked", c.what, c.at)
			}
			if c.what != "refresh" && (!reflect.DeepEqual(w.subscription(calID), sub) || !reflect.DeepEqual(w.objects(calID), events)) {
				t.Errorf("%s, %s, lock time-out %v: the calendar changed", c.what, c.at, long)
			}
			if _, err := w.st.Calendars().GetSubscription(w.ctx, second); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("%s, %s, lock time-out %v: a half-made subscription is left: %v", c.what, c.at, long, err)
			}
			if !w.free(calID) {
				t.Errorf("%s, %s, lock time-out %v: still claimed", c.what, c.at, long)
			}
			w.tryLinksAgain()
		}
	}
	for _, do := range []func() *httptest.ResponseRecorder{change, create} {
		if rec := do(); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Errorf("again: %d %s", rec.Code, rec.Body)
		}
	}
}

// A request may outlast its claim. If another server has claimed the subscription by then, the request stores
// nothing more, is answered 503 and leaves the other's claim and subscription alone.
func TestALinkRequestThatLostItsClaim(t *testing.T) {
	for _, c := range []struct{ what, at string }{
		{"refresh", "fetch"}, {"refresh", "events"}, {"refresh", "record"},
		{"change", "fetch"}, {"change", "events"},
		{"create", "fetch"}, {"create", "events"},
	} {
		t.Run(c.what+" "+c.at, func(t *testing.T) {
			w, calID := linked(t)
			do := map[string]func() *httptest.ResponseRecorder{
				"refresh": func() *httptest.ResponseRecorder { return w.refreshByHand(calID) },
				"change":  func() *httptest.ResponseRecorder { return w.changeLink(calID, w.link+"&new=1") },
				"create": func() *httptest.ResponseRecorder {
					return w.subscribe(w.alice, map[string]any{"calendar_id": calID, "url": w.link})
				},
			}[c.what]
			if c.what == "create" {
				calID = api.CalendarIDForTest("cal_p6_lost")
				w.createFeedCalendar(w.alice, calID, "Lost", "")
			}
			w.entries("new")
			var sub *store.Subscription
			var events any
			takeOver := func(at string) {
				if at != c.at || sub != nil {
					return
				}
				claim, err := w.st.Calendars().ClaimSubscription(w.ctx, calID, time.Now().Add(store.SubscriptionClaim+time.Second))
				if err != nil || claim == "" {
					t.Errorf("the other server: %q %v", claim, err)
				}
				sub, events = w.subscription(calID), w.objects(calID)
			}
			api.SetStoreForTest(w.srv, &failing{Store: w.st, before: takeOver})
			w.feed.served = func() { takeOver("fetch") }
			if rec := do(); !comeBack(rec) {
				t.Errorf("%d %v %s, want 503", rec.Code, rec.Header(), rec.Body)
			}
			if sub == nil {
				t.Fatal("never got there")
			}
			if after := w.subscription(calID); !reflect.DeepEqual(after, sub) || !reflect.DeepEqual(any(w.objects(calID)), events) {
				t.Errorf("stored %+v, had %+v", after, sub)
			}
			if w.free(calID) {
				t.Error("the other server's claim is gone")
			}
		})
	}
}

// Until a new subscription has its first events nobody else loads it or changes its link: the first events
// would come over the new link's.
func TestANewSubscriptionIsClaimedUntilItsEventsAreStored(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("cal_p6_first")
	w.createFeedCalendar(w.alice, calID, "Feed", "")
	var free []bool
	f := &failing{Store: w.st, before: func(at string) {
		if at == "events" {
			free = append(free, w.free(calID))
		}
	}}
	api.SetStoreForTest(w.srv, f)
	w.feed.served = func() { free = append(free, w.free(calID)) }
	if rec := w.subscribe(w.alice, map[string]any{"calendar_id": calID, "url": w.link}); rec.Code != http.StatusCreated {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body)
	}
	if !slices.Equal(free, []bool{false, false}) || !w.free(calID) {
		t.Errorf("free while it was loaded and stored: %v, after: %v", free, w.free(calID))
	}
}

// Two requests to subscribe one calendar, on two servers, load a link once: the second is refused before it
// loads anything. If the first fails, the calendar can be subscribed again.
func TestTwoServersSubscribeACalendarOnce(t *testing.T) {
	w := newP6World(t)
	other := w.otherServer()
	calID := api.CalendarIDForTest("cal_p6_twice")
	w.createFeedCalendar(w.alice, calID, "Feed", "")
	for _, c := range []struct{ status, want int }{
		{http.StatusNotFound, http.StatusUnprocessableEntity},
		{http.StatusOK, http.StatusCreated},
	} {
		w.feed.set("MARKER-FEED-TWICE", c.status)
		hits := w.feed.hits
		w.feed.served = func() {
			w.feed.served = nil
			rec := e2eeReq(t, other, w.alice.sess, "POST", "/api/subscriptions", map[string]any{"calendar_id": calID, "url": w.link + "&other=1"}, w.alice.proof("POST", "/api/subscriptions"))
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "No such calendar") {
				t.Errorf("the second: %d %s, want 404", rec.Code, rec.Body)
			}
		}
		if rec := w.subscribe(w.alice, map[string]any{"calendar_id": calID, "url": w.link}); rec.Code != c.want {
			t.Errorf("the first: %d %s, want %d", rec.Code, rec.Body, c.want)
		}
		if n := w.feed.hits - hits; n != 1 {
			t.Errorf("%d fetches, want one", n)
		}
	}
	if len(w.objects(calID)) == 0 {
		t.Error("no events")
	}
}

// A new link with the same content is stored, and nothing in the calendar changes.
func TestANewLinkWithTheSameContent(t *testing.T) {
	w, calID := linked(t)
	was, events := w.subscription(calID), w.objects(calID)
	_, seq, _, err := w.st.E2EE().ChangesSincePaged(w.ctx, w.env.org, calID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if rec := w.changeLink(calID, w.link+"&new=1"); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if got := w.subscription(calID); got.URLSealed == was.URLSealed || got.CheckedAt == nil || !w.free(calID) {
		t.Errorf("%+v, free %v; want the new link, checked and free", got, w.free(calID))
	}
	changes, _, _, err := w.st.E2EE().ChangesSincePaged(w.ctx, w.env.org, calID, seq, 1000)
	if err != nil || len(changes) != 0 || !reflect.DeepEqual(w.objects(calID), events) {
		t.Errorf("%d changes %v, want none", len(changes), err)
	}
}
