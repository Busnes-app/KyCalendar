package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// A phone writer is a key in a phone's keystore that a hosted native session writes with
// (contentkey.PhoneWriterRegistration). It is no device: what it proves has a type of its own here, so
// nothing that asks for a verified device can take it.

const (
	// HeaderPhoneWriterProof carries a phoneWriteProof as base64url raw JSON.
	HeaderPhoneWriterProof = "X-Ky-Phone-Writer-Proof"

	phoneWriterPattern = "POST /api/e2ee/v1/accounts/me/phone-writer"
	// phoneWriterWindow is how long after its sign-in a native session may register its writer.
	phoneWriterWindow = 10 * time.Minute
)

// phoneWritePatterns is all a phone writer's proof is good for.
var phoneWritePatterns = map[string]bool{
	"PUT /api/e2ee/v1/calendars/{id}/objects/{name}":    true,
	"DELETE /api/e2ee/v1/calendars/{id}/objects/{name}": true,
}

type phoneWriteKey struct{}

// phoneWrite is the phone writer that signed the request; false for any other request.
func phoneWrite(ctx context.Context) (store.PhoneWriteAuth, bool) {
	by, ok := ctx.Value(phoneWriteKey{}).(store.PhoneWriteAuth)
	return by, ok
}

type phoneWriteProof struct {
	TS    int64  `json:"ts"`
	Nonce string `json:"nonce"`
	Sig   []byte `json:"sig"`
}

// phoneProofFresh holds a time and nonce to the window and size a device proof's have.
func phoneProofFresh(ts int64, nonce string) bool {
	now := time.Now().Unix()
	skew := int64(dpopSkew / time.Second)
	return ts >= now-skew && ts <= now+skew && len(nonce) >= 16 && len(nonce) <= 128
}

// refusePhoneWriter answers a phone writer's refusal. None of them is device_revoked: an app may erase its
// copy for that one, and here the person only has to sign in again to make changes.
func (s *Server) refusePhoneWriter(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrPhoneWriterScope):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "The phone's key can't make this change", "code": "phone_writer_scope"})
	case errors.Is(err, store.ErrPhoneWriterInactive):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Sign in again to make changes", "code": "phone_writer_inactive"})
	case errors.Is(err, store.ErrPhoneWriterTaken):
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "This sign-in has another key", "code": "phone_writer_taken"})
	case errors.Is(err, store.ErrPhoneWriterMoved):
		s.writeUnavailableFor(w, "the account's devices changed during a phone's write")
	default:
		s.writeUnavailable(w, err)
	}
}

func (s *Server) badPhoneProof(w http.ResponseWriter) {
	s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Invalid proof", "code": "bad_writer_proof"})
}

// spendPhoneNonce answers and is false for a nonce this session used before.
func (s *Server) spendPhoneNonce(w http.ResponseWriter, label, sessionID, nonce string, ts int64) bool {
	err := s.e2eeReplay.Check(label+":"+sessionID+":"+nonce, time.Unix(ts, 0).UTC())
	switch {
	case errors.Is(err, syncauth.ErrReplay):
		s.badPhoneProof(w)
	case err != nil:
		s.writeUnavailable(w, err)
	}
	return err == nil
}

// verifyPhoneWrite checks header against the whole request and puts the body it read back. st is the
// account's state with the writer's web device as the one looked up.
func (s *Server) verifyPhoneWrite(w http.ResponseWriter, r *http.Request, writer *store.PhoneWriter, header string, st store.AccountAuthState) (by store.PhoneWriteAuth, ok bool) {
	user, sess := sessionUser(r.Context()), sessionOf(r.Context())
	org := store.OrgOf(user)
	if st.DeviceRevoked {
		s.refusePhoneWriter(w, store.ErrPhoneWriterInactive)
		return by, false
	}
	var proof phoneWriteProof
	raw, err := base64.RawURLEncoding.DecodeString(header)
	if len(header) > dpopMaxHeader || err != nil || json.Unmarshal(raw, &proof) != nil || !phoneProofFresh(proof.TS, proof.Nonce) {
		s.badPhoneProof(w)
		return by, false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, e2eeMaxBody+1))
	if len(body) > e2eeMaxBody || errors.As(err, new(*http.MaxBytesError)) {
		s.writeE2EEStoreError(w, store.ErrObjectTooLarge)
		return by, false
	}
	if err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "The body didn't arrive whole", "code": "bad_body"})
		return by, false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	binding, err := s.webProofBinding(sess.TokenHash)
	if err != nil {
		s.writeUnavailable(w, err)
		return by, false
	}
	signed := contentkey.PhoneWrite{
		Org: string(org), Account: user.ID, Binding: binding, Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
		IfMatch: r.Header.Get("If-Match"), IfNoneMatch: r.Header.Get("If-None-Match"),
		Body: sha256.Sum256(body), TS: proof.TS, Nonce: proof.Nonce,
	}
	if signed.Verify(writer.PublicKey, proof.Sig) != nil {
		s.badPhoneProof(w)
		return by, false
	}
	acct, err := s.verifiedAccountChainsWithHeads(r.Context(), org, user.ID, st.BundleSeq, st.BundleHash, st.DeviceSeq, st.DeviceHash)
	if err != nil {
		s.writeUnavailable(w, err)
		return by, false
	}
	if !webSignerActive(acct, writer.SignerDevice) {
		s.refusePhoneWriter(w, store.ErrPhoneWriterInactive)
		return by, false
	}
	if !s.spendPhoneNonce(w, "phone-write", sess.TokenHash, proof.Nonce, proof.TS) {
		return by, false
	}
	return store.PhoneWriteAuth{SessionID: sess.TokenHash, UserID: user.ID, SignerDevice: writer.SignerDevice, Verified: st}, true
}

func webSignerActive(acct *cachedAcctChains, deviceID string) bool {
	return acct != nil && acct.pubKeys[deviceID] != nil && acct.devices.Devices[deviceID].Kind == contentkey.ClientWebKeyring
}

// phoneBase reads which version of the entry a phone's write is for; false unless it names exactly one: a new
// entry with If-None-Match: * and parts version 0, a stored one with its own ETag and parts version.
func phoneBase(r *http.Request, partsVersion *int64) (store.PhoneBase, bool) {
	match, none := r.Header.Values("If-Match"), r.Header.Values("If-None-Match")
	switch {
	case partsVersion == nil:
	case len(match) == 0 && len(none) == 1 && none[0] == "*" && *partsVersion == 0:
		return store.PhoneBase{}, true
	case len(none) == 0 && len(match) == 1 && match[0] != "" && match[0] != "*" && *partsVersion > 0:
		return store.PhoneBase{ETag: match[0], PartsVersion: *partsVersion}, true
	}
	return store.PhoneBase{}, false
}

func (s *Server) phoneBaseRequired(w http.ResponseWriter) {
	s.writeJSON(w, http.StatusPreconditionRequired, map[string]string{"error": "The request must name the version it changes", "code": "precondition_required"})
}

// decodePhonePut reads what a phone may send with an entry, and nothing beside it: a field this server
// gives a meaning to later isn't in what the phone's key was allowed.
func decodePhonePut(r *http.Request, req *e2eePutObjectRequest) bool {
	var body struct {
		Skeleton           string `json:"skeleton"`
		Sealed             []byte `json:"sealed"`
		ExpectPartsVersion *int64 `json:"expect_parts_version"`
	}
	if !decodeOnly(r, &body) {
		return false
	}
	*req = e2eePutObjectRequest{Skeleton: body.Skeleton, Sealed: body.Sealed, ExpectPartsVersion: body.ExpectPartsVersion}
	return true
}

// decodeOnly decodes a body that is dst's fields and nothing else.
func decodeOnly(r *http.Request, dst any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, e2eeMaxBody+1))
	dec.DisallowUnknownFields()
	return dec.Decode(dst) == nil && errors.Is(dec.Decode(new(json.RawMessage)), io.EOF)
}

// handleRegisterPhoneWriter gives a native session its one writer key, right after its sign-in: the
// account's web signer and the new key both signed for it.
func (s *Server) handleRegisterPhoneWriter(w http.ResponseWriter, r *http.Request) {
	user, sess := sessionUser(r.Context()), sessionOf(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	if !sess.Native {
		s.refusePhoneWriter(w, store.ErrPhoneWriterScope)
		return
	}
	var req struct {
		PublicKey       []byte `json:"public_key"`
		SignerDevice    string `json:"signer_device"`
		TS              int64  `json:"ts"`
		Nonce           string `json:"nonce"`
		SignerSignature []byte `json:"signer_signature"`
		Signature       []byte `json:"signature"`
	}
	if !decodeOnly(r, &req) {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid JSON body", "code": "bad_body"})
		return
	}
	// A phone whose answer got lost sends the same request again: its nonce is spent by then.
	switch had, err := s.store.E2EE().PhoneWriterOf(r.Context(), sess.TokenHash); {
	case err == nil && bytes.Equal(had.PublicKey, req.PublicKey):
		s.writeJSON(w, http.StatusOK, map[string]any{})
		return
	case err == nil:
		s.refusePhoneWriter(w, store.ErrPhoneWriterTaken)
		return
	case !errors.Is(err, store.ErrPhoneWriterInactive):
		s.writeUnavailable(w, err)
		return
	}
	// CreatedAt is when the person signed in at KyIdentity; the hard end is counted from the session's issue.
	if time.Since(sess.HardExpiresAt.Add(-store.NativeSessionTTL)) > phoneWriterWindow {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Sign in again to make changes", "code": "phone_writer_late"})
		return
	}
	if !phoneProofFresh(req.TS, req.Nonce) {
		s.badPhoneProof(w)
		return
	}
	org := store.OrgOf(user)
	st, err := s.store.E2EE().AccountAuthState(r.Context(), org, user.ID, req.SignerDevice)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	acct, err := s.verifiedAccountChainsWithHeads(r.Context(), org, user.ID, st.BundleSeq, st.BundleHash, st.DeviceSeq, st.DeviceHash)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	if st.DeviceRevoked || !webSignerActive(acct, req.SignerDevice) {
		s.refusePhoneWriter(w, store.ErrPhoneWriterInactive)
		return
	}
	binding, err := s.webProofBinding(sess.TokenHash)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	reg := contentkey.PhoneWriterRegistration{Org: string(org), Account: user.ID, SignerDevice: req.SignerDevice, Binding: binding,
		PublicKey: req.PublicKey, TS: req.TS, Nonce: req.Nonce}
	if reg.Verify(acct.pubKeys[req.SignerDevice], req.SignerSignature, req.Signature) != nil {
		s.badPhoneProof(w)
		return
	}
	if !s.spendPhoneNonce(w, "phone-writer", sess.TokenHash, req.Nonce, req.TS) {
		return
	}
	by := store.PhoneWriteAuth{SessionID: sess.TokenHash, UserID: user.ID, SignerDevice: req.SignerDevice, Verified: st}
	if err := s.store.E2EE().RegisterPhoneWriter(r.Context(), org, by, req.PublicKey); err != nil {
		s.refusePhoneWriter(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{})
}
