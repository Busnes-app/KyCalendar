package api_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// midWriteCalendars runs meanwhile before the store's call named at.
type midWriteCalendars struct {
	store.Store
	at        string
	meanwhile func()
}

func (s *midWriteCalendars) Calendars() store.CalendarStore {
	return midWriteSubscriptions{s.Store.Calendars(), s}
}

func (s *midWriteCalendars) run(at string) {
	if f := s.meanwhile; f != nil && at == s.at {
		s.meanwhile = nil
		f()
	}
}

type midWriteSubscriptions struct {
	store.CalendarStore
	s *midWriteCalendars
}

func (c midWriteSubscriptions) AttachSubscription(ctx context.Context, org store.OrgID, owner, id string, sub *store.Subscription, most int) error {
	c.s.run("attach")
	return c.CalendarStore.AttachSubscription(ctx, org, owner, id, sub, most)
}

func (c midWriteSubscriptions) GetSubscription(ctx context.Context, id string) (*store.Subscription, error) {
	c.s.run("read")
	return c.CalendarStore.GetSubscription(ctx, id)
}

func (c midWriteSubscriptions) SetSubscriptionSource(ctx context.Context, owner, id, sealed, host string) error {
	c.s.run("source")
	return c.CalendarStore.SetSubscriptionSource(ctx, owner, id, sealed, host)
}

func (c midWriteSubscriptions) ReplaceSealedSubscription(ctx context.Context, owner, id string, objs []*store.CalendarObject, lim store.OwnerLimits, worker store.WorkerWrap, mark string) error {
	c.s.run("events")
	err := c.CalendarStore.ReplaceSealedSubscription(ctx, owner, id, objs, lim, worker, mark)
	c.s.run("after the events")
	return err
}

func (c midWriteSubscriptions) RecordSubscriptionCheck(ctx context.Context, sub *store.Subscription) error {
	c.s.run("outcome")
	return c.CalendarStore.RecordSubscriptionCheck(ctx, sub)
}

func (c midWriteSubscriptions) DeleteOwnedCalendar(ctx context.Context, owner, id string) error {
	c.s.run("delete")
	return c.CalendarStore.DeleteOwnedCalendar(ctx, owner, id)
}

// heirs is a group of org with only heir in it, who gets the calendars it has when their owner is erased.
func heirs(t *testing.T, st store.Store, org store.OrgID, heir string) {
	t.Helper()
	if err := st.Groups().CreateGroup(t.Context(), &store.Group{ID: "grp-heirs", DisplayName: "Heirs", OrgID: org}); err != nil {
		t.Fatal(err)
	}
	if err := st.Org(org).AddGroupMember(t.Context(), "grp-heirs", heir); err != nil {
		t.Fatal(err)
	}
}

// handOver makes calID heir's: by its owner's erasure, or as if another way did, with the owner still there.
func handOver(t *testing.T, db *sql.DB, st store.Store, calID, owner, heir string, erased bool) {
	t.Helper()
	q := `UPDATE calendars SET owner_id = '` + heir + `' WHERE id = '` + calID + `'`
	if erased {
		q = `INSERT INTO calendar_grants (calendar_id, group_id, role, org_id) VALUES ('` + calID + `', 'grp-heirs', 'reader', 'org-a')`
	}
	if _, err := db.ExecContext(t.Context(), q); err != nil {
		t.Error(err)
	}
	if erased {
		if err := st.Users().DeleteUser(t.Context(), owner); err != nil {
			t.Error(err)
		}
	}
	if cal, err := st.Calendars().GetCalendarByID(t.Context(), calID); err != nil || cal.OwnerID != heir {
		t.Errorf("the calendar wasn't handed over: %v", err)
	}
}

var handOvers = map[string]bool{"the owner erased": true, "another owner": false}

// An event with guests is its organizer's: once the calendar is somebody else's, neither the event nor a
// message about it is stored.
func TestGuestsOfAFormerOwner(t *testing.T) {
	for name, erased := range handOvers {
		for _, what := range []string{"a new event", "a change"} {
			t.Run(name+" during "+what, func(t *testing.T) {
				w := newGuestWorld(t)
				heirs(t, w.st, p5Org, w.bob.user.ID)
				guests, etag, seq := []string{"dave@example.com"}, "", 0
				if what == "a change" {
					ev := w.event(0, guests)
					etag, seq = w.ok(w.alice.putGuests(w.path(), "", w.save(ev, []map[string]any{w.message(w.alice, guests[0], w.dave, "REQUEST", ev, 0)}))), 1
				}
				ev := w.event(seq, guests)
				body := w.save(ev, []map[string]any{w.message(w.alice, guests[0], w.dave, "REQUEST", ev, seq)})
				before, queued := w.stored(), 0
				mid := &midWriteStore{Store: w.st, meanwhile: func() {
					handOver(t, w.db(), w.st, w.cal, w.alice.user.ID, w.bob.user.ID, erased)
					queued = len(w.due())
				}}
				api.SetStoreForTest(w.srv, mid)
				wantCode(t, what, w.alice.putGuests(w.path(), etag, body), http.StatusNotFound, "not_found")
				if mid.meanwhile != nil {
					t.Fatal("the write never reached the store")
				}
				if after := w.stored(); !reflect.DeepEqual(after, before) {
					t.Errorf("the event is %+v, was %+v", after, before)
				}
				if n := len(w.due()); n != queued {
					t.Errorf("%d messages wait, want %d", n, queued)
				}
			})
		}
	}
}

// Sharing with a new group, first roster record and grant in one, is asked again in the write too.
func TestGroupBootstrapByAFormerOwner(t *testing.T) {
	const group = "g_former"
	for name, erased := range handOvers {
		t.Run(name, func(t *testing.T) {
			w := newP6World(t)
			w.env.cfg.Tenancy.Sharing = true
			heirs(t, w.st, w.env.org, w.bob.user.ID)
			calID := api.CalendarIDForTest("cal_former_group")
			gen, err := contentkey.PlanOrgRootGenesis(w.adm.dev, w.dir[w.adm.user.ID].Bundles, "confirm", 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			if res := w.adm.postOrgRoot(gen); res.StatusCode != http.StatusCreated {
				t.Fatalf("org root: %d", res.StatusCode)
			}
			w.createFeedCalendar(w.alice, calID, "Mine", "")
			if err := w.st.Groups().CreateGroup(w.ctx, &store.Group{ID: group, DisplayName: "Team", OrgID: w.env.org}); err != nil {
				t.Fatal(err)
			}
			bundle, _ := w.dir[w.bob.user.ID].Bundles.Head()
			roster, grant, err := contentkey.PlanBootstrapGroupGrant(contentkey.BootstrapGroupGrantIn{Dev: w.alice.dev, CalendarID: calID, Owner: w.alice.user.ID,
				Root: w.alice.fetchOrgRoot(w.dir), Dir: w.dir, GroupID: group, FirstMember: w.bob.user.ID, FirstMemberBundle: bundle, Role: "editor"})
			if err != nil {
				t.Fatal(err)
			}
			mid := &midWriteStore{Store: w.st, meanwhile: func() {
				handOver(t, w.raw(), w.st, calID, w.alice.user.ID, w.bob.user.ID, erased)
			}}
			api.SetStoreForTest(w.srv, mid)
			path := "/api/e2ee/v1/calendars/" + calID + "/bootstrap-group-grant"
			rec := e2eeReq(t, w.srv, w.alice.sess, "POST", path, map[string]any{"group_id": group, "roster_record": roster.Encode(), "grant_record": grant.Encode()}, w.alice.proof("POST", path))
			wantCode(t, "bootstrap", rec, http.StatusNotFound, "not_found")
			if mid.meanwhile != nil {
				t.Fatal("the write never reached the store")
			}
			if seq, _, err := w.st.E2EE().ChainHead(w.ctx, w.env.org, "roster", group); err != nil || seq != 0 {
				t.Errorf("the roster has %d records, %v", seq, err)
			}
			grants, err := w.st.Calendars().ListGrants(w.ctx, calID)
			for _, g := range grants {
				if g.GroupID == group {
					t.Errorf("stored: %+v", g)
				}
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
}

// An outside calendar is changed for the owner who asked, or whom a refresh read. Once it is somebody
// else's, a request says there is none, and nothing of it is stored: the new owner's next check is due.
func TestSubscriptionOfAFormerOwner(t *testing.T) {
	w := newP6World(t)
	heirs(t, w.st, w.env.org, w.bob.user.ID)
	mid := &midWriteCalendars{Store: w.st}
	api.SetStoreForTest(w.srv, mid)
	cals, n := w.st.Calendars(), 0
	for name, erased := range handOvers {
		// begin is a new person's calendar, handed over at the given moment.
		begin := func(t *testing.T, at string, subscribed bool) (*p4Client, string) {
			t.Helper()
			n++
			w.feed.set(fmt.Sprint("before ", n), http.StatusOK)
			carol := w.env.enrollHosted(isolationUser(t, w.st, fmt.Sprint("carol", n), "user", w.env.org))
			w.dir = carol.fetchDir(carol, w.bob)
			calID := api.CalendarIDForTest(fmt.Sprint("former ", n))
			w.createFeedCalendar(carol, calID, "Feed", "")
			if subscribed {
				if rec := w.subscribe(carol, map[string]any{"calendar_id": calID, "url": w.link}); rec.Code != http.StatusCreated {
					t.Fatalf("subscribe: %d %s", rec.Code, rec.Body)
				}
				w.feed.set(fmt.Sprint("after ", n), http.StatusOK) // the same content would write nothing
			}
			t.Cleanup(func() { mid.meanwhile, w.feed.served = nil, nil })
			do := func() { handOver(t, w.raw(), w.st, calID, carol.user.ID, w.bob.user.ID, erased) }
			if at == "fetch" {
				w.feed.served = func() { w.feed.served = nil; do() }
			} else {
				mid.at, mid.meanwhile = at, do
			}
			return carol, calID
		}
		read := func(t *testing.T, calID string) (*store.Subscription, map[string]*store.CalendarObject) {
			t.Helper()
			sub, err := cals.GetSubscription(w.ctx, calID)
			if err != nil {
				t.Fatal(err)
			}
			sub.OwnerID, sub.CheckedAt = "", nil // the owner is checked by handOver; a request claims its minute first
			return sub, w.objects(calID)
		}
		reached := func(t *testing.T) {
			t.Helper()
			if mid.meanwhile != nil || w.feed.served != nil {
				t.Fatal("the request never got there")
			}
		}

		for _, at := range []string{"fetch", "attach", "events"} {
			t.Run(name+"/subscribe/"+at, func(t *testing.T) {
				carol, calID := begin(t, at, false)
				rec := w.subscribe(carol, map[string]any{"calendar_id": calID, "url": w.link})
				reached(t)
				if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "No such calendar") {
					t.Errorf("%d %s, want 404", rec.Code, rec.Body)
				}
				if got := len(w.objects(calID)); got != 0 {
					t.Errorf("%d events stored", got)
				}
				// Subscribed before the hand-over, it came with the calendar.
				if _, err := cals.GetSubscription(w.ctx, calID); errors.Is(err, store.ErrNotFound) != (at != "events") {
					t.Errorf("the subscription: %v", err)
				}
			})
		}
		for _, at := range []string{"fetch", "source", "events", "after the events", "outcome"} {
			t.Run(name+"/new link/"+at, func(t *testing.T) {
				carol, calID := begin(t, at, true)
				was, events := read(t, calID)
				rec := e2eeReq(t, w.srv, carol.sess, "PATCH", "/api/subscriptions/"+calID, map[string]any{"url": w.link + "2"}, carol.proof("PATCH", "/api/subscriptions/"+calID))
				reached(t)
				if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "No such subscription") {
					t.Errorf("%d %s, want 404", rec.Code, rec.Body)
				}
				sub, now := read(t, calID)
				if same := reflect.DeepEqual(now, events); same != (at != "after the events" && at != "outcome") {
					t.Errorf("the events stayed: %t", same)
				}
				if same := sub.URLSealed == was.URLSealed; same != (at != "outcome") {
					t.Errorf("the link stayed: %t", same)
				}
			})
		}
		t.Run(name+"/unsubscribe", func(t *testing.T) {
			carol, calID := begin(t, "delete", true)
			was, events := read(t, calID)
			rec := e2eeReq(t, w.srv, carol.sess, "DELETE", "/api/subscriptions/"+calID, nil, carol.proof("DELETE", "/api/subscriptions/"+calID))
			reached(t)
			if rec.Code != http.StatusNotFound {
				t.Errorf("%d %s, want 404", rec.Code, rec.Body)
			}
			if sub, now := read(t, calID); !reflect.DeepEqual(sub, was) || !reflect.DeepEqual(now, events) {
				t.Error("the new owner's calendar changed")
			}
		})
		for _, how := range []string{"refresh", "the server's refresh"} {
			for _, at := range []string{"read", "fetch", "events"} {
				t.Run(name+"/"+how+"/"+at, func(t *testing.T) {
					carol, calID := begin(t, at, true)
					if _, err := w.raw().ExecContext(w.ctx, `UPDATE calendar_subscriptions SET checked_at = NULL, next_check_at = '2020-01-01 00:00:00' WHERE calendar_id = '`+calID+`'`); err != nil {
						t.Fatal(err)
					}
					was, events := read(t, calID)
					if how == "refresh" {
						rec := e2eeReq(t, w.srv, carol.sess, "POST", "/api/calendars/"+calID+"/refresh", nil, carol.proof("POST", "/api/calendars/"+calID+"/refresh"))
						if rec.Code != http.StatusNotFound {
							t.Errorf("%d %s, want 404", rec.Code, rec.Body)
						}
					} else {
						w.srv.RefreshDueSubscriptions(w.ctx)
					}
					reached(t)
					if sub, now := read(t, calID); !reflect.DeepEqual(sub, was) || !reflect.DeepEqual(now, events) {
						t.Errorf("the refresh stored something for the former owner: %+v, was %+v", sub, was)
					}
					w.srv.RefreshDueSubscriptions(w.ctx)
					if sub, now := read(t, calID); sub.Error != "" || !sub.NextCheckAt.After(time.Now()) || reflect.DeepEqual(now, events) {
						t.Errorf("the new owner's check: %+v", sub)
					}
				})
			}
		}
	}
}

// A write that begins while an erasure is under way waits for it, and is then refused by it: on
// PostgreSQL other replicas write at the same time.
func TestWritesWaitForAnErasure(t *testing.T) {
	w := newP6World(t)
	if w.db.Driver == "sqlite" {
		t.Skip("PostgreSQL only: SQLite has one writer")
	}
	heirs(t, w.st, w.env.org, w.bob.user.ID)
	mid, cals := &midWriteStore{Store: w.st}, &midWriteCalendars{Store: w.st}
	for i, c := range []struct {
		what, at   string
		subscribed bool
		do         func(*p4Client, string) int
	}{
		{what: "an entry", do: func(c *p4Client, calID string) int {
			path := objectPath(calID, "e1")
			h := c.proof("PUT", path)
			h["If-None-Match"] = "*"
			return e2eeReq(t, w.srv, c.sess, "PUT", path, map[string]any{"skeleton": e2eeV2Skel("e1"), "sealed": e2eeMustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase,
				Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("theirs")})}, h).Code
		}},
		{what: "a name", do: func(c *p4Client, calID string) int {
			path := "/api/e2ee/v1/calendars/" + calID + "/metadata"
			return e2eeReq(t, w.srv, c.sess, "PUT", path, map[string]any{"sealed_metadata": e2eeTestMeta(t, string(w.env.org), calID, 1, "Theirs")}, c.proof("PUT", path)).Code
		}},
		{what: "a new subscription", at: "attach", do: func(c *p4Client, calID string) int {
			return w.subscribe(c, map[string]any{"calendar_id": calID, "url": w.link}).Code
		}},
		{what: "a new link", at: "source", subscribed: true, do: func(c *p4Client, calID string) int {
			return e2eeReq(t, w.srv, c.sess, "PATCH", "/api/subscriptions/"+calID, map[string]any{"url": w.link + "2"}, c.proof("PATCH", "/api/subscriptions/"+calID)).Code
		}},
		{what: "a feed's events", at: "events", subscribed: true, do: func(c *p4Client, calID string) int {
			return e2eeReq(t, w.srv, c.sess, "POST", "/api/calendars/"+calID+"/refresh", nil, c.proof("POST", "/api/calendars/"+calID+"/refresh")).Code
		}},
		{what: "an unsubscribe", at: "delete", subscribed: true, do: func(c *p4Client, calID string) int {
			return e2eeReq(t, w.srv, c.sess, "DELETE", "/api/subscriptions/"+calID, nil, c.proof("DELETE", "/api/subscriptions/"+calID)).Code
		}},
	} {
		t.Run(c.what, func(t *testing.T) {
			carol := w.env.enrollHosted(isolationUser(t, w.st, fmt.Sprint("carol", i), "user", w.env.org))
			w.dir = carol.fetchDir(carol, w.bob)
			calID := api.CalendarIDForTest(fmt.Sprint("erasure under way ", i))
			w.createFeedCalendar(carol, calID, "Feed", "")
			db := w.raw()
			run := func(q string) {
				t.Helper()
				if _, err := db.ExecContext(w.ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			run(`INSERT INTO calendar_grants (calendar_id, group_id, role, org_id) VALUES ('` + calID + `', 'grp-heirs', 'reader', 'org-a')`)
			if c.subscribed {
				w.feed.set("before", http.StatusOK)
				if rec := w.subscribe(carol, map[string]any{"calendar_id": calID, "url": w.link}); rec.Code != http.StatusCreated {
					t.Fatalf("subscribe: %d %s", rec.Code, rec.Body)
				}
				w.feed.set("after", http.StatusOK)
				run(`UPDATE calendar_subscriptions SET checked_at = NULL WHERE calendar_id = '` + calID + `'`)
			}
			was, events := w.stateOf(calID), w.objects(calID)

			// The erasure stops at the calendar's row, which this holds: it has the org's lock by then, and
			// has deleted the account.
			hold, err := db.BeginTx(w.ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer hold.Rollback()
			if _, err := hold.ExecContext(w.ctx, `SELECT 1 FROM calendars WHERE id = '`+calID+`' FOR UPDATE`); err != nil {
				t.Fatal(err)
			}
			waiting := func(want int) bool {
				for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
					var got int
					if err := db.QueryRowContext(w.ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&got); err != nil {
						t.Error(err)
						return false
					}
					if got >= want {
						return true
					}
				}
				return false
			}
			erased, code := make(chan error, 1), make(chan int, 1)
			begin := func() {
				go func() { erased <- w.st.Users().DeleteUser(w.ctx, carol.user.ID) }()
				if !waiting(1) {
					t.Error("the erasure doesn't wait for the calendar")
				}
			}
			if c.at == "" {
				mid.meanwhile = begin
				api.SetStoreForTest(w.srv, mid)
			} else {
				cals.at, cals.meanwhile = c.at, begin
				api.SetStoreForTest(w.srv, cals)
			}
			go func() { code <- c.do(carol, calID) }()
			if !waiting(2) {
				t.Error("the write doesn't wait for the erasure")
			}
			if err := hold.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := <-erased; err != nil {
				t.Fatalf("erase: %v", err)
			}
			if got := <-code; got != http.StatusNotFound {
				t.Errorf("%d, want 404", got)
			}
			if cal, err := w.st.Calendars().GetCalendarByID(w.ctx, calID); err != nil || cal.OwnerID != w.bob.user.ID {
				t.Fatalf("the calendar wasn't handed over: %v", err)
			}
			if now := w.stateOf(calID); now != was || !reflect.DeepEqual(w.objects(calID), events) {
				t.Errorf("stored: %q, was %q", now, was)
			}
		})
	}
}

// stateOf is what is stored of calID beside its events: the sealed name and the subscription's link.
func (w *p6World) stateOf(calID string) string {
	w.t.Helper()
	var name []byte
	var link sql.NullString
	if err := w.raw().QueryRowContext(w.ctx, `SELECT c.sealed_metadata, s.url_sealed FROM calendars c LEFT JOIN calendar_subscriptions s ON s.calendar_id = c.id WHERE c.id = '`+calID+`'`).Scan(&name, &link); err != nil {
		w.t.Fatal(err)
	}
	return string(name) + " " + link.String
}
