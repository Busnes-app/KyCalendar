package contentkey

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"regexp"
	"testing"
	"time"
)

// Launch trust: safety numbers, the device-link SAS and the KyPost key pin (E2EE spec P2).

func identityKey(t testing.TB, n byte) []byte { t.Helper(); return sigKey(t, n).Public().Bytes() }

func TestV2SafetyNumbers(t *testing.T) {
	id := identityKey(t, 1)
	base, err := IdentitySafetyNumber(tOrg, tAccount, 1, id)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]func() (SafetyNumber, error){
		"org_id":       func() (SafetyNumber, error) { return IdentitySafetyNumber("org_other", tAccount, 1, id) },
		"account ID":   func() (SafetyNumber, error) { return IdentitySafetyNumber(tOrg, "usr_bob", 1, id) },
		"key version":  func() (SafetyNumber, error) { return IdentitySafetyNumber(tOrg, tAccount, 2, id) },
		"identity key": func() (SafetyNumber, error) { return IdentitySafetyNumber(tOrg, tAccount, 1, identityKey(t, 2)) },
	} {
		s, err := got()
		if err != nil || s == base {
			t.Errorf("substituting the %s left the identity safety number unchanged (%v)", name, err)
		}
	}
	for name, bad := range map[string]func() (SafetyNumber, error){
		"no org":          func() (SafetyNumber, error) { return IdentitySafetyNumber("", tAccount, 1, id) },
		"no account":      func() (SafetyNumber, error) { return IdentitySafetyNumber(tOrg, "", 1, id) },
		"an X-Wing key":   func() (SafetyNumber, error) { return IdentitySafetyNumber(tOrg, tAccount, 1, kemPub(t, 1)) },
		"a truncated key": func() (SafetyNumber, error) { return IdentitySafetyNumber(tOrg, tAccount, 1, id[:len(id)-1]) },
		"no chain heads":  func() (SafetyNumber, error) { return ChainSafetyNumber(ChainID("calendar", "cal_1"), nil) },
		"a repeated head": func() (SafetyNumber, error) {
			return ChainSafetyNumber(ChainID("calendar", "cal_1"), [][32]byte{hashOf("a"), hashOf("a")})
		},
		"an unknown chain": func() (SafetyNumber, error) { return ChainSafetyNumber(ChainID("inbox", "x"), [][32]byte{hashOf("a")}) },
	} {
		if _, err := bad(); err == nil {
			t.Errorf("%s: derived a safety number", name)
		}
	}

	cid := ChainID("calendar", "cal_1")
	one, _ := ChainSafetyNumber(cid, [][32]byte{hashOf("a")})
	fork, err := ChainSafetyNumber(cid, [][32]byte{hashOf("b"), hashOf("a")})
	if err != nil {
		t.Fatal(err)
	}
	if sorted, _ := ChainSafetyNumber(cid, [][32]byte{hashOf("a"), hashOf("b")}); sorted != fork {
		t.Error("a fork's safety number depends on the order its heads arrive in")
	}
	if fork == one {
		t.Error("a fork shows the same safety number as one of its heads")
	}
	if grant, _ := ChainSafetyNumber(ChainID("grant", "cal_1"), [][32]byte{hashOf("a")}); grant == one {
		t.Error("a calendar's key chain and grant chain share a safety number")
	}

	groups := regexp.MustCompile(`^[0-9]{5}$`)
	for _, g := range base.Groups() {
		if !groups.MatchString(g) {
			t.Fatalf("group %q isn't five digits", g)
		}
	}
	if qr := base.QR(); len(qr) != 33 || qr[0] != 0x01 || !bytes.Equal(qr[1:], base[:]) {
		t.Errorf("QR payload %x", qr)
	}
	// Each group reads its own five bytes: 0x0000000001 → 00001, and bytes 30-31 are unused.
	var s SafetyNumber
	s[4], s[29], s[30], s[31] = 1, 0xff, 0xff, 0xff
	if g := s.Groups(); g != [6]string{"00001", "00000", "00000", "00000", "00000", "00255"} {
		t.Errorf("groups of a known digest: %v", g)
	}
	s = SafetyNumber{}
	copy(s[:5], []byte{0xff, 0xff, 0xff, 0xff, 0xff}) // 2^40-1 = 1099511627775
	if g := s.Groups(); g[0] != "27775" {
		t.Errorf("first group of 2^40-1 is %s, want 27775", g[0])
	}
}

func linkParties(t testing.TB) (LinkParty, LinkParty) {
	t.Helper()
	var n1, n2 [32]byte
	copy(n1[:], bytes.Repeat([]byte{0x11}, 32))
	copy(n2[:], bytes.Repeat([]byte{0x22}, 32))
	return LinkParty{LinkExisting, "dev_phone", kemPub(t, 1), identityKey(t, 1), "android", n1},
		LinkParty{LinkNew, "dev_laptop", kemPub(t, 2), identityKey(t, 2), "bridge", n2}
}

// sasSubstitutions changes one transcript field each; every one must change the SAS.
func sasSubstitutions(t testing.TB) map[string]func(org, acct *string, e, n *LinkParty) {
	other := func(b byte) [32]byte { var x [32]byte; x[0] = b; return x }
	m := map[string]func(org, acct *string, e, n *LinkParty){
		"org_id":     func(org, _ *string, _, _ *LinkParty) { *org = "org_other" },
		"account ID": func(_, acct *string, _, _ *LinkParty) { *acct = "usr_bob" },
	}
	for _, side := range []string{"existing", "new"} {
		pick := func(e, n *LinkParty) *LinkParty {
			if side == "existing" {
				return e
			}
			return n
		}
		m[side+" device ID"] = func(_, _ *string, e, n *LinkParty) { pick(e, n).DeviceID = "dev_relay" }
		m[side+" X-Wing key"] = func(_, _ *string, e, n *LinkParty) { pick(e, n).XWingKey = kemPub(t, 9) }
		m[side+" signing key"] = func(_, _ *string, e, n *LinkParty) { pick(e, n).SigningKey = identityKey(t, 9) }
		m[side+" client kind"] = func(_, _ *string, e, n *LinkParty) { pick(e, n).ClientKind = "verify-extension" }
		m[side+" nonce"] = func(_, _ *string, e, n *LinkParty) { pick(e, n).Nonce = other(0x99) }
	}
	// The roles are fixed by position; swapping them swaps every field.
	m["roles swapped"] = func(_, _ *string, e, n *LinkParty) {
		*e, *n = *n, *e
		e.Role, n.Role = LinkExisting, LinkNew
	}
	return m
}

func TestV2LinkSAS(t *testing.T) {
	e, n := linkParties(t)
	base, err := LinkSAS(tOrg, tAccount, e, n)
	if err != nil {
		t.Fatal(err)
	}
	for name, sub := range sasSubstitutions(t) {
		org, acct, e2, n2 := tOrg, tAccount, e, n
		sub(&org, &acct, &e2, &n2)
		got, err := LinkSAS(org, acct, e2, n2)
		if err != nil || got == base {
			t.Errorf("substituting the %s left the SAS unchanged (%v)", name, err)
		}
	}
	if !regexp.MustCompile(`^[0-9]{6}$`).MatchString(base.Digits()) {
		t.Errorf("SAS digits %q", base.Digits())
	}
	if qr := base.QR(); len(qr) != 33 || qr[0] != 0x01 || !bytes.Equal(qr[1:], base[:]) {
		t.Errorf("SAS QR %x", qr)
	}
	var known SAS
	copy(known[:4], []byte{0xff, 0xff, 0xff, 0xff}) // 4294967295 mod 10^6
	if known.Digits() != "967295" {
		t.Errorf("digits of 0xffffffff: %s", known.Digits())
	}

	refused := map[string]func(e, n *LinkParty){
		"both existing":       func(_, n *LinkParty) { n.Role = LinkExisting },
		"an unknown role":     func(e, _ *LinkParty) { e.Role = "relay" },
		"an unknown kind":     func(_, n *LinkParty) { n.ClientKind = "web" },
		"no device ID":        func(_, n *LinkParty) { n.DeviceID = "" },
		"a signing key short": func(_, n *LinkParty) { n.SigningKey = n.SigningKey[1:] },
		"no X-Wing key":       func(_, n *LinkParty) { n.XWingKey = nil },
		"one device ID":       func(e, n *LinkParty) { n.DeviceID = e.DeviceID },
		"one X-Wing key":      func(e, n *LinkParty) { n.XWingKey = e.XWingKey },
		"one signing key":     func(e, n *LinkParty) { n.SigningKey = e.SigningKey },
		"one nonce":           func(e, n *LinkParty) { n.Nonce = e.Nonce },
	}
	for name, mod := range refused {
		e2, n2 := e, n
		mod(&e2, &n2)
		if _, err := LinkSAS(tOrg, tAccount, e2, n2); err == nil {
			t.Errorf("%s: derived a SAS", name)
		}
	}
	if _, err := LinkSAS("", tAccount, e, n); err == nil {
		t.Error("a SAS without org_id")
	}
}

// Both devices of an honest link show the same SAS; a reveal that doesn't match its
// commitment, or comes before this device committed, gives none.
func TestV2LinkCommitReveal(t *testing.T) {
	e, n := linkParties(t)
	le, ce, err := NewLink(e)
	if err != nil {
		t.Fatal(err)
	}
	ln, cn, err := NewLink(n)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := le.PeerRevealed(tOrg, tAccount, n); err == nil {
		t.Fatal("a reveal before the peer's commitment gave a SAS")
	}
	re, err := le.PeerCommitted(cn)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := ln.PeerCommitted(ce)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := le.PeerCommitted(ce); err == nil {
		t.Error("a second commitment replaced the first")
	}
	sasE, err := le.PeerRevealed(tOrg, tAccount, rn)
	if err != nil {
		t.Fatal(err)
	}
	sasN, err := ln.PeerRevealed(tOrg, tAccount, re)
	if err != nil {
		t.Fatal(err)
	}
	if sasE != sasN {
		t.Fatal("the two devices show different SAS")
	}
	if re.Nonce == e.Nonce {
		t.Error("NewLink kept the caller's nonce instead of a fresh one")
	}
	for name, sub := range sasSubstitutions(t) {
		org, acct, e2, n2 := tOrg, tAccount, re, rn
		sub(&org, &acct, &e2, &n2)
		if _, err := le.PeerRevealed(tOrg, tAccount, n2); !sameParty(n2, rn) && err == nil {
			t.Errorf("a new-device reveal with a substituted %s matched its commitment", name)
		}
		if _, err := ln.PeerRevealed(tOrg, tAccount, e2); !sameParty(e2, re) && err == nil {
			t.Errorf("an existing-device reveal with a substituted %s matched its commitment", name)
		}
	}
}

func sameParty(a, b LinkParty) bool {
	return a.Role == b.Role && a.DeviceID == b.DeviceID && bytes.Equal(a.XWingKey, b.XWingKey) &&
		bytes.Equal(a.SigningKey, b.SigningKey) && a.ClientKind == b.ClientKind && a.Nonce == b.Nonce
}

const tCell = "us-east-2"

func kypostRecord(t testing.TB, cell string, version, notBefore, notAfter uint64, signer string, k byte) []byte {
	t.Helper()
	r := mustRecord(t, TypeKyPostKey, cell, u(version), kemPub(t, byte(40+version)), u(notBefore), u(notAfter))
	return signed(t, r, SignerRef{SignerKyPostRelease, signer, ""}, sigKey(t, k)).Encode()
}

func TestV2KyPostKeyPin(t *testing.T) {
	release := map[string][]byte{"release-1": identityKey(t, 30)}
	now := time.Unix(2_000_000_000, 0)
	at := uint64(now.Unix())
	good := kypostRecord(t, tCell, 2, at-10, at+10, "release-1", 30)
	if ks := verifyKyPostKeys(tCell, release, [][]byte{good}, now); len(ks) != 1 || ks[0].Version != 2 || ks[0].NotAfter != at+10 {
		t.Fatalf("a release-signed current key: %+v", ks)
	}
	refused := map[string][]byte{
		// A sending key never signs another: its ID is no release key's.
		"signed by the previous sending key": kypostRecord(t, tCell, 2, at-10, at+10, "kypost-key-1", 41),
		"a release ID with another key":      kypostRecord(t, tCell, 2, at-10, at+10, "release-1", 31),
		"past its not-after":                 kypostRecord(t, tCell, 2, at-20, at, "release-1", 30),
		"before its not-before":              kypostRecord(t, tCell, 2, at+1, at+20, "release-1", 30),
		"another cell's key":                 kypostRecord(t, "eu-central-1", 2, at-10, at+10, "release-1", 30),
		"another record type":                signed(t, mustRecord(t, TypeBundle, tOrg, bundleFields(t)...), idRef(tAccount, 1), sigKey(t, 1)).Encode(),
		"an unsigned record":                 mustRecord(t, TypeAccountWrap, tCell, s(tAccount), s("slot_1"), kemPub(t, 5), u(1), hb(hashOf("w"))).Encode(),
		"garbage":                            []byte("kypost"),
	}
	for name, b := range refused {
		if ks := verifyKyPostKeys(tCell, release, [][]byte{b}, now); len(ks) != 0 {
			t.Errorf("%s: accepted %+v", name, ks)
		}
	}
	// A release carries the current and the next key; the newest valid one comes first.
	next := kypostRecord(t, tCell, 3, at-5, at+100, "release-1", 30)
	if ks := verifyKyPostKeys(tCell, release, [][]byte{good, next}, now); len(ks) != 2 || ks[0].Version != 3 {
		t.Errorf("current and next: %+v", ks)
	}
	// Two different keys for one version: neither is used.
	twin := mustRecord(t, TypeKyPostKey, tCell, u(2), kemPub(t, 77), u(at-10), u(at+10))
	twinB := signed(t, twin, SignerRef{SignerKyPostRelease, "release-1", ""}, sigKey(t, 30)).Encode()
	if ks := verifyKyPostKeys(tCell, release, [][]byte{good, twinB, next}, now); len(ks) != 1 || ks[0].Version != 3 {
		t.Errorf("two keys for version 2: %+v", ks)
	}
	// Only a release fills the pins; the client API takes no key from anywhere else.
	if ks := KyPostSendingKeys(tCell, now); len(ks) != 0 {
		t.Errorf("unreleased build has sending keys: %+v", ks)
	}
}

func bundleFields(t testing.TB) [][]byte {
	t.Helper()
	return [][]byte{s(tAccount), s("alice@example.com"), u(1), emptyList, u(1), identityKey(t, 1), u(1), kemPub(t, 1), u(1), kemPub(t, 2), nil, hb(hashOf("s")), emptyList}
}

// Stored launch-trust vectors (P2): the derivations must keep giving these bytes.
const v2TrustVectorsPath = "testdata/v2-trust.json"

type trustVectors struct {
	Identity []struct {
		Org, Account string
		Version      uint64
		Key          string
		Digest       string
		Groups       [6]string
		QR           string
	}
	Chain []struct {
		Kind, Scope string
		Heads       []string // in the order given; the digest is over the sorted list
		Digest      string
		Groups      [6]string
	}
	SAS struct {
		Org, Account     string
		Existing, New    linkJSON
		CommitE, CommitN string
		Digest, Digits   string
		QR               string
		Substitutions    map[string]string // field → SAS digest with it substituted
	}
	KyPost struct {
		Cell, ReleaseID, ReleaseKey string
		Records                     []struct {
			Name, Encoded string
			At            int64
			Accepted      bool
		}
	}
}

type linkJSON struct{ Role, DeviceID, XWingKey, SigningKey, ClientKind, Nonce string }

func toLinkJSON(p LinkParty) linkJSON {
	return linkJSON{p.Role, p.DeviceID, hex.EncodeToString(p.XWingKey), hex.EncodeToString(p.SigningKey), p.ClientKind, hex.EncodeToString(p.Nonce[:])}
}

func fromLinkJSON(t testing.TB, j linkJSON) LinkParty {
	p := LinkParty{Role: j.Role, DeviceID: j.DeviceID, ClientKind: j.ClientKind, XWingKey: unhex(t, j.XWingKey), SigningKey: unhex(t, j.SigningKey)}
	copy(p.Nonce[:], unhex(t, j.Nonce))
	return p
}

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestV2TrustVectors(t *testing.T) {
	if *updateV2 {
		writeTrustVectors(t)
	}
	b, err := os.ReadFile(v2TrustVectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var v trustVectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Identity) == 0 || len(v.Chain) < 2 || len(v.SAS.Substitutions) != len(sasSubstitutions(t)) || len(v.KyPost.Records) == 0 {
		t.Fatal("trust vectors are incomplete")
	}
	for _, x := range v.Identity {
		s, err := IdentitySafetyNumber(x.Org, x.Account, x.Version, unhex(t, x.Key))
		if err != nil || hex.EncodeToString(s[:]) != x.Digest || s.Groups() != x.Groups || hex.EncodeToString(s.QR()) != x.QR {
			t.Errorf("identity safety number vector %s/%s changed (%v)", x.Org, x.Account, err)
		}
	}
	for _, x := range v.Chain {
		var hs [][32]byte
		for _, h := range x.Heads {
			hs = append(hs, [32]byte(unhex(t, h)))
		}
		s, err := ChainSafetyNumber(ChainID(x.Kind, x.Scope), hs)
		if err != nil || hex.EncodeToString(s[:]) != x.Digest || s.Groups() != x.Groups {
			t.Errorf("chain safety number vector %s/%s (%d heads) changed (%v)", x.Kind, x.Scope, len(hs), err)
		}
	}
	e, n := fromLinkJSON(t, v.SAS.Existing), fromLinkJSON(t, v.SAS.New)
	ce, _ := e.Commit()
	cn, _ := n.Commit()
	sas, err := LinkSAS(v.SAS.Org, v.SAS.Account, e, n)
	if err != nil || hex.EncodeToString(ce[:]) != v.SAS.CommitE || hex.EncodeToString(cn[:]) != v.SAS.CommitN ||
		hex.EncodeToString(sas[:]) != v.SAS.Digest || sas.Digits() != v.SAS.Digits || hex.EncodeToString(sas.QR()) != v.SAS.QR {
		t.Errorf("SAS vector changed (%v)", err)
	}
	for name, sub := range sasSubstitutions(t) {
		org, acct, e2, n2 := v.SAS.Org, v.SAS.Account, e, n
		sub(&org, &acct, &e2, &n2)
		got, err := LinkSAS(org, acct, e2, n2)
		if err != nil || hex.EncodeToString(got[:]) != v.SAS.Substitutions[name] || v.SAS.Substitutions[name] == v.SAS.Digest {
			t.Errorf("SAS substitution vector %q changed (%v)", name, err)
		}
	}
	release := map[string][]byte{v.KyPost.ReleaseID: unhex(t, v.KyPost.ReleaseKey)}
	for _, r := range v.KyPost.Records {
		got := len(verifyKyPostKeys(v.KyPost.Cell, release, [][]byte{unhex(t, r.Encoded)}, time.Unix(r.At, 0))) == 1
		if got != r.Accepted {
			t.Errorf("KyPost key vector %q: accepted %v, stored %v", r.Name, got, r.Accepted)
		}
	}
}

func writeTrustVectors(t *testing.T) {
	var v trustVectors
	for _, x := range []struct {
		org, acct string
		ver       uint64
		k         byte
	}{{tOrg, tAccount, 1, 1}, {tOrg, tAccount, 2, 2}, {"org_other", "usr_bob", 1, 3}} {
		key := identityKey(t, x.k)
		s, err := IdentitySafetyNumber(x.org, x.acct, x.ver, key)
		if err != nil {
			t.Fatal(err)
		}
		v.Identity = append(v.Identity, struct {
			Org, Account string
			Version      uint64
			Key          string
			Digest       string
			Groups       [6]string
			QR           string
		}{x.org, x.acct, x.ver, hex.EncodeToString(key), hex.EncodeToString(s[:]), s.Groups(), hex.EncodeToString(s.QR())})
	}
	for _, heads := range [][][32]byte{{hashOf("a")}, {hashOf("c"), hashOf("a"), hashOf("b")}} {
		s, err := ChainSafetyNumber(ChainID("calendar", "cal_1"), heads)
		if err != nil {
			t.Fatal(err)
		}
		var hs []string
		for _, h := range heads {
			hs = append(hs, hex.EncodeToString(h[:]))
		}
		v.Chain = append(v.Chain, struct {
			Kind, Scope string
			Heads       []string
			Digest      string
			Groups      [6]string
		}{"calendar", "cal_1", hs, hex.EncodeToString(s[:]), s.Groups()})
	}
	e, n := linkParties(t)
	ce, _ := e.Commit()
	cn, _ := n.Commit()
	sas, err := LinkSAS(tOrg, tAccount, e, n)
	if err != nil {
		t.Fatal(err)
	}
	v.SAS.Org, v.SAS.Account, v.SAS.Existing, v.SAS.New = tOrg, tAccount, toLinkJSON(e), toLinkJSON(n)
	v.SAS.CommitE, v.SAS.CommitN = hex.EncodeToString(ce[:]), hex.EncodeToString(cn[:])
	v.SAS.Digest, v.SAS.Digits, v.SAS.QR = hex.EncodeToString(sas[:]), sas.Digits(), hex.EncodeToString(sas.QR())
	v.SAS.Substitutions = map[string]string{}
	for name, sub := range sasSubstitutions(t) {
		org, acct, e2, n2 := tOrg, tAccount, e, n
		sub(&org, &acct, &e2, &n2)
		got, err := LinkSAS(org, acct, e2, n2)
		if err != nil {
			t.Fatal(name, err)
		}
		v.SAS.Substitutions[name] = hex.EncodeToString(got[:])
	}
	const at = 2_000_000_000
	v.KyPost.Cell, v.KyPost.ReleaseID, v.KyPost.ReleaseKey = tCell, "release-1", hex.EncodeToString(identityKey(t, 30))
	for _, r := range []struct {
		name     string
		b        []byte
		at       int64
		accepted bool
	}{
		{"current, release-signed", kypostRecord(t, tCell, 2, at-10, at+10, "release-1", 30), at, true},
		{"signed by the previous sending key", kypostRecord(t, tCell, 2, at-10, at+10, "kypost-key-1", 41), at, false},
		{"release-signed, past not-after", kypostRecord(t, tCell, 2, at-10, at+10, "release-1", 30), at + 10, false},
		{"release-signed, before not-before", kypostRecord(t, tCell, 2, at-10, at+10, "release-1", 30), at - 11, false},
	} {
		v.KyPost.Records = append(v.KyPost.Records, struct {
			Name, Encoded string
			At            int64
			Accepted      bool
		}{r.name, hex.EncodeToString(r.b), r.at, r.accepted})
	}
	b, _ := json.MarshalIndent(v, "", " ")
	if err := os.WriteFile(v2TrustVectorsPath, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
