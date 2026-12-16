package api

import (
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Per-address quotas for pending native sign-ins (Calendar Android C-1; KyMessages-Native's
// numbers). They live in this process's memory only, keyed by the server's rotating iphash
// tokens, so no address or address-derived value reaches the database (hosted IP privacy).
// Each replica counts the flows it started; a key rotation or a restart starts counting afresh,
// which the 18-minute flow lifetime keeps short.
const (
	nativeLeafQuota  = 100  // one IPv4 address or IPv6 /64
	nativeV6MidQuota = 400  // IPv6 /56
	nativeV6AggQuota = 1000 // IPv6 /48
	nativeV4AggQuota = 500  // IPv4 /24
	// nativeQuotaEntries bounds the tracker's memory; past it new flows are refused until
	// pending ones expire.
	nativeQuotaEntries = 50000
	// nativeIPPerMinute caps start and exchange calls per address (IPv4) or /64 (IPv6) per
	// replica. Mobile carriers put many phones behind one IPv4 (CGNAT), so it is three times
	// KyMessages' 20: one person on a shared address can't lock the others out of sign-in, and
	// the pending-flow quota above still bounds what one address holds.
	nativeIPPerMinute = 60
)

type nativeQuota struct {
	mu      sync.Mutex
	pending map[string][]time.Time // tier and token -> expiry of each pending flow
	entries int
}

// nativeQuotaKeys are the tier keys for ip: its address (or IPv6 /64), then IPv6 /56 or IPv4
// /24, then IPv6 /48 or IPv4 /24, each as an iphash token, with the tier's limit. An address
// that won't parse shares one "unknown" bucket.
func (s *Server) nativeQuotaKeys(ip string) (keys [3]string, limits [3]int) {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil || s.ipHasher == nil {
		return [3]string{"leaf:unknown", "mid:unknown", "agg:unknown"}, [3]int{nativeLeafQuota, nativeV4AggQuota, nativeV4AggQuota}
	}
	addr = addr.Unmap()
	bits, limits := [3]int{32, 24, 24}, [3]int{nativeLeafQuota, nativeV4AggQuota, nativeV4AggQuota}
	if addr.Is6() {
		bits, limits = [3]int{64, 56, 48}, [3]int{nativeLeafQuota, nativeV6MidQuota, nativeV6AggQuota}
	}
	for i, tier := range []string{"leaf:", "mid:", "agg:"} {
		p, _ := addr.Prefix(bits[i])
		keys[i] = tier + s.ipHasher.Hash(p.Addr().String())
	}
	return keys, limits
}

// admit records a flow expiring at expires against each key, unless a key is at its limit.
func (q *nativeQuota) admit(keys [3]string, limits [3]int, now, expires time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending == nil {
		q.pending = map[string][]time.Time{}
	}
	for i, k := range keys {
		live := q.pending[k][:0]
		for _, at := range q.pending[k] {
			if at.After(now) {
				live = append(live, at)
			}
		}
		q.entries -= len(q.pending[k]) - len(live)
		if len(live) == 0 {
			delete(q.pending, k)
		} else {
			q.pending[k] = live
		}
		if len(live) >= limits[i] {
			return false
		}
	}
	if q.entries+len(keys) > nativeQuotaEntries {
		q.sweep(now)
		if q.entries+len(keys) > nativeQuotaEntries {
			return false
		}
	}
	for _, k := range keys {
		q.pending[k] = append(q.pending[k], expires)
		q.entries++
	}
	return true
}

func (q *nativeQuota) sweep(now time.Time) {
	for k, list := range q.pending {
		live := list[:0]
		for _, at := range list {
			if at.After(now) {
				live = append(live, at)
			}
		}
		q.entries -= len(list) - len(live)
		if len(live) == 0 {
			delete(q.pending, k)
		} else {
			q.pending[k] = live
		}
	}
}

// allowNativeIP is allowPerIP for the native routes, counted in memory under an iphash token
// on every backend, never in the shared database windows.
func (s *Server) allowNativeIP(r *http.Request, bucket string, limit int, window time.Duration) bool {
	token := "unknown"
	if s.ipHasher != nil {
		if t := s.ipHasher.HashBucket(s.requestIP(r)); t != "" {
			token = t
		}
	}
	return s.allowLocalAttempt(bucket+":"+token, limit, window)
}
