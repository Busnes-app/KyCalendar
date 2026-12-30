package api_test

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/feed"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// secret stands for the private part of a published link; it must never leave the server.
const secret = "Zx9secretPublishToken"

type subCalendar struct {
	ID           string `json:"id"`
	Role         string `json:"role"`
	Subscription *struct {
		Host        string  `json:"host"`
		RefreshedAt *string `json:"refreshed_at"`
		Error       string  `json:"error"`
	} `json:"subscription"`
}

// feedServer serves the M365 fixture at /cal.ics and 404 elsewhere, and makes srv's feed
// client trust it and reach its loopback address.
func feedServer(t *testing.T, srv *api.Server) *httptest.Server {
	t.Helper()
	body, err := os.ReadFile("../feed/testdata/m365.ics")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cal.ics" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(ts.Close)
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	api.SetFeedClientForTest(srv, feed.NewClient(func(netip.Addr) error { return nil }, pool))
	return ts
}

// captureLog collects the server log for the rest of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func TestSubscriptionLifecycle(t *testing.T) {
	logs := captureLog(t)
	w := newMCPWorld(t)
	ts := feedServer(t, w.srv)
	link := strings.Replace(ts.URL, "https://", "webcal://", 1) + "/cal.ics?token=" + secret

	rec := doJSON(t, w.srv, "POST", "/api/subscriptions", w.alice, map[string]string{"url": link, "name": "Work", "color": "#3366cc"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body.String())
	}
	var cal subCalendar
	if err := json.Unmarshal(rec.Body.Bytes(), &cal); err != nil || cal.Subscription == nil || cal.Subscription.Host != "127.0.0.1" || cal.Role != "owner" {
		t.Fatalf("created %s", rec.Body.String())
	}
	list := call(t, w.srv, "GET", "/api/calendars", "", w.alice)
	if !strings.Contains(list.Body.String(), `"subscription"`) {
		t.Fatalf("list lacks the subscription: %s", list.Body.String())
	}

	// The events are there and read-only.
	evs := eventsIn(t, w.srv, w.alice, cal.ID)
	if len(evs) == 0 {
		t.Fatal("no events mirrored")
	}
	var standup eventJSON
	for _, e := range evs {
		if e.Editable {
			t.Errorf("%s is editable", e.Title)
		}
		if e.Title == "Weekly standup" {
			standup = e
		}
	}
	if standup.UID == "" {
		t.Fatalf("no standup among %+v", evs)
	}

	// Every write path refuses: web, CalDAV and the agent.
	if r := call(t, w.srv, "POST", "/api/calendars/"+cal.ID+"/events", `{"title":"x","start":"2026-10-20T10:00:00Z","end":"2026-10-20T11:00:00Z"}`, w.alice); r.Code != http.StatusForbidden {
		t.Errorf("web create: %d", r.Code)
	}
	path := "/api/events/" + cal.ID + "/" + standup.UID
	if r := withIfMatch(t, w.srv, "PUT", path+"?scope=all", `{"title":"hijacked","start":"2026-10-19T09:00:00+02:00","end":"2026-10-19T09:15:00+02:00"}`, standup.ETag, w.alice); r.Code != http.StatusForbidden {
		t.Errorf("web update: %d %s", r.Code, r.Body.String())
	}
	if r := withIfMatch(t, w.srv, "DELETE", path, "", standup.ETag, w.alice); r.Code != http.StatusForbidden {
		t.Errorf("web delete: %d", r.Code)
	}

	// Refresh now is spaced a minute apart; it was just fetched.
	if r := call(t, w.srv, "POST", "/api/calendars/"+cal.ID+"/refresh", "", w.alice); r.Code != http.StatusTooManyRequests {
		t.Errorf("refresh right after subscribing: %d", r.Code)
	}
	// A new link must load before it replaces the old one.
	if r := doJSON(t, w.srv, "PATCH", "/api/subscriptions/"+cal.ID, w.alice, map[string]string{"url": ts.URL + "/unpublished.ics"}); r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body.String(), "no longer works") {
		t.Errorf("patch to a dead link: %d %s", r.Code, r.Body.String())
	}
	if after := eventsIn(t, w.srv, w.alice, cal.ID); len(after) != len(evs) {
		t.Errorf("a refused link changed the calendar: %d -> %d events", len(evs), len(after))
	}
	if r := doJSON(t, w.srv, "PATCH", "/api/subscriptions/"+cal.ID, w.alice, map[string]string{"url": ts.URL + "/cal.ics?token=new" + secret}); r.Code != http.StatusOK {
		t.Errorf("patch: %d %s", r.Code, r.Body.String())
	}
	// Subscription routes answer 404 for a calendar that is not a subscription.
	if r := call(t, w.srv, "POST", "/api/calendars/"+w.personal+"/refresh", "", w.alice); r.Code != http.StatusNotFound {
		t.Errorf("refresh on a plain calendar: %d", r.Code)
	}

	// The owner may still rename and delete it.
	if r := call(t, w.srv, "PATCH", "/api/calendars/"+cal.ID, `{"name":"Contoso"}`, w.alice); r.Code != http.StatusOK {
		t.Errorf("rename: %d", r.Code)
	}

	// The link's secret is in no response, audit row or log line.
	audit, _, err := w.st.Audit().ListAuditRecords(context.Background(), 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	auditJSON, _ := json.Marshal(audit)
	for where, text := range map[string]string{"create": rec.Body.String(), "list": call(t, w.srv, "GET", "/api/calendars", "", w.alice).Body.String(), "audit": string(auditJSON), "log": logs.String()} {
		if strings.Contains(text, secret) {
			t.Errorf("the link's secret leaked into the %s", where)
		}
	}
	if !strings.Contains(string(auditJSON), "subscription.create") || !strings.Contains(string(auditJSON), "subscription.url_change") {
		t.Errorf("audit lacks the subscription actions: %s", auditJSON)
	}

	if r := call(t, w.srv, "DELETE", "/api/calendars/"+cal.ID, "", w.alice); r.Code != http.StatusNoContent {
		t.Errorf("delete: %d", r.Code)
	}
	if _, err := w.st.Calendars().GetSubscription(context.Background(), cal.ID); err == nil {
		t.Error("the subscription outlived its calendar")
	}
}

func TestSubscriptionRefusesLocalAddresses(t *testing.T) {
	w := newMCPWorld(t)
	ts := feedServer(t, w.srv)
	// The production policy: the loopback listener is refused at dial time.
	api.SetFeedClientForTest(w.srv, feed.NewClient(feed.RefusePrivate, nil))
	r := doJSON(t, w.srv, "POST", "/api/subscriptions", w.alice, map[string]string{"url": ts.URL + "/cal.ics", "name": "Work"})
	if r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body.String(), "private or local") {
		t.Fatalf("loopback link: %d %s", r.Code, r.Body.String())
	}
	for _, bad := range []string{"http://example.com/cal.ics", "file:///etc/passwd", "not a url"} {
		if r := doJSON(t, w.srv, "POST", "/api/subscriptions", w.alice, map[string]string{"url": bad, "name": "Work"}); r.Code != http.StatusBadRequest {
			t.Errorf("%q: %d", bad, r.Code)
		}
	}
	cals, _ := w.st.Calendars().ListCalendarsByOwner(context.Background(), "user", "usr_alice")
	if len(cals) != 1 {
		t.Fatalf("refused links left %d calendars", len(cals))
	}
	// Each attempt is a fetch by the server, so attempts are limited per user.
	var last int
	for range 12 {
		last = doJSON(t, w.srv, "POST", "/api/subscriptions", w.alice, map[string]string{"url": ts.URL + "/cal.ics", "name": "Work"}).Code
	}
	if last != http.StatusTooManyRequests {
		t.Errorf("attempt 13: %d, want 429", last)
	}
}

// A feed slower than the listener's WriteTimeout still gets its reply: the calendar is created
// either way, so a lost reply would make the user subscribe twice.
func TestSubscriptionReplyOutlivesTheWriteTimeout(t *testing.T) {
	w := newMCPWorld(t)
	body, err := os.ReadFile("../feed/testdata/m365.ics")
	if err != nil {
		t.Fatal(err)
	}
	slow := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		time.Sleep(700 * time.Millisecond)
		_, _ = rw.Write(body)
	}))
	t.Cleanup(slow.Close)
	pool := x509.NewCertPool()
	pool.AddCert(slow.Certificate())
	api.SetFeedClientForTest(w.srv, feed.NewClient(func(netip.Addr) error { return nil }, pool))
	ts := httptest.NewUnstartedServer(w.srv)
	ts.Config.WriteTimeout = 300 * time.Millisecond
	ts.Start()
	t.Cleanup(ts.Close)
	data, _ := json.Marshal(map[string]string{"url": slow.URL + "/cal.ics", "name": "Slow"})
	req, _ := http.NewRequest("POST", ts.URL+"/api/subscriptions", bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(w.alice)
	addCSRF(req, w.alice)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("the reply was lost: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("subscribe: %d", resp.StatusCode)
	}
}

// Someone paused while their new calendar's link loads is told so, and the calendar isn't kept.
func TestAPauseWhileSubscribingLeavesNoCalendar(t *testing.T) {
	w := newMCPWorld(t)
	body, err := os.ReadFile("../feed/testdata/m365.ics")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	alice, err := w.st.Users().GetUserByUsername(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	status := func(s string) {
		alice.Status = s
		if err := w.st.Users().UpdateUser(ctx, alice); err != nil {
			t.Error(err)
		}
	}
	ts := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		status(store.AccountPaused)
		_, _ = rw.Write(body)
	}))
	defer ts.Close()
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	api.SetFeedClientForTest(w.srv, feed.NewClient(func(netip.Addr) error { return nil }, pool))
	calendars := call(t, w.srv, "GET", "/api/calendars", "", w.alice).Body.String()
	if r := doJSON(t, w.srv, "POST", "/api/subscriptions", w.alice, map[string]string{"url": ts.URL + "/cal.ics", "name": "Work"}); r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "org_not_active") {
		t.Errorf("subscribe: %d %s, want 403 org_not_active", r.Code, r.Body)
	}
	status("active")
	if got := call(t, w.srv, "GET", "/api/calendars", "", w.alice).Body.String(); got != calendars {
		t.Errorf("calendars are now %s, were %s", got, calendars)
	}
}

// On a self-hosted server a new subscription whose events can't be stored isn't kept, unless another server has
// claimed it by then: that one loads it, so the calendar, its link and the claim stay.
func TestAFailedSubscriptionIsOnlyRemovedByItsOwnRequest(t *testing.T) {
	for _, taken := range []bool{false, true} {
		t.Run(map[bool]string{false: "nobody else there", true: "taken over"}[taken], func(t *testing.T) {
			w := newMCPWorld(t)
			ts := feedServer(t, w.srv)
			ctx := context.Background()
			outside := func() (ids []string) {
				cals, err := w.st.Calendars().ListCalendarsByOwner(ctx, "user", "usr_alice")
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range cals {
					if c.Subscribed {
						ids = append(ids, c.ID)
					}
				}
				return ids
			}
			var next store.Claim
			f := &failing{Store: w.st, before: func(at string) {
				if at != "events" || !taken {
					return
				}
				ids := outside()
				if len(ids) != 1 {
					t.Fatalf("while the events are stored: %v, want the new calendar", ids)
				}
				var err error
				if next, err = w.st.Calendars().ClaimSubscription(ctx, ids[0], time.Now().Add(store.SubscriptionClaim+time.Second)); err != nil || next == "" {
					t.Fatalf("the other server: %q %v", next, err)
				}
			}}
			if !taken {
				f.at, f.err = "events", errors.New("refused")
			}
			api.SetStoreForTest(w.srv, f)
			rec := doJSON(t, w.srv, "POST", "/api/subscriptions", w.alice, map[string]string{"url": ts.URL + "/cal.ics", "name": "Work"})
			ids := outside()
			if !taken {
				if rec.Code != http.StatusInternalServerError || f.at != "" || len(ids) != 0 {
					t.Errorf("%d %s, calendars left %v; want 500 and none", rec.Code, rec.Body, ids)
				}
				return
			}
			if !comeBack(rec) || len(ids) != 1 {
				t.Fatalf("%d %s, calendars left %v; want 503 and the calendar", rec.Code, rec.Body, ids)
			}
			// The other server's claim is still the stored one, so it goes on.
			if err := w.st.Calendars().ReplaceSubscriptionObjects(ctx, "usr_alice", ids[0], nil, store.OwnerLimits{}, next, nil); err != nil {
				t.Errorf("the other server's events: %v", err)
			}
		})
	}
}
