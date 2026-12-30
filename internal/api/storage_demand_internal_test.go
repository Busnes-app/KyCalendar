package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// storagePools is KyIdentity's side of the storage reports: each org's own pool, of which a report
// gets what it asks for as far as there is room.
type storagePools struct {
	mu      sync.Mutex
	size    map[string]int64
	reports []suitedir.StorageReport // since the last take
}

func (p *storagePools) resize(org string, size int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.size[org] = size
}

// take returns the reports received since the last take, by org.
func (p *storagePools) take() map[string]suitedir.StorageReport {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]suitedir.StorageReport{}
	for _, r := range p.reports {
		out[r.OrgID] = r
	}
	p.reports = nil
	return out
}

func (p *storagePools) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/suite/storage" {
		http.NotFound(w, r)
		return
	}
	var in struct {
		Reports []suitedir.StorageReport `json:"reports"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reports = append(p.reports, in.Reports...)
	results := []map[string]any{}
	for _, v := range in.Reports {
		grant := max(0, min(v.WantBytes, p.size[v.OrgID]-v.UsedBytes))
		results = append(results, map[string]any{"org_id": v.OrgID, "result": "ok", "seq": v.Seq, "ceiling_bytes": v.UsedBytes + grant,
			"ttl_seconds": 900, "pool_bytes": p.size[v.OrgID], "org_used_bytes": v.UsedBytes})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
}

// poolMember is a signed-in person of one org with their calendar.
type poolMember struct {
	t             *testing.T
	s             *Server
	user, cal     string
	session, csrf *http.Cookie
	files         int
}

// poolServer is a multi-tenant server with the calendar limits config.Load gives one: none of its
// own, so only the org's storage bounds a save.
func poolServer(t *testing.T, pools *storagePools, orgs ...string) (*Server, *signingIdP) {
	t.Helper()
	states := map[string]string{}
	for _, org := range orgs {
		states[org] = "active"
	}
	s, idp := multiTenantSignIn(t, "org-staff", states)
	s.config.Calendar.MaxBytesPerUser, s.config.Calendar.MaxBytesTotal = 0, 0
	idp.suite = pools.ServeHTTP
	return s, idp
}

func newPoolMember(t *testing.T, s *Server, idp *signingIdP, org, sub string) *poolMember {
	t.Helper()
	idp.extra = map[string]any{"org_id": org}
	m := &poolMember{t: t, s: s}
	for _, c := range ssoLogin(t, s, idp, sub, "sid-"+sub).Result().Cookies() {
		switch c.Name {
		case auth.SessionCookieName:
			m.session = c
		case auth.CSRFCookieName:
			m.csrf = c
		}
	}
	if m.session == nil || m.csrf == nil {
		t.Fatalf("%s is not signed in", sub)
	}
	if code, body := m.do(http.MethodGet, "/api/calendars", ""); code != http.StatusOK {
		t.Fatalf("calendars: %d %s", code, body)
	}
	u, err := s.store.Users().GetUserBySSO(context.Background(), "kysignon", sub)
	if err != nil {
		t.Fatal(err)
	}
	cals, err := s.store.Calendars().ListCalendarsByOwner(context.Background(), "user", u.ID)
	if err != nil || len(cals) == 0 {
		t.Fatalf("calendars: %v %v", cals, err)
	}
	m.user, m.cal = u.ID, cals[0].ID
	return m
}

func (m *poolMember) do(method, path, body string) (int, string) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(auth.HeaderCSRF, m.csrf.Value)
	req.AddCookie(m.session)
	req.AddCookie(m.csrf)
	w := httptest.NewRecorder()
	m.s.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// save creates an event as the web app does.
func (m *poolMember) save() (int, string) {
	return m.do(http.MethodPost, "/api/calendars/"+m.cal+"/events",
		`{"title":"One more","start":"2026-06-01T10:00:00Z","end":"2026-06-01T11:00:00Z","zone":"UTC"}`)
}

// put stores an object of n bytes.
func (m *poolMember) put(n int) error {
	m.files++
	name := fmt.Sprintf("%s-%d", m.cal, m.files)
	head, tail := "BEGIN:VCALENDAR\r\nX-PAD:", "\r\nEND:VCALENDAR\r\n"
	data := append([]byte(head), bytes.Repeat([]byte("a"), n-len(head)-len(tail))...)
	_, err := m.s.store.Calendars().PutObject(context.Background(), &store.CalendarObject{CalendarID: m.cal, Name: name + ".ics",
		Component: "VEVENT", UID: name, Data: append(data, tail...)}, "", false, store.OwnerLimits{})
	return err
}

// fill stores objects until fewer than 100 bytes of the org's room are left, less than any event takes.
func (m *poolMember) fill() {
	m.t.Helper()
	for n := 1<<20 - 4096; n >= 100; {
		if m.files == 200 {
			m.t.Fatal("200 objects stored and still no end of the room")
		}
		if err := m.put(n); errors.Is(err, store.ErrQuotaExceeded) {
			n /= 2
		} else if err != nil {
			m.t.Fatal(err)
		}
	}
}

func (m *poolMember) wantSave(when string, code int) {
	m.t.Helper()
	got, body := m.save()
	if got != code || code == http.StatusInsufficientStorage && !strings.Contains(body, `"reason":"org_pool"`) {
		m.t.Fatalf("%s: want %d, got %d %s", when, code, got, body)
	}
}

func (s *Server) wantStoragePass(t *testing.T) {
	t.Helper()
	if err := s.syncStoragePool(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A save refused because the org's grant is used up leaves a report due that asks for more room,
// and the same save passes once KyIdentity has given it.
func TestARefusedSaveAsksForMoreRoom(t *testing.T) {
	ctx := context.Background()
	const base = 64 << 20 // written out: what an org asks for at rest

	t.Run("whole grant used", func(t *testing.T) {
		pools := &storagePools{size: map[string]int64{poolOrgTest: 1 << 30}}
		s, idp := poolServer(t, pools, poolOrgTest)
		m := newPoolMember(t, s, idp, poolOrgTest, "ada")
		s.wantStoragePass(t)
		if r := pools.take()[poolOrgTest]; r.WantBytes != base {
			t.Fatalf("first report: %+v", r)
		}
		m.fill()
		m.wantSave("with the grant used up", http.StatusInsufficientStorage)
		if !s.SyncStorageRefresh(ctx) { // the job that runs every five seconds
			t.Fatal("nothing was due after a refused save")
		}
		if r := pools.take()[poolOrgTest]; r.WantBytes <= base {
			t.Fatalf("a full org asked for no more than one at rest: %+v", r)
		}
		m.wantSave("after the answer", http.StatusCreated)
	})

	// KyIdentity had less than was asked for. The save asks for nothing by itself then: every full
	// pass, once a minute, asks again until the whole amount is granted.
	t.Run("part of what was asked for", func(t *testing.T) {
		pools := &storagePools{size: map[string]int64{poolOrgTest: 0}}
		s, idp := poolServer(t, pools, poolOrgTest)
		m := newPoolMember(t, s, idp, poolOrgTest, "ada")
		s.wantStoragePass(t)
		m.wantSave("with an empty pool", http.StatusInsufficientStorage)
		s.wantStoragePass(t)
		if r := pools.take()[poolOrgTest]; r.Seq != 2 || r.WantBytes != base {
			t.Fatalf("not asked again: %+v", r)
		}
		m.wantSave("with the pool still empty", http.StatusInsufficientStorage)
		pools.resize(poolOrgTest, 1<<30)
		s.wantStoragePass(t)
		m.wantSave("after the pool grew", http.StatusCreated)
	})
}

// Two full orgs whose people save at the same moment both ask in the same pass, and each gets the
// room of its own pool: one's need neither takes from the other nor gives to it.
func TestTwoOrgsAskingAtOnceGetTheirOwnRoom(t *testing.T) {
	ctx := context.Background()
	const first, large, small = 2 << 20, 40 << 20, 3 << 20
	pools := &storagePools{size: map[string]int64{poolOrgTest: first, poolOtherTest: first}}
	s, idp := poolServer(t, pools, poolOrgTest, poolOtherTest)
	ada := newPoolMember(t, s, idp, poolOrgTest, "ada")
	ben := newPoolMember(t, s, idp, poolOtherTest, "ben")
	both := func(do func(m *poolMember)) {
		var wg sync.WaitGroup
		for _, m := range []*poolMember{ada, ben} {
			wg.Add(1)
			go func() { defer wg.Done(); do(m) }()
		}
		wg.Wait()
	}
	saves := func(when string, code int) {
		t.Helper()
		var mu sync.Mutex
		got := map[string]string{}
		both(func(m *poolMember) {
			c, body := m.save()
			mu.Lock()
			defer mu.Unlock()
			if c != code {
				got[m.cal] = fmt.Sprint(c, " ", body)
			}
		})
		if len(got) > 0 {
			t.Fatalf("%s: want %d from both, got %v", when, code, got)
		}
	}
	s.wantStoragePass(t)
	ada.fill()
	ben.fill()
	saves("both full", http.StatusInsufficientStorage)

	pools.resize(poolOrgTest, large)
	pools.resize(poolOtherTest, small)
	pools.take()
	if !s.SyncStorageRefresh(ctx) {
		t.Fatal("nothing was due after refused saves")
	}
	if got := pools.take(); len(got) != 2 {
		t.Fatalf("asked in one pass: %+v", got)
	}
	saves("after one pass", http.StatusCreated)

	// Each may use its own pool to the end, and no more.
	both(func(m *poolMember) {
		for m.put(512<<10) == nil {
		}
	})
	for _, c := range []struct {
		m    *poolMember
		pool int64
	}{{ada, large}, {ben, small}} {
		sizes, err := s.store.Users().StoredBytes(ctx, []string{c.m.user})
		if err != nil {
			t.Fatal(err)
		}
		if used := sizes[c.m.user]; used > c.pool || used < c.pool-(512<<10) {
			t.Fatalf("%d bytes stored in a pool of %d", used, c.pool)
		}
	}
}
