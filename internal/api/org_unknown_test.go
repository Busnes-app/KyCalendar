package api_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/kypost"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// orgExec runs q (with ? placeholders) on cfg's database, as a mirror poll or a restore would.
func orgExec(t *testing.T, cfg *config.Config, q string, args ...any) {
	t.Helper()
	driver := "sqlite"
	if cfg.Database.Driver == "postgres" {
		driver = "pgx"
		for i := 1; strings.Contains(q, "?"); i++ {
			q = strings.Replace(q, "?", fmt.Sprintf("$%d", i), 1)
		}
	}
	db, err := sql.Open(driver, cfg.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

// customerOrg is org "org-c", a customer org whose KyIdentity answer ages (the default org never
// does), with dave, an everyday KyIdentity account holding a web and a native session, and erin, a
// password account.
type customerOrg struct {
	w      *bookingWorld
	web    *http.Cookie
	native string // bearer token
	dave   kypost.User
	events int
}

func newCustomerOrg(t *testing.T) *customerOrg {
	t.Helper()
	w := newBookingWorld(t)
	ctx := context.Background()
	orgExec(t, w.cfg, `INSERT INTO orgs (id, status, enabled, seen_at, pool_since) VALUES ('org-c', 'active', TRUE, ?, ?)`, time.Now().Unix(), time.Now().Unix())
	orgExec(t, w.cfg, `INSERT INTO org_usage_buckets (org_id, bucket, bytes) VALUES ('org-c', 0, 0)`)
	dave := &store.User{ID: "usr_dave", OrgID: "org-c", Username: "dave", Email: "dave@example.com", Role: "user", Status: "active",
		SSOProvider: "kysignon", SSOSubject: "sub-dave", SSOIssuer: "kyidentity https://id.example"}
	if err := w.st.Users().CreateUser(ctx, dave); err != nil {
		t.Fatal(err)
	}
	if err := scheduling.EnsureDefault(ctx, w.st, dave.ID, 0); err != nil {
		t.Fatal(err)
	}
	hash, err := testPasswordHash()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.st.Users().CreateUser(ctx, &store.User{ID: "usr_erin", OrgID: "org-c", Username: "erin", PasswordHash: hash, Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	c := &customerOrg{w: w, web: sessionFor(t, w.st, dave), native: "native-dave", dave: kypost.User{Sub: "sub-dave", Issuer: "https://id.example"}}
	now := time.Now().UTC()
	if err := w.st.Sessions().CreateSession(ctx, &store.Session{TokenHash: crypto.SHA256Hex([]byte(c.native)), UserID: dave.ID, CreatedAt: now,
		ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(time.Hour), Native: true}, dave.Credentials()); err != nil {
		t.Fatal(err)
	}
	return c
}

// age moves org-c's last answer past the 24 hours of store.OrgFresh, as an unreachable KyIdentity
// does.
func (c *customerOrg) age(t *testing.T) { t.Helper(); c.seenAgo(t, 24*time.Hour+time.Second) }

func (c *customerOrg) seenAgo(t *testing.T, ago time.Duration) {
	t.Helper()
	orgExec(t, c.w.cfg, `UPDATE orgs SET seen_at = ? WHERE id = 'org-c'`, time.Now().Add(-ago).Unix())
}

// answer stamps org-c with a fresh answer of status, as a complete poll does.
func (c *customerOrg) answer(t *testing.T, status string) {
	t.Helper()
	orgExec(t, c.w.cfg, `UPDATE orgs SET status = ?, seen_at = ? WHERE id = 'org-c'`, status, time.Now().Unix())
}

func (c *customerOrg) webGet(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	return call(t, c.w.srv, "GET", path, "", c.web)
}

func (c *customerOrg) nativeGet(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer "+c.native)
	rec := httptest.NewRecorder()
	c.w.srv.ServeHTTP(rec, req)
	return rec
}

func (c *customerOrg) login(t *testing.T) int {
	t.Helper()
	body := []byte(`{"username":"erin","password":"` + testPassword + `"}`)
	req := httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder() // once: serveLogin would retry the 503 under test
	c.w.srv.ServeHTTP(rec, req)
	return rec.Code
}

// invite is KyPost delivering an outside invitation for sub as event id.
func invite(t *testing.T, srv http.Handler, sub, id string) *httptest.ResponseRecorder {
	t.Helper()
	ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:" + id + "\r\nDTSTAMP:20261101T000000Z\r\n" +
		"DTSTART:20261112T090000Z\r\nDTEND:20261112T100000Z\r\nSUMMARY:Supplier call\r\nORGANIZER:mailto:frank@example.org\r\n" +
		"ATTENDEE;RSVP=TRUE:mailto:dave@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	in := kypost.InboundRequest{User: kypost.User{Sub: sub, Issuer: "https://id.example"}, From: "frank@example.org", DKIMAligned: true, ICS: ics}
	return signedPost(t, srv, "/api/itip/inbound", kypost.EventInbound, id, in)
}

// waits fails t unless r is the 503 that keeps every credential: code unavailable, a Retry-After.
func waits(t *testing.T, what string, r *httptest.ResponseRecorder) {
	t.Helper()
	if r.Code != http.StatusServiceUnavailable || codeOf(t, r.Body.Bytes()) != "unavailable" || r.Header().Get("Retry-After") == "" {
		t.Errorf("%s: %d %q Retry-After %q, want 503 unavailable", what, r.Code, r.Body.String(), r.Header().Get("Retry-After"))
	}
	for _, ck := range r.Result().Cookies() {
		if ck.Name == auth.SessionCookieName || ck.Name == auth.CSRFCookieName {
			t.Errorf("%s: set cookie %s", what, ck.Name)
		}
	}
}

// With KyIdentity unreachable for up to 24 hours (store.OrgFresh) everything goes on: web and native
// sessions, sign-in and invitations from KyPost. Past that, an org whose last answer serves is unknown,
// not stopped: the same web and native sessions get 503 and work again once a poll answers, and
// an invitation KyPost delivers meanwhile gets 503 and is taken when KyPost sends it again under
// the same event ID. Sign-in waits the same way. An account KyCalendar does not have is still
// no_user.
func TestAStaleOrgWaitsAndKeepsItsSessions(t *testing.T) {
	t.Parallel()
	c := newCustomerOrg(t)
	if r := c.webGet(t, "/api/calendars"); r.Code != 200 {
		t.Fatalf("control: web %d %s", r.Code, r.Body.String())
	}
	if r := c.nativeGet(t, "/api/calendars"); r.Code != 200 {
		t.Fatalf("control: native %d %s", r.Code, r.Body.String())
	}
	if r := invite(t, c.w.srv, "sub-nobody", "inv-nobody-1"); r.Code != 404 || codeOf(t, r.Body.Bytes()) != "no_user" {
		t.Fatalf("control: KyPost for nobody %d %s", r.Code, r.Body.String())
	}

	c.seenAgo(t, 24*time.Hour-time.Minute)
	if r := c.webGet(t, "/api/calendars"); r.Code != 200 {
		t.Errorf("web session a minute inside 24 hours: %d %s", r.Code, r.Body.String())
	}
	if r := c.nativeGet(t, "/api/calendars"); r.Code != 200 {
		t.Errorf("native session a minute inside 24 hours: %d %s", r.Code, r.Body.String())
	}
	if r := invite(t, c.w.srv, "sub-dave", "inv-dave-0"); r.Code != 200 || !strings.Contains(r.Body.String(), "pending") {
		t.Errorf("KyPost invitation a minute inside 24 hours: %d %s", r.Code, r.Body.String())
	}
	if got := c.login(t); got != http.StatusOK {
		t.Errorf("password sign-in a minute inside 24 hours: %d", got)
	}

	c.age(t)
	waits(t, "web session", c.webGet(t, "/api/calendars"))
	waits(t, "web /api/auth/me", c.webGet(t, "/api/auth/me"))
	waits(t, "native session", c.nativeGet(t, "/api/calendars"))
	waits(t, "KyPost invitation", invite(t, c.w.srv, "sub-dave", "inv-dave-1"))
	if got := c.login(t); got != http.StatusServiceUnavailable {
		t.Errorf("password sign-in: %d", got)
	}
	// Another org's booking page still answers, and leaves dave's session token alone.
	if r := c.webGet(t, "/api/book/"+c.w.slug); r.Code != 200 || len(r.Result().Cookies()) != 0 {
		t.Errorf("bob's booking page for dave: %d, cookies %v", r.Code, r.Result().Cookies())
	}
	if r := invite(t, c.w.srv, "sub-nobody", "inv-nobody-2"); r.Code != 404 || codeOf(t, r.Body.Bytes()) != "no_user" {
		t.Errorf("KyPost for nobody while stale: %d %s", r.Code, r.Body.String())
	}

	c.answer(t, "active")
	if r := c.webGet(t, "/api/calendars"); r.Code != 200 {
		t.Errorf("web session after the poll: %d %s", r.Code, r.Body.String())
	}
	if r := c.nativeGet(t, "/api/calendars"); r.Code != 200 {
		t.Errorf("native session after the poll: %d %s", r.Code, r.Body.String())
	}
	if r := invite(t, c.w.srv, "sub-dave", "inv-dave-1"); r.Code != 200 || !strings.Contains(r.Body.String(), "pending") {
		t.Errorf("KyPost's retry of the invitation after the poll: %d %s", r.Code, r.Body.String())
	}
	if got := c.login(t); got != http.StatusOK {
		t.Errorf("password sign-in after the poll: %d", got)
	}
}

// An answer recorded while the database's clock was two hours ahead: once the clock is corrected it
// proves nothing, or it would serve for 26 hours. The sessions wait and work again after the next one.
func TestAnAnswerFromTheFutureWaitsAndKeepsItsSessions(t *testing.T) {
	t.Parallel()
	c := newCustomerOrg(t)
	c.seenAgo(t, -2*time.Hour)
	waits(t, "web session", c.webGet(t, "/api/calendars"))
	waits(t, "native session", c.nativeGet(t, "/api/calendars"))
	waits(t, "KyPost invitation", invite(t, c.w.srv, "sub-dave", "inv-dave-ahead"))
	if got := c.login(t); got != http.StatusServiceUnavailable {
		t.Errorf("password sign-in: %d", got)
	}
	c.answer(t, "active")
	if r := c.webGet(t, "/api/calendars"); r.Code != 200 {
		t.Errorf("web session after the next answer: %d %s", r.Code, r.Body.String())
	}
	if r := c.nativeGet(t, "/api/calendars"); r.Code != 200 {
		t.Errorf("native session after the next answer: %d %s", r.Code, r.Body.String())
	}
}

// A confirmed stop counts also when it is old: an org whose last answer is suspended is refused as
// org_not_active, not told to wait, and its web and native sessions come back with the resume.
func TestAStaleSuspendedOrgIsRefusedAndKeepsItsSessions(t *testing.T) {
	t.Parallel()
	c := newCustomerOrg(t)
	c.answer(t, "suspended")
	c.age(t)
	if r := c.webGet(t, "/api/calendars"); r.Code != http.StatusForbidden || codeOf(t, r.Body.Bytes()) != "org_not_active" {
		t.Errorf("web session of a stale suspended org: %d %s", r.Code, r.Body.String())
	}
	if r := c.nativeGet(t, "/api/calendars"); r.Code != http.StatusForbidden || codeOf(t, r.Body.Bytes()) != "org_not_active" {
		t.Errorf("native session of a stale suspended org: %d %s", r.Code, r.Body.String())
	}
	if r := invite(t, c.w.srv, "sub-dave", "inv-dave-s"); r.Code != 404 || codeOf(t, r.Body.Bytes()) != "no_user" {
		t.Errorf("KyPost for a stale suspended org: %d %s", r.Code, r.Body.String())
	}
	c.answer(t, "active")
	if r := c.webGet(t, "/api/calendars"); r.Code != http.StatusOK {
		t.Errorf("the web session after the resume: %d", r.Code)
	}
	if r := c.nativeGet(t, "/api/calendars"); r.Code != http.StatusOK {
		t.Errorf("the native session after the resume: %d", r.Code)
	}
}

// After a restore the org rows are 'stale' until the first poll answers: unknown, so a booking
// page and a sign-in wait instead of answering as for nobody.
func TestARestoredOrgWaitsForItsFirstPoll(t *testing.T) {
	t.Parallel()
	c := newCustomerOrg(t)
	slug := c.bookingPage(t, true)
	page := func() *httptest.ResponseRecorder { return call(t, c.w.srv, "GET", "/api/book/"+slug, "", nil) }
	if r := page(); r.Code != 200 {
		t.Fatalf("control: page %d", r.Code)
	}
	c.answer(t, "stale") // what ResetAfterRestore leaves
	waits(t, "booking page", page())
	if got := c.login(t); got != http.StatusServiceUnavailable {
		t.Errorf("password sign-in: %d", got)
	}
	waits(t, "KyPost invitation", invite(t, c.w.srv, "sub-dave", "inv-dave-r"))
	c.answer(t, "active")
	if r := page(); r.Code != 200 {
		t.Errorf("page after the poll: %d", r.Code)
	}
}

// bookingPage is a new booking type of dave's, on his calendar, and its slug.
func (c *customerOrg) bookingPage(t *testing.T, enabled bool) string {
	t.Helper()
	cals, err := c.w.st.Calendars().ListCalendarsByOwner(context.Background(), "user", "usr_dave")
	if err != nil || len(cals) == 0 {
		t.Fatalf("dave's calendars: %v %v", cals, err)
	}
	r := call(t, c.w.srv, "POST", "/api/booking-types", strings.Replace(c.w.typeBody(enabled), c.w.cal, cals[0].ID, 1), c.web)
	if r.Code != 201 {
		t.Fatalf("dave's booking type: %d %s", r.Code, r.Body.String())
	}
	var typ struct{ Slug string }
	_ = json.Unmarshal(r.Body.Bytes(), &typ)
	return typ.Slug
}

// A guest's confirm and manage links wait while the host's org is unknown: confirming,
// viewing, rescheduling and cancelling get 503 and change nothing, and the same link works once
// a poll answers. A wrong token, and a link once the org is confirmed stopped, stay 404.
func TestABookingLinkWaitsWhileTheOrgIsUnknown(t *testing.T) {
	t.Parallel()
	c := newCustomerOrg(t)
	slug := c.bookingPage(t, true)
	v := newVisitor()
	start := lasting(t, v.page(t, c.w, slug).Slots)[0].Start
	if r := v.do(t, c.w.srv, "POST", "/api/book/"+slug+"/hold", holdBody(start, "carol@example.net")); r.Code != 202 {
		t.Fatalf("hold: %d %s", r.Code, r.Body.String())
	}
	id, token := linkIn(t, confirmLink, c.w.fake.take()[0].ICS)
	objects := func() []*store.CalendarObject {
		t.Helper()
		cals, _ := c.w.st.Calendars().ListCalendarsByOwner(context.Background(), "user", "usr_dave")
		objs, err := c.w.st.Calendars().ListObjects(context.Background(), cals[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		return objs
	}

	c.age(t)
	waits(t, "confirm view", v.do(t, c.w.srv, "POST", "/api/book/confirm/view", linkJSON(id, token)))
	waits(t, "confirm", v.do(t, c.w.srv, "POST", "/api/book/confirm", linkJSON(id, token)))
	if r := v.do(t, c.w.srv, "POST", "/api/book/confirm", linkJSON(id, strings.Repeat("0", 64))); r.Code != 404 {
		t.Errorf("wrong confirm token while unknown: %d", r.Code)
	}
	if n := len(objects()); n != 0 {
		t.Fatalf("a waiting confirm wrote %d events", n)
	}
	c.answer(t, "active")
	if r := v.do(t, c.w.srv, "POST", "/api/book/confirm/view", linkJSON(id, token)); r.Code != 200 || !strings.Contains(r.Body.String(), `"status":"held"`) {
		t.Fatalf("confirm view after the poll: %d %s", r.Code, r.Body.String())
	}
	if r := v.do(t, c.w.srv, "POST", "/api/book/confirm", linkJSON(id, token)); r.Code != 200 {
		t.Fatalf("confirm after the poll: %d %s", r.Code, r.Body.String())
	}
	c.w.srv.DeliverScheduled(context.Background())
	mid, mtoken := linkIn(t, manageLink, c.w.fake.take()[0].ICS)
	before := objects()
	if len(before) != 1 {
		t.Fatalf("dave's calendar holds %d events", len(before))
	}
	r := v.do(t, c.w.srv, "POST", "/api/book/manage", linkJSON(mid, mtoken))
	var m struct{ Slots []struct{ Start string } }
	if _ = json.Unmarshal(r.Body.Bytes(), &m); r.Code != 200 || len(m.Slots) == 0 {
		t.Fatalf("manage: %d %s", r.Code, r.Body.String())
	}
	to := m.Slots[len(m.Slots)-1].Start
	reschedule := fmt.Sprintf(`{"id":%q,"token":%q,"start":%q}`, mid, mtoken, to)

	c.age(t)
	waits(t, "manage", v.do(t, c.w.srv, "POST", "/api/book/manage", linkJSON(mid, mtoken)))
	waits(t, "reschedule", v.do(t, c.w.srv, "POST", "/api/book/manage/reschedule", reschedule))
	waits(t, "cancel", v.do(t, c.w.srv, "POST", "/api/book/manage/cancel", linkJSON(mid, mtoken)))
	if r := v.do(t, c.w.srv, "POST", "/api/book/manage", linkJSON(mid, strings.Repeat("0", 64))); r.Code != 404 {
		t.Errorf("wrong manage token while unknown: %d", r.Code)
	}
	if after := objects(); len(after) != 1 || after[0].ETag != before[0].ETag {
		t.Fatalf("a waiting link changed the event: %+v", after)
	}
	c.w.srv.DeliverScheduled(context.Background())
	if sent := c.w.fake.take(); len(sent) != 0 {
		t.Fatalf("a waiting link mailed %+v", sent)
	}
	c.answer(t, "active")
	if r := v.do(t, c.w.srv, "POST", "/api/book/manage/reschedule", reschedule); r.Code != 200 {
		t.Fatalf("reschedule after the poll: %d %s", r.Code, r.Body.String())
	}
	if r := v.do(t, c.w.srv, "POST", "/api/book/manage/cancel", linkJSON(mid, mtoken)); r.Code != 200 {
		t.Fatalf("cancel after the poll: %d %s", r.Code, r.Body.String())
	}
	if n := len(objects()); n != 0 {
		t.Fatalf("the cancelled booking's event stayed: %d", n)
	}

	// A confirmed stop is final for a link, also when the answer is old.
	start = lasting(t, newVisitor().page(t, c.w, slug).Slots)[0].Start
	if r := v.do(t, c.w.srv, "POST", "/api/book/"+slug+"/hold", holdBody(start, "carol@example.net")); r.Code != 202 {
		t.Fatalf("second hold: %d %s", r.Code, r.Body.String())
	}
	id, token = linkIn(t, confirmLink, c.w.fake.take()[0].ICS)
	c.answer(t, "suspended")
	c.age(t)
	if r := v.do(t, c.w.srv, "POST", "/api/book/confirm", linkJSON(id, token)); r.Code != 404 {
		t.Errorf("confirm for a stale suspended org: %d %s", r.Code, r.Body.String())
	}
}

// Only a page that works once KyIdentity answers waits: while the org is unknown a turned-off page,
// a page of an org without booking pages and a page whose host is no longer active stay 404, like
// an address that never existed.
func TestOnlyAWorkingBookingPageWaits(t *testing.T) {
	t.Parallel()
	c := newCustomerOrg(t)
	on, off := c.bookingPage(t, true), c.bookingPage(t, false)
	page := func(slug string) *httptest.ResponseRecorder {
		return call(t, c.w.srv, "GET", "/api/book/"+slug, "", nil)
	}
	c.age(t)
	waits(t, "dave's page", page(on))
	if r := page(off); r.Code != 404 {
		t.Errorf("turned-off page while unknown: %d %s", r.Code, r.Body.String())
	}
	if r := page(strings.Repeat("0", 32)); r.Code != 404 {
		t.Errorf("unknown address: %d", r.Code)
	}
	orgExec(t, c.w.cfg, `UPDATE orgs SET quotas_json = '{"booking_pages":false}' WHERE id = 'org-c'`)
	if r := page(on); r.Code != 404 {
		t.Errorf("page of an org without booking pages while unknown: %d %s", r.Code, r.Body.String())
	}
	orgExec(t, c.w.cfg, `UPDATE orgs SET quotas_json = '{}' WHERE id = 'org-c'`)
	waits(t, "dave's page again", page(on))
	orgExec(t, c.w.cfg, `UPDATE users SET status = 'disabled' WHERE id = 'usr_dave'`)
	if r := page(on); r.Code != 404 {
		t.Errorf("page of an inactive host while unknown: %d %s", r.Code, r.Body.String())
	}
}

// failingUsers is a store whose account lookups by sign-in subject fail on demand.
type failingUsers struct {
	store.Store
	fail atomic.Bool
}

func (f *failingUsers) Users() store.UserStore { return failingUserStore{f.Store.Users(), f} }

type failingUserStore struct {
	store.UserStore
	f *failingUsers
}

func (u failingUserStore) GetUserBySSO(ctx context.Context, provider, subject string) (*store.User, error) {
	if u.f.fail.Load() {
		return nil, errInjected
	}
	return u.UserStore.GetUserBySSO(ctx, provider, subject)
}

// A failed account lookup is no answer: KyPost gets 503, never no_user, and its retry under the
// same event ID is taken.
func TestAKyPostLookupFailureIsRetried(t *testing.T) {
	t.Parallel()
	w := newBookingWorld(t)
	f := &failingUsers{Store: w.st}
	srv := api.NewServer(w.cfg, f)
	t.Cleanup(srv.Close)
	f.fail.Store(true)
	waits(t, "KyPost with a failing lookup", invite(t, srv, "sub-bob", "inv-bob-1"))
	f.fail.Store(false)
	if r := invite(t, srv, "sub-bob", "inv-bob-1"); r.Code != 200 || !strings.Contains(r.Body.String(), "pending") {
		t.Errorf("KyPost's retry after the lookup recovered: %d %s", r.Code, r.Body.String())
	}
}
