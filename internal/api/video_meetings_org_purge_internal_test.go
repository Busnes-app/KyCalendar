package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"

	"github.com/Busnes-app/kycalendar/internal/kymessages"
	"github.com/Busnes-app/kycalendar/internal/store"
)

type orgPurgeMeetingRig struct {
	s      *Server
	idp    *signingIdP
	km     *fakeKyMessages
	alice  *store.User // org-a
	bob    *store.User // org-a
	carol  *store.User // org-b (untouched active org)
	roomA1 string
	roomA2 string
	roomB1 string
	calB   string
	clock  time.Time
}

func newOrgPurgeMeetingRig(t *testing.T) *orgPurgeMeetingRig {
	t.Helper()
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{
		"org-staff": "active",
		"org-a":     "active",
		"org-b":     "active",
	})
	ctx := context.Background()
	for sub, org := range map[string]string{"alice": "org-a", "bob": "org-a", "carol": "org-b"} {
		if code := loginWithOrg(t, s, idp, sub, org); code != http.StatusFound && code != http.StatusSeeOther {
			t.Fatalf("sign-in %s (%s): %d", sub, org, code)
		}
	}
	mustUser := func(sub string) *store.User {
		u, err := s.store.Users().GetUserBySSO(ctx, "kysignon", sub)
		if err != nil {
			t.Fatalf("GetUserBySSO(%s): %v", sub, err)
		}
		return u
	}
	alice, bob, carol := mustUser("alice"), mustUser("bob"), mustUser("carol")

	km := &fakeKyMessages{}
	km.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h := syncauth.FromRequest(r)
		want := map[string]string{http.MethodPut: kymessages.EventPut, http.MethodDelete: kymessages.EventClose}[r.Method]
		if _, err := syncauth.Verify(meetSecret, h, b, syncauth.Options{}); err != nil || h.EventType != want {
			http.Error(w, `{"error":"x","code":"bad_signature"}`, http.StatusUnauthorized)
			return
		}
		c := meetCall{Method: r.Method, ID: strings.TrimPrefix(r.URL.Path, kymessages.MeetPath)}
		_ = json.Unmarshal(b, &c.Body)
		km.mu.Lock()
		km.calls = append(km.calls, c)
		reply := km.reply
		km.mu.Unlock()
		status, body := http.StatusOK, `{"closed":true}`
		if r.Method == http.MethodPut {
			body = fmt.Sprintf(`{"member_url":%q,"skipped_subs":[]}`, roomURL(c.ID))
		}
		if reply != nil {
			status, body = reply(r.Method, c.ID)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(km.Close)
	s.kymessages.HTTP = km.Client()
	s.kymessages.Set(&kymessages.Peer{URL: km.URL, Secret: meetSecret, Source: kymessages.SourceEnvironment})

	roomA1 := seedMultiTenantMeeting(t, s, alice, "cal_purge_a1", "a1.ics", "purge-a1")
	roomA2 := seedMultiTenantMeeting(t, s, bob, "cal_purge_a2", "a2.ics", "purge-a2")
	roomB1 := seedMultiTenantMeeting(t, s, carol, "cal_purge_b1", "b1.ics", "purge-b1")

	if got := deleteCalls(km.seen()); len(got) != 0 {
		t.Fatalf("unexpected DELETE during setup: %+v", got)
	}

	rig := &orgPurgeMeetingRig{
		s:      s,
		idp:    idp,
		km:     km,
		alice:  alice,
		bob:    bob,
		carol:  carol,
		roomA1: roomA1,
		roomA2: roomA2,
		roomB1: roomB1,
		calB:   "cal_purge_b1",
		clock:  time.Now().UTC().Add(time.Second),
	}
	oldNow := meetingNow
	meetingNow = func() time.Time { return rig.clock }
	t.Cleanup(func() { meetingNow = oldNow })
	return rig
}

func deleteCalls(calls []meetCall) []meetCall {
	var out []meetCall
	for _, c := range calls {
		if c.Method == http.MethodDelete {
			out = append(out, c)
		}
	}
	return out
}

func (r *orgPurgeMeetingRig) markOrgDeleted(t *testing.T, org store.OrgID) {
	t.Helper()
	r.idp.suite = (&orgList{orgs: fmt.Sprintf(`{"id":%q,"status":"deleted","revision":2,"enabled":false,"quotas":{}}`, org)}).serve
	if err := r.s.store.ApplyOrgs(context.Background(), "org-staff", []store.MirroredOrg{
		{ID: org, Status: "deleted", Revision: 2, Enabled: false, Quotas: `{}`},
	}, 2); err != nil {
		t.Fatalf("ApplyOrgs(%s deleted): %v", org, err)
	}
}

func (r *orgPurgeMeetingRig) restartServer(t *testing.T) *Server {
	t.Helper()
	next := NewServer(r.s.config, r.s.store)
	t.Cleanup(next.StopDetached)
	next.signin.Store(r.s.signin.Load())
	next.kymessages.HTTP = r.km.Client()
	next.kymessages.Set(&kymessages.Peer{URL: r.km.URL, Secret: meetSecret, Source: kymessages.SourceEnvironment})
	return next
}

// Deleting and purging an org sends KyMessages DELETE (with org_id and no organizer identity)
// for every meeting in the org (including rooms KyMessages answers 409 closed for) before
// removing the org's data, while leaving another org's meetings untouched.
func TestOrgPurgeClosesEveryMeetingAndLeavesOtherOrgsUntouched(t *testing.T) {
	r := newOrgPurgeMeetingRig(t)
	ctx := context.Background()

	// Treat roomA2 as already closed on KyMessages (409 closed) and roomA1 as 200 closed.
	r.km.answer(func(method, id string) (int, string) {
		if method == http.MethodDelete && id == r.roomA2 {
			return http.StatusConflict, `{"error":"closed","code":"closed"}`
		}
		return http.StatusOK, `{"closed":true}`
	})

	r.markOrgDeleted(t, "org-a")
	r.s.PurgeDeletedOrgs(ctx)

	dels := deleteCalls(r.km.seen())
	gotIDs := make([]string, 0, len(dels))
	for _, c := range dels {
		gotIDs = append(gotIDs, c.ID)
		if c.Body.OrgID != "org-a" {
			t.Errorf("DELETE %s org_id = %q, want org-a", c.ID, c.Body.OrgID)
		}
		if c.Body.Sub != "" || c.Body.Issuer != "" {
			t.Errorf("DELETE %s leaked organizer identity: %+v", c.ID, c.Body)
		}
	}
	slices.Sort(gotIDs)
	wantIDs := []string{r.roomA1, r.roomA2}
	slices.Sort(wantIDs)
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("DELETE IDs = %v, want %v", gotIDs, wantIDs)
	}

	// org-a accounts are purged; org-b account and open meeting remain untouched.
	for _, id := range []string{r.alice.ID, r.bob.ID} {
		if _, err := r.s.store.Users().GetUserByID(ctx, id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("org-a user %s remained after purge: %v", id, err)
		}
	}
	if _, err := r.s.store.Users().GetUserByID(ctx, r.carol.ID); err != nil {
		t.Fatalf("org-b user missing after org-a purge: %v", err)
	}
	if m, err := r.s.store.Calendars().OpenMeeting(ctx, r.calB, "b1.ics"); err != nil || m.ID != r.roomB1 || m.State != "open" {
		t.Fatalf("org-b open meeting affected by org-a purge: %+v %v", m, err)
	}
}

// A KyMessages outage (503 or unlinked peer) holds the org purge, records durable closing and
// backoff state, respects backoff without hammering KyMessages, and finishes the purge once
// KyMessages recovers and backoff elapses.
func TestOrgPurgeOutageHoldsPurgeBacksOffAndRetries(t *testing.T) {
	r := newOrgPurgeMeetingRig(t)
	ctx := context.Background()

	r.km.answer(func(method, _ string) (int, string) {
		if method == http.MethodDelete {
			return http.StatusServiceUnavailable, `{"code":"unavailable"}`
		}
		return http.StatusOK, `{}`
	})
	r.markOrgDeleted(t, "org-a")

	// First pass: attempts DELETE, gets 503, blocks purge and persists backoff.
	r.s.PurgeDeletedOrgs(ctx)
	if _, err := r.s.store.Users().GetUserByID(ctx, r.alice.ID); err != nil {
		t.Fatalf("org-a purged during KyMessages outage: %v", err)
	}
	firstDeletes := len(deleteCalls(r.km.seen()))
	if firstDeletes == 0 {
		t.Fatal("expected at least one DELETE attempt during first purge pass")
	}
	for _, uid := range []string{r.alice.ID, r.bob.ID} {
		unclosed, err := r.s.store.Calendars().UnclosedMeetings(ctx, uid)
		if err != nil || len(unclosed) != 1 || unclosed[0].State != "closing" {
			t.Fatalf("user %s meetings during outage: %+v %v", uid, unclosed, err)
		}
	}

	// Second pass before backoff elapses (30s < 1m): no additional DELETEs, purge still held.
	r.clock = r.clock.Add(30 * time.Second)
	r.s.PurgeDeletedOrgs(ctx)
	if got := len(deleteCalls(r.km.seen())); got != firstDeletes {
		t.Fatalf("retried during backoff window: deletes %d, want %d", got, firstDeletes)
	}
	if _, err := r.s.store.Users().GetUserByID(ctx, r.alice.ID); err != nil {
		t.Fatalf("org-a purged before backoff elapsed: %v", err)
	}

	// Third pass after 1m backoff while still down: retries once and doubles backoff to 2m.
	r.clock = r.clock.Add(31 * time.Second)
	r.s.PurgeDeletedOrgs(ctx)
	secondDeletes := len(deleteCalls(r.km.seen()))
	if secondDeletes <= firstDeletes {
		t.Fatalf("expected retry after 1m backoff: before=%d after=%d", firstDeletes, secondDeletes)
	}
	// Still inside 2m backoff at +90s: no new DELETEs.
	r.clock = r.clock.Add(90 * time.Second)
	r.s.PurgeDeletedOrgs(ctx)
	if got := len(deleteCalls(r.km.seen())); got != secondDeletes {
		t.Fatalf("retried inside doubled 2m backoff window: deletes %d, want %d", got, secondDeletes)
	}

	// Recovery past 2m backoff: closes all meetings of org-a and purges org-a; org-b untouched.
	r.km.answer(nil)
	r.clock = r.clock.Add(31 * time.Second)
	r.s.PurgeDeletedOrgs(ctx)
	for _, id := range []string{r.alice.ID, r.bob.ID} {
		if _, err := r.s.store.Users().GetUserByID(ctx, id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("org-a user %s remained after recovery purge: %v", id, err)
		}
	}
	if m, err := r.s.store.Calendars().OpenMeeting(ctx, r.calB, "b1.ics"); err != nil || m.State != "open" {
		t.Fatalf("org-b meeting affected: %+v %v", m, err)
	}
}

// A purge interrupted mid-way (roomA1 closed, roomA2 failed with 503) survives a server
// restart: the restarted server honours the persisted backoff, never resends roomA1, retries
// only roomA2 once due, and completes the org purge.
func TestOrgPurgeRestartedResumesRemainingMeetings(t *testing.T) {
	r := newOrgPurgeMeetingRig(t)
	ctx := context.Background()

	// Allow roomA1 to close, fail roomA2 with 503.
	r.km.answer(func(method, id string) (int, string) {
		if method == http.MethodDelete && id == r.roomA2 {
			return http.StatusServiceUnavailable, `{"code":"unavailable"}`
		}
		return http.StatusOK, `{"closed":true}`
	})
	r.markOrgDeleted(t, "org-a")
	r.s.PurgeDeletedOrgs(ctx)

	// roomA1 closed durably, roomA2 stayed closing, org-a not purged.
	if unclosed, err := r.s.store.Calendars().UnclosedMeetings(ctx, r.alice.ID); err != nil || len(unclosed) != 0 {
		t.Fatalf("roomA1 should be closed: %+v %v", unclosed, err)
	}
	if unclosed, err := r.s.store.Calendars().UnclosedMeetings(ctx, r.bob.ID); err != nil || len(unclosed) != 1 || unclosed[0].ID != r.roomA2 || unclosed[0].State != "closing" || unclosed[0].Attempts != 1 {
		t.Fatalf("roomA2 should be closing with attempts=1: %+v %v", unclosed, err)
	}
	if _, err := r.s.store.Users().GetUserByID(ctx, r.bob.ID); err != nil {
		t.Fatalf("org-a purged while roomA2 still unclosed: %v", err)
	}
	beforeRestart := len(deleteCalls(r.km.seen()))

	// Restart server on the same store before backoff elapses: no DELETE sent, purge stays held.
	restarted := r.restartServer(t)
	r.clock = r.clock.Add(30 * time.Second)
	restarted.PurgeDeletedOrgs(ctx)
	if got := len(deleteCalls(r.km.seen())); got != beforeRestart {
		t.Fatalf("restarted server ignored persisted backoff: deletes %d, want %d", got, beforeRestart)
	}
	if _, err := r.s.store.Users().GetUserByID(ctx, r.bob.ID); err != nil {
		t.Fatalf("restarted server purged org-a before roomA2 closed: %v", err)
	}

	// KyMessages recovers and backoff elapses: restarted server sends DELETE only for roomA2
	// and completes the purge.
	r.km.answer(nil)
	r.clock = r.clock.Add(31 * time.Second)
	restarted.PurgeDeletedOrgs(ctx)

	after := deleteCalls(r.km.seen())[beforeRestart:]
	if len(after) != 1 || after[0].ID != r.roomA2 || after[0].Body.OrgID != "org-a" {
		t.Fatalf("resumed DELETE calls = %+v, want single DELETE for %s", after, r.roomA2)
	}
	for _, id := range []string{r.alice.ID, r.bob.ID} {
		if _, err := r.s.store.Users().GetUserByID(ctx, id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("org-a user %s remained after resumed purge: %v", id, err)
		}
	}
	if m, err := r.s.store.Calendars().OpenMeeting(ctx, r.calB, "b1.ics"); err != nil || m.State != "open" {
		t.Fatalf("org-b meeting affected after restart resume: %+v %v", m, err)
	}
}

// An unlinked KyMessages peer or a non-"closed" refusal (such as 404 no_user) blocks org purge,
// keeps closing state with backoff, still closes unaffected sibling meetings on per-meeting
// refusals, and finishes once KyMessages is linked and accepts DELETE.
func TestOrgPurgeUnlinkedAndRefusalFailClosed(t *testing.T) {
	t.Run("unlinked peer holds purge until relinked", func(t *testing.T) {
		r := newOrgPurgeMeetingRig(t)
		ctx := context.Background()
		peer := r.s.kymessages.Peer()
		r.s.kymessages.Set(nil)
		r.markOrgDeleted(t, "org-a")

		if err := r.s.PurgeDeletedOrg(ctx, "org-a"); !errors.Is(err, store.ErrUnclosedMeetings) {
			t.Fatalf("PurgeDeletedOrg while unlinked = %v, want ErrUnclosedMeetings", err)
		}
		if _, err := r.s.store.Users().GetUserByID(ctx, r.alice.ID); err != nil {
			t.Fatalf("org-a purged while KyMessages unlinked: %v", err)
		}
		unclosed, err := r.s.store.Calendars().UnclosedOrgMeetings(ctx, "org-a")
		if err != nil || len(unclosed) != 2 {
			t.Fatalf("org-a unclosed while unlinked: %+v %v", unclosed, err)
		}
		for _, m := range unclosed {
			if m.State != "closing" || m.LastError != "not_connected" {
				t.Fatalf("expected closing/not_connected, got %+v", m)
			}
		}

		// Relinking and advancing past backoff closes all meetings and finishes the purge.
		r.s.kymessages.Set(peer)
		r.clock = r.clock.Add(2 * time.Minute)
		if err := r.s.PurgeDeletedOrg(ctx, "org-a"); err != nil {
			t.Fatalf("PurgeDeletedOrg after relink: %v", err)
		}
		if _, err := r.s.store.Users().GetUserByID(ctx, r.alice.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("org-a remained after relink purge: %v", err)
		}
	})

	t.Run("404 no_user refusal holds purge and retries with backoff", func(t *testing.T) {
		r := newOrgPurgeMeetingRig(t)
		ctx := context.Background()
		r.km.answer(func(method, id string) (int, string) {
			if method == http.MethodDelete && id == r.roomA1 {
				return http.StatusNotFound, `{"error":"no user","code":"no_user"}`
			}
			return http.StatusOK, `{"closed":true}`
		})
		r.markOrgDeleted(t, "org-a")

		if err := r.s.PurgeDeletedOrg(ctx, "org-a"); !errors.Is(err, store.ErrUnclosedMeetings) {
			t.Fatalf("PurgeDeletedOrg with 404 no_user = %v, want ErrUnclosedMeetings", err)
		}
		// roomA2 still closed; roomA1 remains closing with backoff.
		unclosed, err := r.s.store.Calendars().UnclosedOrgMeetings(ctx, "org-a")
		if err != nil || len(unclosed) != 1 || unclosed[0].ID != r.roomA1 || unclosed[0].LastError != "no_user" || unclosed[0].Attempts != 1 {
			t.Fatalf("expected only roomA1 closing with no_user, got %+v %v", unclosed, err)
		}
		if _, err := r.s.store.Users().GetUserByID(ctx, r.alice.ID); err != nil {
			t.Fatalf("org-a purged despite no_user refusal: %v", err)
		}

		// Recovery after backoff closes roomA1 and finishes purge.
		r.km.answer(nil)
		r.clock = r.clock.Add(2 * time.Minute)
		if err := r.s.PurgeDeletedOrg(ctx, "org-a"); err != nil {
			t.Fatalf("PurgeDeletedOrg after recovery: %v", err)
		}
		if _, err := r.s.store.Users().GetUserByID(ctx, r.alice.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("org-a remained after recovery: %v", err)
		}
	})
}
