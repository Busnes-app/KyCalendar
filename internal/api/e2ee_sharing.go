package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"

	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// E2EE P4 (CE5) HTTP verification helpers and endpoints: candidate chain verification on append
// (VerifyRoster, VerifyGrants, VerifyKeyChain), caller device signature checks on records and
// wraps, former-group handover standing (EE6), atomic bootstrap-group-grant (EE21), and per-calendar
// sharing audit reads. Never decrypts or opens any key slot, wrap, or ciphertext.

func (s *Server) verifyRecordSignedByDevice(ctx context.Context, org store.OrgID, userID, devID string, rec contentkey.Record) (bool, error) {
	pub, active, err := s.activeDeviceKey(ctx, org, userID, devID)
	if err != nil {
		return false, err
	}
	if !active || pub == nil {
		return false, nil
	}
	err = rec.Verify(func(ref contentkey.SignerRef) (*hybridsig.PublicKey, error) {
		if ref.Kind == contentkey.SignerDevice && ref.ID == userID && ref.Version == devID {
			return pub, nil
		}
		return nil, contentkey.ErrSignature
	})
	return err == nil, nil
}

func (s *Server) verifyWrapsSignedByDevice(ctx context.Context, org store.OrgID, userID, devID string, wraps []e2eeWrapBody) (bool, error) {
	if len(wraps) == 0 {
		return true, nil
	}
	pub, active, err := s.activeDeviceKey(ctx, org, userID, devID)
	if err != nil {
		return false, err
	}
	if !active || pub == nil {
		return false, nil
	}
	lookup := func(ref contentkey.SignerRef) (*hybridsig.PublicKey, error) {
		if ref.Kind == contentkey.SignerDevice && ref.ID == userID && ref.Version == devID {
			return pub, nil
		}
		return nil, contentkey.ErrSignature
	}
	for _, w := range wraps {
		if len(w.WrapRecord) == 0 {
			return false, nil
		}
		wr, derr := contentkey.DecodeRecord(w.WrapRecord)
		if derr != nil || wr.Type != contentkey.TypeWrap {
			return false, nil
		}
		if err := wr.Verify(lookup); err != nil {
			return false, nil
		}
	}
	return true, nil
}

func readLenPrefixed(b []byte) ([]byte, []byte, bool) {
	if len(b) < 4 {
		return nil, nil, false
	}
	n := int(b[0])<<24 | int(b[1])<<16 | int(b[2])<<8 | int(b[3])
	if n < 0 || len(b)-4 < n {
		return nil, nil, false
	}
	return b[4 : 4+n], b[4+n:], true
}

func collectHolderAccountIDs(r contentkey.Record, out map[string]bool) {
	if r.Type != contentkey.TypeChain {
		return
	}
	raw := r.Field("holder list")
	if len(raw) < 4 {
		return
	}
	cntB, rest, ok := readLenPrefixed(raw)
	if !ok {
		return
	}
	cnt, err := strconv.Atoi(string(cntB))
	if err != nil || cnt < 0 {
		return
	}
	for range cnt {
		elem, next, ok := readLenPrefixed(rest)
		if !ok {
			return
		}
		rest = next
		kf, r1, ok1 := readLenPrefixed(elem)
		idf, _, ok2 := readLenPrefixed(r1)
		if ok1 && ok2 && string(kf) == "account" && len(idf) > 0 {
			out[string(idf)] = true
		}
	}
}

func collectAccountIDsFromRecords(recs []contentkey.Record, out map[string]bool) {
	for _, r := range recs {
		for _, sig := range r.Sigs {
			if sig.Signer.ID != "" {
				out[sig.Signer.ID] = true
			}
		}
		switch r.Type {
		case contentkey.TypeOrgRoot:
			if id := string(r.Field("admin account ID")); id != "" {
				out[id] = true
			}
		case contentkey.TypeRoster:
			if id := string(r.Field("member account ID")); id != "" {
				out[id] = true
			}
		case contentkey.TypeGrant:
			if string(r.Field("target kind")) == "account" {
				if id := string(r.Field("target ID")); id != "" {
					out[id] = true
				}
			}
		case contentkey.TypeChain:
			collectHolderAccountIDs(r, out)
		}
	}
}

func (s *Server) extendDirectory(ctx context.Context, org store.OrgID, dir contentkey.Directory, ids map[string]bool) error {
	for id := range ids {
		if id == "" {
			continue
		}
		if _, exists := dir[id]; exists {
			continue
		}
		ac, err := s.verifiedAccountChains(ctx, org, id)
		if err != nil {
			return err
		}
		if ac != nil {
			dir[id] = &contentkey.Account{Bundles: ac.bundles, Devices: ac.devices}
		}
	}
	return nil
}

func (s *Server) loadVerifiedOrgRoot(ctx context.Context, org store.OrgID, dir contentkey.Directory) (*contentkey.OrgRoot, error) {
	recs, _, err := s.loadChainRecords(ctx, org, "org-root", string(org))
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, nil
	}
	ids := map[string]bool{}
	collectAccountIDsFromRecords(recs, ids)
	if err := s.extendDirectory(ctx, org, dir, ids); err != nil {
		return nil, err
	}
	return contentkey.VerifyOrgRoot(string(org), dir, nil, recs), nil
}

func (s *Server) loadVerifiedRoster(ctx context.Context, org store.OrgID, groupID string, root *contentkey.OrgRoot, dir contentkey.Directory, extra ...contentkey.Record) (*contentkey.AuthChain, error) {
	recs, _, err := s.loadChainRecords(ctx, org, "roster", groupID)
	if err != nil {
		return nil, err
	}
	all := make([]contentkey.Record, 0, len(recs)+len(extra))
	all = append(all, recs...)
	all = append(all, extra...)
	if len(all) == 0 {
		return nil, nil
	}
	ids := map[string]bool{}
	collectAccountIDsFromRecords(all, ids)
	if err := s.extendDirectory(ctx, org, dir, ids); err != nil {
		return nil, err
	}
	return contentkey.VerifyRoster(string(org), groupID, dir, root, all), nil
}

func (s *Server) loadVerifiedGrants(ctx context.Context, org store.OrgID, cal *store.Calendar, root *contentkey.OrgRoot, dir contentkey.Directory, preloadedRosters map[string]*contentkey.AuthChain, extra ...contentkey.Record) (*contentkey.AuthChain, map[string]*contentkey.AuthChain, error) {
	recs, _, err := s.loadChainRecords(ctx, org, "grant", cal.ID)
	if err != nil {
		return nil, nil, err
	}
	all := make([]contentkey.Record, 0, len(recs)+len(extra))
	all = append(all, recs...)
	all = append(all, extra...)
	rosters := map[string]*contentkey.AuthChain{}
	for k, v := range preloadedRosters {
		rosters[k] = v
	}
	groupIDs := map[string]bool{}
	for _, r := range all {
		if r.Type == contentkey.TypeGrant && string(r.Field("target kind")) == "group" {
			if gid := string(r.Field("target ID")); gid != "" {
				groupIDs[gid] = true
			}
		}
	}
	for gid := range groupIDs {
		if _, ok := rosters[gid]; ok {
			continue
		}
		ro, err := s.loadVerifiedRoster(ctx, org, gid, root, dir)
		if err != nil {
			return nil, nil, err
		}
		if ro != nil {
			rosters[gid] = ro
		}
	}
	ids := map[string]bool{}
	if cal.OwnerKind == "user" && cal.OwnerID != "" {
		ids[cal.OwnerID] = true
	}
	collectAccountIDsFromRecords(all, ids)
	if err := s.extendDirectory(ctx, org, dir, ids); err != nil {
		return nil, nil, err
	}
	owner := ""
	if cal.OwnerKind == "user" {
		owner = cal.OwnerID
	}
	if len(all) == 0 {
		return nil, rosters, nil
	}
	gr := contentkey.VerifyGrants(string(org), contentkey.Grants{
		Calendar: cal.ID,
		Owner:    owner,
		Dir:      dir,
		Root:     root,
		Rosters:  rosters,
	}, all)
	return gr, rosters, nil
}

// The caller may also be a holder or group member. Only the authority the
// verifier actually used for this record determines whether it needs an Org Admin claim.
func (s *Server) authorizeCandidate(ctx context.Context, org store.OrgID, chain *contentkey.AuthChain, hash [32]byte) (bool, bool, error) {
	if _, ok := chain.Accepted[hash]; !ok {
		return false, false, nil
	}
	if s.hosted() && chain.OrgAdminSigned[hash] {
		ok, err := s.isOrgAdmin(ctx, org, sessionUser(ctx))
		if !ok || err != nil {
			return false, false, err
		}
	}
	return true, chain.Narrowed[hash], nil
}

func (s *Server) verifyCandidateGrantAppend(ctx context.Context, org store.OrgID, cal *store.Calendar, cand contentkey.Record) (accepted, narrowed bool, err error) {
	dir := contentkey.Directory{}
	root, err := s.loadVerifiedOrgRoot(ctx, org, dir)
	if err != nil {
		return false, false, err
	}
	gr, rosters, err := s.loadVerifiedGrants(ctx, org, cal, root, dir, nil, cand)
	if err != nil {
		return false, false, err
	}
	if gr == nil {
		return false, false, nil
	}
	h := cand.Hash()
	_, ok := gr.Accepted[h]
	if !ok {
		return false, false, nil
	}
	// EE21 (round 5/6/7): refuse a direct grant to an empty/uninitialized group on POST /chains/grant;
	// callers must use POST /bootstrap-group-grant to atomically initialize roster #1 + grant.
	if string(cand.Field("action")) == "grant" && string(cand.Field("target kind")) == "group" {
		gid := string(cand.Field("target ID"))
		rh := cand.Field("group roster head hash")
		ro := rosters[gid]
		if ro == nil || len(rh) != 32 {
			return false, false, nil
		}
		if _, exists := ro.Accepted[[32]byte(rh)]; !exists {
			return false, false, nil
		}
		st, single := ro.State()
		if !single || len(st) == 0 {
			return false, false, nil
		}
	}
	return s.authorizeCandidate(ctx, org, gr, h)
}

// sharingClosed reports whether nobody may get more access to a personal calendar here (KYCALENDAR_SHARING).
func (s *Server) sharingClosed() bool { return s.hosted() && !s.config.Tenancy.Sharing }

// givesAccess reports whether grant would give anyone more access to a personal calendar. A revoke
// doesn't, nor an account's lowered role, which alone carries cutoffs (contentkey.VerifyGrants refuses
// them on a first grant and on a raised role).
func givesAccess(cal *store.Calendar, grant contentkey.Record) bool {
	if cal.OwnerKind != "user" || string(grant.Field("action")) == "revoke" {
		return false
	}
	cutoffs, err := contentkey.DecodeCutoffs(grant.Field("cutoffs"))
	return err != nil || len(cutoffs) == 0 || string(grant.Field("target kind")) != "account"
}

// refuseNewShare answers a hosted grant that would give anyone more access to a personal calendar
// and mustn't, and reports whether it did: while the operator hasn't opened sharing
// (KYCALENDAR_SHARING), and while its owner's keys name another address than their account has now:
// whoever gets a calendar looks that address up and wouldn't open it. A manager may grant too, so the
// owner isn't always the caller. Taking access away always works.
func (s *Server) refuseNewShare(w http.ResponseWriter, r *http.Request, caller *store.User, cal *store.Calendar, grant contentkey.Record) bool {
	if !s.hosted() || !givesAccess(cal, grant) {
		return false
	}
	if s.sharingClosed() {
		s.auditE2EERefusal(r, caller.ID, "e2ee.grant_refused", cal.ID, "sharing personal calendars is not open")
		s.writeE2EEStoreError(w, store.ErrSharingClosed)
		return true
	}
	owner, err := caller, error(nil)
	if cal.OwnerID != caller.ID {
		owner, err = s.store.Users().GetUserByID(r.Context(), cal.OwnerID)
	}
	if err == nil {
		err = s.addressHolds(r.Context(), owner)
	}
	switch {
	case err == nil:
		return false
	case errors.Is(err, errAddressChanged):
		if owner != caller {
			err = errOwnerAddressChanged
		}
		s.auditE2EERefusal(r, caller.ID, "e2ee.grant_refused", cal.ID, "the owner's keys name another address")
		s.writeGuestError(w, err)
	default:
		s.writeUnavailable(w, err)
	}
	return true
}

func (s *Server) verifyCandidateRosterAppend(ctx context.Context, org store.OrgID, groupID string, cand contentkey.Record) (accepted, narrowed bool, err error) {
	dir := contentkey.Directory{}
	root, err := s.loadVerifiedOrgRoot(ctx, org, dir)
	if err != nil {
		return false, false, err
	}
	ro, err := s.loadVerifiedRoster(ctx, org, groupID, root, dir, cand)
	if err != nil {
		return false, false, err
	}
	if ro == nil {
		return false, false, nil
	}
	h := cand.Hash()
	return s.authorizeCandidate(ctx, org, ro, h)
}

func (s *Server) verifyCandidateCalendarKeyAppend(ctx context.Context, org store.OrgID, cal *store.Calendar, cand contentkey.Record) (bool, error) {
	dir := contentkey.Directory{}
	root, err := s.loadVerifiedOrgRoot(ctx, org, dir)
	if err != nil {
		return false, err
	}
	gr, rosters, err := s.loadVerifiedGrants(ctx, org, cal, root, dir, nil)
	if err != nil {
		return false, err
	}
	existing, _, err := s.loadChainRecords(ctx, org, "calendar", cal.ID)
	if err != nil {
		return false, err
	}
	all := make([]contentkey.Record, 0, len(existing)+1)
	all = append(all, existing...)
	all = append(all, cand)
	ids := map[string]bool{}
	if cal.OwnerKind == "user" && cal.OwnerID != "" {
		ids[cal.OwnerID] = true
	}
	collectAccountIDsFromRecords(all, ids)
	if err := s.extendDirectory(ctx, org, dir, ids); err != nil {
		return false, err
	}
	owner := ""
	if cal.OwnerKind == "user" {
		owner = cal.OwnerID
	}
	kc := contentkey.VerifyKeyChain(string(org), contentkey.KeyChainIn{
		Scope:     "calendar",
		ID:        cal.ID,
		Owner:     owner,
		Dir:       dir,
		Authority: gr,
		Rosters:   rosters,
	}, all)
	_, ok := kc.Accepted[cand.Hash()]
	return ok, nil
}

func (s *Server) verifyCandidateGroupKeyAppend(ctx context.Context, org store.OrgID, groupID string, cand contentkey.Record) (bool, error) {
	dir := contentkey.Directory{}
	root, err := s.loadVerifiedOrgRoot(ctx, org, dir)
	if err != nil {
		return false, err
	}
	ro, err := s.loadVerifiedRoster(ctx, org, groupID, root, dir)
	if err != nil {
		return false, err
	}
	existing, _, err := s.loadChainRecords(ctx, org, "group", groupID)
	if err != nil {
		return false, err
	}
	all := make([]contentkey.Record, 0, len(existing)+1)
	all = append(all, existing...)
	all = append(all, cand)
	ids := map[string]bool{}
	collectAccountIDsFromRecords(all, ids)
	if err := s.extendDirectory(ctx, org, dir, ids); err != nil {
		return false, err
	}
	kc := contentkey.VerifyKeyChain(string(org), contentkey.KeyChainIn{
		Scope:     "group",
		ID:        groupID,
		Dir:       dir,
		Authority: ro,
	}, all)
	_, ok := kc.Accepted[cand.Hash()]
	return ok, nil
}

func (s *Server) isFormerHandoverHolder(ctx context.Context, org store.OrgID, cal *store.Calendar, userID string) (bool, error) {
	if cal == nil || cal.OwnerKind == "user" {
		return false, nil
	}
	wraps, err := s.store.E2EE().ListAccountWraps(ctx, org, userID, true)
	if err != nil {
		return false, err
	}
	for _, w := range wraps.CalendarGroup {
		if w.CalendarID == cal.ID && w.Former {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) isFormerHandoverGroupMember(ctx context.Context, org store.OrgID, groupID, userID string) (bool, error) {
	wraps, err := s.store.E2EE().ListAccountWraps(ctx, org, userID, true)
	if err != nil {
		return false, err
	}
	for _, w := range wraps.Group {
		if w.GroupID == groupID {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) auditE2EERefusal(r *http.Request, userID, action, resource, details string) {
	_ = s.store.Audit().LogAudit(r.Context(), &store.AuditRecord{
		UserID:    userID,
		Action:    action,
		Resource:  resource,
		Details:   details,
		IPAddress: s.hashIP(r),
		CreatedAt: time.Now().UTC(),
	})
}

type e2eeBootstrapGroupGrantRequest struct {
	GroupID      string `json:"group_id"`
	RosterRecord []byte `json:"roster_record"`
	GrantRecord  []byte `json:"grant_record"`
}

// handleE2EEBootstrapGroupGrant atomically commits a group's roster record #1 and a calendar's
// grant record naming that roster record's hash (EE21, round 5, round 16 Neon F2).
func (s *Server) handleE2EEBootstrapGroupGrant(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	devID := e2eeDeviceID(r.Context())
	calID := r.PathValue("id")
	cal, role, err := s.resolveE2EECalendarRole(r.Context(), org, caller, calID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	allowed := role.CanWrite()
	isAdmin, aerr := s.isOrgAdmin(r.Context(), org, caller)
	if aerr != nil {
		s.writeUnavailable(w, aerr)
		return
	}
	if !allowed && isAdmin && cal.OwnerKind != "user" {
		allowed = true
	}
	if !allowed {
		if role.CanRead() {
			s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Insufficient calendar authority", "code": "forbidden"})
		} else {
			s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found", "code": "not_found"})
		}
		return
	}
	var body e2eeBootstrapGroupGrantRequest
	if !decodeE2EEJSON(w, r, &body) {
		return
	}
	groupID := strings.TrimSpace(body.GroupID)
	if groupID == "" || len(body.RosterRecord) == 0 || len(body.GrantRecord) == 0 {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "group_id, roster_record and grant_record are required", "code": "bad_body"})
		return
	}
	rRec, err := contentkey.DecodeRecord(body.RosterRecord)
	if err != nil || rRec.Type != contentkey.TypeRoster || rRec.Scope != string(org) || string(rRec.Field("group ID")) != groupID {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid roster record", "code": "invalid_parts"})
		return
	}
	gRec, err := contentkey.DecodeRecord(body.GrantRecord)
	if err != nil || gRec.Type != contentkey.TypeGrant || gRec.Scope != string(org) || string(gRec.Field("calendar ID")) != cal.ID {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid grant record", "code": "invalid_parts"})
		return
	}
	if s.refuseNewShare(w, r, caller, cal, gRec) {
		return
	}
	rSigOK, err := s.verifyRecordSignedByDevice(r.Context(), org, caller.ID, devID, rRec)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	gSigOK, err := s.verifyRecordSignedByDevice(r.Context(), org, caller.ID, devID, gRec)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	if !rSigOK || !gSigOK {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Bootstrap record signature invalid", "code": "bad_signature"})
		return
	}
	// Roster must currently be empty so record #1 bootstraps it cleanly.
	rSeq, _, err := s.store.E2EE().ChainHead(r.Context(), org, "roster", groupID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	if rSeq != 0 {
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "Group roster already initialized", "code": "chain_conflict"})
		return
	}
	dir := contentkey.Directory{}
	root, err := s.loadVerifiedOrgRoot(r.Context(), org, dir)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	// Non-admin calendar holders may bootstrap an empty local group ONLY when the org has a
	// verified org-root under policy confirm; directory/active/granted groups and orgs without
	// an org-root require an org administrator.
	if !isAdmin && (root == nil || root.Policy() != "confirm") {
		s.auditE2EERefusal(r, caller.ID, "e2ee.grant_refused", cal.ID, "non-admin bootstrap requires confirm org-root")
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Non-admin bootstrap requires confirm policy", "code": "forbidden"})
		return
	}
	ro, err := s.loadVerifiedRoster(r.Context(), org, groupID, root, dir, rRec)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	rh := rRec.Hash()
	if ro == nil || ro.Accepted[rh].Type != contentkey.TypeRoster || ro.Narrowed[rh] || (s.hosted() && ro.OrgAdminSigned[rh] && !isAdmin) {
		s.auditE2EERefusal(r, caller.ID, "e2ee.grant_refused", cal.ID, "bootstrap roster refused group="+groupID)
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Bootstrap roster record refused", "code": "roster_refused"})
		return
	}
	gr, _, err := s.loadVerifiedGrants(r.Context(), org, cal, root, dir, map[string]*contentkey.AuthChain{groupID: ro}, gRec)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	gh := gRec.Hash()
	if gr == nil || gr.Accepted[gh].Type != contentkey.TypeGrant || gr.Narrowed[gh] || (s.hosted() && gr.OrgAdminSigned[gh] && !isAdmin) {
		s.auditE2EERefusal(r, caller.ID, "e2ee.grant_refused", cal.ID, "bootstrap grant refused group="+groupID)
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Bootstrap grant record refused", "code": "grant_refused"})
		return
	}
	var writer *store.WriterCheck
	if role.CanWrite() { // else an administrator, whom no grant decides
		writer = writerCheck(caller, cal, func(_ *store.Calendar, r access.Role) bool { return r.CanWrite() })
	}
	if err := s.store.E2EE().BootstrapGroupGrant(r.Context(), org, cal.ID, groupID, body.RosterRecord, body.GrantRecord, caller.ID, !isAdmin, writer); err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{"status": "bootstrapped"})
}

type e2eeAuditRecordView struct {
	ID        int64     `json:"id"`
	UserID    string    `json:"user_id"`
	Action    string    `json:"action"`
	Resource  string    `json:"resource"`
	Details   string    `json:"details,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// handleE2EEGetCalendarAudit returns sharing, rotation, handover and refusal audit events for a
// calendar. Accessible to everyday calendar holders (read+) or org admins on non-personal calendars.
func (s *Server) handleE2EEGetCalendarAudit(w http.ResponseWriter, r *http.Request) {
	caller := sessionUser(r.Context())
	org := store.OrgOf(caller)
	calID := r.PathValue("id")
	cal, role, err := s.resolveE2EECalendarRole(r.Context(), org, caller, calID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	allowed := role.CanRead()
	if !allowed {
		isAdmin, aerr := s.isOrgAdmin(r.Context(), org, caller)
		if aerr != nil {
			s.writeUnavailable(w, aerr)
			return
		}
		if isAdmin && cal.OwnerKind != "user" {
			allowed = true
		}
	}
	if !allowed {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found", "code": "not_found"})
		return
	}
	recs, err := s.store.E2EE().ListCalendarSharingAudit(r.Context(), org, cal.ID, parsePageLimit(r))
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	out := make([]e2eeAuditRecordView, len(recs))
	for i, rec := range recs {
		out[i] = e2eeAuditRecordView{
			ID:        rec.ID,
			UserID:    rec.UserID,
			Action:    rec.Action,
			Resource:  rec.Resource,
			Details:   rec.Details,
			CreatedAt: rec.CreatedAt,
		}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"records": out})
}
