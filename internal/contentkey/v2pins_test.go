package contentkey

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"testing"
)

const pinOwner = "usr_bob" // the pin store's account; contacts are tAccount (makeBundle's)

// fakeChains is a reader's verified chain store: verified record hashes and proven ancestry.
type fakeChains struct {
	ok  map[[32]byte]bool
	anc map[[2][32]byte]bool
}

func newChains(rs ...Record) *fakeChains {
	c := &fakeChains{ok: map[[32]byte]bool{}, anc: map[[2][32]byte]bool{}}
	for _, r := range rs {
		c.ok[r.Hash()] = true
	}
	return c
}
func (c *fakeChains) Verified(_ []byte, r Record) bool { return c.ok[r.Hash()] }
func (c *fakeChains) IsAncestor(_ []byte, a, b [32]byte) bool {
	return c.anc[[2][32]byte{a, b}]
}

// pinChain builds a pins chain record by record and folds it.
type pinChain struct {
	t      *testing.T
	chains *fakeChains
	recs   []PinRecord
	names  map[string][32]byte
	seq    map[string]uint64
}

func newPinChain(t *testing.T, chains *fakeChains) *pinChain {
	return &pinChain{t: t, chains: chains, names: map[string][32]byte{}, seq: map[string]uint64{}}
}

func (c *pinChain) add(name string, parents []string, mode PinMode, p PinPayload) error {
	c.t.Helper()
	pt, err := p.Encode()
	if err != nil {
		return err
	}
	dec, err := DecodePins(pt)
	if err != nil {
		c.t.Fatal(err)
	}
	var ps [][32]byte
	seq := uint64(1)
	for _, n := range parents {
		ps = append(ps, c.names[n])
		seq = max(seq, c.seq[n]+1)
	}
	// The name keeps two record #1s with one payload apart; FoldPins takes payloads already opened.
	r := mustRecord(c.t, TypePins, tOrg, s(pinOwner), u(seq), prev(ps...), hb(sha256.Sum256(append(slicesClone(pt), name...))))
	c.seq[name] = seq
	r = signed(c.t, r, devRef(pinOwner, "d1"), devKey(c.t, "d1"))
	c.names[name] = r.Hash()
	c.recs = append(c.recs, PinRecord{Record: r, Payload: dec, Mode: mode})
	return nil
}

func (c *pinChain) mustAdd(name string, parents []string, mode PinMode, p PinPayload) {
	c.t.Helper()
	if err := c.add(name, parents, mode, p); err != nil {
		c.t.Fatal(err)
	}
}

func (c *pinChain) fold() (map[[32]byte]*PinState, map[[32]byte]error) {
	return FoldPins(tOrg, pinOwner, c.recs, c.chains)
}

// at is the computed state at the named heads.
func (c *pinChain) at(names ...string) *PinState {
	c.t.Helper()
	st, ref := c.fold()
	var out []*PinState
	for _, n := range names {
		s, ok := st[c.names[n]]
		if !ok {
			c.t.Fatalf("%s refused: %v", n, ref[c.names[n]])
		}
		out = append(out, s)
	}
	return JoinPins(c.chains, out...)
}

// observed is the root a choice over the named parents' state names.
func (c *pinChain) observed(parents ...string) [32]byte {
	var ps [][32]byte
	for _, n := range parents {
		ps = append(ps, c.names[n])
	}
	st := NewPinState()
	if len(parents) > 0 {
		st = c.at(parents...)
	}
	return st.observedRoot(pinOwner, ps)
}

func delta(cs ...change) PinPayload {
	p := PinPayload{}
	seen := map[[32]byte]bool{}
	for _, ch := range cs {
		p.Changes = append(p.Changes, ch.c)
		for _, e := range ch.ev {
			if !seen[e.Hash()] {
				seen[e.Hash()] = true
				p.Evidence = append(p.Evidence, e)
			}
		}
	}
	return p
}

// change is a PinChange with its evidence items.
type change struct {
	c  PinChange
	ev []PinEvidence
}

func set(key, value []byte, ev ...PinEvidence) change {
	var refs [][32]byte
	for _, e := range ev {
		refs = append(refs, e.Hash())
	}
	return change{PinChange{Key: key, Op: "set", Value: value, Evidence: refs}, ev}
}

func clr(key, value []byte) change {
	return change{PinChange{Key: key, Op: "clear", Value: value}, nil}
}

func contactKey(t testing.TB, ver uint64, k byte) []byte {
	return PinKey(PinContact, s(tAccount), u(ver), identityKey(t, k))
}

// contactPin pins bundle b (under its identity) as a contact candidate.
func contactPin(t testing.TB, b Record) change {
	v := b.FieldInt("identity key version")
	h := b.Hash()
	heads, _ := EncodeHashes(h)
	return set(PinKey(PinContact, s(tAccount), u(v), b.Field("identity public key")), heads, HeadEvidence(ChainID("bundle", tAccount), b))
}

func choose(t testing.TB, root [32]byte, ver uint64, k byte, observed [32]byte) change {
	key := PinKey(PinContactChoice, s(tAccount), hb(root), u(ver), identityKey(t, k))
	return set(key, nil, ChoiceEvidence(key, []byte("shown"), observed))
}

func TestV2PinsEncoding(t *testing.T) {
	b1 := makeBundle(t, bundleSpec{version: 1})
	ok := delta(contactPin(t, b1), set(PinKey(PinDefaultCalendar, s(pinOwner)), s("cal_1")))
	pt, err := ok.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodePins(pt); err != nil {
		t.Fatal(err)
	}
	root := CandidateRoot(tAccount, [][]byte{IdentityTuple(1, identityKey(t, 1))})
	pol := PinKey(PinOrgPolicy, s(tOrg))
	raw := func(changes [][]byte, evidence [][]byte) []byte {
		return bindB(s("delta"), bindB(append([][]byte{u(uint64(len(changes)))}, changes...)...), bindB(append([][]byte{u(uint64(len(evidence)))}, evidence...)...))
	}
	el := func(key []byte, op, v string) []byte { return bindB(key, s(op), s(v), emptyList) }
	ev := PinEvidence{Kind: "choice", Bytes: bindB(pol, s("x"), make([]byte, 32))}
	evH := ev.Hash()
	refs, _ := EncodeHashes(evH)
	evEl := bindB(evH[:], s(ev.Kind), ev.Bytes)
	badEv := bindB(make([]byte, 32), s(ev.Kind), ev.Bytes)
	note := sha256.Sum256(bindB(s("note"), s("x")))
	big := make([][]byte, maxPinChanges+1)
	for i := range big {
		big[i] = el(PinKey(PinDefaultCalendar, u(uint64(1000000+i))), "set", "c")
	}
	for name, b := range map[string][]byte{
		"unknown namespace":     raw([][]byte{el(PinKey("nickname", s("a")), "set", "x")}, nil),
		"wrong arity":           raw([][]byte{el(PinKey(PinOrgPolicy, s(tOrg), s("x")), "set", "confirm")}, nil),
		"bad operation":         raw([][]byte{el(pol, "replace", "confirm")}, nil),
		"bad policy":            raw([][]byte{el(pol, "set", "server-roster")}, nil),
		"clear with a value":    raw([][]byte{el(pol, "clear", "confirm")}, nil),
		"choice set with value": raw([][]byte{el(PinKey(PinContactChoice, s(tAccount), hb(root), u(1), identityKey(t, 1)), "set", "x")}, nil),
		"choice clear no tags":  raw([][]byte{bindB(PinKey(PinContactChoice, s(tAccount), hb(root), u(1), identityKey(t, 1)), s("clear"), emptyList, emptyList)}, nil),
		"duplicate key":         raw([][]byte{el(pol, "set", "confirm"), el(pol, "set", "admin-signed")}, nil),
		"unsorted":              raw([][]byte{el(PinKey(PinDefaultCalendar, s("b")), "set", "c"), el(PinKey(PinDefaultCalendar, s("a")), "set", "c")}, nil),
		"missing evidence":      raw([][]byte{bindB(pol, s("set"), s("confirm"), refs)}, nil),
		"unreferenced evidence": raw([][]byte{el(pol, "set", "confirm")}, [][]byte{evEl}),
		"evidence hash":         raw([][]byte{bindB(pol, s("set"), s("confirm"), mustList(make([]byte, 32)))}, [][]byte{badEv}),
		"evidence hash stated":  raw([][]byte{bindB(pol, s("set"), s("confirm"), refs)}, [][]byte{badEv}),
		"evidence kind":         raw([][]byte{bindB(pol, s("set"), s("confirm"), mustList(note[:]))}, [][]byte{bindB(note[:], s("note"), s("x"))}),
		"block root":            raw([][]byte{el(PinKey(PinBlock, s(tAccount), make([]byte, 32)), "set", string(mustList(IdentityTuple(1, identityKey(t, 1)))))}, nil),
		"half a no-root":        raw([][]byte{el(PinKey(PinOrgRoot, s(tOrg), ChainID("org-root", tOrg), nil), "set", "")}, nil),
		"root of another kind":  raw([][]byte{el(PinKey(PinOrgRoot, s(tOrg), ChainID("grant", tOrg), make([]byte, 32)), "set", "")}, nil),
		"hwm sequence":          raw([][]byte{el(PinKey(PinHWM, ChainID("bundle", tAccount), make([]byte, 32)), "set", string(bindB(s("01"))))}, nil),
		"verified digest":       raw([][]byte{el(PinKey(PinVerified, s(tAccount), u(1), identityKey(t, 1)), "set", string(bindB(s("short"))))}, nil),
		"bad identity key":      raw([][]byte{el(PinKey(PinVerified, s(tAccount), u(1), s("nokey")), "set", string(bindB(make([]byte, 32))))}, nil),
		"trailing bytes":        append(slicesClone(pt), 0),
		"too many changes":      raw(big, nil),
		"over 1 MiB":            raw([][]byte{el(PinKey(PinDefaultCalendar, s("a")), "set", string(make([]byte, maxPinDelta)))}, nil),
		"unknown payload":       bindB(s("snapshot"), emptyList, emptyList),
	} {
		if _, err := DecodePins(b); !errors.Is(err, ErrPins) {
			t.Errorf("%s: got %v, want ErrPins", name, err)
		}
	}
}

func slicesClone(b []byte) []byte { return append([]byte(nil), b...) }

func TestV2PinsSealBindsRecord(t *testing.T) {
	acct, err := NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pt, _ := delta(set(PinKey(PinDefaultCalendar, s(pinOwner)), s("cal_1"))).Encode()
	sealed, h, err := SealPins(acct.PublicKey(), tOrg, pinOwner, 3, 2, pt)
	if err != nil {
		t.Fatal(err)
	}
	rec := func(org, acctID string, seq uint64, ph [32]byte) Record {
		pv := emptyList
		if seq > 1 {
			pv = prev(hashOf("p"))
		}
		return mustRecord(t, TypePins, org, s(acctID), u(seq), pv, hb(ph))
	}
	if _, err := OpenPins(rec(tOrg, pinOwner, 2, h), acct, 3, sealed); err != nil {
		t.Fatal(err)
	}
	for name, try := range map[string]func() error{
		"org":          func() error { _, e := OpenPins(rec("org_other", pinOwner, 2, h), acct, 3, sealed); return e },
		"account":      func() error { _, e := OpenPins(rec(tOrg, tAccount, 2, h), acct, 3, sealed); return e },
		"sequence":     func() error { _, e := OpenPins(rec(tOrg, pinOwner, 3, h), acct, 3, sealed); return e },
		"key version":  func() error { _, e := OpenPins(rec(tOrg, pinOwner, 2, h), acct, 4, sealed); return e },
		"payload hash": func() error { _, e := OpenPins(rec(tOrg, pinOwner, 2, sha256.Sum256(nil)), acct, 3, sealed); return e },
	} {
		if try() == nil {
			t.Errorf("%s: a payload opened under another %s", name, name)
		}
	}
}

// The key-change block (Launch trust): a pinned contact whose served identity changes blocks
// sealing until the user confirms; display keeps the candidates.
func TestV2PinsKeyChangeBlock(t *testing.T) {
	b1 := makeBundle(t, bundleSpec{version: 1})
	b2 := makeBundle(t, bundleSpec{version: 2, parents: p(b1), idVer: 2, idKey: 2, prevIDVer: 1, prevIDKey: 1,
		cutoffs: []Cutoff{{ChainID("device", tAccount), hashOf("d"), true}}})
	b3 := makeBundle(t, bundleSpec{version: 1, idVer: 3, idKey: 3})
	c := newPinChain(t, newChains(b1, b2, b3))
	c.mustAdd("first", nil, PinFull, delta(contactPin(t, b1)))
	if got, ok := c.at("first").Contact(tAccount).SealTo(); !ok || got.Version != 1 {
		t.Fatalf("first sight: no sealing key")
	}
	c.mustAdd("swap", []string{"first"}, PinFull, delta(contactPin(t, b2)))
	tr := c.at("swap").Contact(tAccount)
	if _, ok := tr.SealTo(); ok || !tr.Blocked || len(tr.Candidates) != 2 {
		t.Fatalf("a changed identity key didn't block: %+v", tr)
	}
	c.mustAdd("confirm", []string{"swap"}, PinFull, delta(choose(t, tr.Root, 2, 2, c.observed("swap"))))
	if got, ok := c.at("confirm").Contact(tAccount).SealTo(); !ok || got.Version != 2 {
		t.Fatal("a confirmed new key doesn't seal")
	}
	// A third candidate makes a new root: the earlier choice no longer counts.
	c.mustAdd("third", []string{"confirm"}, PinFull, delta(contactPin(t, b3)))
	if _, ok := c.at("third").Contact(tAccount).SealTo(); ok {
		t.Fatal("a choice over an older candidate set still resolves the block")
	}
	// A choice whose evidence observed another state, or two choices, resolve nothing.
	tr = c.at("third").Contact(tAccount)
	c.mustAdd("stale", []string{"third"}, PinFull, delta(choose(t, tr.Root, 3, 3, c.observed("confirm"))))
	if _, ok := c.at("stale").Contact(tAccount).SealTo(); ok {
		t.Fatal("a choice naming another observed state counted")
	}
	c.mustAdd("two", []string{"third"}, PinFull, delta(choose(t, tr.Root, 3, 3, c.observed("third")), choose(t, tr.Root, 2, 2, c.observed("third"))))
	if tr := c.at("two").Contact(tAccount); !tr.Blocked {
		t.Fatal("two live choices didn't conflict")
	}
}

func TestV2PinsEvidence(t *testing.T) {
	b1 := makeBundle(t, bundleSpec{version: 1})
	b2 := makeBundle(t, bundleSpec{version: 2, parents: p(b1)})
	other := makeBundle(t, bundleSpec{version: 1, idVer: 2, idKey: 2})
	chains := newChains(b1, other)
	c := newPinChain(t, chains)
	// A head the reader hasn't verified pins nothing.
	c.mustAdd("unverified", nil, PinFull, delta(contactPin(t, b2)))
	if tr := c.at("unverified").Contact(tAccount); len(tr.Candidates) != 0 {
		t.Fatal("an unverified bundle head was pinned")
	}
	// Evidence for another identity doesn't pin this one.
	heads, _ := EncodeHashes(other.Hash())
	c.mustAdd("mismatch", nil, PinFull, delta(set(contactKey(t, 1, 1), heads, HeadEvidence(ChainID("bundle", tAccount), other))))
	if tr := c.at("mismatch").Contact(tAccount); len(tr.Candidates) != 0 {
		t.Fatal("a head under another identity was pinned")
	}
	// High-water marks need the head's own sequence, and drop an ancestor only with a proof.
	bc := ChainID("bundle", tAccount)
	hwm := func(r Record, seq uint64) change {
		h := r.Hash()
		return set(PinKey(PinHWM, bc, h[:]), bindB(u(seq)), HeadEvidence(bc, r))
	}
	c.mustAdd("wrong seq", nil, PinFull, delta(hwm(b1, 2)))
	if len(c.at("wrong seq").entries) != 0 {
		t.Fatal("a high-water mark with another sequence was kept")
	}
	chains.ok[b2.Hash()] = true
	c.mustAdd("h1", nil, PinFull, delta(hwm(b1, 1)))
	c.mustAdd("h2", []string{"h1"}, PinFull, delta(hwm(b2, 2)))
	if n := len(c.at("h2").entries); n != 2 {
		t.Fatalf("an ancestor head dropped without a proof: %d heads", n)
	}
	chains.anc[[2][32]byte{b1.Hash(), b2.Hash()}] = true
	if n := len(c.at("h2").entries); n != 1 {
		t.Fatalf("a proven ancestor head kept: %d heads", n)
	}
}

// Choices are observed-remove sets: a clear beats the set it names on every branch, and a new
// choice (a new tag) is never beaten by an older clear.
func TestV2PinsChoiceClear(t *testing.T) {
	b1 := makeBundle(t, bundleSpec{version: 1})
	b2 := makeBundle(t, bundleSpec{version: 1, idVer: 2, idKey: 2})
	c := newPinChain(t, newChains(b1, b2))
	c.mustAdd("pins", nil, PinFull, delta(contactPin(t, b1), contactPin(t, b2)))
	root := c.at("pins").Contact(tAccount).Root
	ch := choose(t, root, 1, 1, c.observed("pins"))
	c.mustAdd("chose", []string{"pins"}, PinFull, delta(ch))
	tag, _ := EncodeHashes(ch.c.Evidence[0])
	c.mustAdd("cleared", []string{"chose"}, PinFull, delta(clr(ch.c.Key, tag)))
	c.mustAdd("other", []string{"chose"}, PinFull, delta()) // a branch that still holds the tag
	c.mustAdd("merge", []string{"cleared", "other"}, PinFull, delta())
	for _, order := range [][]string{{"cleared", "other"}, {"other", "cleared"}} {
		if _, ok := c.at(order...).Contact(tAccount).SealTo(); ok {
			t.Fatalf("a cleared choice survived a join %v with a branch that kept it", order)
		}
		if _, ok := c.at(order...).evidence[ch.c.Evidence[0]]; ok {
			t.Fatalf("a removed choice's evidence survived a join %v", order)
		}
	}
	c.mustAdd("again", []string{"merge"}, PinFull, delta(choose(t, root, 1, 1, c.observed("merge"))))
	c.mustAdd("merge2", []string{"again", "cleared"}, PinFull, delta())
	if _, ok := c.at("merge2").Contact(tAccount).SealTo(); !ok {
		t.Fatal("an older clear beat a newer choice")
	}
	// A clear naming a tag its parent never held does nothing.
	c.mustAdd("unseen", []string{"pins"}, PinFull, delta(clr(ch.c.Key, tag)))
	if _, ok := c.at("unseen").entries[string(ch.c.Key)]; ok {
		t.Fatal("a clear of an unseen tag was recorded")
	}
	other, _ := EncodeHashes(ch.c.Evidence[0], hashOf("t"))
	c.mustAdd("partly", []string{"chose"}, PinFull, delta(clr(ch.c.Key, other)))
	if mustRoot(c.at("partly")) != mustRoot(c.at("chose")) {
		t.Fatal("a clear naming a tag its parent never held was applied")
	}
}

// Chain core item 4's pins row: an ended authority only narrows.
func TestV2PinsNarrowOnly(t *testing.T) {
	b1 := makeBundle(t, bundleSpec{version: 1})
	b2 := makeBundle(t, bundleSpec{version: 1, idVer: 2, idKey: 2})
	c := newPinChain(t, newChains(b1, b2))
	c.mustAdd("base", nil, PinFull, delta(contactPin(t, b1), set(PinKey(PinDefaultCalendar, s(pinOwner)), s("cal_1")),
		set(PinKey(PinVerified, s(tAccount), u(1), identityKey(t, 1)), bindB(hb(mustSN(t, 1, 1))))))
	base := c.at("base")
	root := base.Contact(tAccount).Root
	mark := PinKey(PinVerified, s(tAccount), u(1), identityKey(t, 1))
	for name, ch := range map[string]change{
		"clear of a mark":       clr(mark, nil),
		"default calendar":      set(PinKey(PinDefaultCalendar, s(pinOwner)), s("cal_2")),
		"clear of the default":  clr(PinKey(PinDefaultCalendar, s(pinOwner)), nil),
		"event calendar":        set(PinKey(PinEventCalendar, s(tAccount), s("uid1")), s("cal_2")),
		"choice":                choose(t, root, 1, 1, c.observed("base")),
		"first pin of a policy": set(PinKey(PinOrgPolicy, s(tOrg)), s("confirm")),
	} {
		c.mustAdd(name, []string{"base"}, PinNarrow, delta(ch))
		if r1, _ := c.at(name).Root(nil, nil, nil); r1 != mustRoot(base) {
			t.Errorf("%s from an ended authority changed the state", name)
		}
	}
	gen := orgGenesis(t, "confirm")
	c.chains.ok[gen.Hash()] = true
	c.mustAdd("empty", nil, PinFull, delta())
	for name, ch := range map[string]change{
		"first contact": contactPin(t, b1),
		"lax policy":    set(PinKey(PinOrgPolicy, s(tOrg)), s("confirm"), HeadEvidence(ChainID("org-root", tOrg), gen)),
	} {
		c.mustAdd(name, []string{"empty"}, PinNarrow, delta(ch))
		if len(c.at(name).entries) != 0 {
			t.Errorf("an ended authority's %s was pinned", name)
		}
	}
	c.mustAdd("narrow", []string{"base"}, PinNarrow, delta(contactPin(t, b2)))
	if _, ok := c.at("narrow").Contact(tAccount).SealTo(); ok {
		t.Fatal("an ended authority's new candidate didn't block")
	}
	blk := set(PinKey(PinBlock, s(tAccount), hb(root)), mustList(IdentityTuple(1, identityKey(t, 1))))
	c.mustAdd("blocked", []string{"base"}, PinNarrow, delta(blk))
	if _, ok := c.at("blocked").Contact(tAccount).SealTo(); ok {
		t.Fatal("an ended authority's block was dropped")
	}
	c.mustAdd("refused", []string{"base"}, PinRefused, delta())
	if _, ref := c.fold(); ref[c.names["refused"]] == nil {
		t.Fatal("a refused record was folded")
	}
}

func mustSN(t testing.TB, ver uint64, k byte) SafetyNumber {
	sn, err := IdentitySafetyNumber(tOrg, tAccount, ver, identityKey(t, k))
	if err != nil {
		t.Fatal(err)
	}
	return sn
}

func mustRoot(s *PinState) [32]byte { r, _ := s.Root(nil, nil, nil); return r }

func TestV2PinsVerifiedMark(t *testing.T) {
	b1 := makeBundle(t, bundleSpec{version: 1})
	c := newPinChain(t, newChains(b1))
	c.mustAdd("pin", nil, PinFull, delta(contactPin(t, b1)))
	c.mustAdd("wrong", []string{"pin"}, PinFull, delta(set(PinKey(PinVerified, s(tAccount), u(1), identityKey(t, 1)), bindB(hb(mustSN(t, 2, 1))))))
	if c.at("wrong").Contact(tAccount).Verified {
		t.Fatal("a mark naming another key's safety number verified this one")
	}
	c.mustAdd("right", []string{"pin"}, PinFull, delta(set(PinKey(PinVerified, s(tAccount), u(1), identityKey(t, 1)), bindB(hb(mustSN(t, 1, 1))))))
	if !c.at("right").Contact(tAccount).Verified {
		t.Fatal("an exact mark didn't verify")
	}
}

// A same-identity fork has no sealing key; a confirmation doesn't clear it, a successor that
// a proof shows collapses both heads does.
func TestV2PinsSameIdentityFork(t *testing.T) {
	b1 := makeBundle(t, bundleSpec{version: 1})
	f1 := makeBundle(t, bundleSpec{version: 2, parents: p(b1), inKey: 0x52})
	f2 := makeBundle(t, bundleSpec{version: 2, parents: p(b1), inKey: 0x53})
	m := makeBundle(t, bundleSpec{version: 3, parents: p(f1, f2)})
	chains := newChains(b1, f1, f2, m)
	c := newPinChain(t, chains)
	c.mustAdd("a", nil, PinFull, delta(contactPin(t, f1)))
	c.mustAdd("b", nil, PinFull, delta(contactPin(t, f2)))
	c.mustAdd("join", []string{"a", "b"}, PinFull, delta())
	c.mustAdd("linear", []string{"a"}, PinFull, delta(contactPin(t, f2)))
	if !c.at("linear").Contact(tAccount).Fork {
		t.Fatal("a second head pinned later replaced the first")
	}
	tr := c.at("join").Contact(tAccount)
	if _, ok := tr.SealTo(); ok || !tr.Fork {
		t.Fatalf("a same-identity fork has a sealing key: %+v", tr)
	}
	c.mustAdd("confirm", []string{"join"}, PinFull, delta(choose(t, tr.Root, 1, 1, c.observed("join"))))
	if _, ok := c.at("confirm").Contact(tAccount).SealTo(); ok {
		t.Fatal("a confirmation cleared a same-identity fork")
	}
	chains.anc[[2][32]byte{f1.Hash(), m.Hash()}] = true
	chains.anc[[2][32]byte{f2.Hash(), m.Hash()}] = true
	c.mustAdd("merged", []string{"join"}, PinFull, delta(contactPin(t, m)))
	if _, ok := c.at("merged").Contact(tAccount).SealTo(); !ok {
		t.Fatal("a successor naming both heads didn't collapse the fork")
	}
}

// Single choices agree across every parent or become unset.
func TestV2PinsSingleChoiceJoin(t *testing.T) {
	c := newPinChain(t, newChains())
	dc := PinKey(PinDefaultCalendar, s(pinOwner))
	c.mustAdd("root", nil, PinFull, delta(set(dc, s("cal_1"))))
	c.mustAdd("same", []string{"root"}, PinFull, delta())
	c.mustAdd("moved", []string{"root"}, PinFull, delta(set(dc, s("cal_2"))))
	c.mustAdd("cleared", []string{"root"}, PinFull, delta(clr(dc, nil)))
	if v, ok := c.at("root", "same").DefaultCalendar(pinOwner); !ok || v != "cal_1" {
		t.Fatal("parents that agree lost their choice")
	}
	for _, other := range []string{"moved", "cleared"} {
		if v, ok := c.at("same", other).DefaultCalendar(pinOwner); ok {
			t.Errorf("parents disagreeing (%s) kept %q", other, v)
		}
	}
}

// Join is associative, commutative and idempotent, so every reader computes one state.
func TestV2PinsJoinLaws(t *testing.T) {
	b := []Record{makeBundle(t, bundleSpec{version: 1}), makeBundle(t, bundleSpec{version: 1, idVer: 2, idKey: 2})}
	c := newPinChain(t, newChains(b...))
	rnd := rand.New(rand.NewPCG(1, 2))
	var names []string
	for i := range 12 {
		var chs []change
		if rnd.IntN(2) == 0 {
			chs = append(chs, contactPin(t, b[rnd.IntN(2)]))
		}
		chs = append(chs, set(PinKey(PinDefaultCalendar, s(pinOwner)), s([]string{"c1", "c2"}[rnd.IntN(2)])))
		n := string(rune('a' + i))
		c.mustAdd(n, nil, PinFull, delta(chs...))
		names = append(names, n)
	}
	for i := 0; i+2 < len(names); i++ {
		x, y, z := c.at(names[i]), c.at(names[i+1]), c.at(names[i+2])
		l := mustRoot(JoinPins(c.chains, JoinPins(c.chains, x, y), z))
		r := mustRoot(JoinPins(c.chains, x, JoinPins(c.chains, y, z)))
		if l != r || mustRoot(JoinPins(c.chains, x, y)) != mustRoot(JoinPins(c.chains, y, x)) || mustRoot(JoinPins(c.chains, x, x)) != mustRoot(x) {
			t.Fatalf("join laws fail at %d", i)
		}
	}
}

func orgGenesis(t testing.TB, policy string) Record {
	r := mustRecord(t, TypeOrgRoot, tOrg, u(1), emptyList, s("genesis"), s(tAccount), hb(hashOf("b")), emptyList, s(policy), emptyList, emptyList)
	return signed(t, r, devRef(tAccount, "d1"), devKey(t, "d1"))
}

func TestV2PinsOrgRoot(t *testing.T) {
	gen := orgGenesis(t, "confirm")
	rc := ChainID("org-root", tOrg)
	gh := gen.Hash()
	rootPin := set(PinKey(PinOrgRoot, s(tOrg), rc, gh[:]), nil, HeadEvidence(rc, gen))
	noRoot := set(PinKey(PinOrgRoot, s(tOrg), nil, nil), nil)
	c := newPinChain(t, newChains(gen))
	c.mustAdd("empty", nil, PinFull, delta())
	if o := c.at("empty").Org(tOrg); o.Policy != "confirm" || o.Blocked {
		t.Fatalf("an org with no root: %+v", o)
	}
	c.mustAdd("none", nil, PinFull, delta(noRoot))
	c.mustAdd("late", []string{"none"}, PinFull, delta(rootPin))
	o := c.at("late").Org(tOrg)
	if !o.Blocked || o.Active != nil || o.Policy != "admin-signed" {
		t.Fatalf("a late genesis was used before approval: %+v", o)
	}
	key := PinKey(PinOrgRootChoice, s(tOrg), hb(CandidateRoot(tOrg, o.Candidates)), rc, gh[:])
	c.mustAdd("approved", []string{"late"}, PinFull, delta(set(key, nil, ChoiceEvidence(key, nil, c.observed("late")))))
	if o := c.at("approved").Org(tOrg); o.Blocked || !bytes.Equal(o.Active, bindB(rc, gh[:])) || o.Policy != "admin-signed" {
		t.Fatalf("an approved genesis isn't pinned: %+v", o)
	}
	// A genesis the reader hasn't verified pins nothing.
	c2 := newPinChain(t, newChains())
	c2.mustAdd("x", nil, PinFull, delta(rootPin))
	if o := c2.at("x").Org(tOrg); len(o.Candidates) != 0 {
		t.Fatal("an unverified genesis was pinned")
	}
	// The policy needs a verified root record naming it; the stricter value wins a fork.
	adm := orgGenesis(t, "admin-signed")
	c3 := newPinChain(t, newChains(gen, adm))
	pol := PinKey(PinOrgPolicy, s(tOrg))
	c3.mustAdd("forged", nil, PinFull, delta(set(pol, s("confirm"), HeadEvidence(rc, adm))))
	if _, ok := c3.at("forged").entries[string(pol)]; ok {
		t.Fatal("a policy no root record names was pinned")
	}
	c3.mustAdd("strict", nil, PinFull, delta(rootPin, set(pol, s("admin-signed"), HeadEvidence(rc, adm))))
	c3.mustAdd("lax", nil, PinFull, delta(rootPin, set(pol, s("confirm"), HeadEvidence(rc, gen))))
	if o := c3.at("strict", "lax").Org(tOrg); o.Policy != "admin-signed" {
		t.Fatalf("the laxer policy won a fork: %s", o.Policy)
	}
	c3.mustAdd("lower", []string{"strict"}, PinFull, delta(set(pol, s("confirm"), HeadEvidence(rc, gen))))
	if o := c3.at("lower").Org(tOrg); o.Policy != "admin-signed" {
		t.Fatal("a pinned admin-signed policy was lowered")
	}
}

func TestV2PinsCheckpoint(t *testing.T) {
	b1 := makeBundle(t, bundleSpec{version: 1})
	b2 := makeBundle(t, bundleSpec{version: 1, idVer: 2, idKey: 2})
	c := newPinChain(t, newChains(b1, b2))
	c.mustAdd("a", nil, PinFull, delta(contactPin(t, b1)))
	c.mustAdd("b", nil, PinFull, delta(contactPin(t, b2), set(PinKey(PinDefaultCalendar, s(pinOwner)), s("cal_1"))))
	auth := [][]byte{bindB(ChainID("device", pinOwner), hb(hashOf("d")))}
	covered := []([32]byte){c.names["a"], c.names["b"]}
	if bytes.Compare(covered[0][:], covered[1][:]) > 0 {
		covered[0], covered[1] = covered[1], covered[0]
	}
	cp, err := c.at("a", "b").Checkpoint(pinOwner, covered, auth)
	if err != nil {
		t.Fatal(err)
	}
	c.mustAdd("cp", []string{"a", "b"}, PinFull, cp)
	if _, ref := c.fold(); ref[c.names["cp"]] != nil {
		t.Fatalf("an honest checkpoint was refused: %v", ref[c.names["cp"]])
	}
	if tr := c.at("cp").Contact(tAccount); !tr.Blocked {
		t.Fatal("a checkpoint resolved a fork")
	}
	st, err := StateFromCheckpoint(pinOwner, c.recs[len(c.recs)-1].Payload)
	if err != nil || mustRoot(st) != mustRoot(c.at("cp")) {
		t.Fatalf("a device starting from the checkpoint computes another state: %v", err)
	}
	// A checkpoint that drops an entry, with its root recomputed to match, isn't the join.
	short := NewPinState()
	short.entries = map[string]pinEntry{}
	for k, e := range c.at("a", "b").entries {
		if ns, _, _ := parsePinKey([]byte(k)); ns != PinContact || bytes.Contains([]byte(k), identityKey(t, 1)) {
			short.entries[k] = e
		}
	}
	short.evidence = c.at("a", "b").evidence
	short.collect()
	bad, _ := short.Checkpoint(pinOwner, covered, auth)
	c.mustAdd("drop", []string{"a", "b"}, PinFull, bad)
	wrongCover, _ := c.at("a", "b").Checkpoint(pinOwner, covered[:1], auth)
	c.mustAdd("cover", []string{"a", "b"}, PinFull, wrongCover)
	c.mustAdd("ended", []string{"a", "b"}, PinNarrow, cp)
	_, ref := c.fold()
	for _, n := range []string{"drop", "cover", "ended"} {
		if ref[c.names[n]] == nil {
			t.Errorf("checkpoint %q was accepted", n)
		}
	}
	tampered := *c.recs[len(c.recs)-1].Payload
	tampered.Root[0] ^= 1
	if _, err := StateFromCheckpoint(pinOwner, &tampered); err == nil {
		t.Fatal("a checkpoint whose root doesn't match its content started a device")
	}
}

// A recovery with no surviving device restores an older authentic store, then blocks every
// contact until the user confirms again and unsets the calendars (Launch trust; r19 M-4, r20 M-2).
func TestV2PinsRecovery(t *testing.T) {
	b1 := makeBundle(t, bundleSpec{version: 1})
	b2 := makeBundle(t, bundleSpec{version: 2, parents: p(b1), idVer: 2, idKey: 2, prevIDVer: 1, prevIDKey: 1,
		cutoffs: []Cutoff{{ChainID("device", tAccount), hashOf("d"), true}}})
	c := newPinChain(t, newChains(b1, b2))
	dc := PinKey(PinDefaultCalendar, s(pinOwner))
	ec := PinKey(PinEventCalendar, s(tAccount), s("uid1"))
	c.mustAdd("old", nil, PinFull, delta(contactPin(t, b1), set(dc, s("cal_1")), set(ec, s("cal_1"))))
	// Before the loss: the contact replaced its key and the user confirmed it.
	c.mustAdd("swap", []string{"old"}, PinFull, delta(contactPin(t, b2)))
	tr := c.at("swap").Contact(tAccount)
	c.mustAdd("confirmed", []string{"swap"}, PinFull, delta(choose(t, tr.Root, 2, 2, c.observed("swap"))))
	if _, ok := c.at("confirmed").Contact(tAccount).SealTo(); !ok {
		t.Fatal("setup: the confirmed key doesn't seal")
	}
	for _, from := range []string{"old", "confirmed"} { // a served prefix, and the whole store
		restored := c.at(from)
		rds, err := restored.RecoveryDeltas()
		if err != nil || len(rds) != 1 {
			t.Fatalf("recovery deltas: %d, %v", len(rds), err)
		}
		name := "recovered-" + from
		c.mustAdd(name, []string{from}, PinFull, rds[0])
		after := c.at(name)
		if _, ok := after.Contact(tAccount).SealTo(); ok {
			t.Errorf("%s: a contact seals after recovery without a new confirmation", from)
		}
		if _, ok := after.DefaultCalendar(pinOwner); ok {
			t.Errorf("%s: the default calendar survived recovery", from)
		}
		if _, ok := after.EventCalendar(tAccount, "uid1"); ok {
			t.Errorf("%s: an event calendar survived recovery", from)
		}
	}
	// The served prefix predates the replacement: the substituted key stays blocked until the
	// user confirms a current one.
	c.mustAdd("served-new", []string{"recovered-old"}, PinFull, delta(contactPin(t, b2)))
	tr = c.at("served-new").Contact(tAccount)
	if _, ok := tr.SealTo(); ok {
		t.Fatal("a key learned after recovery seals without confirmation")
	}
	c.mustAdd("reconfirmed", []string{"served-new"}, PinFull, delta(choose(t, tr.Root, 2, 2, c.observed("served-new"))))
	if got, ok := c.at("reconfirmed").Contact(tAccount).SealTo(); !ok || got.Version != 2 {
		t.Fatal("a confirmation after recovery doesn't resolve the block")
	}
}

func TestV2PinsFoldRefusals(t *testing.T) {
	c := newPinChain(t, newChains())
	c.mustAdd("a", nil, PinFull, delta())
	orphan := mustRecord(t, TypePins, tOrg, s(pinOwner), u(9), prev(hashOf("z")), hb(hashOf("y")))
	other := mustRecord(t, TypePins, tOrg, s(tAccount), u(1), emptyList, hb(hashOf("y")))
	pl := c.recs[0].Payload
	st, ref := FoldPins(tOrg, pinOwner, append(c.recs, PinRecord{orphan, pl, PinFull}, PinRecord{other, pl, PinFull}), nil)
	if _, ok := st[orphan.Hash()]; ok || ref[orphan.Hash()] == nil {
		t.Fatal("a record whose parent has no state was folded")
	}
	if ref[other.Hash()] == nil {
		t.Fatal("another account's pins record was folded")
	}
}

const v2PinVectorsPath = "testdata/v2-pins.json"

type pinVectors struct {
	Namespaces map[string]struct {
		Positive string `json:"positive"`
		Reject   string `json:"reject"`
	} `json:"namespaces"`
	Checkpoint struct {
		Account string `json:"account"`
		Payload string `json:"payload"`
		Root    string `json:"root"`
	} `json:"checkpoint"`
	CandidateRoot struct {
		Account string   `json:"account"`
		Tuples  []string `json:"tuples"`
		Root    string   `json:"root"`
	} `json:"candidate_root"`
	AAD struct {
		Org        string `json:"org"`
		Account    string `json:"account"`
		KeyVersion uint64 `json:"key_version"`
		Sequence   uint64 `json:"sequence"`
		AAD        string `json:"aad"`
	} `json:"aad"`
}

// pinVectorChanges is one canonical set per namespace and a rejection of each (Signed records:
// "Each row has a canonical positive and rejection vector").
func pinVectorChanges(t testing.TB) map[string][2]change {
	b1 := makeBundle(t, bundleSpec{version: 1})
	gen := orgGenesis(t, "admin-signed")
	rc := ChainID("org-root", tOrg)
	gh, bh := gen.Hash(), b1.Hash()
	id := identityKey(t, 1)
	root := CandidateRoot(tAccount, [][]byte{IdentityTuple(1, id)})
	heads, _ := EncodeHashes(bh)
	cc := PinKey(PinContactChoice, s(tAccount), hb(root), u(1), id)
	oc := PinKey(PinOrgRootChoice, s(tOrg), hb(CandidateRoot(tOrg, [][]byte{bindB(rc, gh[:])})), rc, gh[:])
	be := HeadEvidence(ChainID("bundle", tAccount), b1)
	re := HeadEvidence(rc, gen)
	return map[string][2]change{
		PinEventCalendar:   {set(PinKey(PinEventCalendar, s(tAccount), s("uid1")), s("cal_1")), set(PinKey(PinEventCalendar, s(tAccount), nil), s("cal_1"))},
		PinContact:         {set(PinKey(PinContact, s(tAccount), u(1), id), heads, be), set(PinKey(PinContact, s(tAccount), u(1), id), emptyList, be)},
		PinContactChoice:   {set(cc, nil, ChoiceEvidence(cc, s("shown"), hashOf("o"))), set(cc, s("x"), ChoiceEvidence(cc, s("shown"), hashOf("o")))},
		PinHWM:             {set(PinKey(PinHWM, ChainID("bundle", tAccount), bh[:]), bindB(u(1)), be), set(PinKey(PinHWM, ChainID("nope", tAccount), bh[:]), bindB(u(1)), be)},
		PinVerified:        {set(PinKey(PinVerified, s(tAccount), u(1), id), bindB(hb(mustSN(t, 1, 1)))), set(PinKey(PinVerified, s(tAccount), u(1), id), bindB(s("x")))},
		PinBlock:           {set(PinKey(PinBlock, s(tAccount), hb(root)), mustList(IdentityTuple(1, id))), set(PinKey(PinBlock, s(tAccount), hb(hashOf("r"))), mustList(IdentityTuple(1, id)))},
		PinOrgPolicy:       {set(PinKey(PinOrgPolicy, s(tOrg)), s("admin-signed"), re), set(PinKey(PinOrgPolicy, s(tOrg)), s("server-roster"), re)},
		PinOrgRoot:         {set(PinKey(PinOrgRoot, s(tOrg), rc, gh[:]), nil, re), set(PinKey(PinOrgRoot, s(tOrg), nil, gh[:]), nil, re)},
		PinOrgRootChoice:   {set(oc, nil, ChoiceEvidence(oc, nil, hashOf("o"))), set(PinKey(PinOrgRootChoice, s(tOrg), s("short"), rc, gh[:]), nil, ChoiceEvidence(oc, nil, hashOf("o")))},
		PinDefaultCalendar: {set(PinKey(PinDefaultCalendar, s(pinOwner)), s("cal_1")), set(PinKey(PinDefaultCalendar, s(pinOwner)), nil)},
	}
}

// rawDelta encodes a delta without Encode's check, for rejection vectors.
func rawDelta(ch change) []byte {
	refs, _ := EncodeHashes(ch.c.Evidence...)
	return bindB(s("delta"), mustList(bindB(ch.c.Key, s(ch.c.Op), ch.c.Value, refs)), encodeEvidence(ch.ev))
}

func TestV2PinVectors(t *testing.T) {
	if *updateV2 {
		writePinVectors(t)
	}
	b, err := os.ReadFile(v2PinVectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var v pinVectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Namespaces) != len(pinArity) {
		t.Fatalf("%d namespace vectors for %d namespaces", len(v.Namespaces), len(pinArity))
	}
	for ns, x := range v.Namespaces {
		pos := unhex(t, x.Positive)
		p, err := DecodePins(pos)
		if err != nil || len(p.Changes) != 1 {
			t.Errorf("%s: positive vector refused: %v", ns, err)
			continue
		}
		if got, _, _ := parsePinKey(p.Changes[0].Key); got != ns {
			t.Errorf("%s: positive vector is a %s change", ns, got)
		}
		if again, err := p.Encode(); err != nil || !bytes.Equal(again, pos) {
			t.Errorf("%s: positive vector doesn't re-encode to itself", ns)
		}
		if _, err := DecodePins(unhex(t, x.Reject)); !errors.Is(err, ErrPins) {
			t.Errorf("%s: rejection vector accepted", ns)
		}
	}
	cp, err := DecodePins(unhex(t, v.Checkpoint.Payload))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StateFromCheckpoint(v.Checkpoint.Account, cp); err != nil || hex.EncodeToString(cp.Root[:]) != v.Checkpoint.Root {
		t.Errorf("checkpoint vector's state root changed: %v", err)
	}
	var tuples [][]byte
	for _, x := range v.CandidateRoot.Tuples {
		tuples = append(tuples, unhex(t, x))
	}
	if r := CandidateRoot(v.CandidateRoot.Account, tuples); hex.EncodeToString(r[:]) != v.CandidateRoot.Root {
		t.Error("candidate-set root vector changed")
	}
	if a := pinsAAD(v.AAD.Org, v.AAD.Account, v.AAD.KeyVersion, v.AAD.Sequence); hex.EncodeToString(a) != v.AAD.AAD {
		t.Error("pins AAD vector changed")
	}
}

func writePinVectors(t *testing.T) {
	var v pinVectors
	v.Namespaces = map[string]struct {
		Positive string `json:"positive"`
		Reject   string `json:"reject"`
	}{}
	for ns, pair := range pinVectorChanges(t) {
		pos, err := delta(pair[0]).Encode()
		if err != nil {
			t.Fatalf("%s: %v", ns, err)
		}
		v.Namespaces[ns] = struct {
			Positive string `json:"positive"`
			Reject   string `json:"reject"`
		}{hex.EncodeToString(pos), hex.EncodeToString(rawDelta(pair[1]))}
	}
	b1 := makeBundle(t, bundleSpec{version: 1})
	b2 := makeBundle(t, bundleSpec{version: 1, idVer: 2, idKey: 2})
	c := newPinChain(t, newChains(b1, b2))
	c.mustAdd("a", nil, PinFull, delta(contactPin(t, b1), set(PinKey(PinDefaultCalendar, s(pinOwner)), s("cal_1"))))
	c.mustAdd("b", []string{"a"}, PinFull, delta(contactPin(t, b2)))
	cp, err := c.at("b").Checkpoint(pinOwner, [][32]byte{c.names["b"]}, [][]byte{bindB(ChainID("device", pinOwner), hb(hashOf("d")))})
	if err != nil {
		t.Fatal(err)
	}
	pb, err := cp.Encode()
	if err != nil {
		t.Fatal(err)
	}
	v.Checkpoint.Account, v.Checkpoint.Payload, v.Checkpoint.Root = pinOwner, hex.EncodeToString(pb), hex.EncodeToString(cp.Root[:])
	tuples := [][]byte{IdentityTuple(1, identityKey(t, 1)), IdentityTuple(2, identityKey(t, 2))}
	r := CandidateRoot(tAccount, tuples)
	v.CandidateRoot.Account, v.CandidateRoot.Root = tAccount, hex.EncodeToString(r[:])
	for _, x := range tuples {
		v.CandidateRoot.Tuples = append(v.CandidateRoot.Tuples, hex.EncodeToString(x))
	}
	v.AAD.Org, v.AAD.Account, v.AAD.KeyVersion, v.AAD.Sequence = tOrg, pinOwner, 3, 7
	v.AAD.AAD = hex.EncodeToString(pinsAAD(tOrg, pinOwner, 3, 7))
	b, _ := json.MarshalIndent(v, "", " ")
	if err := os.WriteFile(v2PinVectorsPath, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A recovery over a large store splits into deltas that each fit the caps, and folding all of
// them blocks every contact and unsets every calendar.
func TestV2PinsRecoveryChunks(t *testing.T) {
	st := NewPinState()
	ev := map[[32]byte]bool{}
	for i := range 1500 {
		st.entries[string(PinKey(PinEventCalendar, s(tAccount), s(fmt.Sprint("uid", i))))] = pinEntry{s("cal_1"), ev}
	}
	key := identityKey(t, 1)
	const contacts = 300
	for i := range contacts {
		acct := fmt.Sprint("usr_", i)
		h := hashOf(string(rune('a' + i%26)))
		heads, _ := EncodeHashes(h)
		st.entries[string(PinKey(PinContact, s(acct), u(1), key))] = pinEntry{heads, map[[32]byte]bool{}}
		root := CandidateRoot(acct, [][]byte{IdentityTuple(1, key)})
		tag := sha256.Sum256(s(acct))
		st.entries[string(PinKey(PinContactChoice, s(acct), hb(root), u(1), key))] = pinEntry{encodeTags(setOf([][32]byte{tag}), nil), map[[32]byte]bool{}}
	}
	if _, ok := st.Contact("usr_7").SealTo(); !ok {
		t.Fatal("setup: a confirmed contact doesn't seal")
	}
	rds, err := st.RecoveryDeltas()
	if err != nil || len(rds) < 2 {
		t.Fatalf("recovery deltas: %d, %v", len(rds), err)
	}
	cur := st
	for i, rd := range rds {
		pt, err := rd.Encode()
		if err != nil {
			t.Fatalf("recovery delta %d doesn't encode: %v", i, err)
		}
		p, _ := DecodePins(pt)
		if cur, err = applyDelta(tOrg, pinOwner, cur, nil, p, PinFull, nil); err != nil {
			t.Fatal(err)
		}
		// Every prefix: a contact whose block is written has no live restored choice left.
		for j := range contacts {
			acct := fmt.Sprint("usr_", j)
			if _, ok := cur.Contact(acct).SealTo(); ok && cur.hasPrefix(PinBlock, s(acct)) {
				t.Fatalf("after delta %d, %s is blocked yet a restored choice resolves it", i, acct)
			}
		}
	}
	for i := range contacts {
		if _, ok := cur.Contact(fmt.Sprint("usr_", i)).SealTo(); ok {
			t.Fatalf("usr_%d seals after recovery", i)
		}
	}
	if _, ok := cur.EventCalendar(tAccount, "uid1499"); ok {
		t.Fatal("an event calendar survived recovery")
	}
}

// A served payload's decoding work is bounded by the caps, not by its size.
func TestV2PinsDecodeIsBounded(t *testing.T) {
	empty := func(n int) []byte { return make([]byte, 4*n) } // n empty bound fields
	for name, b := range map[string][]byte{
		"extra top fields":  bindB(append([][]byte{s("delta")}, make([][]byte, 200000)...)...),
		"count lies":        bindB(s("delta"), append(bindB(u(1)), empty(200000)...), emptyList),
		"huge change count": bindB(s("delta"), append(bindB(u(200000)), empty(200000)...), emptyList),
		"huge covered list": bindB(s("checkpoint"), append(bindB(u(2000000)), empty(2000000)...), emptyList, emptyList, emptyList, make([]byte, 32)),
		"huge evidence":     bindB(s("checkpoint"), emptyList, emptyList, emptyList, append(bindB(u(2000000)), empty(2000000)...), make([]byte, 32)),
	} {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		_, err := DecodePins(b)
		runtime.ReadMemStats(&after)
		if !errors.Is(err, ErrPins) {
			t.Errorf("%s: %v", name, err)
		}
		if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
			t.Errorf("%s: refusing it allocated %d bytes", name, n)
		}
	}
}
