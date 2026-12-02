package api

import (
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

func quotaAPIError(err error) *apiError {
	q := store.QuotaDetails(err)
	return &apiError{status: http.StatusInsufficientStorage, msg: "Calendar storage is full", code: "quota", quota: q}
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
