package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/kypost"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// Inbound iTIP from KyPost: 60 messages per user per hour.
const (
	itipPerUser = 60
	itipWindow  = time.Hour
)

// kypostRequest verifies a signed request from KyPost and resolves who it speaks for. It writes
// the refusal itself and returns ok false: 404 while KyPost is unlinked or scheduling is off, 401 for a
// bad signature, 200 for a replay already acted on, 404 for an unknown user, 429 past the limit.
func (s *Server) kypostRequest(w http.ResponseWriter, r *http.Request, event string, into any, who func() kypost.User) (*store.User, bool) {
	return s.kypostRequestLimited(w, r, event, "itip:", into, who)
}

// kypostRequestLimited is kypostRequest charging the per-user limit under its own key prefix.
func (s *Server) kypostRequestLimited(w http.ResponseWriter, r *http.Request, event, limit string, into any, who func() kypost.User) (*store.User, bool) {
	if s.sched == nil {
		http.NotFound(w, r)
		return nil, false
	}
	return s.kypostPeerRequest(w, r, event, limit, itipPerUser, into, who)
}

// kypostPeerRequest is kypostRequestLimited for routes that need the KyPost link but not
// scheduling, with their own per-user hourly limit.
func (s *Server) kypostPeerRequest(w http.ResponseWriter, r *http.Request, event, limit string, perHour int, into any, who func() kypost.User) (*store.User, bool) {
	peer := s.kypost.Peer()
	if peer == nil || s.kypostReplay == nil { // never verify without the replay guard
		http.NotFound(w, r)
		return nil, false
	}
	body, replayed, err := kypost.Verify(r, peer.Secret, event, s.kypostReplay)
	if replayed && !(event == kypost.EventInbound && s.hosted()) { // filing sealed mail twice is harmless, losing it isn't
		s.writeJSON(w, http.StatusOK, map[string]string{"outcome": "duplicate"})
		return nil, false
	}
	if errors.Is(err, syncauth.ErrReplayGuardFull) {
		// The guard cannot decide (full, or its database unreachable): refuse, and let KyPost
		// retry instead of reading this as a bad signature. The guard already undid any record
		// this attempt wrote; releasing the ID here could release an earlier request's record.
		w.Header().Set("Retry-After", "5")
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Temporarily unavailable", "code": "unavailable"})
		return nil, false
	}
	if err != nil {
		if peer.Source == kypost.SourceKyIdentity {
			s.kickKyPost() // KyPost may hold a rotated pair secret; lookups stay rate limited
		}
		s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Bad signature", "code": "bad_signature"})
		return nil, false
	}
	if err := json.Unmarshal(body, into); err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid JSON body", "code": "bad_body"})
		return nil, false
	}
	u, err := s.kypostUser(r, who())
	if errors.Is(err, errNotServed) {
		if (event == kypost.EventInbound || event == kypost.EventInboxKey) && s.hosted() {
			s.retryKyPost(r)
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "The organization isn't active", "code": "org_not_active"})
			return nil, false
		}
		err = nil
	}
	if err != nil {
		// No answer yet: KyPost retries the same event, which must not be a duplicate then.
		s.retryKyPost(r)
		s.writeUnavailable(w, err)
		return nil, false
	}
	if u != nil {
		// D10: in multi-tenant mode the body's org_id must be the account's; a wrong or absent
		// one answers as an unknown user.
		org, err := store.PeerOrg(r.Context(), s.store, u)
		if err != nil {
			s.retryKyPost(r)
			w.Header().Set("Retry-After", "5")
			s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Temporarily unavailable", "code": "unavailable"})
			return nil, false
		}
		if org != "" && who().OrgID != org { // single-tenant: unchecked, as before
			u = nil
		}
	}
	if u == nil {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "No such user", "code": "no_user"})
		return nil, false
	}
	if !s.allowAccountAttempt(r.Context(), limit+u.ID, perHour, itipWindow) {
		s.retryKyPost(r)
		s.writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Too many messages", "code": "rate_limited"})
		return nil, false
	}
	return u, true
}

// kypostReplay is the KyPost replay guard: an event ID is refused for syncauth's window after it was
// recorded (or after its signed time, if later). forget releases an ID that was verified but not
// acted on (rate limited, or a failure KyPost retries), so KyPost's retry under the same ID is
// applied, and then recorded afresh, instead of answered as a duplicate.
type kypostReplay struct {
	mu     sync.Mutex
	seen   map[string]time.Time
	window time.Duration // defaults to syncauth.DefaultWindow when <= 0
}

const kypostReplayMax = 100000

func (g *kypostReplay) ttl() time.Duration {
	if g.window > 0 {
		return g.window
	}
	return syncauth.DefaultWindow
}

func (g *kypostReplay) Check(id string, at time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	win := g.ttl()
	if t, ok := g.seen[id]; ok && now.Sub(t) < win {
		return syncauth.ErrReplay
	}
	if len(g.seen) >= kypostReplayMax {
		for k, t := range g.seen {
			if now.Sub(t) >= win {
				delete(g.seen, k)
			}
		}
		if len(g.seen) >= kypostReplayMax {
			return syncauth.ErrReplayGuardFull
		}
	}
	if at.After(now) {
		now = at
	}
	g.seen[id] = now
	return nil
}

func (g *kypostReplay) Forget(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.seen, id)
}

// retryKyPost lets KyPost's retry of r's event through the replay guard.
func (s *Server) retryKyPost(r *http.Request) {
	if g, ok := s.kypostReplay.(syncauth.Forgetter); ok {
		g.Forget(syncauth.FromRequest(r).EventID)
	}
}

// sharedReplay is the KyPost replay guard of PostgreSQL replicas: an event ID verified on one
// is a replay on every other. It decides on bounded statements and fails closed.
type sharedReplay struct {
	shared store.CoordinationStore
	window time.Duration // defaults to 2 * syncauth.DefaultWindow when <= 0
}

func (g sharedReplay) Check(id string, at time.Time) error {
	// Twice the signature window by default: freshness is judged on this server's clock, retention
	// on the database's, so a few minutes of skew between them cannot reopen a replay.
	window := g.window
	if window <= 0 {
		window = 2 * syncauth.DefaultWindow
	}
	if ahead := time.Until(at); ahead > 0 { // kept past its signed time, as in memory
		window += ahead
	}
	attempt := rand.Text()
	c, cancel := context.WithTimeout(context.Background(), windowTimeout)
	defer cancel()
	fresh, err := g.shared.RecordReplay(c, id, attempt, window)
	switch {
	case err != nil:
		// The record may have committed before the error: undo it if, and only if, it is ours,
		// so KyPost's retry is processed rather than called a duplicate.
		undo, cancelUndo := context.WithTimeout(context.Background(), windowTimeout)
		defer cancelUndo()
		if uerr := g.shared.UndoReplay(undo, id, attempt); uerr != nil {
			log.Printf("[KYPOST] replay record not undone; KyPost's retry may be answered as a duplicate: %s", store.Cause(uerr))
		}
		log.Printf("[KYPOST] replay guard unavailable, refusing: %s", store.Cause(err))
		return fmt.Errorf("%w: %v", syncauth.ErrReplayGuardFull, err)
	case !fresh:
		return syncauth.ErrReplay
	}
	return nil
}

func (g sharedReplay) Forget(id string) {
	c, cancel := context.WithTimeout(context.Background(), windowTimeout)
	defer cancel()
	if err := g.shared.ForgetReplay(c, id); err != nil {
		log.Printf("[KYPOST] replay record not released; KyPost's retry is answered as a duplicate: %s", store.Cause(err))
	}
}

// errNotServed: the account exists, and its organization is suspended or the account paused with it.
// Mail for it waits at KyPost.
var errNotServed = errors.New("account not served now")

// kypostUser is the one active everyday account bound to who's KyIdentity subject and issuer,
// or nil when there is none. It fails, so KyPost retries, when a lookup fails or when the only
// such account's org state is unknown (auth.ErrOrgUnknown) or stops it for now (errNotServed): none
// is a final no_user.
func (s *Server) kypostUser(r *http.Request, who kypost.User) (*store.User, error) {
	if who.Sub == "" || who.Issuer == "" {
		return nil, nil
	}
	var unknown error
	for _, provider := range []string{"kysignon", "scim", "oidc"} {
		u, err := s.store.Users().GetUserBySSO(r.Context(), provider, who.Sub)
		if errors.Is(err, store.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		if _, issuer, _ := strings.Cut(u.SSOIssuer, " "); issuer == who.Issuer && u.Role == "user" && (u.Status == "active" || u.Status == store.AccountPaused) {
			switch {
			case u.OrgActive && u.Status == "active":
				return u, nil
			case u.OrgUnknown:
				unknown = auth.ErrOrgUnknown
			case unknown == nil:
				unknown = errNotServed
			}
		}
	}
	return nil, unknown
}

// handleITIPInbound applies an iTIP message KyPost found in a user's mailbox.
func (s *Server) handleITIPInbound(w http.ResponseWriter, r *http.Request) {
	if s.hosted() { // EE1, EE23: nothing readable but the skeleton
		s.handleSealedInbound(w, r)
		return
	}
	var in kypost.InboundRequest
	u, ok := s.kypostRequest(w, r, kypost.EventInbound, &in, func() kypost.User { return in.User })
	if !ok {
		return
	}
	from, okFrom := itip.ParseAddress("mailto:" + in.From)
	if !in.DKIMAligned || !okFrom {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Only mail with an aligned DKIM signature is applied", "code": "unverified_sender"})
		return
	}
	msg, err := itip.Decode([]byte(in.ICS))
	if err != nil {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Not a valid scheduling message", "code": "bad_itip"})
		return
	}
	outcome, err := s.sched.Inbound(r.Context(), u, from, msg)
	if errors.Is(err, itip.ErrInvalid) {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Not a valid scheduling message", "code": "bad_itip"})
		return
	}
	if err != nil {
		s.retryKyPost(r)
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "The message could not be applied", "code": "error"})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"outcome": outcome})
}

// handleITIPRespond records a user's answer from a KyPost RSVP card.
func (s *Server) handleITIPRespond(w http.ResponseWriter, r *http.Request) {
	var in kypost.RespondRequest
	u, ok := s.kypostRequest(w, r, kypost.EventRespond, &in, func() kypost.User { return in.User })
	if !ok {
		return
	}
	var invite *ical.Calendar
	if in.ICS != "" {
		if s.hosted() && skeleton.ValidateV2([]byte(in.ICS)) != nil {
			// EE1, EE8: hosted respond takes a skeleton-only answer and refuses plaintext content.
			s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Plaintext iCalendar content is refused in hosted mode", "code": "plaintext_refused"})
			return
		}
		cal, err := itip.Decode([]byte(in.ICS))
		if err != nil {
			s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Not a valid invitation", "code": "bad_itip"})
			return
		}
		invite = cal
	}
	var err error
	if s.hosted() {
		// EE8: a skeleton-only, unsigned PARTSTAT with no comment; the user's sealed copy is
		// their client's to update.
		err = s.sched.RespondSkeleton(r.Context(), u, in.UID, in.RecurrenceID, in.Partstat, invite, syncauth.FromRequest(r).EventID)
	} else {
		err = s.sched.Respond(r.Context(), u, in.UID, in.RecurrenceID, in.Partstat, invite)
	}
	switch {
	case err == nil:
		s.writeJSON(w, http.StatusOK, map[string]string{"outcome": "answered"})
	case errors.Is(err, errAddressChanged):
		s.writeGuestError(w, err)
	case errors.Is(err, store.ErrNotFound):
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "No such invitation", "code": "no_event"})
	case errors.Is(err, itip.ErrBadPartstat):
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Answer with ACCEPTED, TENTATIVE or DECLINED", "code": "bad_partstat"})
	case errors.Is(err, itip.ErrInvalid), errors.Is(err, itip.ErrNotInvited),
		errors.Is(err, calendar.ErrNoSuchOccurrence), errors.Is(err, calendar.ErrNotRecurring):
		// A retry cannot fix any of these, an occurrence the invitation does not have included.
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Not an invitation to this user", "code": "not_invited"})
	case errors.Is(err, store.ErrPreconditionFailed):
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "The event changed; try again", "code": "conflict"})
	case errors.Is(err, store.ErrQuotaExceeded):
		if errors.Is(err, store.ErrStorageGrantUnanswered) {
			s.retryKyPost(r)
		}
		s.writeAPIError(w, quotaAPIError(err))
	default:
		s.retryKyPost(r)
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "The answer could not be recorded", "code": "error"})
	}
}
