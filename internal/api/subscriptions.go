package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/feed"
	"github.com/Busnes-app/kycalendar/internal/store"
)

type subscriptionView struct {
	Host        string     `json:"host"`
	RefreshedAt *time.Time `json:"refreshed_at"`
	CheckedAt   *time.Time `json:"checked_at"`
	Error       string     `json:"error,omitempty"`
}

func subscriptionViewOf(sub *store.Subscription) *subscriptionView {
	return &subscriptionView{Host: sub.URLHost, RefreshedAt: sub.RefreshedAt, CheckedAt: sub.CheckedAt, Error: sub.Error}
}

// Each link is fetched by the server, so a user may try at most this many per window.
const (
	feedAttempts      = 10
	feedAttemptWindow = 15 * time.Minute
	refreshSpacing    = time.Minute
)

// loadLink checks and fetches a pasted link for calendarID and writes the error itself.
func (s *Server) loadLink(w http.ResponseWriter, r *http.Request, calendarID, raw string) (link, host string, f *feed.Fetched, objs []*store.CalendarObject, ok bool) {
	link, host, err := feed.NormalizeURL(raw)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, feed.Message(err))
		return "", "", nil, nil, false
	}
	if !s.allowAttempt(r.Context(), "feed:"+sessionUser(r.Context()).ID, feedAttempts, feedAttemptWindow) {
		w.Header().Set("Retry-After", "900")
		s.writeError(w, http.StatusTooManyRequests, "Too many links tried; wait a few minutes")
		return "", "", nil, nil, false
	}
	user, refused := sessionUser(r.Context()), false
	f, objs, err = s.feed.Load(r.Context(), func() error {
		// The body or the wait for a place may have taken long: the sign-in is checked again.
		if u, _ := s.authenticate(w, r); u == nil {
			refused = true
			return store.ErrOwnerPaused
		}
		return nil
	}, store.OrgOf(user), user.ID, calendarID, host, link, "", "")
	if refused { // answered
		return "", "", nil, nil, false
	}
	if s.feedBusy(w, err) {
		return "", "", nil, nil, false
	}
	if err != nil {
		s.writeError(w, http.StatusUnprocessableEntity, feed.Message(err))
		return "", "", nil, nil, false
	}
	return link, host, f, objs, true
}

// feedBusy reports whether err is feed.ErrBusy or a write that waited too long for another one, and then
// answers 503: the request can be repeated, and the link is not to blame.
func (s *Server) feedBusy(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, feed.ErrBusy) && !store.LockTimeout(err) {
		return false
	}
	w.Header().Set("Retry-After", "60")
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": feed.Message(feed.ErrBusy), "code": "unavailable"})
	return true
}

// ownerPaused reports whether err is store.ErrOwnerPaused, and then answers what the sign-in is told
// now: 403 org_not_active, or 503 if the pause is over already.
func (s *Server) ownerPaused(w http.ResponseWriter, r *http.Request, err error) bool {
	if !errors.Is(err, store.ErrOwnerPaused) {
		return false
	}
	if u, _ := s.authenticate(w, r); u != nil {
		s.writeUnavailable(w, err)
	}
	return true
}

// feedNotStored answers why the events of a loaded link were not stored.
func (s *Server) feedNotStored(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case s.feedBusy(w, err), s.ownerPaused(w, r, err):
	case errors.Is(err, store.ErrSubscriptionTooLarge):
		s.writeError(w, http.StatusUnprocessableEntity, feed.Message(err))
	case errors.Is(err, store.ErrQuotaExceeded):
		s.writeAPIError(w, quotaAPIError(err))
	default:
		s.writeError(w, http.StatusInternalServerError, "Failed to save the subscription")
	}
}

// notTheirs reports whether err is store.ErrNotFound: the calendar is gone, or somebody else's since the
// request began. It then answers 404 with msg.
func (s *Server) notTheirs(w http.ResponseWriter, err error, msg string) bool {
	if !errors.Is(err, store.ErrNotFound) {
		return false
	}
	s.writeError(w, http.StatusNotFound, msg)
	return true
}

// linkNotChanged answers why a change of the link was not stored.
func (s *Server) linkNotChanged(w http.ResponseWriter, r *http.Request, err error) {
	if !s.notTheirs(w, err, noSubscription) {
		s.feedNotStored(w, r, err)
	}
}

const noSubscription, noCalendar = "No such subscription", "No such calendar"

// feedWriteBudget is how long a reply that waits on a feed may take: feed.CheckTime and some more.
// The listener's WriteTimeout is sized for JSON replies.
const feedWriteBudget = 2 * time.Minute

// subscribedCalendar is the caller's subscribed calendar id; anything else answers 404.
func (s *Server) subscribedCalendar(w http.ResponseWriter, r *http.Request) (*store.Calendar, *store.Subscription) {
	c, role := s.calendarFor(w, r, r.PathValue("id"))
	if c == nil {
		return nil, nil
	}
	sub, err := s.store.Calendars().GetSubscription(r.Context(), c.ID)
	// sub is read after the role: the calendar may be somebody else's by then.
	if role != access.Owner || errors.Is(err, store.ErrNotFound) || (err == nil && sub.OwnerID != c.OwnerID) {
		s.writeError(w, http.StatusNotFound, noSubscription)
		return nil, nil
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load the subscription")
		return nil, nil
	}
	return c, sub
}

// decodeHostedSubscription reads a hosted subscription body: only the fields in dst. Anything
// else, a name or description above all, is refused ("Outside calendars", EE1, EE3).
func (s *Server) decodeHostedSubscription(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "A hosted subscription takes only a calendar ID and a link", "code": "plaintext_refused"})
		return false
	}
	return true
}

// handleCreateHostedSubscription subscribes a calendar the client created through the sync API
// (owner-signed create, sealed name) to a link: the body is the calendar ID and the URL only,
// and every fetched version is sealed to the calendar's newest key version.
func (s *Server) handleCreateHostedSubscription(w http.ResponseWriter, r *http.Request) {
	user := sessionUser(r.Context())
	var b struct {
		CalendarID string `json:"calendar_id"`
		URL        string `json:"url"`
	}
	if !s.decodeHostedSubscription(w, r, &b) {
		return
	}
	notFound := func() { s.writeError(w, http.StatusNotFound, noCalendar) }
	c, err := s.store.Calendars().GetCalendarByID(r.Context(), b.CalendarID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (c.OrgID != store.OrgOf(user) || c.OwnerKind != "user" || c.OwnerID != user.ID)) {
		notFound()
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load the calendar")
		return
	}
	link, host, f, objs, ok := s.loadLink(w, r, c.ID, b.URL)
	if !ok {
		return
	}
	sealed, err := feed.Seal(s.config.Security.EncryptionKey, link)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to save the subscription")
		return
	}
	sub := newSubscription(sealed, host, f)
	ctx := context.WithoutCancel(r.Context())
	switch err := s.store.Calendars().AttachSubscription(ctx, store.OrgOf(user), user.ID, c.ID, sub, feed.MaxPerUser); {
	case errors.Is(err, store.ErrNotFound):
		notFound()
		return
	case errors.Is(err, store.ErrQuotaExceeded):
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "You have reached the subscription limit", "code": "quota"})
		return
	case err != nil:
		s.feedNotStored(w, r, err)
		return
	}
	if err := s.storeFirst(ctx, user.ID, c.ID, objs); err != nil {
		_ = s.store.Calendars().DetachSubscription(ctx, user.ID, c.ID)
		if !s.notTheirs(w, err, noCalendar) {
			s.feedNotStored(w, r, err)
		}
		return
	}
	s.auditAction(ctx, r, "subscription.create", c.ID, "")
	v := s.viewOf(user, c, access.Owner)
	v.Subscription = subscriptionViewOf(sub)
	s.writeJSON(w, http.StatusCreated, v)
}

// newSubscription is one whose events storeFirst stores next: claimed until then, so nothing else loads it or
// changes its link.
func newSubscription(sealed, host string, f *feed.Fetched) *store.Subscription {
	now := time.Now().UTC()
	claimed := now.Add(store.SubscriptionClaim)
	return &store.Subscription{URLSealed: sealed, URLHost: host, ETag: f.ETag, LastModified: f.LastModified,
		RefreshedAt: &now, CheckedAt: &now, NextCheckAt: now.Add(feed.Interval), ClaimedUntil: &claimed}
}

// storeFirst stores the first events of a newSubscription and ends its claim.
func (s *Server) storeFirst(ctx context.Context, ownerID, calendarID string, objs []*store.CalendarObject) error {
	ctx, cancel := context.WithTimeout(ctx, feed.CheckTime)
	defer cancel()
	err := s.feed.Replace(ctx, ownerID, calendarID, objs)
	if err == nil {
		s.feed.Release(ctx, calendarID)
	}
	return err
}

func (s *Server) handleCreateSubscription(w http.ResponseWriter, r *http.Request) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(feedWriteBudget))
	if s.hosted() {
		s.handleCreateHostedSubscription(w, r)
		return
	}
	user := sessionUser(r.Context())
	var b struct {
		URL string `json:"url"`
		calendarBody
	}
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	err := b.check()
	if err == nil && b.Name == nil {
		err = errors.New("Name is required")
	}
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := ""
	if b.Name != nil {
		name = *b.Name
	}
	c := &store.Calendar{ID: "cal_" + uuid.NewString(), OwnerKind: "user", OwnerID: user.ID, Slug: "s-" + crypto.RandomHex(4), Name: name}
	if b.Color != nil {
		c.Color = *b.Color
	}
	if b.Description != nil {
		c.Description = *b.Description
	}
	link, host, f, objs, ok := s.loadLink(w, r, c.ID, b.URL)
	if !ok {
		return
	}
	sealed, err := feed.Seal(s.config.Security.EncryptionKey, link)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to save the subscription")
		return
	}
	sub := newSubscription(sealed, host, f)
	// Detached: a dropped connection must not leave a calendar without its events.
	ctx := context.WithoutCancel(r.Context())
	err = s.store.Calendars().CreateSubscribedCalendar(ctx, c, sub, s.config.Calendar.MaxCalendarsPerUser, feed.MaxPerUser)
	switch {
	case errors.Is(err, store.ErrQuotaExceeded):
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "You have reached the calendar or subscription limit", "code": "quota"})
		return
	case err != nil:
		s.feedNotStored(w, r, err)
		return
	}
	if err := s.storeFirst(ctx, user.ID, c.ID, objs); err != nil {
		_ = s.store.Calendars().DeleteCalendar(ctx, c.ID)
		s.feedNotStored(w, r, err)
		return
	}
	s.auditAction(ctx, r, "subscription.create", c.ID, "")
	v := s.viewOf(user, c, access.Owner)
	v.Subscription = subscriptionViewOf(sub)
	s.writeJSON(w, http.StatusCreated, v)
}

// handlePatchSubscription replaces the link, for example after the user reset it at the source.
// The new link must load before anything changes.
func (s *Server) handlePatchSubscription(w http.ResponseWriter, r *http.Request) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(feedWriteBudget))
	c, sub := s.subscribedCalendar(w, r)
	if c == nil {
		return
	}
	var b struct {
		URL         string  `json:"url"`
		Name        *string `json:"name"`
		Description *string `json:"description"`
	}
	if s.hosted() {
		var h struct {
			URL string `json:"url"`
		}
		if !s.decodeHostedSubscription(w, r, &h) {
			return
		}
		b.URL = h.URL
	} else if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	// Claimed as a check is, and bounded as one: a check of the old link, on any server, would store its
	// events over the new link's.
	now := time.Now().UTC()
	claimed, err := s.store.Calendars().ClaimSubscription(r.Context(), c.ID, now)
	if err == nil && !claimed {
		err = feed.ErrBusy
	}
	if err != nil {
		s.linkNotChanged(w, r, err)
		return
	}
	recorded := false
	defer func() {
		if !recorded {
			s.feed.Release(r.Context(), c.ID)
		}
	}()
	// Again: another change may have come before the claim.
	if sub, err = s.store.Calendars().GetSubscription(r.Context(), c.ID); err == nil && sub.OwnerID != c.OwnerID {
		err = store.ErrNotFound
	}
	if err != nil {
		s.linkNotChanged(w, r, err)
		return
	}
	loading, cancel := context.WithDeadline(r.Context(), now.Add(feed.CheckTime))
	defer cancel()
	link, host, f, objs, ok := s.loadLink(w, r.WithContext(loading), c.ID, b.URL)
	if !ok {
		return
	}
	sealed, err := feed.Seal(s.config.Security.EncryptionKey, link)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to save the subscription")
		return
	}
	ctx, cancel := context.WithDeadline(context.WithoutCancel(r.Context()), now.Add(feed.CheckTime))
	defer cancel()
	// The old link without its validators first: if a stop or a failure comes between the events and the
	// new link, the next check fetches the old link's events again instead of hearing "not modified".
	if err := s.store.Calendars().SetSubscriptionSource(ctx, c.OwnerID, c.ID, sub.URLSealed, sub.URLHost); err != nil {
		s.linkNotChanged(w, r, err)
		return
	}
	if err := s.feed.Replace(ctx, c.OwnerID, c.ID, objs); err != nil {
		s.linkNotChanged(w, r, err)
		return
	}
	if err := s.store.Calendars().SetSubscriptionSource(ctx, c.OwnerID, c.ID, sealed, host); err != nil {
		s.linkNotChanged(w, r, err)
		return
	}
	now = time.Now().UTC()
	sub.URLSealed, sub.URLHost, sub.ETag, sub.LastModified = sealed, host, f.ETag, f.LastModified
	sub.RefreshedAt, sub.CheckedAt, sub.NextCheckAt, sub.Failures, sub.Error = &now, &now, now.Add(feed.Interval), 0, ""
	if err := s.store.Calendars().RecordSubscriptionCheck(ctx, sub); err != nil {
		s.linkNotChanged(w, r, err) // the new link and its events are stored; the next check comes when it can
		return
	}
	recorded = true
	s.auditAction(ctx, r, "subscription.url_change", c.ID, "")
	v := s.viewOf(sessionUser(r.Context()), c, access.Owner)
	v.Subscription = subscriptionViewOf(sub)
	s.writeJSON(w, http.StatusOK, v)
}

// handleDeleteSubscription ends a hosted subscription: the calendar goes with its events, their
// history and its keys. It holds nothing of the caller's own. A server that isn't hosted deletes it
// as any other calendar.
func (s *Server) handleDeleteSubscription(w http.ResponseWriter, r *http.Request) {
	c, _ := s.subscribedCalendar(w, r)
	if c == nil {
		return
	}
	ctx := context.WithoutCancel(r.Context())
	if err := s.store.Calendars().DeleteOwnedCalendar(ctx, c.OwnerID, c.ID); err != nil {
		if s.notTheirs(w, err, noSubscription) {
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Failed to remove the subscription")
		return
	}
	s.auditAction(ctx, r, "subscription.delete", c.ID, "")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRefreshSubscription(w http.ResponseWriter, r *http.Request) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(feedWriteBudget))
	c, sub := s.subscribedCalendar(w, r)
	if c == nil {
		return
	}
	now := time.Now().UTC()
	// Claimed in the store, so parallel requests cannot all pass the spacing and each fetch, nor a
	// request beside the refresh loop.
	claimed, err := s.store.Calendars().ClaimSubscriptionCheck(r.Context(), c.ID, now, now.Add(-refreshSpacing))
	if err != nil {
		if !s.feedBusy(w, err) {
			s.writeError(w, http.StatusInternalServerError, "Failed to refresh the subscription")
		}
		return
	}
	if !claimed {
		w.Header().Set("Retry-After", "60")
		s.writeError(w, http.StatusTooManyRequests, "Refreshed less than a minute ago")
		return
	}
	// Detached so a dropped connection still records the outcome, but bounded: it may wait for a
	// place. The outcome, failure included, is recorded on sub and shown in the view.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), feed.CheckTime)
	defer cancel()
	if err := s.feed.Check(ctx, sub, now); err != nil {
		if !s.feedBusy(w, err) && !s.ownerPaused(w, r, err) && !s.notTheirs(w, err, noSubscription) {
			s.writeError(w, http.StatusInternalServerError, "Failed to refresh the subscription")
		}
		return
	}
	v := s.viewOf(sessionUser(r.Context()), c, access.Owner)
	v.Subscription = subscriptionViewOf(sub)
	s.writeJSON(w, http.StatusOK, v)
}

// RefreshDueSubscriptions mirrors every subscription whose next check has come.
func (s *Server) RefreshDueSubscriptions(ctx context.Context) { s.feed.RunDue(ctx) }
