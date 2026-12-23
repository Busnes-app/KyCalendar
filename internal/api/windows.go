package api

import (
	"context"
	"log"
	"net/http"
	"net/netip"
	"time"

	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// windowTimeout bounds a shared-window statement with no request deadline above it (detached
// refunds, the long routes). A window the database cannot answer denies: the caller's 429 (or
// DAV's 503), never a fallback to process memory.
const windowTimeout = 5 * time.Second

// windowContext bounds a shared-window statement by the request's own deadline where it has
// one (the 14 s request deadline), so a slow database is not an outage before the request is,
// else by windowTimeout.
func windowContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, windowTimeout)
}

// Rate windows live in process memory on SQLite (one server) and in the database on
// PostgreSQL (s.shared), where every replica counts against the same limit on database time.
// Keys and limits are the same on both.

func (s *Server) allowAttempt(ctx context.Context, key string, limit int, window time.Duration) bool {
	if s.shared != nil {
		_, ok, _ := s.takeShared(ctx, "ip:"+key, limit, window)
		return ok
	}
	return s.allowLocalAttempt(key, limit, window)
}

// allowLocalAttempt counts key in this process's memory only, on every backend: for limits
// whose keys must never reach the database (hosted IP privacy). Each replica counts its own.
func (s *Server) allowLocalAttempt(key string, limit int, window time.Duration) bool {
	now := time.Now()
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	if _, known := s.attempts[key]; !known && len(s.attempts) >= attemptsCap {
		s.makeRoom(now)
	}
	entry := bumpWindow(s.attempts[key], now, window)
	s.attempts[key] = entry
	return entry.count <= limit
}

// allowAccountAttempt counts a per-account window.
func (s *Server) allowAccountAttempt(ctx context.Context, key string, limit int, window time.Duration) bool {
	_, ok := s.takeAccountAttempt(ctx, key, limit, window)
	return ok
}

// takeAccountAttempt counts a per-account window and returns the refund for a limit that
// counts failures only: counting before the check keeps concurrent guesses from all passing.
// On PostgreSQL the refund reaches only the window it was taken from. In memory, keys are a
// real user ID plus the client address, so a new key past attemptsCap first drops the expired
// windows; a live one is never dropped, or flooding the map would reset someone's lockout.
func (s *Server) takeAccountAttempt(ctx context.Context, key string, limit int, window time.Duration) (refund func(), ok bool) {
	refund, ok, _ = s.tryAccountAttempt(ctx, key, limit, window)
	return refund, ok
}

// tryAccountAttempt is takeAccountAttempt that also says why nothing was counted: err means the
// database could not answer (never in memory), which a sign-in answers 503, not as a refusal.
func (s *Server) tryAccountAttempt(ctx context.Context, key string, limit int, window time.Duration) (refund func(), ok bool, err error) {
	if s.shared != nil {
		return s.takeShared(ctx, "acct:"+key, limit, window)
	}
	now := time.Now()
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	if _, known := s.accounts[key]; !known && len(s.accounts) >= attemptsCap {
		for k, w := range s.accounts {
			if now.After(w.reset) {
				delete(s.accounts, k)
			}
		}
	}
	entry := bumpWindow(s.accounts[key], now, window)
	s.accounts[key] = entry
	return func() {
		s.attemptsMu.Lock()
		defer s.attemptsMu.Unlock()
		if e, ok := s.accounts[key]; ok && e.count > 0 {
			e.count--
			s.accounts[key] = e
		}
	}, entry.count <= limit, nil
}

func noRefund() {}

// takeShared counts key in the database; an error denies.
func (s *Server) takeShared(ctx context.Context, key string, limit int, window time.Duration) (func(), bool, error) {
	c, cancel := windowContext(ctx)
	defer cancel()
	gen, _, ok, err := s.shared.TakeAttempt(c, key, limit, window)
	if err != nil {
		log.Printf("[SECURITY] rate window unavailable, denying: %s", store.Cause(err))
		return noRefund, false, err
	}
	return func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), windowTimeout)
		defer cancel()
		if err := s.shared.ReleaseAttempt(c, key, gen); err != nil {
			log.Printf("[SECURITY] rate window refund not recorded: %s", store.Cause(err))
		}
	}, ok, nil
}

// officeBudget is what all allowlisted office networks together may spend each minute on one
// per-IP limit before their requests fall back to that limit. It keeps one host inside an
// office from making unbounded attempts. Sustained for the longest window it guards (DAV's 15
// minutes), 300 a minute is 4 500 keys, under attemptsCap and davFailKeysCap, so office
// traffic alone cannot fill a limiter and evict live counters.
const officeBudget = 300

// officeExempt reports whether the request comes from an allowlisted office network and may
// skip the per-IP limit named bucket, spending one unit of that bucket's shared office budget,
// and returns that unit's refund. It counts the request as exempted only then. It matches the
// address requestIP resolved, so a forged X-Forwarded-For from an untrusted peer cannot claim
// an allowlisted address. The budget lives with the per-account windows, which never drop a
// live entry, so a flood of address keys cannot reset it.
func (s *Server) officeExempt(r *http.Request, bucket string) (refund func(), ok bool) {
	refund, ok, _ = s.tryOfficeExempt(r, bucket)
	return refund, ok
}

// tryOfficeExempt is officeExempt with tryAccountAttempt's err.
func (s *Server) tryOfficeExempt(r *http.Request, bucket string) (refund func(), ok bool, err error) {
	list := s.exemptList(r.Context())
	addr, err := netip.ParseAddr(s.requestIP(r))
	if err != nil || !list.Contains(addr) {
		return noRefund, false, nil
	}
	refund, ok, err = s.tryAccountAttempt(r.Context(), officeKey(bucket), officeBudget, time.Minute)
	if !ok {
		return noRefund, false, err
	}
	list.Exempt(addr)
	return refund, true, nil
}

func officeKey(bucket string) string { return "office:" + bucket }

// allowPerIP is allowAttempt for a limit keyed only on the client address: an office request
// draws on the shared office budget instead, and on the ordinary per-IP window once that is
// spent. Only per-IP limits come here; per-account windows, the CAPTCHA and every later check
// run regardless.
func (s *Server) allowPerIP(r *http.Request, bucket string, limit int, window time.Duration) bool {
	ok, _ := s.tryPerIP(r, bucket, limit, window)
	return ok
}

// tryPerIP is allowPerIP with tryAccountAttempt's err. An office budget that cannot be read leaves
// the ordinary window to admit the request; if that is full, the failure is the answer.
func (s *Server) tryPerIP(r *http.Request, bucket string, limit int, window time.Duration) (bool, error) {
	_, ok, officeErr := s.tryOfficeExempt(r, bucket)
	if ok {
		return true, nil
	}
	key := bucket + ":" + s.limitIP(r)
	if s.shared == nil {
		return s.allowLocalAttempt(key, limit, window), nil
	}
	_, ok, err := s.takeShared(r.Context(), "ip:"+key, limit, window)
	if !ok && err == nil {
		err = officeErr
	}
	return ok, err
}

// powSpender is where a CAPTCHA solution is spent: this process on SQLite, the database on
// PostgreSQL, so a solution admits one request across every replica. failed is set when the
// database could not answer: the solution is then refused, but it was not wrong or spent.
func (s *Server) powSpender(ctx context.Context, failed *error) auth.Spender {
	if s.shared == nil {
		return &s.powSpent
	}
	return sharedSpender{ctx, s.shared, failed}
}

type sharedSpender struct {
	ctx    context.Context
	shared store.CoordinationStore
	failed *error
}

func (p sharedSpender) Spend(salt string, expiresAt int64) bool {
	c, cancel := windowContext(p.ctx)
	defer cancel()
	ok, err := p.shared.SpendChallenge(c, salt, expiresAt*1000)
	if err != nil {
		log.Printf("[SECURITY] CAPTCHA spend unavailable, refusing: %s", store.Cause(err))
		*p.failed = err
	}
	return ok && err == nil
}
