package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"github.com/google/uuid"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kycalendar/internal/calpart"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/kypost"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// KyPost's half of E2EE scheduling (its docs/calendar-sealed-send-v2.md; KyCalendar's side is
// docs/KYPOST-SEALED-SCHEDULING.md): which inbox key KyPost seals a mailed message to (4a), the
// sealed message itself (4b), and the hand-off when an account's key is set or replaced (4d).

// inboxKeyPerUser bounds KyPost's inbox-key lookups for one account per hour: one per mailed
// invitation and one per 15-minute safety-net tick.
const inboxKeyPerUser = 120

// inboxKeyAnswer is 4a's answer for an enrolled account.
type inboxKeyAnswer struct {
	Enrolled        bool   `json:"enrolled"`
	Cell            string `json:"cell,omitempty"`
	OrgID           string `json:"org_id,omitempty"`
	Account         string `json:"account,omitempty"`
	InboxKeyVersion uint64 `json:"inbox_key_version,omitempty"`
	InboxKey        []byte `json:"inbox_key,omitempty"`
	InboxKeyHash    string `json:"inbox_key_hash,omitempty"`
}

// currentInboxKey is the inbox key version and public key of the account's single verified head
// bundle. No bundle, or a forked chain (a key change the account hasn't settled), is none: KyPost
// holds the invitation until there is one.
func (s *Server) currentInboxKey(ctx context.Context, org store.OrgID, userID string) (uint64, []byte, error) {
	acct, err := s.verifiedAccountChains(ctx, org, userID)
	if err != nil || acct == nil || acct.bundles == nil {
		return 0, nil, err
	}
	head, ok := acct.bundles.Head()
	if !ok {
		return 0, nil, nil
	}
	v, key := head.FieldInt("inbox key version"), head.Field("inbox public key")
	if v == 0 || len(key) == 0 {
		return 0, nil, nil
	}
	return v, key, nil
}

// handleKyPostInboxKey answers KyPost's 4a: the account's current inbox key, read from its
// verified bundle chain, or enrolled false. A KyCalendar without hosted E2EE answers 404 with a
// body other than no_user, so KyPost forwards in plaintext as before.
func (s *Server) handleKyPostInboxKey(w http.ResponseWriter, r *http.Request) {
	if !s.hosted() {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "End-to-end encryption is off", "code": "e2ee_off"})
		return
	}
	var in struct{ kypost.User }
	u, ok := s.kypostPeerRequest(w, r, kypost.EventInboxKey, "inboxkey:", inboxKeyPerUser, &in, func() kypost.User { return in.User })
	if !ok {
		return
	}
	org := store.OrgOf(u)
	v, key, err := s.currentInboxKey(r.Context(), org, u.ID)
	if err != nil {
		s.retryKyPost(r)
		s.writeUnavailable(w, err)
		return
	}
	if v == 0 {
		s.writeJSON(w, http.StatusOK, inboxKeyAnswer{Enrolled: false})
		return
	}
	cell, err := s.store.OrgCell(r.Context(), org)
	if err != nil {
		s.retryKyPost(r)
		s.writeUnavailable(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, inboxKeyAnswer{Enrolled: true, Cell: cell, OrgID: string(org), Account: u.ID,
		InboxKeyVersion: v, InboxKey: key, InboxKeyHash: contentkey.KyPostKeyHash(key)})
}

// filedSignature is what an account's inbox keeps of kypost.SignedArrival: what the browser needs to check
// it. The browser takes the mailbox from its own account.
type filedSignature struct {
	KeyVersion uint64 `json:"key_version"`
	ArrivedAt  uint64 `json:"arrived_at"`
	Signature  []byte `json:"signature"`
}

// handleSealedInbound files a calendar message that arrived by mail and that KyPost sealed at its edge
// (4b) in the account's scheduling inbox: the readable skeleton KyPost cut, and the whole object sealed
// to the account's inbox key, which only the account's clients open. It is unsigned mail to every client
// (EE8). Nothing here reads, keeps or logs more than the skeleton. Filing is idempotent by the event ID.
func (s *Server) handleSealedInbound(w http.ResponseWriter, r *http.Request) {
	var in kypost.SealedInbound
	u, ok := s.kypostRequest(w, r, kypost.EventInbound, &in, func() kypost.User { return in.User })
	if !ok {
		return
	}
	bad := func(text string) {
		s.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": text, "code": "bad_itip"})
	}
	sk := []byte(in.Skeleton)
	o, code := calpart.ReadSkeleton(r.Context(), sk, in.Method)
	if code == calpart.Busy {
		s.retryKyPost(r)
		s.writeUnavailable(w, r.Context().Err())
		return
	}
	cal, _, err := skeleton.ParseAndValidateV2(sk)
	if code != calpart.None || err != nil {
		bad("Not a valid sealed scheduling message")
		return
	}
	// Only an organizer speaks for their meeting: a REQUEST or CANCEL comes from its ORGANIZER, never
	// naming this account; a REPLY answers this account's own meeting.
	mine := o.Organizer == strings.ToLower(u.Email)
	if mine != (in.Method == itip.MethodReply) || (!mine && o.Organizer != in.From) {
		bad("Only an organizer speaks for their meeting")
		return
	}
	org := store.OrgOf(u)
	v, key, err := s.currentInboxKey(r.Context(), org, u.ID)
	if err != nil {
		s.retryKyPost(r)
		s.writeUnavailable(w, err)
		return
	}
	// ponytail: the contract lets the key before the current one count for 7 days, but no client can
	// replace an inbox key today, except by a reset that loses the old one. Take it here, with
	// "refresh_key", in the change that adds rotation.
	if v == 0 || v != in.InboxKeyVersion || contentkey.KyPostKeyHash(key) != in.InboxKeyHash {
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "Not the account's current inbox key", "code": "stale_key"})
		return
	}
	item := &store.SchedulingInboxItem{ID: "inb_" + uuid.NewString(), UserID: u.ID, Method: in.Method, UID: o.UID,
		RecurrenceID: skeletonRID(cal), MessageID: syncauth.FromRequest(r).EventID, Skeleton: sk, Sealed: in.Sealed, Provenance: "mail",
		MailFrom: in.From, InboxKeyVersion: v, InboxKeyHash: in.InboxKeyHash, Proof: in.Proof}
	if a := in.Signed; a != nil {
		signed, err := json.Marshal(filedSignature{a.KeyVersion, a.ArrivedAt, a.Signature})
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Internal error")
			return
		}
		item.Signed = string(signed)
	}
	switch err := s.store.E2EE().PutSchedulingInbox(r.Context(), org, item); {
	case errors.Is(err, store.ErrQuotaExceeded):
		s.retryKyPost(r)
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "The account's scheduling inbox is full", "code": "inbox_full"})
	case errors.Is(err, store.ErrInvalidSkeleton), errors.Is(err, store.ErrInvalidParts):
		bad("Not a valid sealed scheduling message")
	case err != nil:
		s.retryKyPost(r)
		s.writeUnavailable(w, err)
	default:
		s.writeJSON(w, http.StatusOK, map[string]string{"outcome": "pending"})
	}
}

// skeletonRID is the RECURRENCE-ID of a skeleton's single component, "" for a series or several.
func skeletonRID(cal *ical.Calendar) string {
	var rid string
	n := 0
	for _, c := range cal.Children {
		if c.Name != ical.CompEvent && c.Name != ical.CompToDo {
			continue
		}
		n++
		if p := c.Props.Get(ical.PropRecurrenceID); p != nil {
			rid = p.Value
		}
	}
	if n != 1 {
		return ""
	}
	return rid
}

// enrolledRetries are the waits before each attempt to tell KyPost about a new key. KyPost also asks
// 4a by itself for accounts that mail arrives for, so a lost hand-off only delays.
var enrolledRetries = []time.Duration{0, 10 * time.Second, time.Minute, 5 * time.Minute}

// notifyEnrolled tells KyPost, in the background, that a new inbox key of u was accepted (4d), so
// it asks for it. The call carries no key; a forged or repeated one only
// makes KyPost ask 4a sooner.
func (s *Server) notifyEnrolled(u *store.User, bundleHash []byte) {
	if s.kypost == nil || s.kypost.Peer() == nil {
		return
	}
	who, ok := scheduling.KyPostUser(u)
	if !ok {
		return
	}
	h := sha256.Sum256(append([]byte(u.ID+"\x00"), bundleHash...))
	id := "kycal-enrolled-" + hex.EncodeToString(h[:16])
	retries := enrolledRetries
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		var err error
		if who.OrgID, err = store.PeerOrg(ctx, s.store, u); err != nil {
			log.Printf("[KYPOST] enrollment hand-off not sent: %v", err)
			return
		}
		for _, wait := range retries {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			err = s.kypost.SendEnrolled(ctx, id, kypost.EnrolledRequest{User: who})
			if err == nil || !errors.Is(err, kypost.ErrRetry) {
				break
			}
		}
		if err != nil {
			log.Printf("[KYPOST] enrollment hand-off not delivered (KyPost asks by itself later): %v", err)
		}
	}()
}
