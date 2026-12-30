package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"

	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// E2EE v2 chain, slot, previous-key, wrap, pending-share, identity-reset and org-admin cutoff
// handlers (EE9(1), EE13, EE18, EE21, EE22).

type e2eeChainRecordView struct {
	Seq               uint64    `json:"seq"`
	Hash              []byte    `json:"hash"`
	Record            []byte    `json:"record"`
	Sealed            []byte    `json:"sealed,omitempty"`
	AccountKeyVersion uint64    `json:"account_key_version,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
}

func chainRecordViews(recs []store.ChainRecord) []e2eeChainRecordView {
	out := make([]e2eeChainRecordView, len(recs))
	for i, r := range recs {
		out[i] = e2eeChainRecordView{
			Seq:               r.Seq,
			Hash:              r.Hash,
			Record:            r.Record,
			Sealed:            r.Sealed,
			AccountKeyVersion: r.AccountKeyVersion,
			CreatedAt:         r.CreatedAt,
		}
	}
	return out
}

type e2eePinsUpdateBody struct {
	Record            []byte `json:"record"`
	Sealed            []byte `json:"sealed"`
	AccountKeyVersion uint64 `json:"account_key_version"`
}

type e2eeKeyVersionBody struct {
	Version   uint64 `json:"version"`
	PublicKey []byte `json:"public_key"`
}

type e2eeWrapBody struct {
	CalendarID    string `json:"calendar_id,omitempty"`
	GroupID       string `json:"group_id,omitempty"`
	Version       uint64 `json:"version"`
	UserID        string `json:"user_id,omitempty"`
	WrappedSeed   []byte `json:"wrapped_seed"`
	WrapperID     string `json:"wrapper_id,omitempty"`
	WrapperDevice string `json:"wrapper_device,omitempty"`
	WrapRecord    []byte `json:"wrap_record"`
	Former        bool   `json:"former,omitempty"`
}

type e2eeSlotBody struct {
	SlotID            string     `json:"slot_id"`
	Kind              string     `json:"kind"`
	Wrapped           []byte     `json:"wrapped"`
	Params            string     `json:"params,omitempty"`
	PublicKey         []byte     `json:"public_key,omitempty"`
	AccountWrap       []byte     `json:"account_wrap,omitempty"`
	AccountKeyVersion uint64     `json:"account_key_version,omitempty"`
	AccountWrapRecord []byte     `json:"account_wrap_record,omitempty"`
	CreatedAt         *time.Time `json:"created_at,omitempty"`
	LastUsedAt        *time.Time `json:"last_used_at,omitempty"`
}

type e2eePreviousKeyBody struct {
	KeyVersion uint64 `json:"key_version"`
	SealedSeed []byte `json:"sealed_seed"`
	Record     []byte `json:"record"`
}

type e2eeAppendChainRequest struct {
	Record             []byte               `json:"record"`
	Sealed             []byte               `json:"sealed,omitempty"`
	AccountKeyVersion  uint64               `json:"account_key_version,omitempty"`
	PinsUpdate         *e2eePinsUpdateBody  `json:"pins_update,omitempty"`
	AccountKey         *e2eeKeyVersionBody  `json:"account_key,omitempty"`
	CalendarKey        *e2eeKeyVersionBody  `json:"calendar_key,omitempty"`
	SealedMetadata     []byte               `json:"sealed_metadata,omitempty"`
	GroupKey           *e2eeKeyVersionBody  `json:"group_key,omitempty"`
	CalendarWraps      []e2eeWrapBody       `json:"calendar_wraps,omitempty"`
	CalendarGroupWraps []e2eeWrapBody       `json:"calendar_group_wraps,omitempty"`
	GroupWraps         []e2eeWrapBody       `json:"group_wraps,omitempty"`
	SlotUpserts        []e2eeSlotBody       `json:"slot_upserts,omitempty"`
	PreviousKey        *e2eePreviousKeyBody `json:"previous_key,omitempty"`
	MarkCalendarRotate bool                 `json:"mark_calendar_rotate,omitempty"`
	MarkGroupRotate    bool                 `json:"mark_group_rotate,omitempty"`
}

func (s *Server) decodeChainAppend(w http.ResponseWriter, r *http.Request, body *e2eeAppendChainRequest, approvalOnly bool) bool {
	if !decodeE2EEJSON(w, r, body) {
		return false
	}
	// Org Admin authority alone cannot write content keys.
	if s.hosted() && approvalOnly &&
		(body.CalendarKey != nil || body.GroupKey != nil || len(body.CalendarWraps)+len(body.CalendarGroupWraps)+len(body.GroupWraps) > 0 ||
			body.MarkCalendarRotate || body.MarkGroupRotate || len(body.Sealed)+len(body.SealedMetadata) > 0 || body.AccountKeyVersion != 0) {
		s.writeError(w, http.StatusForbidden, "Unexpected content in approval")
		return false
	}
	if proofDevice(r.Context()).kind == contentkey.ClientWebKeyring && (body.AccountKey != nil || len(body.SlotUpserts) != 0 || body.PreviousKey != nil) {
		s.forbidWebSigner(w)
		return false
	}
	return true
}

func buildAppendRequest(kind, scopeID, userID, deviceID string, b e2eeAppendChainRequest) store.AppendChainRequest {
	req := store.AppendChainRequest{
		ChainKind:          kind,
		ScopeID:            scopeID,
		Record:             b.Record,
		Sealed:             b.Sealed,
		AccountKeyVersion:  b.AccountKeyVersion,
		SealedMetadata:     b.SealedMetadata,
		MarkCalendarRotate: b.MarkCalendarRotate,
		MarkGroupRotate:    b.MarkGroupRotate,
		ActorUserID:        userID,
		ActorDeviceID:      deviceID,
	}
	if b.PinsUpdate != nil {
		req.PinsUpdate = &store.E2EEPinsUpdate{
			UserID:            userID,
			Record:            b.PinsUpdate.Record,
			Sealed:            b.PinsUpdate.Sealed,
			AccountKeyVersion: b.PinsUpdate.AccountKeyVersion,
		}
	}
	if b.AccountKey != nil {
		req.AccountKey = &store.E2EEKeyVersion{ScopeID: userID, Version: b.AccountKey.Version, PublicKey: b.AccountKey.PublicKey}
	}
	if b.CalendarKey != nil {
		req.CalendarKey = &store.E2EEKeyVersion{ScopeID: scopeID, Version: b.CalendarKey.Version, PublicKey: b.CalendarKey.PublicKey}
	}
	if b.GroupKey != nil {
		req.GroupKey = &store.E2EEKeyVersion{ScopeID: scopeID, Version: b.GroupKey.Version, PublicKey: b.GroupKey.PublicKey}
	}
	for _, w := range b.CalendarWraps {
		cid := w.CalendarID
		if cid == "" {
			cid = scopeID
		}
		req.CalendarWraps = append(req.CalendarWraps, store.E2EECalendarWrap{
			CalendarID: cid, Version: w.Version, UserID: w.UserID,
			WrappedSeed: w.WrappedSeed, WrapperID: userID, WrapperDevice: deviceID,
			WrapRecord: w.WrapRecord, Former: w.Former,
		})
	}
	for _, w := range b.CalendarGroupWraps {
		cid := w.CalendarID
		if cid == "" {
			cid = scopeID
		}
		req.CalendarGroupWraps = append(req.CalendarGroupWraps, store.E2EECalendarGroupWrap{
			CalendarID: cid, Version: w.Version, GroupID: w.GroupID,
			WrappedSeed: w.WrappedSeed, WrapperID: userID, WrapperDevice: deviceID,
			WrapRecord: w.WrapRecord, Former: w.Former,
		})
	}
	for _, w := range b.GroupWraps {
		gid := w.GroupID
		if gid == "" {
			gid = scopeID
		}
		req.GroupWraps = append(req.GroupWraps, store.E2EEGroupWrap{
			GroupID: gid, Version: w.Version, UserID: w.UserID,
			WrappedSeed: w.WrappedSeed, WrapperID: userID, WrapperDevice: deviceID,
			WrapRecord: w.WrapRecord, Former: w.Former,
		})
	}
	for _, sl := range b.SlotUpserts {
		req.SlotUpserts = append(req.SlotUpserts, store.E2EEKeySlot{
			UserID: userID, SlotID: sl.SlotID, Kind: sl.Kind, Wrapped: sl.Wrapped,
			Params: sl.Params, PublicKey: sl.PublicKey, AccountWrap: sl.AccountWrap,
			AccountKeyVersion: sl.AccountKeyVersion, AccountWrapRecord: sl.AccountWrapRecord,
		})
	}
	if b.PreviousKey != nil {
		req.PreviousKey = &store.E2EEPreviousKey{
			UserID: userID, KeyVersion: b.PreviousKey.KeyVersion,
			SealedSeed: b.PreviousKey.SealedSeed, Record: b.PreviousKey.Record,
		}
	}
	return req
}

func (s *Server) handleE2EEGetAccountChain(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	targetID := r.PathValue("userId")
	if targetID == "me" {
		targetID = caller.ID
	}
	kind := r.PathValue("kind")
	switch kind {
	case "bundle", "device":
		// Any active member in the same org may fetch another member's public bundle or device chain.
		if _, err := s.store.Org(org).GetUser(r.Context(), targetID); err != nil {
			s.writeE2EEStoreError(w, err)
			return
		}
	case "slot", "pins":
		// Slot descriptors and the sealed pin store are own-account only (EE13).
		if targetID != caller.ID {
			s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found", "code": "not_found"})
			return
		}
	default:
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Unknown chain kind", "code": "not_found"})
		return
	}
	after, ok := parseUint64Query(r, "after")
	if !ok {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid after sequence", "code": "bad_query"})
		return
	}
	recs, err := s.store.E2EE().ListChainRecords(r.Context(), org, kind, targetID, after, parsePageLimit(r))
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"records": chainRecordViews(recs)})
}

// handleE2EEAccountLookup resolves one address to the account a sharer fetches bundles for.
// It names only an active member of the caller's org; the client still checks the bundle's
// signed email and the contact's safety number before sealing anything to it.
func (s *Server) handleE2EEAccountLookup(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	email := r.URL.Query().Get("email")
	if email == "" || validEmail(email) != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid email", "code": "bad_query"})
		return
	}
	if !s.allowAccountAttempt(r.Context(), "e2ee-lookup:"+caller.ID, 60, time.Minute) {
		s.writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Too many lookups; wait a minute", "code": "rate_limited"})
		return
	}
	org := store.OrgOf(caller)
	u, err := s.store.Users().CalendarUser(r.Context(), org, email)
	if err == nil && store.OrgOf(u) != org {
		err = store.ErrNotFound
	}
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"user_id": u.ID})
}

func (s *Server) handleE2EEAppendAccountChain(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	kind := r.PathValue("kind")
	switch kind {
	case "bundle", "device", "slot", "pins":
	default:
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Unknown chain kind", "code": "not_found"})
		return
	}
	// Once the account is enrolled (has a bundle record), appending to any account chain
	// (bundle, device, slot, pins) requires a verified device proof (P2 L1507-1510). Before
	// bundle #1 commits, initial enrollment posts device #1, slot #1, pins #1, and bundle #1
	// signed by the enrollment identity key (EE18).
	bundles, err := s.store.E2EE().ListChainRecords(r.Context(), org, "bundle", caller.ID, 0, 1)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	devID := e2eeDeviceID(r.Context())
	if len(bundles) > 0 && devID == "" {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Verified device proof required", "code": "verified_device_required"})
		return
	}
	if devID == "" {
		// Pre-enrollment (no bundle yet): allow initial sequence #1 of device/pins/bundle, and
		// initial enrollment slots (device + recovery + optional passkey, up to 3) before bundle #1
		// commits and binds the slot head hash (EE18).
		maxPre := 1
		if kind == "slot" {
			maxPre = 3
		}
		existingKind, kerr := s.store.E2EE().ListChainRecords(r.Context(), org, kind, caller.ID, 0, maxPre)
		if kerr != nil {
			s.writeUnavailable(w, kerr)
			return
		}
		if len(existingKind) >= maxPre {
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Verified device proof required", "code": "verified_device_required"})
			return
		}
	}
	var body e2eeAppendChainRequest
	if !s.decodeChainAppend(w, r, &body, false) {
		return
	}
	if len(body.Record) == 0 {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "record is required", "code": "bad_body"})
		return
	}
	// EE9(1) / P2 L1580-1581: when a verified device submits a validly signed device revoke,
	// record the target device in revoked_devices BEFORE attempting the cutoff CAS commit so
	// that even if the commit fails with 409 cutoff_stale, the revoked device's session is
	// refused immediately on its very next request.
	var dropped []string
	if kind == "device" && devID != "" {
		rec, derr := contentkey.DecodeRecord(body.Record)
		if derr != nil || rec.Type != contentkey.TypeDevice || rec.Scope != string(org) || string(rec.Field("account ID")) != caller.ID {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid device chain record", "code": "invalid_parts"})
			return
		}
		if endsKey(rec) {
			signerPub, active, aerr := s.activeDeviceKey(r.Context(), org, caller.ID, devID)
			if aerr != nil {
				s.writeUnavailable(w, aerr)
				return
			}
			if !active {
				s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Device is not active", "code": "device_revoked"})
				return
			}
			verr := rec.Verify(func(ref contentkey.SignerRef) (*hybridsig.PublicKey, error) {
				if ref.Kind == contentkey.SignerDevice && ref.ID == caller.ID && ref.Version == devID {
					return signerPub, nil
				}
				return nil, contentkey.ErrSignature
			})
			if verr != nil {
				s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Device revoke signature invalid", "code": "bad_signature"})
				return
			}
		}
		// A re-anchor can leave a device out without naming it in a revoke. Those inferred drops
		// are recorded with the append, in its transaction: only a named revoke is recorded
		// before the commit (EE9(1)), so a refused re-anchor revokes nothing.
		if dropped, err = s.devicesDroppedBy(r.Context(), org, caller.ID, nil, [][]byte{body.Record}, nil); err != nil {
			s.writeE2EEStoreError(w, err)
			return
		}
		if targetDev := string(rec.Field("device ID")); endsKey(rec) && targetDev != "" {
			if merr := s.store.E2EE().MarkDeviceRevoked(r.Context(), org, caller.ID, targetDev); merr != nil {
				s.writeE2EEStoreError(w, merr)
				return
			}
		}
	}
	if rec, derr := contentkey.DecodeRecord(body.Record); kind == "slot" && derr == nil && endsKey(rec) {
		if _, err := s.devicesDroppedBy(r.Context(), org, caller.ID, nil, nil, [][]byte{body.Record}); err != nil {
			s.writeE2EEStoreError(w, err)
			return
		}
	}
	req := buildAppendRequest(kind, caller.ID, caller.ID, devID, body)
	req.RevokedDevices = dropped
	if err := s.store.E2EE().AppendChainRecord(r.Context(), org, req); err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	if kind == "bundle" {
		// A new inbox key: KyPost seals what arrives by mail to it from now on (EE23).
		h := sha256.Sum256(body.Record)
		s.notifyEnrolled(caller, h[:])
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{"status": "appended"})
}

type e2eeIdentityResetRequest struct {
	BundleRecord  []byte               `json:"bundle_record"`
	DeviceRecords [][]byte             `json:"device_records,omitempty"`
	SlotRecords   [][]byte             `json:"slot_records,omitempty"`
	RevokedIDs    []string             `json:"revoked_ids,omitempty"`
	AccountKey    *e2eeKeyVersionBody  `json:"account_key,omitempty"`
	SlotUpserts   []e2eeSlotBody       `json:"slot_upserts,omitempty"`
	PreviousKey   *e2eePreviousKeyBody `json:"previous_key,omitempty"`
	PinsUpdate    *e2eePinsUpdateBody  `json:"pins_update,omitempty"`
}

func (s *Server) handleE2EEIdentityReset(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	// P2 L1500-1510 / EE18: while the account still has an active verified device, an identity
	// reset requires a verified device proof (403 verified_device_required). The proof-less
	// reset path is only for device-less recovery when no active verified device remains.
	active, err := s.activeDevices(r.Context(), org, caller.ID)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	if len(active) > 0 && e2eeDeviceID(r.Context()) == "" {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Verified device proof required while an active device exists", "code": "verified_device_required"})
		return
	}
	var body e2eeIdentityResetRequest
	if !decodeE2EEJSON(w, r, &body) {
		return
	}
	if len(body.BundleRecord) == 0 {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bundle_record is required", "code": "bad_body"})
		return
	}
	rec, err := contentkey.DecodeRecord(body.BundleRecord)
	if err != nil || rec.Type != contentkey.TypeBundle || rec.Scope != string(org) || string(rec.Field("account ID")) != caller.ID {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid bundle record", "code": "invalid_parts"})
		return
	}
	// Verify the reset bundle is signed by its own declared new identity public key.
	newIDPub, err := hybridsig.ParsePublicKey(rec.Field("identity public key"))
	if err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid identity public key", "code": "invalid_parts"})
		return
	}
	idVer := string(rec.Field("identity key version"))
	if err := rec.Verify(func(ref contentkey.SignerRef) (*hybridsig.PublicKey, error) {
		if ref.Kind == contentkey.SignerIdentity && ref.ID == caller.ID && ref.Version == idVer {
			return newIDPub, nil
		}
		return nil, contentkey.ErrSignature
	}); err != nil {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Reset bundle signature invalid", "code": "bad_signature"})
		return
	}
	// Bind RevokedIDs strictly to device IDs actually revoked by the signed DeviceRecords in this
	// reset batch so an arbitrary unauthenticated ID list can never mark live devices revoked.
	revokedByRecords := map[string]bool{}
	for _, rawDev := range body.DeviceRecords {
		drec, derr := contentkey.DecodeRecord(rawDev)
		if derr != nil || drec.Type != contentkey.TypeDevice || drec.Scope != string(org) || string(drec.Field("account ID")) != caller.ID {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid device record in reset", "code": "invalid_parts"})
			return
		}
		if verr := drec.Verify(func(ref contentkey.SignerRef) (*hybridsig.PublicKey, error) {
			if ref.Kind == contentkey.SignerIdentity && ref.ID == caller.ID && ref.Version == idVer {
				return newIDPub, nil
			}
			return nil, contentkey.ErrSignature
		}); verr != nil {
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Device record signature invalid in reset", "code": "bad_signature"})
			return
		}
		if string(drec.Field("action")) == "revoke" {
			if did := string(drec.Field("device ID")); did != "" {
				revokedByRecords[did] = true
			}
		}
	}
	for _, rid := range body.RevokedIDs {
		if rid == "" || !revokedByRecords[rid] {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "revoked_ids must match signed revoke records in device_records", "code": "invalid_parts"})
			return
		}
	}
	// Every device the reset leaves inactive is recorded in the reset's own transaction, whether
	// or not the client listed it: an explicit revoke record or one a re-anchor leaves out.
	dropped, err := s.devicesDroppedBy(r.Context(), org, caller.ID, [][]byte{body.BundleRecord}, body.DeviceRecords, body.SlotRecords)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	for _, id := range dropped {
		revokedByRecords[id] = true
	}
	revokedIDs := make([]string, 0, len(revokedByRecords))
	for id := range revokedByRecords {
		revokedIDs = append(revokedIDs, id)
	}
	slices.Sort(revokedIDs)
	req := store.IdentityResetRequest{
		BundleRecord:  body.BundleRecord,
		DeviceRecords: body.DeviceRecords,
		SlotRecords:   body.SlotRecords,
		RevokedIDs:    revokedIDs,
	}
	if body.AccountKey != nil {
		req.AccountKey = &store.E2EEKeyVersion{ScopeID: caller.ID, Version: body.AccountKey.Version, PublicKey: body.AccountKey.PublicKey}
	}
	for _, sl := range body.SlotUpserts {
		req.SlotUpserts = append(req.SlotUpserts, store.E2EEKeySlot{
			UserID: caller.ID, SlotID: sl.SlotID, Kind: sl.Kind, Wrapped: sl.Wrapped,
			Params: sl.Params, PublicKey: sl.PublicKey, AccountWrap: sl.AccountWrap,
			AccountKeyVersion: sl.AccountKeyVersion, AccountWrapRecord: sl.AccountWrapRecord,
		})
	}
	if body.PreviousKey != nil {
		req.PreviousKey = &store.E2EEPreviousKey{
			UserID: caller.ID, KeyVersion: body.PreviousKey.KeyVersion,
			SealedSeed: body.PreviousKey.SealedSeed, Record: body.PreviousKey.Record,
		}
	}
	if body.PinsUpdate != nil {
		req.PinsUpdate = &store.E2EEPinsUpdate{
			UserID: caller.ID, Record: body.PinsUpdate.Record,
			Sealed: body.PinsUpdate.Sealed, AccountKeyVersion: body.PinsUpdate.AccountKeyVersion,
		}
	}
	if err := s.store.E2EE().CommitIdentityReset(r.Context(), org, caller.ID, req); err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	if caller.Role == "user" {
		// A new inbox key, as after a new bundle record.
		h := sha256.Sum256(body.BundleRecord)
		s.notifyEnrolled(caller, h[:])
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{"status": "reset_committed"})
}

func (s *Server) handleE2EEListSlots(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	slots, err := s.store.E2EE().ListAccountKeySlots(r.Context(), org, caller.ID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	out := make([]e2eeSlotBody, len(slots))
	for i, sl := range slots {
		ct := sl.CreatedAt
		out[i] = e2eeSlotBody{
			SlotID:            sl.SlotID,
			Kind:              sl.Kind,
			Wrapped:           sl.Wrapped,
			Params:            sl.Params,
			PublicKey:         sl.PublicKey,
			AccountWrap:       sl.AccountWrap,
			AccountKeyVersion: sl.AccountKeyVersion,
			AccountWrapRecord: sl.AccountWrapRecord,
			CreatedAt:         &ct,
			LastUsedAt:        sl.LastUsedAt,
		}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"slots": out})
}

func (s *Server) handleE2EEUpsertSlot(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	slotID := strings.TrimSpace(r.PathValue("slotId"))
	if slotID == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "slotId is required", "code": "bad_body"})
		return
	}
	var body e2eeSlotBody
	if !decodeE2EEJSON(w, r, &body) {
		return
	}
	// EE2: hosted mode never creates a passphrase slot.
	if body.Kind != "passkey" && body.Kind != "recovery" && body.Kind != "device" {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Unsupported slot kind", "code": "invalid_slot_kind"})
		return
	}
	slot := store.E2EEKeySlot{
		UserID:            caller.ID,
		SlotID:            slotID,
		Kind:              body.Kind,
		Wrapped:           body.Wrapped,
		Params:            body.Params,
		PublicKey:         body.PublicKey,
		AccountWrap:       body.AccountWrap,
		AccountKeyVersion: body.AccountKeyVersion,
		AccountWrapRecord: body.AccountWrapRecord,
	}
	devID := e2eeDeviceID(r.Context())
	if devID == "" {
		// Once enrolled, an unverified session may ONLY insert a brand-new passkey slot (EE2,
		// EE18); updating any existing slot or writing recovery/device slots requires a verified
		// device proof.
		bundles, berr := s.store.E2EE().ListChainRecords(r.Context(), org, "bundle", caller.ID, 0, 1)
		if berr != nil {
			s.writeUnavailable(w, berr)
			return
		}
		if len(bundles) > 0 {
			if body.Kind != "passkey" {
				s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Verified device proof required for non-passkey slot", "code": "verified_device_required"})
				return
			}
			err := s.store.E2EE().CreateAccountKeySlot(r.Context(), org, slot)
			if err != nil {
				if errors.Is(err, store.ErrAlreadyExists) {
					s.writeJSON(w, http.StatusConflict, map[string]string{"error": "Slot already exists; verified device proof required to update", "code": "slot_exists"})
					return
				}
				s.writeE2EEStoreError(w, err)
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"slot_id": slotID, "kind": body.Kind})
			return
		}
	}
	if err := s.store.E2EE().UpsertAccountKeySlot(r.Context(), org, slot); err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"slot_id": slotID, "kind": body.Kind})
}

func (s *Server) handleE2EEListPreviousKeys(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	pks, err := s.store.E2EE().ListAccountPreviousKeys(r.Context(), org, caller.ID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	out := make([]e2eePreviousKeyBody, len(pks))
	for i, pk := range pks {
		out[i] = e2eePreviousKeyBody{KeyVersion: pk.KeyVersion, SealedSeed: pk.SealedSeed, Record: pk.Record}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"previous_keys": out})
}

func (s *Server) handleE2EEPutPreviousKey(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	ver, err := strconv.ParseUint(r.PathValue("version"), 10, 64)
	if err != nil || ver == 0 {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid key version", "code": "bad_body"})
		return
	}
	var body e2eePreviousKeyBody
	if !decodeE2EEJSON(w, r, &body) {
		return
	}
	pk := store.E2EEPreviousKey{
		UserID:     caller.ID,
		KeyVersion: ver,
		SealedSeed: body.SealedSeed,
		Record:     body.Record,
	}
	if err := s.store.E2EE().PutAccountPreviousKey(r.Context(), org, pk); err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"key_version": ver})
}

func (s *Server) handleE2EEListWraps(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	// Admins never receive wraps, private keys, or decryptable content (EE13, EE22).
	if caller.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot read wraps")
		return
	}
	org := store.OrgOf(caller)
	includeFormer := r.URL.Query().Get("include_former_handover") == "1" || r.URL.Query().Get("include_former_handover") == "true"
	wraps, err := s.store.E2EE().ListAccountWraps(r.Context(), org, caller.ID, includeFormer)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	calWraps := make([]e2eeWrapBody, len(wraps.Calendar))
	for i, cw := range wraps.Calendar {
		calWraps[i] = e2eeWrapBody{
			CalendarID: cw.CalendarID, Version: cw.Version, UserID: cw.UserID,
			WrappedSeed: cw.WrappedSeed, WrapperID: cw.WrapperID, WrapperDevice: cw.WrapperDevice,
			WrapRecord: cw.WrapRecord, Former: cw.Former,
		}
	}
	grpWraps := make([]e2eeWrapBody, len(wraps.Group))
	for i, gw := range wraps.Group {
		grpWraps[i] = e2eeWrapBody{
			GroupID: gw.GroupID, Version: gw.Version, UserID: gw.UserID,
			WrappedSeed: gw.WrappedSeed, WrapperID: gw.WrapperID, WrapperDevice: gw.WrapperDevice,
			WrapRecord: gw.WrapRecord, Former: gw.Former,
		}
	}
	cgWraps := make([]e2eeWrapBody, len(wraps.CalendarGroup))
	for i, cgw := range wraps.CalendarGroup {
		cgWraps[i] = e2eeWrapBody{
			CalendarID: cgw.CalendarID, GroupID: cgw.GroupID, Version: cgw.Version,
			WrappedSeed: cgw.WrappedSeed, WrapperID: cgw.WrapperID, WrapperDevice: cgw.WrapperDevice,
			WrapRecord: cgw.WrapRecord, Former: cgw.Former,
		}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"calendar_wraps":       calWraps,
		"group_wraps":          grpWraps,
		"calendar_group_wraps": cgWraps,
	})
}

type e2eePendingShareView struct {
	CalendarID string    `json:"calendar_id,omitempty"`
	GroupID    string    `json:"group_id,omitempty"`
	UserID     string    `json:"user_id,omitempty"`
	Version    uint64    `json:"version"`
	QueuedAt   time.Time `json:"queued_at"`
}

func pendingShareViews(in []store.E2EEPendingShare) []e2eePendingShareView {
	out := make([]e2eePendingShareView, len(in))
	for i, p := range in {
		out[i] = e2eePendingShareView{
			CalendarID: p.CalendarID, GroupID: p.GroupID, UserID: p.UserID,
			Version: p.Version, QueuedAt: p.QueuedAt,
		}
	}
	return out
}

func (s *Server) handleE2EEListPendingShares(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	if caller.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	org := store.OrgOf(caller)
	pending, err := s.store.E2EE().ListPendingShares(r.Context(), org, caller.ID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"calendar_account": pendingShareViews(pending.CalendarAccount),
		"group_member":     pendingShareViews(pending.GroupMember),
		"calendar_group":   pendingShareViews(pending.CalendarGroup),
	})
}

func (s *Server) handleE2EEGetOrgRoot(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	after, ok := parseUint64Query(r, "after")
	if !ok {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid after sequence", "code": "bad_query"})
		return
	}
	recs, err := s.store.E2EE().ListChainRecords(r.Context(), org, "org-root", string(org), after, parsePageLimit(r))
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"records": chainRecordViews(recs)})
}

func (s *Server) handleE2EEAppendOrgRoot(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	isAdmin, err := s.isOrgAdmin(r.Context(), org, caller)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	// Before an org-root exists, only an authorized Org Admin may create genesis
	// naming themselves (EE22). Once org-root exists, only verified org-root admins may append.
	existing, err := s.store.E2EE().ListChainRecords(r.Context(), org, "org-root", string(org), 0, 1)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	if len(existing) != 0 && proofDevice(r.Context()).kind == contentkey.ClientWebKeyring {
		s.forbidWebSigner(w)
		return
	}
	if len(existing) == 0 && (!isAdmin || (!s.hosted() && caller.Role != "admin")) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Administrator role required for org-root genesis", "code": "forbidden"})
		return
	}
	if len(existing) > 0 && !isAdmin {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Organization administrator required", "code": "forbidden"})
		return
	}
	var body e2eeAppendChainRequest
	if !s.decodeChainAppend(w, r, &body, true) {
		return
	}
	if len(body.Record) == 0 {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "record is required", "code": "bad_body"})
		return
	}
	if len(existing) == 0 {
		rec, derr := contentkey.DecodeRecord(body.Record)
		if derr != nil || rec.Type != contentkey.TypeOrgRoot || string(rec.Field("action")) != "genesis" {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "First org-root record must be genesis", "code": "invalid_parts"})
			return
		}
		if s.hosted() {
			ac, err := s.verifiedAccountChains(r.Context(), org, caller.ID)
			if err != nil {
				s.writeUnavailable(w, err)
				return
			}
			if ac == nil || rec.Scope != string(org) || len(rec.Sigs) != 1 || rec.Sigs[0].Signer.Version != e2eeDeviceID(r.Context()) {
				s.forbidWebSigner(w)
				return
			}
			dir := contentkey.Directory{caller.ID: {Bundles: ac.bundles, Devices: ac.devices}}
			root := contentkey.VerifyOrgRoot(string(org), dir, nil, []contentkey.Record{rec})
			if _, accepted := root.Accepted[rec.Hash()]; !accepted {
				s.forbidWebSigner(w)
				return
			}
		}
		if string(rec.Field("admin account ID")) != caller.ID {
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Org-root genesis must name the acting administrator", "code": "forbidden"})
			return
		}
	}
	req := buildAppendRequest("org-root", string(org), caller.ID, e2eeDeviceID(r.Context()), body)
	if err := s.store.E2EE().AppendChainRecord(r.Context(), org, req); err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{"status": "appended"})
}

// handleE2EEOrgAdminChains returns the non-personal calendar IDs and group IDs in the org whose
// grant, roster and public key-version chains an org admin may fetch for cutoff signing (EE13,
// round 11 Gemini L1, narrowed round 14). Personal calendars, wraps and objects are never listed.
func (s *Server) handleE2EEOrgAdminChains(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	isAdmin, err := s.isOrgAdmin(r.Context(), org, caller)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	if !isAdmin {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Organization administrator required", "code": "forbidden"})
		return
	}
	cals, err := s.store.E2EE().ListOrgNonPersonalCalendars(r.Context(), org)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	grps, err := s.store.E2EE().ListOrgGroups(r.Context(), org)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	pgCount, err := s.store.E2EE().CountPersonalGroupGrants(r.Context(), org)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	calIDs := make([]string, len(cals))
	for i, c := range cals {
		calIDs[i] = c.ID
	}
	grpIDs := make([]string, len(grps))
	for i, g := range grps {
		grpIDs[i] = g.ID
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"calendar_ids":                calIDs,
		"group_ids":                   grpIDs,
		"personal_group_grants_count": pgCount,
	})
}

func (s *Server) handleE2EEGetCalendarChain(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	calID := r.PathValue("id")
	kind := r.PathValue("kind")
	if kind != "calendar" && kind != "grant" {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Unknown chain kind", "code": "not_found"})
		return
	}
	cal, role, err := s.resolveE2EECalendarRole(r.Context(), org, caller, calID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	allowed := role.CanRead()
	if !allowed {
		// EE6: a former-group holder on a holderless non-personal calendar may read its chains
		// to verify and execute handover.
		former, ferr := s.isFormerHandoverHolder(r.Context(), org, cal, caller.ID)
		if ferr != nil {
			s.writeUnavailable(w, ferr)
			return
		}
		if former {
			allowed = true
		}
	}
	if !allowed {
		// EE13 (round 11 Gemini L1, narrowed round 14): an org admin may fetch the grant chain
		// and public key-version chain of non-personal calendars in their org, NEVER personal
		// calendars (which would reveal a member's personal sharing graph).
		isAdmin, aerr := s.isOrgAdmin(r.Context(), org, caller)
		if aerr != nil {
			s.writeUnavailable(w, aerr)
			return
		}
		if isAdmin {
			personal, perr := s.store.E2EE().IsPersonalCalendar(r.Context(), org, cal.ID)
			if perr != nil {
				s.writeE2EEStoreError(w, perr)
				return
			}
			allowed = !personal
		}
	}
	if !allowed {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found", "code": "not_found"})
		return
	}
	after, ok := parseUint64Query(r, "after")
	if !ok {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid after sequence", "code": "bad_query"})
		return
	}
	recs, err := s.store.E2EE().ListChainRecords(r.Context(), org, kind, cal.ID, after, parsePageLimit(r))
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"records": chainRecordViews(recs)})
}

func (s *Server) handleE2EEAppendCalendarChain(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	calID := r.PathValue("id")
	kind := r.PathValue("kind")
	if kind != "calendar" && kind != "grant" {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Unknown chain kind", "code": "not_found"})
		return
	}
	cal, role, err := s.resolveE2EECalendarRole(r.Context(), org, caller, calID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	allowed := false
	formerOnly := false
	approvalOnly := false
	if kind == "calendar" {
		// Key-version chain writes require everyday write authority (editor/manager/owner),
		// or EE6 former-group handover standing on a holderless non-personal calendar (never admin).
		if role.CanWrite() {
			allowed = true
		} else if caller.Role != "admin" {
			former, ferr := s.isFormerHandoverHolder(r.Context(), org, cal, caller.ID)
			if ferr != nil {
				s.writeUnavailable(w, ferr)
				return
			}
			if former {
				allowed = true
				formerOnly = true
			}
		}
	} else {
		// Grant chain writes: calendar owner/manager/editor, former-group handover holder on a
		// holderless non-personal calendar (EE6), or org admin on a non-personal calendar.
		if role.CanWrite() {
			allowed = true
		} else {
			if caller.Role != "admin" {
				former, ferr := s.isFormerHandoverHolder(r.Context(), org, cal, caller.ID)
				if ferr != nil {
					s.writeUnavailable(w, ferr)
					return
				}
				if former {
					allowed = true
				}
			}
			if !allowed {
				isAdmin, aerr := s.isOrgAdmin(r.Context(), org, caller)
				if aerr != nil {
					s.writeUnavailable(w, aerr)
					return
				}
				if isAdmin {
					personal, perr := s.store.E2EE().IsPersonalCalendar(r.Context(), org, cal.ID)
					if perr != nil {
						s.writeE2EEStoreError(w, perr)
						return
					}
					allowed = !personal
					approvalOnly = allowed
				}
			}
		}
	}
	if !allowed {
		if role.CanRead() {
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Insufficient calendar authority", "code": "forbidden"})
		} else {
			s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found", "code": "not_found"})
		}
		return
	}
	var body e2eeAppendChainRequest
	if !s.decodeChainAppend(w, r, &body, approvalOnly) {
		return
	}
	if len(body.Record) == 0 {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "record is required", "code": "bad_body"})
		return
	}
	rec, err := contentkey.DecodeRecord(body.Record)
	if err != nil || rec.Scope != string(org) {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid chain record", "code": "invalid_parts"})
		return
	}
	devID := e2eeDeviceID(r.Context())
	sigOK, err := s.verifyRecordSignedByDevice(r.Context(), org, caller.ID, devID, rec)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	if !sigOK {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Record signature invalid", "code": "bad_signature"})
		return
	}
	req := buildAppendRequest(kind, cal.ID, caller.ID, devID, body)
	if role.CanWrite() { // else a former holder or an administrator, whom no grant decides
		req.Writer = writerCheck(caller, cal, role, func(c *store.Calendar, r access.Role) bool {
			return r.CanWrite() && (len(body.SealedMetadata) == 0 || access.CanSealName(c, r))
		})
	}
	if kind == "grant" {
		if rec.Type != contentkey.TypeGrant || string(rec.Field("calendar ID")) != cal.ID {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid grant record", "code": "invalid_parts"})
			return
		}
		if s.refuseNewShare(w, r, caller, cal, rec) {
			return
		}
		accepted, narrowed, verr := s.verifyCandidateGrantAppend(r.Context(), org, cal, rec)
		if verr != nil {
			s.writeUnavailable(w, verr)
			return
		}
		if !accepted {
			s.auditE2EERefusal(r, caller.ID, "e2ee.grant_refused", cal.ID, "grant chain verification refused")
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Grant record refused by chain verification", "code": "grant_refused"})
			return
		}
		req.Narrowed = narrowed
	} else {
		if rec.Type != contentkey.TypeChain || string(rec.Field("scope")) != "calendar" || string(rec.Field("scope ID")) != cal.ID {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid calendar key chain record", "code": "invalid_parts"})
			return
		}
		if formerOnly && string(rec.Field("reason")) != "handover" {
			s.auditE2EERefusal(r, caller.ID, "e2ee.share_refused", cal.ID, "former holder may only submit handover")
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Former holder may only submit handover", "code": "share_refused"})
			return
		}
		if len(body.SealedMetadata) != 0 && !access.CanSealName(cal, role) { // as PUT …/metadata
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Insufficient calendar authority", "code": "forbidden"})
			return
		}
		w1OK, werr := s.verifyWrapsSignedByDevice(r.Context(), org, caller.ID, devID, body.CalendarWraps)
		if werr != nil {
			s.writeUnavailable(w, werr)
			return
		}
		w2OK, werr := s.verifyWrapsSignedByDevice(r.Context(), org, caller.ID, devID, body.CalendarGroupWraps)
		if werr != nil {
			s.writeUnavailable(w, werr)
			return
		}
		if !w1OK || !w2OK {
			s.auditE2EERefusal(r, caller.ID, "e2ee.share_refused", cal.ID, "wrap record signature invalid")
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Wrap record signature invalid", "code": "bad_signature"})
			return
		}
		accepted, verr := s.verifyCandidateCalendarKeyAppend(r.Context(), org, cal, rec)
		if verr != nil {
			s.writeUnavailable(w, verr)
			return
		}
		if !accepted {
			s.auditE2EERefusal(r, caller.ID, "e2ee.share_refused", cal.ID, "calendar key chain verification refused")
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Calendar key record refused by chain verification", "code": "share_refused"})
			return
		}
	}
	if err := s.store.E2EE().AppendChainRecord(r.Context(), org, req); err != nil {
		if errors.Is(err, store.ErrShareRefused) {
			s.auditE2EERefusal(r, caller.ID, "e2ee.share_refused", cal.ID, "server wrap acceptance refused")
		}
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{"status": "appended"})
}

// canReadGroupChain checks EE13/EE21 read standing on a group's roster or public key-version chain.
// Wraps are never served here.
func (s *Server) canReadGroupChain(r *http.Request, org store.OrgID, caller *store.User, groupID, kind string) (bool, error) {
	member, err := s.isGroupMember(r.Context(), org, groupID, caller.ID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return false, err
		}
		// Group may be tombstoned (deleted_at IS NOT NULL) for EE6 handover history: check
		// whether the group exists in org at all via ChainHead before checking handover/admin standing.
		if _, _, herr := s.store.E2EE().ChainHead(r.Context(), org, kind, groupID); herr != nil {
			return false, herr
		}
		member = false
	}
	if member {
		return true, nil
	}
	isAdmin, err := s.isOrgAdmin(r.Context(), org, caller)
	if err != nil {
		return false, err
	}
	if isAdmin {
		return true, nil
	}
	if caller.Role != "admin" {
		former, ferr := s.isFormerHandoverGroupMember(r.Context(), org, groupID, caller.ID)
		if ferr != nil {
			return false, ferr
		}
		if former {
			return true, nil
		}
		// EE13/EE21: a calendar's manager, editor or personal owner is served a group's roster
		// and public key-version chains when verifying/granting/rotating a shared calendar.
		grants, err := s.store.Calendars().UserGrants(r.Context(), caller.ID)
		if err != nil {
			return false, err
		}
		for _, g := range grants {
			if role, ok := access.ParseRole(g.Role); ok && role.CanWrite() {
				return true, nil
			}
		}
		acctGrants, err := s.store.E2EE().UserAccountGrants(r.Context(), org, caller.ID)
		if err != nil {
			return false, err
		}
		for _, g := range acctGrants {
			if role, ok := access.ParseRole(g.Role); ok && role.CanWrite() {
				return true, nil
			}
		}
		own, err := s.store.Calendars().ListCalendarsByOwner(r.Context(), "user", caller.ID)
		if err != nil {
			return false, err
		}
		if kind == "roster" && len(own) > 0 {
			return true, nil
		}
		if kind == "group" && len(own) > 0 {
			granted, gerr := s.store.E2EE().HasPersonalCalendarGrantForGroup(r.Context(), org, caller.ID, groupID)
			if gerr != nil {
				return false, gerr
			}
			if granted {
				return true, nil
			}
		}
	}
	return false, nil
}

func (s *Server) handleE2EEGetGroupChain(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	groupID := r.PathValue("id")
	kind := r.PathValue("kind")
	if kind != "group" && kind != "roster" {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Unknown chain kind", "code": "not_found"})
		return
	}
	allowed, err := s.canReadGroupChain(r, org, caller, groupID, kind)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	if !allowed {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found", "code": "not_found"})
		return
	}
	after, ok := parseUint64Query(r, "after")
	if !ok {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid after sequence", "code": "bad_query"})
		return
	}
	recs, err := s.store.E2EE().ListChainRecords(r.Context(), org, kind, groupID, after, parsePageLimit(r))
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"records": chainRecordViews(recs)})
}

func (s *Server) handleE2EEAppendGroupChain(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	groupID := r.PathValue("id")
	kind := r.PathValue("kind")
	if kind != "group" && kind != "roster" {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Unknown chain kind", "code": "not_found"})
		return
	}
	member, err := s.isGroupMember(r.Context(), org, groupID, caller.ID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	allowed := member
	if !allowed && kind == "roster" {
		// Org admins may sign roster records (EE21, EE22), never group key-version records.
		// Non-member everyday users may never initialize standalone rosters (they must use
		// POST /calendars/{id}/bootstrap-group-grant on an empty local group under confirm).
		isAdmin, aerr := s.isOrgAdmin(r.Context(), org, caller)
		if aerr != nil {
			s.writeUnavailable(w, aerr)
			return
		}
		allowed = isAdmin
	}
	if !allowed {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Insufficient group authority", "code": "forbidden"})
		return
	}
	var body e2eeAppendChainRequest
	if !s.decodeChainAppend(w, r, &body, !member) {
		return
	}
	if len(body.Record) == 0 {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "record is required", "code": "bad_body"})
		return
	}
	rec, err := contentkey.DecodeRecord(body.Record)
	if err != nil || rec.Scope != string(org) {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid chain record", "code": "invalid_parts"})
		return
	}
	devID := e2eeDeviceID(r.Context())
	sigOK, err := s.verifyRecordSignedByDevice(r.Context(), org, caller.ID, devID, rec)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	if !sigOK {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Record signature invalid", "code": "bad_signature"})
		return
	}
	req := buildAppendRequest(kind, groupID, caller.ID, devID, body)
	if kind == "roster" {
		if rec.Type != contentkey.TypeRoster || string(rec.Field("group ID")) != groupID {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid roster record", "code": "invalid_parts"})
			return
		}
		accepted, narrowed, verr := s.verifyCandidateRosterAppend(r.Context(), org, groupID, rec)
		if verr != nil {
			s.writeUnavailable(w, verr)
			return
		}
		if !accepted {
			s.auditE2EERefusal(r, caller.ID, "e2ee.roster_refused", groupID, "roster chain verification refused")
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Roster record refused by chain verification", "code": "roster_refused"})
			return
		}
		req.Narrowed, req.SharingClosed = narrowed, s.sharingClosed()
	} else {
		if rec.Type != contentkey.TypeChain || string(rec.Field("scope")) != "group" || string(rec.Field("scope ID")) != groupID {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid group key chain record", "code": "invalid_parts"})
			return
		}
		wOK, werr := s.verifyWrapsSignedByDevice(r.Context(), org, caller.ID, devID, body.GroupWraps)
		if werr != nil {
			s.writeUnavailable(w, werr)
			return
		}
		if !wOK {
			s.auditE2EERefusal(r, caller.ID, "e2ee.share_refused", groupID, "wrap record signature invalid")
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Wrap record signature invalid", "code": "bad_signature"})
			return
		}
		accepted, verr := s.verifyCandidateGroupKeyAppend(r.Context(), org, groupID, rec)
		if verr != nil {
			s.writeUnavailable(w, verr)
			return
		}
		if !accepted {
			s.auditE2EERefusal(r, caller.ID, "e2ee.share_refused", groupID, "group key chain verification refused")
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Group key record refused by chain verification", "code": "share_refused"})
			return
		}
	}
	if err := s.store.E2EE().AppendChainRecord(r.Context(), org, req); err != nil {
		if errors.Is(err, store.ErrShareRefused) {
			s.auditE2EERefusal(r, caller.ID, "e2ee.share_refused", groupID, "server wrap acceptance refused")
		} else if errors.Is(err, store.ErrSharingClosed) {
			s.auditE2EERefusal(r, caller.ID, "e2ee.roster_refused", groupID, "sharing personal calendars is not open")
		}
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{"status": "appended"})
}

// devicesDroppedBy lists the devices that appending the given bundle and device records to
// userID's verified chains drops (contentkey.DroppedDevices). A bound native session reads until
// its device is in revoked_devices, so every drop is recorded there, not only explicit revokes
// (design §3.3, Tier 1R). Unverifiable records are left out by the verification itself, but one that ends a
// device or a slot is refused (store.ErrChainConflict); newSlots are the slot records of the same write.
func (s *Server) devicesDroppedBy(ctx context.Context, org store.OrgID, userID string, newBundles, newDevices, newSlots [][]byte) ([]string, error) {
	bundles, _, err := s.loadChainRecords(ctx, org, "bundle", userID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	devs, _, err := s.loadChainRecords(ctx, org, "device", userID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	nb, err := decodeRecords(newBundles)
	if err != nil {
		return nil, err
	}
	nd, err := decodeRecords(newDevices)
	if err != nil {
		return nil, err
	}
	verify := func(bs, ds []contentkey.Record) *contentkey.DeviceChain {
		return contentkey.VerifyDeviceChain(string(org), userID, contentkey.VerifyBundles(string(org), userID, bs).Identities, ds)
	}
	before, after := verify(bundles, devs), verify(slices.Concat(bundles, nb), slices.Concat(devs, nd))
	if !removalsAccepted(nd, after.Accepted) {
		return nil, store.ErrChainConflict
	}
	ns, err := decodeRecords(newSlots)
	if err != nil {
		return nil, store.ErrChainConflict // what the store answers to one
	}
	if slices.ContainsFunc(ns, endsKey) { // the whole slot chain is read and verified only for these
		slots, _, err := s.loadChainRecords(ctx, org, "slot", userID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		ids := contentkey.VerifyBundles(string(org), userID, slices.Concat(bundles, nb)).Identities
		if !removalsAccepted(ns, contentkey.VerifySlotChain(string(org), userID, ids, after, slices.Concat(slots, ns)).Accepted) {
			return nil, store.ErrChainConflict
		}
	}
	return contentkey.DroppedDevices(before, after), nil
}

// endsKey reports whether r revokes a device or removes a slot.
func endsKey(r contentkey.Record) bool {
	return r.Type == contentkey.TypeDevice && string(r.Field("action")) == "revoke" ||
		r.Type == contentkey.TypeSlot && string(r.Field("action")) == "remove"
}

// removalsAccepted reports whether every revoke and remove in recs stands on its chain, as the clients judge
// it: it names a device or slot that is there. The store keeps room for removals only, so one that takes
// nothing away must not use it.
func removalsAccepted(recs []contentkey.Record, accepted map[[32]byte]contentkey.Record) bool {
	return !slices.ContainsFunc(recs, func(r contentkey.Record) bool {
		_, ok := accepted[r.Hash()]
		return endsKey(r) && !ok
	})
}

func decodeRecords(raws [][]byte) ([]contentkey.Record, error) {
	out := make([]contentkey.Record, 0, len(raws))
	for _, raw := range raws {
		rec, err := contentkey.DecodeRecord(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}
