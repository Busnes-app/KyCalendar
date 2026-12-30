package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"

	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// directoryReplay keeps KyIdentity's directory event IDs apart from KyPost's in the shared guard.
// The guard must forget: a refused event's retry has to be applied, not acknowledged as a replay.
type directoryReplay struct{ inner syncauth.Forgetter }

func (d directoryReplay) Check(id string, at time.Time) error {
	return d.inner.Check("directory:"+id, at)
}

func (d directoryReplay) Forget(id string) { d.inner.Forget("directory:" + id) }

// directoryUser is the part of KyIdentity's signed SCIM User body this receiver reads.
type directoryUser struct {
	ID          string `json:"id"`
	Active      *bool  `json:"active"`
	OrgID       string `json:"org_id"`
	Reason      string `json:"ky_reason"`
	EventAt     any    `json:"ky_event_at"`
	UserName    string `json:"userName"`
	DisplayName string `json:"displayName"`
	Emails      []struct {
		Value   string `json:"value"`
		Type    string `json:"type"`
		Primary bool   `json:"primary"`
	} `json:"emails"`
	Meta struct {
		Version string `json:"version"`
	} `json:"meta"`
}

// handleTenantDirectory is a multi-tenant install's directory receiver (tenancy spec, Directory
// webhook): KyIdentity's syncauth-signed SCIM User bodies under the connector secret. It takes
// access away, and gives back only what it took: an activation lifts a pause, or returns an account
// a removal ended, with its calendars and shares and without its old sign-ins.
//
// An inactive update whose ky_reason is org_not_active (this app is off for the org or for everyone)
// pauses the account and revokes nothing, if org_id is the account's own; else it is a removal.
// Removals apply whatever the body's org and profile; a profile change applies, and erasure deletes the account's
// data, only when org_id is the account's own. It never creates an account (the first sign-in does) and
// never activates one that something other than its removals ended, an erasure included.
//
// Every event it acts on or ignores answers 204, so KyIdentity stops retrying. An activation that is
// after a pause or a removal by its number or by the second it was signed in, but not by both, answers
// 503, as only a current one is sent again; so does one with an address or username another account still
// has, which a removal ignores. A replay takes access away again (it is idempotent), so a
// retry racing a first delivery that then fails loses nothing; but no removal from before the activation
// in force applies, a replay's profile write is skipped, and it pauses or lifts a pause only if nothing
// newer did.
func (s *Server) handleTenantDirectory(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, (64<<10)+1))
	if err != nil || len(raw) > 64<<10 {
		s.directoryBodyFailed(w, err, "Invalid directory body")
		return
	}
	secret := []byte(s.config.SSO.KySignOnHMACSecret)
	if len(secret) < syncauth.MinKeyBytes {
		s.directoryUnavailable(w, "credential unavailable")
		return
	}
	guard := directoryReplay{s.directoryReplay}
	h := syncauth.FromRequest(r)
	event, err := syncauth.Verify(secret, h, raw, syncauth.Options{Replay: guard})
	replayed := errors.Is(err, syncauth.ErrReplay) // signed and fresh: Verify checks those first
	switch {
	case replayed:
		at, _ := time.Parse(time.RFC3339, h.Timestamp) // Verify parsed it before
		event = syncauth.Event{Type: h.EventType, ID: h.EventID, At: at}
	case errors.Is(err, syncauth.ErrReplayGuardFull):
		s.directoryUnavailable(w, "replay guard full")
		return
	case err != nil:
		s.writeError(w, http.StatusUnauthorized, "Invalid directory signature")
		return
	}
	forget := func() {
		if !replayed { // the ID is the first delivery's to keep or release
			guard.Forget(event.ID) // KyIdentity's retry is applied, not taken for a replay
		}
	}
	fail := func(status int, msg string) { forget(); s.writeError(w, status, msg) }
	unavailable := func() { forget(); s.directoryUnavailable(w, "store failed") }
	outOfOrder := func() { forget(); s.directoryUnavailable(w, "directory update out of order") } // a current one is sent again, signed anew
	var in directoryUser
	if json.Unmarshal(raw, &in) != nil || in.ID == "" || len(in.ID) > 256 {
		fail(http.StatusBadRequest, "Invalid directory resource")
		return
	}
	removal, pause := false, false
	switch event.Type {
	case "user.deactivated", "user.deleted", "user.erased":
		removal = true
	case "user.created", "user.updated":
		if in.Active == nil {
			fail(http.StatusBadRequest, "Invalid directory resource")
			return
		}
		pause = !*in.Active && in.Reason == store.ReasonOrgNotActive
		removal = !*in.Active && !pause
	case "user.mfa_reset":
	default:
		fail(http.StatusBadRequest, "Unsupported directory event")
		return
	}

	ctx := r.Context()
	bound, err := sso.Bound(ctx, s.store.Settings())
	if err != nil {
		unavailable()
		return
	}
	users := s.store.Users()
	order := store.DirectoryOrder{Revision: in.revision(), Signed: event.At, Replay: replayed, Deleted: event.Type == "user.deleted"}
	u, err := s.directoryAccount(ctx, bound, in.ID)
	if err == nil && u == nil {
		// No account here yet, but a first sign-in may be under way: it must not make one.
		switch {
		case removal || pause:
			err = users.EndUnknownSubject(ctx, bound, in.ID, store.OrgID(in.OrgID), event.Type == "user.deleted" || event.Type == "user.erased", order)
		case event.Type != "user.mfa_reset":
			err = users.ReviveUnknownSubject(ctx, bound, in.ID, store.OrgID(in.OrgID), order)
		}
		switch {
		case err == nil:
			w.WriteHeader(http.StatusNoContent)
			return
		case errors.Is(err, store.ErrOutOfOrder):
			outOfOrder()
			return
		case errors.Is(err, store.ErrSubjectExists): // that sign-in was faster
			u, err = s.directoryAccount(ctx, bound, in.ID)
		}
	}
	if err != nil || u == nil {
		unavailable()
		return
	}
	own := in.OrgID != "" && in.OrgID == string(store.OrgOf(u))
	if !own {
		details := "reason=no_org event=" + event.Type
		if in.OrgID != "" {
			details = "org=" + string(store.OrgOf(u)) + " token_org=" + in.OrgID + " event=" + event.Type
		}
		_ = s.store.Audit().LogAudit(ctx, &store.AuditRecord{UserID: u.ID, Action: "sso.webhook_org_mismatch", Details: details, IPAddress: s.hashIP(r)})
	}
	if pause && !own { // another org's stop is not this account's: a plain removal
		pause, removal = false, true
	}
	switch {
	case event.Type == "user.erased" && own: // Delete everything
		err = s.eraseAccount(ctx, u.ID)
	case event.Type == "user.mfa_reset":
		err = users.EndSSOSignIns(ctx, u.ID, eventTime(in.EventAt))
	case event.Type == "user.erased": // another org's, or none: the data stays, but no activation gives it back
		err = users.RevokeErasedSSOUser(ctx, u.ID)
	case removal:
		err = users.EndSSOUser(ctx, u.ID, order)
	case pause:
		err = users.PauseSSOUser(ctx, u.ID, order)
	default:
		// The body cannot see app roles: an administrator re-proves the role at the next sign-in.
		if u.Role == "admin" {
			err = users.RevokeSSOUser(ctx, u.ID, false)
		}
		if err == nil && own {
			err = users.ResumeSSOUser(ctx, u.ID, order)
		}
		// Neither a replay nor an update older than the last one rewrites the profile, and the store gives no
		// deleted person's account its name back.
		if err == nil && own && !replayed {
			err = s.setMailbox(ctx, u, in.UserName, in.DisplayName, in.mailbox(), 0, in.revision()) // somebody else has the address or username: sent again, until their own update has come
		}
	}
	// People go on seeing somebody disabled, so the username follows here too. Their access has ended by now, and a
	// name that another account has never makes KyIdentity send that again.
	if (removal || pause) && in.Active != nil && err == nil && own && !replayed {
		if err = s.setMailbox(ctx, u, in.UserName, "", "", 0, in.revision()); profileTaken(err) {
			err = nil
		}
	}
	if errors.Is(err, store.ErrOutOfOrder) {
		outOfOrder()
		return
	}
	if profileTaken(err) {
		forget()
		s.directoryUnavailable(w, "address or username in use")
		return
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		unavailable()
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// eraseAccount first ends access durably and closes the account's KyMessages video meetings
// before deleting the user row. Name, address and queued messages go with the access. A failed close or handover must not leave an erased identity
// signed in or drop unclosed rooms while KyIdentity retries the erasure.
func (s *Server) eraseAccount(ctx context.Context, id string) error {
	if err := s.store.Users().RevokeErasedSSOUser(ctx, id); err != nil {
		return err
	}
	if err := s.closeUserMeetings(ctx, id); err != nil {
		return err
	}
	return s.store.Users().DeleteUser(ctx, id)
}

// revision is KyIdentity's number for this change of the person, the same on every delivery of it; 0
// when the body has none.
func (in directoryUser) revision() int64 {
	n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(in.Meta.Version, `W/"`), `"`), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// primaryEmail is what the person signs in with. Only a single-tenant install reads it.
func (in directoryUser) primaryEmail() string {
	for _, e := range in.Emails {
		if e.Primary {
			return e.Value
		}
	}
	return ""
}

// mailbox is the person's mailbox address. The primary entry is what they sign in with, and not read.
func (in directoryUser) mailbox() string {
	for _, e := range in.Emails {
		if e.Type == "mailbox" {
			return e.Value
		}
	}
	return ""
}

// directoryAccount is the local account KyIdentity's subject sub signs in as on the bound
// issuer, or nil.
func (s *Server) directoryAccount(ctx context.Context, bound, sub string) (*store.User, error) {
	for _, provider := range []string{"kysignon", "scim", "oidc"} { // a row a KyIdentity login adopted keeps its provider
		got, err := s.store.Users().GetUserBySSO(ctx, provider, sub)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if err == nil && got.SSOIssuer == bound {
			return got, nil
		}
	}
	return nil, nil
}
