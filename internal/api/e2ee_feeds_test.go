package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/feed"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
	"github.com/google/uuid"
)

// p6Feed is an outside calendar's server: its body, status and validators change under the test.
type p6Feed struct {
	mu     sync.Mutex
	title  string
	status int
	etag   string
	hits   int
	body   string // served whole instead of the two events, when set
	served func() // runs while a fetch is being answered
}

func (f *p6Feed) set(title string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.title, f.status = title, status
	f.etag = fmt.Sprintf(`"%x-%d"`, sha256.Sum256([]byte(title)), status)
}

func (f *p6Feed) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hits++
	if f.served != nil {
		f.served()
	}
	if f.status != http.StatusOK {
		w.WriteHeader(f.status)
		return
	}
	if r.Header.Get("If-None-Match") == f.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", f.etag)
	if f.body != "" {
		_, _ = io.WriteString(w, f.body)
		return
	}
	_, _ = fmt.Fprintf(w, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Outside//EN\r\n"+
		"BEGIN:VEVENT\r\nUID:feed-1@outside\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261215T090000Z\r\nDTEND:20261215T100000Z\r\n"+
		"SUMMARY:%[1]s one\r\nDESCRIPTION:%[1]s notes\r\nLOCATION:%[1]s room\r\nEND:VEVENT\r\n"+
		"BEGIN:VEVENT\r\nUID:feed-2@outside\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261216T090000Z\r\nDTEND:20261216T100000Z\r\n"+
		"SUMMARY:%[1]s two\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", f.title)
}

type p6World struct {
	t      *testing.T
	ctx    context.Context
	srv    *api.Server
	st     store.Store
	db     config.DatabaseConfig
	env    *p4Env
	feed   *p6Feed
	client *http.Client // fetches from feed
	link   string
	adm    *p4Client
	alice  *p4Client
	bob    *p4Client
	logs   *bytes.Buffer
	dir    contentkey.Directory
	calKey map[uint64]*contentkey.CalendarKey
}

// newP6World is a hosted (multi-tenant, E2EE-only) server with alice, bob and an org admin
// enrolled through the API, and an outside calendar alice can subscribe to.
func newP6World(t *testing.T) *p6World { return newP6WorldWith(t, nil) }

// newP6WorldWith is newP6World with the config changed by edit before the server starts.
func newP6WorldWith(t *testing.T, edit func(*config.Config)) *p6World {
	t.Helper()
	logs := captureLog(t)
	cfg := &config.Config{
		Server: config.ServerConfig{AppURL: "https://cal.example", AppName: "KyCalendar"},
		Security: config.SecurityConfig{
			SessionSecret: "0123456789abcdef0123456789abcdef",
			EncryptionKey: make([]byte, 32),
		},
		SSO:      config.SSOConfig{Enabled: true, AutoProvision: true},
		Calendar: config.CalendarConfig{Scheduling: config.SchedulingOn, MaxCalendarsPerUser: 50},
		Tenancy:  config.TenancyConfig{Multi: true, StaffOrg: "org-staff", Cells: []string{"us-east-1"}},
	}
	if edit != nil {
		edit(cfg)
	}
	db := testdb.Seeded(t)
	st, err := store.Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	if err := st.RecordTenancy(ctx, true, "org-staff", []string{"us-east-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ServeCells([]string{"us-east-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyOrgs(ctx, "org-staff", []store.MirroredOrg{
		{ID: "org-a", Status: "active", Revision: 1, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
	}, 1); err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(cfg, st)
	f := &p6Feed{}
	f.set("MARKER-FEED-ALPHA", http.StatusOK)
	ts := httptest.NewTLSServer(f)
	t.Cleanup(ts.Close)
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	client := feed.NewClient(func(netip.Addr) error { return nil }, pool)
	api.SetFeedClientForTest(srv, client)
	w := &p6World{t: t, ctx: ctx, srv: srv, st: st, db: db, feed: f, client: client, logs: logs,
		link:   ts.URL + "/cal.ics?token=" + secret,
		env:    &p4Env{t: t, srv: srv, st: st, cfg: cfg, org: "org-a"},
		calKey: map[uint64]*contentkey.CalendarKey{}}
	w.adm = w.env.enroll("u_p6_adm", "adm@example.com", "user")
	api.SetOrgAdminClaimForTest(w.srv, w.env.org, w.adm.user.ID, crypto.SHA256Hex([]byte(w.adm.sess.token)))
	w.alice = w.env.enroll("u_p6_alice", "alice@example.com", "user")
	w.bob = w.env.enroll("u_p6_bob", "bob@example.com", "user")
	w.dir = w.alice.fetchDir(w.adm, w.alice, w.bob)
	w.alice.pinContacts(w.dir, w.adm, w.bob)
	w.bob.pinContacts(w.dir, w.adm, w.alice)
	return w
}

// createFeedCalendar is the client's half of a hosted subscription: an owner-signed create with
// a sealed name and description (EE3, EE17).
func (w *p6World) createFeedCalendar(c *p4Client, calID, name, desc string) *contentkey.CalendarKey {
	w.t.Helper()
	plan, err := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{
		Dev: c.dev, CalendarID: calID, Owner: c.user.ID, Dir: w.dir, Pins: c.pins,
	})
	if err != nil {
		w.t.Fatal(err)
	}
	meta, err := plan.CalendarKey.SealCalendarMeta(string(w.env.org), name, desc)
	if err != nil {
		w.t.Fatal(err)
	}
	path := "/api/e2ee/v1/calendars"
	rec := e2eeReq(w.t, w.srv, c.sess, "POST", path, map[string]any{
		"id": calID, "components": []string{"VEVENT"}, "sealed_metadata": meta,
		"chain_record": plan.Record.Encode(), "wrap_record": plan.Wraps[0].Record.Encode(), "wrapped_seed": plan.Wraps[0].Ciphertext,
	}, c.proof("POST", path))
	if rec.Code != http.StatusCreated {
		w.t.Fatalf("create %s: %d %s", calID, rec.Code, rec.Body.String())
	}
	return plan.CalendarKey
}

func (w *p6World) subscribe(c *p4Client, body map[string]any) *httptest.ResponseRecorder {
	w.t.Helper()
	return e2eeReq(w.t, w.srv, c.sess, "POST", "/api/subscriptions", body, c.proof("POST", "/api/subscriptions"))
}

type p6Object struct {
	Name       string `json:"name"`
	UID        string `json:"uid"`
	Skeleton   string `json:"skeleton"`
	Sealed     []byte `json:"sealed"`
	WorkerKeys []struct {
		ID         string `json:"id"`
		KeyVersion uint64 `json:"key_version"`
		Wrapped    []byte `json:"wrapped"`
	} `json:"worker_keys"`
}

// objects are calID's rows as stored, by name, read straight from the store.
func (w *p6World) objects(calID string) map[string]*store.CalendarObject {
	w.t.Helper()
	objs, err := w.st.Calendars().ListObjects(w.ctx, calID)
	if err != nil {
		w.t.Fatal(err)
	}
	out := map[string]*store.CalendarObject{}
	for _, o := range objs {
		out[o.Name] = o
	}
	return out
}

// open is c's client reading object name of calID with key: the worker key's wrap from the
// object view, then the feed's base.
func (w *p6World) open(c *p4Client, calID, name string, key *contentkey.CalendarKey) (string, error) {
	w.t.Helper()
	return w.openAs(c, calID, name, key, "feed")
}

// openAs is open for a worker part of provenance prov.
func (w *p6World) openAs(c *p4Client, calID, name string, key *contentkey.CalendarKey, prov string) (string, error) {
	w.t.Helper()
	rec := e2eeReq(w.t, w.srv, c.sess, "GET", "/api/e2ee/v1/calendars/"+calID+"/objects/"+name, nil, nil)
	if rec.Code != http.StatusOK {
		w.t.Fatalf("GET %s: %d %s", name, rec.Code, rec.Body.String())
	}
	var o p6Object
	if err := json.Unmarshal(rec.Body.Bytes(), &o); err != nil {
		w.t.Fatal(err)
	}
	parts, err := contentkey.DecodePartsV2(o.Sealed)
	if err != nil || len(parts) != 1 {
		w.t.Fatalf("parts: %v", err)
	}
	p := parts[0]
	if p.Ref != contentkey.RefWorker || p.Provenance != prov || !p.Untrusted() {
		w.t.Fatalf("part %+v: want an untrusted worker part with provenance %s", p, prov)
	}
	pt, err := key.OpenV2(string(w.env.org), p, o.UID, func(id string) ([]byte, error) {
		for _, k := range o.WorkerKeys {
			if k.ID == id && k.KeyVersion == p.KeyVersion {
				return k.Wrapped, nil
			}
		}
		return nil, errors.New("no wrap")
	})
	if err != nil {
		return "", err
	}
	base, err := skeleton.DecodeBase(pt)
	if err != nil {
		w.t.Fatal(err)
	}
	return string(base.ICal), nil
}

// noMarker fails if any marker is readable at rest: the SQLite database, WAL and a backup, or
// on PostgreSQL every stored column of the rows a refresh touches; and the server log.
func (w *p6World) noMarker(markers ...string) {
	w.t.Helper()
	var haystacks map[string][]byte
	if w.db.Driver == "sqlite" {
		backup := w.db.DSN + ".backup"
		raw, err := sql.Open("sqlite", w.db.DSN)
		if err != nil {
			w.t.Fatal(err)
		}
		defer raw.Close()
		_ = os.Remove(backup)
		if _, err := raw.ExecContext(w.ctx, fmt.Sprintf("VACUUM INTO '%s'", backup)); err != nil {
			w.t.Fatal(err)
		}
		haystacks = map[string][]byte{}
		for _, p := range []string{w.db.DSN, w.db.DSN + "-wal", backup} {
			b, err := os.ReadFile(p)
			if err != nil && !os.IsNotExist(err) {
				w.t.Fatal(err)
			}
			haystacks[p] = b
		}
	} else {
		haystacks = map[string][]byte{}
		for _, q := range []string{
			`SELECT COALESCE(string_agg(name || data || encode(COALESCE(sealed, ''::bytea), 'escape'), ''), '') FROM calendar_objects`,
			`SELECT COALESCE(string_agg(name || description || encode(COALESCE(sealed_metadata, ''::bytea), 'escape'), ''), '') FROM calendars`,
			`SELECT COALESCE(string_agg(url_sealed || url_host || error, ''), '') FROM calendar_subscriptions`,
			`SELECT COALESCE(string_agg(encode(wrapped, 'escape'), ''), '') FROM worker_keys`,
			`SELECT COALESCE(string_agg(id || name || note || email || manage_hash || encode(COALESCE(sealed_hold, ''::bytea), 'escape') ||
encode(COALESCE(sealed_parts, ''::bytea), 'escape') || encode(COALESCE(sealed_copy, ''::bytea), 'escape') ||
encode(COALESCE(sealed_mail, ''::bytea), 'escape'), ''), '') FROM bookings`,
			`SELECT COALESCE(string_agg(recipient || encode(body, 'escape') || encode(COALESCE(sealed, ''::bytea), 'escape'), ''), '') FROM scheduling_outbox`,
		} {
			var s string
			if err := w.raw().QueryRowContext(w.ctx, q).Scan(&s); err != nil {
				w.t.Fatalf("%s: %v", q, err)
			}
			haystacks[q] = []byte(s)
		}
	}
	haystacks["server log"] = w.logs.Bytes()
	for where, b := range haystacks {
		for _, m := range markers {
			if bytes.Contains(b, []byte(m)) {
				w.t.Errorf("PLAINTEXT LEAK: %q readable in %s", m, where)
			}
		}
	}
}

// raw is a second connection to the test database, for reading what is stored.
func (w *p6World) raw() *sql.DB {
	w.t.Helper()
	driver := "pgx"
	if w.db.Driver == "sqlite" {
		driver = "sqlite"
	}
	db, err := sql.Open(driver, w.db.DSN)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = db.Close() })
	return db
}

// refresh makes calID's subscription due and runs the refresh loop once.
func (w *p6World) refresh(calID string) *store.Subscription {
	w.t.Helper()
	sub, err := w.st.Calendars().GetSubscription(w.ctx, calID)
	if err != nil {
		w.t.Fatal(err)
	}
	sub.NextCheckAt = time.Now().Add(-time.Second)
	if err := w.st.Calendars().RecordSubscriptionCheck(w.ctx, sub); err != nil {
		w.t.Fatal(err)
	}
	w.srv.RefreshDueSubscriptions(w.ctx)
	sub, err = w.st.Calendars().GetSubscription(w.ctx, calID)
	if err != nil {
		w.t.Fatal(err)
	}
	return sub
}

// Hosted subscribe (round 14 Opus N4) and sealed calendar names (EE3): the client creates the
// calendar with an owner-signed create and a sealed name, then subscribes with only its ID and
// URL; the database holds no readable name; a body with a name or description, or naming a
// calendar the caller doesn't own, is refused; client object writes into it are refused.
func TestE2EEP6HostedSubscribeSealedName(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("cal_p6_feed")
	ck := w.createFeedCalendar(w.alice, calID, "MARKER-CALNAME-Holidays", "MARKER-CALDESC-school")

	for name, body := range map[string]map[string]any{
		"name":        {"calendar_id": calID, "url": w.link, "name": "Holidays"},
		"description": {"calendar_id": calID, "url": w.link, "description": "school"},
		"color":       {"calendar_id": calID, "url": w.link, "color": "#3366cc"},
	} {
		if rec := w.subscribe(w.alice, body); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "plaintext_refused") {
			t.Errorf("body with %s: %d %s, want 400 plaintext_refused", name, rec.Code, rec.Body.String())
		}
	}
	if rec := w.subscribe(w.bob, map[string]any{"calendar_id": calID, "url": w.link}); rec.Code != http.StatusNotFound {
		t.Errorf("bob subscribing alice's calendar: %d, want 404", rec.Code)
	}
	if rec := w.subscribe(w.alice, map[string]any{"calendar_id": api.CalendarIDForTest("cal-init-" + w.bob.user.ID), "url": w.link}); rec.Code != http.StatusNotFound {
		t.Errorf("alice subscribing bob's calendar: %d, want 404", rec.Code)
	}
	if w.feed.hits != 0 {
		t.Errorf("the server fetched the link for a refused body (%d fetches)", w.feed.hits)
	}
	rec := w.subscribe(w.alice, map[string]any{"calendar_id": calID, "url": w.link})
	if rec.Code != http.StatusCreated {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body.String())
	}
	if rec := w.subscribe(w.alice, map[string]any{"calendar_id": calID, "url": w.link}); rec.Code != http.StatusNotFound {
		t.Errorf("subscribing twice: %d, want 404", rec.Code)
	}
	for _, field := range []string{"name", "description"} {
		rec := e2eeReq(t, w.srv, w.alice.sess, "PATCH", "/api/subscriptions/"+calID, map[string]any{"url": w.link, field: "x"}, w.alice.proof("PATCH", "/api/subscriptions/"+calID))
		wantCode(t, "PATCH with a "+field, rec, http.StatusBadRequest, "plaintext_refused")
	}

	// The name opens for the owner; it is nowhere in the database.
	list := e2eeReq(t, w.srv, w.alice.sess, "GET", "/api/e2ee/v1/calendars", nil, nil)
	var cals struct {
		Calendars []struct {
			ID             string `json:"id"`
			SealedMetadata []byte `json:"sealed_metadata"`
			Subscribed     bool   `json:"subscribed"`
		} `json:"calendars"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &cals); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range cals.Calendars {
		if c.ID == calID {
			found = true
			n, d, err := ck.OpenCalendarMeta(string(w.env.org), c.SealedMetadata)
			if err != nil || n != "MARKER-CALNAME-Holidays" || d != "MARKER-CALDESC-school" || !c.Subscribed {
				t.Fatalf("owner's view: %q %q %v subscribed=%v", n, d, err, c.Subscribed)
			}
		}
	}
	if !found {
		t.Fatal("subscribed calendar missing from the owner's list")
	}

	// A client object write into a subscribed calendar is refused: only the refresh writes.
	part, err := ck.SealV2(string(w.env.org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, "mine", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	put := e2eeReq(t, w.srv, w.alice.sess, "PUT", "/api/e2ee/v1/calendars/"+calID+"/objects/mine.ics",
		map[string]any{"skeleton": e2eeV2Skel("mine"), "sealed": e2eeMustKCP2(t, part)}, nil)
	if put.Code != http.StatusForbidden {
		t.Errorf("client write into a subscribed calendar: %d %s, want 403", put.Code, put.Body.String())
	}

	// The fetched version is sealed: the owner opens it, the skeleton carries no title.
	objs := w.objects(calID)
	if len(objs) != 2 {
		t.Fatalf("%d objects, want 2", len(objs))
	}
	for name, o := range objs {
		if strings.Contains(string(o.Data), "MARKER") || strings.Contains(string(o.Data), "SUMMARY") {
			t.Errorf("%s skeleton holds content: %s", name, o.Data)
		}
		ics, err := w.open(w.alice, calID, name, ck)
		if err != nil || !strings.Contains(ics, "MARKER-FEED-ALPHA") {
			t.Errorf("owner opening %s: %v", name, err)
		}
	}
	w.noMarker("MARKER-CALNAME", "MARKER-CALDESC", "MARKER-FEED-ALPHA", secret)

	// A sealed name must be a calendar-level part: plaintext bytes and a stray slug are refused.
	plan, err := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{Dev: w.alice.dev, CalendarID: api.CalendarIDForTest("cal_p6_plain"), Owner: w.alice.user.ID, Dir: w.dir, Pins: w.alice.pins})
	if err != nil {
		t.Fatal(err)
	}
	good, _ := plan.CalendarKey.SealCalendarMeta(string(w.env.org), "x", "")
	for name, body := range map[string]map[string]any{
		"plaintext metadata": {"sealed_metadata": []byte(`{"name":"MARKER-PLAIN"}`)},
		"readable slug":      {"sealed_metadata": good, "slug": "MARKER-SLUG"},
	} {
		body["id"], body["chain_record"], body["wrap_record"], body["wrapped_seed"] = api.CalendarIDForTest("cal_p6_plain"), plan.Record.Encode(), plan.Wraps[0].Record.Encode(), plan.Wraps[0].Ciphertext
		rec := e2eeReq(t, w.srv, w.alice.sess, "POST", "/api/e2ee/v1/calendars", body, w.alice.proof("POST", "/api/e2ee/v1/calendars"))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s, want 422", name, rec.Code, rec.Body.String())
		}
	}
	upd := e2eeReq(t, w.srv, w.alice.sess, "PUT", "/api/e2ee/v1/calendars/"+calID+"/metadata", map[string]any{"sealed_metadata": []byte("MARKER-PLAIN")}, w.alice.proof("PUT", "/api/e2ee/v1/calendars/"+calID+"/metadata"))
	if upd.Code != http.StatusUnprocessableEntity {
		t.Errorf("plaintext metadata update: %d %s, want 422", upd.Code, upd.Body.String())
	}
	w.noMarker("MARKER-PLAIN", "MARKER-SLUG")
}

// A paused, disabled or removed person's outside calendars wait: a due one isn't fetched, one stopped during
// its fetch writes nothing. The copy and the schedule stay as they were, and the return brings the new version.
func TestAStoppedPersonsOutsideCalendarsWait(t *testing.T) {
	w := newP6World(t)
	owners := map[string]*p4Client{api.CalendarIDForTest("cal_p6_wait_a"): w.alice, api.CalendarIDForTest("cal_p6_wait_b"): w.bob}
	first, was := map[string]map[string]*store.CalendarObject{}, map[string]*store.Subscription{}
	for id, c := range owners {
		w.createFeedCalendar(c, id, "Feed", "")
		if rec := w.subscribe(c, map[string]any{"calendar_id": id, "url": w.link}); rec.Code != http.StatusCreated {
			t.Fatalf("subscribe: %d %s", rec.Code, rec.Body.String())
		}
		first[id] = w.objects(id)
	}
	due := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	for id := range owners {
		sub, err := w.st.Calendars().GetSubscription(w.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		sub.NextCheckAt = due
		if err := w.st.Calendars().RecordSubscriptionCheck(w.ctx, sub); err != nil {
			t.Fatal(err)
		}
		if was[id], err = w.st.Calendars().GetSubscription(w.ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	var updates int64
	each := func(change func(context.Context, string, store.DirectoryOrder) error, status string) {
		t.Helper()
		updates++
		for _, c := range owners {
			if err := change(w.ctx, c.user.ID, store.DirectoryOrder{Revision: updates, Signed: time.Unix(updates, 0)}); err != nil {
				t.Error(err)
			}
			if u, err := w.st.Users().GetUserByID(w.ctx, c.user.ID); err != nil || u.Status != status {
				t.Errorf("%+v %v, want %s", u, err, status)
			}
		}
	}
	run := func(when string, fetches, side int) { // side: how many more may be running beside the first
		t.Helper()
		before := w.feed.hits
		w.srv.RefreshDueSubscriptions(w.ctx)
		w.feed.mu.Lock() // a fetch that ran out of time may still be answered
		defer w.feed.mu.Unlock()
		if got := w.feed.hits - before; got < fetches || got > fetches+side {
			t.Errorf("%s: %d fetches, want %d", when, got, fetches)
		}
	}
	waits := func(when string) {
		t.Helper()
		for id := range owners {
			sub, err := w.st.Calendars().GetSubscription(w.ctx, id)
			if err != nil || !reflect.DeepEqual(sub, was[id]) {
				t.Errorf("%s: %s is %+v %v, want %+v", when, id, sub, err, was[id])
			}
			now := w.objects(id)
			for name, o := range first[id] {
				if now[name] == nil || !bytes.Equal(now[name].Sealed, o.Sealed) {
					t.Errorf("%s: %s/%s changed", when, id, name)
				}
			}
		}
	}

	users := w.st.Users()
	pause := func() { each(users.PauseSSOUser, store.AccountPaused) }
	resume := func() { each(users.ResumeSSOUser, "active") }
	disable := func() { each(users.EndSSOUser, "inactive") }
	remove := func() {
		each(func(ctx context.Context, id string, _ store.DirectoryOrder) error {
			return users.RevokeSSOUser(ctx, id, true)
		}, "inactive")
	}
	enable := func() {
		each(func(ctx context.Context, id string, _ store.DirectoryOrder) error {
			u, err := users.GetUserByID(ctx, id)
			if err != nil {
				return err
			}
			return users.EnableKyIdentityUser(ctx, store.System, id, u.SSOIssuer)
		}, "active")
	}
	org := func(status string) {
		if _, err := w.raw().ExecContext(w.ctx, "UPDATE orgs SET status = '"+status+"' WHERE id = 'org-a'"); err != nil {
			t.Error(err)
		}
	}
	timeout := w.client.Timeout
	for _, c := range []struct {
		answer, title string
		status        int
		stop, start   func()
	}{
		{"304", "MARKER-FEED-ALPHA", http.StatusOK, pause, resume},
		{"500", "MARKER-FEED-BRAVO", http.StatusInternalServerError, pause, resume},
		{"500, organisation unknown", "MARKER-FEED-BRAVO", http.StatusInternalServerError, func() { org("stale") }, func() { org("active") }},
		{"no answer in time", "MARKER-FEED-BRAVO", http.StatusOK, func() { pause(); time.Sleep(3 * time.Second) }, resume},
		{"a new version, organisation unknown", "MARKER-FEED-BRAVO", http.StatusOK, func() { org("stale") }, func() { org("active") }},
		{"a new version, person disabled", "MARKER-FEED-BRAVO", http.StatusOK, disable, resume},
		{"500, person removed", "MARKER-FEED-BRAVO", http.StatusInternalServerError, remove, enable},
		{"a new version, person removed", "MARKER-FEED-BRAVO", http.StatusOK, remove, enable},
		{"a new version", "MARKER-FEED-BRAVO", http.StatusOK, pause, nil},
	} {
		w.feed.set(c.title, c.status)
		if w.client.Timeout = timeout; c.answer == "no answer in time" {
			w.client.Timeout = 2 * time.Second
		}
		w.feed.served = c.stop
		run("stopped during the first fetch: "+c.answer, 1, 1)
		waits("stopped during the first fetch: " + c.answer)
		w.feed.served = nil
		run("stopped", 0, 0)
		waits("stopped")
		if c.start != nil {
			c.start()
		}
	}
	w.client.Timeout = timeout
	// They don't fill the batch either.
	if subs, err := w.st.Calendars().DueSubscriptions(w.ctx, time.Now(), 20); err != nil || len(subs) != 0 {
		t.Errorf("paused: %d due %v, want none", len(subs), err)
	}

	resume()
	run("back", 2, 0)
	for id := range owners {
		for name, o := range w.objects(id) {
			if bytes.Equal(o.Sealed, first[id][name].Sealed) {
				t.Errorf("back: %s/%s is still the old copy", id, name)
			}
		}
	}
}

// onRead runs do before the body is first read.
type onRead struct {
	io.Reader
	do func()
}

func (r *onRead) Read(p []byte) (int, error) {
	if r.do != nil {
		r.do()
		r.do = nil
	}
	return r.Reader.Read(p)
}

// A person stopped while they add an outside calendar, change its link or refresh it is told so. A stop
// before the fetch prevents it, one during it keeps the result out: no half-made subscription is left.
func TestAStopDuringALinkRequestStoresNothing(t *testing.T) {
	w := newP6World(t)
	id := api.CalendarIDForTest("cal_p6_stop")
	w.createFeedCalendar(w.alice, id, "Feed", "")
	users, cals := w.st.Users(), w.st.Calendars()
	var updates int64
	next := func() store.DirectoryOrder {
		updates++
		return store.DirectoryOrder{Revision: updates, Signed: time.Unix(updates, 0)}
	}
	pause := func() {
		if err := users.PauseSSOUser(w.ctx, w.alice.user.ID, next()); err != nil {
			t.Error(err)
		}
	}
	org := func(status string) {
		if _, err := w.raw().ExecContext(w.ctx, "UPDATE orgs SET status = '"+status+"' WHERE id = 'org-a'"); err != nil {
			t.Error(err)
		}
	}
	back := func() {
		t.Helper()
		org("active")
		if err := users.ResumeSSOUser(w.ctx, w.alice.user.ID, next()); err != nil {
			t.Fatal(err)
		}
	}
	stops := []struct {
		when       string
		body, feed func()
		fetches    int
		want       int
		code       string
	}{
		{"paused while the body is read", pause, nil, 0, http.StatusForbidden, "org_not_active"},
		{"unknown while the body is read", func() { org("stale") }, nil, 0, http.StatusServiceUnavailable, "unavailable"},
		{"paused during the fetch", nil, pause, 1, http.StatusForbidden, "org_not_active"},
		{"unknown during the fetch", nil, func() { org("stale") }, 1, http.StatusServiceUnavailable, "unavailable"},
	}
	check := func(when string, rec *httptest.ResponseRecorder, before, fetches, want int, code string) {
		t.Helper()
		if n := w.feed.hits - before; rec.Code != want || !strings.Contains(rec.Body.String(), code) || n != fetches {
			t.Errorf("%s: %d %s after %d fetches, want %d %s after %d", when, rec.Code, rec.Body, n, want, code, fetches)
		}
		w.feed.served = nil
		back()
	}
	// Signed over the text itself, so the stop comes when the server reads the body and not before.
	send := func(do func(), method, path, s string) *httptest.ResponseRecorder {
		t.Helper()
		proof := deviceProofHeader(t, w.alice.dev.DeviceSign, sentRequest{method: method, path: path, body: s}.signed(w.alice))
		return e2eeReq(t, w.srv, w.alice.sess, method, path, &onRead{strings.NewReader(s), do}, map[string]string{api.HeaderDeviceProof: proof})
	}

	for _, c := range stops {
		before := w.feed.hits
		w.feed.served = c.feed
		rec := send(c.body, "POST", "/api/subscriptions", `{"calendar_id":"`+id+`","url":"`+w.link+`"}`)
		check("subscribe, "+c.when, rec, before, c.fetches, c.want, c.code)
		if sub, err := cals.GetSubscription(w.ctx, id); !errors.Is(err, store.ErrNotFound) || len(w.objects(id)) != 0 {
			t.Errorf("subscribe, %s: %+v %v with %d objects are left", c.when, sub, err, len(w.objects(id)))
		}
	}

	if rec := w.subscribe(w.alice, map[string]any{"calendar_id": id, "url": w.link}); rec.Code != http.StatusCreated {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body)
	}
	sub, err := cals.GetSubscription(w.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	sub.CheckedAt = &old
	if err := cals.RecordSubscriptionCheck(w.ctx, sub); err != nil {
		t.Fatal(err)
	}
	was, err := cals.GetSubscription(w.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	first := w.objects(id)
	w.feed.set("MARKER-FEED-BRAVO", http.StatusOK)
	unchanged := func(when string) {
		t.Helper()
		if sub, err := cals.GetSubscription(w.ctx, id); err != nil || !reflect.DeepEqual(sub, was) {
			t.Errorf("%s: %+v %v, want %+v", when, sub, err, was)
		}
		now := w.objects(id)
		for name, o := range first {
			if now[name] == nil || !bytes.Equal(now[name].Sealed, o.Sealed) {
				t.Errorf("%s: %s changed", when, name)
			}
		}
	}
	for _, c := range stops {
		before := w.feed.hits
		w.feed.served = c.feed
		rec := send(c.body, "PATCH", "/api/subscriptions/"+id, `{"url":"`+w.link+`2"}`)
		check("new link, "+c.when, rec, before, c.fetches, c.want, c.code)
		unchanged("new link, " + c.when)
	}

	w.feed.set("MARKER-FEED-BRAVO", http.StatusInternalServerError)
	before := w.feed.hits
	w.feed.served = pause
	rec := e2eeReq(t, w.srv, w.alice.sess, "POST", "/api/calendars/"+id+"/refresh", nil, w.alice.proof("POST", "/api/calendars/"+id+"/refresh"))
	check("refresh", rec, before, 1, http.StatusForbidden, "org_not_active")
	if was.CheckedAt = nil; true { // the refresh claims its minute before the fetch
		sub, err := cals.GetSubscription(w.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		sub.CheckedAt = nil
		if !reflect.DeepEqual(sub, was) {
			t.Errorf("refresh: %+v, want %+v", sub, was)
		}
	}
}

// stopAfterEvents is a store under which someone is paused right after an outside calendar's events are stored.
type stopAfterEvents struct {
	store.Store
	stop func()
}

func (s stopAfterEvents) Calendars() store.CalendarStore {
	return stopAfterEventsCalendars{s.Store.Calendars(), s.stop}
}

type stopAfterEventsCalendars struct {
	store.CalendarStore
	stop func()
}

func (c stopAfterEventsCalendars) ReplaceSealedSubscription(ctx context.Context, owner, id string, f store.SealedFeed, lim store.OwnerLimits) error {
	err := c.CalendarStore.ReplaceSealedSubscription(ctx, owner, id, f, lim)
	c.stop()
	return err
}

// A stop between a new link's events and the link itself keeps the old link. Its validators are gone, so
// the first check after the return brings its events back.
func TestAStopBeforeANewLinkIsStoredBringsTheOldOneBack(t *testing.T) {
	w := newP6World(t)
	id := api.CalendarIDForTest("cal_p6_half")
	w.createFeedCalendar(w.alice, id, "Feed", "")
	if rec := w.subscribe(w.alice, map[string]any{"calendar_id": id, "url": w.link}); rec.Code != http.StatusCreated {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body)
	}
	was, err := w.st.Calendars().GetSubscription(w.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	api.SetStoreForTest(w.srv, stopAfterEvents{w.st, func() {
		if err := w.st.Users().PauseSSOUser(w.ctx, w.alice.user.ID, store.DirectoryOrder{Revision: 1}); err != nil {
			t.Error(err)
		}
	}})
	api.SetFeedClientForTest(w.srv, w.client)
	w.feed.set("MARKER-FEED-NEW", http.StatusOK) // the same content would write nothing
	rec := e2eeReq(t, w.srv, w.alice.sess, "PATCH", "/api/subscriptions/"+id, strings.NewReader(`{"url":"`+w.link+`2"}`), w.alice.proof("PATCH", "/api/subscriptions/"+id))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "org_not_active") {
		t.Errorf("new link: %d %s, want 403 org_not_active", rec.Code, rec.Body)
	}
	sub, err := w.st.Calendars().GetSubscription(w.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if was.ETag == "" || sub.URLSealed != was.URLSealed || sub.ETag != "" || sub.LastModified != "" {
		t.Errorf("the subscription is %+v, was %+v; want the old link without validators", sub, was)
	}
}

// Outside calendars (owner, 5 Dec): a refresh replaces the sealed copy as one write and nothing
// at rest or in the log holds either version's plaintext; a 304 changes nothing; a failing feed
// keeps the last good sealed copy, shows its last refresh, check and error, and backs off 15
// minutes, 1 hour, then 6 hours; a success returns to every 15 minutes plus jitter.
func TestE2EEP6FeedRefreshSealedBackoff(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("cal_p6_refresh")
	ck := w.createFeedCalendar(w.alice, calID, "Feed", "")
	if rec := w.subscribe(w.alice, map[string]any{"calendar_id": calID, "url": w.link}); rec.Code != http.StatusCreated {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body.String())
	}
	first := w.objects(calID)

	// A changed feed: every object is replaced under one new worker key, the old key is gone.
	w.feed.set("MARKER-FEED-BRAVO", http.StatusOK)
	sub := w.refresh(calID)
	if sub.Error != "" || sub.Failures != 0 {
		t.Fatalf("refresh: %+v", sub)
	}
	second := w.objects(calID)
	workers := map[string]bool{}
	for name, o := range second {
		if bytes.Equal(o.Sealed, first[name].Sealed) {
			t.Errorf("%s not replaced", name)
		}
		parts, _ := contentkey.DecodePartsV2(o.Sealed)
		workers[parts[0].WorkerKey] = true
		ics, err := w.open(w.alice, calID, name, ck)
		if err != nil || !strings.Contains(ics, "MARKER-FEED-BRAVO") || strings.Contains(ics, "ALPHA") {
			t.Errorf("%s after refresh: %v %q", name, err, ics)
		}
	}
	if len(workers) != 1 {
		t.Errorf("one refresh used %d worker keys, want 1 (one write)", len(workers))
	}
	var keys int
	if err := w.raw().QueryRowContext(w.ctx, `SELECT COUNT(*) FROM worker_keys WHERE calendar_id = '`+calID+`'`).Scan(&keys); err != nil || keys != 1 {
		t.Errorf("worker keys after refresh: %d %v, want only the new one", keys, err)
	}
	w.noMarker("MARKER-FEED-ALPHA", "MARKER-FEED-BRAVO", secret)

	// 304: nothing changes, not even the change feed.
	_, seqBefore, _, _ := w.st.E2EE().ChangesSincePaged(w.ctx, w.env.org, calID, 0, 1000)
	sub = w.refresh(calID)
	if sub.Error != "" {
		t.Fatalf("304 refresh: %+v", sub)
	}
	_, seqAfter, _, _ := w.st.E2EE().ChangesSincePaged(w.ctx, w.env.org, calID, 0, 1000)
	for name, o := range w.objects(calID) {
		if !bytes.Equal(o.Sealed, second[name].Sealed) || !bytes.Equal(o.Data, second[name].Data) {
			t.Errorf("304 changed %s", name)
		}
	}
	if seqAfter != seqBefore {
		t.Errorf("304 moved the change feed from %d to %d", seqBefore, seqAfter)
	}

	// The same content sent whole again (most publishers have no validators, or new ones each time).
	if _, err := w.raw().ExecContext(w.ctx, `UPDATE calendar_subscriptions SET etag = '', last_modified = ''`); err != nil {
		t.Fatal(err)
	}
	sub = w.refresh(calID)
	_, seqAfter, _, _ = w.st.E2EE().ChangesSincePaged(w.ctx, w.env.org, calID, 0, 1000)
	if sub.Error != "" || sub.ETag == "" || seqAfter != seqBefore {
		t.Errorf("unchanged content: %+v, change feed from %d to %d", sub, seqBefore, seqAfter)
	}
	for name, o := range w.objects(calID) {
		if !bytes.Equal(o.Sealed, second[name].Sealed) {
			t.Errorf("unchanged content replaced %s", name)
		}
	}

	// Failures keep the last good copy and back off 15 min, 1 h, 6 h, 6 h.
	w.feed.set("MARKER-FEED-CHARLIE", http.StatusInternalServerError)
	good := sub.RefreshedAt
	for i, want := range []time.Duration{15 * time.Minute, time.Hour, 6 * time.Hour, 6 * time.Hour} {
		before := time.Now()
		sub := w.refresh(calID)
		if sub.Failures != i+1 || sub.Error == "" || sub.CheckedAt == nil || sub.CheckedAt.Before(before.Add(-time.Second)) {
			t.Fatalf("failure %d: %+v", i+1, sub)
		}
		if got := sub.NextCheckAt.Sub(*sub.CheckedAt); got != want {
			t.Errorf("failure %d: next check in %v, want %v", i+1, got, want)
		}
		if sub.RefreshedAt == nil || !sub.RefreshedAt.Equal(*good) {
			t.Errorf("failure %d moved the last refresh time", i+1)
		}
		for name, o := range w.objects(calID) {
			if !bytes.Equal(o.Sealed, second[name].Sealed) {
				t.Errorf("failure %d changed %s", i+1, name)
			}
		}
	}
	view := e2eeReq(t, w.srv, w.alice.sess, "GET", "/api/calendars", nil, nil).Body.String()
	for _, field := range []string{`"refreshed_at"`, `"checked_at"`, `"error":"`} {
		if !strings.Contains(view, field) {
			t.Errorf("subscription view lacks %s: %s", field, view)
		}
	}

	// A success returns to 15 minutes plus up to 2 minutes of jitter.
	w.feed.set("MARKER-FEED-DELTA", http.StatusOK)
	sub = w.refresh(calID)
	if gap := sub.NextCheckAt.Sub(*sub.CheckedAt); sub.Failures != 0 || sub.Error != "" || gap < 15*time.Minute || gap >= 17*time.Minute {
		t.Errorf("after success: failures=%d error=%q next in %v", sub.Failures, sub.Error, gap)
	}
	w.noMarker("MARKER-FEED-ALPHA", "MARKER-FEED-BRAVO", "MARKER-FEED-CHARLIE", "MARKER-FEED-DELTA", secret)
}

// zoneFeed is a small feed that is stored large: its one time zone, about zone bytes of dates, is copied
// into each of the events.
func zoneFeed(events, zone int) string {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Outside//EN\r\nBEGIN:VTIMEZONE\r\nTZID:Outside\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0100\r\nRDATE:19700201T000000")
	for i := 0; i*16 < zone; i++ { // one long line: many short ones are slow to parse
		fmt.Fprintf(&b, ",%04d%02d01T000000", 1971+i/12, 1+i%12)
	}
	b.WriteString("\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n")
	for i := range events {
		fmt.Fprintf(&b, "BEGIN:VEVENT\r\nUID:big-%d@outside\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Outside:20261215T090000\r\nDTEND;TZID=Outside:20261215T100000\r\nSUMMARY:Big\r\nEND:VEVENT\r\n", i)
	}
	b.WriteString("END:VCALENDAR\r\n")
	return b.String()
}

// A feed that would be stored larger than one calendar may be is refused as too large, never as full
// storage: at the subscribe, at a new link and at a refresh. The earlier events and link stay.
func TestAnOutsideCalendarTooLargeToStore(t *testing.T) {
	w := newP6World(t)
	const zone = 200 << 10
	serve := func(body string) {
		w.feed.mu.Lock()
		defer w.feed.mu.Unlock()
		w.feed.body = body
		w.feed.etag = fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(body)))
	}
	tooLarge := func(rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"the calendar is too large"`) {
			t.Fatalf("%d %s, want 422 too large", rec.Code, rec.Body.String())
		}
	}
	size := func(id string) (n int64) {
		for _, o := range w.objects(id) {
			n += int64(len(o.Data) + len(o.Sealed))
		}
		return n
	}
	below, above := zoneFeed(110, zone), zoneFeed(130, zone)

	calID := api.CalendarIDForTest("cal_p6_large")
	ck := w.createFeedCalendar(w.alice, calID, "Feed", "")
	serve(above)
	tooLarge(w.subscribe(w.alice, map[string]any{"calendar_id": calID, "url": w.link}))
	if _, err := w.st.Calendars().GetSubscription(w.ctx, calID); !errors.Is(err, store.ErrNotFound) || len(w.objects(calID)) != 0 {
		t.Fatalf("a refused subscribe left something: %v, %d objects", err, len(w.objects(calID)))
	}
	serve(below)
	if rec := w.subscribe(w.alice, map[string]any{"calendar_id": calID, "url": w.link}); rec.Code != http.StatusCreated {
		t.Fatalf("below the limit: %d %s", rec.Code, rec.Body.String())
	}
	if n := size(calID); n > store.MaxSealedSubscription || n < 40<<20 {
		t.Fatalf("the feed below the limit is stored as %d bytes", n)
	}
	serve("")
	if sub := w.refresh(calID); sub.Error != "" {
		t.Fatal(sub.Error)
	}
	first := w.objects(calID)
	old, err := w.st.Calendars().GetSubscription(w.ctx, calID)
	if err != nil {
		t.Fatal(err)
	}
	unchanged := func(what string) {
		t.Helper()
		now := w.objects(calID)
		if len(now) != len(first) || len(now) == 0 {
			t.Fatalf("%s: %d objects, want %d", what, len(now), len(first))
		}
		for name, o := range now {
			if !bytes.Equal(o.Sealed, first[name].Sealed) {
				t.Errorf("%s changed %s", what, name)
			}
			if ics, err := w.open(w.alice, calID, name, ck); err != nil || !strings.Contains(ics, "MARKER-FEED-ALPHA") {
				t.Errorf("%s: opening %s: %v", what, name, err)
			}
		}
		sub, err := w.st.Calendars().GetSubscription(w.ctx, calID)
		if err != nil || sub.URLSealed != old.URLSealed || sub.FeedMark != old.FeedMark || !sub.RefreshedAt.Equal(*old.RefreshedAt) {
			t.Errorf("%s: subscription %+v %v, want %+v", what, sub, err, old)
		}
	}

	serve(above)
	if sub := w.refresh(calID); sub.Error != "the calendar is too large" || sub.Failures != 1 {
		t.Fatalf("refresh: %q after %d failures", sub.Error, sub.Failures)
	}
	unchanged("the refresh")
	link := "/api/subscriptions/" + calID
	tooLarge(e2eeReq(t, w.srv, w.alice.sess, "PATCH", link, map[string]any{"url": w.link + "&new=1"}, w.alice.proof("PATCH", link)))
	unchanged("the new link")
	serve(below)
	if sub := w.refresh(calID); sub.Error != "" || sub.Failures != 0 || len(w.objects(calID)) != 110 {
		t.Fatalf("a smaller version: %q, %d objects", sub.Error, len(w.objects(calID)))
	}
}

// Read-only covers content only: the owner shares the subscribed calendar with Bob, removes Bob
// and rotates, and the next refresh seals to the new version, which Bob's keys don't open.
func TestE2EEP6FeedSealsToNewVersionAfterRotate(t *testing.T) {
	w := newP6WorldWith(t, func(c *config.Config) { c.Tenancy.Sharing = true })
	calID := api.CalendarIDForTest("cal_p6_rotate")
	gen, err := contentkey.PlanOrgRootGenesis(w.adm.dev, w.dir[w.adm.user.ID].Bundles, "confirm", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res := w.adm.postOrgRoot(gen); res.StatusCode != http.StatusCreated {
		t.Fatalf("org root: %d", res.StatusCode)
	}
	root := w.alice.fetchOrgRoot(w.dir)
	ck1 := w.createFeedCalendar(w.alice, calID, "Feed", "")
	if rec := w.subscribe(w.alice, map[string]any{"calendar_id": calID, "url": w.link}); rec.Code != http.StatusCreated {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body.String())
	}

	grant, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: w.alice.dev, CalendarID: calID, Owner: w.alice.user.ID, Root: root,
		TargetKind: "account", TargetID: w.bob.user.ID, Role: "reader"})
	if err != nil {
		t.Fatal(err)
	}
	if res := w.alice.postGrant(calID, grant); res.StatusCode != http.StatusCreated {
		t.Fatalf("grant bob: %d", res.StatusCode)
	}
	gc := w.alice.fetchGrants(calID, w.alice.user.ID, root, nil, w.dir)
	kc := w.alice.fetchCalChain(calID, w.alice.user.ID, gc, nil, w.dir)
	share, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{Dev: w.alice.dev, CalendarID: calID, Owner: w.alice.user.ID,
		Chain: kc, Grants: gc, Dir: w.dir, Pins: w.alice.pins, HeldKeys: map[uint64]*contentkey.CalendarKey{1: ck1},
		AccountTargets: map[string][]uint64{w.bob.user.ID: {1}}})
	if err != nil {
		t.Fatal(err)
	}
	if res := w.alice.postCalPlan(calID, share); res.StatusCode != http.StatusCreated {
		t.Fatalf("share: %d", res.StatusCode)
	}
	kc = w.alice.fetchCalChain(calID, w.alice.user.ID, gc, nil, w.dir)
	bobKeys := w.bob.openMyCalKeysDirect(calID, w.bob.fetchCalChain(calID, w.alice.user.ID, gc, nil, w.dir), w.dir)
	if bobKeys[1] == nil {
		t.Fatal("bob holds no v1")
	}
	name := ""
	for n := range w.objects(calID) {
		name = n
	}
	if ics, err := w.open(w.bob, calID, name, bobKeys[1]); err != nil || !strings.Contains(ics, "MARKER-FEED-ALPHA") {
		t.Fatalf("bob reading v1 feed content: %v", err)
	}

	// Remove Bob, rotate, refresh: the new copy is under v2 and Bob's keys don't open it.
	revoke, err := contentkey.PlanGrantRevoke(contentkey.GrantRevokeIn{Dev: w.alice.dev, CalendarID: calID, Owner: w.alice.user.ID,
		Grants: gc, Root: root, TargetKind: "account", TargetID: w.bob.user.ID,
		Cutoffs: []contentkey.Cutoff{{ChainID: contentkey.ChainID("calendar", calID), Head: kc.Heads[0], Current: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if res := w.alice.postGrant(calID, revoke); res.StatusCode != http.StatusCreated {
		t.Fatalf("revoke bob: %d", res.StatusCode)
	}
	gc = w.alice.fetchGrants(calID, w.alice.user.ID, root, nil, w.dir)
	kc = w.alice.fetchCalChain(calID, w.alice.user.ID, gc, nil, w.dir)
	rot, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{Dev: w.alice.dev, CalendarID: calID, Owner: w.alice.user.ID,
		Chain: kc, Grants: gc, Dir: w.dir, Pins: w.alice.pins})
	if err != nil {
		t.Fatal(err)
	}
	if res := w.alice.postCalPlan(calID, rot); res.StatusCode != http.StatusCreated {
		t.Fatalf("rotate: %d", res.StatusCode)
	}
	// The same content sent again goes under the new key too.
	w.feed.mu.Lock()
	w.feed.etag = `"again"`
	w.feed.mu.Unlock()
	if sub := w.refresh(calID); sub.Error != "" {
		t.Fatalf("refresh of the same feed after rotate: %+v", sub)
	}
	for n := range w.objects(calID) {
		if ics, err := w.open(w.alice, calID, n, rot.CalendarKey); err != nil || !strings.Contains(ics, "MARKER-FEED-ALPHA") {
			t.Errorf("%s of the same feed under v2: %v", n, err)
		}
	}
	w.feed.set("MARKER-FEED-ECHO", http.StatusOK)
	if sub := w.refresh(calID); sub.Error != "" {
		t.Fatalf("refresh after rotate: %+v", sub)
	}
	for n, o := range w.objects(calID) {
		parts, _ := contentkey.DecodePartsV2(o.Sealed)
		if parts[0].KeyVersion != 2 {
			t.Errorf("%s sealed to v%d after the rotation, want v2", n, parts[0].KeyVersion)
		}
		if ics, err := w.open(w.alice, calID, n, rot.CalendarKey); err != nil || !strings.Contains(ics, "MARKER-FEED-ECHO") {
			t.Errorf("owner reading v2: %v", err)
		}
		// The server no longer serves it to Bob; even the ciphertext doesn't open with his key.
		if rec := e2eeReq(t, w.srv, w.bob.sess, "GET", "/api/e2ee/v1/calendars/"+calID+"/objects/"+n, nil, nil); rec.Code != http.StatusNotFound {
			t.Errorf("removed bob reads %s: %d", n, rec.Code)
		}
		if _, err := w.open(w.alice, calID, n, bobKeys[1]); !errors.Is(err, contentkey.ErrOpen) {
			t.Errorf("bob's v1 key opened the v2 copy of %s: %v", n, err)
		}
	}
	for _, wr := range w.bob.fetchWraps(false).Calendar {
		if wr.CalendarID == calID && wr.Version >= 2 {
			t.Error("removed bob holds a wrap of v2")
		}
	}
}

// Until the operator opens sharing, a hosted server takes no grant that gives anyone more access to a
// personal calendar, whatever client signs it. Taking access away and changing the key still work.
func TestHostedSharingSwitch(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("cal_p6_switch")
	path := "/api/e2ee/v1/calendars/" + calID
	gen, err := contentkey.PlanOrgRootGenesis(w.adm.dev, w.dir[w.adm.user.ID].Bundles, "confirm", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res := w.adm.postOrgRoot(gen); res.StatusCode != http.StatusCreated {
		t.Fatalf("org root: %d", res.StatusCode)
	}
	root := w.alice.fetchOrgRoot(w.dir)
	w.createFeedCalendar(w.alice, calID, "Mine", "")
	const group = "g_p6_switch"
	if err := w.st.Groups().CreateGroup(w.ctx, &store.Group{ID: group, DisplayName: "Team", OrgID: w.env.org}); err != nil {
		t.Fatal(err)
	}
	var gc *contentkey.AuthChain
	rosters := map[string]*contentkey.AuthChain{}
	post := func(what string, rec contentkey.Record, want int) {
		t.Helper()
		got := e2eeReq(t, w.srv, w.alice.sess, "POST", path+"/chains/grant", map[string]any{"record": rec.Encode()}, w.alice.proof("POST", path+"/chains/grant"))
		if got.Code != want || (want == http.StatusForbidden) != strings.Contains(got.Body.String(), "sharing_unavailable") {
			t.Fatalf("%s: %d %s, want %d", what, got.Code, got.Body, want)
		}
		gc = w.alice.fetchGrants(calID, w.alice.user.ID, root, rosters, w.dir)
	}
	cut := func() []contentkey.Cutoff {
		kc := w.alice.fetchCalChain(calID, w.alice.user.ID, gc, rosters, w.dir)
		return []contentkey.Cutoff{{ChainID: contentkey.ChainID("calendar", calID), Head: kc.Heads[0], Current: true}}
	}
	grant := func(c *p4Client, role string, cutoffs ...contentkey.Cutoff) contentkey.Record {
		t.Helper()
		rec, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: w.alice.dev, CalendarID: calID, Owner: w.alice.user.ID, Root: root, Grants: gc, Rosters: rosters,
			TargetKind: "account", TargetID: c.user.ID, Role: role, Cutoffs: cutoffs})
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	post("first share while closed", grant(w.bob, "reader"), http.StatusForbidden)
	if gc != nil {
		t.Fatal("a refused share was stored")
	}

	w.env.cfg.Tenancy.Sharing = true
	post("share while open", grant(w.bob, "editor"), http.StatusCreated)
	w.env.cfg.Tenancy.Sharing = false

	post("another person while closed", grant(w.adm, "reader"), http.StatusForbidden)
	post("a higher role while closed", grant(w.bob, "manager"), http.StatusForbidden)
	// Cutoffs mark a lowered role, which passes the switch: on anything else the chain refuses them.
	for what, rec := range map[string]contentkey.Record{"a first share": grant(w.adm, "reader"), "a higher role": grant(w.bob, "manager")} {
		raw, err := contentkey.EncodeCutoffs(cut()...)
		if err != nil {
			t.Fatal(err)
		}
		fields := slices.Clone(rec.Fields)
		fields[len(fields)-2] = raw // the state comes last
		rec, err = contentkey.NewRecord(rec.Type, rec.Scope, fields...)
		if err != nil || !bytes.Equal(rec.Field("cutoffs"), raw) {
			t.Fatal(err)
		}
		if err := rec.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: w.alice.user.ID, Version: w.alice.dev.DeviceID}, w.alice.dev.DeviceSign); err != nil {
			t.Fatal(err)
		}
		if got := e2eeReq(t, w.srv, w.alice.sess, "POST", path+"/chains/grant", map[string]any{"record": rec.Encode()}, w.alice.proof("POST", path+"/chains/grant")); got.Code != http.StatusForbidden || !strings.Contains(got.Body.String(), "grant_refused") {
			t.Fatalf("%s with cutoffs: %d %s", what, got.Code, got.Body)
		}
	}
	bundle, _ := w.dir[w.bob.user.ID].Bundles.Head()
	roster, groupGrant, err := contentkey.PlanBootstrapGroupGrant(contentkey.BootstrapGroupGrantIn{Dev: w.alice.dev, CalendarID: calID, Owner: w.alice.user.ID,
		Root: root, Grants: gc, Dir: w.dir, GroupID: group, FirstMember: w.bob.user.ID, FirstMemberBundle: bundle, Role: "editor"})
	if err != nil {
		t.Fatal(err)
	}
	post("a group while closed", groupGrant, http.StatusForbidden)
	bootstrap := func() *httptest.ResponseRecorder {
		return e2eeReq(t, w.srv, w.alice.sess, "POST", path+"/bootstrap-group-grant", map[string]any{"group_id": group,
			"roster_record": roster.Encode(), "grant_record": groupGrant.Encode()}, w.alice.proof("POST", path+"/bootstrap-group-grant"))
	}
	if boot := bootstrap(); boot.Code != http.StatusForbidden || !strings.Contains(boot.Body.String(), "sharing_unavailable") {
		t.Fatalf("a new group while closed: %d %s", boot.Code, boot.Body)
	}
	w.env.cfg.Tenancy.Sharing = true
	address := func(to string) {
		t.Helper()
		if _, err := w.raw().ExecContext(w.ctx, "UPDATE users SET email = '"+to+"' WHERE id = '"+w.alice.user.ID+"'"); err != nil {
			t.Fatal(err)
		}
	}
	address("alicia@example.com")
	if boot := bootstrap(); boot.Code != http.StatusForbidden || !strings.Contains(boot.Body.String(), "address_changed") {
		t.Fatalf("a new group with keys for another address: %d %s", boot.Code, boot.Body)
	}
	address(w.alice.user.Email)
	if boot := bootstrap(); boot.Code != http.StatusCreated {
		t.Fatalf("a new group while open: %d %s", boot.Code, boot.Body)
	}
	// Whoever joins a group gets what it was granted, so its roster takes nobody new either.
	admBundle, _ := w.dir[w.adm.user.ID].Bundles.Head()
	join := func(what, id string, by *p4Client, want int) {
		t.Helper()
		var roster *contentkey.AuthChain
		if by == w.bob {
			roster = by.fetchRoster(id, root, w.dir)
		}
		member, b := w.adm, admBundle
		if by == w.adm {
			member, b = w.bob, bundle
		}
		rec, err := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: by.dev, GroupID: id, Roster: roster, Root: root, Dir: w.dir, MemberAccount: member.user.ID, MemberBundle: b})
		if err != nil {
			t.Fatal(err)
		}
		at := "/api/e2ee/v1/groups/" + id + "/chains/roster"
		got := e2eeReq(t, w.srv, by.sess, "POST", at, map[string]any{"record": rec.Encode()}, by.proof("POST", at))
		if got.Code != want || (want == http.StatusForbidden) != strings.Contains(got.Body.String(), "sharing_unavailable") {
			t.Fatalf("%s: %d %s, want %d", what, got.Code, got.Body, want)
		}
		in, err := w.st.Groups().GetUserGroups(w.ctx, member.user.ID)
		if err != nil || slices.ContainsFunc(in, func(g *store.Group) bool { return g.ID == id }) != (want == http.StatusCreated) {
			t.Fatalf("%s: groups %v, %v", what, in, err)
		}
	}
	w.env.cfg.Tenancy.Sharing = false
	join("into a group with a grant while closed", group, w.bob, http.StatusForbidden)
	w.env.cfg.Tenancy.Sharing = true
	join("into a group with a grant while open", group, w.bob, http.StatusCreated)
	w.env.cfg.Tenancy.Sharing = false
	if err := w.st.Groups().CreateGroup(w.ctx, &store.Group{ID: "g_p6_plain", DisplayName: "Nothing shared", OrgID: w.env.org}); err != nil {
		t.Fatal(err)
	}
	join("into a group without a grant while closed", "g_p6_plain", w.adm, http.StatusCreated)
	rosters[group] = w.alice.fetchRoster(group, root, w.dir)
	gc = w.alice.fetchGrants(calID, w.alice.user.ID, root, rosters, w.dir)
	kc := w.alice.fetchCalChain(calID, w.alice.user.ID, gc, rosters, w.dir)
	leave, err := contentkey.RequiredRosterRemoveCutoffs(group, nil, root.Policy(), map[string]contentkey.CalendarCutoffHeads{
		calID: {CalendarHead: kc.Heads[0], HasCalHead: true, GrantHead: gc.Heads[0], HasGrantHead: true}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := contentkey.PlanRosterRemove(contentkey.RosterRemoveIn{Dev: w.bob.dev, GroupID: group, Roster: rosters[group], Root: root, MemberAccount: w.adm.user.ID, Cutoffs: leave})
	if err != nil {
		t.Fatal(err)
	}
	if res := w.bob.postRoster(group, out); res.StatusCode != http.StatusCreated {
		t.Fatalf("out of a group while closed: %d", res.StatusCode)
	}
	join("back into it while closed", group, w.bob, http.StatusForbidden)
	rosters[group] = w.alice.fetchRoster(group, root, w.dir)
	gc = w.alice.fetchGrants(calID, w.alice.user.ID, root, rosters, w.dir)

	post("a lower role while closed", grant(w.bob, "reader", cut()...), http.StatusCreated)
	for kind, target := range map[string]string{"account": w.bob.user.ID, "group": group} {
		revoke, err := contentkey.PlanGrantRevoke(contentkey.GrantRevokeIn{Dev: w.alice.dev, CalendarID: calID, Owner: w.alice.user.ID,
			Grants: gc, Root: root, Rosters: rosters, TargetKind: kind, TargetID: target, Cutoffs: cut()})
		if err != nil {
			t.Fatal(err)
		}
		post("stop sharing with the "+kind+" while closed", revoke, http.StatusCreated)
	}
	rot, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{Dev: w.alice.dev, CalendarID: calID, Owner: w.alice.user.ID,
		Chain: w.alice.fetchCalChain(calID, w.alice.user.ID, gc, rosters, w.dir), Grants: gc, Rosters: rosters, Dir: w.dir, Pins: w.alice.pins})
	if err != nil {
		t.Fatal(err)
	}
	if res := w.alice.postCalPlan(calID, rot); res.StatusCode != http.StatusCreated {
		t.Fatalf("a new key while closed: %d", res.StatusCode)
	}
}

// A calendar ID is client-chosen and ends up in the URLs and export files of everybody the calendar
// is shared with, so its length and characters are bounded at creation (64 bytes, as PostgreSQL
// stores; generated IDs are 40). A hosted server takes only a random UUID, so no name another
// organization could use, or learn the use of, is accepted there.
func TestE2EECreateCalendarBoundsID(t *testing.T) {
	w := newP6World(t)
	w.createFeedCalendar(w.alice, uuid.NewString(), "As the web page makes it", "")
	w.createFeedCalendar(w.alice, "cal_"+uuid.NewString(), "As the server makes it", "")
	v7 := uuid.Must(uuid.NewV7()).String()
	path := "/api/e2ee/v1/calendars"
	for _, id := range []string{"cal_board", "Cal-1.b_2", v7, strings.ToUpper(uuid.NewString()), "cal_cal_" + uuid.NewString(), "tasks_" + uuid.NewString(),
		"cal_" + strings.Repeat("a", 61), ".", "..", "a/b", "a b", "a%2e", "a\\b", "cal_é", "a\x00"} {
		plan, err := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{Dev: w.alice.dev, CalendarID: id, Owner: w.alice.user.ID, Dir: w.dir, Pins: w.alice.pins})
		if err != nil {
			t.Fatal(err)
		}
		meta, err := plan.CalendarKey.SealCalendarMeta(string(w.env.org), "Refused", "")
		if err != nil {
			t.Fatal(err)
		}
		rec := e2eeReq(t, w.srv, w.alice.sess, "POST", path, map[string]any{
			"id": id, "components": []string{"VEVENT"}, "sealed_metadata": meta,
			"chain_record": plan.Record.Encode(), "wrap_record": plan.Wraps[0].Record.Encode(), "wrapped_seed": plan.Wraps[0].Ciphertext,
		}, w.alice.proof("POST", path))
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "invalid_id") {
			t.Errorf("calendar ID %q: %d %s, want 422 invalid_id", id, rec.Code, rec.Body.String())
		}
	}
}

// A browser's enrollment creates the first calendar and task list under the same rule.
func TestWebEnrollmentBoundsCalendarIDs(t *testing.T) {
	srv, st, cfg := newHostedTestServer(t)
	env := p4Env{t: t, srv: srv, st: st, cfg: cfg, org: "org-a"}
	u := isolationUser(t, st, "member-a", "user", env.org)
	for _, ids := range [][]string{{"..", uuid.NewString()}, {uuid.NewString(), "."}, {"cal a", uuid.NewString()}, {uuid.NewString(), "tasks"}} {
		p := env.prepareWebEnrollment(u, ids...)
		if w := e2eeReq(t, srv, p.session, "POST", "/api/e2ee/v1/accounts/me/enroll", p.body, nil); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_parts") {
			t.Errorf("enrollment with %q: %d %s", ids, w.Code, w.Body)
		}
	}
	p := env.prepareWebEnrollment(u, uuid.NewString(), "cal_"+uuid.NewString())
	if w := e2eeReq(t, srv, p.session, "POST", "/api/e2ee/v1/accounts/me/enroll", p.body, nil); w.Code != http.StatusCreated {
		t.Errorf("enrollment: %d %s", w.Code, w.Body)
	}
}

// Unsubscribing removes the calendar with its events, history and keys. Only its owner can, and only
// a subscribed calendar goes this way.
func TestE2EEUnsubscribe(t *testing.T) {
	w := newP6World(t)
	calID, own := api.CalendarIDForTest("unsub"), api.CalendarIDForTest("own")
	w.createFeedCalendar(w.alice, calID, "Feed", "")
	w.createFeedCalendar(w.alice, own, "Mine", "")
	if rec := w.subscribe(w.alice, map[string]any{"calendar_id": calID, "url": w.link}); rec.Code != http.StatusCreated {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body)
	}
	del := func(c *p4Client, id string) int {
		t.Helper()
		return e2eeReq(t, w.srv, c.sess, "DELETE", "/api/subscriptions/"+id, nil, c.proof("DELETE", "/api/subscriptions/"+id)).Code
	}
	rows := func() (n int) {
		t.Helper()
		for _, table := range []string{"calendar_subscriptions", "calendar_objects", "calendar_changes", "worker_keys", "calendar_keys", "calendar_chain_records"} {
			var one int
			if err := w.raw().QueryRowContext(w.ctx, `SELECT COUNT(*) FROM `+table+` WHERE calendar_id = '`+calID+`'`).Scan(&one); err != nil {
				t.Fatal(err)
			}
			if n += one; one == 0 {
				t.Logf("%s holds nothing of the calendar", table)
			}
		}
		return n
	}
	if rows() == 0 {
		t.Fatal("nothing stored for the subscription")
	}
	if got := del(w.bob, calID); got != http.StatusNotFound {
		t.Errorf("somebody else's: %d, want 404", got)
	}
	if got := del(w.alice, own); got != http.StatusNotFound {
		t.Errorf("a calendar of one's own: %d, want 404", got)
	}
	if _, err := w.st.Calendars().GetSubscription(w.ctx, calID); err != nil {
		t.Fatalf("a refused request removed it: %v", err)
	}
	if got := del(w.alice, calID); got != http.StatusNoContent {
		t.Fatalf("unsubscribe: %d", got)
	}
	if n := rows(); n != 0 {
		t.Errorf("%d rows of the calendar are left", n)
	}
	if list := e2eeReq(t, w.srv, w.alice.sess, "GET", "/api/e2ee/v1/calendars", nil, nil).Body.String(); strings.Contains(list, calID) || !strings.Contains(list, own) {
		t.Errorf("calendars after unsubscribing: %s", list)
	}
	if got := del(w.alice, calID); got != http.StatusNotFound {
		t.Errorf("a second time: %d, want 404", got)
	}
}
