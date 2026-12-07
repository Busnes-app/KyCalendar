package api

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/syncauth"

	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// E2EE sync API authentication, device-bound proof (DPoP-style, EE13), pre-commit revocation
// refusal (EE9(1)), XML rejection, and org-admin standing helpers.

const (
	// HeaderDeviceProof carries the base64url-encoded JSON DPoP-style proof signed by a verified
	// device's hybridsig key (EE13).
	HeaderDeviceProof = "X-Ky-Device-Proof"

	dpopLabel     = "kycalendar/e2ee/v2/dpop"
	dpopSkew      = 60 * time.Second
	dpopMaxHeader = 16 << 10 // hybridsig ML-DSA-65 + Ed25519 signature is ~3.4 KiB raw, ~5 KiB base64
	e2eeMaxBody   = 2 << 20  // 2 MiB JSON cap (1 MiB sealed object base64-encoded fits cleanly)
)

type e2eeDeviceKey struct{}

func e2eeDeviceID(ctx context.Context) string {
	id, _ := ctx.Value(e2eeDeviceKey{}).(string)
	return id
}

// DeviceProof is the JSON payload carried in X-Ky-Device-Proof (base64url raw).
type DeviceProof struct {
	DeviceID string `json:"device_id"`
	TS       int64  `json:"ts"`
	Nonce    string `json:"nonce"`
	Sig      []byte `json:"sig"`
}

func bindProofFields(fs ...[]byte) []byte {
	var out []byte
	for _, f := range fs {
		n := uint32(len(f))
		out = binary.BigEndian.AppendUint32(out, n)
		out = append(out, f...)
	}
	return out
}

// DeviceProofMessage is the canonical bytes signed by a verified device's hybridsig key under
// label "kycalendar/e2ee/v2/dpop" for X-Ky-Device-Proof (EE13).
func DeviceProofMessage(orgID, userID, deviceID, method, path, sessionTokenHash string, ts int64, nonce string) []byte {
	return bindProofFields(
		[]byte(orgID), []byte(userID), []byte(deviceID),
		[]byte(method), []byte(path), []byte(sessionTokenHash),
		[]byte(strconv.FormatInt(ts, 10)), []byte(nonce),
	)
}

func isXMLContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	return ct == "application/xml" || ct == "text/xml" || strings.HasSuffix(ct, "+xml")
}

// requireE2EE authenticates the session, checks active org + served KY_CELLS, rejects XML bodies
// (EE13), and validates X-Ky-Device-Proof when present (refusing revoked devices immediately,
// EE9(1)). If requireDevice is true, requests without a valid verified-device proof are refused
// with 403 verified_device_required (P2 L1507-1510).
func (s *Server) requireE2EE(requireDevice bool, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if isXMLContentType(r.Header.Get("Content-Type")) {
			s.writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "XML bodies are not accepted", "code": "xml_refused"})
			return
		}
		user, sess := s.authenticate(w, r)
		if user == nil {
			return
		}
		org := store.OrgOf(user)
		ok, err := s.store.OrgServes(r.Context(), org)
		if err != nil {
			s.writeUnavailable(w, err)
			return
		}
		if !ok {
			s.writeError(w, http.StatusForbidden, "Organization is not served here")
			return
		}
		r = withSessionUser(r, user, sess)
		hdr := strings.TrimSpace(r.Header.Get(HeaderDeviceProof))
		if hdr == "" {
			if requireDevice {
				s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Verified device proof required", "code": "verified_device_required"})
				return
			}
			h(w, r)
			return
		}
		devID, status, code, msg := s.verifyDeviceProof(r.Context(), org, user.ID, sess.TokenHash, r.Method, r.URL.Path, hdr)
		if status != 0 {
			s.writeJSON(w, status, map[string]string{"error": msg, "code": code})
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), e2eeDeviceKey{}, devID)))
	}
}

func (s *Server) verifyDeviceProof(ctx context.Context, org store.OrgID, userID, sessHash, method, path, hdr string) (devID string, status int, code, msg string) {
	if len(hdr) > dpopMaxHeader {
		return "", http.StatusUnauthorized, "bad_device_proof", "Device proof too large"
	}
	raw, err := base64.RawURLEncoding.DecodeString(hdr)
	if err != nil {
		return "", http.StatusUnauthorized, "bad_device_proof", "Invalid device proof encoding"
	}
	var proof DeviceProof
	if err := json.Unmarshal(raw, &proof); err != nil || proof.DeviceID == "" || len(proof.Nonce) < 16 || len(proof.Nonce) > 128 || len(proof.Sig) == 0 {
		return "", http.StatusUnauthorized, "bad_device_proof", "Malformed device proof"
	}
	now := time.Now().UTC()
	ts := time.Unix(proof.TS, 0).UTC()
	if math.Abs(now.Sub(ts).Seconds()) > dpopSkew.Seconds() {
		return "", http.StatusUnauthorized, "bad_device_proof", "Expired device proof"
	}
	// EE9(1): check pre-commit revoked_devices BEFORE verifying or committing anything else.
	revoked, err := s.store.E2EE().IsDeviceRevoked(ctx, org, userID, proof.DeviceID)
	if err != nil {
		return "", http.StatusServiceUnavailable, "unavailable", "Try again in a moment"
	}
	if revoked {
		return "", http.StatusForbidden, "device_revoked", "Device has been revoked"
	}
	pub, ok, err := s.activeDeviceKey(ctx, org, userID, proof.DeviceID)
	if err != nil {
		return "", http.StatusServiceUnavailable, "unavailable", "Try again in a moment"
	}
	if !ok {
		return "", http.StatusForbidden, "device_revoked", "Device is not active"
	}
	msgBytes := DeviceProofMessage(string(org), userID, proof.DeviceID, method, path, sessHash, proof.TS, proof.Nonce)
	if err := pub.Verify(dpopLabel, msgBytes, proof.Sig); err != nil {
		return "", http.StatusUnauthorized, "bad_device_proof", "Invalid device proof signature"
	}
	// Replay guard on (userID, deviceID, nonce) after signature check so invalid junk cannot
	// fill the replay table.
	replayKey := "dpop:" + userID + ":" + proof.DeviceID + ":" + proof.Nonce
	if err := s.e2eeReplay.Check(replayKey, ts); err != nil {
		if errors.Is(err, syncauth.ErrReplay) {
			return "", http.StatusUnauthorized, "bad_device_proof", "Replayed device proof"
		}
		return "", http.StatusServiceUnavailable, "unavailable", "Try again in a moment"
	}
	return proof.DeviceID, 0, "", ""
}

// loadChainRecords decodes all stored records of a chain in org (bounded by maxChainLoad).
const maxChainLoad = 4096

func (s *Server) loadChainRecords(ctx context.Context, org store.OrgID, kind, scopeID string) ([]contentkey.Record, error) {
	var out []contentkey.Record
	var after uint64
	for len(out) < maxChainLoad {
		batch, err := s.store.E2EE().ListChainRecords(ctx, org, kind, scopeID, after, store.E2EEMaxPageSize)
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		for _, r := range batch {
			rec, err := contentkey.DecodeRecord(r.Record)
			if err != nil {
				return nil, err
			}
			out = append(out, rec)
			after = r.Seq
		}
		if len(batch) < store.E2EEMaxPageSize {
			break
		}
	}
	return out, nil
}

// activeDeviceKey resolves deviceID's hybridsig public key from the account's verified bundle and
// device chains, returning ok=false if the device was never added, was revoked, or is in a fork.
func (s *Server) activeDeviceKey(ctx context.Context, org store.OrgID, userID, deviceID string) (*hybridsig.PublicKey, bool, error) {
	bundles, err := s.loadChainRecords(ctx, org, "bundle", userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	devs, err := s.loadChainRecords(ctx, org, "device", userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if len(bundles) == 0 || len(devs) == 0 {
		return nil, false, nil
	}
	bc := contentkey.VerifyBundles(string(org), userID, bundles)
	dc := contentkey.VerifyDeviceChain(string(org), userID, bc.Identities, devs)
	if dc == nil || len(dc.Heads) != 1 || dc.Devices == nil {
		return nil, false, nil
	}
	d, ok := dc.Devices[deviceID]
	if !ok {
		return nil, false, nil
	}
	pub, err := hybridsig.ParsePublicKey(d.Signing)
	return pub, err == nil, nil
}

// activeDevices returns the set of currently active (non-revoked, non-forked) device IDs on
// userID's verified device chain, excluding any device already recorded in revoked_devices.
func (s *Server) activeDevices(ctx context.Context, org store.OrgID, userID string) (map[string]bool, error) {
	bundles, err := s.loadChainRecords(ctx, org, "bundle", userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	devs, err := s.loadChainRecords(ctx, org, "device", userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if len(bundles) == 0 || len(devs) == 0 {
		return nil, nil
	}
	bc := contentkey.VerifyBundles(string(org), userID, bundles)
	dc := contentkey.VerifyDeviceChain(string(org), userID, bc.Identities, devs)
	if dc == nil || len(dc.Heads) != 1 || len(dc.Devices) == 0 {
		return nil, nil
	}
	out := make(map[string]bool, len(dc.Devices))
	for id := range dc.Devices {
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
	b, err := s.store.E2EE().ListChainRecords(ctx, org, "bundle", userID, 0, 1)
	if err != nil {
		return false, err
	}
	if len(b) > 0 {
		return true, nil
	}
	d, err := s.store.E2EE().ListChainRecords(ctx, org, "device", userID, 0, 1)
	if err != nil {
		return false, err
	}
	return len(d) > 0, nil
}

// isOrgAdmin reports whether caller is an admin of org for E2EE cutoff reads (EE13, EE22):
// either listed as an active admin in org's verified org-root chain, or (in single-tenant mode)
// holding user.Role == "admin". Never grants access to another org or to personal calendars.
func (s *Server) isOrgAdmin(ctx context.Context, org store.OrgID, caller *store.User) (bool, error) {
	if store.OrgOf(caller) != org {
		return false, nil
	}
	recs, err := s.loadChainRecords(ctx, org, "org-root", string(org))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if len(recs) > 0 {
		// Build minimal Directory for every signer account referenced in org-root records.
		dir := contentkey.Directory{}
		seen := map[string]bool{}
		for _, r := range recs {
			for _, sig := range r.Sigs {
				acct := sig.Signer.ID
				if acct == "" || seen[acct] {
					continue
				}
				seen[acct] = true
				bRecs, err := s.loadChainRecords(ctx, org, "bundle", acct)
				if err != nil {
					if errors.Is(err, store.ErrNotFound) {
						continue
					}
					return false, err
				}
				dRecs, err := s.loadChainRecords(ctx, org, "device", acct)
				if err != nil {
					if errors.Is(err, store.ErrNotFound) {
						continue
					}
					return false, err
				}
				bc := contentkey.VerifyBundles(string(org), acct, bRecs)
				dc := contentkey.VerifyDeviceChain(string(org), acct, bc.Identities, dRecs)
				dir[acct] = &contentkey.Account{Bundles: bc, Devices: dc}
			}
		}
		root := contentkey.VerifyOrgRoot(string(org), dir, nil, recs)
		if root != nil && root.AuthChain != nil {
			if st, ok := root.State(); ok {
				_, isAdm := st[caller.ID]
				return isAdm, nil
			}
		}
		return false, nil
	}
	// Before an org-root exists, only administrators (Role == "admin") hold admin status in
	// both single-tenant and multi-tenant modes (EE22).
	return caller.Role == "admin", nil
}

// resolveE2EECalendarRole resolves caller's role on calendarID within org, verifying org match.
func (s *Server) resolveE2EECalendarRole(ctx context.Context, org store.OrgID, caller *store.User, calendarID string) (*store.Calendar, access.Role, error) {
	cal, err := s.store.Calendars().GetCalendarByID(ctx, calendarID)
	if err != nil {
		return nil, access.None, err
	}
	if cal.OrgID != org {
		return nil, access.None, store.ErrNotFound
	}
	grants, err := s.store.Calendars().UserGrants(ctx, caller.ID)
	if err != nil {
		return nil, access.None, err
	}
	return cal, access.Resolve(caller, cal, grants), nil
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
