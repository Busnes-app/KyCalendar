package auth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func setupSessionTest(t *testing.T, sec config.SecurityConfig) (*auth.SessionManager, store.Store, *store.User, *time.Time) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UTC().Truncate(time.Second)
	u := &store.User{
		ID:          "usr_alice",
		Username:    "alice",
		Role:        "user",
		Status:      "active",
		SSOProvider: "kysignon",
		SSOSubject:  "sub-alice",
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	u, err = st.Users().GetUserByID(ctx, u.ID)
	if err != nil {
		t.Fatalf("GetUserByID: %v", err)
	}
	sec.SessionSecret = strings.Repeat("s", 32)
	sm := auth.NewSessionManager(st, sec)
	sm.Now = func() time.Time { return now }
	return sm, st, u, &now
}

func cookieByName(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func reqWithCookie(c *http.Cookie, path string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.AddCookie(c)
	req.Pattern = path // as the mux sets it for a route without parameters
	return req
}

func TestHostedSessionIdleBoundaryAndSlide(t *testing.T) {
	t.Parallel()
	sec := config.ApplyHostedSessionCeiling(config.SecurityConfig{})
	sm, st, u, clock := setupSessionTest(t, sec)
	ctx := context.Background()
	t0 := *clock

	// Issue a hosted session: 8 h sliding idle, 24 h absolute cap, cookies <= 24 h.
	w := httptest.NewRecorder()
	sess, _, err := sm.IssueSSOSession(ctx, w, httptest.NewRequest(http.MethodGet, "/", nil), u, "", "sid-1", t0, false, false)
	if err != nil {
		t.Fatalf("IssueSSOSession: %v", err)
	}
	if !sess.ExpiresAt.Equal(t0.Add(8 * time.Hour)) {
		t.Fatalf("initial ExpiresAt = %v, want %v", sess.ExpiresAt, t0.Add(8*time.Hour))
	}
	if !sess.HardExpiresAt.Equal(t0.Add(24 * time.Hour)) {
		t.Fatalf("initial HardExpiresAt = %v, want %v", sess.HardExpiresAt, t0.Add(24*time.Hour))
	}
	sc := cookieByName(w, auth.SessionCookieName)
	cc := cookieByName(w, auth.CSRFCookieName)
	if sc == nil || cc == nil {
		t.Fatalf("missing cookies: session=%v csrf=%v", sc, cc)
	}
	if !sc.Expires.Equal(t0.Add(24*time.Hour)) || sc.MaxAge != 24*3600 {
		t.Fatalf("session cookie Expires=%v MaxAge=%d, want %v and %d", sc.Expires, sc.MaxAge, t0.Add(24*time.Hour), 24*3600)
	}
	if !cc.Expires.Equal(t0.Add(24*time.Hour)) || cc.MaxAge != 24*3600 {
		t.Fatalf("csrf cookie Expires=%v MaxAge=%d, want %v and %d", cc.Expires, cc.MaxAge, t0.Add(24*time.Hour), 24*3600)
	}

	// Request inside the 5 m debounce window does NOT slide ExpiresAt.
	*clock = t0.Add(auth.SessionTouchInterval - time.Second)
	_, got, err := sm.AuthenticateRequest(reqWithCookie(sc, "/api/calendars"))
	if err != nil {
		t.Fatalf("auth at +4m59s: %v", err)
	}
	if !got.ExpiresAt.Equal(t0.Add(8 * time.Hour)) {
		t.Fatalf("ExpiresAt slid inside debounce window: %v", got.ExpiresAt)
	}

	// Idle right up to 7h59m59s still passes and slides the idle deadline.
	*clock = t0.Add(8*time.Hour - time.Second)
	_, got, err = sm.AuthenticateRequest(reqWithCookie(sc, "/api/calendars"))
	if err != nil {
		t.Fatalf("auth at +7h59m59s: %v", err)
	}
	wantSlide := clock.Add(8 * time.Hour)
	if !got.ExpiresAt.Equal(wantSlide) {
		t.Fatalf("ExpiresAt after slide = %v, want %v", got.ExpiresAt, wantSlide)
	}
	// CreatedAt (credential time for step-up) is never modified by sliding.
	if !got.CreatedAt.Equal(t0) {
		t.Fatalf("CreatedAt changed after slide: %v, want %v", got.CreatedAt, t0)
	}

	// Idle to exact boundary of the slid deadline -> rejected with ErrSessionExpired and deleted.
	*clock = wantSlide
	if _, _, err := sm.AuthenticateRequest(reqWithCookie(sc, "/api/calendars")); !errors.Is(err, store.ErrSessionExpired) {
		t.Fatalf("auth at exact idle boundary: got %v, want ErrSessionExpired", err)
	}
	if _, err := st.Sessions().GetSession(ctx, sess.TokenHash); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired session not deleted: %v", err)
	}
}

func TestHostedSessionAbsoluteCapAndNearCapSlide(t *testing.T) {
	t.Parallel()
	sec := config.ApplyHostedSessionCeiling(config.SecurityConfig{})
	sm, st, u, clock := setupSessionTest(t, sec)
	ctx := context.Background()
	t0 := *clock

	w := httptest.NewRecorder()
	sess, _, err := sm.IssueSSOSession(ctx, w, httptest.NewRequest(http.MethodGet, "/", nil), u, "", "sid-cap", t0, false, false)
	if err != nil {
		t.Fatalf("IssueSSOSession: %v", err)
	}
	sc := cookieByName(w, auth.SessionCookieName)

	// Stay active across the workday: 6h, 12h, 15h57m, 16h02m (within 5m of hard cap!), 23h59m59s.
	for _, offset := range []time.Duration{
		6 * time.Hour,
		12 * time.Hour,
		15*time.Hour + 57*time.Minute,
		16*time.Hour + 2*time.Minute,
		23*time.Hour + 59*time.Minute + 59*time.Second,
	} {
		*clock = t0.Add(offset)
		_, got, err := sm.AuthenticateRequest(reqWithCookie(sc, "/api/calendars"))
		if err != nil {
			t.Fatalf("auth at +%v: %v", offset, err)
		}
		if got.ExpiresAt.After(t0.Add(24 * time.Hour)) {
			t.Fatalf("ExpiresAt %v exceeded 24h cap at +%v", got.ExpiresAt, offset)
		}
		if !got.HardExpiresAt.Equal(t0.Add(24 * time.Hour)) {
			t.Fatalf("HardExpiresAt mutated to %v", got.HardExpiresAt)
		}
	}

	// At exact 24 h boundary, even after activity 1 second earlier, the session MUST expire.
	*clock = t0.Add(24 * time.Hour)
	if _, _, err := sm.AuthenticateRequest(reqWithCookie(sc, "/api/calendars")); !errors.Is(err, store.ErrSessionExpired) {
		t.Fatalf("auth at exact 24h cap: got %v, want ErrSessionExpired", err)
	}
	if _, err := st.Sessions().GetSession(ctx, sess.TokenHash); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("hard-expired session not deleted: %v", err)
	}
}

func TestHostedExportOnlyRemainsOneHourFixed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now

	if err := st.RecordTenancy(ctx, true, "org-staff", []string{"us-east-1"}); err != nil {
		t.Fatalf("RecordTenancy: %v", err)
	}
	if err := st.ServeCells([]string{"us-east-1"}); err != nil {
		t.Fatalf("ServeCells: %v", err)
	}
	if err := st.ApplyOrgs(ctx, "org-staff", []store.MirroredOrg{
		{ID: "org-del", Status: "deletion_scheduled", Enabled: true, HomeRegion: "us-east-1"},
	}, 1); err != nil {
		t.Fatalf("ApplyOrgs: %v", err)
	}
	u := &store.User{
		ID:          "usr_del",
		OrgID:       "org-del",
		Username:    "deluser",
		Role:        "user",
		Status:      "active",
		SSOProvider: "kysignon",
		SSOSubject:  "sub-del",
		CreatedAt:   t0,
		UpdatedAt:   t0,
	}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	u, err = st.Users().GetUserByID(ctx, u.ID)
	if err != nil {
		t.Fatalf("GetUserByID: %v", err)
	}
	sec := config.ApplyHostedSessionCeiling(config.SecurityConfig{SessionSecret: strings.Repeat("s", 32)})
	sm := auth.NewSessionManager(st, sec)
	clock := &now
	sm.Now = func() time.Time { return *clock }

	w := httptest.NewRecorder()
	sess, _, err := sm.IssueSSOSession(ctx, w, httptest.NewRequest(http.MethodGet, "/", nil), u, "", "sid-exp", t0, false, true)
	if err != nil {
		t.Fatalf("IssueSSOSession export_only: %v", err)
	}
	if !sess.ExpiresAt.Equal(t0.Add(auth.ExportOnlyTTL)) || !sess.HardExpiresAt.Equal(t0.Add(auth.ExportOnlyTTL)) {
		t.Fatalf("export_only expires=(%v, hard %v), want %v", sess.ExpiresAt, sess.HardExpiresAt, t0.Add(auth.ExportOnlyTTL))
	}
	sc := cookieByName(w, auth.SessionCookieName)
	if !sc.Expires.Equal(t0.Add(auth.ExportOnlyTTL)) || sc.MaxAge != 3600 {
		t.Fatalf("export_only cookie Expires=%v MaxAge=%d, want +1h and 3600", sc.Expires, sc.MaxAge)
	}

	// Active request at +30m does NOT slide export-only past 1 h.
	*clock = t0.Add(30 * time.Minute)
	_, got, err := sm.AuthenticateRequest(reqWithCookie(sc, "/api/auth/me"))
	if err != nil {
		t.Fatalf("export_only auth at +30m: %v", err)
	}
	if !got.ExpiresAt.Equal(t0.Add(auth.ExportOnlyTTL)) {
		t.Fatalf("export_only slid to %v", got.ExpiresAt)
	}

	// Exact 1 h boundary -> expired.
	*clock = t0.Add(auth.ExportOnlyTTL)
	if _, _, err := sm.AuthenticateRequest(reqWithCookie(sc, "/api/auth/me")); !errors.Is(err, store.ErrSessionExpired) {
		t.Fatalf("export_only at +1h: got %v, want ErrSessionExpired", err)
	}
}

func TestSingleTenantSessionRemainsSevenDaysFixed(t *testing.T) {
	t.Parallel()
	sec := config.SecurityConfig{SessionTTL: config.DefaultSessionTTL}
	sm, _, u, clock := setupSessionTest(t, sec)
	ctx := context.Background()
	t0 := *clock

	w := httptest.NewRecorder()
	sess, _, err := sm.IssueSSOSession(ctx, w, httptest.NewRequest(http.MethodGet, "/", nil), u, "", "sid-single", t0, false, false)
	if err != nil {
		t.Fatalf("IssueSSOSession single: %v", err)
	}
	wantExp := t0.Add(7 * 24 * time.Hour)
	if !sess.ExpiresAt.Equal(wantExp) || !sess.HardExpiresAt.Equal(wantExp) {
		t.Fatalf("single expires=(%v, hard %v), want %v", sess.ExpiresAt, sess.HardExpiresAt, wantExp)
	}
	sc := cookieByName(w, auth.SessionCookieName)
	if !sc.Expires.Equal(wantExp) || sc.MaxAge != 0 {
		t.Fatalf("single cookie Expires=%v MaxAge=%d, want %v and 0", sc.Expires, sc.MaxAge, wantExp)
	}

	// Idle 25 hours (past both 8 h hosted idle and 24 h hosted cap) still succeeds in single-tenant mode.
	*clock = t0.Add(25 * time.Hour)
	_, got, err := sm.AuthenticateRequest(reqWithCookie(sc, "/api/calendars"))
	if err != nil {
		t.Fatalf("single auth at +25h idle: %v", err)
	}
	if !got.ExpiresAt.Equal(wantExp) {
		t.Fatalf("single ExpiresAt slid to %v, want fixed %v", got.ExpiresAt, wantExp)
	}

	// Exact 7 d boundary -> expired.
	*clock = wantExp
	if _, _, err := sm.AuthenticateRequest(reqWithCookie(sc, "/api/calendars")); !errors.Is(err, store.ErrSessionExpired) {
		t.Fatalf("single auth at +7d: got %v, want ErrSessionExpired", err)
	}
}

func TestHostedSessionShortIdleTimeoutSlides(t *testing.T) {
	t.Parallel()
	sec := config.ApplyHostedSessionCeiling(config.SecurityConfig{
		SessionTTL:     10 * time.Minute,
		SessionIdleTTL: 2 * time.Minute,
	})
	sm, _, u, clock := setupSessionTest(t, sec)
	ctx := context.Background()
	t0 := *clock

	w := httptest.NewRecorder()
	sess, _, err := sm.IssueSSOSession(ctx, w, httptest.NewRequest(http.MethodGet, "/", nil), u, "", "sid-short", t0, false, false)
	if err != nil {
		t.Fatalf("IssueSSOSession: %v", err)
	}
	if !sess.ExpiresAt.Equal(t0.Add(2*time.Minute)) || !sess.HardExpiresAt.Equal(t0.Add(10*time.Minute)) {
		t.Fatalf("short session = (%v, hard %v), want (+2m, +10m)", sess.ExpiresAt, sess.HardExpiresAt)
	}
	sc := cookieByName(w, auth.SessionCookieName)

	// Inside idleTTL/2 (1m) debounce -> does not slide.
	*clock = t0.Add(59 * time.Second)
	_, got, err := sm.AuthenticateRequest(reqWithCookie(sc, "/api/calendars"))
	if err != nil {
		t.Fatalf("auth at +59s: %v", err)
	}
	if !got.ExpiresAt.Equal(t0.Add(2 * time.Minute)) {
		t.Fatalf("ExpiresAt slid inside idleTTL/2 debounce: %v", got.ExpiresAt)
	}

	// Active every 90s stays signed in well past the initial 2m idle timeout up to the 10m hard cap.
	for _, offset := range []time.Duration{
		time.Minute,
		2*time.Minute + 30*time.Second,
		4 * time.Minute,
		5*time.Minute + 30*time.Second,
		7 * time.Minute,
		8*time.Minute + 30*time.Second,
		9*time.Minute + 59*time.Second,
	} {
		*clock = t0.Add(offset)
		_, got, err = sm.AuthenticateRequest(reqWithCookie(sc, "/api/calendars"))
		if err != nil {
			t.Fatalf("short-idle active auth at +%v: %v", offset, err)
		}
		if got.ExpiresAt.After(t0.Add(10 * time.Minute)) {
			t.Fatalf("ExpiresAt %v exceeded 10m cap at +%v", got.ExpiresAt, offset)
		}
	}

	// Exact 10m hard cap -> expired.
	*clock = t0.Add(10 * time.Minute)
	if _, _, err := sm.AuthenticateRequest(reqWithCookie(sc, "/api/calendars")); !errors.Is(err, store.ErrSessionExpired) {
		t.Fatalf("short-idle auth at +10m cap: got %v, want ErrSessionExpired", err)
	}
}

type racyExtendStore struct {
	store.Store
	sessions *racyExtendSessions
}

func (r *racyExtendStore) Sessions() store.SessionStore { return r.sessions }

type racyExtendSessions struct {
	store.SessionStore
	extended bool
	onFirst  func()
}

func (r *racyExtendSessions) GetSession(ctx context.Context, tokenHash string) (*store.Session, error) {
	sess, err := r.SessionStore.GetSession(ctx, tokenHash)
	if err == nil && !r.extended {
		r.extended = true
		// Return the stale pre-extension snapshot while another request extends the row in DB.
		stale := *sess
		r.onFirst()
		return &stale, nil
	}
	return sess, err
}

func TestHostedSessionConcurrentExtendNotDeletedAtBoundary(t *testing.T) {
	t.Parallel()
	sec := config.ApplyHostedSessionCeiling(config.SecurityConfig{})
	_, st, u, clock := setupSessionTest(t, sec)
	ctx := context.Background()
	t0 := *clock

	sec.SessionSecret = strings.Repeat("s", 32)
	smBase := auth.NewSessionManager(st, sec)
	smBase.Now = func() time.Time { return *clock }

	w := httptest.NewRecorder()
	sess, _, err := smBase.IssueSSOSession(ctx, w, httptest.NewRequest(http.MethodGet, "/", nil), u, "", "sid-race", t0, false, false)
	if err != nil {
		t.Fatalf("IssueSSOSession: %v", err)
	}
	sc := cookieByName(w, auth.SessionCookieName)

	// Simulate Request A reading the session just before t0+8h, Request B extending it to
	// t0+15h59m59s via TouchSession, and Request A resuming at t0+8h (past old ExpiresAt).
	extendedExp := t0.Add(16*time.Hour - time.Second)
	racy := &racyExtendSessions{
		SessionStore: st.Sessions(),
		onFirst: func() {
			if err := st.Sessions().TouchSession(ctx, sess.TokenHash, t0.Add(8*time.Hour-time.Second), extendedExp); err != nil {
				t.Errorf("concurrent TouchSession: %v", err)
			}
		},
	}
	sm := auth.NewSessionManager(&racyExtendStore{Store: st, sessions: racy}, sec)
	sm.Now = func() time.Time { return *clock }

	*clock = t0.Add(8 * time.Hour)
	_, got, err := sm.AuthenticateRequest(reqWithCookie(sc, "/api/calendars"))
	if err != nil {
		t.Fatalf("concurrently extended session was rejected/deleted: %v", err)
	}
	if !got.ExpiresAt.Equal(extendedExp) {
		t.Fatalf("reloaded ExpiresAt = %v, want %v", got.ExpiresAt, extendedExp)
	}
	// Row must still exist in the store.
	if _, err := st.Sessions().GetSession(ctx, sess.TokenHash); err != nil {
		t.Fatalf("extended session row missing from store: %v", err)
	}
}

// The account is disabled, which deletes the session, while a request that has read it finds it expired.
// The phone hears how it ended, not only that there is no session.
func TestAnAccountDisabledAtTheDeadlineIsToldSo(t *testing.T) {
	t.Parallel()
	_, st, u, clock := setupSessionTest(t, config.SecurityConfig{})
	ctx := context.Background()
	if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: crypto.SHA256Hex([]byte("phone")), UserID: u.ID, CreatedAt: *clock,
		ExpiresAt: clock.Add(time.Hour), HardExpiresAt: clock.Add(time.Hour), Native: true}, u.Credentials()); err != nil {
		t.Fatal(err)
	}
	racy := &racyExtendSessions{SessionStore: st.Sessions(), onFirst: func() {
		if err := st.Users().RevokeSSOUser(ctx, u.ID, true); err != nil {
			t.Error(err)
		}
	}}
	sm := auth.NewSessionManager(&racyExtendStore{Store: st, sessions: racy}, config.SecurityConfig{})
	sm.Now = func() time.Time { return clock.Add(time.Hour) }
	r := httptest.NewRequest(http.MethodGet, "/api/calendars", nil)
	r.Header.Set("Authorization", "Bearer phone")
	if _, _, err := sm.AuthenticateRequest(r); !errors.Is(err, auth.ErrAccountRevoked) {
		t.Fatalf("got %v, want ErrAccountRevoked", err)
	}
}

// The account is disabled after the request found the sign-in expired and before the answer: the phone
// hears that, not only the expiry. The clock is read once more right before the answer, which is where
// this test disables it.
func TestAnAccountDisabledBeforeTheExpiryAnswerIsToldSo(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		expires time.Duration   // from now
		clock   []time.Duration // what the request reads, one by one; the last is the answer's
	}{
		"found expired by the store":   {-time.Minute, []time.Duration{0}},
		"found expired by the request": {time.Hour, []time.Duration{time.Hour, time.Hour}},
		"extended, and expired again":  {time.Hour, []time.Duration{time.Hour, 3 * time.Hour, 3 * time.Hour}},
	} {
		for _, disabled := range []bool{true, false} {
			_, st, u, clock := setupSessionTest(t, config.SecurityConfig{})
			ctx, hash, expires := context.Background(), crypto.SHA256Hex([]byte("phone")), clock.Add(tc.expires)
			if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: hash, UserID: u.ID, CreatedAt: clock.Add(-time.Hour),
				ExpiresAt: expires, HardExpiresAt: expires.Add(4 * time.Hour), Native: true}, u.Credentials()); err != nil {
				t.Fatal(err)
			}
			sm, reads := auth.NewSessionManager(st, config.SecurityConfig{}), 0
			sm.Now = func() time.Time {
				reads++
				if reads > len(tc.clock) {
					t.Errorf("%s: the clock was read %d times", name, reads)
					return *clock
				}
				if reads == 1 && len(tc.clock) == 3 { // another request extends it
					if err := st.Sessions().TouchSession(ctx, hash, *clock, clock.Add(2*time.Hour)); err != nil {
						t.Error(err)
					}
				}
				if reads == len(tc.clock) && disabled {
					if err := st.Users().RevokeSSOUser(ctx, u.ID, true); err != nil {
						t.Error(err)
					}
				}
				return clock.Add(tc.clock[reads-1])
			}
			want := store.ErrSessionExpired
			if disabled {
				want = auth.ErrAccountRevoked
			}
			r := httptest.NewRequest(http.MethodGet, "/api/calendars", nil)
			r.Header.Set("Authorization", "Bearer phone")
			if _, _, err := sm.AuthenticateRequest(r); !errors.Is(err, want) || reads != len(tc.clock) {
				t.Errorf("%s, disabled %v: got %v after %d clock reads, want %v after %d", name, disabled, err, reads, want, len(tc.clock))
			}
		}
	}
}
