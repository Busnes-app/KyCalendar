package api

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/syncauth"

	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// E2EE sync API authentication, device-bound proof (DPoP-style, EE13), pre-commit revocation
// refusal (EE9(1)), XML rejection, and org-admin standing helpers.

const (
	// HeaderDeviceProof carries the base64url-encoded JSON DPoP-style proof signed by a verified
	// device's hybridsig key (EE13).
	HeaderDeviceProof = "X-Ky-Device-Proof"

	dpopSkew      = 60 * time.Second
	dpopMaxHeader = 16 << 10 // hybridsig ML-DSA-65 + Ed25519 signature is ~3.4 KiB raw, ~5 KiB base64
	e2eeMaxBody   = 2 << 20  // 2 MiB JSON cap (1 MiB sealed object base64-encoded fits cleanly)
)

type e2eeDeviceKey struct{}

type verifiedProofDevice struct {
	id   string
	kind string
}

func proofDevice(ctx context.Context) verifiedProofDevice {
	device, _ := ctx.Value(e2eeDeviceKey{}).(verifiedProofDevice)
	return device
}

func e2eeDeviceID(ctx context.Context) string {
	return proofDevice(ctx).id
}

// DeviceProof is the JSON payload carried in X-Ky-Device-Proof (base64url raw).
type DeviceProof struct {
	DeviceID string `json:"device_id"`
	TS       int64  `json:"ts"`
	Nonce    string `json:"nonce"`
	Sig      []byte `json:"sig"`
}

// signedBody reads the body a proof covers and puts the same bytes back for the handler. A status other
// than 0 is the refusal to answer.
func signedBody(r *http.Request) (body []byte, status int, code, msg string) {
	body, err := io.ReadAll(io.LimitReader(r.Body, e2eeMaxBody+1))
	if len(body) > e2eeMaxBody || errors.As(err, new(*http.MaxBytesError)) {
		return nil, http.StatusRequestEntityTooLarge, "too_large", "Object exceeds maximum size bound"
	}
	if err != nil {
		return nil, http.StatusBadRequest, "bad_body", "The body didn't arrive whole"
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, 0, "", ""
}

// webProofBinding uses the authenticated session row's primary key, which is the
// token hash. The raw cookie and the provider SID never enter this derivation.
func (s *Server) webProofBinding(sessionID string) (string, error) {
	if s.config.Security.SessionSecret == "" {
		return "", errors.New("web proof key unavailable")
	}
	return crypto.ComputeHMACSHA256([]byte("kycalendar-web-keyring-proof/v1\x00"+sessionID), s.config.Security.SessionSecret), nil
}

func (s *Server) handleWebProofSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	user, sess := s.authenticate(w, r)
	if user == nil {
		return
	}
	if string(store.OrgOf(user)) == s.config.Tenancy.StaffOrg {
		s.writeError(w, http.StatusForbidden, "Calendar keyring unavailable")
		return
	}
	binding, err := s.webProofBinding(sess.TokenHash)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{
		"proof_binding": binding,
		"account_id":    user.ID,
		"org_id":        string(store.OrgOf(user)),
		"subject":       user.SSOSubject,
	})
}

func isXMLContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	return ct == "application/xml" || ct == "text/xml" || strings.HasSuffix(ct, "+xml")
}

// A hosted mutation or device-signed read has exactly one session identity.
// Reject both transports even when they carry the same session.
func mixedSigningCredentials(r *http.Request) bool {
	for _, header := range r.Header.Values("Authorization") {
		scheme, token, _ := strings.Cut(strings.TrimSpace(header), " ")
		if strings.EqualFold(scheme, "Bearer") && strings.TrimSpace(token) != "" {
			for _, cookie := range r.CookiesNamed(auth.SessionCookieName) {
				if cookie.Value != "" {
					return true
				}
			}
		}
	}
	return false
}

// peekDeviceID extracts DeviceID from hdr on a best-effort basis without rejecting malformed
// headers so requireE2EE can fold IsDeviceRevoked into its single AccountAuthState query while
// preserving exact error-code precedence.
func peekDeviceID(hdr string) string {
	if hdr == "" || len(hdr) > dpopMaxHeader {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(hdr)
	if err != nil {
		return ""
	}
	var proof struct {
		DeviceID string `json:"device_id"`
	}
	if json.Unmarshal(raw, &proof) != nil {
		return ""
	}
	return proof.DeviceID
}

// hostedProofless are the sealed routes with an unsafe method that a hosted server answers without a
// device proof. The enrollment is what makes the device, a phone writer's registration carries its own
// proof, and the other two only read.
var hostedProofless = map[string]bool{
	enrollWebPattern:                    true,
	phoneWriterPattern:                  true,
	"POST /api/e2ee/v1/outbox/states":   true,
	"POST /api/e2ee/v1/mail/recipients": true,
}

// requireE2EE authenticates the session, checks active org + served KY_CELLS, rejects XML bodies
// (EE13), and validates X-Ky-Device-Proof when present (refusing revoked devices immediately,
// EE9(1)). If requireDevice is true, requests without a valid verified-device proof are refused
// with 403 verified_device_required (P2 L1507-1510). On a hosted server so is every request that
// changes something, except hostedProofless: a session alone can't write there.
func (s *Server) requireE2EE(requireDevice bool, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if isXMLContentType(r.Header.Get("Content-Type")) {
			s.writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "XML bodies are not accepted", "code": "xml_refused"})
			return
		}
		if s.hosted() && (isUnsafeMethod(r.Method) || requireDevice || r.Header.Get(HeaderDeviceProof) != "" || r.Header.Get(HeaderPhoneWriterProof) != "") && mixedSigningCredentials(r) {
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Use one session credential", "code": "mixed_credentials"})
			return
		}
		user, sess := s.authenticate(w, r)
		if user == nil {
			return
		}
		hdr := strings.TrimSpace(r.Header.Get(HeaderDeviceProof))
		phoneHdr := strings.TrimSpace(r.Header.Get(HeaderPhoneWriterProof))
		if sess.ExportOnly {
			r = r.WithContext(store.ForExportOnly(r.Context()))
			hdr, phoneHdr = "", "" // its reads need no proof, and spending one would store it
		}
		org := store.OrgOf(user)
		if s.hosted() && string(org) == s.config.Tenancy.StaffOrg {
			s.writeError(w, http.StatusForbidden, "This account cannot use this Calendar route")
			return
		}
		signer := peekDeviceID(hdr)
		var writer *store.PhoneWriter
		if phoneHdr != "" {
			if !s.hosted() || !sess.Native || hdr != "" || !phoneWritePatterns[r.Pattern] {
				s.refusePhoneWriter(w, store.ErrPhoneWriterScope)
				return
			}
			var err error
			if writer, err = s.store.E2EE().PhoneWriterOf(r.Context(), sess.TokenHash); err != nil {
				s.refusePhoneWriter(w, err)
				return
			}
			signer = writer.SignerDevice
		}
		authState, err := s.store.E2EE().AccountAuthState(r.Context(), org, user.ID, signer)
		if err != nil {
			s.writeUnavailable(w, err)
			return
		}
		if !authState.OrgActive {
			s.writeError(w, http.StatusForbidden, "Organization is not served here")
			return
		}
		// A native session writes only with a device proof (Android design §5.1, C-1): a stolen
		// bearer token alone can't write. Proof-less writes stay a cookie session's.
		// The one other key it writes with is a phone writer's, whose registration carries its own proof.
		if sess.Native && isUnsafeMethod(r.Method) && hdr == "" && writer == nil && r.Pattern != phoneWriterPattern {
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Verified device proof required", "code": "verified_device_required"})
			return
		}
		if s.hosted() && isUnsafeMethod(r.Method) && r.Pattern != enrollWebPattern {
			if !authState.UserInOrg || !authState.KeyringEnrolled {
				s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Calendar enrollment required", "code": "enrollment_required"})
				return
			}
		}
		r = withSessionUser(r, user, sess)
		if writer != nil {
			by, ok := s.verifyPhoneWrite(w, r, writer, phoneHdr, authState)
			if ok {
				h(w, r.WithContext(context.WithValue(r.Context(), phoneWriteKey{}, by)))
			}
			return
		}
		protectIdentity := s.hosted() && (r.Pattern == "POST /api/e2ee/v1/accounts/me/reset" || r.Pattern == "PUT /api/e2ee/v1/accounts/me/slots/{slotId}")
		if hdr == "" {
			if requireDevice {
				s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Verified device proof required", "code": "verified_device_required"})
				return
			}
			// Of the pages only one from before the update leaves it out here, and some show this text to the person.
			if s.hosted() && isUnsafeMethod(r.Method) && !hostedProofless[r.Pattern] {
				s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Calendar was updated. Reload the page", "code": "verified_device_required"})
				return
			}
			h(w, r)
			return
		}
		// A native session signs only with its own device (C-1b): none before the phone enrolls.
		if sess.Native && sess.DeviceID == "" {
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "This session has no device yet", "code": "device_binding_required"})
			return
		}
		device, status, code, msg := s.verifyDeviceProof(r, org, user.ID, sess, hdr, authState)
		if status != 0 {
			s.writeJSON(w, status, map[string]string{"error": msg, "code": code})
			return
		}
		if sess.Native && device.id != sess.DeviceID {
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Proof from another device", "code": "proof_device_mismatch"})
			return
		}
		if device.kind == contentkey.ClientWebKeyring && (protectIdentity ||
			r.Pattern == "PUT /api/e2ee/v1/accounts/me/previous-keys/{version}" ||
			(r.Pattern == "POST /api/e2ee/v1/accounts/me/chains/{kind}" && r.PathValue("kind") != "pins")) {
			s.forbidWebSigner(w)
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), e2eeDeviceKey{}, device)))
	}
}

func (s *Server) checkHostedEnrollment(w http.ResponseWriter, r *http.Request, user *store.User) bool {
	enrolled, err := s.store.E2EE().HasKeyringEnrollment(r.Context(), store.OrgOf(user), user.ID)
	if err != nil {
		s.writeUnavailable(w, err)
		return false
	}
	if !enrolled {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Calendar enrollment required", "code": "enrollment_required"})
	}
	return enrolled
}

func (s *Server) forbidWebSigner(w http.ResponseWriter) {
	s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "This action requires a verified client", "code": "web_keyring_forbidden"})
}

// verifyDeviceProof checks hdr against the whole request. st is the account's state with the proof's device as
// the one looked up.
func (s *Server) verifyDeviceProof(r *http.Request, org store.OrgID, userID string, sess *store.Session, hdr string, st store.AccountAuthState) (device verifiedProofDevice, status int, code, msg string) {
	ctx := r.Context()
	if len(hdr) > dpopMaxHeader {
		return verifiedProofDevice{}, http.StatusUnauthorized, "bad_device_proof", "Device proof too large"
	}
	raw, err := base64.RawURLEncoding.DecodeString(hdr)
	if err != nil {
		return verifiedProofDevice{}, http.StatusUnauthorized, "bad_device_proof", "Invalid device proof encoding"
	}
	var proof DeviceProof
	if err := json.Unmarshal(raw, &proof); err != nil || proof.DeviceID == "" || len(proof.Nonce) < 16 || len(proof.Nonce) > 128 || len(proof.Sig) == 0 {
		return verifiedProofDevice{}, http.StatusUnauthorized, "bad_device_proof", "Malformed device proof"
	}
	// The proof has room for one value of each, and a handler reads only the first.
	if len(r.Header.Values("If-Match")) > 1 || len(r.Header.Values("If-None-Match")) > 1 {
		return verifiedProofDevice{}, http.StatusUnauthorized, "bad_device_proof", "More than one precondition of a kind"
	}
	now := time.Now().UTC()
	ts := time.Unix(proof.TS, 0).UTC()
	if math.Abs(now.Sub(ts).Seconds()) > dpopSkew.Seconds() {
		return verifiedProofDevice{}, http.StatusUnauthorized, "bad_device_proof", "Expired device proof"
	}
	// EE9(1): check pre-commit revoked_devices BEFORE verifying or committing anything else.
	if !st.OrgActive || !st.UserInOrg {
		return verifiedProofDevice{}, http.StatusServiceUnavailable, "unavailable", "Try again in a moment"
	}
	if st.DeviceRevoked {
		return verifiedProofDevice{}, http.StatusForbidden, "device_revoked", "Device has been revoked"
	}
	acct, err := s.verifiedAccountChainsWithHeads(ctx, org, userID, st.BundleSeq, st.BundleHash, st.DeviceSeq, st.DeviceHash)
	if err != nil {
		return verifiedProofDevice{}, http.StatusServiceUnavailable, "unavailable", "Try again in a moment"
	}
	if acct == nil || acct.pubKeys[proof.DeviceID] == nil {
		return verifiedProofDevice{}, http.StatusForbidden, "device_revoked", "Device is not active"
	}
	// A web-keyring device and any device on a native session sign over the derived binding
	// that the session or the native exchange handed out (webProofBinding); other sessions sign
	// over the raw session hash.
	binding := sess.TokenHash
	webKeyring := acct.devices.Devices[proof.DeviceID].Kind == contentkey.ClientWebKeyring
	if webKeyring && (!s.hosted() || string(org) == s.config.Tenancy.StaffOrg) {
		return verifiedProofDevice{}, http.StatusForbidden, "web_keyring_forbidden", "Calendar keyring unavailable"
	}
	if webKeyring || sess.Native {
		binding, err = s.webProofBinding(sess.TokenHash)
		if err != nil {
			return verifiedProofDevice{}, http.StatusServiceUnavailable, "unavailable", "Try again in a moment"
		}
	}
	body, status, code, msg := signedBody(r)
	if status != 0 {
		return verifiedProofDevice{}, status, code, msg
	}
	signed := contentkey.DeviceRequest{
		Org: string(org), Account: userID, Device: proof.DeviceID, Binding: binding, Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
		IfMatch: r.Header.Get("If-Match"), IfNoneMatch: r.Header.Get("If-None-Match"),
		Body: sha256.Sum256(body), TS: proof.TS, Nonce: proof.Nonce,
	}
	if err := acct.pubKeys[proof.DeviceID].Verify(contentkey.DeviceProofLabel, signed.Message(), proof.Sig); err != nil {
		// Refused either way: a page that was open during the update only hears what helps.
		if acct.pubKeys[proof.DeviceID].Verify(contentkey.FormerDeviceProofLabel, signed.FormerMessage(), proof.Sig) == nil {
			return verifiedProofDevice{}, http.StatusUnauthorized, "reload_required", "Calendar was updated. Reload the page"
		}
		return verifiedProofDevice{}, http.StatusUnauthorized, "bad_device_proof", "Invalid device proof signature"
	}
	// Replay guard on (userID, deviceID, nonce) after signature check so invalid junk cannot
	// fill the replay table.
	replayKey := "dpop:" + userID + ":" + proof.DeviceID + ":" + proof.Nonce
	if err := s.e2eeReplay.Check(replayKey, ts); err != nil {
		if errors.Is(err, syncauth.ErrReplay) {
			return verifiedProofDevice{}, http.StatusUnauthorized, "bad_device_proof", "Replayed device proof"
		}
		return verifiedProofDevice{}, http.StatusServiceUnavailable, "unavailable", "Try again in a moment"
	}
	return verifiedProofDevice{id: proof.DeviceID, kind: acct.devices.Devices[proof.DeviceID].Kind}, 0, "", ""
}

// loadChainRecords decodes all stored records of a chain in org, failing closed with
// errChainTooLong rather than returning a truncated prefix if the chain exceeds maxChainLoad.
const (
	maxChainLoad      = 4096
	e2eeChainCacheMax = 16384
)

var errChainTooLong = errors.New("api: e2ee chain exceeds maxChainLoad")

type e2eeChainHead struct {
	seq  uint64
	hash [32]byte
}

func makeChainHead(seq uint64, hash []byte) (e2eeChainHead, bool) {
	if seq == 0 {
		return e2eeChainHead{}, true
	}
	if len(hash) != 32 {
		return e2eeChainHead{}, false
	}
	var h [32]byte
	copy(h[:], hash)
	return e2eeChainHead{seq: seq, hash: h}, true
}

type acctChainKey struct {
	org    store.OrgID
	userID string
}

type cachedAcctChains struct {
	bundle  e2eeChainHead
	device  e2eeChainHead
	bundles *contentkey.BundleChain
	devices *contentkey.DeviceChain
	pubKeys map[string]*hybridsig.PublicKey
}

type cachedOrgRoot struct {
	root    e2eeChainHead
	signers map[string][2]e2eeChainHead
	admins  map[string]bool
}

type acctLRUItem struct {
	key acctChainKey
	val *cachedAcctChains
}

type orgRootLRUItem struct {
	org store.OrgID
	val *cachedOrgRoot
}

type e2eeChainCache struct {
	mu                   sync.Mutex
	maxEntries           int // defaults to e2eeChainCacheMax when <= 0
	accounts             map[acctChainKey]*list.Element
	acctOrder            list.List
	orgRoots             map[store.OrgID]*list.Element
	orgRootOrder         list.List
	acctVerifications    atomic.Int64
	orgRootVerifications atomic.Int64
}

func (c *e2eeChainCache) capLimit() int {
	if c.maxEntries > 0 {
		return c.maxEntries
	}
	return e2eeChainCacheMax
}

func (c *e2eeChainCache) getAccount(k acctChainKey, bHead, dHead e2eeChainHead) *cachedAcctChains {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem := c.accounts[k]
	if elem == nil {
		return nil
	}
	item := elem.Value.(*acctLRUItem)
	if item.val.bundle == bHead && item.val.device == dHead {
		c.acctOrder.MoveToFront(elem)
		return item.val
	}
	return nil
}

func (c *e2eeChainCache) putAccount(k acctChainKey, e *cachedAcctChains) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.accounts == nil {
		c.accounts = make(map[acctChainKey]*list.Element)
	}
	if elem, ok := c.accounts[k]; ok {
		elem.Value.(*acctLRUItem).val = e
		c.acctOrder.MoveToFront(elem)
		return
	}
	if len(c.accounts) >= c.capLimit() {
		if oldest := c.acctOrder.Back(); oldest != nil {
			c.acctOrder.Remove(oldest)
			delete(c.accounts, oldest.Value.(*acctLRUItem).key)
		}
	}
	c.accounts[k] = c.acctOrder.PushFront(&acctLRUItem{key: k, val: e})
}

func (c *e2eeChainCache) getOrgRoot(org store.OrgID, rHead e2eeChainHead) *cachedOrgRoot {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem := c.orgRoots[org]
	if elem == nil {
		return nil
	}
	item := elem.Value.(*orgRootLRUItem)
	if item.val.root == rHead {
		c.orgRootOrder.MoveToFront(elem)
		return item.val
	}
	return nil
}

func (c *e2eeChainCache) putOrgRoot(org store.OrgID, e *cachedOrgRoot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.orgRoots == nil {
		c.orgRoots = make(map[store.OrgID]*list.Element)
	}
	if elem, ok := c.orgRoots[org]; ok {
		elem.Value.(*orgRootLRUItem).val = e
		c.orgRootOrder.MoveToFront(elem)
		return
	}
	if len(c.orgRoots) >= c.capLimit() {
		if oldest := c.orgRootOrder.Back(); oldest != nil {
			c.orgRootOrder.Remove(oldest)
			delete(c.orgRoots, oldest.Value.(*orgRootLRUItem).org)
		}
	}
	c.orgRoots[org] = c.orgRootOrder.PushFront(&orgRootLRUItem{org: org, val: e})
}

func (c *e2eeChainCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accounts = nil
	c.acctOrder.Init()
	c.orgRoots = nil
	c.orgRootOrder.Init()
}

func (s *Server) chainLoadCap() int {
	if s.e2eeMaxChainLoad > 0 {
		return s.e2eeMaxChainLoad
	}
	return maxChainLoad
}

func (s *Server) loadChainRecords(ctx context.Context, org store.OrgID, kind, scopeID string) ([]contentkey.Record, e2eeChainHead, error) {
	capN := s.chainLoadCap()
	var out []contentkey.Record
	var head e2eeChainHead
	var after uint64
	for {
		// Fetch remaining budget + 1 (capped at E2EEMaxPageSize) to detect overflow without
		// overshooting or silently returning a stale prefix.
		rem := capN - len(out) + 1
		if rem > store.E2EEMaxPageSize {
			rem = store.E2EEMaxPageSize
		}
		batch, err := s.store.E2EE().ListChainRecords(ctx, org, kind, scopeID, after, rem)
		if err != nil {
			return nil, e2eeChainHead{}, err
		}
		if len(batch) == 0 {
			return out, head, nil
		}
		for _, r := range batch {
			if len(out) >= capN {
				return nil, e2eeChainHead{}, errChainTooLong
			}
			rec, err := contentkey.DecodeRecord(r.Record)
			if err != nil {
				return nil, e2eeChainHead{}, err
			}
			out = append(out, rec)
			after = r.Seq
			head.seq = r.Seq
			if len(r.Hash) == 32 {
				copy(head.hash[:], r.Hash)
			} else {
				head.hash = rec.Hash()
			}
		}
		if len(batch) < rem {
			return out, head, nil
		}
	}
}

// verifiedAccountChains returns the verified bundle and device chains for userID in org,
// serving from s.e2eeChains when both DB chain heads match the cached head hashes.
func (s *Server) verifiedAccountChains(ctx context.Context, org store.OrgID, userID string) (*cachedAcctChains, error) {
	st, err := s.store.E2EE().AccountAuthState(ctx, org, userID, "")
	if err != nil {
		return nil, err
	}
	if !st.OrgActive || !st.UserInOrg {
		return nil, nil
	}
	return s.verifiedAccountChainsWithHeads(ctx, org, userID, st.BundleSeq, st.BundleHash, st.DeviceSeq, st.DeviceHash)
}

func (s *Server) verifiedAccountChainsWithHeads(ctx context.Context, org store.OrgID, userID string, bSeq uint64, bHash []byte, dSeq uint64, dHash []byte) (*cachedAcctChains, error) {
	if bSeq == 0 && dSeq == 0 {
		return nil, nil
	}
	bh, bOK := makeChainHead(bSeq, bHash)
	dh, dOK := makeChainHead(dSeq, dHash)
	key := acctChainKey{org: org, userID: userID}
	if bOK && dOK {
		if hit := s.e2eeChains.getAccount(key, bh, dh); hit != nil {
			return hit, nil
		}
	}
	bundles, loadedB, err := s.loadChainRecords(ctx, org, "bundle", userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	devs, loadedD, err := s.loadChainRecords(ctx, org, "device", userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if len(bundles) == 0 && len(devs) == 0 {
		return nil, nil
	}
	s.e2eeChains.acctVerifications.Add(1)
	bc := contentkey.VerifyBundles(string(org), userID, bundles)
	dc := contentkey.VerifyDeviceChain(string(org), userID, bc.Identities, devs)
	var pubKeys map[string]*hybridsig.PublicKey
	if dc != nil && len(dc.Heads) == 1 && len(dc.Devices) > 0 {
		pubKeys = make(map[string]*hybridsig.PublicKey, len(dc.Devices))
		for id, d := range dc.Devices {
			if pub, perr := hybridsig.ParsePublicKey(d.Signing); perr == nil {
				pubKeys[id] = pub
			}
		}
	}
	entry := &cachedAcctChains{
		bundle:  loadedB,
		device:  loadedD,
		bundles: bc,
		devices: dc,
		pubKeys: pubKeys,
	}
	s.e2eeChains.putAccount(key, entry)
	return entry, nil
}

// activeDeviceKey resolves deviceID's hybridsig public key from the account's verified bundle and
// device chains, returning ok=false if the device was never added, was revoked, or is in a fork.
func (s *Server) activeDeviceKey(ctx context.Context, org store.OrgID, userID, deviceID string) (*hybridsig.PublicKey, bool, error) {
	acct, err := s.verifiedAccountChains(ctx, org, userID)
	if err != nil || acct == nil || acct.pubKeys == nil {
		return nil, false, err
	}
	pub, ok := acct.pubKeys[deviceID]
	return pub, ok, nil
}

// activeDevices returns the set of currently active (non-revoked, non-forked) device IDs on
// userID's verified device chain, excluding any device already recorded in revoked_devices.
func (s *Server) activeDevices(ctx context.Context, org store.OrgID, userID string) (map[string]bool, error) {
	acct, err := s.verifiedAccountChains(ctx, org, userID)
	if err != nil || acct == nil || acct.devices == nil || len(acct.devices.Heads) != 1 || len(acct.devices.Devices) == 0 {
		return nil, err
	}
	out := make(map[string]bool, len(acct.devices.Devices))
	for id := range acct.devices.Devices {
		rev, err := s.store.E2EE().IsDeviceRevoked(ctx, org, userID, id)
		if err != nil {
			return nil, err
		}
		if !rev {
			out[id] = true
		}
	}
	return out, nil
}

// isEnrolledAccount reports whether userID already has a bundle or device record in org.
func (s *Server) isEnrolledAccount(ctx context.Context, org store.OrgID, userID string) (bool, error) {
	bSeq, _, err := s.store.E2EE().ChainHead(ctx, org, "bundle", userID)
	if err != nil {
		return false, err
	}
	if bSeq > 0 {
		return true, nil
	}
	dSeq, _, err := s.store.E2EE().ChainHead(ctx, org, "device", userID)
	if err != nil {
		return false, err
	}
	return dSeq > 0, nil
}

// orgSigningAuthority resolves a verified, session-bound Org Admin claim. The
// KyIdentity claim contract owns its implementation. With no source wired,
// customer members can use Calendar but cannot exercise Org Admin authority.
type orgSigningAuthority interface {
	HasOrgAdminClaim(ctx context.Context, org store.OrgID, userID, sessionID string) (bool, error)
}

func (s *Server) isOrgAdmin(ctx context.Context, org store.OrgID, caller *store.User) (bool, error) {
	if store.OrgOf(caller) != org {
		return false, nil
	}
	if s.hosted() {
		session := sessionOf(ctx)
		if s.orgSigning == nil || session == nil || session.ExportOnly || session.UserID != caller.ID || caller.Role != "user" || string(org) == s.config.Tenancy.StaffOrg {
			return false, nil
		}
		ok, err := s.orgSigning.HasOrgAdminClaim(ctx, org, caller.ID, session.TokenHash)
		if !ok || err != nil {
			return false, err
		}
	}
	rSeq, rHash, err := s.store.E2EE().ChainHead(ctx, org, "org-root", string(org))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if rSeq == 0 {
		// Genesis requires the role assigned for this deployment.
		return s.hosted() || caller.Role == "admin", nil
	}
	if rh, ok := makeChainHead(rSeq, rHash); ok {
		if hit := s.e2eeChains.getOrgRoot(org, rh); hit != nil {
			allMatch := true
			for acct, want := range hit.signers {
				bSeq, bHash, berr := s.store.E2EE().ChainHead(ctx, org, "bundle", acct)
				if berr != nil && !errors.Is(berr, store.ErrNotFound) {
					return false, berr
				}
				dSeq, dHash, derr := s.store.E2EE().ChainHead(ctx, org, "device", acct)
				if derr != nil && !errors.Is(derr, store.ErrNotFound) {
					return false, derr
				}
				bh, bOK := makeChainHead(bSeq, bHash)
				dh, dOK := makeChainHead(dSeq, dHash)
				if !bOK || !dOK || bh != want[0] || dh != want[1] {
					allMatch = false
					break
				}
			}
			if allMatch {
				return hit.admins[caller.ID], nil
			}
		}
	}
	recs, loadedRoot, err := s.loadChainRecords(ctx, org, "org-root", string(org))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if len(recs) == 0 {
		return s.hosted() || caller.Role == "admin", nil
	}
	// Build minimal Directory for every signer account referenced in org-root records.
	dir := contentkey.Directory{}
	signerHeads := map[string][2]e2eeChainHead{}
	for _, r := range recs {
		for _, sig := range r.Sigs {
			acct := sig.Signer.ID
			if acct == "" {
				continue
			}
			if _, seen := signerHeads[acct]; seen {
				continue
			}
			ac, err := s.verifiedAccountChains(ctx, org, acct)
			if err != nil {
				return false, err
			}
			if ac == nil {
				signerHeads[acct] = [2]e2eeChainHead{}
				continue
			}
			signerHeads[acct] = [2]e2eeChainHead{ac.bundle, ac.device}
			dir[acct] = &contentkey.Account{Bundles: ac.bundles, Devices: ac.devices}
		}
	}
	s.e2eeChains.orgRootVerifications.Add(1)
	root := contentkey.VerifyOrgRoot(string(org), dir, nil, recs)
	admins := map[string]bool{}
	if root != nil && root.AuthChain != nil {
		if st, ok := root.State(); ok {
			for id := range st {
				admins[id] = true
			}
		}
	}
	s.e2eeChains.putOrgRoot(org, &cachedOrgRoot{
		root:    loadedRoot,
		signers: signerHeads,
		admins:  admins,
	})
	return admins[caller.ID], nil
}

// resolveE2EECalendarRole resolves caller's role on calendarID within org, verifying org match
// across both group grants and direct account grants (P4 / CE5).
func (s *Server) resolveE2EECalendarRole(ctx context.Context, org store.OrgID, caller *store.User, calendarID string) (*store.Calendar, access.Role, error) {
	cal, err := s.store.Calendars().GetCalendarByID(ctx, calendarID)
	if err != nil {
		return nil, access.None, err
	}
	if cal.OrgID != org {
		return nil, access.None, store.ErrNotFound
	}
	if caller.Role == "admin" {
		return cal, access.None, nil
	}
	if cal.OwnerKind == "user" && cal.OwnerID == caller.ID {
		return cal, access.Owner, nil
	}
	grants, err := s.store.Calendars().UserGrants(ctx, caller.ID)
	if err != nil {
		return nil, access.None, err
	}
	acctGrants, err := s.store.E2EE().UserAccountGrants(ctx, org, caller.ID)
	if err != nil {
		return nil, access.None, err
	}
	return cal, access.ResolveE2EE(caller, cal, grants, acctGrants), nil
}

// writerCheck is user's right to write to cal, for the store to decide again inside the write: a body
// can take its time to arrive, and cal is from before it. An owner is asked too: an erasure hands
// their calendar over.
func writerCheck(user *store.User, cal *store.Calendar, may func(*store.Calendar, access.Role) bool) *store.WriterCheck {
	return &store.WriterCheck{UserID: user.ID, CalendarID: cal.ID, Allow: func(ownerKind, ownerID string, grants []store.CalendarGrant, accounts []store.CalendarAccountGrant) error {
		stored := *cal
		stored.OwnerKind, stored.OwnerID = ownerKind, ownerID
		now := access.ResolveE2EE(user, &stored, grants, accounts)
		switch {
		case !now.CanRead():
			return store.ErrNotFound
		case !may(&stored, now):
			return store.ErrForbidden
		}
		return nil
	}}
}

func decodeE2EEJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if isXMLContentType(r.Header.Get("Content-Type")) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnsupportedMediaType)
		_, _ = w.Write([]byte(`{"error":"XML bodies are not accepted","code":"xml_refused"}`))
		return false
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, e2eeMaxBody+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"Invalid JSON body","code":"bad_body"}`))
		return false
	}
	return true
}

func parsePageLimit(r *http.Request) int {
	q := r.URL.Query().Get("limit")
	if q == "" {
		return store.E2EEMaxPageSize
	}
	n, err := strconv.Atoi(q)
	if err != nil || n <= 0 {
		return store.E2EEMaxPageSize
	}
	if n > store.E2EEMaxPageSize {
		return store.E2EEMaxPageSize
	}
	return n
}

func parseUint64Query(r *http.Request, key string) (uint64, bool) {
	q := r.URL.Query().Get(key)
	if q == "" {
		return 0, true
	}
	n, err := strconv.ParseUint(q, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}
