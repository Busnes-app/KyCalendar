package clientcore

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/emersion/go-ical"
)

// A phone's own key (contentkey.PhoneWriterRegistration) stays in its keystore, so what it signs is
// made here in two steps: the bytes to sign, then what goes to the server with the signature.

// PhoneRefusal is why a phone's own key can't write in this calendar, nil when it can: only the
// account's own calendars that nobody else ever held, and no subscription. The mark of one is sealed in the metadata, so
// metadata that doesn't open refuses too. The server has the last word.
func (c *Collection) PhoneRefusal() error {
	if c.Role != "owner" || c.granted || !c.Chain.OnlyEver(c.Owner) {
		return RefusedShared
	}
	if _, _, err := c.Metadata(); err != nil {
		return RefusedFailed
	}
	if c.Feed() {
		return RefusedReadOnly
	}
	return c.sealable()
}

// PhoneEntryRefusal is why a phone's own key can't change a served entry, by its readable part as the server
// judges it: a meeting, or the mark of one, needs a write that also says who was told.
func PhoneEntryRefusal(item PersonalItem) error {
	cal, err := ical.NewDecoder(strings.NewReader(item.Skeleton)).Decode()
	if err != nil || itip.Shared(cal) {
		return RefusedNotYours
	}
	return nil
}

// WriterRegistration asks the server to take a phone's key as the writer of the session it signed in with.
type WriterRegistration struct {
	signed   contentkey.PhoneWriterRegistration
	endorsed []byte
}

// RegisterWriter vouches for publicKey (an uncompressed P-256 point) with the web signer in payload, the one
// a was unlocked with. binding is the session's proof binding. It keeps nothing of the payload.
func (a *UnlockedAccount) RegisterWriter(payload []byte, binding string, publicKey []byte, now time.Time) (*WriterRegistration, error) {
	if a.Account == "" || binding == "" {
		return nil, errInput
	}
	slot, device, signer, err := BrowserKeys(payload)
	if err != nil {
		return nil, err
	}
	wipeKeyPair(slot)
	wipeKeyPair(device)
	r := &WriterRegistration{signed: contentkey.PhoneWriterRegistration{Org: a.Org, Account: a.Account, SignerDevice: WebDeviceID,
		Binding: binding, PublicKey: publicKey, TS: now.Unix(), Nonce: rand.Text()}}
	r.endorsed, err = r.signed.Endorse(signer)
	return r, err
}

// ToSign is what the phone's key signs (SHA256withECDSA).
func (r *WriterRegistration) ToSign() []byte { return r.signed.ToSign() }

// Signed is the request's body.
func (r *WriterRegistration) Signed(signature []byte) ([]byte, error) {
	return json.Marshal(struct {
		PublicKey       []byte `json:"public_key"`
		SignerDevice    string `json:"signer_device"`
		TS              int64  `json:"ts"`
		Nonce           string `json:"nonce"`
		SignerSignature []byte `json:"signer_signature"`
		Signature       []byte `json:"signature"`
	}{r.signed.PublicKey, r.signed.SignerDevice, r.signed.TS, r.signed.Nonce, r.endorsed, signature})
}

// WriteProof is the proof a phone's key gives with one request.
type WriteProof struct{ signed contentkey.PhoneWrite }

// NewWriteProof covers a request (JSON) and its body as they are sent: path decoded, query raw, a header that
// isn't sent left out.
func NewWriteProof(request, body []byte, now time.Time) (*WriteProof, error) {
	var in struct {
		Org         string `json:"org"`
		Account     string `json:"account"`
		Binding     string `json:"binding"`
		Method      string `json:"method"`
		Path        string `json:"path"`
		Query       string `json:"query"`
		IfMatch     string `json:"if_match"`
		IfNoneMatch string `json:"if_none_match"`
	}
	if err := strictJSON(request, &in); err != nil {
		return nil, err
	}
	if in.Org == "" || in.Account == "" || in.Binding == "" || in.Method == "" || in.Path == "" {
		return nil, errInput
	}
	return &WriteProof{contentkey.PhoneWrite{Org: in.Org, Account: in.Account, Binding: in.Binding, Method: in.Method, Path: in.Path,
		Query: in.Query, IfMatch: in.IfMatch, IfNoneMatch: in.IfNoneMatch, Body: sha256.Sum256(body), TS: now.Unix(), Nonce: rand.Text()}}, nil
}

// ToSign is what the phone's key signs (SHA256withECDSA).
func (w *WriteProof) ToSign() []byte { return w.signed.ToSign() }

// Signed is the value of the request's X-Ky-Phone-Writer-Proof header.
func (w *WriteProof) Signed(signature []byte) ([]byte, error) {
	raw, err := json.Marshal(struct {
		TS    int64  `json:"ts"`
		Nonce string `json:"nonce"`
		Sig   []byte `json:"sig"`
	}{w.signed.TS, w.signed.Nonce, signature})
	if err != nil {
		return nil, err
	}
	return base64.RawURLEncoding.AppendEncode(nil, raw), nil
}
