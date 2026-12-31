package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky-primitives/iphash"
	"github.com/Busnes-app/ky-primitives/netallow"
	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/feed"
	"github.com/Busnes-app/kycalendar/internal/kymessages"
	"github.com/Busnes-app/kycalendar/internal/kypost"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/scim"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/web"
)

// recoveryClient is the KyRecovery client as the handlers use it, narrowed so tests can stand
// in a fake without reaching the network.
type recoveryClient interface {
	ClaimPairing(ctx context.Context, serverURL, pairingCode, serviceName, appName string) (recoveryclient.PairingResult, error)
	recoveryclient.Depositor
}

type Server struct {
	orgSigning orgSigningAuthority
	config     *config.Config
	store      store.Store
	sessions   *auth.SessionManager
	kysignon   *sso.KySignOnClient
	saml       *sso.SAMLServiceProvider
	// signin is the live sign-in provider, nil until LoadSignIn binds accounts to one; saving
	// sign-in settings swaps it.
	signin atomic.Pointer[sso.Provider]
	// signinMu: a save holds it through the binding commit and the provider swap; a callback holds
	// it for reading from its provider recheck to its session, so no save lands in between.
	signinMu sync.RWMutex
	// signinDigest is the digest of the sign-in rows the live provider was built from;
	// "" after a local save, until FollowSignIn reloads (signin_replica.go).
	signinDigest atomic.Pointer[string]
	// verifyPassword is password.Verify; a test swaps it to count checks or to reach
	// password.ErrBusy without touching other servers.
	verifyPassword func(plaintext, encoded string) (bool, error)
	// nonceFallback holds a per-server random HMAC key when Security.SessionSecret is empty.
	nonceFallbackOnce sync.Once
	nonceFallback     string
	// signinHTTP reaches admin-entered providers: HTTPS only, no redirects, no loopback,
	// link-local or cloud metadata targets.
	signinHTTP *http.Client
	// feed mirrors subscribed calendars; its client reaches public HTTPS addresses only.
	feed *feed.Refresher
	// suiteApps caches each user's KyIdentity app list for the app rail (suite_apps.go).
	suiteApps suiteAppsCache
	// suitePeople caches people searches per user and query (suite_people.go).
	suitePeople suitePeopleCache
	// sched is server-side scheduling; nil while it is off. Decided by NewServer or StartKyPost
	// before serving, then fixed.
	sched *scheduling.Scheduler
	// kypost is the KyPost link (environment or KyIdentity); kypostState and kypostKick belong
	// to the KyIdentity lookup (kypost_link.go).
	kypost      *kypost.Link
	kypostState kypostState
	kypostKick  chan struct{}
	// kymessages is the KyMessages link for video meetings, looked up like kypost
	// (kymessages_link.go); the meetings worker is video_meetings.go.
	kymessages      *kymessages.Link
	presence        presenceCache
	kymessagesState kypostState
	kymessagesKick  chan struct{}
	// sealedMeetings lets a hosted event take a video meeting. Off: no client opens an event with a room
	// link yet (its part is under a worker key). Tests of the link itself turn it on.
	sealedMeetings bool
	// kypostReplay remembers KyPost event IDs inside the signature window.
	kypostReplay syncauth.Replay
	// directoryReplay guards KyIdentity's multi-tenant directory events (handleTenantDirectory).
	directoryReplay syncauth.Forgetter
	// e2eeReplay guards X-Ky-Device-Proof nonces inside the DPoP window (EE13).
	e2eeReplay syncauth.Replay
	// e2eeChains caches verified account and org-root chains keyed by DB chain head hash.
	e2eeChains       e2eeChainCache
	e2eeMaxChainLoad int     // 0 uses default maxChainLoad (4096)
	orgs             orgPoll // the single-flight /api/suite/orgs poll (org_mirror.go)
	scim             *scim.Server
	recovery         recoveryClient
	mux              *http.ServeMux
	patterns         []string // every registered route, for the authorization matrix
	nativeQuota      nativeQuota
	attemptsMu       sync.Mutex
	attempts         map[string]attemptWindow
	accounts         map[string]attemptWindow // per-account windows, apart from the evictable per-IP map
	// shared holds the rate windows, CAPTCHA salts and KyPost event IDs on PostgreSQL, so
	// every replica counts against one limit; nil on SQLite, which keeps them in memory.
	shared   store.CoordinationStore
	powSpent auth.PoWSpent
	// exempt is the office-network allowlist: environment plus admin setting (exempt_networks.go).
	exempt atomic.Pointer[netallow.List]
	// exemptMu guards the reload of exempt: exemptStored is the admin value it was built from,
	// exemptLoaded when it was last read (exempt_networks.go).
	exemptMu     sync.Mutex
	exemptStored string
	exemptLoaded time.Time
	// detached counts the requests running on a context deliberately separated from their
	// connection. http.Server.Shutdown does not know about them, so runServer waits on this
	// before the store closes.
	detached detachedCounter
	// stopping carries the slow legs of detached work: a backup's database snapshot and
	// upload, and the pairing claim. StopDetached cancels it; a dropped connection does not.
	stopping     context.Context
	stopDetached context.CancelFunc
	// imports admits one CSV import per user and a few server-wide (imports.go).
	imports       importGate
	quotaRefusals quotaMetrics
	// draining makes /readyz 503 and refuses new backup work (lifecycle.go); ready caches the
	// readiness ping; handler is the mux behind the request deadline.
	draining atomic.Bool
	ready    readiness
	handler  http.Handler
	// ipHasher computes ephemeral 24h-rotating keyed IP tokens for failure/denial audit rows.
	// Call Close on shutdown to stop its rotation timer and zero the key.
	ipHasher *iphash.Hasher
}

// Close stops background resources held by the server (such as the rotating IP hasher).
// Safe to call more than once.
func (s *Server) Close() {
	if s.ipHasher != nil {
		s.ipHasher.Close()
	}
}

// StopDetached aborts the slow legs of every detached handler in flight: a backup's snapshot
// or upload, a pairing claim. cmd/server calls it on SIGTERM so WaitDetached takes seconds.
// The handlers' own writes (key pin, receipt, audit row) still finish, and an aborted deposit
// is due again on the next start.
func (s *Server) StopDetached() { s.stopDetached() }

// detachedCounter is a WaitGroup that tolerates a registration arriving while the wait is
// already running. sync.WaitGroup panics on an Add from zero concurrent with Wait, and there is
// no barrier that rules that out here: Shutdown returns when its own timeout expires, with
// requests still in flight, so a second admin request can register just as the first finishes
// and drops the count to zero. A counter under a condition variable has no such rule.
type detachedCounter struct {
	once sync.Once
	mu   sync.Mutex
	cond *sync.Cond
	n    int
}

// signal builds the condition variable on first use, so the zero value of Server works.
func (d *detachedCounter) signal() *sync.Cond {
	d.once.Do(func() { d.cond = sync.NewCond(&d.mu) })
	return d.cond
}

func (d *detachedCounter) add() {
	c := d.signal()
	c.L.Lock()
	d.n++
	c.L.Unlock()
}

func (d *detachedCounter) done() {
	c := d.signal()
	c.L.Lock()
	d.n--
	c.L.Unlock()
	c.Broadcast()
}

// tracked counts a request as detached for as long as h runs. It wraps the auth middleware
// rather than the handler: requireAdmin authenticates against the store before the handler is
// reached, ReadTimeout (15s) outlasts cmd/server's shutdownTimeout (5s), and a SIGTERM landing
// during that lookup would otherwise leave the counter at zero, WaitDetached returning and the
// store closing under a request about to pin a key.
//
// The window before ServeHTTP is entered -- while net/http is still reading the request line
// and headers -- cannot be covered by any counter: there is no handler goroutine to register
// yet. Shutdown's own drain is all that covers it, which is why shutdownTimeout is spent first.
func (s *Server) tracked(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.detached.add()
		defer s.detached.done()
		h(w, r)
	}
}

// WaitDetached blocks until every request that detached from its connection has finished. It is
// called after http.Server.Shutdown and before the store is closed: pairing, the key pin and a
// deposit all keep writing after their connection is gone, and a closed store under them leaves
// a key pinned on disk with no row recording it.
func (s *Server) WaitDetached() {
	c := s.detached.signal()
	c.L.Lock()
	defer c.L.Unlock()
	for s.detached.n > 0 {
		c.Wait()
	}
}

type attemptWindow struct {
	count int
	reset time.Time
}

// attemptsCap bounds the limiter map. Unauthenticated callers influence the keys, so the map
// is itself attack surface. At the cap we evict, never refuse: refusing every unknown key
// would let one caller fill the map and lock every new client out of login.
//
// The trade-off: memory is bounded, but an attacker who fills the map shortens other clients'
// windows, since an evicted counter starts again from zero. That weakens throttling while the
// attack runs; it never locks anyone out, which is the failure mode worth avoiding.
//
// Eviction is deliberately blind to how much of a window is left. Picking the entry nearest to
// expiry would always sacrifice the shortest windows first, so a caller minting keys with a
// long window could keep the one-minute login counter from ever reaching its limit. Every key
// is therefore equally likely to go. The real defence is that no key carries caller-supplied
// bytes, so filling the map costs an attacker one slot per IPv4 address or IPv6 /64.
// Per-account windows live in their own map, so no flood of address keys can reset them.
const attemptsCap = 10000

func NewServer(cfg *config.Config, st store.Store) *Server {
	sec := cfg.Security
	if cfg.Tenancy.Multi {
		sec = config.ApplyHostedSessionCeiling(sec)
	}
	sessions := auth.NewSessionManager(st, sec)
	kysignon := sso.NewKySignOnClient(st)
	saml := sso.NewSAMLServiceProvider(cfg.SSO.SAMLEntityID, cfg.Server.AppURL+"/saml/acs")
	scimSrv := scim.NewServer(st, cfg.SCIM, cfg.Server.AppURL)
	recovery := recoveryclient.NewClient(recoveryclient.Options{AllowPrivate: cfg.Backup.AllowPrivateRecovery})

	s := &Server{
		config:   cfg,
		store:    st,
		ready:    readiness{started: time.Now()},
		sessions: sessions,
		kysignon: kysignon,
		saml:     saml,
		scim:     scimSrv,
		recovery: recovery,
		mux:      http.NewServeMux(),
		attempts: make(map[string]attemptWindow),
		accounts: make(map[string]attemptWindow),
		ipHasher: iphash.New(),

		verifyPassword: password.Verify,
	}
	scimSrv.SetIPHasher(s.hashIP)

	// No provider is live yet: LoadSignIn stores one after binding accounts to it.
	s.signinHTTP = sso.NewGuardedClient(sso.RefuseLocal, nil)
	s.feed = &feed.Refresher{Store: st, Key: cfg.Security.EncryptionKey, Client: feed.NewClient(feed.RefusePrivate, nil), Limits: s.objectLimits(), Sealed: cfg.Tenancy.Multi}
	if st.Driver() == "postgres" {
		s.shared = st.Coordination() // before newKyPost: its replay guard is shared on PostgreSQL
	}
	s.directoryReplay = &kypostReplay{seen: map[string]time.Time{}}
	s.e2eeReplay = &kypostReplay{seen: map[string]time.Time{}, window: 2 * dpopSkew}
	if s.shared != nil {
		s.directoryReplay = sharedReplay{shared: s.shared}
		s.e2eeReplay = sharedReplay{shared: s.shared, window: 2 * dpopSkew}
	}
	if cfg.Tenancy.Multi {
		st.RequireSealed(true)
	}
	s.newKyPost()
	s.newKyMessages()
	s.kysignon.BeforeDelete = s.closeUserMeetings
	s.scim.SetBeforeDelete(s.closeUserMeetings)
	s.stopping, s.stopDetached = context.WithCancel(context.Background())
	s.loadExemptNetworks()
	s.routes()
	s.handler = s.withDeadline(http.HandlerFunc(s.serve), requestDeadline)
	return s
}

// makeRoom frees a slot for a new key: it drops every expired window, and if the map is still
// full it drops one live entry chosen at random, never the one nearest expiry. Caller holds
// attemptsMu. The scan is O(attemptsCap) and only runs for a new key while the map is full;
// 10 000 entries is microseconds.
func (s *Server) makeRoom(now time.Time) {
	for candidate, w := range s.attempts {
		if now.After(w.reset) {
			delete(s.attempts, candidate)
		}
	}
	if len(s.attempts) >= attemptsCap {
		// Go randomises map iteration, so the first entry is an unbiased victim.
		for candidate := range s.attempts {
			delete(s.attempts, candidate)
			break
		}
	}
}

func bumpWindow(entry attemptWindow, now time.Time, window time.Duration) attemptWindow {
	if now.After(entry.reset) {
		entry = attemptWindow{reset: now.Add(window)}
	}
	entry.count++
	return entry
}

// requestIP is the limiter's key for unauthenticated routes. It resolves to the client address
// and honours X-Forwarded-For only from a configured trusted proxy: keying on a caller-supplied
// header would make every limit here bypassable. Never persist or log raw requestIP values.
func (s *Server) requestIP(r *http.Request) string {
	return auth.ClientIP(r, s.config.Security.TrustedProxies)
}

// hashIP returns an ephemeral 24h-rotating keyed IP token ("iph_...") for failure/denial audit
// rows, or "" when r is nil, has no parseable IP, or the hasher has been closed.
func (s *Server) hashIP(r *http.Request) string {
	if r == nil || s.ipHasher == nil {
		return ""
	}
	return s.ipHasher.Hash(s.requestIP(r))
}

// limitIP keys a rate window on the client, with IPv6 cut to its /64: one host is routinely
// given a whole /64, so per-address keys would hand it endless fresh windows. A hosted (multi-
// tenant) server keys on the ky-primitives iphash token instead (HashBucket: the same /64 rule,
// under a memory-only 24-hour rotating key), so a raw client address is never stored in a
// rate window (hosted privacy rule, issue #344). Each hosted replica holds its own key, so it
// counts a client in its own window; hosted serves no password sign-in, and its per-IP windows
// (sign-in route, booking pages) guard nothing a per-replica count weakens. A single-tenant
// server keeps the exact address, so its login and per-account windows stay shared.
func (s *Server) limitIP(r *http.Request) string {
	ip := s.requestIP(r)
	if s.hosted() {
		if t := s.ipHasher.HashBucket(ip); t != "" {
			return t
		}
		return "noaddr" // unparseable or hasher closed: one shared window, never the raw value
	}
	if a, err := netip.ParseAddr(ip); err == nil && a.Is6() {
		if p, err := a.Prefix(64); err == nil {
			return p.String()
		}
	}
	return ip
}

// handle registers a route and records its pattern, so the authorization matrix can prove it
// covers every route.
func (s *Server) handle(pattern string, h http.Handler) {
	s.patterns = append(s.patterns, pattern)
	s.mux.Handle(pattern, h)
}

func (s *Server) routes() {
	if s.hosted() {
		s.hostedRoutes()
		return
	}
	// Public ky.health/1 for KyPulse: status and fixed reason codes only. /livez and /readyz
	// are for proxies and orchestrators (lifecycle.go); GET patterns answer HEAD too.
	s.handle("GET /healthz", s.healthHandler())
	s.handle("GET /livez", http.HandlerFunc(s.handleLivez))
	s.handle("GET /readyz", http.HandlerFunc(s.handleReadyz))
	s.handle("GET /metrics", s.requireAdmin(s.handleMetrics))
	s.handle("GET /api/installer/network", http.HandlerFunc(s.handleInstallerNetwork))
	s.handle("POST /api/installer/directory", http.HandlerFunc(s.handleInstallerDirectory))
	// Auth
	s.handle("/api/auth/pow-challenge", http.HandlerFunc(s.handlePoWChallenge))
	s.handle("/api/auth/login", s.singleTenantOnly(s.handleLogin))
	s.handle("POST /api/auth/signin-route", s.singleTenantOnly(s.requireSSO(s.handleSignInRoute)))
	s.handle("/api/auth/logout", http.HandlerFunc(s.handleLogout))
	s.handle("/api/auth/me", http.HandlerFunc(s.handleMe))
	s.handle("/api/auth/change-password", s.singleTenantOnly(s.handleChangePassword))

	// SSO
	s.handle("/api/sso/kysignon/login", s.requireSSO(s.handleKySignOnLogin))
	s.handle("/api/sso/kysignon/callback", s.requireSSO(s.handleKySignOnCallback))
	s.handle("/api/sso/kysignon/sync", s.requireSSO(s.handleKySignOnSyncWebhook))
	s.handle("POST /api/sso/kysignon/backchannel-logout", s.requireSSO(s.handleBackchannelLogout))
	s.handle("/saml/metadata", http.HandlerFunc(s.handleSAMLMetadata))

	// KyBackup and restore drills. Capsules carry site data and keys: admins only.
	// Method patterns: only the declared method reaches a handler. Export is a POST so the
	// CSRF check covers a download that carries the whole instance.
	s.handle("POST /api/backup/drill", s.requireAdmin(s.handleBackupDrill))
	s.handle("POST /api/backup/export-capsule", s.requireAdmin(s.handleExportCapsule))
	s.handle("POST /api/backup/pair-remote", s.tracked(s.requireAdmin(s.handlePairRemoteRecovery)))
	s.handle("POST /api/backup/deposit", s.tracked(s.requireAdmin(s.handleRunBackup)))
	s.handle("DELETE /api/backup/pairing", s.requireAdmin(s.handleUnpair))
	s.handle("POST /api/backup/pin-key", s.tracked(s.requireAdmin(s.handlePinKey)))
	s.handle("PUT /api/backup/schedule", s.requireAdmin(s.handleSetSchedule))
	s.handle("GET /api/backup/status", s.requireAdmin(s.handleBackupStatus))

	// Settings & Theme. The read endpoint tiers its own payload by role.
	s.handle("/api/settings", http.HandlerFunc(s.handleGetSettings))
	s.handle("/api/settings/theme", s.requireAdmin(s.handleSetTheme))
	s.handle("GET /api/settings/rate-limit-networks", s.requireAdmin(s.handleGetExemptNetworks))
	s.handle("PUT /api/settings/rate-limit-networks", s.requireAdmin(s.handleSetExemptNetworks))

	// SCIM 2.0 routes
	s.scim.RegisterRoutes(s.handle)

	// Group calendars: administrators create and delete them; administrators and managers
	// change grants. None of these routes reads or writes events.
	s.handle("GET /api/admin/calendars", s.singleTenantOnly(s.requireAdmin(s.handleListGroupCalendars)))
	s.handle("POST /api/admin/calendars", s.singleTenantOnly(s.requireAdmin(s.handleCreateGroupCalendar)))
	s.handle("DELETE /api/admin/calendars/{id}", s.singleTenantOnly(s.tracked(s.requireAdmin(s.handleDeleteGroupCalendar))))
	s.handle("GET /api/admin/groups", s.singleTenantOnly(s.requireAdmin(s.handleListGroups)))
	s.handle("POST /api/admin/groups", s.singleTenantOnly(s.requireAdmin(s.handleCreateGroup)))
	s.handle("GET /api/admin/groups/{id}", s.singleTenantOnly(s.requireAdmin(s.handleGetGroup)))
	s.handle("PATCH /api/admin/groups/{id}", s.singleTenantOnly(s.requireAdmin(s.handleRenameGroup)))
	s.handle("DELETE /api/admin/groups/{id}", s.singleTenantOnly(s.tracked(s.requireAdmin(s.handleDeleteGroup))))
	s.handle("PUT /api/admin/groups/{id}/members/{userId}", s.singleTenantOnly(s.requireAdmin(s.handleAddGroupMember)))
	s.handle("DELETE /api/admin/groups/{id}/members/{userId}", s.singleTenantOnly(s.requireAdmin(s.handleRemoveGroupMember)))
	s.handle("GET /api/admin/users", s.requireAdmin(s.handleListUsers))
	s.handle("POST /api/admin/users", s.singleTenantOnly(s.tracked(s.requireAdmin(s.handleCreateUser))))
	s.handle("POST /api/admin/users/{id}/reset-password", s.singleTenantOnly(s.tracked(s.requireAdmin(s.handleResetUserPassword))))
	s.handle("PATCH /api/admin/users/{id}", s.singleTenantOnly(s.tracked(s.requireAdmin(s.handleUpdateUser))))
	s.handle("POST /api/admin/users/{id}/role", s.singleTenantOnly(s.tracked(s.requireAdmin(s.handleSetUserRole))))
	s.handle("POST /api/admin/users/{id}/disable", s.singleTenantOnly(s.tracked(s.requireAdmin(s.handleDisableUser))))
	s.handle("POST /api/admin/users/{id}/enable", s.singleTenantOnly(s.tracked(s.requireAdmin(s.handleEnableUser))))
	s.handle("POST /api/admin/users/{id}/reattach", s.singleTenantOnly(s.tracked(s.requireAdmin(s.handleReattachUser))))
	s.handle("GET /api/admin/audit", s.requireAdmin(s.handleListAudit))
	s.handle("GET /api/admin/orgs", s.multiTenantOnly(s.requireAdmin(s.handleListOrgs)))
	s.handle("GET /api/admin/scim", s.requireAdmin(s.handleSCIMStatus))
	s.handle("GET /api/admin/signin", s.requireAdmin(s.handleGetSignIn))
	s.handle("POST /api/admin/signin/test", s.signInFixedInMulti(s.requireAdmin(s.handleTestSignIn)))
	s.handle("PUT /api/admin/signin", s.signInFixedInMulti(s.tracked(s.requireAdmin(s.handleSaveSignIn))))
	s.handle("GET /api/admin/kypost", s.requireAdmin(s.handleKyPostStatus))
	s.handle("GET /api/admin/kymessages", s.requireAdmin(s.handleKyMessagesStatus))
	s.handle("GET /api/suite/apps", s.requireSession(s.handleSuiteApps))
	s.handle("GET /api/suite/people", s.requireEveryday(s.handleSuitePeople))
	s.handle("POST /api/suite/chat", s.requireEveryday(s.handleSuiteChat))
	s.handle("POST /api/presence", s.requireEveryday(s.handlePresenceLookup))
	s.handle("GET /api/presence/me", s.requireEveryday(s.handlePresenceMe))
	s.handle("PUT /api/presence/me", s.requireEveryday(s.handlePresenceMe))
	s.handle("GET /api/calendars/{id}/grants", s.requireSession(s.handleListGrants))
	s.handle("PUT /api/calendars/{id}/grants/{group}", s.requireSession(s.handleSetGrant))
	s.handle("DELETE /api/calendars/{id}/grants/{group}", s.requireSession(s.handleDeleteGrant))

	// Calendars and events for everyday users. Roles come from access.Resolve; a calendar the
	// caller cannot read is 404.
	s.handle("GET /api/calendars", s.requireEveryday(s.handleListCalendars))
	s.handle("GET /api/export", s.requireEveryday(s.handleExport))
	s.handle("POST /api/calendars", s.requireEveryday(s.handleCreateCalendar))
	s.handle("PATCH /api/calendars/{id}", s.requireEveryday(s.handlePatchCalendar))
	s.handle("DELETE /api/calendars/{id}", s.tracked(s.requireEveryday(s.handleDeleteCalendar)))
	s.handle("GET /api/events", s.requireEveryday(s.handleListEvents))
	s.handle("POST /api/calendars/{id}/events", s.requireEveryday(s.handleCreateEvent))
	s.handle("PUT /api/events/{cal}/{uid}", s.requireEveryday(s.handleUpdateEvent))
	s.handle("DELETE /api/events/{cal}/{uid}", s.requireEveryday(s.handleDeleteEvent))
	s.handle("POST /api/events/{cal}/{uid}/rsvp", s.requireEveryday(s.handleRSVP))
	s.handle("GET /api/freebusy", s.requireEveryday(s.handleFreeBusy))
	s.handle("GET /api/tasks", s.requireEveryday(s.handleListTasks))
	s.handle("POST /api/calendars/{id}/tasks", s.requireEveryday(s.handleCreateTask))
	s.handle("PATCH /api/tasks/{cal}/{uid}", s.requireEveryday(s.handlePatchTask))
	s.handle("DELETE /api/tasks/{cal}/{uid}", s.requireEveryday(s.handleDeleteTask))
	s.handle("GET /api/tasks/{cal}/{uid}/images/{n}", s.requireEveryday(s.handleTaskImage))
	s.handle("POST /api/tasks/inbox", s.requireEveryday(s.handleTaskInbox))
	s.handle("GET /api/tasks/areas", s.requireEveryday(s.handleGetAreas))
	s.handle("GET /api/tasks/stats", s.requireEveryday(s.handleTaskStats))
	s.handle("GET /api/tasks/insights", s.requireEveryday(s.handleInsights))
	s.handle("GET /api/tasks/goals", s.requireEveryday(s.handleListGoals))
	s.handle("POST /api/tasks/goals", s.requireEveryday(s.handleCreateGoal))
	s.handle("PUT /api/tasks/goals/{id}", s.requireEveryday(s.handleUpdateGoal))
	s.handle("DELETE /api/tasks/goals/{id}", s.requireEveryday(s.handleDeleteGoal))
	s.handle("GET /api/tasks/goals/{id}/progress", s.requireEveryday(s.handleGoalProgress))
	s.handle("GET /api/tasks/{cal}/{uid}/habit", s.requireEveryday(s.handleHabit))
	s.handle("GET /api/tasks/prefs", s.requireEveryday(s.handleGetTaskPrefs))
	s.handle("PUT /api/tasks/prefs", s.requireEveryday(s.handlePutTaskPrefs))
	s.handle("POST /api/tasks/flag", http.HandlerFunc(s.handleKyPostTaskFlag))
	s.handle("PUT /api/tasks/areas", s.requireEveryday(s.handlePutAreas))
	s.handle("GET /api/tasks/views", s.requireEveryday(s.handleListViews))
	s.handle("POST /api/tasks/views", s.requireEveryday(s.handleCreateView))
	s.handle("PUT /api/tasks/views/{id}", s.requireEveryday(s.handleUpdateView))
	s.handle("DELETE /api/tasks/views/{id}", s.requireEveryday(s.handleDeleteView))

	// Booking pages (booking.go). Members manage their own types; the /api/book routes are
	// public, need the pre-session CSRF token on every POST, and answer 404 while unavailable.
	// Rooms and equipment (admin_resources.go): administrators define them; members book them
	// by adding them to an event.
	s.handle("GET /api/admin/resources", s.singleTenantOnly(s.requireAdmin(s.handleListResources)))
	s.handle("POST /api/admin/resources", s.singleTenantOnly(s.requireAdmin(s.handleCreateResource)))
	s.handle("PUT /api/admin/resources/{id}", s.singleTenantOnly(s.requireAdmin(s.handleUpdateResource)))
	s.handle("GET /api/resources", s.singleTenantOnly(s.requireEveryday(s.handleBookableResources)))
	s.handle("GET /api/resources/{id}/busy", s.singleTenantOnly(s.requireEveryday(s.handleResourceBusy)))
	s.handle("GET /api/resources/requests", s.singleTenantOnly(s.requireEveryday(s.handleResourceRequests)))
	s.handle("POST /api/resources/requests/{id}", s.singleTenantOnly(s.requireEveryday(s.handleDecideResourceRequest)))
	s.handle("GET /api/admin/booking", s.requireAdmin(s.handleGetBookingAdmin))
	s.handle("PUT /api/admin/booking", s.requireAdmin(s.handleSetBookingAdmin))
	s.handle("GET /api/booking-types", s.requireEveryday(s.handleListBookingTypes))
	s.handle("POST /api/booking-types", s.requireEveryday(s.handleCreateBookingType))
	s.handle("PUT /api/booking-types/{id}", s.requireEveryday(s.handleUpdateBookingType))
	s.handle("POST /api/booking-types/{id}/rotate", s.requireEveryday(s.handleRotateBookingType))
	s.handle("DELETE /api/booking-types/{id}", s.requireEveryday(s.handleDeleteBookingType))
	s.handle("GET /api/book/{slug}", http.HandlerFunc(s.handleBookingPage))
	s.handle("POST /api/book/{slug}/hold", http.HandlerFunc(s.handleBookingHold))
	s.handle("POST /api/book/confirm/view", http.HandlerFunc(s.handleBookingConfirmView))
	s.handle("POST /api/book/confirm", http.HandlerFunc(s.handleBookingConfirm))
	s.handle("POST /api/book/manage", http.HandlerFunc(s.handleBookingManage))
	s.handle("POST /api/book/manage/cancel", http.HandlerFunc(s.handleBookingCancel))
	s.handle("POST /api/book/manage/reschedule", http.HandlerFunc(s.handleBookingReschedule))

	// KyPost, server to server: syncauth-signed under the shared secret, never a session. 404
	// unless scheduling is on and KyPost linked.
	s.handle("POST /api/itip/inbound", http.HandlerFunc(s.handleITIPInbound))
	s.handle("POST /api/itip/respond", http.HandlerFunc(s.handleITIPRespond))
	s.handle("POST /api/kypost/out-of-office", http.HandlerFunc(s.handleKyPostOutOfOffice))
	s.handle("POST /api/kypost/inbox-key", http.HandlerFunc(s.handleKyPostInboxKey))
	s.handle("POST /api/subscriptions", s.requireEveryday(s.handleCreateSubscription))
	s.handle("PATCH /api/subscriptions/{id}", s.requireEveryday(s.handlePatchSubscription))
	s.handle("POST /api/calendars/{id}/refresh", s.requireEveryday(s.handleRefreshSubscription))
	s.handle("POST /api/calendars/{id}/import", s.tracked(s.requireEveryday(s.handleImportCSV)))

	// Sealed sync API (EE13): raw skeletons, KCP2 parts, chains, wraps, inbox and outbox.
	s.registerE2EERoutes(s.handle)

	// An unknown API path is a JSON 404, never the web app's HTML with 200.
	s.handle("/api/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.writeError(w, http.StatusNotFound, "not found")
	}))

	// Embedded React PWA Frontend
	s.handle("/", web.Handler())
}

type sessionUserKey struct{}

// authenticate resolves the session, or writes the 401 (or password-change 403) answer and
// returns nil.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (*store.User, *store.Session) {
	user, sess, err := s.sessions.AuthenticateRequest(r)
	if err == nil {
		return user, sess
	}
	switch {
	case errors.Is(err, auth.ErrPasswordChangeRequired):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Change your password before continuing", "code": "password_change_required"})
	case errors.Is(err, auth.ErrDeviceRevoked):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Device has been revoked", "code": "device_revoked"})
	case errors.Is(err, auth.ErrNativeWriteRefused):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Verified device proof required", "code": "verified_device_required"})
	case errors.Is(err, auth.ErrExportOnly):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "This sign-in can only export your calendars", "code": "export_only"})
	case errors.Is(err, auth.ErrOrgNotActive):
		s.writeAPIError(w, errOrgNotServing)
	case errors.Is(err, auth.ErrAccountRevoked):
		s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "This account has ended", "code": "account_revoked"})
	case errors.Is(err, auth.ErrSignedOutByHand):
		s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "This device was signed out", "code": "device_revoked"})
	case errors.Is(err, auth.ErrSessionRevoked):
		s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Authentication required", "code": "session_revoked"})
	case errors.Is(err, store.ErrSessionExpired) && bearerRequest(r):
		s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Authentication required", "code": "session_expired"})
	case auth.SignedOut(err):
		if s.hosted() && hasSessionCookie(r) {
			if restored, err := s.signInRestored(r); err != nil {
				s.writeUnavailable(w, err)
			} else if restored { // the page locks, and keeps its calendar key
				s.writeAPIError(w, errSignInRestored)
			} else { // it drops the key
				s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Authentication required", "code": "session_revoked"})
			}
			break
		}
		s.writeError(w, http.StatusUnauthorized, "Authentication required")
	default:
		s.writeUnavailable(w, err)
	}
	return nil, nil
}

type sessionKey struct{}

func withSessionUser(r *http.Request, u *store.User, sess *store.Session) *http.Request {
	ctx := context.WithValue(r.Context(), sessionUserKey{}, u)
	return r.WithContext(context.WithValue(ctx, sessionKey{}, sess))
}

// sessionOf is the session requireSession, requireAdmin or requireEveryday authenticated.
func sessionOf(ctx context.Context) *store.Session {
	sess, _ := ctx.Value(sessionKey{}).(*store.Session)
	return sess
}

// actorOf is the signed-in administrator as the store rechecks them inside an access write.
func actorOf(ctx context.Context) store.Actor {
	return store.AdminActor(sessionUser(ctx).ID, sessionOf(ctx).TokenHash)
}

// sessionUser is the user requireSession, requireAdmin or requireEveryday authenticated.
// orgOf is the store bound to the signed-in user's org: the only org a member's request reaches.
func (s *Server) orgOf(r *http.Request) store.OrgStore {
	return s.store.Org(store.OrgOf(sessionUser(r.Context())))
}

func sessionUser(ctx context.Context) *store.User {
	u, _ := ctx.Value(sessionUserKey{}).(*store.User)
	return u
}

// requireSession admits any signed-in user; the handler decides by role.
func (s *Server) requireSession(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if user, sess := s.authenticate(w, r); user != nil {
			h(w, withSessionUser(r, user, sess))
		}
	}
}

// requireAdmin rejects requests without a valid session, or with a non-admin one.
func (s *Server) requireAdmin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, sess := s.authenticate(w, r)
		if user == nil {
			return
		}
		if user.Role != "admin" {
			s.writeError(w, http.StatusForbidden, "Administrator role required")
			return
		}
		h(w, withSessionUser(r, user, sess))
	}
}

func (s *Server) requireEveryday(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, sess := s.authenticate(w, r)
		if user == nil {
			return
		}
		if s.refuseAdmin(w, user) {
			return
		}
		h(w, withSessionUser(r, user, sess))
	}
}

// refuseAdmin answers an administrator, who has no calendars, and reports whether it did.
func (s *Server) refuseAdmin(w http.ResponseWriter, user *store.User) bool {
	if user.Role != "admin" {
		return false
	}
	s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
	return true
}

// securityHeaders are on every answer, the deadline's 503 included.
func (s *Server) securityHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("Content-Security-Policy", web.ContentSecurityPolicy)
	if s.config.Security.CookieSecure {
		h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}
}

// ServeHTTP serves every request under the request deadline (lifecycle.go).
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.securityHeaders(w.Header())

	origin := r.Header.Get("Origin")
	if origin != "" && sameOrigin(origin, s.config.Server.AppURL) {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Vary", "Origin")
	}
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-CSRF-Token, X-KySignOn-Signature, X-Ky-Device-Proof, If-Match, If-None-Match")

	if r.Method == http.MethodOptions {
		if origin != "" && !sameOrigin(origin, s.config.Server.AppURL) {
			http.Error(w, "Origin not allowed", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	if isUnsafeMethod(r.Method) {
		if valid, err := s.csrfValid(r); err != nil {
			s.writeUnavailable(w, err)
			return
		} else if !valid {
			// The code lets a page that lost its ky_csrf cookie read /api/auth/me once and retry.
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Invalid CSRF token", "code": "csrf_failed"})
			return
		}
	}
	// Login runs before a session (and its CSRF token) exists; a cross-site form posting
	// there would plant the attacker's session in the victim's browser. Booking forms are
	// for visitors, who have no session either.
	if isUnsafeMethod(r.Method) && (strings.HasPrefix(r.URL.Path, "/api/auth/") || publicBookingRoute(r.URL.Path)) && crossSite(r) {
		s.writeError(w, http.StatusForbidden, "Cross-site request refused")
		return
	}
	if r.Body != nil {
		limit := int64(1 << 20)
		if strings.HasPrefix(r.URL.Path, "/api/e2ee/v1/") {
			limit = e2eeMaxBody
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}

	// SCIM middleware
	if strings.HasPrefix(r.URL.Path, "/scim/v2") {
		s.singleTenantOnly(s.scim.AuthMiddleware(s.mux).ServeHTTP)(w, r) // D9: SCIM is off in multi-tenant mode
		return
	}

	s.mux.ServeHTTP(w, r)
}

func isUnsafeMethod(method string) bool {
	return method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions
}

func hasSessionCookie(r *http.Request) bool {
	cookie, err := r.Cookie(auth.SessionCookieName)
	return err == nil && cookie.Value != ""
}

// signInRestored reports whether a signed-out request's web session ended only because KyIdentity was
// restored (store.SignInRestored). Its cookie opens nothing else, and the browser drops it at the session's
// last deadline.
func (s *Server) signInRestored(r *http.Request) (bool, error) {
	cookie, err := r.Cookie(auth.SessionCookieName)
	if !s.hosted() || bearerRequest(r) || err != nil || cookie.Value == "" {
		return false, nil
	}
	return s.store.Sessions().SignInRestored(r.Context(), crypto.SHA256Hex([]byte(cookie.Value)), time.Now())
}

// crossSite reports a browser request from another site. Non-browser clients omit
// Sec-Fetch-Site and pass; so do browsers older than the header, which stay exposed.
func crossSite(r *http.Request) bool {
	site := r.Header.Get("Sec-Fetch-Site")
	return site != "" && site != "same-origin" && site != "none"
}

// requireSSO makes KY_SSO_ENABLED=false a kill switch for sign-in, provisioning and sync.
func (s *Server) requireSSO(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.config.SSO.Enabled {
			s.writeError(w, http.StatusNotFound, "Single sign-on is disabled")
			return
		}
		next(w, r)
	}
}

// csrfValid checks an unsafe request's X-CSRF-Token against the cookie it is bound to. Sign-in
// runs before a session exists: a browser must present the token of its pre-session
// cookie (GET /api/auth/me hands one out). Every other route needs, when a session cookie
// rides along, the token of that session. A request with no session cookie carries no ambient
// credential to forge with; the signed directory webhook is server-to-server. An error is not
// knowing: 503.
func (s *Server) csrfValid(r *http.Request) (bool, error) {
	hostedStart := s.hosted() && r.URL.Path == "/api/sso/kysignon/login" && r.Method == http.MethodPost
	switch {
	case hostedStart && len(r.CookiesNamed(auth.SessionCookieName)) > 0:
		// This sign-in replaces the browser's session, so while there is one only its own token starts it.
		// A session ended elsewhere leaves its cookie behind, and GET /api/auth/me then hands out a
		// pre-session's token.
		if s.sessions.ValidateCSRF(r) {
			return true, nil
		}
		if !s.sessions.ValidatePreSessionCSRF(r) {
			return false, nil
		}
		return s.sessions.CookieSessionOver(r)
	case credentialRoute(r.URL.Path) || hostedStart:
		return !browserRequest(r) || s.sessions.ValidatePreSessionCSRF(r), nil
	case publicBookingRoute(r.URL.Path):
		return s.sessions.ValidatePreSessionCSRF(r), nil // every client: the page's GET hands out the token
	case r.URL.Path == "/api/sso/kysignon/sync" || !hasSessionCookie(r):
		return true, nil
	default:
		return s.sessions.ValidateCSRF(r), nil
	}
}

// publicBookingRoute is a booking page's form, posted by visitors with no session.
func publicBookingRoute(path string) bool {
	return strings.HasPrefix(path, "/api/book/")
}

// bearerRequest reports a request that authenticates with an Authorization bearer token.
func bearerRequest(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// credentialRoute is the pre-session sign-in step.
func credentialRoute(path string) bool {
	return path == "/api/auth/login" || path == "/api/auth/signin-route"
}

// browserRequest reports a request a browser sent: browsers attach Origin to every POST and
// Sec-Fetch-Site to every request, and a page cannot remove either. Only a browser can be made
// to forge a request, so native clients and scripts (neither header) sign in without a token.
func browserRequest(r *http.Request) bool {
	return r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != ""
}

func sameOrigin(origin, appURL string) bool {
	a, err := url.Parse(appURL)
	if err != nil || a.Scheme == "" || a.Host == "" {
		return false
	}
	o, err := url.Parse(origin)
	return err == nil && o.Scheme == a.Scheme && o.Host == a.Host
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func (s *Server) writeError(w http.ResponseWriter, status int, message string) {
	s.writeJSON(w, status, map[string]string{"error": message})
}

// writeUnavailable answers a request this server, usually its store, could not serve: 503, never 401, so a browser
// keeps its session and a client its credentials. store.Cause is logged, never the error, and nothing
// of it is sent. An org whose state is unknown (auth.ErrOrgUnknown) waits for a mirror poll: a longer
// Retry-After, no log.
func (s *Server) writeUnavailable(w http.ResponseWriter, err error) {
	if errors.Is(err, auth.ErrOrgUnknown) {
		s.answerUnavailable(w, "30")
		return
	}
	s.writeUnavailableFor(w, store.Cause(err))
}

// writeUnavailableFor is writeUnavailable for a cause that is no store error. why is logged: fixed text.
func (s *Server) writeUnavailableFor(w http.ResponseWriter, why string) {
	log.Printf("[API] unavailable: %s", why)
	s.answerUnavailable(w, "5")
}

func (s *Server) answerUnavailable(w http.ResponseWriter, retryAfter string) {
	w.Header().Set("Retry-After", retryAfter)
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": s.config.Server.AppName + " is temporarily unavailable; try again", "code": "unavailable"})
}

// DeliverScheduled delivers due scheduling messages, a batch at a time, until none is due.
// A no-op while scheduling is off. It reports whether anything was due or the pass failed.
func (s *Server) DeliverScheduled(ctx context.Context) (busy bool) {
	for s.sched != nil && ctx.Err() == nil {
		n, err := s.sched.DeliverDue(ctx)
		if err != nil {
			log.Printf("[SCHED] delivery failed: %s", store.Cause(err))
			return true
		}
		if n == 0 {
			return busy
		}
		busy = true
	}
	return busy
}
