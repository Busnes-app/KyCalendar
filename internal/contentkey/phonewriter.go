package contentkey

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"errors"
	"strconv"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// A phone writer is a P-256 key held in a phone's keystore, which can't hold a hybrid key: the one
// exception to EE20. It says only that a request comes from the phone that signed in. It signs no
// record, and a server takes it for nothing but objects of the account's own unshared calendars.
const (
	// PhoneWriterLabel is signed twice, by the account's web-keyring signer (hybrid) and by the new key.
	PhoneWriterLabel = "kycalendar/e2ee/v2/phone-writer"
	// PhoneWriteLabel is signed by the phone's key alone, once per request.
	PhoneWriteLabel = "kycalendar/e2ee/v2/phone-write"
)

// ErrPhoneWriter is a phone writer key, registration or write proof that doesn't verify.
var ErrPhoneWriter = errors.New("contentkey: phone writer refused")

// PhoneWriterRegistration asks the server to take PublicKey (an uncompressed P-256 point) as the
// writer of one native session, whose proof binding is Binding. SignerDevice is the web-keyring
// device that vouches for it.
type PhoneWriterRegistration struct {
	Org, Account, SignerDevice, Binding string
	PublicKey                           []byte
	TS                                  int64
	Nonce                               string
}

func (r PhoneWriterRegistration) message() []byte {
	return bindB([]byte(r.Org), []byte(r.Account), []byte(r.SignerDevice), []byte(r.Binding), r.PublicKey,
		[]byte(strconv.FormatInt(r.TS, 10)), []byte(r.Nonce))
}

// ToSign is what the new key signs with ECDSA and SHA-256.
func (r PhoneWriterRegistration) ToSign() []byte { return labelled(PhoneWriterLabel, r.message()) }

// Endorse is the web-keyring signer's signature over the same bytes.
func (r PhoneWriterRegistration) Endorse(signer *hybridsig.PrivateKey) ([]byte, error) {
	if _, err := phoneKey(r.PublicKey); err != nil {
		return nil, err
	}
	return signer.Sign(PhoneWriterLabel, r.message())
}

// Verify checks both signatures. Whether signer is SignerDevice's key and still active is the caller's to know.
func (r PhoneWriterRegistration) Verify(signer *hybridsig.PublicKey, endorsement, signature []byte) error {
	if signer == nil || signer.Verify(PhoneWriterLabel, r.message(), endorsement) != nil {
		return ErrPhoneWriter
	}
	return verifyPhone(r.PublicKey, r.ToSign(), signature)
}

// PhoneWrite is one request as a phone writer signs it: all of it that decides what is stored.
type PhoneWrite struct {
	Org, Account, Binding string
	Method, Path, Query   string // the decoded path and the raw query
	IfMatch, IfNoneMatch  string
	Body                  [sha256.Size]byte // SHA-256 of the body, an empty one too
	TS                    int64
	Nonce                 string
}

// ToSign is what the phone's key signs with ECDSA and SHA-256.
func (w PhoneWrite) ToSign() []byte {
	return labelled(PhoneWriteLabel, bindB([]byte(w.Org), []byte(w.Account), []byte(w.Binding), []byte(w.Method), []byte(w.Path),
		[]byte(w.Query), []byte(w.IfMatch), []byte(w.IfNoneMatch), w.Body[:], []byte(strconv.FormatInt(w.TS, 10)), []byte(w.Nonce)))
}

func (w PhoneWrite) Verify(publicKey, signature []byte) error {
	return verifyPhone(publicKey, w.ToSign(), signature)
}

// labelled is hybridsig's own preimage, so both signatures of a registration cover the same bytes.
func labelled(label string, msg []byte) []byte {
	return append(append([]byte(label), 0), msg...)
}

func phoneKey(raw []byte) (*ecdsa.PublicKey, error) {
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), raw)
	if err != nil {
		return nil, ErrPhoneWriter
	}
	return key, nil
}

func verifyPhone(publicKey, signed, signature []byte) error {
	key, err := phoneKey(publicKey)
	if err != nil {
		return err
	}
	if digest := sha256.Sum256(signed); !ecdsa.VerifyASN1(key, digest[:], signature) {
		return ErrPhoneWriter
	}
	return nil
}
