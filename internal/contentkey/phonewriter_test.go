package contentkey

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

func phoneTestKey(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return key, pub
}

func phoneSign(t *testing.T, key *ecdsa.PrivateKey, msg []byte) []byte {
	t.Helper()
	digest := sha256.Sum256(msg)
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func TestPhoneWriterRegistration(t *testing.T) {
	web, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	other, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	key, pub := phoneTestKey(t)
	otherKey, otherPub := phoneTestKey(t)
	reg := PhoneWriterRegistration{Org: "org", Account: "acct", SignerDevice: "web", Binding: "session", PublicKey: pub, TS: 7, Nonce: "nonce"}
	endorsed, err := reg.Endorse(web)
	if err != nil {
		t.Fatal(err)
	}
	signed := phoneSign(t, key, reg.ToSign())
	if err := reg.Verify(web.Public(), endorsed, signed); err != nil {
		t.Fatalf("a good registration: %v", err)
	}
	for name, change := range map[string]func(*PhoneWriterRegistration){
		"org":     func(r *PhoneWriterRegistration) { r.Org = "org2" },
		"account": func(r *PhoneWriterRegistration) { r.Account = "acct2" },
		"signer":  func(r *PhoneWriterRegistration) { r.SignerDevice = "web2" },
		"binding": func(r *PhoneWriterRegistration) { r.Binding = "session2" },
		"key":     func(r *PhoneWriterRegistration) { r.PublicKey = otherPub },
		"time":    func(r *PhoneWriterRegistration) { r.TS++ },
		"nonce":   func(r *PhoneWriterRegistration) { r.Nonce = "nonce2" },
	} {
		changed := reg
		change(&changed)
		// Each signature has to cover the field by itself.
		again, err := changed.Endorse(web)
		if err != nil {
			t.Fatal(err)
		}
		signer := key
		if name == "key" {
			signer = otherKey
		}
		if changed.Verify(web.Public(), endorsed, phoneSign(t, signer, changed.ToSign())) == nil {
			t.Errorf("another %s passes under the old endorsement", name)
		}
		if changed.Verify(web.Public(), again, signed) == nil {
			t.Errorf("another %s passes under the key's old signature", name)
		}
	}
	if reg.Verify(other.Public(), endorsed, signed) == nil || reg.Verify(nil, endorsed, signed) == nil {
		t.Error("passes without the endorsing signer's key")
	}
	if reg.Verify(web.Public(), nil, signed) == nil || reg.Verify(web.Public(), endorsed, nil) == nil {
		t.Error("passes with one signature")
	}
}

func TestPhoneWriteCoversTheRequest(t *testing.T) {
	key, pub := phoneTestKey(t)
	_, otherPub := phoneTestKey(t)
	base := PhoneWrite{Org: "org", Account: "acct", Binding: "session", Method: "PUT", Path: "/a", Query: "q=1",
		IfMatch: "m", IfNoneMatch: "*", Body: sha256.Sum256([]byte("body")), TS: 7, Nonce: "nonce"}
	sig := phoneSign(t, key, base.ToSign())
	if err := base.Verify(pub, sig); err != nil {
		t.Fatalf("a good proof: %v", err)
	}
	if base.Verify(otherPub, sig) == nil {
		t.Error("passes under another key")
	}
	for name, change := range map[string]func(*PhoneWrite){
		"org":           func(w *PhoneWrite) { w.Org = "" },
		"account":       func(w *PhoneWrite) { w.Account = "" },
		"binding":       func(w *PhoneWrite) { w.Binding = "" },
		"method":        func(w *PhoneWrite) { w.Method = "DELETE" },
		"path":          func(w *PhoneWrite) { w.Path = "/b" },
		"query":         func(w *PhoneWrite) { w.Query = "" },
		"If-Match":      func(w *PhoneWrite) { w.IfMatch = "" },
		"If-None-Match": func(w *PhoneWrite) { w.IfNoneMatch = "" },
		"body":          func(w *PhoneWrite) { w.Body = sha256.Sum256(nil) },
		"time":          func(w *PhoneWrite) { w.TS++ },
		"nonce":         func(w *PhoneWrite) { w.Nonce = "" },
		// The same bytes split between two fields at another place.
		"field boundary": func(w *PhoneWrite) { w.Path, w.Query = "/aq", "=1" },
	} {
		changed := base
		change(&changed)
		if changed.Verify(pub, sig) == nil {
			t.Errorf("another %s passes", name)
		}
	}
}

// Neither signature of a phone writer stands in for the other, or for a device proof.
func TestPhoneWriterLabelsAreApart(t *testing.T) {
	key, pub := phoneTestKey(t)
	reg := PhoneWriterRegistration{PublicKey: pub}
	write := PhoneWrite{}
	if write.Verify(pub, phoneSign(t, key, labelled(PhoneWriterLabel, write.ToSign()[len(PhoneWriteLabel)+1:]))) == nil {
		t.Error("a registration's label passes for a write")
	}
	web, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{DeviceProofLabel, PhoneWriteLabel} {
		sig, err := web.Sign(label, reg.message())
		if err != nil {
			t.Fatal(err)
		}
		if reg.Verify(web.Public(), sig, phoneSign(t, key, reg.ToSign())) == nil {
			t.Errorf("a signature under %s passes for an endorsement", label)
		}
	}
}

// Only the one encoding of a point on P-256 is a key, so equal keys are equal bytes.
func TestPhoneWriterKeyEncoding(t *testing.T) {
	key, pub := phoneTestKey(t)
	off := bytes.Clone(pub)
	off[64] ^= 1
	for name, raw := range map[string][]byte{
		"none": nil, "infinity": {0}, "short": pub[:64], "long": append(bytes.Clone(pub), 0), "off the curve": off,
		"compressed": elliptic.MarshalCompressed(elliptic.P256(), key.X, key.Y),
	} {
		w := PhoneWrite{}
		if err := w.Verify(raw, phoneSign(t, key, w.ToSign())); !errors.Is(err, ErrPhoneWriter) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The signed bytes are fixed: a phone that updates later than the server still writes.
func TestPhoneWriterBytesAreFixed(t *testing.T) {
	sum := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
	reg := PhoneWriterRegistration{Org: "org", Account: "acct", SignerDevice: "web", Binding: "session", PublicKey: []byte{4, 1}, TS: 7, Nonce: "nonce"}
	write := PhoneWrite{Org: "org", Account: "acct", Binding: "session", Method: "PUT", Path: "/a", Query: "q=1", IfMatch: "m", IfNoneMatch: "*", TS: 7, Nonce: "nonce"}
	if got := sum(reg.ToSign()); got != "e41b555bd204b6c1fcf18fadc4140555276f90680b49f9bc35d65adbff1b17ca" {
		t.Errorf("registration bytes changed: %s", got)
	}
	if got := sum(write.ToSign()); got != "6ecd8b9a11f922626372215f86cbb4f2a2b7acdb7d22c9299ddd3aff05040258" {
		t.Errorf("write bytes changed: %s", got)
	}
}
