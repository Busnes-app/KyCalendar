package suite

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"testing"
)

// KyIdentity asks every administrator and every member of a hosted organization for a second
// factor, so each person in the run has a passkey, made in software here. Unlike a one-time
// code it can confirm any number of actions without waiting for the next one.

const (
	userPresent = 0x01 | 0x04 // and verified
	withKey     = 0x40
)

type passkey struct {
	// key is P-256 when made here. One that Chromium made can be ML-DSA-65, which KyIdentity asks for first.
	key crypto.Signer
	id  []byte
	// count is the signature counter. It stays 0, none kept, until Chromium has used the passkey:
	// its authenticator counts, and KyIdentity then refuses a counter that does not rise.
	count uint32
}

func newPasskey(t *testing.T) *passkey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &passkey{key: key, id: randomBytes(16)}
}

// authData is the authenticator's half of a ceremony.
func authData(rpID string, flags byte, count uint32) []byte {
	sum := sha256.Sum256([]byte(rpID))
	return binary.BigEndian.AppendUint32(append(sum[:], flags), count)
}

func clientData(kind, challenge string) []byte {
	raw, _ := json.Marshal(map[string]any{"type": "webauthn." + kind, "challenge": challenge, "origin": issuer, "crossOrigin": false})
	return raw
}

// attestation is a "none" attestation object in CTAP2's canonical CBOR.
func (p *passkey) attestation(t *testing.T, rpID string) []byte {
	t.Helper()
	point, err := p.key.Public().(*ecdsa.PublicKey).Bytes() // 0x04, x, y
	if err != nil {
		t.Fatal(err)
	}
	ad := append(authData(rpID, userPresent|withKey, 0), make([]byte, 16)...)
	ad = append(binary.BigEndian.AppendUint16(ad, uint16(len(p.id))), p.id...)
	ad = append(ad, 0xa5, 0x01, 0x02, 0x03, 0x26, 0x20, 0x01, 0x21, 0x58, 0x20) // EC2, ES256, P-256, x
	ad = append(append(append(ad, point[1:33]...), 0x22, 0x58, 0x20), point[33:]...)
	out := append([]byte("\xa3\x63fmt\x64none\x67attStmt\xa0\x68authData\x58"), byte(len(ad)))
	return append(out, ad...)
}

// assertion signs one challenge.
func (p *passkey) assertion(t *testing.T, rpID, challenge string) map[string]string {
	t.Helper()
	if p.count > 0 {
		p.count++
	}
	ad, cd := authData(rpID, userPresent, p.count), clientData("get", challenge)
	sum := sha256.Sum256(cd)
	message, hash := append(append([]byte{}, ad...), sum[:]...), crypto.Hash(0) // ML-DSA signs the message itself
	if _, ok := p.key.(*ecdsa.PrivateKey); ok {
		digest := sha256.Sum256(message)
		message, hash = digest[:], crypto.SHA256
	}
	sig, err := p.key.Sign(rand.Reader, message, hash)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"credentialId": opaqueB64.EncodeToString(p.id), "authenticatorData": opaqueB64.EncodeToString(ad),
		"clientDataJSON": opaqueB64.EncodeToString(cd), "signature": opaqueB64.EncodeToString(sig)}
}

type passkeyChallenge struct {
	Challenge string `json:"challenge"`
	RPID      string `json:"rpId"`
}

// enroll gives the signed-in account its passkey. Until then the session may do nothing else.
func (b *browser) enroll(password string) {
	b.t.Helper()
	p := newPasskey(b.t)
	grant := b.stepUp(password, "POST", "/api/user/passkeys/register/finish")
	var begun passkeyChallenge
	if err := json.Unmarshal(b.must(200, "POST", issuer+"/api/user/passkeys/register/begin", map[string]string{}, grant), &begun); err != nil {
		b.t.Fatal(err)
	}
	b.must(200, "POST", issuer+"/api/user/passkeys/register/finish", map[string]string{"name": "e2e",
		"credentialId": opaqueB64.EncodeToString(p.id), "attestationObject": opaqueB64.EncodeToString(p.attestation(b.t, begun.RPID)),
		"clientDataJSON": opaqueB64.EncodeToString(clientData("create", begun.Challenge))}, grant)
	b.passkeys[b.user] = p
}

// secondFactor finishes a sign-in whose password was right, or returns its answer as it is when
// no factor is asked for.
func (b *browser) secondFactor(code int, raw []byte) (int, []byte) {
	b.t.Helper()
	var ans struct {
		Required bool   `json:"mfaRequired"`
		Token    string `json:"mfaToken"`
	}
	if code != http.StatusOK || json.Unmarshal(raw, &ans) != nil || !ans.Required {
		return code, raw
	}
	p := b.passkeys[b.user]
	if p == nil {
		b.t.Fatalf("%s is asked for a second factor this run never enrolled", b.user)
	}
	code, raw = b.authPost("/api/auth/mfa/webauthn/begin", map[string]string{"mfaToken": ans.Token})
	var begun passkeyChallenge
	if code != http.StatusOK || json.Unmarshal(raw, &begun) != nil {
		return code, raw
	}
	proof := p.assertion(b.t, begun.RPID, begun.Challenge)
	proof["mfaToken"] = ans.Token
	return b.authPost("/api/auth/mfa/webauthn/verify", proof)
}
