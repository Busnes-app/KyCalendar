package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// F-2-02, the audit POC inverted: the accounts of one customer org re-importing without pause
// held every server slot, and every other org's import got 503. Now an org holds one slot: its
// second account is told to wait for its own org, and another org still imports.
func TestImportCSVOrgShare(t *testing.T) {
	t.Parallel()
	srv, st, alice, bob := customerMembers(t)
	ctx := t.Context()
	var orgA []*http.Cookie
	for _, name := range []string{"carol", "dave", "erin"} {
		u := &store.User{ID: "usr_" + name, OrgID: "org-a", Username: name, Role: "user", Status: "active",
			Email: name + "@example.com", SSOProvider: "kysignon", SSOSubject: name, SSOIssuer: customerIssuer}
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		if err := scheduling.EnsureDefault(ctx, st, u.ID, 0); err != nil {
			t.Fatal(err)
		}
		orgA = append(orgA, sessionFor(t, st, u))
	}
	cals := map[string]string{}
	for _, name := range []string{"alice", "bob", "carol", "dave", "erin"} {
		cals[name] = personalCalendar(t, st, "usr_"+name).ID
	}
	calOf := func(name string) string { return cals[name] }
	p := pauseWrites(t, srv, st)

	first := startImport(srv, alice, calOf("alice"))
	waitEntered(t, p)
	for i, name := range []string{"carol", "dave", "erin"} {
		w := refused(t, p, startImport(srv, orgA[i], calOf(name)))
		if w.Code != http.StatusConflict || codeOf(t, w.Body.Bytes()) != "org_import_running" || !strings.Contains(w.Body.String(), "your organization") {
			t.Fatalf("%s, org-a's second import: %d %s", name, w.Code, w.Body.String())
		}
	}
	other := startImport(srv, bob, calOf("bob"))
	waitEntered(t, p)

	p.unpause()
	for _, done := range []<-chan *httptest.ResponseRecorder{first, other} {
		if w := <-done; w.Code != http.StatusOK {
			t.Fatalf("import %d %s", w.Code, w.Body.String())
		}
	}
	if code, _ := importInto(t, srv, orgA[0], calOf("carol"), "?tz=UTC", importCSV); code != http.StatusOK {
		t.Fatalf("org-a's slot was not given back: %d", code)
	}
}

// One user's imports are budgeted per hour, so re-importing without pause cannot hold a slot.
func TestImportCSVRateLimit(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	cookie := loginAs(t, srv, st, "ivy", "user")
	call(t, srv, "GET", "/api/calendars", "", cookie)
	cal := personalCalendar(t, st, "usr_ivy").ID
	for i := range api.ImportAttemptsForTest {
		if code, _ := importInto(t, srv, cookie, cal, "?tz=UTC", importCSV); code != http.StatusOK {
			t.Fatalf("import %d: %d", i+1, code)
		}
	}
	w := call(t, srv, "POST", "/api/calendars/"+cal+"/import?tz=UTC", importCSV, cookie)
	if w.Code != http.StatusTooManyRequests || codeOf(t, w.Body.Bytes()) != "import_rate_limited" || w.Header().Get("Retry-After") == "" {
		t.Fatalf("import over the hourly budget: %d %s", w.Code, w.Body.String())
	}
	other := loginAs(t, srv, st, "jo", "user")
	call(t, srv, "GET", "/api/calendars", "", other)
	if code, _ := importInto(t, srv, other, personalCalendar(t, st, "usr_jo").ID, "?tz=UTC", importCSV); code != http.StatusOK {
		t.Fatalf("another user's import: %d", code)
	}
}

// Only an import that takes a slot spends the budget: retrying one the gate refuses (here the
// caller's own running import) must not lock the caller out for the hour.
func TestImportCSVRefusalsCostNoBudget(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	cookie := loginAs(t, srv, st, "ivy", "user")
	call(t, srv, "GET", "/api/calendars", "", cookie)
	cal := personalCalendar(t, st, "usr_ivy").ID
	p := pauseWrites(t, srv, st)
	first := startImport(srv, cookie, cal)
	waitEntered(t, p)
	for range api.ImportAttemptsForTest + 1 {
		if w := refused(t, p, startImport(srv, cookie, cal)); w.Code != http.StatusConflict {
			t.Fatalf("retry while running: %d %s", w.Code, w.Body.String())
		}
	}
	p.unpause()
	if w := <-first; w.Code != http.StatusOK {
		t.Fatalf("first import %d %s", w.Code, w.Body.String())
	}
	if code, _ := importInto(t, srv, cookie, cal, "?tz=UTC", importCSV); code != http.StatusOK {
		t.Fatalf("import after refused retries: %d, want 200", code)
	}
}

// A spent budget is a per-account window, which unauthenticated traffic filling the per-IP
// limiter cannot evict.
func TestImportBudgetSurvivesPruning(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	cookie := loginAs(t, srv, st, "ivy", "user")
	call(t, srv, "GET", "/api/calendars", "", cookie)
	cal := personalCalendar(t, st, "usr_ivy").ID
	for range api.ImportAttemptsForTest {
		importInto(t, srv, cookie, cal, "?tz=UTC", importCSV)
	}
	if !api.FloodAttemptsForTest(srv, 6*api.AttemptsCapForTest) {
		t.Skip("windows live in the database, which evicts nothing")
	}
	if w := call(t, srv, "POST", "/api/calendars/"+cal+"/import?tz=UTC", importCSV, cookie); w.Code != http.StatusTooManyRequests {
		t.Fatalf("import after the limiter was flooded: %d, want 429", w.Code)
	}
}
