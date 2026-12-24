package api

import (
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"slices"
	"sync"

	"github.com/Busnes-app/kycalendar/internal/store"
)

type quotaMetrics struct {
	mu     sync.Mutex
	counts map[string]uint64
}

func (s *Server) recordQuota(q *store.QuotaError) {
	log.Printf("quota refused: reason=%s unit=%s limit=%d used=%d request_size=%d", q.Reason, q.Unit, q.Limit, q.Used, q.Adding)
	m := &s.quotaRefusals
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.counts == nil {
		m.counts = make(map[string]uint64)
	}
	m.counts[q.Reason]++
}

// quotaAPIError answers a write the store refused for space: 507, or 503 when KyIdentity has not
// answered for the organization's storage for a day, so the client keeps the change and tries again.
func quotaAPIError(err error) *apiError {
	if errors.Is(err, store.ErrStorageGrantUnanswered) {
		return &apiError{status: http.StatusServiceUnavailable, msg: "Changes that need more storage can't be saved right now; try again later", code: "unavailable", retry: "30"}
	}
	q := store.QuotaDetails(err)
	msg := "Calendar storage is full"
	if q.KeyMaterial() {
		msg = q.Message()
	}
	return &apiError{status: http.StatusInsufficientStorage, msg: msg, code: "quota", quota: q}
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	tenancy, err := s.store.Tenancy(r.Context())
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	if tenancy.Multi && store.OrgOf(sessionUser(r.Context())) != tenancy.Staff {
		s.writeError(w, http.StatusForbidden, "Staff administrator role required")
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	m := &s.quotaRefusals
	m.mu.Lock()
	counts := maps.Clone(m.counts)
	m.mu.Unlock()
	fmt.Fprintln(w, "# HELP kycalendar_quota_refusals_total Calendar quota refusals by reason.")
	fmt.Fprintln(w, "# TYPE kycalendar_quota_refusals_total counter")
	for _, reason := range slices.Sorted(maps.Keys(counts)) {
		fmt.Fprintf(w, "kycalendar_quota_refusals_total{reason=%q} %d\n", reason, counts[reason])
	}
}
