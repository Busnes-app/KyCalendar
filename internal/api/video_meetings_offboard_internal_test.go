package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/ky-primitives/syncauth"

	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/kymessages"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// Revoking (deactivating) an organizer closes their KyMessages video meetings and revokes
// pending guest links, while a non-deactivating revoke (such as MFA reset) keeps rooms open.
func TestRevokedOrganizerClosesVideoMeetingAndRevokesGuestLink(t *testing.T) {
	r, _ := guestRig(t, "")
	ctx := context.Background()
	uid := r.create(t, meetingAt(3*24*time.Hour, "bob@example.com", "eve@outside.test"))
	r.sync()
	calls := r.km.seen()
	if methods(calls) != "PUT" || len(calls[0].Body.Guests) != 1 {
		t.Fatalf("setup: %s %+v", methods(calls), calls)
	}
	roomID := calls[0].ID

	// Non-deactivating revoke (e.g. MFA reset) leaves the meeting open.
	if err := r.s.store.Users().RevokeSSOUser(ctx, r.org.ID, false); err != nil {
		t.Fatal(err)
	}
	r.sync()
	if methods(r.km.seen()) != "PUT" {
		t.Fatalf("non-deactivating revoke sent %s", methods(r.km.seen()))
	}

	// Deactivating revoke marks the meeting closing immediately, drops guest link serving,
	// and causes SyncMeetings to send DELETE.
	if err := r.s.store.Users().RevokeSSOUser(ctx, r.org.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.store.Calendars().OpenMeeting(ctx, r.cal.ID, r.object(t, uid).Name); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("open meeting remained after revoke: %v", err)
	}
	if link, pending, err := r.s.guestLink(ctx, r.org, uid, "eve@outside.test", r.clock); err != nil || link != "" || pending {
		t.Fatalf("guest link remained after revoke: link=%q pending=%v err=%v", link, pending, err)
	}

	r.sync()
	calls = r.km.seen()
	if methods(calls) != "PUT DELETE" || calls[1].ID != roomID || calls[1].Body.Sub != "" || calls[1].Body.Issuer != "" {
		t.Fatalf("after revoke: %s %+v", methods(calls), calls)
	}
	if unclosed, err := r.s.store.Calendars().UnclosedMeetings(ctx, r.org.ID); err != nil || len(unclosed) != 0 {
		t.Fatalf("unclosed after close: %+v %v", unclosed, err)
	}
}

// Even if an open meeting belongs to an already-inactive user (for example from before this
// change), SyncMeetings closes it with DELETE instead of refusing with no_account.
func TestInactiveOrganizerPreexistingOpenMeetingClosesOnSync(t *testing.T) {
	r, _ := guestRig(t, "")
	ctx := context.Background()
	r.create(t, meetingAt(3*24*time.Hour, "bob@example.com", "eve@outside.test"))
	r.sync()
	if methods(r.km.seen()) != "PUT" {
		t.Fatalf("setup: %s", methods(r.km.seen()))
	}
	// Deactivate directly via UpdateUser to leave the video_meetings row in state='open'.
	r.org.Status = "inactive"
	if err := r.s.store.Users().UpdateUser(ctx, r.org); err != nil {
		t.Fatal(err)
	}
	r.later() // daily guest refresh makes the meeting due
	calls := r.km.seen()
	if methods(calls) != "PUT DELETE" || calls[1].ID != calls[0].ID {
		t.Fatalf("expected DELETE for inactive organizer, got %s %+v", methods(calls), calls)
	}
	if unclosed, err := r.s.store.Calendars().UnclosedMeetings(ctx, r.org.ID); err != nil || len(unclosed) != 0 {
		t.Fatalf("unclosed after sync: %+v %v", unclosed, err)
	}
}

// A transient KyMessages failure after revocation keeps the meeting closing and retries until
// KyMessages accepts DELETE.
func TestRevokedOrganizerMeetingCloseRetriesWhenKyMessagesDown(t *testing.T) {
	r := newMeetRig(t)
	ctx := context.Background()
	r.create(t, map[string]any{"meeting": true})
	r.sync()
	if methods(r.km.seen()) != "PUT" {
		t.Fatalf("setup: %s", methods(r.km.seen()))
	}
	r.km.answer(func(method, _ string) (int, string) {
		if method == http.MethodDelete {
			return http.StatusServiceUnavailable, `{"code":"unavailable"}`
		}
		return http.StatusOK, `{}`
	})
	if err := r.s.store.Users().RevokeSSOUser(ctx, r.org.ID, true); err != nil {
		t.Fatal(err)
	}
	r.sync()
	if unclosed, err := r.s.store.Calendars().UnclosedMeetings(ctx, r.org.ID); err != nil || len(unclosed) != 1 || unclosed[0].State != "closing" || unclosed[0].LastError != "unavailable" {
		t.Fatalf("expected closing retry state, got %+v %v", unclosed, err)
	}
	r.km.answer(nil)
	r.sync()
	calls := r.km.seen()
	if methods(calls) != "PUT DELETE DELETE" || calls[2].ID != calls[0].ID {
		t.Fatalf("calls %s %+v", methods(calls), calls)
	}
	if unclosed, err := r.s.store.Calendars().UnclosedMeetings(ctx, r.org.ID); err != nil || len(unclosed) != 0 {
		t.Fatalf("unclosed after recovery: %+v %v", unclosed, err)
	}
}

// seedMultiTenantMeeting creates a personal calendar and seeds one plaintext VEVENT with an
// open video meeting for alice, disabling sealed-only writes so the fixture works regardless
// of whether the multi-tenant test harness enabled RequireSealed.
func seedMultiTenantMeeting(t *testing.T, s *Server, alice *store.User, calID, name, uid string) string {
	t.Helper()
	ctx := context.Background()
	cal := &store.Calendar{
		ID:         calID,
		OwnerKind:  "user",
		OwnerID:    alice.ID,
		Slug:       "personal",
		Name:       "Personal",
		Components: []string{"VEVENT"},
	}
	if err := s.store.Calendars().CreateCalendar(ctx, cal, 0); err != nil {
		t.Fatal(err)
	}
	roomID := newMeetingID()
	obj := &store.CalendarObject{
		CalendarID: cal.ID,
		Name:       name,
		Component:  "VEVENT",
		UID:        uid,
		Data:       []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261211T000000Z\r\nDTSTART:20301215T090000Z\r\nDTEND:20301215T100000Z\r\nSUMMARY:Team sync\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"),
		WriterID:   alice.ID,
		Meeting:    &store.MeetingSwitch{Open: true, NewID: roomID},
	}
	s.store.RequireSealed(false)
	if _, err := s.store.Calendars().PutObject(ctx, obj, "", true, store.OwnerLimits{}); err != nil {
		t.Fatal(err)
	}
	s.SyncMeetings(ctx)
	return roomID
}

// attachMultiTenantMeeting pairs a fake KyMessages with a multi-tenant directoryWorld server
// and seeds one open, synced video meeting for alice in org-a.
func attachMultiTenantMeeting(t *testing.T, s *Server, alice *store.User) (*fakeKyMessages, string) {
	t.Helper()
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
		status, body := http.StatusOK, `{"outcome":"closed"}`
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

	roomID := seedMultiTenantMeeting(t, s, alice, "cal_mt_meet", "mt-meet.ics", "mt-meet-1")
	if calls := km.seen(); methods(calls) != "PUT" || calls[0].ID != roomID || calls[0].Body.OrgID != "org-a" {
		t.Fatalf("setup PUT: %s %+v", methods(calls), calls)
	}
	return km, roomID
}

// Multi-tenant directory webhooks: user.deactivated marks meetings closing for SyncMeetings,
// user.mfa_reset keeps them open, and user.erased sends DELETE with org_id before DeleteUser
// removes the account (retrying safely on KyMessages outages or unlinked peers).
func TestTenantDirectoryOffboardingAndErasureCloseVideoMeetings(t *testing.T) {
	t.Run("user.deactivated", func(t *testing.T) {
		s, alice, _ := directoryWorld(t)
		km, roomID := attachMultiTenantMeeting(t, s, alice)
		if code := directoryEvent(t, s, "user.deactivated", "ev-deact", scimBody("alice", "org-a", false, "alice")); code != http.StatusNoContent {
			t.Fatalf("status %d", code)
		}
		s.SyncMeetings(context.Background())
		calls := km.seen()
		if methods(calls) != "PUT DELETE" || calls[1].ID != roomID || calls[1].Body.OrgID != "org-a" || calls[1].Body.Sub != "" || calls[1].Body.Issuer != "" {
			t.Fatalf("calls %s %+v", methods(calls), calls)
		}
	})

	t.Run("user.mfa_reset keeps room open", func(t *testing.T) {
		s, alice, _ := directoryWorld(t)
		km, _ := attachMultiTenantMeeting(t, s, alice)
		if code := directoryEvent(t, s, "user.mfa_reset", "ev-mfa", scimBody("alice", "org-a", true, "alice")); code != http.StatusNoContent {
			t.Fatalf("status %d", code)
		}
		s.SyncMeetings(context.Background())
		if calls := km.seen(); methods(calls) != "PUT" {
			t.Fatalf("mfa_reset closed room: %s", methods(calls))
		}
	})

	t.Run("user.erased closes before deleting", func(t *testing.T) {
		s, alice, cookie := directoryWorld(t)
		km, roomID := attachMultiTenantMeeting(t, s, alice)
		if code := directoryEvent(t, s, "user.erased", "ev-erase", scimBody("alice", "org-a", false, "alice")); code != http.StatusNoContent {
			t.Fatalf("status %d", code)
		}
		if signedIn(s, cookie) {
			t.Fatal("erased user kept session")
		}
		if _, err := s.store.Users().GetUserByID(context.Background(), alice.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("erased user still present: %v", err)
		}
		calls := km.seen()
		if methods(calls) != "PUT DELETE" || calls[1].ID != roomID || calls[1].Body.OrgID != "org-a" || calls[1].Body.Sub != "" || calls[1].Body.Issuer != "" {
			t.Fatalf("erasure calls %s %+v", methods(calls), calls)
		}
	})

	t.Run("user.erased retries when KyMessages returns 503", func(t *testing.T) {
		s, alice, cookie := directoryWorld(t)
		km, roomID := attachMultiTenantMeeting(t, s, alice)
		km.answer(func(method, _ string) (int, string) {
			if method == http.MethodDelete {
				return http.StatusServiceUnavailable, `{"code":"unavailable"}`
			}
			return http.StatusOK, `{}`
		})
		if code := directoryEvent(t, s, "user.erased", "ev-erase-retry", scimBody("alice", "org-a", false, "alice")); code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 while KyMessages down, got %d", code)
		}
		if signedIn(s, cookie) {
			t.Fatal("erased user kept session after failed room close")
		}
		// User stays deactivated (not deleted yet) and meeting stays closing so it isn't cascaded away.
		u, err := s.store.Users().GetUserByID(context.Background(), alice.ID)
		if err != nil || u.Status != "inactive" {
			t.Fatalf("expected inactive user awaiting retry, got %+v %v", u, err)
		}
		unclosed, err := s.store.Calendars().UnclosedMeetings(context.Background(), alice.ID)
		if err != nil || len(unclosed) != 1 || unclosed[0].ID != roomID || unclosed[0].State != "closing" {
			t.Fatalf("meeting dropped before close succeeded: %+v %v", unclosed, err)
		}

		// Recovery: retry with the same event ID succeeds (replay guard forgot the failed event).
		km.answer(nil)
		if code := directoryEvent(t, s, "user.erased", "ev-erase-retry", scimBody("alice", "org-a", false, "alice")); code != http.StatusNoContent {
			t.Fatalf("retry status %d", code)
		}
		if _, err := s.store.Users().GetUserByID(context.Background(), alice.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("user still present after retry: %v", err)
		}
		calls := km.seen()
		if methods(calls) != "PUT DELETE DELETE" || calls[2].ID != roomID || calls[2].Body.OrgID != "org-a" {
			t.Fatalf("retry calls %s %+v", methods(calls), calls)
		}
	})

	t.Run("user.erased treats already closed 409 as closed", func(t *testing.T) {
		s, alice, _ := directoryWorld(t)
		km, roomID := attachMultiTenantMeeting(t, s, alice)
		km.answer(func(method, _ string) (int, string) {
			if method == http.MethodDelete {
				return http.StatusConflict, `{"error":"closed","code":"closed"}`
			}
			return http.StatusOK, `{}`
		})
		if code := directoryEvent(t, s, "user.erased", "ev-erase-closed", scimBody("alice", "org-a", false, "alice")); code != http.StatusNoContent {
			t.Fatalf("status %d", code)
		}
		if _, err := s.store.Users().GetUserByID(context.Background(), alice.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("user still present: %v", err)
		}
		if calls := km.seen(); methods(calls) != "PUT DELETE" || calls[1].ID != roomID {
			t.Fatalf("calls %s %+v", methods(calls), calls)
		}
	})

	t.Run("user.erased fails closed when KyMessages is unlinked", func(t *testing.T) {
		s, alice, _ := directoryWorld(t)
		km, roomID := attachMultiTenantMeeting(t, s, alice)
		peer := s.kymessages.Peer()
		s.kymessages.Set(nil)
		if code := directoryEvent(t, s, "user.erased", "ev-erase-unlinked", scimBody("alice", "org-a", false, "alice")); code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 when KyMessages unlinked, got %d", code)
		}
		if unclosed, err := s.store.Calendars().UnclosedMeetings(context.Background(), alice.ID); err != nil || len(unclosed) != 1 || unclosed[0].State != "closing" {
			t.Fatalf("meeting not preserved while unlinked: %+v %v", unclosed, err)
		}
		s.kymessages.Set(peer)
		if code := directoryEvent(t, s, "user.erased", "ev-erase-unlinked", scimBody("alice", "org-a", false, "alice")); code != http.StatusNoContent {
			t.Fatalf("retry after relink: %d", code)
		}
		if calls := km.seen(); methods(calls) != "PUT DELETE" || calls[1].ID != roomID {
			t.Fatalf("calls %s %+v", methods(calls), calls)
		}
	})
}

// Restore reconciliation (eraseAfterRestore) runs while customer orgs are still stale; it must
// still close the erased user's video meetings before deleting the account.
func TestEraseAfterRestoreClosesMeetingsWhileOrgStale(t *testing.T) {
	s, alice, _ := directoryWorld(t)
	km, roomID := attachMultiTenantMeeting(t, s, alice)
	ctx := context.Background()

	// Simulate post-restore state: org-a is stale and erased reconciliation is pending.
	if err := s.store.ResetAfterRestore(ctx); err != nil {
		t.Fatal(err)
	}
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/suite/erased" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"subjects":[{"sub":"alice","org_id":"org-a","revision":1}],"next":""}`)
	}))
	t.Cleanup(idp.Close)
	dir := &suitedir.Client{Issuer: idp.URL, ClientID: "kycalendar", ClientSecret: "sec", HTTP: idp.Client()}

	if err := s.eraseAfterRestore(ctx, dir); err != nil {
		t.Fatalf("eraseAfterRestore: %v", err)
	}
	if _, err := s.store.Users().GetUserByID(ctx, alice.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("erased user still present after restore: %v", err)
	}
	calls := km.seen()
	if methods(calls) != "PUT DELETE" || calls[1].ID != roomID || calls[1].Body.OrgID != "org-a" {
		t.Fatalf("restore calls %s %+v", methods(calls), calls)
	}
}

// Single-tenant user.deleted webhook and SCIM DELETE close video meetings before deleting the
// user, and return 503 without deleting when KyMessages is unavailable.
func TestSingleTenantWebhookAndSCIMDeleteCloseVideoMeetings(t *testing.T) {
	t.Run("kysignon webhook user.deleted", func(t *testing.T) {
		r := newMeetRig(t)
		ctx := context.Background()
		secret := "single-tenant-webhook-secret-0123456789abcdef"
		r.s.config.SSO.Enabled = true
		r.s.config.SSO.KySignOnHMACSecret = secret
		r.s.kysignon = sso.NewKySignOnClient(r.s.config.SSO, r.s.store)
		r.s.kysignon.BeforeDelete = r.s.closeUserMeetings
		if err := r.s.store.Settings().SetSetting(ctx, sso.KeyBound, r.org.SSOIssuer); err != nil {
			t.Fatal(err)
		}

		r.create(t, map[string]any{"meeting": true})
		r.sync()
		roomID := r.km.seen()[0].ID

		sendDelete := func() int {
			raw, _ := json.Marshal(map[string]any{
				"event":     "user.deleted",
				"id":        r.org.SSOSubject,
				"timestamp": time.Now().Unix(),
			})
			req := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/sync", bytes.NewReader(raw))
			req.Header.Set("X-KySignOn-Signature", crypto.ComputeHMACSHA256(raw, secret))
			w := httptest.NewRecorder()
			r.s.handleKySignOnSyncWebhook(w, req)
			return w.Code
		}

		// Outage returns 503, keeps user deactivated and meeting closing.
		r.km.answer(func(method, _ string) (int, string) {
			if method == http.MethodDelete {
				return http.StatusServiceUnavailable, `{"code":"unavailable"}`
			}
			return http.StatusOK, `{}`
		})
		if code := sendDelete(); code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 during outage, got %d", code)
		}
		if u, err := r.s.store.Users().GetUserByID(ctx, r.org.ID); err != nil || u.Status != "inactive" {
			t.Fatalf("expected inactive user after failed close, got %+v %v", u, err)
		}

		// Recovery completes DELETE and removes user.
		r.km.answer(nil)
		if code := sendDelete(); code != http.StatusOK {
			t.Fatalf("expected 200 on retry, got %d", code)
		}
		if _, err := r.s.store.Users().GetUserByID(ctx, r.org.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("user still present: %v", err)
		}
		if calls := r.km.seen(); methods(calls) != "PUT DELETE DELETE" || calls[2].ID != roomID {
			t.Fatalf("calls %s %+v", methods(calls), calls)
		}
	})

	t.Run("SCIM DELETE closes before deleting", func(t *testing.T) {
		r := newMeetRig(t)
		ctx := context.Background()
		if err := r.s.store.Settings().SetSetting(ctx, sso.KeyBound, r.org.SSOIssuer); err != nil {
			t.Fatal(err)
		}
		r.create(t, map[string]any{"meeting": true})
		r.sync()
		roomID := r.km.seen()[0].ID

		cfg := *r.s.config
		cfg.SCIM.Enabled = true
		cfg.SCIM.BearerToken = "scim-test-token-0123456789abcdef"
		srv := NewServer(&cfg, r.s.store)
		srv.kymessages.HTTP = r.km.Client()
		srv.kymessages.Set(r.s.kymessages.Peer())

		doSCIMDelete := func() int {
			req := httptest.NewRequest(http.MethodDelete, "/scim/v2/Users/"+r.org.ID, nil)
			req.Header.Set("Authorization", "Bearer "+cfg.SCIM.BearerToken)
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			return w.Code
		}

		r.km.answer(func(method, _ string) (int, string) {
			if method == http.MethodDelete {
				return http.StatusServiceUnavailable, `{"code":"unavailable"}`
			}
			return http.StatusOK, `{}`
		})
		if code := doSCIMDelete(); code != http.StatusInternalServerError {
			t.Fatalf("expected 500 during outage, got %d", code)
		}
		if u, err := r.s.store.Users().GetUserByID(ctx, r.org.ID); err != nil || u.Status != "inactive" {
			t.Fatalf("SCIM DELETE did not deactivate user before meeting close: %+v %v", u, err)
		}
		if unclosed, err := r.s.store.Calendars().UnclosedMeetings(ctx, r.org.ID); err != nil || len(unclosed) != 1 || unclosed[0].State != "closing" {
			t.Fatalf("meeting not kept closing: %+v %v", unclosed, err)
		}

		// A concurrent event write arriving while KyMessages DELETE is in flight cannot open
		// another video meeting because SCIM DELETE durably deactivated the account first.
		raceAttempted := false
		r.km.answer(func(method, _ string) (int, string) {
			if method == http.MethodDelete && !raceAttempted {
				raceAttempted = true
				raced := &store.CalendarObject{
					CalendarID: r.cal.ID,
					Name:       "raced-during-scim-delete.ics",
					Component:  "VEVENT",
					UID:        "raced-during-scim-delete",
					Data:       []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VEVENT\r\nUID:raced-during-scim-delete\r\nDTSTAMP:20261211T000000Z\r\nDTSTART:20301215T090000Z\r\nDTEND:20301215T100000Z\r\nSUMMARY:Raced\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"),
					WriterID:   r.org.ID,
					Meeting:    &store.MeetingSwitch{Open: true, NewID: newMeetingID()},
				}
				if _, err := r.s.store.Calendars().PutObject(ctx, raced, "", true, store.OwnerLimits{}); err != nil {
					t.Errorf("concurrent PutObject: %v", err)
				}
				if _, err := r.s.store.Calendars().OpenMeeting(ctx, r.cal.ID, raced.Name); !errors.Is(err, store.ErrNotFound) {
					t.Errorf("concurrent write opened a meeting during SCIM DELETE: %v", err)
				}
			}
			return http.StatusOK, `{"outcome":"closed"}`
		})
		if code := doSCIMDelete(); code != http.StatusNoContent {
			t.Fatalf("expected 204 on retry, got %d", code)
		}
		if !raceAttempted {
			t.Fatal("concurrent write hook did not run during DELETE")
		}
		if _, err := r.s.store.Users().GetUserByID(ctx, r.org.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("user still present after SCIM DELETE: %v", err)
		}
		if calls := r.km.seen(); methods(calls) != "PUT DELETE DELETE" || calls[2].ID != roomID {
			t.Fatalf("calls %s %+v", methods(calls), calls)
		}
	})
}

// Offboarding DELETE /api/meetings/{id} authorizes by the paired-service signature and meeting
// ownership (plus org_id in multi-tenant mode) without sending organizer sub/issuer, so room
// closure, guest-link revocation, and user deletion succeed even when KyMessages processed the
// organizer's deactivation first.
func TestOffboardDeleteOmitsOrganizerIdentityAndClosesAfterPeerDeactivation(t *testing.T) {
	t.Run("single-tenant user.deleted after KyMessages deactivated organizer", func(t *testing.T) {
		r, _ := guestRig(t, "")
		ctx := context.Background()
		secret := "single-tenant-webhook-secret-0123456789abcdef"
		r.s.config.SSO.Enabled = true
		r.s.config.SSO.KySignOnHMACSecret = secret
		r.s.kysignon = sso.NewKySignOnClient(r.s.config.SSO, r.s.store)
		r.s.kysignon.BeforeDelete = r.s.closeUserMeetings
		if err := r.s.store.Settings().SetSetting(ctx, sso.KeyBound, r.org.SSOIssuer); err != nil {
			t.Fatal(err)
		}

		// Stateful fake KyMessages enforcing active-user checks on PUT, and pair-signature +
		// meeting-ID authorization (no sub/issuer) on DELETE.
		var (
			mu              sync.Mutex
			organizerActive = true
			roomID          string
			roomOpen        bool
			guestActive     bool
			deleteBodies    []map[string]any
		)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			b, _ := io.ReadAll(req.Body)
			h := syncauth.FromRequest(req)
			want := map[string]string{http.MethodPut: kymessages.EventPut, http.MethodDelete: kymessages.EventClose}[req.Method]
			if _, err := syncauth.Verify(meetSecret, h, b, syncauth.Options{}); err != nil || h.EventType != want {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"code":"bad_signature"}`)
				return
			}
			id := strings.TrimPrefix(req.URL.Path, kymessages.MeetPath)
			var fields map[string]any
			if err := json.Unmarshal(b, &fields); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"code":"bad_body"}`)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			switch req.Method {
			case http.MethodPut:
				if !organizerActive {
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"error":"account not found","code":"no_user"}`)
					return
				}
				roomID = id
				roomOpen = true
				guestURLs := map[string]string{}
				if gs, ok := fields["guests"].([]any); ok {
					for _, raw := range gs {
						if g, ok := raw.(map[string]any); ok {
							if k, _ := g["key"].(string); k != "" {
								guestURLs[k] = "https://chat.example/meet/" + k
								guestActive = true
							}
						}
					}
				}
				resp, _ := json.Marshal(map[string]any{
					"member_url":   roomURL(id),
					"skipped_subs": []string{},
					"guest_urls":   guestURLs,
				})
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(resp)
			case http.MethodDelete:
				deleteBodies = append(deleteBodies, fields)
				if fields["id"] != id {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"code":"bad_body"}`)
					return
				}
				if id == roomID {
					roomOpen = false
					guestActive = false
				}
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"closed":true}`)
			}
		}))
		t.Cleanup(srv.Close)
		r.s.kymessages.HTTP = srv.Client()
		r.s.kymessages.Set(&kymessages.Peer{URL: srv.URL, Secret: meetSecret, Source: kymessages.SourceEnvironment})

		r.create(t, meetingAt(3*24*time.Hour, "guest@outside.example"))
		r.sync()
		mu.Lock()
		if !roomOpen || !guestActive || roomID == "" {
			mu.Unlock()
			t.Fatalf("expected live room and guest link, got room=%q open=%v guest=%v", roomID, roomOpen, guestActive)
		}
		// KyMessages deactivates the organizer BEFORE KyCalendar receives user.deleted.
		organizerActive = false
		mu.Unlock()

		raw, _ := json.Marshal(map[string]any{
			"event":     "user.deleted",
			"id":        r.org.SSOSubject,
			"timestamp": time.Now().Unix(),
		})
		req := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/sync", bytes.NewReader(raw))
		req.Header.Set("X-KySignOn-Signature", crypto.ComputeHMACSHA256(raw, secret))
		w := httptest.NewRecorder()
		r.s.handleKySignOnSyncWebhook(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("user.deleted after peer deactivation = %d %s", w.Code, w.Body.String())
		}
		if _, err := r.s.store.Users().GetUserByID(ctx, r.org.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("user still present after DELETE: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if roomOpen || guestActive {
			t.Fatalf("room or guest link stayed live: open=%v guest=%v", roomOpen, guestActive)
		}
		if len(deleteBodies) != 1 {
			t.Fatalf("expected 1 DELETE, got %d", len(deleteBodies))
		}
		if _, has := deleteBodies[0]["sub"]; has {
			t.Fatalf("DELETE carried organizer sub: %+v", deleteBodies[0])
		}
		if _, has := deleteBodies[0]["issuer"]; has {
			t.Fatalf("DELETE carried organizer issuer: %+v", deleteBodies[0])
		}
		if _, has := deleteBodies[0]["org_id"]; has {
			t.Fatalf("single-tenant DELETE carried org_id: %+v", deleteBodies[0])
		}
	})

	t.Run("multi-tenant erase sends id and org_id without sub/issuer", func(t *testing.T) {
		s, alice, _ := directoryWorld(t)
		ctx := context.Background()

		var (
			mu          sync.Mutex
			deleteRaw   map[string]any
			roomID      string
			roomOpen    bool
			guestActive bool
		)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			b, _ := io.ReadAll(req.Body)
			h := syncauth.FromRequest(req)
			want := map[string]string{http.MethodPut: kymessages.EventPut, http.MethodDelete: kymessages.EventClose}[req.Method]
			if _, err := syncauth.Verify(meetSecret, h, b, syncauth.Options{}); err != nil || h.EventType != want {
				rw.WriteHeader(http.StatusUnauthorized)
				return
			}
			id := strings.TrimPrefix(req.URL.Path, kymessages.MeetPath)
			var fields map[string]any
			if err := json.Unmarshal(b, &fields); err != nil {
				rw.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if req.Method == http.MethodPut {
				roomID = id
				roomOpen = true
				guestActive = true
				rw.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(rw, `{"member_url":%q,"skipped_subs":[]}`, roomURL(id))
				return
			}
			deleteRaw = fields
			if fields["id"] != id {
				rw.WriteHeader(http.StatusBadRequest)
				return
			}
			if id == roomID && fields["org_id"] == "org-a" {
				roomOpen = false
				guestActive = false
			}
			rw.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(rw, `{"closed":true}`)
		}))
		t.Cleanup(srv.Close)
		s.kymessages.HTTP = srv.Client()
		s.kymessages.Set(&kymessages.Peer{URL: srv.URL, Secret: meetSecret, Source: kymessages.SourceEnvironment})

		wantRoomID := seedMultiTenantMeeting(t, s, alice, "cal_mt_nosub", "mt-nosub.ics", "mt-nosub-uid")
		mu.Lock()
		if !roomOpen || !guestActive || roomID != wantRoomID {
			mu.Unlock()
			t.Fatalf("expected live room %q, got room=%q open=%v guest=%v", wantRoomID, roomID, roomOpen, guestActive)
		}
		mu.Unlock()

		if code := directoryEvent(t, s, "user.erased", "ev-mt-nosub-del", scimBody("alice", "org-a", false, "alice")); code != http.StatusNoContent {
			t.Fatalf("multi-tenant user.erased = %d", code)
		}
		if _, err := s.store.Users().GetUserByID(ctx, alice.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("user still present: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if roomOpen || guestActive {
			t.Fatalf("room or guest link stayed live: open=%v guest=%v", roomOpen, guestActive)
		}
		if deleteRaw["id"] != roomID || deleteRaw["org_id"] != "org-a" {
			t.Fatalf("unexpected multi-tenant DELETE body: %+v", deleteRaw)
		}
		if _, has := deleteRaw["sub"]; has {
			t.Fatalf("multi-tenant DELETE carried sub: %+v", deleteRaw)
		}
		if _, has := deleteRaw["issuer"]; has {
			t.Fatalf("multi-tenant DELETE carried issuer: %+v", deleteRaw)
		}
	})
}

// KyCalendar never treats a peer's 404 no_user refusal on DELETE as successful closure: user
// deletion fails closed for retry while the account stays inactive and the meeting closing.
func TestOffboardDeleteNeverTreatsNoUserAsClosed(t *testing.T) {
	s, alice, _ := directoryWorld(t)
	ctx := context.Background()
	km, roomID := attachMultiTenantMeeting(t, s, alice)

	km.answer(func(method, _ string) (int, string) {
		if method == http.MethodDelete {
			return http.StatusNotFound, `{"error":"account not found","code":"no_user"}`
		}
		return http.StatusOK, `{}`
	})
	if code := directoryEvent(t, s, "user.erased", "ev-nouser-1", scimBody("alice", "org-a", false, "alice")); code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when peer refuses DELETE with no_user, got %d", code)
	}
	u, err := s.store.Users().GetUserByID(ctx, alice.ID)
	if err != nil || u.Status != "inactive" {
		t.Fatalf("expected inactive user retained after no_user refusal, got %+v %v", u, err)
	}
	unclosed, err := s.store.Calendars().UnclosedMeetings(ctx, alice.ID)
	if err != nil || len(unclosed) != 1 || unclosed[0].State != "closing" || unclosed[0].ID != roomID {
		t.Fatalf("expected meeting kept closing after no_user refusal, got %+v %v", unclosed, err)
	}

	// Once the peer accepts DELETE, retry closes the room and removes the user.
	km.answer(nil)
	if code := directoryEvent(t, s, "user.erased", "ev-nouser-2", scimBody("alice", "org-a", false, "alice")); code != http.StatusNoContent {
		t.Fatalf("expected 204 on retry after peer accepts DELETE, got %d", code)
	}
	if _, err := s.store.Users().GetUserByID(ctx, alice.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("user still present after retry: %v", err)
	}
}
