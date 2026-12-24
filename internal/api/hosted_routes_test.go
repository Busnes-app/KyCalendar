package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/kypost"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func newHostedTestServer(t *testing.T, opt ...func(*config.Config)) (*api.Server, store.Store, *config.Config) {
	t.Helper()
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
	for _, fn := range opt {
		fn(cfg)
	}
	cfg.Database = testdb.Seeded(t) // the migrations once per process, not per test
	st, err := store.Open(context.Background(), cfg.Database)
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
	t.Cleanup(srv.Close)
	return srv, st, cfg
}

// EE1, F12, round 2 M7/N11: the hosted mux mounts ONLY explicitly allowlisted routes; CalDAV,
// legacy plaintext event/task/calendar/export/import/app-password/encryption/MCP routes are never
// registered, adding an unallowlisted route fails fail-closed, and bare "/" never redirects to
// /.well-known/caldav.
func TestHostedMuxAllowlist(t *testing.T) {
	t.Parallel()
	srv, _, _ := newHostedTestServer(t)
	allow := api.HostedRouteAllowlistForTest()
	routes := api.RoutesForTest(srv)

	for _, r := range routes {
		if !allow[r] {
			t.Errorf("hosted mux registered unallowlisted route %q", r)
		}
	}
	for r := range allow {
		if !slices.Contains(routes, r) {
			t.Errorf("allowlist entry %q was not registered on hosted mux", r)
		}
	}

	// Forbidden plaintext and single-tenant routes must not appear anywhere on the hosted mux.
	forbidden := []string{
		"/dav/", "/.well-known/caldav", "GET /api/export",
		"GET /api/events", "POST /api/calendars/{id}/events", "PUT /api/events/{cal}/{uid}", "DELETE /api/events/{cal}/{uid}", "POST /api/events/{cal}/{uid}/rsvp",
		"GET /api/tasks", "POST /api/calendars/{id}/tasks", "PATCH /api/tasks/{cal}/{uid}", "DELETE /api/tasks/{cal}/{uid}",
		"GET /api/tasks/{cal}/{uid}/images/{n}", "POST /api/tasks/inbox", "GET /api/tasks/areas", "PUT /api/tasks/areas",
		"GET /api/tasks/stats", "GET /api/tasks/insights", "GET /api/tasks/goals", "POST /api/tasks/goals",
		"PUT /api/tasks/goals/{id}", "DELETE /api/tasks/goals/{id}", "GET /api/tasks/goals/{id}/progress",
		"GET /api/tasks/{cal}/{uid}/habit", "GET /api/tasks/prefs", "PUT /api/tasks/prefs", "POST /api/tasks/flag",
		"GET /api/tasks/views", "POST /api/tasks/views", "PUT /api/tasks/views/{id}", "DELETE /api/tasks/views/{id}",
		"POST /api/calendars/{id}/import",
		"POST /api/calendars", "PATCH /api/calendars/{id}", "DELETE /api/calendars/{id}",
		"GET /api/app-passwords", "POST /api/app-passwords", "DELETE /api/app-passwords/{id}", "PATCH /api/app-passwords/{id}",
		"GET /api/encryption", "POST /api/encryption/recovery-code", "POST /api/encryption/setup", "POST /api/encryption/unlock", "POST /api/encryption/end-transition",
		"/mcp", "/scim/v2", "/scim/v2/",
		"/api/auth/login", "POST /api/auth/signin-route", "/api/auth/change-password",
	}
	for _, f := range forbidden {
		if slices.Contains(routes, f) {
			t.Errorf("forbidden plaintext/legacy route %q is registered on hosted mux", f)
		}
	}

	// HTTP probes to unmounted plaintext API routes must return 404 (never 200/401/403).
	for _, probe := range [][2]string{
		{"GET", "/api/export"},
		{"GET", "/api/events"},
		{"POST", "/api/calendars"},
		{"PATCH", "/api/calendars/cal_1"},
		{"POST", "/api/calendars/cal_1/events"},
		{"POST", "/api/calendars/cal_1/tasks"},
		{"POST", "/api/calendars/cal_1/import"},
		{"GET", "/api/tasks"},
		{"POST", "/api/tasks/flag"},
		{"GET", "/api/app-passwords"},
		{"GET", "/api/encryption"},
	} {
		req := httptest.NewRequest(probe[0], probe[1], nil)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("hosted %s %s: got %d, want 404", probe[0], probe[1], w.Code)
		}
	}

	// HTTP probes to mounted /api/e2ee/v1/ routes must reach auth (401), not 404.
	req := httptest.NewRequest("GET", "/api/e2ee/v1/calendars", nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("hosted GET /api/e2ee/v1/calendars unauthenticated: got %d, want 401", w.Code)
	}

	// Bare "/" PROPFIND/REPORT/OPTIONS must NOT redirect to /.well-known/caldav in hosted mode.
	for _, m := range []string{"PROPFIND", "REPORT"} {
		req := httptest.NewRequest(m, "/", nil)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code == http.StatusPermanentRedirect || strings.Contains(w.Header().Get("Location"), "caldav") {
			t.Errorf("hosted %s /: redirected to CalDAV (%d %q)", m, w.Code, w.Header().Get("Location"))
		}
	}

	// Adding a route not on hostedRouteAllowlist fails fail-closed (panics).
	didPanic := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				didPanic = true
			}
		}()
		api.RegisterHostedRouteForTest(srv, "GET /api/unallowlisted-plaintext", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	}()
	if !didPanic {
		t.Fatal("registering an unallowlisted route on the hosted mux did not fail")
	}
}

// Seed the committed bundle and keyring slot for handler tests that start after
// enrollment. These tests exercise subscription validation.
func seedHostedEnrollmentMarkers(t *testing.T, st store.Store, user *store.User) {
	t.Helper()
	org := store.OrgOf(user)
	identity := e2eeHybridKey(t)
	_, bundle := e2eeSignRec(t, contentkey.TypeBundle, string(org),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: user.ID, Version: "1"}, identity,
		[]byte(user.ID), []byte(user.Email), []byte("1"), e2eeEmptyList(t),
		[]byte("1"), identity.Public().Bytes(), []byte("1"), e2eeKemPub(t, 1),
		[]byte("1"), e2eeKemPub(t, 2), e2eeSum32([]byte("device")), e2eeSum32([]byte("slot")), e2eeEmptyList(t))
	err := st.E2EE().AppendChainRecord(t.Context(), org, store.AppendChainRequest{
		ChainKind: "bundle", ScopeID: user.ID, Record: bundle,
		SlotUpserts: []store.E2EEKeySlot{{UserID: user.ID, SlotID: "keyring", Kind: "keyring", Wrapped: []byte("sealed")}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// EE1, EE8, EE23, P3: POST /api/itip/inbound and POST /api/itip/respond refuse plaintext iCalendar
// bodies in hosted mode, and POST /api/subscriptions refuses plaintext name/description.
func TestHostedModeRefusesPlaintextITIPAndSubscriptionMetadata(t *testing.T) {
	t.Parallel()
	srv, st, cfg := newHostedTestServer(t, func(c *config.Config) {
		c.Calendar.KyPostURL = "https://kypost.example"
		c.Calendar.KyPostSecret = kypostSecret
	})
	kp := httptest.NewTLSServer(&fakeKyPost{})
	t.Cleanup(kp.Close)
	srv.StartKyPost(context.Background())
	api.SetKyPostClientForTest(srv, &kypost.Client{BaseURL: kp.URL, Secret: kypostSecret, HTTP: kp.Client()})

	ctx := context.Background()
	u := &store.User{
		ID: "u_bob", Username: "bob", Email: "bob@a.example", Role: "user", Status: "active",
		SSOProvider: "kysignon", SSOSubject: "sub-bob", SSOIssuer: "kyidentity https://id.example", OrgID: "org-a",
	}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	bobUser := kypost.User{Sub: "sub-bob", Issuer: "https://id.example", OrgID: "org-a"}

	plainInvite := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:plain-1\r\nDTSTAMP:20261206T090000Z\r\n" +
		"DTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\nSUMMARY:Confidential Meeting\r\nORGANIZER:mailto:alice@ext.example\r\n" +
		"ATTENDEE;CN=\"Bob Secret\";RSVP=TRUE:mailto:bob@a.example\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

	// 1. POST /api/itip/inbound refuses plaintext iCalendar body in hosted mode,
	//    while an EE3-valid skeleton passes the plaintext gate.
	inReq := kypost.InboundRequest{User: bobUser, From: "alice@ext.example", DKIMAligned: true, ICS: plainInvite}
	w := signedPost(t, srv, "/api/itip/inbound", kypost.EventInbound, "hosted-in-1", inReq)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "plaintext_refused") {
		t.Fatalf("hosted /api/itip/inbound plaintext: got %d %s, want 422 plaintext_refused", w.Code, w.Body.String())
	}
	skelInvite := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:skel-1\r\nDTSTAMP:20261206T090000Z\r\n" +
		"DTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\nORGANIZER:mailto:alice@ext.example\r\n" +
		"ATTENDEE;RSVP=TRUE:mailto:bob@a.example\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	w = signedPost(t, srv, "/api/itip/inbound", kypost.EventInbound, "hosted-in-2", kypost.InboundRequest{User: bobUser, From: "alice@ext.example", DKIMAligned: true, ICS: skelInvite})
	if strings.Contains(w.Body.String(), "plaintext_refused") {
		t.Fatalf("hosted /api/itip/inbound valid EE3 skeleton should pass plaintext gate: got %d %s", w.Code, w.Body.String())
	}

	// 2. POST /api/itip/respond refuses plaintext iCalendar body carrying SUMMARY/CN in hosted mode.
	respReq := kypost.RespondRequest{User: bobUser, UID: "plain-1", Partstat: "ACCEPTED", ICS: plainInvite}
	w = signedPost(t, srv, "/api/itip/respond", kypost.EventRespond, "hosted-resp-1", respReq)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "plaintext_refused") {
		t.Fatalf("hosted /api/itip/respond plaintext: got %d %s, want 422 plaintext_refused", w.Code, w.Body.String())
	}

	// 3. POST /api/subscriptions refuses plaintext name or description in hosted mode (EE1),
	//    and accepts metadata-free bodies past the name check (reaching URL validation).
	seedHostedEnrollmentMarkers(t, st, u)
	tok := "hosted-sub-tok"
	now := time.Now().UTC()
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: crypto.SHA256Hex([]byte(tok)), UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}, store.Credentials{}); err != nil {
		t.Fatal(err)
	}
	postSub := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/subscriptions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok})
		csrf := auth.SessionCSRFToken(cfg.Security.SessionSecret, tok)
		req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: csrf})
		req.Header.Set(auth.HeaderCSRF, csrf)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	w = postSub(`{"url":"https://feed.example/cal.ics","name":"My Secret Feed","description":"Secret"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "plaintext_refused") {
		t.Fatalf("hosted /api/subscriptions plaintext name: got %d %s, want 400 plaintext_refused", w.Code, w.Body.String())
	}
	w = postSub(`{"url":"not-https"}`)
	if strings.Contains(w.Body.String(), "Name is required") || strings.Contains(w.Body.String(), "plaintext_refused") {
		t.Fatalf("hosted /api/subscriptions without name should reach URL check, got %d %s", w.Code, w.Body.String())
	}

	// 4. PATCH /api/subscriptions/{id} also fails closed on plaintext name or description in hosted mode.
	subCal := &store.Calendar{ID: "cal_hosted_sub", OwnerKind: "user", OwnerID: u.ID, Slug: "s-hosted", Name: ""}
	subRow := &store.Subscription{URLSealed: "sealed-url", URLHost: "feed.example", NextCheckAt: now.Add(time.Hour)}
	if err := st.Calendars().CreateSubscribedCalendar(ctx, subCal, subRow, 50, 10); err != nil {
		t.Fatal(err)
	}
	patchSub := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("PATCH", "/api/subscriptions/"+subCal.ID, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok})
		csrf := auth.SessionCSRFToken(cfg.Security.SessionSecret, tok)
		req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: csrf})
		req.Header.Set(auth.HeaderCSRF, csrf)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	for _, body := range []string{
		`{"url":"https://feed.example/cal.ics","name":"Secret"}`,
		`{"url":"https://feed.example/cal.ics","description":"Secret"}`,
	} {
		w = patchSub(body)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "plaintext_refused") {
			t.Fatalf("hosted PATCH /api/subscriptions %s: got %d %s, want 400 plaintext_refused", body, w.Code, w.Body.String())
		}
	}
	w = patchSub(`{"url":"not-https"}`)
	if strings.Contains(w.Body.String(), "plaintext_refused") || w.Code == http.StatusNotFound {
		t.Fatalf("hosted PATCH /api/subscriptions without metadata should reach URL check, got %d %s", w.Code, w.Body.String())
	}
}

func TestHostedListCalendarsBeforeEnrollmentIsReadOnly(t *testing.T) {
	t.Parallel()
	srv, st, cfg := newHostedTestServer(t)
	ctx := context.Background()
	u := &store.User{ID: "member", Username: "member", Email: "member@example.test", Role: "user", Status: "active", OrgID: "org-a",
		SSOProvider: "kysignon", SSOSubject: "member-sub", SSOIssuer: "kyidentity https://id.example"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	session := makeE2EESession(t, st, cfg, u)
	w := e2eeReq(t, srv, session, "GET", "/api/calendars", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/calendars: %d %s", w.Code, w.Body.String())
	}
	calendars, err := st.Calendars().ListCalendarsByOwner(ctx, "user", u.ID)
	if err != nil || len(calendars) != 0 {
		t.Fatalf("hosted list left %d calendars before enrollment: %v", len(calendars), err)
	}
}

// Exercise the registered routes so a newly mounted mutation must pass the same gate.
func TestHostedPreEnrollmentWritesRequireEnrollmentCap(t *testing.T) {
	t.Parallel()
	srv, st, cfg := newHostedTestServer(t)
	ctx := context.Background()
	u := &store.User{ID: "member", Username: "member", Email: "member@example.test", Role: "user", Status: "active", OrgID: "org-a",
		SSOProvider: "kysignon", SSOSubject: "member-sub", SSOIssuer: "kyidentity https://id.example"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	session := makeE2EESession(t, st, cfg, u)
	expand := strings.NewReplacer("{id}", "calendar", "{name}", "item", "{kind}", "pins", "{version}", "1", "{slotId}", "keyring")
	for _, route := range api.RoutesForTest(srv) {
		method, path, ok := strings.Cut(route, " ")
		if !ok || method == http.MethodGet || path == "/api/e2ee/v1/accounts/me/enroll" {
			continue
		}
		if !strings.HasPrefix(path, "/api/e2ee/v1/") && !strings.HasPrefix(path, "/api/booking-types") &&
			!strings.HasPrefix(path, "/api/subscriptions") && path != "/api/calendars/{id}/refresh" {
			continue
		}
		w := e2eeReq(t, srv, session, method, expand.Replace(path), map[string]any{}, nil)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"enrollment_required"`) {
			t.Errorf("%s before enrollment: got %d %s", route, w.Code, w.Body.String())
		}
	}
}
