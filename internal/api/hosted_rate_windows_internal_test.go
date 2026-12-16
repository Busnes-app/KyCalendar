package api

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A hosted server never stores a client address in a rate window (issue #344, hosted privacy
// rule): per-IP windows key on the iphash token, an IPv6 client by its /64, on PostgreSQL in the
// database and on SQLite in memory alike. A single-tenant server keeps the exact address.
func TestHostedRateWindowsStoreNoAddress(t *testing.T) {
	base, _ := davInternalServer(t)
	cfg := *base.config
	cfg.Tenancy.Multi = true
	s := NewServer(&cfg, base.store)
	t.Cleanup(s.Close)

	hit := func(srv *Server, peer string) {
		r := httptest.NewRequest("GET", "/book/x", nil)
		r.RemoteAddr = peer
		srv.allowPerIP(r, "book-view", 60, time.Minute)
	}
	for _, peer := range []string{"203.0.113.9:41000", "[2001:db8:aa:bb::1]:41000", "[2001:db8:aa:bb::2]:41000"} {
		hit(s, peer)
	}
	v4, v6 := s.ipHasher.HashBucket("203.0.113.9"), s.ipHasher.HashBucket("2001:db8:aa:bb::1")
	if v4 == "" || v6 == "" || v4 == v6 || v6 != s.ipHasher.HashBucket("2001:db8:aa:bb::2") {
		t.Fatalf("tokens: v4 %q, v6 %q", v4, v6)
	}
	keys := WindowKeysForTest(s)
	found := map[string]bool{}
	for _, k := range keys {
		for _, addr := range []string{"203.0.113", "2001:db8", "/64"} {
			if strings.Contains(k, addr) {
				t.Fatalf("a hosted rate window holds a client address: %q", k)
			}
		}
		found[strings.TrimPrefix(k, "ip:")] = true
	}
	for _, want := range []string{"book-view:" + v4, "book-view:" + v6} {
		if !found[want] {
			t.Errorf("no window %q; keys: %v", want, keys)
		}
	}

	// Single-tenant: unchanged, the exact address (IPv6 by /64), shared across replicas.
	hit(base, "203.0.113.9:41000")
	hit(base, "[2001:db8:aa:bb::1]:41000")
	single := map[string]bool{}
	for _, k := range WindowKeysForTest(base) {
		single[strings.TrimPrefix(k, "ip:")] = true
	}
	if !single["book-view:203.0.113.9"] || !single["book-view:2001:db8:aa:bb::/64"] {
		t.Errorf("single-tenant keys changed: %v", WindowKeysForTest(base))
	}
}
