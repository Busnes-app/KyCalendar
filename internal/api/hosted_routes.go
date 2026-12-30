package api

import (
	"fmt"
	"net/http"

	"github.com/Busnes-app/kycalendar/web"
)

// hostedRouteAllowlist is the explicit fail-closed set of routes mounted in hosted (multi-tenant)
// mode (E2EE spec EE1, council F12, round 2 M7/N11). CalDAV, /api/export, /api/events*, /api/tasks*,
// CSV import, POST/PATCH /api/calendars, /api/app-passwords, /api/encryption/*, /mcp and all
// single-tenant-only routes are absent and never registered on the hosted mux.
var hostedRouteAllowlist = map[string]bool{
	enrollWebPattern:                                         true,
	"GET /healthz":                                           true,
	"GET /livez":                                             true,
	"GET /readyz":                                            true,
	"GET /metrics":                                           true,
	"/api/auth/pow-challenge":                                true,
	"/api/auth/logout":                                       true,
	"POST /api/auth/sso/keyring-binding":                     true,
	"GET /api/auth/session":                                  true,
	"/api/auth/me":                                           true,
	"/api/sso/kysignon/login":                                true,
	"/api/sso/kysignon/callback":                             true,
	"/api/sso/kysignon/sync":                                 true,
	"POST /api/sso/kysignon/backchannel-logout":              true,
	nativeStartPattern:                                       true,
	nativeExchangePattern:                                    true,
	"GET " + androidCallbackPath:                             true,
	"GET " + androidAssetLinksPath:                           true,
	"/api/settings":                                          true,
	"/api/settings/theme":                                    true,
	"GET /api/settings/rate-limit-networks":                  true,
	"PUT /api/settings/rate-limit-networks":                  true,
	"GET /api/admin/users":                                   true,
	"GET /api/admin/audit":                                   true,
	"GET /api/admin/orgs":                                    true,
	"GET /api/admin/scim":                                    true,
	"GET /api/admin/signin":                                  true,
	"POST /api/admin/signin/test":                            true,
	"PUT /api/admin/signin":                                  true,
	"GET /api/admin/kypost":                                  true,
	"GET /api/admin/kymessages":                              true,
	"GET /api/admin/booking":                                 true,
	"PUT /api/admin/booking":                                 true,
	"GET /api/suite/apps":                                    true,
	"GET /api/suite/people":                                  true,
	"POST /api/suite/chat":                                   true,
	"POST /api/presence":                                     true,
	"GET /api/presence/me":                                   true,
	"PUT /api/presence/me":                                   true,
	"GET /api/calendars":                                     true,
	"GET /api/freebusy":                                      true,
	"GET /api/booking-types":                                 true,
	"POST /api/booking-types":                                true,
	"PUT /api/booking-types/{id}":                            true,
	"POST /api/booking-types/{id}/rotate":                    true,
	"DELETE /api/booking-types/{id}":                         true,
	"GET /api/book/{slug}":                                   true,
	"POST /api/book/{slug}/hold":                             true,
	"POST /api/book/confirm/view":                            true,
	"POST /api/book/confirm":                                 true,
	"POST /api/book/manage":                                  true,
	"POST /api/book/manage/cancel":                           true,
	"POST /api/book/manage/reschedule":                       true,
	"POST /api/itip/inbound":                                 true,
	"POST /api/itip/respond":                                 true,
	"POST /api/kypost/out-of-office":                         true,
	"POST /api/kypost/inbox-key":                             true,
	"POST /api/subscriptions":                                true,
	"PATCH /api/subscriptions/{id}":                          true,
	"DELETE /api/subscriptions/{id}":                         true,
	"POST /api/calendars/{id}/refresh":                       true,
	"GET /api/e2ee/v1/calendars":                             true,
	"POST /api/e2ee/v1/calendars":                            true,
	"PUT /api/e2ee/v1/calendars/{id}/metadata":               true,
	"GET /api/e2ee/v1/calendars/{id}/changes":                true,
	"GET /api/e2ee/v1/calendars/{id}/objects":                true,
	"GET /api/e2ee/v1/calendars/{id}/objects/{name}":         true,
	"PUT /api/e2ee/v1/calendars/{id}/objects/{name}":         true,
	"DELETE /api/e2ee/v1/calendars/{id}/objects/{name}":      true,
	"PUT /api/e2ee/v1/calendars/{id}/objects/{name}/guests":  true,
	"GET /api/e2ee/v1/accounts/me/inbox":                     true,
	"DELETE /api/e2ee/v1/accounts/me/inbox/{id}":             true,
	"POST /api/e2ee/v1/outbox":                               true,
	"POST /api/e2ee/v1/outbox/states":                        true,
	"POST /api/e2ee/v1/mail/recipients":                      true,
	"GET /api/e2ee/v1/mail/missed":                           true,
	"GET /api/e2ee/v1/accounts/lookup":                       true,
	"GET /api/e2ee/v1/accounts/{userId}/chains/{kind}":       true,
	"POST /api/e2ee/v1/accounts/me/chains/{kind}":            true,
	"POST /api/e2ee/v1/accounts/me/reset":                    true,
	phoneWriterPattern:                                       true,
	"GET /api/e2ee/v1/accounts/me/slots":                     true,
	"PUT /api/e2ee/v1/accounts/me/slots/{slotId}":            true,
	"GET /api/e2ee/v1/accounts/me/previous-keys":             true,
	"PUT /api/e2ee/v1/accounts/me/previous-keys/{version}":   true,
	"GET /api/e2ee/v1/accounts/me/wraps":                     true,
	"GET /api/e2ee/v1/accounts/me/pending-shares":            true,
	"GET /api/e2ee/v1/org/root":                              true,
	"POST /api/e2ee/v1/org/root":                             true,
	"GET /api/e2ee/v1/org/admin-chains":                      true,
	"GET /api/e2ee/v1/calendars/{id}/chains/{kind}":          true,
	"POST /api/e2ee/v1/calendars/{id}/chains/{kind}":         true,
	"POST /api/e2ee/v1/calendars/{id}/bootstrap-group-grant": true,
	"GET /api/e2ee/v1/calendars/{id}/audit":                  true,
	"GET /api/e2ee/v1/groups/{id}/chains/{kind}":             true,
	"POST /api/e2ee/v1/groups/{id}/chains/{kind}":            true,
	"/api/": true,
	"/":     true,
}

// hosted reports whether this server runs in hosted (multi-tenant) E2EE-only mode (EE1).
// Multi-tenant mode is always E2EE-only (there is no plaintext multi-tenant mode); pre-E2EE
// tenancy unit tests leave cfg.Tenancy.Multi false, and e2e/suite/apps.lock pins pre-E2EE
// commit 27ae9e12 until P8 migrates the suite end-to-end harness to E2EE.
func (s *Server) hosted() bool { return s.config.Tenancy.Multi }

// Booking-page management uses the same enrollment boundary as sealed writes, after the
// everyday-session check.
func (s *Server) requireEnrolledEveryday(h http.HandlerFunc) http.HandlerFunc {
	return s.requireEveryday(func(w http.ResponseWriter, r *http.Request) {
		if s.checkHostedEnrollment(w, r, sessionUser(r.Context())) {
			h(w, r)
		}
	})
}

// requireSignedEveryday is for the hosted writes outside the sealed API that change a member's calendars:
// the device proof every sealed write needs, and no administrator.
func (s *Server) requireSignedEveryday(h http.HandlerFunc) http.HandlerFunc {
	return s.requireE2EE(false, func(w http.ResponseWriter, r *http.Request) {
		if s.refuseAdmin(w, sessionUser(r.Context())) {
			return
		}
		h(w, r)
	})
}

// handleHosted registers pattern on the hosted mux only when hostedRouteAllowlist names it.
// Adding a route to hostedRoutes without adding it to the allowlist fails immediately.
func (s *Server) handleHosted(pattern string, h http.Handler) {
	if !hostedRouteAllowlist[pattern] {
		panic(fmt.Sprintf("api: route %q is not in hostedRouteAllowlist (EE1)", pattern))
	}
	s.handle(pattern, h)
}

func (s *Server) hostedRoutes() {
	s.handleHosted("GET /healthz", s.healthHandler())
	s.handleHosted("GET /livez", http.HandlerFunc(s.handleLivez))
	s.handleHosted("GET /readyz", http.HandlerFunc(s.handleReadyz))
	s.handleHosted("GET /metrics", s.requireAdmin(s.handleMetrics))

	s.handleHosted("/api/auth/pow-challenge", http.HandlerFunc(s.handlePoWChallenge))
	s.handleHosted("/api/auth/logout", http.HandlerFunc(s.handleLogout))
	s.handleHosted("POST /api/auth/sso/keyring-binding", http.HandlerFunc(s.handleClaimCalendarHandoff))
	s.handleHosted("GET /api/auth/session", http.HandlerFunc(s.handleWebProofSession))
	s.handleHosted("/api/auth/me", http.HandlerFunc(s.handleMe))

	s.handleHosted("/api/sso/kysignon/login", s.requireSSO(s.handleKySignOnLogin))
	s.handleHosted("/api/sso/kysignon/callback", s.requireSSO(s.handleKySignOnCallback))
	s.handleHosted("/api/sso/kysignon/sync", s.requireSSO(s.handleKySignOnSyncWebhook))
	s.handleHosted("POST /api/sso/kysignon/backchannel-logout", s.requireSSO(s.handleBackchannelLogout))
	s.handleHosted(nativeStartPattern, s.requireSSO(s.handleNativeStart))
	s.handleHosted(nativeExchangePattern, s.requireSSO(s.handleNativeExchange))
	s.handleHosted("GET "+androidCallbackPath, http.HandlerFunc(s.handleAndroidCallbackFallback))
	s.handleHosted("GET "+androidAssetLinksPath, http.HandlerFunc(s.handleAndroidAssetLinks))

	s.handleHosted("/api/settings", http.HandlerFunc(s.handleGetSettings))
	s.handleHosted("/api/settings/theme", s.requireAdmin(s.handleSetTheme))
	s.handleHosted("GET /api/settings/rate-limit-networks", s.requireAdmin(s.handleGetExemptNetworks))
	s.handleHosted("PUT /api/settings/rate-limit-networks", s.requireAdmin(s.handleSetExemptNetworks))

	s.handleHosted("GET /api/admin/users", s.requireAdmin(s.handleListUsers))
	s.handleHosted("GET /api/admin/audit", s.requireAdmin(s.handleListAudit))
	s.handleHosted("GET /api/admin/orgs", s.multiTenantOnly(s.requireAdmin(s.handleListOrgs)))
	s.handleHosted("GET /api/admin/scim", s.requireAdmin(s.handleSCIMStatus))
	s.handleHosted("GET /api/admin/signin", s.requireAdmin(s.handleGetSignIn))
	s.handleHosted("POST /api/admin/signin/test", s.signInFixedInMulti(s.requireAdmin(s.handleTestSignIn)))
	s.handleHosted("PUT /api/admin/signin", s.signInFixedInMulti(s.tracked(s.requireAdmin(s.handleSaveSignIn))))
	s.handleHosted("GET /api/admin/kypost", s.requireAdmin(s.handleKyPostStatus))
	s.handleHosted("GET /api/admin/kymessages", s.requireAdmin(s.handleKyMessagesStatus))
	s.handleHosted("GET /api/admin/booking", s.requireAdmin(s.handleGetBookingAdmin))
	s.handleHosted("PUT /api/admin/booking", s.requireAdmin(s.handleSetBookingAdmin))

	s.handleHosted("GET /api/suite/apps", s.requireSession(s.handleSuiteApps))
	s.handleHosted("GET /api/suite/people", s.requireEveryday(s.handleSuitePeople))
	s.handleHosted("POST /api/suite/chat", s.requireEveryday(s.handleSuiteChat))
	s.handleHosted("POST /api/presence", s.requireEveryday(s.handlePresenceLookup))
	s.handleHosted("GET /api/presence/me", s.requireEveryday(s.handlePresenceMe))
	s.handleHosted("PUT /api/presence/me", s.requireEveryday(s.handlePresenceMe))

	s.handleHosted("GET /api/calendars", s.requireEveryday(s.handleListCalendars))
	s.handleHosted("GET /api/freebusy", s.requireEveryday(s.handleFreeBusy))

	s.handleHosted("GET /api/booking-types", s.requireEveryday(s.handleListBookingTypes))
	s.handleHosted("POST /api/booking-types", s.requireEnrolledEveryday(s.handleCreateBookingType))
	s.handleHosted("PUT /api/booking-types/{id}", s.requireEnrolledEveryday(s.handleUpdateBookingType))
	s.handleHosted("POST /api/booking-types/{id}/rotate", s.requireEnrolledEveryday(s.handleRotateBookingType))
	s.handleHosted("DELETE /api/booking-types/{id}", s.requireEnrolledEveryday(s.handleDeleteBookingType))
	s.handleHosted("GET /api/book/{slug}", http.HandlerFunc(s.handleBookingPage))
	s.handleHosted("POST /api/book/{slug}/hold", http.HandlerFunc(s.handleBookingHold))
	s.handleHosted("POST /api/book/confirm/view", http.HandlerFunc(s.handleBookingConfirmView))
	s.handleHosted("POST /api/book/confirm", http.HandlerFunc(s.handleBookingConfirm))
	s.handleHosted("POST /api/book/manage", http.HandlerFunc(s.handleBookingManage))
	s.handleHosted("POST /api/book/manage/cancel", http.HandlerFunc(s.handleBookingCancel))
	s.handleHosted("POST /api/book/manage/reschedule", http.HandlerFunc(s.handleBookingReschedule))

	s.handleHosted("POST /api/itip/inbound", http.HandlerFunc(s.handleITIPInbound))
	s.handleHosted("POST /api/itip/respond", http.HandlerFunc(s.handleITIPRespond))
	s.handleHosted("POST /api/kypost/out-of-office", http.HandlerFunc(s.handleKyPostOutOfOffice))
	s.handleHosted("POST /api/kypost/inbox-key", http.HandlerFunc(s.handleKyPostInboxKey))
	s.handleHosted("POST /api/subscriptions", s.requireSignedEveryday(s.handleCreateSubscription))
	s.handleHosted("PATCH /api/subscriptions/{id}", s.requireSignedEveryday(s.handlePatchSubscription))
	s.handleHosted("DELETE /api/subscriptions/{id}", s.requireSignedEveryday(s.handleDeleteSubscription))
	s.handleHosted("POST /api/calendars/{id}/refresh", s.requireSignedEveryday(s.handleRefreshSubscription))

	s.handleHosted(enrollWebPattern, s.requireE2EE(false, s.handleEnrollWebAccount))
	s.registerE2EERoutes(s.handleHosted)

	s.handleHosted("/api/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.writeError(w, http.StatusNotFound, "not found")
	}))
	s.handleHosted("/", web.Handler())
}
