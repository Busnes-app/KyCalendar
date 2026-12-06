package contentkey

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/xwing"
)

// Fixed keys and record builders for the v2 tests and vectors.

const (
	tOrg     = "org_vector"
	tAccount = "usr_alice"
)

func sigKey(t testing.TB, n byte) *hybridsig.PrivateKey {
	t.Helper()
	k, err := hybridsig.FromSeeds(bytes.Repeat([]byte{n}, 32), bytes.Repeat([]byte{n ^ 0xff}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func kemPub(t testing.TB, n byte) []byte {
	t.Helper()
	k, err := xwing.FromSeed(bytes.Repeat([]byte{n}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k.Public().Bytes()
}

func s(v string) []byte        { return []byte(v) }
func u(n uint64) []byte        { return encInt(n) }
func hb(h [32]byte) []byte     { return h[:] }
func hashOf(b string) [32]byte { var h [32]byte; copy(h[:], bytes.Repeat([]byte(b), 32)); return h }

func prev(hs ...[32]byte) []byte {
	b, err := EncodeHashes(hs...)
	if err != nil {
		panic(err)
	}
	return b
}

func cutoffs(cs ...Cutoff) []byte {
	b, err := EncodeCutoffs(cs...)
	if err != nil {
		panic(err)
	}
	return b
}

func mustRecord(t testing.TB, typ, scope string, fields ...[]byte) Record {
	t.Helper()
	r, err := NewRecord(typ, scope, fields...)
	if err != nil {
		t.Fatalf("NewRecord %s: %v", typ, err)
	}
	return r
}

func signed(t testing.TB, r Record, ref SignerRef, k *hybridsig.PrivateKey) Record {
	t.Helper()
	if err := r.Sign(ref, k); err != nil {
		t.Fatalf("Sign %s: %v", r.Type, err)
	}
	return r
}

func idRef(acct string, v uint64) SignerRef { return SignerRef{SignerIdentity, acct, fmt.Sprint(v)} }
func devRef(acct, dev string) SignerRef     { return SignerRef{SignerDevice, acct, dev} }

// bundleSpec describes one bundle; zero key versions default to 1.
type bundleSpec struct {
	version        uint64
	parents        [][32]byte
	idVer          uint64
	idKey          byte // sigKey seed
	acctVer, inVer uint64
	acctKey, inKey byte // kemPub seeds
	deviceHead     []byte
	slotHead       []byte
	cutoffs        []Cutoff
	prevIDVer      uint64 // second signer, for an identity rotation
	prevIDKey      byte
}

func makeBundle(t testing.TB, b bundleSpec) Record {
	t.Helper()
	for _, p := range []*uint64{&b.idVer, &b.acctVer, &b.inVer} {
		if *p == 0 {
			*p = 1
		}
	}
	if b.idKey == 0 {
		b.idKey = 1
	}
	if b.acctKey == 0 {
		b.acctKey = 0x41
	}
	if b.inKey == 0 {
		b.inKey = 0x51
	}
	r := mustRecord(t, TypeBundle, tOrg, s(tAccount), s("alice@example.com"), u(b.version), prev(b.parents...),
		u(b.idVer), sigKey(t, b.idKey).Public().Bytes(), u(b.acctVer), kemPub(t, b.acctKey), u(b.inVer), kemPub(t, b.inKey),
		b.deviceHead, b.slotHead, cutoffs(b.cutoffs...))
	r = signed(t, r, idRef(tAccount, b.idVer), sigKey(t, b.idKey))
	if b.prevIDVer != 0 {
		r = signed(t, r, idRef(tAccount, b.prevIDVer), sigKey(t, b.prevIDKey))
	}
	return r
}

// devKey is device name's signing key: devices are named "d1".."d9".
func devKey(t testing.TB, name string) *hybridsig.PrivateKey { return sigKey(t, 0x80+name[1]) }

type devSpec struct {
	seq     uint64
	parents [][32]byte
	action  string
	device  string // the device added or revoked
	signer  string // a device name, or "" for the identity key
	idVer   uint64 // identity signer's version (default 1)
	idKey   byte   // identity signer's key seed (default 1)
	cutoffs []Cutoff
	state   []string // re-anchor: device names kept
}

func deviceTuple(t testing.TB, name string) []byte {
	return Device{ID: name, Kind: "android", XWing: kemPub(t, 0x60+name[1]), Signing: devKey(t, name).Public().Bytes()}.tuple()
}

func makeDevice(t testing.TB, d devSpec) Record {
	t.Helper()
	var dev, xw, sk, kind []byte
	switch d.action {
	case "add":
		dev, xw, sk, kind = s(d.device), kemPub(t, 0x60+d.device[1]), devKey(t, d.device).Public().Bytes(), s("android")
	case "revoke":
		dev = s(d.device)
		if d.cutoffs == nil {
			d.cutoffs = []Cutoff{{ChainID: ChainID("bundle", tAccount), Head: hashOf("b"), Current: true}}
		}
	}
	state := emptyList
	if d.action == "re-anchor" {
		var el [][]byte
		for _, n := range d.state {
			el = append(el, deviceTuple(t, n))
		}
		state = mustList(el...)
	}
	r := mustRecord(t, TypeDevice, tOrg, s(tAccount), u(d.seq), prev(d.parents...), s(d.action), dev, xw, sk, kind,
		cutoffs(d.cutoffs...), state)
	if d.signer == "" {
		if d.idVer == 0 {
			d.idVer = 1
		}
		if d.idKey == 0 {
			d.idKey = 1
		}
		return signed(t, r, idRef(tAccount, d.idVer), sigKey(t, d.idKey))
	}
	return signed(t, r, devRef(tAccount, d.signer), devKey(t, d.signer))
}

func identity1(t testing.TB) []IdentityEpoch {
	return []IdentityEpoch{{Version: "1", Key: sigKey(t, 1).Public()}}
}
