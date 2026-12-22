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

// age moves org-c's last answer past store.OrgFresh, as an unreachable KyIdentity does.
func (c *customerOrg) age(t *testing.T) {
	t.Helper()
	orgExec(t, c.w.cfg, `UPDATE orgs SET seen_at = ? WHERE id = 'org-c'`, time.Now().Unix()-int64(store.OrgFresh.Seconds())-1)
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

// With KyIdentity unreachable past store.OrgFresh, an org whose last answer serves is unknown,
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

// A confirmed answer ends sessions as before, also when it is old: an org whose last answer is
// suspended stops, and the web and native sessions are revoked.
func TestAStaleSuspendedOrgStillEndsSessions(t *testing.T) {
	t.Parallel()
	c := newCustomerOrg(t)
	c.answer(t, "suspended")
	c.age(t)
	if r := c.webGet(t, "/api/calendars"); r.Code != http.StatusUnauthorized {
		t.Errorf("web session of a stale suspended org: %d %s", r.Code, r.Body.String())
	}
	if r := c.nativeGet(t, "/api/calendars"); r.Code != http.StatusUnauthorized || codeOf(t, r.Body.Bytes()) != "session_revoked" {
		t.Errorf("native session of a stale suspended org: %d %s", r.Code, r.Body.String())
	}
	if r := invite(t, c.w.srv, "sub-dave", "inv-dave-s"); r.Code != 404 || codeOf(t, r.Body.Bytes()) != "no_user" {
		t.Errorf("KyPost for a stale suspended org: %d %s", r.Code, r.Body.String())
	}
	c.answer(t, "active")
	if r := c.webGet(t, "/api/calendars"); r.Code != http.StatusUnauthorized {
		t.Errorf("the web session came back with the resume: %d", r.Code)
	}
	if r := c.nativeGet(t, "/api/calendars"); r.Code != http.StatusUnauthorized {
		t.Errorf("the native session came back with the resume: %d", r.Code)
	}
}

// After a restore the org rows are 'stale' until the first poll answers: unknown, so a booking
// page and a sign-in wait instead of answering as for nobody.
func TestARestoredOrgWaitsForItsFirstPoll(t *testing.T) {
	t.Parallel()
	c := newCustomerOrg(t)
	cals, err := c.w.st.Calendars().ListCalendarsByOwner(context.Background(), "user", "usr_dave")
	if err != nil || len(cals) == 0 {
		t.Fatalf("dave's calendars: %v %v", cals, err)
	}
	r := call(t, c.w.srv, "POST", "/api/booking-types", strings.Replace(c.w.typeBody(true), c.w.cal, cals[0].ID, 1), c.web)
	if r.Code != 201 {
		t.Fatalf("dave's booking type: %d %s", r.Code, r.Body.String())
	}
	var typ struct{ Slug string }
	_ = json.Unmarshal(r.Body.Bytes(), &typ)
	page := func() *httptest.ResponseRecorder { return call(t, c.w.srv, "GET", "/api/book/"+typ.Slug, "", nil) }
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
