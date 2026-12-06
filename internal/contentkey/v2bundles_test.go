package contentkey

import (
	"errors"
	"testing"
	"time"
)

func accepted(t *testing.T, refused map[[32]byte]error, rs ...Record) {
	t.Helper()
	for _, r := range rs {
		if err := refused[r.Hash()]; err != nil {
			t.Fatalf("%s seq %d refused: %v", r.Type, r.FieldInt(sequenceField[r.Type]), err)
		}
	}
}

func refusedWith(t *testing.T, refused map[[32]byte]error, r Record) {
	t.Helper()
	if refused[r.Hash()] == nil {
		t.Fatalf("%s seq %d accepted", r.Type, r.FieldInt(sequenceField[r.Type]))
	}
}

func TestV2BundleChain(t *testing.T) {
	b1 := makeBundle(t, bundleSpec{version: 1})
	b2 := makeBundle(t, bundleSpec{version: 2, parents: [][32]byte{b1.Hash()}, inVer: 2, inKey: 0x52})
	devHead := hashOf("d")
	rot := []Cutoff{{ChainID("device", tAccount), devHead, true}}

	t.Run("linear with a new inbox key", func(t *testing.T) {
		bc := VerifyBundles(tOrg, tAccount, []Record{b2, b1})
		accepted(t, bc.Refused, b1, b2)
		if h, ok := bc.Head(); !ok || h.Hash() != b2.Hash() || bc.KeyChange {
			t.Fatal("head isn't b2, or a key change was reported")
		}
	})
	t.Run("rotation signed by both identities", func(t *testing.T) {
		b3 := makeBundle(t, bundleSpec{version: 3, parents: [][32]byte{b2.Hash()}, idVer: 2, idKey: 2, inVer: 2, inKey: 0x52,
			cutoffs: rot, prevIDVer: 1, prevIDKey: 1})
		bc := VerifyBundles(tOrg, tAccount, []Record{b1, b2, b3})
		accepted(t, bc.Refused, b3)
		if bc.KeyChange || len(bc.Identities) != 2 || !bc.Identities[0].Ended || bc.Identities[1].Start == nil {
			t.Fatalf("rotation epochs wrong: %+v keyChange=%v", bc.Identities, bc.KeyChange)
		}
		// A bundle by the old identity key after the change is refused, on the chain or beside it.
		after := makeBundle(t, bundleSpec{version: 4, parents: [][32]byte{b3.Hash()}, inVer: 2, inKey: 0x52})
		beside := makeBundle(t, bundleSpec{version: 3, parents: [][32]byte{b2.Hash()}, inVer: 3, inKey: 0x53})
		for _, order := range [][]Record{{b1, b2, b3, after, beside}, {beside, after, b3, b2, b1}} {
			bc := VerifyBundles(tOrg, tAccount, order)
			refusedWith(t, bc.Refused, after)
			refusedWith(t, bc.Refused, beside)
			if len(bc.Heads) != 1 || bc.Heads[0] != b3.Hash() {
				t.Fatal("the old identity's sibling made a fork")
			}
		}
	})
	t.Run("reset is a key change", func(t *testing.T) {
		b3 := makeBundle(t, bundleSpec{version: 3, parents: [][32]byte{b2.Hash()}, idVer: 2, idKey: 2, inVer: 2, inKey: 0x52, cutoffs: rot})
		bc := VerifyBundles(tOrg, tAccount, []Record{b1, b2, b3})
		accepted(t, bc.Refused, b3)
		if !bc.KeyChange {
			t.Fatal("a reset isn't a key change")
		}
	})
	t.Run("refused successors", func(t *testing.T) {
		cases := map[string]Record{
			"identity change without cutoffs":  makeBundle(t, bundleSpec{version: 3, parents: [][32]byte{b2.Hash()}, idVer: 2, idKey: 2, inVer: 2, inKey: 0x52}),
			"cutoffs without a change":         makeBundle(t, bundleSpec{version: 3, parents: [][32]byte{b2.Hash()}, inVer: 2, inKey: 0x52, cutoffs: rot}),
			"account key rollback":             makeBundle(t, bundleSpec{version: 3, parents: [][32]byte{b2.Hash()}, acctVer: 1, inVer: 1}),
			"same version, other key":          makeBundle(t, bundleSpec{version: 3, parents: [][32]byte{b2.Hash()}, inVer: 2, inKey: 0x59}),
			"same identity version, other key": makeBundle(t, bundleSpec{version: 3, parents: [][32]byte{b2.Hash()}, idKey: 9, inVer: 2, inKey: 0x52}),
		}
		for name, r := range cases {
			bc := VerifyBundles(tOrg, tAccount, []Record{b1, b2, r})
			if bc.Refused[r.Hash()] == nil {
				t.Errorf("%s: accepted", name)
			}
		}
		b2a := makeBundle(t, bundleSpec{version: 2, parents: [][32]byte{b1.Hash()}, acctVer: 2, acctKey: 0x42})
		back := makeBundle(t, bundleSpec{version: 3, parents: [][32]byte{b2a.Hash()}, inVer: 2, inKey: 0x52})
		if bc := VerifyBundles(tOrg, tAccount, []Record{b1, b2a, back}); bc.Refused[back.Hash()] == nil {
			t.Error("an account key version rollback is accepted")
		}
		wrongSig := makeBundle(t, bundleSpec{version: 3, parents: [][32]byte{b2.Hash()}, inVer: 2, inKey: 0x52})
		wrongSig.Sigs[0].Sig = b2.Sigs[0].Sig
		if bc := VerifyBundles(tOrg, tAccount, []Record{b1, b2, wrongSig}); !errors.Is(bc.Refused[wrongSig.Hash()], ErrSignature) {
			t.Fatal("a bad signature isn't refused")
		}
	})
	t.Run("same-identity fork is resolved silently by the next bundle", func(t *testing.T) {
		a := makeBundle(t, bundleSpec{version: 3, parents: [][32]byte{b2.Hash()}, inVer: 3, inKey: 0x53})
		b := makeBundle(t, bundleSpec{version: 3, parents: [][32]byte{b2.Hash()}, inVer: 3, inKey: 0x54})
		bc := VerifyBundles(tOrg, tAccount, []Record{b1, b2, a, b})
		accepted(t, bc.Refused, a, b)
		if len(bc.Heads) != 2 || bc.KeyChange {
			t.Fatal("same-identity fork misreported")
		}
		if _, err := bc.SealTarget("1", sigKey(t, 1).Public().Bytes()); err == nil {
			t.Fatal("a forked bundle chain has a seal target")
		}
		m := makeBundle(t, bundleSpec{version: 4, parents: [][32]byte{a.Hash(), b.Hash()}, inVer: 4, inKey: 0x55})
		bc = VerifyBundles(tOrg, tAccount, []Record{b1, b2, a, b, m})
		accepted(t, bc.Refused, m)
		if h, ok := bc.Head(); !ok || h.Hash() != m.Hash() || bc.KeyChange {
			t.Fatal("the next bundle didn't resolve the fork silently")
		}
	})
	t.Run("fork across identities is a key change", func(t *testing.T) {
		a := makeBundle(t, bundleSpec{version: 3, parents: [][32]byte{b2.Hash()}, idVer: 2, idKey: 2, inVer: 2, inKey: 0x52, cutoffs: rot})
		b := makeBundle(t, bundleSpec{version: 3, parents: [][32]byte{b2.Hash()}, idVer: 3, idKey: 3, inVer: 2, inKey: 0x52, cutoffs: rot})
		bc := VerifyBundles(tOrg, tAccount, []Record{b1, b2, a, b})
		accepted(t, bc.Refused, a, b)
		if len(bc.Heads) != 2 || !bc.KeyChange {
			t.Fatal("identity fork isn't a key change")
		}
	})
	t.Run("wraps and seals go only to the pinned identity's current bundle", func(t *testing.T) {
		bc := VerifyBundles(tOrg, tAccount, []Record{b1, b2})
		pin := sigKey(t, 1).Public().Bytes()
		wrap := func(b Record, ver []byte) Record {
			return signed(t, mustRecord(t, TypeWrap, tOrg, s("calendar"), s("cal_1"), u(1), s("account"), s(tAccount), ver,
				hb(b.Hash()), hb(hashOf("w"))), devRef(tAccount, "d1"), devKey(t, "d1"))
		}
		if err := bc.CheckWrapTarget(wrap(b2, u(1)), "1", pin); err != nil {
			t.Fatalf("wrap to the current bundle refused: %v", err)
		}
		if bc.CheckWrapTarget(wrap(b1, u(1)), "1", pin) == nil {
			t.Fatal("a wrap to a superseded bundle is accepted")
		}
		if bc.CheckWrapTarget(wrap(b2, u(2)), "1", pin) == nil {
			t.Fatal("a wrap to an account key version outside the bundle is accepted")
		}
		if bc.CheckWrapTarget(wrap(b2, u(1)), "1", sigKey(t, 9).Public().Bytes()) == nil {
			t.Fatal("a wrap to a bundle under another identity key than the pinned one is accepted")
		}
		if _, err := bc.SealTarget("2", pin); err == nil {
			t.Fatal("seal target under another identity version")
		}
	})
	t.Run("another org's or account's bundle is refused", func(t *testing.T) {
		bc := VerifyBundles("org_other", tAccount, []Record{b1})
		refusedWith(t, bc.Refused, b1)
		bc = VerifyBundles(tOrg, "usr_bob", []Record{b1})
		refusedWith(t, bc.Refused, b1)
	})
}

// Served merge-shaped refused records can't make verification exponential, and a chain over
// the record cap is refused whole (PR security review P2).
func TestV2BundleMergeFanout(t *testing.T) {
	b1 := makeBundle(t, bundleSpec{version: 1})
	recs := []Record{b1}
	hs := [][32]byte{b1.Hash()}
	for k := uint64(2); k <= 60; k++ {
		ps := hs[len(hs)-1:]
		if len(hs) > 1 {
			ps = hs[len(hs)-2:]
		}
		r := makeBundle(t, bundleSpec{version: k, parents: ps})
		r.Sigs[0].Sig = b1.Sigs[0].Sig // refused, but it decodes
		recs = append(recs, r)
		hs = append(hs, r.Hash())
	}
	start := time.Now()
	bc := VerifyBundles(tOrg, tAccount, recs)
	if time.Since(start) > 5*time.Second {
		t.Fatalf("60 merge records took %v", time.Since(start))
	}
	if len(bc.Accepted) != 1 || len(bc.Refused) != 59 {
		t.Fatalf("accepted %d, refused %d", len(bc.Accepted), len(bc.Refused))
	}
	many := make([]Record, maxChainRecords+1)
	for i := range many {
		many[i] = b1
	}
	if bc := VerifyBundles(tOrg, tAccount, many); !errors.Is(bc.Refused[b1.Hash()], ErrTooLong) || len(bc.Accepted) != 0 {
		t.Fatal("a chain over the record cap is verified")
	}
}
