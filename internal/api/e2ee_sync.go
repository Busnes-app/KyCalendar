package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"github.com/google/uuid"

	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// registerE2EERoutes mounts the /api/e2ee/v1/ sealed sync, chain, wrap, inbox and outbox API
// (EE13). Every route enforces session authentication, active org and served cell (KY_CELLS),
// rejects XML request bodies, and checks X-Ky-Device-Proof when required or present.
func (s *Server) registerE2EERoutes(handle func(string, http.Handler)) {
	// Calendars, change feeds, and sealed objects.
	handle("GET /api/e2ee/v1/calendars", s.requireE2EE(false, s.handleE2EEListCalendars))
	handle("POST /api/e2ee/v1/calendars", s.requireE2EE(false, s.handleE2EECreateCalendar))
	handle("PUT /api/e2ee/v1/calendars/{id}/metadata", s.requireE2EE(false, s.handleE2EEUpdateCalendarMetadata))
	handle("GET /api/e2ee/v1/calendars/{id}/changes", s.requireE2EE(false, s.handleE2EECalendarChanges))
	handle("GET /api/e2ee/v1/calendars/{id}/objects/{name}", s.requireE2EE(false, s.handleE2EEGetObject))
	handle("PUT /api/e2ee/v1/calendars/{id}/objects/{name}", s.requireE2EE(false, s.handleE2EEPutObject))
	handle("DELETE /api/e2ee/v1/calendars/{id}/objects/{name}", s.requireE2EE(false, s.handleE2EEDeleteObject))

	// Scheduling inbox and sealed outbox submit (EE8, EE10, EE13, EE23).
	handle("GET /api/e2ee/v1/accounts/me/inbox", s.requireE2EE(false, s.handleE2EEListInbox))
	handle("DELETE /api/e2ee/v1/accounts/me/inbox/{id}", s.requireE2EE(false, s.handleE2EEDeleteInbox))
	handle("POST /api/e2ee/v1/outbox", s.requireE2EE(false, s.handleE2EESubmitOutbox))

	// Account chains, identity reset, slots, previous keys, wraps, pending shares.
	handle("GET /api/e2ee/v1/accounts/{userId}/chains/{kind}", s.requireE2EE(false, s.handleE2EEGetAccountChain))
	handle("POST /api/e2ee/v1/accounts/me/chains/{kind}", s.requireE2EE(false, s.handleE2EEAppendAccountChain))
	handle("POST /api/e2ee/v1/accounts/me/reset", s.requireE2EE(false, s.handleE2EEIdentityReset))
	handle("GET /api/e2ee/v1/accounts/me/slots", s.requireE2EE(false, s.handleE2EEListSlots))
	handle("PUT /api/e2ee/v1/accounts/me/slots/{slotId}", s.requireE2EE(false, s.handleE2EEUpsertSlot))
	handle("GET /api/e2ee/v1/accounts/me/previous-keys", s.requireE2EE(false, s.handleE2EEListPreviousKeys))
	handle("PUT /api/e2ee/v1/accounts/me/previous-keys/{version}", s.requireE2EE(true, s.handleE2EEPutPreviousKey))
	handle("GET /api/e2ee/v1/accounts/me/wraps", s.requireE2EE(false, s.handleE2EEListWraps))
	handle("GET /api/e2ee/v1/accounts/me/pending-shares", s.requireE2EE(false, s.handleE2EEListPendingShares))

	// Org root and org-admin cutoff metadata listing (EE13, EE22).
	handle("GET /api/e2ee/v1/org/root", s.requireE2EE(false, s.handleE2EEGetOrgRoot))
	handle("POST /api/e2ee/v1/org/root", s.requireE2EE(true, s.handleE2EEAppendOrgRoot))
	handle("GET /api/e2ee/v1/org/admin-chains", s.requireE2EE(false, s.handleE2EEOrgAdminChains))

	// Calendar and group chains (verified device required for writes, P2 L1507-1510, P4 / CE5).
	handle("GET /api/e2ee/v1/calendars/{id}/chains/{kind}", s.requireE2EE(false, s.handleE2EEGetCalendarChain))
	handle("POST /api/e2ee/v1/calendars/{id}/chains/{kind}", s.requireE2EE(true, s.handleE2EEAppendCalendarChain))
	handle("POST /api/e2ee/v1/calendars/{id}/bootstrap-group-grant", s.requireE2EE(true, s.handleE2EEBootstrapGroupGrant))
	handle("GET /api/e2ee/v1/calendars/{id}/audit", s.requireE2EE(false, s.handleE2EEGetCalendarAudit))
	handle("GET /api/e2ee/v1/groups/{id}/chains/{kind}", s.requireE2EE(false, s.handleE2EEGetGroupChain))
	handle("POST /api/e2ee/v1/groups/{id}/chains/{kind}", s.requireE2EE(true, s.handleE2EEAppendGroupChain))
}

func (s *Server) writeE2EEStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found", "code": "not_found"})
	case errors.Is(err, store.ErrPlaintextRefused):
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Plaintext write refused", "code": "plaintext_refused"})
	case errors.Is(err, store.ErrInvalidSkeleton):
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Skeleton failed EE3 allowlist validation", "code": "invalid_skeleton"})
	case errors.Is(err, store.ErrInvalidParts):
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid sealed payload or record", "code": "invalid_parts"})
	case errors.Is(err, store.ErrObjectTooLarge):
		s.writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "Object exceeds maximum size bound", "code": "too_large"})
	case errors.Is(err, store.ErrRotateRequired):
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "Calendar key rotation required", "code": "rotate_required"})
	case errors.Is(err, store.ErrUIDConflict):
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "UID already exists in calendar", "code": "uid_conflict"})
	case errors.Is(err, store.ErrChainConflict):
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "Chain sequence conflict", "code": "chain_conflict"})
	case errors.Is(err, store.ErrCutoffStale):
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "Cutoff head is no longer current", "code": "cutoff_stale"})
	case errors.Is(err, store.ErrPersonalGroupGrantsExist):
		var pgErr *store.PersonalGroupGrantsError
		count := 0
		if errors.As(err, &pgErr) {
			count = pgErr.Count
		}
		s.writeJSON(w, http.StatusConflict, map[string]any{
			"error": "Cannot switch to admin-signed while personal calendars have group grants",
			"code":  "personal_group_grants_exist",
			"count": count,
		})
	case errors.Is(err, store.ErrDeviceRevoked):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Device has been revoked", "code": "device_revoked"})
	case errors.Is(err, store.ErrShareRefused):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Key share refused", "code": "share_refused"})
	case errors.Is(err, store.ErrPreconditionFailed), errors.Is(err, store.ErrAlreadyExists):
		s.writeJSON(w, http.StatusPreconditionFailed, map[string]string{"error": "Precondition failed", "code": "conflict"})
	case errors.Is(err, store.ErrSyncTokenExpired):
		s.writeJSON(w, http.StatusGone, map[string]string{"error": "Sync token expired", "code": "sync_token_expired"})
	case errors.Is(err, store.ErrQuotaExceeded):
		s.writeJSON(w, http.StatusInsufficientStorage, map[string]string{"error": "Storage or object quota exceeded", "code": "quota"})
	case errors.Is(err, store.ErrReadOnly):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Calendar is read-only", "code": "read_only"})
	default:
		s.writeUnavailable(w, err)
	}
}

type e2eeCalendarView struct {
	ID             string   `json:"id"`
	Kind           string   `json:"kind"`
	Role           string   `json:"role"`
	Color          string   `json:"color"`
	Components     []string `json:"components"`
	SealedMetadata []byte   `json:"sealed_metadata,omitempty"`
	RotateRequired bool     `json:"rotate_required"`
	SyncToken      string   `json:"sync_token"`
	Subscribed     bool     `json:"subscribed,omitempty"`
	Archived       bool     `json:"archived,omitempty"`
}

func (s *Server) handleE2EEListCalendars(w http.ResponseWriter, r *http.Request) {
	user := sessionUser(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	org := store.OrgOf(user)
	epoch, err := s.store.Calendars().SyncEpoch(r.Context())
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	own, err := s.store.Calendars().ListCalendarsByOwner(r.Context(), "user", user.ID)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	grants, err := s.store.Calendars().UserGrants(r.Context(), user.ID)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	acctGrants, err := s.store.E2EE().UserAccountGrants(r.Context(), org, user.ID)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	seen := map[string]bool{}
	views := make([]e2eeCalendarView, 0, len(own)+len(grants)+len(acctGrants))
	for _, c := range own {
		if c.OrgID != org {
			continue
		}
		seen[c.ID] = true
		views = append(views, e2eeCalendarView{
			ID:             c.ID,
			Kind:           "personal",
			Role:           "owner",
			Color:          c.Color,
			Components:     c.Components,
			SealedMetadata: c.SealedMetadata,
			RotateRequired: c.RotateRequired,
			SyncToken:      calendar.FormatSyncToken(epoch, c.ID, c.Seq),
			Subscribed:     c.Subscribed,
			Archived:       c.Archived,
		})
	}
	addShared := func(calID string) bool {
		if seen[calID] {
			return true
		}
		c, err := s.store.Calendars().GetCalendarByID(r.Context(), calID)
		if errors.Is(err, store.ErrNotFound) {
			return true
		}
		if err != nil {
			s.writeUnavailable(w, err)
			return false
		}
		if c.OrgID != org {
			return true
		}
		role := access.ResolveE2EE(user, c, grants, acctGrants)
		if !role.CanRead() {
			return true
		}
		seen[c.ID] = true
		kind := "group"
		if c.OwnerKind == "user" {
			kind = "personal"
		}
		views = append(views, e2eeCalendarView{
			ID:             c.ID,
			Kind:           kind,
			Role:           roleName(role),
			Color:          c.Color,
			Components:     c.Components,
			SealedMetadata: c.SealedMetadata,
			RotateRequired: c.RotateRequired,
			SyncToken:      calendar.FormatSyncToken(epoch, c.ID, c.Seq),
			Subscribed:     c.Subscribed,
			Archived:       c.Archived,
		})
		return true
	}
	for _, g := range grants {
		if !addShared(g.CalendarID) {
			return
		}
	}
	for _, g := range acctGrants {
		if !addShared(g.CalendarID) {
			return
		}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"calendars": views})
}

type e2eeCreateCalendarRequest struct {
	ID             string   `json:"id"`
	Slug           string   `json:"slug"`
	Color          string   `json:"color"`
	Components     []string `json:"components"`
	SealedMetadata []byte   `json:"sealed_metadata"`
	ChainRecord    []byte   `json:"chain_record"`
	WrapRecord     []byte   `json:"wrap_record"`
	WrappedSeed    []byte   `json:"wrapped_seed"`
}

func (s *Server) handleE2EECreateCalendar(w http.ResponseWriter, r *http.Request) {
	user := sessionUser(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	org := store.OrgOf(user)
	// Verified device proof required once the account is enrolled (has a bundle record); during
	// initial enrollment before bundle #1 commits, the default personal calendar is signed by
	// the enrollment identity key (EE18).
	bundles, err := s.store.E2EE().ListChainRecords(r.Context(), org, "bundle", user.ID, 0, 1)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	if len(bundles) > 0 && e2eeDeviceID(r.Context()) == "" {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Verified device proof required", "code": "verified_device_required"})
		return
	}
	var req e2eeCreateCalendarRequest
	if !decodeE2EEJSON(w, r, &req) {
		return
	}
	if len(req.SealedMetadata) == 0 || len(req.ChainRecord) == 0 || len(req.WrapRecord) == 0 || len(req.WrappedSeed) == 0 {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Sealed metadata, chain record and wrap are required", "code": "plaintext_refused"})
		return
	}
	id := strings.TrimSpace(req.ID)
	if id == "" {
		id = "cal_" + uuid.NewString()
	}
	slug := strings.TrimSpace(req.Slug)
	if slug == "" {
		slug = id
	}
	cal := &store.Calendar{
		ID:         id,
		OrgID:      org,
		OwnerKind:  "user",
		OwnerID:    user.ID,
		Slug:       slug,
		Color:      strings.TrimSpace(req.Color),
		Components: req.Components,
	}
	if err := s.store.E2EE().CreateSealedCalendar(r.Context(), org, cal, req.SealedMetadata, req.ChainRecord, req.WrapRecord, req.WrappedSeed, s.config.Calendar.MaxCalendarsPerUser); err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	epoch, err := s.store.Calendars().SyncEpoch(r.Context())
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	s.writeJSON(w, http.StatusCreated, e2eeCalendarView{
		ID:             cal.ID,
		Kind:           "personal",
		Role:           "owner",
		Color:          cal.Color,
		Components:     cal.Components,
		SealedMetadata: req.SealedMetadata,
		SyncToken:      calendar.FormatSyncToken(epoch, cal.ID, cal.Seq),
	})
}

type e2eeUpdateMetadataRequest struct {
	SealedMetadata []byte `json:"sealed_metadata"`
}

func (s *Server) handleE2EEUpdateCalendarMetadata(w http.ResponseWriter, r *http.Request) {
	user := sessionUser(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	org := store.OrgOf(user)
	calID := r.PathValue("id")
	cal, role, err := s.resolveE2EECalendarRole(r.Context(), org, user, calID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	if !role.CanRead() {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found", "code": "not_found"})
		return
	}
	if !role.CanManage() {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Manager role required", "code": "forbidden"})
		return
	}
	var req e2eeUpdateMetadataRequest
	if !decodeE2EEJSON(w, r, &req) {
		return
	}
	if len(req.SealedMetadata) == 0 {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Sealed metadata is required", "code": "plaintext_refused"})
		return
	}
	if err := s.store.E2EE().UpdateSealedCalendarMetadata(r.Context(), org, cal.ID, req.SealedMetadata); err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"id": cal.ID, "sealed_metadata": req.SealedMetadata})
}

type e2eeChangeItem struct {
	Seq     int64  `json:"seq"`
	Name    string `json:"name"`
	Deleted bool   `json:"deleted"`
}

func (s *Server) handleE2EECalendarChanges(w http.ResponseWriter, r *http.Request) {
	user := sessionUser(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	org := store.OrgOf(user)
	calID := r.PathValue("id")
	cal, role, err := s.resolveE2EECalendarRole(r.Context(), org, user, calID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	if !role.CanRead() {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found", "code": "not_found"})
		return
	}
	epoch, err := s.store.Calendars().SyncEpoch(r.Context())
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	var sinceSeq int64
	if tok := strings.TrimSpace(r.URL.Query().Get("sync_token")); tok != "" {
		tokEpoch, tokCal, seq, perr := calendar.ParseSyncToken(tok)
		if perr != nil || tokEpoch != epoch || tokCal != cal.ID || seq > cal.Seq {
			s.writeJSON(w, http.StatusGone, map[string]string{"error": "Sync token expired", "code": "sync_token_expired"})
			return
		}
		sinceSeq = seq
	}
	limit := parsePageLimit(r)
	changes, nextSeq, hasMore, err := s.store.E2EE().ChangesSincePaged(r.Context(), org, cal.ID, sinceSeq, limit)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	items := make([]e2eeChangeItem, len(changes))
	for i, ch := range changes {
		items[i] = e2eeChangeItem{Seq: ch.Seq, Name: ch.Name, Deleted: ch.Deleted}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"changes":    items,
		"sync_token": calendar.FormatSyncToken(epoch, cal.ID, nextSeq),
		"has_more":   hasMore,
	})
}

type e2eeObjectView struct {
	Name         string    `json:"name"`
	UID          string    `json:"uid"`
	Component    string    `json:"component"`
	ETag         string    `json:"etag"`
	PartsVersion int64     `json:"parts_version"`
	Skeleton     string    `json:"skeleton"`
	Sealed       []byte    `json:"sealed,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (s *Server) handleE2EEGetObject(w http.ResponseWriter, r *http.Request) {
	user := sessionUser(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	org := store.OrgOf(user)
	calID := r.PathValue("id")
	name := r.PathValue("name")
	cal, role, err := s.resolveE2EECalendarRole(r.Context(), org, user, calID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	if !role.CanRead() {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found", "code": "not_found"})
		return
	}
	obj, err := s.store.E2EE().GetSealedObject(r.Context(), org, cal.ID, name)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	w.Header().Set("ETag", obj.ETag)
	s.writeJSON(w, http.StatusOK, e2eeObjectView{
		Name:         obj.Name,
		UID:          obj.UID,
		Component:    obj.Component,
		ETag:         obj.ETag,
		PartsVersion: obj.PartsVersion,
		Skeleton:     string(obj.Data),
		Sealed:       obj.Sealed,
		UpdatedAt:    obj.ModifiedAt,
	})
}

type e2eePutObjectRequest struct {
	Skeleton           string `json:"skeleton"`
	Sealed             []byte `json:"sealed"`
	ExpectPartsVersion *int64 `json:"expect_parts_version,omitempty"`
}

func (s *Server) handleE2EEPutObject(w http.ResponseWriter, r *http.Request) {
	user := sessionUser(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	org := store.OrgOf(user)
	calID := r.PathValue("id")
	name := r.PathValue("name")
	if name == "" || strings.Contains(name, "/") {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid object name", "code": "bad_name"})
		return
	}
	cal, role, err := s.resolveE2EECalendarRole(r.Context(), org, user, calID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	if !role.CanRead() {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found", "code": "not_found"})
		return
	}
	if !access.CanEditEvents(cal, role) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Write permission required", "code": "forbidden"})
		return
	}
	var req e2eePutObjectRequest
	if !decodeE2EEJSON(w, r, &req) {
		return
	}
	if len(req.Sealed) == 0 || bytes.HasPrefix(req.Sealed, []byte("KCP1")) {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Format v2 sealed payload required", "code": "plaintext_refused"})
		return
	}
	skelBytes := []byte(req.Skeleton)
	if err := skeleton.ValidateV2(skelBytes); err != nil {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Skeleton failed EE3 allowlist validation", "code": "plaintext_refused"})
		return
	}
	if _, err := contentkey.DecodePartsV2(req.Sealed); err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid KCP2 part list", "code": "invalid_parts"})
		return
	}
	parsed, err := ical.NewDecoder(bytes.NewReader(skelBytes)).Decode()
	if err != nil {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Invalid iCalendar skeleton", "code": "invalid_skeleton"})
		return
	}
	obj, err := scheduling.Prepare(cal.ID, name, parsed, skelBytes)
	if err != nil {
		if errors.Is(err, scheduling.ErrTooLarge) {
			s.writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "Object exceeds maximum size", "code": "too_large"})
			return
		}
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Invalid iCalendar skeleton", "code": "invalid_skeleton"})
		return
	}
	obj.Sealed = req.Sealed
	ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))
	ifNoneMatch := strings.TrimSpace(r.Header.Get("If-None-Match")) == "*"
	created, err := s.store.E2EE().PutSealedObject(r.Context(), org, obj, ifMatch, ifNoneMatch, req.ExpectPartsVersion, s.objectLimits())
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	w.Header().Set("ETag", obj.ETag)
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	s.writeJSON(w, status, map[string]any{
		"name":          obj.Name,
		"uid":           obj.UID,
		"etag":          obj.ETag,
		"parts_version": obj.PartsVersion,
	})
}

func (s *Server) handleE2EEDeleteObject(w http.ResponseWriter, r *http.Request) {
	user := sessionUser(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	org := store.OrgOf(user)
	calID := r.PathValue("id")
	name := r.PathValue("name")
	cal, role, err := s.resolveE2EECalendarRole(r.Context(), org, user, calID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	if !role.CanRead() {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found", "code": "not_found"})
		return
	}
	if !access.CanEditEvents(cal, role) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Write permission required", "code": "forbidden"})
		return
	}
	ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))
	if ifMatch == "" {
		s.writeJSON(w, http.StatusPreconditionRequired, map[string]string{"error": "If-Match header is required", "code": "precondition_required"})
		return
	}
	var expectVer *int64
	if q := strings.TrimSpace(r.URL.Query().Get("expect_parts_version")); q != "" {
		v, err := strconv.ParseInt(q, 10, 64)
		if err != nil || v < 0 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid expect_parts_version", "code": "bad_query"})
			return
		}
		expectVer = &v
	}
	if err := s.store.E2EE().DeleteSealedObject(r.Context(), org, cal.ID, name, ifMatch, expectVer); err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type e2eeInboxView struct {
	ID             string    `json:"id"`
	SenderID       string    `json:"sender_id,omitempty"`
	Method         string    `json:"method"`
	UID            string    `json:"uid"`
	RecurrenceID   string    `json:"recurrence_id,omitempty"`
	MessageID      string    `json:"message_id"`
	Skeleton       string    `json:"skeleton"`
	EnvelopeRecord []byte    `json:"envelope_record,omitempty"`
	Sealed         []byte    `json:"sealed,omitempty"`
	Provenance     string    `json:"provenance"`
	CreatedAt      time.Time `json:"created_at"`
}

func (s *Server) handleE2EEListInbox(w http.ResponseWriter, r *http.Request) {
	user := sessionUser(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	org := store.OrgOf(user)
	items, err := s.store.E2EE().ListSchedulingInbox(r.Context(), org, user.ID, parsePageLimit(r))
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	out := make([]e2eeInboxView, len(items))
	for i, it := range items {
		out[i] = e2eeInboxView{
			ID:             it.ID,
			SenderID:       it.SenderID,
			Method:         it.Method,
			UID:            it.UID,
			RecurrenceID:   it.RecurrenceID,
			MessageID:      it.MessageID,
			Skeleton:       string(it.Skeleton),
			EnvelopeRecord: it.EnvelopeRecord,
			Sealed:         it.Sealed,
			Provenance:     it.Provenance,
			CreatedAt:      it.CreatedAt,
		}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

func (s *Server) handleE2EEDeleteInbox(w http.ResponseWriter, r *http.Request) {
	user := sessionUser(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	org := store.OrgOf(user)
	if err := s.store.E2EE().DeleteSchedulingInbox(r.Context(), org, user.ID, r.PathValue("id")); err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type e2eeOutboxRequest struct {
	Recipient      string `json:"recipient"`
	Method         string `json:"method"`
	UID            string `json:"uid"`
	RecurrenceID   string `json:"recurrence_id,omitempty"`
	MessageID      string `json:"message_id,omitempty"`
	DedupeKey      string `json:"dedupe_key,omitempty"`
	Skeleton       string `json:"skeleton"`
	EnvelopeRecord []byte `json:"envelope_record,omitempty"`
	Sealed         []byte `json:"sealed,omitempty"`
}

func (s *Server) handleE2EESubmitOutbox(w http.ResponseWriter, r *http.Request) {
	user := sessionUser(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	org := store.OrgOf(user)
	var req e2eeOutboxRequest
	if !decodeE2EEJSON(w, r, &req) {
		return
	}
	req.Recipient = strings.TrimSpace(req.Recipient)
	req.Method = strings.ToUpper(strings.TrimSpace(req.Method))
	if req.Recipient == "" || req.Method == "" || req.Skeleton == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "recipient, method and skeleton are required", "code": "bad_body"})
		return
	}
	skelBytes := []byte(req.Skeleton)
	if err := skeleton.ValidateV2(skelBytes); err != nil {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Skeleton failed EE3 allowlist validation", "code": "plaintext_refused"})
		return
	}
	if len(req.EnvelopeRecord) == 0 {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Signed envelope_record is required", "code": "plaintext_refused"})
		return
	}
	id := "out_" + uuid.NewString()
	dedupe := strings.TrimSpace(req.DedupeKey)
	if dedupe == "" {
		dedupe = id
	}
	msgID := strings.TrimSpace(req.MessageID)
	if msgID == "" {
		msgID = id
	}
	exp := time.Now().UTC().Add(store.E2EEOutboxTTL)
	msg := &store.OutboxMessage{
		ID:             id,
		DedupeKey:      dedupe,
		SenderID:       user.ID,
		Recipient:      req.Recipient,
		Method:         req.Method,
		Body:           skelBytes,
		EnvelopeRecord: req.EnvelopeRecord,
		Sealed:         req.Sealed,
		SkeletonOnly:   len(req.Sealed) == 0,
		ExpiresAt:      &exp,
		NextAttempt:    time.Now().UTC(),
	}
	if err := s.store.E2EE().SubmitSealedOutbox(r.Context(), org, msg, s.objectLimits()); err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusAccepted, map[string]any{
		"id":         msg.ID,
		"message_id": msgID,
		"expires_at": exp,
	})
}

// isGroupMember checks whether userID is currently a member of groupID in org.
func (s *Server) isGroupMember(ctx context.Context, org store.OrgID, groupID, userID string) (bool, error) {
	g, err := s.store.Org(org).GetGroup(ctx, groupID)
	if err != nil {
		return false, err
	}
	for _, m := range g.Members {
		if m == userID {
			return true, nil
		}
	}
	return false, nil
}
