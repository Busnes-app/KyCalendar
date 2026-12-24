package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/kymessages"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// purge-org purges only a stale or deleted org of a multi-tenant install: a single-tenant one,
// an org KyIdentity still lists, and the staff org are refused.
func TestPurgeOrgOnlyPurgesAStaleOrg(t *testing.T) {
	st := openBootstrapStore(t)
	ctx := context.Background()
	var erase bool
	purge := func(org store.OrgID) (err error) {
		erase, err = purgeOrg(ctx, st, org, nil, func(ctx context.Context, id store.OrgID) error {
			return api.PurgeDeletedOrg(ctx, st, nil, id)
		})
		return err
	}
	if err := purge("org-b"); err == nil {
		t.Fatal("single-tenant purge-org succeeded")
	}
	for k, v := range map[string]string{store.TenancySetting: "multi", store.StaffOrgSetting: "org-staff"} {
		if err := st.Settings().SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	poll := func(orgs ...store.MirroredOrg) {
		t.Helper()
		if err := st.ApplyOrgs(ctx, "org-staff", orgs, 9); err != nil {
			t.Fatal(err)
		}
	}
	poll(store.MirroredOrg{ID: "org-a", Status: "active", Revision: 1, Enabled: true, Quotas: `{}`},
		store.MirroredOrg{ID: "org-b", Status: "active", Revision: 1, Enabled: true, Quotas: `{}`})
	if err := st.Users().CreateUser(ctx, &store.User{ID: "ub", Username: "b", Role: "user", Status: "active", SSOProvider: "local", OrgID: "org-b"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "phone-b", UserID: "ub", CreatedAt: now, ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(time.Hour), Native: true}, store.Credentials{}); err != nil {
		t.Fatal(err)
	}
	if err := st.ResetAfterRestore(ctx); err != nil { // both stale
		t.Fatal(err)
	}
	poll(store.MirroredOrg{ID: "org-a", Status: "active", Revision: 2, Enabled: true, Quotas: `{}`}) // org-b not listed: stays stale

	for _, org := range []store.OrgID{"org-a", "org-staff", "org-none"} {
		if err := purge(org); !errors.Is(err, store.ErrNotPurgeable) {
			t.Errorf("purge-org %s: %v", org, err)
		}
	}
	if err := purge("org-b"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Users().GetUserByID(ctx, "ub"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("org-b's account after purge-org: %v", err)
	}
	// Nobody at KyIdentity said that org-b is gone: its phones are only signed out, and the command says so.
	if end, err := st.Sessions().NativeSessionEnded(ctx, "phone-b", now); err != nil || end != store.NativeSessionRevoked || erase || !strings.Contains(purgedPhones(erase), "only signed out and keep their copy") {
		t.Errorf("org-b's phone after purge-org: %v %v, erase %v", end, err, erase)
	}
	poll(store.MirroredOrg{ID: "org-c", Status: "deleted", Revision: 3, Quotas: `{}`})
	if err := purge("org-c"); err != nil || !erase || !strings.Contains(purgedPhones(erase), "told to erase") {
		t.Errorf("purge-org of an org KyIdentity deleted: %v, erase %v", err, erase)
	}
}

// CLI purge-org goes through the same api.PurgeDeletedOrg close-before-purge path: it sends
// KyMessages DELETE for every open meeting of the org, blocks on outages with persisted
// backoff, resumes on retry once due, and leaves other orgs untouched.
func TestPurgeOrgCLIClosesMeetingsBlocksOnOutageAndResumes(t *testing.T) {
	st := openBootstrapStore(t)
	ctx := context.Background()
	for k, v := range map[string]string{store.TenancySetting: "multi", store.StaffOrgSetting: "org-staff"} {
		if err := st.Settings().SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.ApplyOrgs(ctx, "org-staff", []store.MirroredOrg{
		{ID: "org-a", Status: "active", Revision: 1, Enabled: true, Quotas: `{}`},
		{ID: "org-b", Status: "active", Revision: 1, Enabled: true, Quotas: `{}`},
	}, 1); err != nil {
		t.Fatal(err)
	}
	seedUserCalMeeting := func(uid, orgID, calID, name, roomID string) {
		t.Helper()
		if err := st.Users().CreateUser(ctx, &store.User{
			ID: uid, Username: uid, Email: uid + "@example.com", Role: "user", Status: "active",
			SSOProvider: "kysignon", SSOSubject: "sub-" + uid, SSOIssuer: "kyidentity https://id.example", OrgID: store.OrgID(orgID),
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.Calendars().CreateCalendar(ctx, &store.Calendar{
			ID: calID, OwnerKind: "user", OwnerID: uid, Slug: "personal", Name: "Personal", Components: []string{"VEVENT"},
		}, 0); err != nil {
			t.Fatal(err)
		}
		obj := &store.CalendarObject{
			CalendarID: calID, Name: name, Component: "VEVENT", UID: roomID,
			Data:     []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:" + roomID + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"),
			WriterID: uid, Meeting: &store.MeetingSwitch{Open: true, NewID: roomID},
		}
		if _, err := st.Calendars().PutObject(ctx, obj, "", true, store.OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	const (
		roomA1 = "cli_purge_room_a1_01"
		roomA2 = "cli_purge_room_a2_02"
		roomB1 = "cli_purge_room_b1_01"
	)
	seedUserCalMeeting("u_cli_a1", "org-a", "cal_cli_a1", "a1.ics", roomA1)
	seedUserCalMeeting("u_cli_a2", "org-a", "cal_cli_a2", "a2.ics", roomA2)
	seedUserCalMeeting("u_cli_b1", "org-b", "cal_cli_b1", "b1.ics", roomB1)

	// Restore leaves org-a stale while org-b returns active in the next poll.
	if err := st.ResetAfterRestore(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyOrgs(ctx, "org-staff", []store.MirroredOrg{
		{ID: "org-b", Status: "active", Revision: 2, Enabled: true, Quotas: `{}`},
	}, 2); err != nil {
		t.Fatal(err)
	}

	secret := []byte("cli-purge-meeting-secret-0123456789")
	var (
		mu      sync.Mutex
		failA2  = true
		deletes []struct {
			id    string
			orgID string
			sub   string
		}
	)
	kmSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h := syncauth.FromRequest(r)
		if _, err := syncauth.Verify(secret, h, b, syncauth.Options{}); err != nil || h.EventType != kymessages.EventClose || r.Method != http.MethodDelete {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct {
			ID    string `json:"id"`
			OrgID string `json:"org_id"`
			Sub   string `json:"sub"`
		}
		_ = json.Unmarshal(b, &body)
		id := strings.TrimPrefix(r.URL.Path, kymessages.MeetPath)
		mu.Lock()
		deletes = append(deletes, struct{ id, orgID, sub string }{id: id, orgID: body.OrgID, sub: body.Sub})
		fail := failA2 && id == roomA2
		mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"code":"unavailable"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"closed":true}`)
	}))
	t.Cleanup(kmSrv.Close)

	link := &kymessages.Link{HTTP: kmSrv.Client()}
	link.Set(&kymessages.Peer{URL: kmSrv.URL, Secret: secret, Source: kymessages.SourceEnvironment})
	runCLI := func(org store.OrgID) error {
		_, err := purgeOrg(ctx, st, org, nil, func(ctx context.Context, id store.OrgID) error {
			return api.PurgeDeletedOrg(ctx, st, link, id)
		})
		return err
	}

	// First CLI run: roomA1 closes, roomA2 hits 503 -> purge is blocked and org-a data stays.
	if err := runCLI("org-a"); !errors.Is(err, store.ErrUnclosedMeetings) {
		t.Fatalf("first CLI purge-org = %v, want ErrUnclosedMeetings", err)
	}
	if _, err := st.Users().GetUserByID(ctx, "u_cli_a2"); err != nil {
		t.Fatalf("org-a user deleted despite 503: %v", err)
	}
	unclosed, err := st.Calendars().UnclosedOrgMeetings(ctx, "org-a")
	if err != nil || len(unclosed) != 1 || unclosed[0].ID != roomA2 || unclosed[0].State != "closing" || unclosed[0].Attempts != 1 {
		t.Fatalf("after first CLI run unclosed = %+v %v", unclosed, err)
	}

	// Immediate rerun inside backoff sends no DELETE and stays blocked.
	mu.Lock()
	beforeBackoff := len(deletes)
	mu.Unlock()
	if err := runCLI("org-a"); !errors.Is(err, store.ErrUnclosedMeetings) {
		t.Fatalf("backoff CLI purge-org = %v, want ErrUnclosedMeetings", err)
	}
	mu.Lock()
	duringBackoff := len(deletes)
	mu.Unlock()
	if duringBackoff != beforeBackoff {
		t.Fatalf("CLI retried inside backoff: before=%d after=%d", beforeBackoff, duringBackoff)
	}

	// KyMessages recovers and backoff elapses: rerun closes only roomA2 and completes purge.
	mu.Lock()
	failA2 = false
	mu.Unlock()
	if err := st.Calendars().RetryMeeting(ctx, roomA2, time.Now().UTC().Add(-time.Second), "unavailable"); err != nil {
		t.Fatal(err)
	}
	if err := runCLI("org-a"); err != nil {
		t.Fatalf("resumed CLI purge-org: %v", err)
	}
	for _, uid := range []string{"u_cli_a1", "u_cli_a2"} {
		if _, err := st.Users().GetUserByID(ctx, uid); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("org-a user %s remained after CLI purge: %v", uid, err)
		}
	}
	// org-b meeting and user are untouched.
	if m, err := st.Calendars().OpenMeeting(ctx, "cal_cli_b1", "b1.ics"); err != nil || m.ID != roomB1 || m.State != "open" {
		t.Fatalf("org-b meeting affected: %+v %v", m, err)
	}
	mu.Lock()
	defer mu.Unlock()
	var ids []string
	for _, d := range deletes {
		ids = append(ids, d.id)
		if d.orgID != "org-a" || d.sub != "" {
			t.Errorf("unexpected CLI DELETE payload: %+v", d)
		}
	}
	want := []string{roomA1, roomA2, roomA2}
	if !slices.Equal(ids, want) {
		t.Fatalf("CLI DELETE sequence = %v, want %v", ids, want)
	}
}
