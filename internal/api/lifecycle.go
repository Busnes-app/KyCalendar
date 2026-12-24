package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
)

// readinessTTL caps database load from probes: concurrent probes share one ping a second.
const readinessTTL = time.Second

// readinessPingTimeout is how long a ping may take before the server reports unready.
const readinessPingTimeout = time.Second

// orgsSyncAnswerTimeout is how long /readyz waits for store.OrgsSyncLate after the ping. It is short:
// the answer adds a word to the 200 and must not hold the 200 back until a load balancer gives up.
const orgsSyncAnswerTimeout = 250 * time.Millisecond

// readiness caches the last store ping. The mutex is held across the ping, so a burst of
// probes waits for one result instead of starting one ping each.
type readiness struct {
	mu      sync.Mutex
	started time.Time // of this server
	checked time.Time
	ready   bool
	late    bool // hosted: the last answer of store.OrgsSyncLate, false before the first
}

// StartDraining turns /readyz to 503 and refuses new deposits, drills and exports, while
// every other route keeps serving, so a proxy stops routing here before the listener closes.
func (s *Server) StartDraining() { s.draining.Store(true) }

// Draining reports whether StartDraining was called.
func (s *Server) Draining() bool { return s.draining.Load() }

// handleLivez says the process serves. It never touches the database: a database outage is
// /readyz's business, and restarting every replica would not end it.
func (s *Server) handleLivez(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleReadyz says whether to route requests here: not while draining, and not when the
// database does not answer a ping within readinessPingTimeout. Status words only. A hosted server
// whose organisations are not kept in step any more stays ready, since everybody can still work until
// store.OrgFresh runs out, and says tenancy_sync "failing" for whoever watches it. A server that just
// started, new or restored, first gets the time a poll may take.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if ready, late := s.storeReady(r.Context()); ready && !s.draining.Load() {
		body := map[string]string{"status": "ready"}
		if late {
			body["tenancy_sync"] = "failing"
		}
		s.writeJSON(w, http.StatusOK, body)
		return
	}
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unready"})
}

func (s *Server) storeReady(ctx context.Context) (ready, late bool) {
	s.ready.mu.Lock()
	defer s.ready.mu.Unlock()
	if !s.ready.checked.IsZero() && time.Since(s.ready.checked) < readinessTTL {
		return s.ready.ready, s.ready.late
	}
	_, s.ready.ready = answerWithin(ctx, readinessPingTimeout, func(ctx context.Context) (bool, error) {
		return true, s.store.Ping(ctx)
	})
	if !s.hosted() || time.Since(s.ready.started) < store.OrgsSyncLateAfter {
		s.ready.late = false
	} else if s.ready.ready {
		// Only the database's own word changes the answer. A question that fails or takes too long says
		// nothing about the polls: taken for "late" it would report a slow database as a stopped sync,
		// taken for "in step" it would hide a stopped one for as long as the database stays slow.
		if late, ok := answerWithin(ctx, orgsSyncAnswerTimeout, s.store.OrgsSyncLate); ok {
			s.ready.late = late
		}
	}
	s.ready.checked = time.Now()
	return s.ready.ready, s.ready.late
}

// answerWithin asks the store and reports whether it answered without an error within d. It is
// detached from the probe, so one probe hanging up decides nothing, and runs on its own goroutine:
// the timeout decides, not the driver's own give-up.
func answerWithin(ctx context.Context, d time.Duration, ask func(context.Context) (bool, error)) (answer, ok bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d)
	defer cancel()
	type result struct {
		answer bool
		err    error
	}
	res := make(chan result, 1)
	go func() {
		answer, err := ask(ctx)
		res <- result{answer, err}
	}()
	select {
	case r := <-res:
		return r.answer, r.err == nil
	case <-ctx.Done():
		return false, false
	}
}

// requestDeadline bounds every ordinary request, below the listener's 15 s WriteTimeout so
// the 503 still reaches the client. Without it a frozen database (a paused VM, a storage
// hang) holds requests open with no limit. A 503 after it does not prove the request had no
// effect: the handler may still finish once the database answers.
var requestDeadline = 14 * time.Second

// longRoutes are the patterns the deadline does not cover, each keeping the budget its slow
// work already has. Their database calls are not bounded by it either.
// TestLongRoutesAreExactlyTheNamedExemptions pins this list.
var longRoutes = map[string]string{
	"POST /api/backup/deposit":         "depositWriteBudget (16 min): snapshot, seal and upload a capsule",
	"POST /api/backup/drill":           "depositWriteBudget (16 min): snapshot, seal and open a capsule in a sandbox",
	"POST /api/backup/export-capsule":  "depositWriteBudget (16 min): snapshot, seal and download a capsule",
	"POST /api/backup/pair-remote":     "pairWriteBudget (1 min): the KyRecovery claim (30 s client) and the pin",
	"POST /api/calendars/{id}/import":  "importWriteBudget (5 min): a CSV written one event at a time",
	"GET /api/export":                  "exportWriteBudget (10 min): every calendar of the member, streamed as a zip",
	"POST /api/subscriptions":          "feedWriteBudget (2 min): the first fetch of a published calendar",
	"PATCH /api/subscriptions/{id}":    "feedWriteBudget (2 min): a fetch of the changed link",
	"POST /api/calendars/{id}/refresh": "feedWriteBudget (2 min): a fetch on demand",
	"/api/sso/kysignon/callback":       "sign-in provider token exchange and keys (20 s client)",
	"PUT /api/admin/signin":            "sign-in provider discovery (20 s client)",
	"POST /api/admin/signin/test":      "sign-in provider discovery (20 s client)",
	"POST /api/book/{slug}/hold":       "the hold's mail through KyPost (20 s client)",
	"POST /api/presence":               "KyMessages presence lookup (20 s client)",
	"GET /api/presence/me":             "KyMessages presence (20 s client)",
	"PUT /api/presence/me":             "KyMessages presence (20 s client)",
	"POST /api/suite/chat":             "KyMessages chat link (20 s client)",
}

// withDeadline answers 503 JSON when next has not answered within d. Like
// http.TimeoutHandler, the handler writes into a buffer sent when it returns in time and
// discarded otherwise; its context ends at d, so store and outbound calls stop.
func (s *Server) withDeadline(next http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := s.mux.Handler(r); longRoutes[pattern] != "" {
			next.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), d)
		defer cancel()
		tw := &deadlineWriter{h: http.Header{}}
		done, panicked := make(chan struct{}), make(chan any, 1)
		go func() {
			defer func() {
				if p := recover(); p != nil {
					panicked <- p
				}
			}()
			next.ServeHTTP(tw, r.WithContext(ctx))
			close(done)
		}()
		select {
		case p := <-panicked:
			panic(p)
		case <-done:
			tw.mu.Lock()
			defer tw.mu.Unlock()
			if tw.overflow {
				s.securityHeaders(w.Header())
				w.Header().Set("Cache-Control", "no-store")
				s.writeJSON(w, http.StatusInsufficientStorage, map[string]string{"code": "response_too_large",
					"error": "The answer is too large to send at once. Ask for fewer items."})
				return
			}
			if !tw.wroteHeader {
				tw.code, tw.sent = http.StatusOK, tw.h.Clone()
			}
			for k, v := range tw.sent {
				w.Header()[k] = v
			}
			w.WriteHeader(tw.code)
			_, _ = w.Write(tw.buf.Bytes())
		case <-ctx.Done():
			tw.mu.Lock()
			defer tw.mu.Unlock()
			tw.timedOut = true
			s.securityHeaders(w.Header())
			w.Header().Set("Cache-Control", "no-store")
			s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "request_timeout",
				"error": "The server could not finish this request in time. It may still take effect; check before retrying."})
		}
	})
}

type deadlineWriter struct {
	mu sync.Mutex
	h  http.Header
	// sent is h as it stood at WriteHeader: as with net/http, later changes are not sent.
	sent                            http.Header
	buf                             bytes.Buffer
	code                            int
	wroteHeader, timedOut, overflow bool
}

// maxBufferedResponse caps what one deadline-bound handler may buffer (H8): past it the
// handler's writes fail and the client gets a 507, never a cut-off body.
var maxBufferedResponse = 32 << 20

var errResponseTooLarge = errors.New("api: response over the buffered limit")

func (tw *deadlineWriter) Header() http.Header { return tw.h }

func (tw *deadlineWriter) Write(p []byte) (int, error) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.timedOut {
		return 0, http.ErrHandlerTimeout
	}
	if !tw.wroteHeader {
		tw.wroteHeader, tw.code, tw.sent = true, http.StatusOK, tw.h.Clone()
	}
	if tw.overflow || tw.buf.Len()+len(p) > maxBufferedResponse {
		tw.overflow = true
		tw.buf.Reset()
		return 0, errResponseTooLarge
	}
	return tw.buf.Write(p)
}

func (tw *deadlineWriter) WriteHeader(code int) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if !tw.timedOut && !tw.wroteHeader {
		tw.wroteHeader, tw.code, tw.sent = true, code, tw.h.Clone()
	}
}
