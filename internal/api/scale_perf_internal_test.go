package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// TestE2EEChainCacheLRUEvictsOnlyOldest verifies the chain cache defaults to 16,384 entries and
// evicts only the single least-recently-used entry rather than wiping the whole map.
func TestE2EEChainCacheLRUEvictsOnlyOldest(t *testing.T) {
	t.Parallel()
	var def e2eeChainCache
	if got := def.capLimit(); got != 16384 {
		t.Fatalf("default e2eeChainCache capacity = %d, want 16384", got)
	}

	c := e2eeChainCache{maxEntries: 3}
	head := func(seq uint64) e2eeChainHead {
		var h [32]byte
		h[0] = byte(seq)
		return e2eeChainHead{seq: seq, hash: h}
	}
	k := func(id string) acctChainKey { return acctChainKey{org: store.DefaultOrg, userID: id} }

	for i := 1; i <= 3; i++ {
		h := head(uint64(i))
		c.putAccount(k(fmt.Sprintf("u%d", i)), &cachedAcctChains{bundle: h, device: h})
	}
	// Touch u1 so u2 becomes the least-recently-used entry.
	if got := c.getAccount(k("u1"), head(1), head(1)); got == nil {
		t.Fatal("u1 missing before eviction")
	}
	// Insert u4: only u2 must be evicted; u1, u3, and u4 must remain cached.
	c.putAccount(k("u4"), &cachedAcctChains{bundle: head(4), device: head(4)})
	if got := c.getAccount(k("u2"), head(2), head(2)); got != nil {
		t.Fatal("expected LRU entry u2 to be evicted")
	}
	for _, i := range []int{1, 3, 4} {
		h := head(uint64(i))
		if got := c.getAccount(k(fmt.Sprintf("u%d", i)), h, h); got == nil {
			t.Fatalf("entry u%d was unexpectedly evicted (full map wipe?)", i)
		}
	}

	// Same single-entry LRU guarantee for orgRoots.
	for i := 1; i <= 3; i++ {
		c.putOrgRoot(store.OrgID(fmt.Sprintf("org-%d", i)), &cachedOrgRoot{root: head(uint64(i))})
	}
	if got := c.getOrgRoot("org-1", head(1)); got == nil {
		t.Fatal("org-1 missing before eviction")
	}
	c.putOrgRoot("org-4", &cachedOrgRoot{root: head(4)})
	if got := c.getOrgRoot("org-2", head(2)); got != nil {
		t.Fatal("expected LRU org-2 to be evicted")
	}
	for _, i := range []int{1, 3, 4} {
		if got := c.getOrgRoot(store.OrgID(fmt.Sprintf("org-%d", i)), head(uint64(i))); got == nil {
			t.Fatalf("org-%d was unexpectedly evicted", i)
		}
	}
}

type countingRoleStore struct {
	store.Store
	cals           *countingCalendarStore
	e2ee           *countingE2EEStore
	refreshRetries atomic.Int32
}

func (s *countingRoleStore) Calendars() store.CalendarStore { return s.cals }
func (s *countingRoleStore) E2EE() store.E2EEStore          { return s.e2ee }

type countingCalendarStore struct {
	store.CalendarStore
	userGrantsCalls atomic.Int32
}

func (c *countingCalendarStore) UserGrants(ctx context.Context, userID string) ([]store.CalendarGrant, error) {
	c.userGrantsCalls.Add(1)
	return c.CalendarStore.UserGrants(ctx, userID)
}

type countingE2EEStore struct {
	store.E2EEStore
	acctGrantsCalls atomic.Int32
	failRefreshing  *atomic.Int32
}

func (e *countingE2EEStore) UserAccountGrants(ctx context.Context, org store.OrgID, userID string) ([]store.CalendarAccountGrant, error) {
	e.acctGrantsCalls.Add(1)
	return e.E2EEStore.UserAccountGrants(ctx, org, userID)
}

func (e *countingE2EEStore) PutSealedObject(ctx context.Context, org store.OrgID, o *store.CalendarObject, ifMatch string, ifNoneMatch bool, expectPartsVersion *int64, lim store.OwnerLimits) (bool, error) {
	if e.failRefreshing != nil && e.failRefreshing.Add(-1) >= 0 {
		return false, fmt.Errorf("in-flight grant: %w", store.ErrStorageGrantRefreshing)
	}
	return e.E2EEStore.PutSealedObject(ctx, org, o, ifMatch, ifNoneMatch, expectPartsVersion, lim)
}

// TestResolveE2EECalendarRoleShortCircuitsPersonalOwner verifies personal calendar owners resolve
// access.Owner without querying UserGrants or UserAccountGrants.
func TestResolveE2EECalendarRoleShortCircuitsPersonalOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "role.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u := &store.User{ID: "u_owner", Username: "owner", Email: "owner@example.com", Role: "user", Status: "active", SSOProvider: "local"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	cal := &store.Calendar{ID: "cal_owner", OwnerKind: "user", OwnerID: u.ID, Slug: "default", Name: "Personal", Components: []string{"VEVENT", "VTODO"}}
	if err := st.Calendars().CreateCalendar(ctx, cal, 0); err != nil {
		t.Fatal(err)
	}

	wrapped := &countingRoleStore{
		Store: st,
		cals:  &countingCalendarStore{CalendarStore: st.Calendars()},
		e2ee:  &countingE2EEStore{E2EEStore: st.E2EE()},
	}
	cfg := &config.Config{Security: config.SecurityConfig{SessionSecret: "0123456789abcdef0123456789abcdef"}}
	srv := NewServer(cfg, wrapped)
	t.Cleanup(func() { srv.Close() })

	gotCal, role, err := srv.resolveE2EECalendarRole(ctx, store.DefaultOrg, u, cal.ID)
	if err != nil || gotCal.ID != cal.ID || role != access.Owner {
		t.Fatalf("resolveE2EECalendarRole = (%v, %v, %v), want Owner", gotCal, role, err)
	}
	if n := wrapped.cals.userGrantsCalls.Load(); n != 0 {
		t.Fatalf("personal owner queried UserGrants %d times, want 0", n)
	}
	if n := wrapped.e2ee.acctGrantsCalls.Load(); n != 0 {
		t.Fatalf("personal owner queried UserAccountGrants %d times, want 0", n)
	}
}

// TestE2EEPutObjectRetriesOnStorageGrantRefreshing verifies handleE2EEPutObject retries
// ErrStorageGrantRefreshing instead of returning a spurious HTTP 507.
func TestE2EEPutObjectRetriesOnStorageGrantRefreshing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "retry.db")}
	st, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u := &store.User{ID: "u_retry", Username: "retry", Email: "retry@example.com", Role: "user", Status: "active", SSOProvider: "local"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	cal := &store.Calendar{ID: "cal_retry", OwnerKind: "user", OwnerID: u.ID, Slug: "default", Name: "Tasks", Components: []string{"VEVENT", "VTODO"}}
	if err := st.Calendars().CreateCalendar(ctx, cal, 0); err != nil {
		t.Fatal(err)
	}
	testdb.CalendarKey(t, db, cal.ID)

	wrapped := &countingRoleStore{
		Store: st,
		cals:  &countingCalendarStore{CalendarStore: st.Calendars()},
	}
	wrapped.refreshRetries.Store(2) // fail first 2 attempts with ErrStorageGrantRefreshing, succeed on 3rd
	wrapped.e2ee = &countingE2EEStore{E2EEStore: st.E2EE(), failRefreshing: &wrapped.refreshRetries}

	cfg := &config.Config{Security: config.SecurityConfig{SessionSecret: "0123456789abcdef0123456789abcdef"}}
	srv := NewServer(cfg, wrapped)
	t.Cleanup(func() { srv.Close() })

	sealedBytes, err := contentkey.EncodePartsV2([]contentkey.PartV2{{
		Kind:       contentkey.PartBase,
		Ref:        contentkey.RefCalendar,
		KeyVersion: 1,
		Seq:        1,
		Provenance: "client",
		Sealed:     bytes.Repeat([]byte{0x42}, 64),
	}})
	if err != nil {
		t.Fatal(err)
	}
	skel := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//KyCalendar//E2EE//EN\r\nBEGIN:VTODO\r\nUID:retry-todo-1\r\nDTSTAMP:20261217T120000Z\r\nSTATUS:NEEDS-ACTION\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"

	body, err := json.Marshal(e2eePutObjectRequest{
		Skeleton: skel,
		Sealed:   sealedBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPut, "/api/e2ee/v1/calendars/"+cal.ID+"/objects/t1.ics", bytes.NewReader(body))
	req.SetPathValue("id", cal.ID)
	req.SetPathValue("name", "t1.ics")
	req.Header.Set("Content-Type", "application/json")
	req = withSessionUser(req, u, &store.Session{TokenHash: "tok", UserID: u.ID})

	rec := httptest.NewRecorder()
	srv.handleE2EEPutObject(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (%s), want 201 after ErrStorageGrantRefreshing retries", rec.Code, rec.Body.String())
	}
	if wrapped.refreshRetries.Load() != -1 {
		t.Fatalf("expected 3 attempts (2 refreshing retries + 1 success), remaining counter = %d", wrapped.refreshRetries.Load())
	}
}

// TestDPoPReplayTTLIs120s verifies the E2EE DPoP replay guard uses 2*dpopSkew (120s) instead of
// 2*syncauth.DefaultWindow (10 min).
func TestDPoPReplayTTLIs120s(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "replay.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{Security: config.SecurityConfig{SessionSecret: "0123456789abcdef0123456789abcdef"}}
	srv := NewServer(cfg, st)
	t.Cleanup(func() { srv.Close() })

	kr, ok := srv.e2eeReplay.(*kypostReplay)
	if !ok {
		t.Fatalf("expected *kypostReplay on sqlite, got %T", srv.e2eeReplay)
	}
	if kr.ttl() != 2*dpopSkew || kr.ttl() != 120*time.Second {
		t.Fatalf("e2eeReplay TTL = %v, want 120s (2*dpopSkew)", kr.ttl())
	}
}
