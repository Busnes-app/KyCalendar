package contentkey

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

var releaseRef = SignerRef{SignerKyPostRelease, "release-1", ""}

func tuple(fields ...[]byte) []byte { return bindB(fields...) }

// sampleRecords is one valid, signed record of every type, with the key for each signer.
func sampleRecords(t testing.TB) ([]Record, func(SignerRef) (*hybridsig.PublicKey, error)) {
	t.Helper()
	d1, bob := devKey(t, "d1"), sigKey(t, 0x33)
	bh := hashOf("B")
	keys := func(ref SignerRef) (*hybridsig.PublicKey, error) {
		switch ref {
		case idRef(tAccount, 1):
			return sigKey(t, 1).Public(), nil
		case devRef(tAccount, "d1"):
			return d1.Public(), nil
		case devRef("usr_bob", "d1"):
			return bob.Public(), nil
		case releaseRef:
			return sigKey(t, 0x77).Public(), nil
		}
		return nil, errors.New("no key")
	}
	dev := devRef(tAccount, "d1")
	recs := []Record{
		makeBundle(t, bundleSpec{version: 1}),
		makeDevice(t, devSpec{seq: 1, action: "add", device: "d1"}),
		signed(t, mustRecord(t, TypeOrgRoot, tOrg, u(1), emptyList, s("genesis"), s(tAccount), hb(bh), emptyList,
			s("admin-signed"), emptyList, emptyList), dev, d1),
		signed(t, mustRecord(t, TypeGrant, tOrg, s("cal_1"), u(1), emptyList, s("grant"), s("group"), s("grp_1"),
			s("editor"), hb(hashOf("r")), emptyList, emptyList), dev, d1),
		signed(t, mustRecord(t, TypeRoster, tOrg, s("grp_1"), u(1), emptyList, s("add"), s("usr_bob"), hb(bh),
			s("yes"), emptyList, emptyList), dev, d1),
		signed(t, mustRecord(t, TypeChain, tOrg, s("calendar"), s("cal_1"), u(1), u(1), emptyList, s("create"),
			kemPub(t, 0x22), mustList(tuple(s("account"), s(tAccount), hb(bh), s("no"))),
			mustList(tuple(u(1), s("account"), s(tAccount), hb(hashOf("w")))), nil, nil), dev, d1),
		signed(t, mustRecord(t, TypeWrap, tOrg, s("calendar"), s("cal_1"), u(1), s("account"), s(tAccount), u(1),
			hb(bh), hb(hashOf("w"))), dev, d1),
		signed(t, mustRecord(t, TypeSlot, tOrg, s(tAccount), s("slot_1"), s("passkey"), kemPub(t, 0x23), u(1),
			emptyList, s("add"), emptyList), dev, d1),
		signed(t, mustRecord(t, TypeAccountWrap, tOrg, s(tAccount), s("slot_1"), kemPub(t, 0x23), u(1),
			hb(hashOf("a"))), dev, d1),
		signed(t, mustRecord(t, TypePreviousKey, tOrg, s(tAccount), u(1), kemPub(t, 0x41), u(2), hb(hashOf("p"))), dev, d1),
		signed(t, mustRecord(t, TypeEnvelope, tOrg, s(tAccount), hb(bh), s("usr_bob"), u(1), hb(hashOf("f")),
			s("REQUEST"), s("uid-1"), nil, u(3), s("20261206T100000Z"), s("internal"), hb(hashOf("s")),
			s("msg-1"), nil, hb(hashOf("c"))), dev, d1),
		signed(t, mustRecord(t, TypeReply, tOrg, s("usr_bob"), hb(bh), s(tAccount), u(1), s("uid-1"), nil, u(3),
			s("20261206T110000Z"), s("ACCEPTED"), nil), devRef("usr_bob", "d1"), bob),
		signed(t, mustRecord(t, TypePins, tOrg, s(tAccount), u(1), emptyList, hb(hashOf("n"))), dev, d1),
		signed(t, mustRecord(t, TypeKyPostKey, "us-east-2", u(1), kemPub(t, 0x24), u(1796000000), u(1830000000)),
			releaseRef, sigKey(t, 0x77)),
		signed(t, mustRecord(t, TypeKyPostArrivalKey, "us-east-2", u(1), identityKey(t, 0x25), u(1796000000), u(1830000000)),
			releaseRef, sigKey(t, 0x77)),
	}
	return recs, keys
}

func TestV2EveryRecordTypeRoundTrips(t *testing.T) {
	recs, keys := sampleRecords(t)
	seen := map[string]bool{}
	for _, r := range recs {
		seen[r.Type] = true
		got, err := DecodeRecord(r.Encode())
		if err != nil {
			t.Fatalf("%s: decode: %v", r.Type, err)
		}
		if !bytes.Equal(got.Encode(), r.Encode()) || got.Hash() != r.Hash() {
			t.Fatalf("%s: round trip changed the record", r.Type)
		}
		if err := got.Verify(keys); err != nil {
			t.Fatalf("%s: verify: %v", r.Type, err)
		}
	}
	if len(seen) != len(recordRules) {
		t.Fatalf("sampled %d of %d record types", len(seen), len(recordRules))
	}
}

// refusedOrUnverified is true when b doesn't decode, or decodes and doesn't verify.
func refusedOrUnverified(b []byte, keys func(SignerRef) (*hybridsig.PublicKey, error)) bool {
	r, err := DecodeRecord(b)
	return err != nil || r.Verify(keys) != nil
}

// Signature vectors for every record type: flipping any field, either signature half, the
// label or the signer reference is refused, and an unknown algorithm tag is refused (P1).
func TestV2FlippingAnythingIsRefused(t *testing.T) {
	recs, keys := sampleRecords(t)
	for _, r := range recs {
		for i := range r.Fields {
			m := r
			m.Fields = slices.Clone(r.Fields)
			if len(m.Fields[i]) == 0 {
				m.Fields[i] = []byte{'x'}
			} else {
				m.Fields[i] = slices.Clone(m.Fields[i])
				m.Fields[i][len(m.Fields[i])-1] ^= 1
			}
			if !refusedOrUnverified(m.Encode(), keys) {
				t.Errorf("%s: flipping %s still verifies", r.Type, recordRules[r.Type].fields[i].name)
			}
		}
		m := r
		m.Scope += "x"
		if !refusedOrUnverified(m.Encode(), keys) {
			t.Errorf("%s: another org (or cell) still verifies", r.Type)
		}
		sig := r.Sigs[0].Sig
		for name, at := range map[string]int{"tag": 3, "ML-DSA half": 100, "Ed25519 half": len(sig) - 5} {
			m := r
			m.Sigs = []Signature{{r.Sigs[0].Signer, slices.Clone(sig)}}
			m.Sigs[0].Sig[at] ^= 1
			if !refusedOrUnverified(m.Encode(), keys) {
				t.Errorf("%s: flipping the signature's %s still verifies", r.Type, name)
			}
		}
		// The same signer and body under another type's label.
		other, _ := sigKeyFor(t, r.Sigs[0].Signer)
		wrong, err := other.Sign(Label(TypeWrap+"x"), bindB(r.Sigs[0].Signer.encode(), r.Body()))
		if err != nil {
			t.Fatal(err)
		}
		m = r
		m.Sigs = []Signature{{r.Sigs[0].Signer, wrong}}
		if !refusedOrUnverified(m.Encode(), keys) {
			t.Errorf("%s: a signature under another label verifies", r.Type)
		}
		// Another signer reference over the same signature, with a key lookup that would still
		// return the original key: the reference is signed.
		m = r
		ref := r.Sigs[0].Signer
		ref.Version += "9"
		m.Sigs = []Signature{{ref, sig}}
		orig := r.Sigs[0].Signer
		sameKey := func(SignerRef) (*hybridsig.PublicKey, error) { return keys(orig) }
		if mr, err := DecodeRecord(m.Encode()); err == nil && mr.Verify(sameKey) == nil {
			t.Errorf("%s: a changed signer reference still verifies", r.Type)
		}
	}
}

func sigKeyFor(t *testing.T, ref SignerRef) (*hybridsig.PrivateKey, bool) {
	switch ref {
	case idRef(tAccount, 1):
		return sigKey(t, 1), true
	case devRef(tAccount, "d1"):
		return devKey(t, "d1"), true
	case devRef("usr_bob", "d1"):
		return sigKey(t, 0x33), true
	case releaseRef:
		return sigKey(t, 0x77), true
	}
	t.Fatalf("no key for %v", ref)
	return nil, false
}

// Record format vectors (council round 2 item 1).
func TestV2RecordFormat(t *testing.T) {
	t.Run("identity change carries both signatures in order", func(t *testing.T) {
		b := makeBundle(t, bundleSpec{version: 2, parents: [][32]byte{hashOf("1")}, idVer: 2, idKey: 2,
			cutoffs: []Cutoff{{ChainID("device", tAccount), hashOf("d"), true}}, prevIDVer: 1, prevIDKey: 1})
		keys := func(ref SignerRef) (*hybridsig.PublicKey, error) {
			return map[string]*hybridsig.PublicKey{"1": sigKey(t, 1).Public(), "2": sigKey(t, 2).Public()}[ref.Version], nil
		}
		got, err := DecodeRecord(b.Encode())
		if err != nil || got.Verify(keys) != nil {
			t.Fatalf("rotation bundle: %v", err)
		}
		dropped := b
		dropped.Sigs = b.Sigs[:1]
		if dropped.Hash() == b.Hash() {
			t.Fatal("dropping the previous identity's signature kept the hash")
		}
		reordered := b
		reordered.Sigs = []Signature{b.Sigs[1], b.Sigs[0]}
		if _, err := DecodeRecord(reordered.Encode()); err == nil {
			t.Fatal("reordered bundle signatures decode")
		}
		same := makeBundle(t, bundleSpec{version: 2, parents: [][32]byte{hashOf("1")}})
		same.Sigs = append(same.Sigs, b.Sigs[1])
		if _, err := DecodeRecord(same.Encode()); err == nil {
			t.Fatal("a second signature without an identity change decodes")
		}
	})
	t.Run("signer reference is nested", func(t *testing.T) {
		recs, _ := sampleRecords(t)
		r := recs[1]
		flat := bindB(s(SignerIdentity), s(tAccount), s("1")) // the nested form
		if !bytes.Equal(r.Sigs[0].Signer.encode(), flat) {
			t.Fatal("signer reference isn't bind(kind, ID, version)")
		}
		// A flattened reference (its three fields spliced into the signature entry) is refused.
		bad := bindB(s(r.Type), r.Body(), bindB(s("1"), bindB(s(SignerIdentity), s(tAccount), s("1"), r.Sigs[0].Sig)))
		if _, err := DecodeRecord(bad); err == nil {
			t.Fatal("a flattened signer reference decodes")
		}
	})
	t.Run("kypost-key takes only the release signer and a cell", func(t *testing.T) {
		r := mustRecord(t, TypeKyPostKey, "us-east-2", u(1), kemPub(t, 0x24), u(1), u(2))
		if err := r.Sign(devRef(tAccount, "d1"), devKey(t, "d1")); err == nil {
			t.Fatal("an account signer signed a kypost-key")
		}
		if err := r.Sign(releaseRef, sigKey(t, 0x77)); err != nil {
			t.Fatal(err)
		}
		recs, _ := sampleRecords(t)
		env := recs[10]
		if err := env.Sign(releaseRef, sigKey(t, 0x77)); err == nil {
			t.Fatal("the release key signed an envelope")
		}
	})
	t.Run("group-target wrap names the group chain head", func(t *testing.T) {
		if _, err := NewRecord(TypeWrap, tOrg, s("calendar"), s("cal_1"), u(1), s("group"), s("grp_1"), u(1), nil, hb(hashOf("w"))); err == nil {
			t.Fatal("a group wrap without its group chain head is valid")
		}
	})
	t.Run("a re-signed retry is a different record; a retry resends the bytes", func(t *testing.T) {
		r := makeDevice(t, devSpec{seq: 1, action: "add", device: "d1"})
		again := r
		again.Sigs = nil
		again = signed(t, again, r.Sigs[0].Signer, sigKey(t, 1))
		if again.Hash() == r.Hash() {
			t.Fatal("hedged ML-DSA gave the same record twice")
		}
		got, _ := DecodeRecord(r.Encode())
		if !bytes.Equal(got.Encode(), r.Encode()) {
			t.Fatal("the stored bytes don't round-trip")
		}
	})
	t.Run("signer account must be the record's account", func(t *testing.T) {
		r := mustRecord(t, TypePins, tOrg, s(tAccount), u(1), emptyList, hb(hashOf("n")))
		if err := r.Sign(devRef("usr_bob", "d1"), devKey(t, "d1")); err == nil {
			t.Fatal("another account's device signed this account's pins")
		}
	})
}

// A previous-key row opens only the key its signed record names (PR security review P2: the
// migrated account's legacy key is named only there).
func TestV2PreviousKeyNamesItsKey(t *testing.T) {
	legacy, _ := KeyPairFromSeed(bytes.Repeat([]byte{0x41}, 32))
	other, _ := KeyPairFromSeed(bytes.Repeat([]byte{0x42}, 32))
	r := mustRecord(t, TypePreviousKey, tOrg, s(tAccount), u(1), legacy.PublicKey(), u(2), hb(hashOf("p")))
	if err := r.CheckPreviousKey(legacy, nil); err != nil {
		t.Fatalf("the named legacy key is refused: %v", err)
	}
	if err := r.CheckPreviousKey(legacy, legacy.PublicKey()); err != nil {
		t.Fatalf("a key the bundle chain also names is refused: %v", err)
	}
	if r.CheckPreviousKey(other, nil) == nil {
		t.Fatal("a row opening another key than its record names is accepted")
	}
	if r.CheckPreviousKey(legacy, other.PublicKey()) == nil {
		t.Fatal("a key the bundle chain names differently is accepted")
	}
	if _, err := NewRecord(TypePreviousKey, tOrg, s(tAccount), u(1), nil, u(2), hb(hashOf("p"))); err == nil {
		t.Fatal("a previous-key record without its older public key is valid")
	}
}

// Unsigned forms (Chain core item 5): only account-wrap, envelope and reply have an empty
// signature list, and its hash covers that list.
func TestV2UnsignedForms(t *testing.T) {
	recs, keys := sampleRecords(t)
	for _, r := range recs {
		u := r
		u.Sigs = nil
		_, err := DecodeRecord(u.Encode())
		allowed := r.Type == TypeAccountWrap || r.Type == TypeEnvelope || r.Type == TypeReply
		if allowed != (err == nil) {
			t.Errorf("%s: unsigned decode err=%v, want allowed=%v", r.Type, err, allowed)
		}
		if allowed {
			if u.Verify(keys) != nil {
				t.Errorf("%s: unsigned form doesn't verify", r.Type)
			}
			if u.Hash() == r.Hash() || u.Hash() != u.Hash() {
				t.Errorf("%s: unsigned hash isn't stable or equals the signed one", r.Type)
			}
		}
	}
}

func TestV2Encoding(t *testing.T) {
	if !bytes.Equal(emptyList, []byte{0, 0, 0, 1, '0'}) {
		t.Fatal(`empty list isn't bind("0")`)
	}
	for _, bad := range []string{"", "01", "-1", "1a", "99999999999999999999999"} {
		if _, err := decInt([]byte(bad)); err == nil {
			t.Errorf("decInt(%q) accepted", bad)
		}
	}
	if _, err := encList([][]byte{s("a"), s("a")}); err == nil {
		t.Fatal("encList took a duplicate")
	}
	if _, err := decList(bindB(s("2"), s("b"), s("a"))); err == nil {
		t.Fatal("decList took an unsorted list")
	}
	if _, err := decList(bindB(s("3"), s("a"), s("b"))); err == nil {
		t.Fatal("decList took a wrong count")
	}
	recs, _ := sampleRecords(t)
	if _, err := DecodeRecord(append(recs[0].Encode(), 0)); err == nil {
		t.Fatal("trailing bytes decode")
	}
	big := recs[0]
	big.Fields = append([][]byte{}, big.Fields...)
	big.Fields[1] = make([]byte, maxRecordBytes) // the email field
	if _, err := DecodeRecord(big.Encode()); err == nil {
		t.Fatal("an over-limit record decodes")
	}
	big.Fields[1] = make([]byte, maxRecordBytes/2)
	if _, err := DecodeRecord(big.Encode()); err != nil {
		t.Fatalf("a record under the limit is refused: %v", err)
	}
	t.Run("pending holder has an empty head and flag yes", func(t *testing.T) {
		mk := func(head []byte, pending string) error {
			_, err := NewRecord(TypeChain, tOrg, s("calendar"), s("cal_1"), u(1), u(1), emptyList, s("create"), kemPub(t, 0x22),
				mustList(tuple(s("account"), s(tAccount), head, s(pending))), emptyList, nil, nil)
			return err
		}
		if mk(nil, "yes") != nil || mk(hb(hashOf("B")), "no") != nil {
			t.Fatal("canonical holders refused")
		}
		if mk(nil, "no") == nil || mk(hb(hashOf("B")), "yes") == nil {
			t.Fatal("a mismatched pending flag is valid")
		}
	})
	t.Run("skeleton-only envelope has an empty inbox key version and fingerprint", func(t *testing.T) {
		mk := func(ver, fp, ct []byte) error {
			_, err := NewRecord(TypeEnvelope, tOrg, s(tAccount), hb(hashOf("B")), s("usr_bob"), ver, fp, s("REQUEST"),
				s("uid-1"), nil, u(3), s("20261206T100000Z"), s("internal"), hb(hashOf("s")), s("msg-1"), nil, ct)
			return err
		}
		if mk(nil, nil, nil) != nil {
			t.Fatal("skeleton-only envelope refused")
		}
		if mk(u(1), nil, nil) == nil || mk(nil, hb(hashOf("f")), nil) == nil || mk(nil, nil, hb(hashOf("c"))) == nil {
			t.Fatal("a half-sealed envelope is valid")
		}
	})
	t.Run("record #1 has bind(0) parents, and only it", func(t *testing.T) {
		if _, err := NewRecord(TypePins, tOrg, s(tAccount), u(2), emptyList, hb(hashOf("n"))); err == nil {
			t.Fatal("a later record with no parent is valid")
		}
		if _, err := NewRecord(TypePins, tOrg, s(tAccount), u(1), prev(hashOf("x")), hb(hashOf("n"))); err == nil {
			t.Fatal("record #1 with a parent is valid")
		}
		if _, err := NewRecord(TypeDevice, tOrg, s(tAccount), u(3), prev(hashOf("x"), hashOf("y")), s("add"), s("d1"),
			kemPub(t, 1), devKey(t, "d1").Public().Bytes(), s("ios"), emptyList, emptyList); err == nil {
			t.Fatal("a non-merge record with two parents is valid")
		}
	})
}
