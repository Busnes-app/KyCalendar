package api

import (
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
)

// Per-address quotas and fair-share eviction for native sign-in starts (Calendar Android C-1; KyMessages-Native's
// numbers). They live in this process's memory only, keyed by the server's rotating iphash
// tokens, so no address or address-derived value reaches the database (hosted IP privacy).
// They are rolling start quotas: each start counts for the 18-minute flow lifetime whether or
// not its sign-in finishes, so an address holds at most this many starts in any 18 minutes. A
// start whose flow couldn't be stored is refunded. Each replica counts its own starts; a key
// rotation or a restart starts counting afresh.
const (
	nativeLeafQuota  = 100  // one IPv4 address or IPv6 /64
	nativeV6MidQuota = 400  // IPv6 /56
	nativeV6AggQuota = 1000 // IPv6 /48
	nativeV4AggQuota = 500  // IPv4 /24
	// Fair shares (KyMessages-Native's): a prefix holding more pending flows than this is
	// over-represented, and at the cell-wide cap its flows are evicted first.
	nativeLeafFair  = 2
	nativeV6MidFair = 8
	nativeV6AggFair = 20
	nativeV4AggFair = 10
	// nativeIPPerMinute caps start and exchange calls per address (IPv4) or /64 (IPv6) per
	// replica. Mobile carriers put many phones behind one IPv4 (CGNAT), so it is three times
	// KyMessages' 20: one person on a shared address can't lock the others out of sign-in, and
	// the pending-flow quota above still bounds what one address holds.
	nativeIPPerMinute = 60
	// nativeVictimLimit bounds how many eviction candidates one admission offers the store.
	nativeVictimLimit = 64
)

// nativeQuotaFlows bounds the tracker's memory. When it is full, the oldest flow of the most
// crowded prefix is forgotten (only loosening that prefix's quota), so a flood can't block
// every start on the replica. Tests lower it.
var nativeQuotaFlows = 50000

type quotaFlow struct {
	keys             [3]string
	v6               bool
	created, expires time.Time
	evicted          bool
}

type nativeQuota struct {
	mu     sync.Mutex
	flows  map[string]*quotaFlow // state hash -> the flow this replica started
	order  []string              // state hashes in start order, for expiry and shedding
	counts map[string]int        // tier and token -> live flows
}

// nativeQuotaKeys are the tier keys for ip: its address (or IPv6 /64), then IPv6 /56 or IPv4
// /24, then IPv6 /48 or IPv4 /24, each as an iphash token, with the tier's limit. An address
// that won't parse shares one "unknown" bucket.
func (s *Server) nativeQuotaKeys(ip string) (keys [3]string, limits [3]int, v6 bool) {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil || s.ipHasher == nil {
		return [3]string{"leaf:unknown", "mid:unknown", "agg:unknown"}, [3]int{nativeLeafQuota, nativeV4AggQuota, nativeV4AggQuota}, false
	}
	addr = addr.Unmap()
	bits, limits := [3]int{32, 24, 24}, [3]int{nativeLeafQuota, nativeV4AggQuota, nativeV4AggQuota}
	if v6 = addr.Is6(); v6 {
		bits, limits = [3]int{64, 56, 48}, [3]int{nativeLeafQuota, nativeV6MidQuota, nativeV6AggQuota}
	}
	for i, tier := range []string{"leaf:", "mid:", "agg:"} {
		p, _ := addr.Prefix(bits[i])
		keys[i] = tier + s.ipHasher.Hash(p.Addr().String())
	}
	return keys, limits, v6
}

func (q *nativeQuota) init() {
	if q.flows == nil {
		q.flows, q.counts = map[string]*quotaFlow{}, map[string]int{}
	}
}

func (q *nativeQuota) remove(hash string) {
	f := q.flows[hash]
	if f == nil {
		return
	}
	delete(q.flows, hash)
	for _, k := range f.keys {
		if q.counts[k]--; q.counts[k] <= 0 {
			delete(q.counts, k)
		}
	}
}

// expire drops flows past their expiry, oldest first, and compacts the order list.
func (q *nativeQuota) expire(now time.Time) {
	n := 0
	for n < len(q.order) {
		f := q.flows[q.order[n]]
		if f != nil && f.expires.After(now) {
			break
		}
		q.remove(q.order[n])
		n++
	}
	q.order = q.order[n:]
}

func overFair(counts map[string]int, keys [3]string, v6 bool, slack int) bool {
	if counts[keys[0]]+slack > nativeLeafFair {
		return true
	}
	if v6 {
		return counts[keys[1]]+slack > nativeV6MidFair || counts[keys[2]]+slack > nativeV6AggFair
	}
	return counts[keys[2]]+slack > nativeV4AggFair
}

// underFair reports whether one more flow from keys stays within every fair share.
func (q *nativeQuota) underFair(keys [3]string, v6 bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.init()
	return !overFair(q.counts, keys, v6, 1)
}

// admit records a start (its state hash) against each key, unless a key is at its limit.
// release takes the start back, for a flow that was never stored.
func (q *nativeQuota) admit(hash string, keys [3]string, limits [3]int, v6 bool, now, expires time.Time) (release func(), ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.init()
	q.expire(now)
	for i, k := range keys {
		if q.counts[k] >= limits[i] {
			return nil, false
		}
	}
	for len(q.flows) >= nativeQuotaFlows {
		q.shed()
	}
	if len(q.order) > 2*nativeQuotaFlows {
		q.compact()
	}
	q.flows[hash] = &quotaFlow{keys: keys, v6: v6, created: now, expires: expires}
	q.order = append(q.order, hash)
	for _, k := range keys {
		q.counts[k]++
	}
	return func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		q.remove(hash)
	}, true
}

// shed forgets the oldest flow of the most crowded key, or the oldest flow when none is
// crowded. Forgetting only loosens a quota; it never touches the stored flow.
func (q *nativeQuota) shed() {
	crowded, most := "", 1
	for k, c := range q.counts {
		if c > most {
			crowded, most = k, c
		}
	}
	for i, hash := range q.order {
		f := q.flows[hash]
		if f == nil {
			continue
		}
		if crowded == "" || f.keys[0] == crowded || f.keys[1] == crowded || f.keys[2] == crowded {
			// Forgotten from the map only: expire skips hashes no longer in it, so the order
			// list isn't copied on every admission while the tracker is full.
			q.remove(hash)
			if i == 0 {
				q.order = q.order[1:]
			}
			return
		}
	}
}

// compact drops forgotten hashes from the order list, at most once per nativeQuotaFlows shed.
func (q *nativeQuota) compact() {
	live := q.order[:0]
	for _, hash := range q.order {
		if q.flows[hash] != nil {
			live = append(live, hash)
		}
	}
	q.order = live
}

// victims are this replica's flows to evict first at the cell-wide cap: at least
// store.NativeFlowMinEvictAge old, from a prefix over its fair share, most crowded prefix first
// and oldest first within it.
func (q *nativeQuota) victims(now time.Time, minAge time.Duration) []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.init()
	type cand struct {
		hash           string
		agg, mid, leaf int
		created        time.Time
	}
	var out []cand
	for hash, f := range q.flows {
		if f.evicted || f.created.After(now.Add(-minAge)) || !overFair(q.counts, f.keys, f.v6, 0) {
			continue
		}
		out = append(out, cand{hash, q.counts[f.keys[2]], q.counts[f.keys[1]], q.counts[f.keys[0]], f.created})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.agg != b.agg {
			return a.agg > b.agg
		}
		if a.mid != b.mid {
			return a.mid > b.mid
		}
		if a.leaf != b.leaf {
			return a.leaf > b.leaf
		}
		if !a.created.Equal(b.created) {
			return a.created.Before(b.created)
		}
		return a.hash < b.hash
	})
	hashes := make([]string, 0, min(len(out), nativeVictimLimit))
	for _, c := range out[:min(len(out), nativeVictimLimit)] {
		hashes = append(hashes, c.hash)
	}
	return hashes
}

// evicted marks a flow the store evicted: still counted, never offered again.
func (q *nativeQuota) evicted(hash string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if f := q.flows[hash]; f != nil {
		f.evicted = true
	}
}

// allowNativeIP is allowPerIP for the native routes and the web sign-in routing step, counted in
// memory under an iphash token on every backend, never in the shared database windows.
func (s *Server) allowNativeIP(r *http.Request, bucket string, limit int, window time.Duration) bool {
	token := "unknown"
	if s.ipHasher != nil {
		if t := s.ipHasher.HashBucket(s.requestIP(r)); t != "" {
			token = t
		}
	}
	return s.allowLocalAttempt(bucket+":"+token, limit, window)
}
