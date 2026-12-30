package api

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/kymessages"
	"github.com/Busnes-app/kycalendar/internal/kypost"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// SetRecoveryClientForTest replaces the KyRecovery pairing client. Test-only: this file is not
// part of the package build.
func SetRecoveryClientForTest(s *Server, p recoveryClient) { s.recovery = p }

// SetStoreForTest replaces the handlers' store, so a test can break one write. Test-only.
func SetStoreForTest(s *Server, st store.Store) { s.store, s.feed.Store = st, st }

// MaxConcurrentImportsForTest is the server-wide cap on running CSV imports.
const MaxConcurrentImportsForTest = maxConcurrentImports

// AttemptsCapForTest is the limiter's hard bound on distinct keys.
const AttemptsCapForTest = attemptsCap

// AttemptKeysForTest returns the limiter's live keys. Test-only: this file is not part of the
// package build.
func AttemptKeysForTest(s *Server) []string {
	if s.shared != nil {
		return sharedKeysForTest(s, "ip:")
	}
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	keys := make([]string, 0, len(s.attempts))
	for k := range s.attempts {
		keys = append(keys, k)
	}
	return keys
}

// AllowAttemptForTest drives the limiter directly so a test can fill it without paying for
// 10 000 HTTP requests. Test-only.
func AllowAttemptForTest(s *Server, key string, limit int, window time.Duration) bool {
	return s.allowAttempt(context.Background(), key, limit, window)
}

// RegisterDetachedForTest registers one detached handler and returns its unregister func, so a
// test can drive the counter without an HTTP request. Test-only.
func RegisterDetachedForTest(s *Server) func() {
	s.detached.add()
	return s.detached.done
}

// SetStepUpWindowForTest changes how recent a sign-in must be for step-up actions and returns
// the restore func. Test-only.
func SetStepUpWindowForTest(d time.Duration) func() {
	old := stepUpWindow
	stepUpWindow = d
	return func() { stepUpWindow = old }
}

// RoutesForTest returns every registered route pattern. Test-only.
func RoutesForTest(s *Server) []string { return slices.Clone(s.patterns) }

// SetExpandTimeForTest changes the per-request event expansion budget and returns the restore
// func. Test-only.
func SetExpandTimeForTest(d time.Duration) func() {
	old := maxExpandTime
	maxExpandTime = d
	return func() { maxExpandTime = old }
}

// SetSignInHTTPClientForTest replaces the guarded client that reaches admin-entered providers,
// so a test can trust httptest's certificate and dial its loopback listener. Test-only.
func SetSignInHTTPClientForTest(s *Server, c *http.Client) { s.signinHTTP = c }

// SetFeedClientForTest replaces the client that fetches subscribed links. Test-only.
func SetFeedClientForTest(s *Server, c *http.Client) { s.feed.Client = c }

// SetSignInForTest makes p the live sign-in provider (nil closes sign-in). Test-only.
func SetSignInForTest(s *Server, p *sso.Provider) { s.signin.Store(p) }

// WriteObjectForTest writes raw iCalendar bytes through scheduling.Write with the server's
// configured limits and scheduler. Test-only.
func WriteObjectForTest(ctx context.Context, s *Server, u *store.User, c *store.Calendar, name string, raw []byte, ifMatch string, ifNoneMatch bool) (*store.CalendarObject, error) {
	cal, err := ical.NewDecoder(bytes.NewReader(raw)).Decode()
	if err != nil {
		return nil, err
	}
	return scheduling.Write(ctx, s.store, c, name, cal, raw, ifMatch, ifNoneMatch, s.objectLimits(), s.sched.Plan(ctx, u, cal), u.ID)
}

// DeleteObjectForTest deletes name through scheduling.Delete with the server's configured
// limits and scheduler. Test-only.
func DeleteObjectForTest(ctx context.Context, s *Server, u *store.User, c *store.Calendar, name, ifMatch string) error {
	return scheduling.Delete(ctx, s.store, c, name, ifMatch, s.objectLimits(), s.sched.Plan(ctx, u, nil))
}

// SetKyPostClientForTest points the scheduler's KyPost client at c (an httptest server's client:
// the real guarded client refuses loopback). Scheduling and KyPost must be configured.
func SetKyPostClientForTest(s *Server, c *kypost.Client) { s.sched.KyPost = c }

// SetKyPostPeerForTest links KyPost at url through c (a test server's client), bypassing the
// guarded dialer, and returns the restore func for the enrollment hand-off's retry waits.
func SetKyPostPeerForTest(s *Server, url string, secret []byte, c *http.Client) func() {
	s.kypost.HTTP = c
	s.kypost.Set(&kypost.Peer{URL: url, Secret: secret, Source: kypost.SourceEnvironment})
	old := enrolledRetries
	enrolledRetries = []time.Duration{0, 10 * time.Millisecond}
	return func() { enrolledRetries = old }
}

// UnlinkKyPostForTest sends scheduling through the live link and takes its KyPost away; the returned
// func links it again.
func UnlinkKyPostForTest(s *Server) func() {
	p := s.kypost.Peer()
	s.sched.KyPost = s.kypost
	s.kypost.Set(nil)
	return func() { s.kypost.Set(p) }
}

// SetKyPostTimingForTest shortens the KyIdentity lookup's waits and returns the restore func.
func SetKyPostTimingForTest(firstWait, refresh, retry, minGap time.Duration) func() {
	old := []time.Duration{kypostFirstWait, kypostRefresh, kypostRetry, kypostMinGap, kypostStartupWait}
	kypostFirstWait, kypostRefresh, kypostRetry, kypostMinGap, kypostStartupWait = firstWait, refresh, retry, minGap, firstWait
	return func() {
		kypostFirstWait, kypostRefresh, kypostRetry, kypostMinGap, kypostStartupWait = old[0], old[1], old[2], old[3], old[4]
	}
}

// KyPostLinkForTest is the server's KyPost link.
func KyPostLinkForTest(s *Server) *kypost.Link { return s.kypost }

// SchedulingOnForTest reports whether server-side scheduling is on.
func SchedulingOnForTest(s *Server) bool { return s.sched != nil }

// SetPasswordVerifierForTest replaces password.Verify for one server's sign-in and password
// change, so a test can count checks or make the derivation budget shed one. Test-only.
func SetPasswordVerifierForTest(s *Server, verify func(plaintext, encoded string) (bool, error)) {
	s.verifyPassword = verify
}

// OfficeBudgetForTest is what allowlisted networks share per per-IP limit each minute.
const OfficeBudgetForTest = officeBudget

// SpendOfficeBudgetForTest spends n units of bucket's office budget without n slow sign-ins,
// so a test finishes inside the budget's one-minute window. Test-only.
func SpendOfficeBudgetForTest(s *Server, bucket string, n int) {
	for range n {
		s.allowAccountAttempt(context.Background(), officeKey(bucket), officeBudget, time.Minute)
	}
}

// sharedKeysForTest lists the live PostgreSQL windows under prefix, prefix removed, through a
// connection of the test's own on the server's database.
func sharedKeysForTest(s *Server, prefix string) []string {
	db, err := sql.Open("pgx", s.config.Database.DSN)
	if err != nil {
		panic(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT key FROM security_windows WHERE key LIKE $1 AND hits > 0 AND expires_at > CAST(EXTRACT(EPOCH FROM now()) * 1000 AS BIGINT)`, prefix+"%")
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			panic(err)
		}
		keys = append(keys, strings.TrimPrefix(k, prefix))
	}
	return keys
}

// SharedHitsForTest is a PostgreSQL window's hit count under its stored key.
func SharedHitsForTest(s *Server, key string) int {
	n, _, err := s.shared.AttemptHits(context.Background(), key)
	if err != nil {
		panic(err)
	}
	return n
}

// SetRequestDeadlineForTest shortens the request deadline and returns the restore func.
func SetRequestDeadlineForTest(d time.Duration) func() {
	old := requestDeadline
	requestDeadline = d
	return func() { requestDeadline = old }
}

// LongRoutesForTest is the deadline's exemption list.
func LongRoutesForTest() map[string]string { return maps.Clone(longRoutes) }

// HostedRouteAllowlistForTest returns a copy of the hosted mux allowlist (EE1).
func HostedRouteAllowlistForTest() map[string]bool { return maps.Clone(hostedRouteAllowlist) }

// RegisterHostedRouteForTest registers pattern via handleHosted, panicking if not allowlisted.
func RegisterHostedRouteForTest(s *Server, pattern string, h http.Handler) {
	s.handleHosted(pattern, h)
}

// ImportAttemptsForTest is one user's import budget per window.
const ImportAttemptsForTest = importAttempts

// FloodAttemptsForTest leaves the per-IP windows as a long flood of unauthenticated traffic
// does: full, with every earlier window evicted. It then takes a few more, each of which evicts
// one. False when the windows live in the database (nothing there is evicted).
func FloodAttemptsForTest(s *Server) bool {
	if s.shared != nil {
		return false
	}
	s.attemptsMu.Lock()
	clear(s.attempts)
	for i := range attemptsCap {
		s.attempts[fmt.Sprintf("flood:%d", i)] = attemptWindow{count: 1, reset: time.Now().Add(time.Hour)}
	}
	s.attemptsMu.Unlock()
	for i := range 20 {
		s.allowAttempt(context.Background(), fmt.Sprintf("flood:new-%d", i), 1, time.Hour)
	}
	return true
}

// SetE2EEMaxChainLoadForTest sets the per-server E2EE chain load cap and clears the chain cache.
func SetE2EEMaxChainLoadForTest(s *Server, n int) {
	s.e2eeMaxChainLoad = n
	s.e2eeChains.reset()
}

// E2EEChainVerificationsForTest returns (account, org-root) full chain verification counts.
func E2EEChainVerificationsForTest(s *Server) (acct, orgRoot int64) {
	return s.e2eeChains.acctVerifications.Load(), s.e2eeChains.orgRootVerifications.Load()
}

// SetKyMessagesForTest points the meetings worker at a KyMessages test server.
func SetKyMessagesForTest(s *Server, url string, secret []byte, c *http.Client) {
	s.kymessages.HTTP = c
	s.kymessages.Set(&kymessages.Peer{URL: url, Secret: secret, Source: kymessages.SourceEnvironment})
}

// AllowSealedMeetingsForTest lets hosted events take a video meeting, which no server does yet.
func AllowSealedMeetingsForTest(s *Server) { s.sealedMeetings = true }

// This source models the result of claim verification for one live session.
type testOrgAdminGrant struct {
	org               store.OrgID
	userID, sessionID string
}

func (g testOrgAdminGrant) HasOrgAdminClaim(_ context.Context, org store.OrgID, userID, sessionID string) (bool, error) {
	return g.org == org && g.userID == userID && g.sessionID == sessionID, nil
}
func SetOrgAdminClaimForTest(s *Server, org store.OrgID, userID, sessionID string) {
	s.orgSigning = testOrgAdminGrant{org, userID, sessionID}
}

// ForgetAttemptsForTest empties the limiter of a server on SQLite.
func ForgetAttemptsForTest(s *Server) {
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	clear(s.attempts)
}

// WindowKeysForTest lists every live rate window key, per-IP and per-account, as stored: the
// database rows on PostgreSQL, the process maps on SQLite. Test-only.
func WindowKeysForTest(s *Server) []string {
	if s.shared != nil {
		return sharedKeysForTest(s, "")
	}
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	var keys []string
	for k := range s.attempts {
		keys = append(keys, k)
	}
	for k := range s.accounts {
		keys = append(keys, k)
	}
	return keys
}
