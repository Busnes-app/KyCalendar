package contentkey

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

func p(rs ...Record) [][32]byte {
	var hs [][32]byte
	for _, r := range rs {
		hs = append(hs, r.Hash())
	}
	return hs
}

func sameHeads(got [][32]byte, want ...Record) bool {
	w, g := p(want...), slices.Clone(got)
	for _, x := range [][][32]byte{w, g} {
		slices.SortFunc(x, func(a, b [32]byte) int { return slices.Compare(a[:], b[:]) })
	}
	return slices.Equal(g, w)
}

func permutations(rs []Record) [][]Record {
	if len(rs) <= 1 {
		return [][]Record{slices.Clone(rs)}
	}
	var out [][]Record
	for i := range rs {
		rest := append(slices.Clone(rs[:i]), rs[i+1:]...)
		for _, perm := range permutations(rest) {
			out = append(out, append([]Record{rs[i]}, perm...))
		}
	}
	return out
}

func TestV2DeviceChain(t *testing.T) {
	ids := identity1(t)
	r1 := makeDevice(t, devSpec{seq: 1, action: "add", device: "d1"})
	r2 := makeDevice(t, devSpec{seq: 2, parents: p(r1), action: "add", device: "d2", signer: "d1"})

	t.Run("linear", func(t *testing.T) {
		dc := VerifyDeviceChain(tOrg, tAccount, ids, []Record{r2, r1})
		accepted(t, dc.Refused, r1, r2)
		if len(dc.Devices) != 2 || !sameHeads(dc.Heads, r2) {
			t.Fatalf("state %v heads %d", dc.Devices, len(dc.Heads))
		}
	})
	t.Run("refused records", func(t *testing.T) {
		cases := map[string]Record{
			"unknown signer":           makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3", signer: "d9"}),
			"device ID already added":  makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d1", signer: "d2"}),
			"revoke of an unknown":     makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "revoke", device: "d9", signer: "d2"}),
			"identity outside a reset": makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3"}),
		}
		gap := makeDevice(t, devSpec{seq: 3, parents: [][32]byte{hashOf("m")}, action: "add", device: "d3"})
		if dc := VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2, gap}); !errors.Is(dc.Refused[gap.Hash()], ErrGap) {
			t.Errorf("a record whose parent was never served: %v", dc.Refused[gap.Hash()])
		}
		// A record past a gap is behind the gap too, not a fresh start at the empty state.
		pastGap := makeDevice(t, devSpec{seq: 4, parents: p(gap), action: "add", device: "d4"})
		if dc := VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2, gap, pastGap}); !errors.Is(dc.Refused[pastGap.Hash()], ErrGap) {
			t.Errorf("a record past a gap: %v", dc.Refused[pastGap.Hash()])
		}
		for name, r := range cases {
			dc := VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2, r})
			if dc.Refused[r.Hash()] == nil {
				t.Errorf("%s: accepted", name)
			}
			if !sameHeads(dc.Heads, r2) {
				t.Errorf("%s: heads moved", name)
			}
		}
	})
	t.Run("a successor skipping only refused records is the branch; skipping an accepted one forks", func(t *testing.T) {
		bad := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3", signer: "d9"})
		next := makeDevice(t, devSpec{seq: 4, parents: p(r2), action: "add", device: "d4", signer: "d1"})
		dc := VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2, bad, next})
		accepted(t, dc.Refused, next)
		if !sameHeads(dc.Heads, next) {
			t.Fatal("a jump over a refused record is a fork")
		}
		good := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3", signer: "d2"})
		dc = VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2, good, next})
		if !sameHeads(dc.Heads, good, next) || dc.Devices != nil {
			t.Fatal("skipping an accepted record isn't a fork")
		}
	})
	t.Run("the revocation cutoff", func(t *testing.T) {
		r3 := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3", signer: "d2"})
		r4 := makeDevice(t, devSpec{seq: 4, parents: p(r3), action: "revoke", device: "d1", signer: "d2"})
		after := makeDevice(t, devSpec{seq: 5, parents: p(r4), action: "add", device: "d4", signer: "d1"})
		oldParent := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d5", signer: "d1"})
		for _, order := range [][]Record{{r1, r2, r3, r4, after, oldParent}, {oldParent, after, r4, r3, r2, r1}} {
			dc := VerifyDeviceChain(tOrg, tAccount, ids, order)
			accepted(t, dc.Refused, r1, r2, r3, r4)
			refusedWith(t, dc.Refused, after)
			refusedWith(t, dc.Refused, oldParent)
			if !sameHeads(dc.Heads, r4) {
				t.Fatal("the revoked device's old-parent record made a fork")
			}
			if _, ok := dc.Devices["d1"]; ok || !dc.Revoked["d1"] {
				t.Fatal("d1 is still listed")
			}
			env := sampleEnvelope(t, "d1")
			if dc.VerifyLive(env, false) != nil {
				t.Fatal("an envelope d1 signed before its revocation is refused")
			}
			if dc.VerifyLive(env, true) == nil {
				t.Fatal("an envelope first received after the revocation is accepted")
			}
		}
	})
	t.Run("a live record by a key outside the chain or with a bad signature is refused", func(t *testing.T) {
		dc := VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2})
		if dc.VerifyLive(sampleEnvelope(t, "d2"), false) != nil {
			t.Fatal("d2's envelope refused")
		}
		if dc.VerifyLive(sampleEnvelope(t, "d9"), false) == nil {
			t.Fatal("an envelope by a device not in the chain is accepted")
		}
		bad := sampleEnvelope(t, "d2")
		bad.Sigs[0].Sig = sampleEnvelope(t, "d1").Sigs[0].Sig
		if dc.VerifyLive(bad, false) == nil {
			t.Fatal("a bad signature is accepted")
		}
		missing := sampleEnvelope(t, "d2")
		missing.Sigs = nil
		if dc.VerifyLive(missing, false) == nil {
			t.Fatal("a missing signature is accepted")
		}
	})
}

func sampleEnvelope(t *testing.T, dev string) Record {
	return signed(t, mustRecord(t, TypeEnvelope, tOrg, s(tAccount), hb(hashOf("B")), s("usr_bob"), u(1), hb(hashOf("f")),
		s("REQUEST"), s("uid-1"), nil, u(3), s("20261206T100000Z"), s("internal"), hb(hashOf("s")), s("msg-1"), nil,
		hb(hashOf("c"))), devRef(tAccount, dev), devKey(t, dev))
}

// Own-chain endings are order-free (round 10 Gemini H1), and mutual device revokes pause
// until the identity key's re-anchor removes both (Chain core item 3).
func TestV2DeviceEndingsOrderFree(t *testing.T) {
	ids := identity1(t)
	r1 := makeDevice(t, devSpec{seq: 1, action: "add", device: "d1"})
	r2 := makeDevice(t, devSpec{seq: 2, parents: p(r1), action: "add", device: "d2", signer: "d1"})

	t.Run("two mutual revokes", func(t *testing.T) {
		r3 := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3", signer: "d2"})
		r4 := makeDevice(t, devSpec{seq: 4, parents: p(r3), action: "revoke", device: "d1", signer: "d2"})
		r3b := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "revoke", device: "d2", signer: "d1"})
		for _, order := range permutations([]Record{r1, r2, r3, r4, r3b}) {
			dc := VerifyDeviceChain(tOrg, tAccount, ids, order)
			accepted(t, dc.Refused, r3, r4, r3b)
			if !sameHeads(dc.Heads, r4, r3b) {
				t.Fatal("mutual revokes aren't one fork in every order")
			}
		}
		drop := []Cutoff{{ChainID("bundle", tAccount), hashOf("b"), true}}
		re := makeDevice(t, devSpec{seq: 5, parents: p(r4, r3b), action: "re-anchor", cutoffs: drop})
		dc := VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2, r3, r4, r3b, re})
		accepted(t, dc.Refused, re)
		if !sameHeads(dc.Heads, re) || len(dc.Devices) != 0 {
			t.Fatalf("the identity re-anchor didn't remove both: %v", dc.Devices)
		}
		for name, bad := range map[string]Record{
			"keeps d1":                 makeDevice(t, devSpec{seq: 5, parents: p(r4, r3b), action: "re-anchor", cutoffs: drop, state: []string{"d1"}}),
			"keeps d2":                 makeDevice(t, devSpec{seq: 5, parents: p(r4, r3b), action: "re-anchor", cutoffs: drop, state: []string{"d2"}}),
			"keeps the branch d3":      makeDevice(t, devSpec{seq: 5, parents: p(r4, r3b), action: "re-anchor", cutoffs: drop, state: []string{"d3"}}),
			"signed by d3":             makeDevice(t, devSpec{seq: 5, parents: p(r4, r3b), action: "re-anchor", cutoffs: drop, signer: "d3"}),
			"drops d3 without cutoffs": makeDevice(t, devSpec{seq: 5, parents: p(r4, r3b), action: "re-anchor"}),
		} {
			dc := VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2, r3, r4, r3b, bad})
			if dc.Refused[bad.Hash()] == nil {
				t.Errorf("re-anchor that %s is accepted", name)
			}
		}
		missing := makeDevice(t, devSpec{seq: 5, parents: p(r4), action: "add", device: "d6", signer: "d2"})
		dc = VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2, r3, r4, r3b, missing})
		if len(dc.Heads) != 2 {
			t.Fatal("a record naming one head ended the fork")
		}
	})

	t.Run("re-anchor states the dominator's state, whichever parent sorts first", func(t *testing.T) {
		// Both branches add a device, so the state at either parent keeps one the re-anchor drops.
		a := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3", signer: "d1"})
		b := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d4", signer: "d2"})
		drop := []Cutoff{{ChainID("bundle", tAccount), hashOf("b"), true}}
		re := makeDevice(t, devSpec{seq: 4, parents: p(a, b), action: "re-anchor", cutoffs: drop, state: []string{"d1", "d2"}})
		dc := VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2, a, b, re})
		accepted(t, dc.Refused, re)
		if !sameHeads(dc.Heads, re) || len(dc.Devices) != 2 {
			t.Fatalf("the re-anchor didn't settle at r2's state: %v", dc.Devices)
		}
	})

	t.Run("an ending an earlier ending leaves dead refuses nothing", func(t *testing.T) {
		// e revokes d2, so a (by d2, beside e) is refused. f revokes d3 below a re-anchor that
		// merges e's and a's branches: f depends on a, so it must not refuse c (by d3) first.
		r3 := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3", signer: "d1"})
		e := makeDevice(t, devSpec{seq: 4, parents: p(r3), action: "revoke", device: "d2", signer: "d1"})
		a := makeDevice(t, devSpec{seq: 4, parents: p(r3), action: "add", device: "d4", signer: "d2"})
		c := makeDevice(t, devSpec{seq: 4, parents: p(r3), action: "add", device: "d5", signer: "d3"})
		drop := []Cutoff{{ChainID("bundle", tAccount), hashOf("b"), true}}
		m := makeDevice(t, devSpec{seq: 5, parents: p(e, a), action: "re-anchor", cutoffs: drop, state: []string{"d1", "d3"}})
		f := makeDevice(t, devSpec{seq: 6, parents: p(m), action: "revoke", device: "d3", signer: "d1"})
		for _, perm := range permutations([]Record{e, a, c, m, f}) {
			dc := VerifyDeviceChain(tOrg, tAccount, ids, append([]Record{r1, r2, r3}, perm...))
			accepted(t, dc.Refused, e, c)
			if !errors.Is(dc.Refused[a.Hash()], ErrEnded) || dc.Refused[f.Hash()] == nil || !sameHeads(dc.Heads, e, c) {
				t.Fatalf("a %v, f %v, heads %d", dc.Refused[a.Hash()], dc.Refused[f.Hash()], len(dc.Heads))
			}
		}
	})

	t.Run("three-way cycle forms one fork in all six orders", func(t *testing.T) {
		a3 := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3", signer: "d2"})
		x1 := makeDevice(t, devSpec{seq: 4, parents: p(a3), action: "revoke", device: "d2", signer: "d1"})
		x2 := makeDevice(t, devSpec{seq: 4, parents: p(a3), action: "revoke", device: "d3", signer: "d2"})
		x3 := makeDevice(t, devSpec{seq: 4, parents: p(a3), action: "revoke", device: "d1", signer: "d3"})
		for _, perm := range permutations([]Record{x1, x2, x3}) {
			dc := VerifyDeviceChain(tOrg, tAccount, ids, append([]Record{r1, r2, a3}, perm...))
			accepted(t, dc.Refused, x1, x2, x3)
			if !sameHeads(dc.Heads, x1, x2, x3) {
				t.Fatal("the three-way cycle isn't one fork")
			}
		}
		re := makeDevice(t, devSpec{seq: 5, parents: p(x1, x2, x3), action: "re-anchor"})
		dc := VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2, a3, x1, x2, x3, re})
		accepted(t, dc.Refused, re)
		if len(dc.Devices) != 0 {
			t.Fatal("the re-anchor kept a device")
		}
	})

	t.Run("condensed ending graph: a record after its signer's own ending is refused", func(t *testing.T) {
		a3 := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3", signer: "d2"})
		a4 := makeDevice(t, devSpec{seq: 4, parents: p(a3), action: "add", device: "d4", signer: "d3"})
		e1 := makeDevice(t, devSpec{seq: 5, parents: p(a4), action: "revoke", device: "d2", signer: "d1"})
		e2 := makeDevice(t, devSpec{seq: 5, parents: p(a4), action: "revoke", device: "d3", signer: "d2"})
		e3 := makeDevice(t, devSpec{seq: 5, parents: p(a4), action: "revoke", device: "d1", signer: "d3"})
		e4 := makeDevice(t, devSpec{seq: 6, parents: p(e3), action: "revoke", device: "d4", signer: "d1"})
		for _, perm := range permutations([]Record{e1, e2, e3, e4}) {
			dc := VerifyDeviceChain(tOrg, tAccount, ids, append([]Record{r1, r2, a3, a4}, perm...))
			accepted(t, dc.Refused, e1, e2, e3)
			refusedWith(t, dc.Refused, e4)
			if dc.Revoked["d4"] || !sameHeads(dc.Heads, e1, e2, e3) {
				t.Fatal("d4 lost its authority, or the fork changed")
			}
		}
	})

	t.Run("a one-way ending refuses the ended signer's branch", func(t *testing.T) {
		a3 := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3", signer: "d2"})
		rv := makeDevice(t, devSpec{seq: 4, parents: p(a3), action: "revoke", device: "d1", signer: "d3"})
		sib := makeDevice(t, devSpec{seq: 4, parents: p(a3), action: "revoke", device: "d2", signer: "d1"})
		for _, perm := range permutations([]Record{rv, sib}) {
			dc := VerifyDeviceChain(tOrg, tAccount, ids, append([]Record{r1, r2, a3}, perm...))
			accepted(t, dc.Refused, rv)
			refusedWith(t, dc.Refused, sib)
			if !sameHeads(dc.Heads, rv) || dc.Revoked["d2"] {
				t.Fatal("the ended signer's sibling counted")
			}
		}
	})
}

// Web enrollment and resets (EE18): the identity key signs the first record and a reset's
// records; an old identity key's device add after the reset is refused.
func TestV2DeviceIdentityReset(t *testing.T) {
	r1 := makeDevice(t, devSpec{seq: 1, action: "add", device: "d1"})
	r2 := makeDevice(t, devSpec{seq: 2, parents: p(r1), action: "add", device: "d2", signer: "d1"})
	h2 := r2.Hash()
	ids := []IdentityEpoch{
		{Version: "1", Key: sigKey(t, 1).Public(), Ended: true, EndHeads: [][32]byte{h2}},
		{Version: "2", Key: sigKey(t, 2).Public(), Start: &h2},
	}
	reset := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "revoke", device: "d1", idVer: 2, idKey: 2})
	reset2 := makeDevice(t, devSpec{seq: 4, parents: p(reset), action: "add", device: "d3", idVer: 2, idKey: 2})
	byD3 := makeDevice(t, devSpec{seq: 5, parents: p(reset2), action: "add", device: "d4", signer: "d3"})
	lateID := makeDevice(t, devSpec{seq: 6, parents: p(byD3), action: "add", device: "d5", idVer: 2, idKey: 2})
	oldID := makeDevice(t, devSpec{seq: 4, parents: p(reset), action: "add", device: "d6"})
	dc := VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2, reset, reset2, byD3, lateID, oldID})
	accepted(t, dc.Refused, r1, r2, reset, reset2, byD3)
	refusedWith(t, dc.Refused, lateID)
	refusedWith(t, dc.Refused, oldID)

	t.Run("web enrollment: the device chain starts under the current identity", func(t *testing.T) {
		ids := []IdentityEpoch{
			{Version: "1", Key: sigKey(t, 1).Public(), Ended: true}, // the enrollment key, destroyed
			{Version: "2", Key: sigKey(t, 2).Public()},
		}
		first := makeDevice(t, devSpec{seq: 1, action: "add", device: "d1", idVer: 2, idKey: 2})
		old := makeDevice(t, devSpec{seq: 1, action: "add", device: "d2"})
		dc := VerifyDeviceChain(tOrg, tAccount, ids, []Record{first, old})
		accepted(t, dc.Refused, first)
		refusedWith(t, dc.Refused, old)
	})
}

// A device a re-anchor dropped is ended like a revoked one, and nothing relies on a forked
// chain (PR security review P1).
func TestV2DroppedAndForkedDevicesAreNotLive(t *testing.T) {
	ids := identity1(t)
	r1 := makeDevice(t, devSpec{seq: 1, action: "add", device: "d1"})
	r2 := makeDevice(t, devSpec{seq: 2, parents: p(r1), action: "add", device: "d2", signer: "d1"})
	r3 := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3", signer: "d2"})
	r4 := makeDevice(t, devSpec{seq: 4, parents: p(r3), action: "revoke", device: "d1", signer: "d2"})
	r3b := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "revoke", device: "d2", signer: "d1"})
	forked := VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2, r3, r4, r3b})
	for _, dev := range []string{"d1", "d2", "d3"} {
		if forked.VerifyLive(sampleEnvelope(t, dev), false) == nil {
			t.Fatalf("a live record by %s verifies on a forked chain", dev)
		}
	}
	drop := []Cutoff{{ChainID("bundle", tAccount), hashOf("b"), true}}
	re := makeDevice(t, devSpec{seq: 5, parents: p(r4, r3b), action: "re-anchor", cutoffs: drop})
	dc := VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2, r3, r4, r3b, re})
	if dc.VerifyLive(sampleEnvelope(t, "d3"), true) == nil {
		t.Fatal("a device the re-anchor dropped still speaks for the account")
	}
	if dc.VerifyLive(sampleEnvelope(t, "d3"), false) != nil {
		t.Fatal("a record d3 signed before its ending was learned is refused")
	}
}

func devName(i int) string { return fmt.Sprintf("d%d", i) }

// addLine is a device chain of k+1 adds in a line, d0 by the identity key and the rest by d0.
func addLine(t testing.TB, k int) []Record {
	t.Helper()
	recs := []Record{makeDevice(t, devSpec{seq: 1, action: "add", device: devName(0)})}
	for i := 1; i <= k; i++ {
		recs = append(recs, makeDevice(t, devSpec{seq: uint64(i + 1), parents: p(recs[i-1]), action: "add", device: devName(i), signer: devName(0)}))
	}
	return recs
}

// concurrentRevokes is a near-cap device chain an account holder can sign alone: k devices
// added in a line, then k+1 sibling revokes, each by one device of the next, so every revoke
// is a competing ending with an edge to its neighbour.
func concurrentRevokes(t testing.TB, k int) []Record {
	t.Helper()
	recs := addLine(t, k)
	head := recs[k]
	for i := 0; i <= k; i++ {
		recs = append(recs, makeDevice(t, devSpec{seq: uint64(k + 2), parents: p(head), action: "revoke", device: devName((i + 1) % (k + 1)), signer: devName(i)}))
	}
	return recs
}

func TestV2EndingGraphIsBounded(t *testing.T) {
	ids := identity1(t)
	recs := concurrentRevokes(t, 400)
	line := addLine(t, len(recs)-1) // as many records and signatures, no ending at all
	timed := func(rs []Record) (*DeviceChain, time.Duration) {
		start := time.Now()
		dc := VerifyDeviceChain(tOrg, tAccount, ids, rs)
		return dc, time.Since(start)
	}
	_, base := timed(line)
	dc, d := timed(recs)
	t.Logf("competing revokes %v, line %v", d, base)
	// Signature checks dominate both; the ending graph may add little on top (it was ~40x).
	if d > 4*base+250*time.Millisecond {
		t.Fatalf("%d records with 401 competing revokes took %v; the same count in a line took %v", len(recs), d, base)
	}
	if len(dc.Heads) != 401 || len(dc.Refused) != 0 {
		t.Fatalf("heads %d, refused %d: a revoke cycle stays a fork", len(dc.Heads), len(dc.Refused))
	}
}

func BenchmarkV2EndingGraph(b *testing.B) {
	recs := concurrentRevokes(b, 400)
	ids := identity1(b)
	for b.Loop() {
		VerifyDeviceChain(tOrg, tAccount, ids, recs)
	}
}

func TestV2RoundsAreCapped(t *testing.T) {
	ids := identity1(t)
	r1 := makeDevice(t, devSpec{seq: 1, action: "add", device: "d1"})
	r2 := makeDevice(t, devSpec{seq: 2, parents: p(r1), action: "add", device: "d2", signer: "d1"})
	revoke := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "revoke", device: "d2", signer: "d1"})
	sibling := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3", signer: "d2"})
	recs := []Record{r1, r2, revoke, sibling}
	// The revoke refuses its sibling in a second round; with one round allowed, nothing settles.
	if dc := VerifyDeviceChain(tOrg, tAccount, ids, recs); dc.Refused[sibling.Hash()] == nil || !sameHeads(dc.Heads, revoke) {
		t.Fatalf("two rounds: heads %d, sibling %v", len(dc.Heads), dc.Refused[sibling.Hash()])
	}
	defer func(n int) { maxChainRounds = n }(maxChainRounds)
	maxChainRounds = 1
	dc := VerifyDeviceChain(tOrg, tAccount, ids, recs)
	for _, r := range recs {
		if !errors.Is(dc.Refused[r.Hash()], ErrTooLong) {
			t.Fatalf("a chain past the round cap kept a record: %v", dc.Refused[r.Hash()])
		}
	}
	if len(dc.Accepted) != 0 || len(dc.Heads) != 0 {
		t.Fatal("a chain past the round cap has a state")
	}
}

// A device re-anchor that drops a branch's add(D3) leaves D3 no kept part anywhere, while a
// device held at the dominator keeps what the re-anchor's cutoffs name.
func TestV2DeviceReanchorDiscardsBranchAdditions(t *testing.T) {
	ids := identity1(t)
	r1 := makeDevice(t, devSpec{seq: 1, action: "add", device: "d1"})
	r2 := makeDevice(t, devSpec{seq: 2, parents: p(r1), action: "add", device: "d2", signer: "d1"})
	r3 := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3", signer: "d2"})
	r4 := makeDevice(t, devSpec{seq: 4, parents: p(r3), action: "revoke", device: "d1", signer: "d2"})
	r3b := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "revoke", device: "d2", signer: "d1"})
	named := Cutoff{ChainID("roster", "G"), hashOf("r"), true}
	re := makeDevice(t, devSpec{seq: 5, parents: p(r4, r3b), action: "re-anchor", cutoffs: []Cutoff{named}})
	dc := VerifyDeviceChain(tOrg, tAccount, ids, []Record{r1, r2, r3, r4, r3b, re})
	accepted(t, dc.Refused, re)
	if cs, ended := dc.Endings["d3"]; !ended || len(cs) == 0 || len(cs[0]) != 0 {
		t.Fatalf("branch-added d3: %v", cs)
	}
	if !slices.ContainsFunc(slices.Concat(dc.Endings["d1"]...), func(c Cutoff) bool { return c.Head == named.Head }) {
		t.Fatal("d1, held at the dominator, lacks the re-anchor's cutoff")
	}
	// d2, revoked on a branch and dropped by the re-anchor, keeps both endings apart: the
	// narrowest decides (no later ending widens an earlier one).
	if n := len(dc.Endings["d2"]); n != 2 {
		t.Fatalf("d2 has %d endings", n)
	}
}

// Every device a write leaves inactive is dropped: an explicit revoke, and a device a
// re-anchor leaves out; a forked result settles nothing.
func TestDroppedDevices(t *testing.T) {
	ids := identity1(t)
	r1 := makeDevice(t, devSpec{seq: 1, action: "add", device: "d1"})
	r2 := makeDevice(t, devSpec{seq: 2, parents: p(r1), action: "add", device: "d2", signer: "d1"})
	r3 := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "add", device: "d3", signer: "d2"})
	r4 := makeDevice(t, devSpec{seq: 4, parents: p(r3), action: "revoke", device: "d1", signer: "d2"})
	r3b := makeDevice(t, devSpec{seq: 3, parents: p(r2), action: "revoke", device: "d2", signer: "d1"})
	named := Cutoff{ChainID("roster", "G"), hashOf("r"), true}
	re := makeDevice(t, devSpec{seq: 5, parents: p(r4, r3b), action: "re-anchor", cutoffs: []Cutoff{named}})
	chain := func(rs ...Record) *DeviceChain { return VerifyDeviceChain(tOrg, tAccount, ids, rs) }

	if got := DroppedDevices(chain(r1, r2, r3), chain(r1, r2, r3, r4)); !slices.Equal(got, []string{"d1"}) {
		t.Fatalf("a revoke dropped %v", got)
	}
	before := chain(r1, r2, r3, r4, r3b)
	after := chain(r1, r2, r3, r4, r3b, re)
	accepted(t, after.Refused, re)
	if _, kept := after.Devices["d3"]; kept {
		t.Fatal("fixture: the re-anchor keeps the branch-added d3")
	}
	got := DroppedDevices(before, after)
	if !slices.Contains(got, "d3") {
		t.Fatalf("the re-anchor dropped %v, want d3 among them", got)
	}
	for _, id := range got {
		if _, kept := after.Devices[id]; kept {
			t.Fatalf("%s is still active but was dropped", id)
		}
	}
	forked := &DeviceChain{Heads: make([][32]byte, 2)}
	if DroppedDevices(before, forked) != nil || DroppedDevices(nil, after) != nil || DroppedDevices(before, nil) != nil {
		t.Fatal("a forked or missing chain dropped devices")
	}
}
