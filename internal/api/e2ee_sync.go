package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/emersion/go-ical"
	"github.com/google/uuid"

	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// keyWritesPerHour is how many records, slots and keys an account may write on a hosted server. Moving
// to a new device or sharing a calendar takes a handful; what may add up is bounded in the store (keyLimits).
const keyWritesPerHour = 300

// keyWrite counts a write that never takes access away, chainWrite an append to a chain, which may, and
// resetWrite a new identity, which always does.
func (s *Server) keyWrite(h http.HandlerFunc) http.HandlerFunc {
	return s.countKeyWrite(h, func(*http.Request) bool { return false })
}

func (s *Server) chainWrite(h http.HandlerFunc) http.HandlerFunc {
	return s.countKeyWrite(h, appendsRemoval)
}

func (s *Server) resetWrite(h http.HandlerFunc) http.HandlerFunc {
	return s.countKeyWrite(h, func(*http.Request) bool { return true })
}

// countKeyWrite counts by attempt, before anything of the write is checked. So nobody may use up what
// somebody else needs to take their access away: each device has a number of its own for that, by the proof
// requireE2EE has checked, and without a proof each session. For the rest an account has one number for
// proved writes and one for those of sessions alone.
func (s *Server) countKeyWrite(h http.HandlerFunc, removes func(*http.Request) bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.hosted() {
			h(w, r)
			return
		}
		key, device := "e2ee-keys:"+sessionUser(r.Context()).ID, e2eeDeviceID(r.Context())
		switch removal := removes(r); {
		case removal && device != "":
			id := sha256.Sum256([]byte(device)) // the client chose it
			key += ":removal:device:" + hex.EncodeToString(id[:])
		case removal:
			key += ":removal:session:" + sessionOf(r.Context()).TokenHash
		case device == "":
			key += ":session"
		}
		if !s.allowAccountAttempt(r.Context(), key, keyWritesPerHour, time.Hour) {
			w.Header().Set("Retry-After", "600")
			s.writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Too many key changes; try again later", "code": "rate_limited"})
			return
		}
		h(w, r)
	}
}

// appendsRemoval reports whether the body, which stays readable, is an append of a record that takes
// access away. What it says is not checked: it decides only which of the caller's numbers counts.
func appendsRemoval(r *http.Request) bool {
	if e2eeDeviceID(r.Context()) == "" {
		return false // only a device can remove anything
	}
	read, err := io.ReadAll(io.LimitReader(r.Body, e2eeMaxBody+1))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(read), r.Body), r.Body}
	var body struct {
		Record []byte `json:"record"`
	}
	if err != nil || json.NewDecoder(bytes.NewReader(read)).Decode(&body) != nil {
		return false
	}
	rec, err := contentkey.DecodeRecord(body.Record)
	return err == nil && store.TakesAccessAway(rec)
}

// registerE2EERoutes mounts the /api/e2ee/v1/ sealed sync, chain, wrap, inbox and outbox API
// (EE13). Every route enforces session authentication, active org and served cell (KY_CELLS),
// rejects XML request bodies, and checks X-Ky-Device-Proof when required or present.
func (s *Server) registerE2EERoutes(handle func(string, http.Handler)) {
	// Calendars, change feeds, and sealed objects.
	handle("GET /api/e2ee/v1/calendars", s.requireE2EE(false, s.handleE2EEListCalendars))
	handle("POST /api/e2ee/v1/calendars", s.requireE2EE(false, s.keyWrite(s.handleE2EECreateCalendar)))
	// Hosted object and metadata writes are signed by a verified device: a session alone can't
	// replace or delete what members sealed.
	handle("PUT /api/e2ee/v1/calendars/{id}/metadata", s.requireE2EE(s.hosted(), s.handleE2EEUpdateCalendarMetadata))
	handle("GET /api/e2ee/v1/calendars/{id}/changes", s.requireE2EE(false, s.handleE2EECalendarChanges))
	if s.hosted() {
		handle(phoneWriterPattern, s.requireE2EE(false, s.keyWrite(s.handleRegisterPhoneWriter)))
		handle("PUT /api/e2ee/v1/calendars/{id}/objects/{name}/guests", s.requireE2EE(true, s.handleE2EEPutGuests))
		handle("POST /api/e2ee/v1/outbox/states", s.requireE2EE(false, s.handleE2EEOutboxStates))
		handle("POST /api/e2ee/v1/mail/recipients", s.requireE2EE(false, s.handleMailRecipients))
		handle("GET /api/e2ee/v1/mail/missed", s.requireE2EE(false, s.handleMailMissed))
		handle("GET /api/e2ee/v1/calendars/{id}/objects", s.requireE2EE(false, s.handleE2EEListObjects))
	}
	handle("GET /api/e2ee/v1/calendars/{id}/objects/{name}", s.requireE2EE(false, s.handleE2EEGetObject))
	handle("PUT /api/e2ee/v1/calendars/{id}/objects/{name}", s.requireE2EE(s.hosted(), s.handleE2EEPutObject))
	handle("DELETE /api/e2ee/v1/calendars/{id}/objects/{name}", s.requireE2EE(s.hosted(), s.handleE2EEDeleteObject))

	// Scheduling inbox and sealed outbox submit (EE8, EE10, EE13, EE23).
	handle("GET /api/e2ee/v1/accounts/me/inbox", s.requireE2EE(false, s.handleE2EEListInbox))
	handle("DELETE /api/e2ee/v1/accounts/me/inbox/{id}", s.requireE2EE(false, s.handleE2EEDeleteInbox))
	handle("POST /api/e2ee/v1/outbox", s.requireE2EE(false, s.handleE2EESubmitOutbox))

	// Account chains, identity reset, slots, previous keys, wraps, pending shares.
	handle("GET /api/e2ee/v1/accounts/lookup", s.requireE2EE(false, s.handleE2EEAccountLookup))
	handle("GET /api/e2ee/v1/accounts/{userId}/chains/{kind}", s.requireE2EE(false, s.handleE2EEGetAccountChain))
	handle("POST /api/e2ee/v1/accounts/me/chains/{kind}", s.requireE2EE(false, s.chainWrite(s.handleE2EEAppendAccountChain)))
	handle("POST /api/e2ee/v1/accounts/me/reset", s.requireE2EE(false, s.resetWrite(s.handleE2EEIdentityReset)))
	handle("GET /api/e2ee/v1/accounts/me/slots", s.requireE2EE(false, s.handleE2EEListSlots))
	handle("PUT /api/e2ee/v1/accounts/me/slots/{slotId}", s.requireE2EE(false, s.keyWrite(s.handleE2EEUpsertSlot)))
	handle("GET /api/e2ee/v1/accounts/me/previous-keys", s.requireE2EE(false, s.handleE2EEListPreviousKeys))
	handle("PUT /api/e2ee/v1/accounts/me/previous-keys/{version}", s.requireE2EE(true, s.keyWrite(s.handleE2EEPutPreviousKey)))
	handle("GET /api/e2ee/v1/accounts/me/wraps", s.requireE2EE(false, s.handleE2EEListWraps))
	handle("GET /api/e2ee/v1/accounts/me/pending-shares", s.requireE2EE(false, s.handleE2EEListPendingShares))

	// Org root and org-admin cutoff metadata listing (EE13, EE22).
	handle("GET /api/e2ee/v1/org/root", s.requireE2EE(false, s.handleE2EEGetOrgRoot))
	handle("POST /api/e2ee/v1/org/root", s.requireE2EE(true, s.chainWrite(s.handleE2EEAppendOrgRoot)))
	handle("GET /api/e2ee/v1/org/admin-chains", s.requireE2EE(false, s.handleE2EEOrgAdminChains))

	// Calendar and group chains (verified device required for writes, P2 L1507-1510, P4 / CE5).
	handle("GET /api/e2ee/v1/calendars/{id}/chains/{kind}", s.requireE2EE(false, s.handleE2EEGetCalendarChain))
	handle("POST /api/e2ee/v1/calendars/{id}/chains/{kind}", s.requireE2EE(true, s.chainWrite(s.handleE2EEAppendCalendarChain)))
	handle("POST /api/e2ee/v1/calendars/{id}/bootstrap-group-grant", s.requireE2EE(true, s.keyWrite(s.handleE2EEBootstrapGroupGrant)))
	handle("GET /api/e2ee/v1/calendars/{id}/audit", s.requireE2EE(false, s.handleE2EEGetCalendarAudit))
	handle("GET /api/e2ee/v1/groups/{id}/chains/{kind}", s.requireE2EE(false, s.handleE2EEGetGroupChain))
	handle("POST /api/e2ee/v1/groups/{id}/chains/{kind}", s.requireE2EE(true, s.chainWrite(s.handleE2EEAppendGroupChain)))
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
	case errors.Is(err, store.ErrAddressChanged):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "The key bundle names another address than your account has", "code": "address_changed"})
	case errors.Is(err, store.ErrDeviceRevoked):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Device has been revoked", "code": "device_revoked"})
	case errors.Is(err, store.ErrPhoneWriterScope), errors.Is(err, store.ErrPhoneWriterInactive), errors.Is(err, store.ErrPhoneWriterTaken), errors.Is(err, store.ErrPhoneWriterMoved):
		s.refusePhoneWriter(w, err)
	case errors.Is(err, store.ErrEventHasGuests):
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "This event has guests: change it where they can be told", "code": "event_has_guests"})
	case errors.Is(err, store.ErrMessageIDUsed):
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "Message ID already used", "code": "message_id_used"})
	case errors.As(err, new(store.InviteLimitError)), errors.As(err, new(store.InviteByteLimitError)):
		s.writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": err.Error(), "code": "invite_limit"})
	case errors.As(err, new(store.NotToldLimitError)):
		s.writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": err.Error(), "code": "not_told_limit"})
	case errors.Is(err, store.ErrForbidden):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Insufficient calendar authority", "code": "forbidden"})
	case errors.Is(err, store.ErrShareRefused):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Key share refused", "code": "share_refused"})
	case errors.Is(err, store.ErrSharingClosed):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Sharing personal calendars isn't available yet", "code": "sharing_unavailable"})
	case errors.Is(err, store.ErrPreconditionFailed), errors.Is(err, store.ErrAlreadyExists):
		s.writeJSON(w, http.StatusPreconditionFailed, map[string]string{"error": "Precondition failed", "code": "conflict"})
	case errors.Is(err, store.ErrSyncTokenExpired):
		s.writeJSON(w, http.StatusGone, map[string]string{"error": "Sync token expired", "code": "sync_token_expired"})
	case errors.Is(err, store.ErrStorageGrantUnanswered), errors.Is(err, store.ErrQuotaExceeded):
		s.writeAPIError(w, quotaAPIError(err))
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
	if !store.ValidCalendarID(id) {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "A calendar ID is 1 to 64 letters, digits, dots, dashes and underscores", "code": "invalid_id"})
		return
	}
	if s.hosted() && !store.RandomCalendarID(id) {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "A calendar ID is a random UUID", "code": "invalid_id"})
		return
	}
	// EE3: only the sealed part names the calendar; a readable slug would be a second name.
	if slug := strings.TrimSpace(req.Slug); slug != "" && slug != id {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "A calendar's slug is its ID; its name is sealed", "code": "plaintext_refused"})
		return
	}
	slug := id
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
	if !access.CanSealName(cal, role) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Insufficient calendar authority", "code": "forbidden"})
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
	if err := s.store.E2EE().UpdateSealedCalendarMetadata(r.Context(), org, cal.ID, req.SealedMetadata, writerCheck(user, cal, role, access.CanSealName)); err != nil {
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
	// WorkerKeys are the wraps of the worker keys the parts name (EE4(3)): a feed, room,
	// meeting or booking part opens only through its worker key, wrapped to a key version.
	WorkerKeys []e2eeWorkerKeyView `json:"worker_keys,omitempty"`
}

type e2eeWorkerKeyView struct {
	ID         string `json:"id"`
	KeyVersion uint64 `json:"key_version"`
	Wrapped    []byte `json:"wrapped"`
}

// workerKeyViews are the wraps of the worker keys sealed's parts name.
func (s *Server) workerKeyViews(ctx context.Context, calendarID string, sealed []byte) ([]e2eeWorkerKeyView, error) {
	parts, err := contentkey.DecodePartsV2(sealed)
	if err != nil {
		return nil, nil // a skeleton-only object names none
	}
	var ids []string
	for _, p := range parts {
		if p.Ref == contentkey.RefWorker {
			ids = append(ids, p.WorkerKey)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	wraps, err := s.store.Calendars().WorkerWraps(ctx, calendarID, ids)
	if err != nil {
		return nil, err
	}
	out := make([]e2eeWorkerKeyView, 0, len(wraps))
	for _, id := range ids {
		if w, ok := wraps[id]; ok {
			out = append(out, e2eeWorkerKeyView{ID: w.ID, KeyVersion: w.Version, Wrapped: w.Wrapped})
			delete(wraps, id)
		}
	}
	return out, nil
}

func (s *Server) readableSealedCalendar(w http.ResponseWriter, r *http.Request) (store.OrgID, *store.Calendar) {
	user := sessionUser(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return "", nil
	}
	org := store.OrgOf(user)
	calID := r.PathValue("id")
	cal, role, err := s.resolveE2EECalendarRole(r.Context(), org, user, calID)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return "", nil
	}
	if !role.CanRead() {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found", "code": "not_found"})
		return "", nil
	}
	return org, cal
}

func (s *Server) handleE2EEListObjects(w http.ResponseWriter, r *http.Request) {
	org, cal := s.readableSealedCalendar(w, r)
	if cal == nil {
		return
	}
	names, more, err := s.store.E2EE().ListSealedObjectNames(r.Context(), org, cal.ID, r.URL.Query().Get("after"), parsePageLimit(r))
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"names": names, "has_more": more})
}

func (s *Server) handleE2EEGetObject(w http.ResponseWriter, r *http.Request) {
	org, cal := s.readableSealedCalendar(w, r)
	if cal == nil {
		return
	}
	name := r.PathValue("name")
	obj, err := s.store.E2EE().GetSealedObject(r.Context(), org, cal.ID, name)
	if err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	workers, err := s.workerKeyViews(r.Context(), cal.ID, obj.Sealed)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	w.Header().Set("ETag", obj.ETag)
	s.writeJSON(w, http.StatusOK, e2eeObjectView{
		WorkerKeys:   workers,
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
	// FoldInboxID files this scheduling-inbox item with the write (E2EE P5): the client folded
	// it (clientitip.FoldTarget) and re-sealed it under the calendar key.
	FoldInboxID string `json:"fold_inbox_id,omitempty"`
	// Meeting turns the event's KyMessages room on or off (E2EE P6, EE15), as the web editor's
	// switch does: the server then writes the room link as a meeting part, never the title.
	Meeting *bool `json:"meeting,omitempty"`
}

// sealedObject is req as the row user's client asks to store, with its decoded skeleton; nil once it
// has answered why not.
func (s *Server) sealedObject(w http.ResponseWriter, calendarID, name string, user *store.User, req *e2eePutObjectRequest) (*store.CalendarObject, *ical.Calendar) {
	if len(req.Sealed) == 0 || bytes.HasPrefix(req.Sealed, []byte("KCP1")) {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Format v2 sealed payload required", "code": "plaintext_refused"})
		return nil, nil
	}
	skelBytes := []byte(req.Skeleton)
	parsed, overrides, err := skeleton.ParseAndValidateV2(skelBytes)
	if err != nil {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Skeleton failed EE3 allowlist validation", "code": "plaintext_refused"})
		return nil, nil
	}
	parts, err := contentkey.DecodePartsV2(req.Sealed)
	if err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid KCP2 part list", "code": "invalid_parts"})
		return nil, nil
	}
	obj, err := scheduling.Prepare(calendarID, name, parsed, skelBytes)
	if err != nil {
		if errors.Is(err, scheduling.ErrTooLarge) {
			s.writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "Object exceeds maximum size", "code": "too_large"})
			return nil, nil
		}
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Invalid iCalendar skeleton", "code": "invalid_skeleton"})
		return nil, nil
	}
	obj.Sealed = req.Sealed
	obj.PreValidatedV2 = store.NewPreValidatedV2(obj.Data, obj.Sealed, overrides, parts)
	obj.WriterID = user.ID
	obj.FoldInboxID = strings.TrimSpace(req.FoldInboxID)
	return obj, parsed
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
	by, phone := phoneWrite(r.Context())
	if phone && !access.CanEditEvents(cal, role) {
		s.refusePhoneWriter(w, store.ErrPhoneWriterScope)
		return
	}
	if !access.CanEditEvents(cal, role) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Write permission required", "code": "forbidden"})
		return
	}
	var req e2eePutObjectRequest
	if phone {
		if !decodePhonePut(r, &req) {
			s.refusePhoneWriter(w, store.ErrPhoneWriterScope)
			return
		}
	} else if !decodeE2EEJSON(w, r, &req) {
		return
	}
	obj, parsed := s.sealedObject(w, cal.ID, name, user, &req)
	if obj == nil {
		return
	}
	var base store.PhoneBase
	if phone {
		var exact bool
		if base, exact = phoneBase(r, req.ExpectPartsVersion); !exact {
			s.phoneBaseRequired(w)
			return
		}
	}
	obj.RefuseGuests = s.hosted()
	obj.Writer = writerCheck(user, cal, role, access.CanEditEvents)
	if req.Meeting != nil {
		if obj.Component != ical.CompEvent {
			s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Only an event takes a video meeting", "code": "meetings_off"})
			return
		}
		if s.hosted() && *req.Meeting && !s.sealedMeetings {
			s.writeJSON(w, http.StatusConflict, map[string]string{"error": "Video meetings aren't available yet", "code": bookingLater})
			return
		}
		prev, err := s.store.Calendars().GetObject(r.Context(), cal.ID, name)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.writeE2EEStoreError(w, err)
			return
		}
		if err != nil {
			prev = nil
		}
		sw, apiErr := s.meetingSwitch(r.Context(), cal, prev, parsed, req.Meeting)
		if apiErr != nil {
			s.writeAPIError(w, apiErr)
			return
		}
		obj.Meeting = sw
	}
	ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))
	ifNoneMatch := strings.TrimSpace(r.Header.Get("If-None-Match")) == "*"
	var created bool
	err = store.RetryStorageRefresh(r.Context(), func() error {
		var perr error
		if phone {
			created, perr = s.store.E2EE().PutPhoneObject(r.Context(), org, by, obj, base, s.objectLimits())
			return perr
		}
		created, perr = s.store.E2EE().PutSealedObject(r.Context(), org, obj, ifMatch, ifNoneMatch, req.ExpectPartsVersion, s.objectLimits())
		return perr
	})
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
	by, phone := phoneWrite(r.Context())
	if phone && !access.CanEditEvents(cal, role) {
		s.refusePhoneWriter(w, store.ErrPhoneWriterScope)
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
	writer := writerCheck(user, cal, role, access.CanEditEvents)
	if phone {
		base, exact := phoneBase(r, expectVer)
		if !exact {
			s.phoneBaseRequired(w)
			return
		}
		err = s.store.E2EE().DeletePhoneObject(r.Context(), org, by, cal.ID, name, base, writer)
	} else {
		err = s.store.E2EE().DeleteSealedObject(r.Context(), org, cal.ID, name, ifMatch, expectVer, writer)
	}
	if err != nil {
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
	// A mailed message's: its sender, how far KyPost checked that (contentkey.ProofSender and the
	// others), and the inbox key it is sealed to. A client needs all of it to open the message.
	MailFrom        string `json:"mail_from,omitempty"`
	Proof           string `json:"proof,omitempty"`
	InboxKeyVersion uint64 `json:"inbox_key_version,omitempty"`
	InboxKeyHash    string `json:"inbox_key_hash,omitempty"`
	// Signed is KyPost's signature over the message and its arrival (filedSignature). The client checks it.
	Signed json.RawMessage `json:"signed,omitempty"`
}

func (s *Server) handleE2EEListInbox(w http.ResponseWriter, r *http.Request) {
	user := sessionUser(r.Context())
	if user.Role == "admin" {
		s.writeError(w, http.StatusForbidden, "Administrator accounts cannot use calendars")
		return
	}
	org := store.OrgOf(user)
	var after *store.InboxCursor
	if q := r.URL.Query().Get("after"); q != "" {
		at, id, ok := strings.Cut(q, "_")
		t, err := time.Parse(time.RFC3339Nano, at)
		if !ok || err != nil {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid after", "code": "bad_query"})
			return
		}
		after = &store.InboxCursor{CreatedAt: t, ID: id}
	}
	limit := parsePageLimit(r)
	items, err := s.store.E2EE().ListSchedulingInbox(r.Context(), org, user.ID, after, limit)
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

			MailFrom:        it.MailFrom,
			Proof:           it.Proof,
			InboxKeyVersion: it.InboxKeyVersion,
			InboxKeyHash:    it.InboxKeyHash,
			Signed:          json.RawMessage(it.Signed),
		}
	}
	page := map[string]any{"items": out}
	if len(items) == limit {
		last := items[limit-1]
		page["next"] = last.CreatedAt.UTC().Format(time.RFC3339Nano) + "_" + last.ID // give it back as "after"
	}
	s.writeJSON(w, http.StatusOK, page)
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

// maxEventUID bounds the UID (with the date) a mailed answer names; RFC 7986 asks for less than 256.
const maxEventUID = 1024

type e2eeOutboxRequest struct {
	Recipient      string `json:"recipient"`
	Method         string `json:"method"`
	UID            string `json:"uid"`
	RecurrenceID   string `json:"recurrence_id,omitempty"`
	MessageID      string `json:"message_id"`
	DedupeKey      string `json:"dedupe_key,omitempty"`
	Skeleton       string `json:"skeleton,omitempty"`
	EnvelopeRecord []byte `json:"envelope_record,omitempty"`
	Sealed         []byte `json:"sealed,omitempty"`
	// KyPost is set for external mail sealed to KyPost's pinned sending key (EE10): the cell and
	// key version the client sealed to and the expiry it bound.
	KyPost *e2eeKyPostFields `json:"kypost,omitempty"`
}

type e2eeKyPostFields struct {
	Cell       string `json:"cell"`
	KeyVersion uint64 `json:"key_version"`
	Class      string `json:"class"`
	Expires    int64  `json:"expires"`
}

// skeletonUID is the one UID every component of a skeleton carries, or "" for none or several.
func skeletonUID(cal *ical.Calendar) string {
	uid := ""
	for _, c := range cal.Children {
		if c.Name != ical.CompEvent && c.Name != ical.CompToDo {
			continue
		}
		p := c.Props.Get(ical.PropUID)
		if p == nil || (uid != "" && p.Value != uid) {
			return ""
		}
		uid = p.Value
	}
	return uid
}

func outboxRefused(code, msg string) error { return &e2eeOutboxError{code: code, msg: msg} }

type e2eeOutboxError struct{ code, msg string }

func (e *e2eeOutboxError) Error() string { return e.msg }

// checkOutboxRecord checks that a client's signed record is the message it says it is (E2EE P5):
// this org's, from the caller, to the recipient's account (or, skeleton-only, to the address of
// an account that has no inbox key yet), for the request's method, UID, RECURRENCE-ID and
// message ID, over this skeleton and this ciphertext. The server checks bindings, not
// signatures: the recipient's client verifies those.
func (s *Server) checkOutboxRecord(ctx context.Context, org store.OrgID, caller *store.User, req *e2eeOutboxRequest, skel []byte) (string, *store.User, error) {
	rec, err := contentkey.DecodeRecord(req.EnvelopeRecord)
	if err != nil || rec.Scope != string(org) {
		return "", nil, outboxRefused("bad_record", "The record is not this organization's signed record")
	}
	to, ok := itip.ParseAddress(req.Recipient)
	if !ok {
		return "", nil, outboxRefused("bad_recipient", "The recipient is not a calendar address")
	}
	recipient, err := s.store.Users().CalendarUser(ctx, org, to.Email())
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", nil, err // a failed lookup is retried, never read as "no such account"
	}
	if err != nil || recipient.Role == "admin" || store.OrgOf(recipient) != org {
		return "", nil, outboxRefused("unknown_recipient", "The recipient is not an account in this organization")
	}
	cal, err := ical.NewDecoder(bytes.NewReader(skel)).Decode()
	if err != nil {
		return "", nil, outboxRefused("invalid_skeleton", "Invalid iCalendar skeleton")
	}
	method := ""
	if p := cal.Props.Get(ical.PropMethod); p != nil {
		method = strings.ToUpper(p.Value)
	}
	if method != req.Method || skeletonUID(cal) != req.UID {
		return "", nil, outboxRefused("bad_record", "The skeleton is not the message the request names")
	}
	sealedHash := []byte(nil)
	if len(req.Sealed) > 0 {
		h := sha256.Sum256(req.Sealed)
		sealedHash = h[:]
	}
	field := func(n string) string { return string(rec.Field(n)) }
	switch rec.Type {
	case contentkey.TypeEnvelope:
		if req.Method == itip.MethodReply || field("sender account") != caller.ID || field("method") != req.Method ||
			field("UID") != req.UID || field("RECURRENCE-ID") != req.RecurrenceID || field("message ID") != req.MessageID ||
			field("provenance") != "client" || !bytes.Equal(rec.Field("skeleton hash"), contentkey.SkeletonHash(skel)) ||
			!bytes.Equal(rec.Field("ciphertext hash"), sealedHash) {
			return "", nil, outboxRefused("bad_record", "The envelope does not bind this message")
		}
		if s.hosted() && field("completes") != "" {
			// Outbox submissions can omit a request proof. Resolve the record signer
			// itself, from the sender's verified chain, before accepting a completion.
			chains, err := s.verifiedAccountChains(ctx, org, caller.ID)
			if err != nil {
				return "", nil, err
			}
			if len(rec.Sigs) != 1 || chains == nil || chains.devices == nil || chains.devices.VerifyLive(rec, true) != nil {
				return "", nil, outboxRefused("bad_record", "A verified device must sign a completion")
			}
		}
		// A copy is bound to its organizer (EE8): an organizer's message names the caller.
		if org, ok := itip.Organizer(cal); !ok || !strings.EqualFold(org.Email(), caller.Email) {
			return "", nil, outboxRefused("bad_record", "The caller is not the message's ORGANIZER")
		}
		switch field("recipient account") {
		case recipient.ID:
		case string(to):
			if len(req.Sealed) != 0 { // only a skeleton-only envelope names an address
				return "", nil, outboxRefused("bad_record", "The envelope does not bind this recipient")
			}
		default:
			return "", nil, outboxRefused("bad_record", "The envelope does not bind this recipient")
		}
		return store.OutboxEnvelope, recipient, nil
	case contentkey.TypeReply:
		if req.Method != itip.MethodReply || field("attendee account") != caller.ID || field("organizer account") != recipient.ID ||
			field("UID") != req.UID || field("RECURRENCE-ID") != req.RecurrenceID || !bytes.Equal(rec.Field("comment hash"), sealedHash) {
			return "", nil, outboxRefused("bad_record", "The reply does not bind this message")
		}
		// Its reader looks up whom it names: an answer names the caller and nobody else.
		if from, err := itip.Guests(cal); err != nil || len(from) != 1 || !strings.EqualFold(from[0].Email(), caller.Email) {
			return "", nil, outboxRefused("bad_record", "The caller is not the reply's ATTENDEE")
		}
		return store.OutboxReply, recipient, nil
	}
	return "", nil, outboxRefused("bad_record", "Only envelopes and replies go through the outbox")
}

// envelopeMessage checks a client-signed envelope or reply and completes msg with it: its kind,
// readable skeleton and record.
func (s *Server) envelopeMessage(ctx context.Context, org store.OrgID, caller *store.User, req *e2eeOutboxRequest, msg *store.OutboxMessage) error {
	if req.Skeleton == "" || len(req.EnvelopeRecord) == 0 {
		return outboxRefused("plaintext_refused", "A skeleton and its signed record are required")
	}
	skel := []byte(req.Skeleton)
	if err := skeleton.ValidateV2(skel); err != nil {
		return outboxRefused("plaintext_refused", "Skeleton failed EE3 allowlist validation")
	}
	kind, recipient, err := s.checkOutboxRecord(ctx, org, caller, req, skel)
	if err != nil {
		return err
	}
	msg.Kind, msg.RecipientID, msg.Body, msg.EnvelopeRecord, msg.SkeletonOnly = kind, recipient.ID, skel, req.EnvelopeRecord, len(req.Sealed) == 0
	return nil
}

func (s *Server) writeOutboxError(w http.ResponseWriter, err error) {
	var oe *e2eeOutboxError
	if errors.As(err, &oe) {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": oe.msg, "code": oe.code})
		return
	}
	s.writeE2EEStoreError(w, err)
}

// handleE2EESubmitOutbox queues one client-sealed scheduling message (E2EE P5, EE8, EE10, EE23):
// an envelope or reply to an account in the org, delivered to its scheduling inbox, or external
// mail sealed to KyPost's pinned sending key, handed to KyPost. The client's random message ID
// is the dedupe key; nothing readable beyond the skeleton is stored, and a payload is gone at
// delivery or at its expiry, at most 24 hours.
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
	if req.Recipient == "" || req.Method == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "recipient and method are required", "code": "bad_body"})
		return
	}
	if !contentkey.ValidKyPostMessageID(req.MessageID) || (req.DedupeKey != "" && req.DedupeKey != req.MessageID) {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "message_id must be the client's random ID: 22 to 64 base64url characters, and the dedupe key", "code": "bad_message_id"})
		return
	}
	if s.hosted() && req.Method != itip.MethodReply {
		// An organizer's message goes only together with the event it is about, where every guest is accounted for (handleE2EEPutGuests).
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "An event's guests are told when the event is saved", "code": "guests_route"})
		return
	}
	if s.hosted() {
		if err := s.addressHolds(r.Context(), user); err != nil {
			s.writeGuestError(w, err)
			return
		}
	}
	now := time.Now().UTC()
	exp := now.Add(store.E2EEOutboxTTL)
	msg := &store.OutboxMessage{
		ID:          "out_" + uuid.NewString(),
		DedupeKey:   store.OutboxKey(user.ID, req.MessageID),
		SenderID:    user.ID,
		Recipient:   req.Recipient,
		Method:      req.Method,
		MessageID:   req.MessageID,
		Sealed:      req.Sealed,
		NextAttempt: now,
		ExpiresAt:   &exp,
	}
	if req.KyPost != nil {
		to, err := mailMessage(&req, msg, now)
		if event := req.UID + req.RecurrenceID; err == nil && (strings.TrimSpace(req.UID) == "" || len(event) > maxEventUID || strings.ContainsFunc(event, unicode.IsControl)) {
			err = outboxRefused("bad_kypost", "The UID of the event is required")
		}
		if err == nil {
			err = s.outsideOrg(r.Context(), org, to)
		}
		if err != nil {
			s.writeOutboxError(w, err)
			return
		}
		// A newer answer replaces one that still waits; an answer for one date is about that date alone.
		msg.EventUID = req.UID
		if req.RecurrenceID != "" {
			msg.EventUID += "\n" + req.RecurrenceID
		}
	} else {
		if err := s.envelopeMessage(r.Context(), org, user, &req, msg); err != nil {
			s.writeOutboxError(w, err)
			return
		}
	}
	if err := s.store.E2EE().SubmitSealedOutbox(r.Context(), org, msg, s.objectLimits()); err != nil {
		s.writeE2EEStoreError(w, err)
		return
	}
	s.writeJSON(w, http.StatusAccepted, map[string]any{
		"id":         msg.ID,
		"message_id": req.MessageID,
		"expires_at": *msg.ExpiresAt,
	})
}

// mailMessage checks external mail sealed to KyPost (EE10) and completes msg with it: sealed bytes and
// nothing readable, a pinned key version, an expiry at most 24 hours (and KyPost's 5 minutes) ahead and
// one of KyPost's methods. The server never re-seals; KyPost refuses the payload if any field the client
// bound changes. The caller checks that the recipient is outside (outsideOrg).
func mailMessage(req *e2eeOutboxRequest, msg *store.OutboxMessage, now time.Time) (itip.Address, error) {
	k := req.KyPost
	if len(req.Sealed) == 0 || req.Skeleton != "" || len(req.EnvelopeRecord) != 0 {
		return "", outboxRefused("plaintext_refused", "External mail is sealed to KyPost and carries nothing readable")
	}
	if k.Cell == "" || k.KeyVersion == 0 || k.KeyVersion > 1<<53 || k.Class != contentkey.ClassOutside || len(req.Sealed) > contentkey.MaxKyPostSealed {
		return "", outboxRefused("bad_kypost", "A KyPost cell, key version and class are required")
	}
	expires := time.Unix(k.Expires, 0).UTC()
	if !expires.After(now) || expires.After(now.Add(store.E2EEOutboxTTL+store.KyPostExpirySlack)) {
		return "", outboxRefused("bad_kypost", "The expiry must be in the next 24 hours")
	}
	switch req.Method {
	case itip.MethodRequest, itip.MethodCancel, itip.MethodReply:
	default:
		return "", outboxRefused("bad_kypost", "KyPost sends REQUEST, CANCEL and REPLY")
	}
	to, ok := itip.ParseAddress(req.Recipient)
	if !ok {
		return "", outboxRefused("bad_recipient", "The recipient is not a calendar address")
	}
	msg.Kind, msg.Recipient, msg.Cell, msg.KeyVersion, msg.Class, msg.ExpiresAt = store.OutboxKyPost, string(to), k.Cell, k.KeyVersion, k.Class, &expires
	msg.Method, msg.Sealed, msg.Body = req.Method, req.Sealed, []byte{} // nothing readable
	return to, nil
}

// outsideOrg refuses an org's own address as external mail, whatever a client says (EE23): only a lookup
// that finds no account lets the message out, and a failed one refuses it for a retry.
func (s *Server) outsideOrg(ctx context.Context, org store.OrgID, to itip.Address) error {
	_, err := s.store.Users().CalendarUser(ctx, org, to.Email())
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return outboxRefused("internal_recipient", "The recipient is in this organization: send an envelope")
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
