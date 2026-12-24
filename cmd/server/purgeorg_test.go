package main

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
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/kymessages"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// purge-org purges only a stale or deleted org of a multi-tenant install: a single-tenant one,
// an org KyIdentity still lists, and the staff org are refused.
func TestPurgeOrgOnlyPurgesAStaleOrg(t *testing.T) {
	st := openBootstrapStore(t)
	ctx := context.Background()
	idp := newKyIdentityOrgs(t)
	srv := idp.command(st)
	var erase bool
	purge := func(org store.OrgID) (err error) {
		erase, err = purgeOrg(ctx, st, org, srv.ConfirmDeletion, nil, func(ctx context.Context, id store.OrgID) error {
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
	idp.says(http.StatusOK, `{"id":"org-c","status":"deleted","revision":3,"enabled":false,"quotas":{}}`)
	if err := purge("org-c"); err != nil || !erase || !strings.Contains(purgedPhones(erase), "told to erase") {
		t.Errorf("purge-org of an org KyIdentity deleted: %v, erase %v", err, erase)
	}
}

// An org KyIdentity reported deleted is purged by the command only while KyIdentity still says so: one
// restored to before the deletion, or away, stops it, with nothing deleted and no phone told. An org
// only the operator gives up isn't asked about.
func TestPurgeOrgAsksKyIdentityOnceMore(t *testing.T) {
	st := openBootstrapStore(t)
	ctx := t.Context()
	for k, v := range map[string]string{store.TenancySetting: "multi", store.StaffOrgSetting: "org-staff"} {
		if err := st.Settings().SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	idp := newKyIdentityOrgs(t)
	purge := func(org store.OrgID) (bool, error) {
		srv := idp.command(st) // each run of the command is a new process
		return purgeOrg(ctx, st, org, srv.ConfirmDeletion, nil, srv.PurgeDeletedOrg)
	}
	hears := func(when, phone string, want store.NativeSessionEnd) {
		t.Helper()
		if end, err := st.Sessions().NativeSessionEnded(ctx, phone, now); err != nil || end != want {
			t.Errorf("%s: %s hears %v (%v), want %v", when, phone, end, err, want)
		}
	}
	account := func(org store.OrgID) {
		t.Helper()
		phone := "phone-" + string(org)
		if err := st.Users().CreateUser(ctx, &store.User{ID: "u-" + string(org), Username: "u-" + string(org), Role: "user", Status: "active", SSOProvider: "local", OrgID: org}); err != nil {
			t.Fatal(err)
		}
		if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: phone, UserID: "u-" + string(org), CreatedAt: now, ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(time.Hour), Native: true}, store.Credentials{}); err != nil {
			t.Fatal(err)
		}
	}
	apply := func(orgs ...store.MirroredOrg) {
		t.Helper()
		if err := st.ApplyOrgs(ctx, "org-staff", orgs, orgs[len(orgs)-1].Revision); err != nil {
			t.Fatal(err)
		}
	}
	apply(store.MirroredOrg{ID: "org-a", Status: "active", Revision: 1, Enabled: true, Quotas: `{}`}, store.MirroredOrg{ID: "org-b", Status: "active", Revision: 2, Enabled: true, Quotas: `{}`})
	account("org-a")
	account("org-b")
	apply(store.MirroredOrg{ID: "org-a", Status: "deleted", Revision: 3, Quotas: `{}`})
	hears("reported deleted", "phone-org-a", store.NativeEndUnknown)

	for _, c := range []struct {
		when, orgs string
		status     int
	}{
		{"listed as active again", `{"id":"org-a","status":"active","revision":3,"enabled":true,"quotas":{}}`, http.StatusOK},
		{"no longer listed", ``, http.StatusOK},
		{"its cursor refused", ``, http.StatusConflict},
		{"KyIdentity away", ``, http.StatusBadGateway},
	} {
		idp.says(c.status, c.orgs)
		if _, err := purge("org-a"); err == nil || !strings.Contains(err.Error(), "nothing was deleted") {
			t.Errorf("%s: %v", c.when, err)
		}
		if _, err := st.Users().GetUserByID(ctx, "u-org-a"); err != nil {
			t.Fatalf("%s: the account: %v", c.when, err)
		}
		hears(c.when, "phone-org-a", store.NativeEndUnknown)
	}
	// Confirmed, it is purged; the command run once more has nothing left to ask.
	idp.says(http.StatusOK, `{"id":"org-a","status":"deleted","revision":3,"enabled":false,"quotas":{}}`)
	if erase, err := purge("org-a"); err != nil || !erase {
		t.Fatalf("confirmed: %v %v", erase, err)
	}
	idp.says(http.StatusBadGateway, ``)
	if erase, err := purge("org-a"); err != nil || !erase {
		t.Errorf("the second run: %v %v", erase, err)
	}
	hears("purged", "phone-org-a", store.NativeAccountEnded)

	// org-b is given up by the operator while KyIdentity is away. That org-c waits for an answer is nothing to it.
	if err := st.ResetAfterRestore(ctx); err != nil {
		t.Fatal(err)
	}
	apply(store.MirroredOrg{ID: "org-c", Status: "active", Revision: 4, Enabled: true, Quotas: `{}`})
	apply(store.MirroredOrg{ID: "org-c", Status: "deleted", Revision: 5, Quotas: `{}`})
	if erase, err := purge("org-b"); err != nil || erase {
		t.Errorf("the operator's own purge: %v %v", erase, err)
	}
	hears("purged by the operator", "phone-org-b", store.NativeSessionRevoked)

	// KyIdentity's report arrives after the command has begun: before its own purge, or before that of the
	// worker, which finishes first. The command says what the phones then hear.
	for i, workerFirst := range []bool{false, true} {
		org, revision := store.OrgID(fmt.Sprintf("org-late-%d", i)), int64(10+2*i)
		apply(store.MirroredOrg{ID: org, Status: "active", Revision: revision, Enabled: true, Quotas: `{}`})
		account(org)
		if err := st.ResetAfterRestore(ctx); err != nil {
			t.Fatal(err)
		}
		srv := idp.command(st)
		erase, err := purgeOrg(ctx, st, org, srv.ConfirmDeletion, nil, func(ctx context.Context, id store.OrgID) error {
			apply(store.MirroredOrg{ID: org, Status: "deleted", Revision: revision + 1, Quotas: `{}`})
			if workerFirst {
				if err := srv.PurgeDeletedOrg(ctx, id); err != nil {
					return err
				}
			}
			return srv.PurgeDeletedOrg(ctx, id)
		})
		if err != nil || !erase {
			t.Errorf("reported during the purge, worker first %v: %v %v", workerFirst, erase, err)
		}
		hears("reported during the purge", "phone-"+string(org), store.NativeAccountEnded)
	}
}

// kyIdentityOrgs is a KyIdentity that answers /api/suite/orgs with what a test says.
type kyIdentityOrgs struct {
	t      *testing.T
	url    string
	mu     sync.Mutex
	status int
	orgs   string
}

func newKyIdentityOrgs(t *testing.T) *kyIdentityOrgs {
	k := &kyIdentityOrgs{t: t, status: http.StatusBadGateway}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k.mu.Lock()
		defer k.mu.Unlock()
		if r.URL.Path != "/api/suite/orgs" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(k.status)
		_, _ = io.WriteString(w, `{"orgs":[`+k.orgs+`]}`)
	}))
	t.Cleanup(srv.Close)
	k.url = srv.URL
	return k
}

func (k *kyIdentityOrgs) says(status int, orgs string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.status, k.orgs = status, orgs
}

// command is the server purge-org builds, with this KyIdentity in its environment.
func (k *kyIdentityOrgs) command(st store.Store) *api.Server {
	k.t.Helper()
	cfg := serverConfig(k.t, config.DatabaseConfig{DataDir: k.t.TempDir()})
	cfg.SSO = config.SSOConfig{Enabled: true, KySignOnIssuer: k.url, KySignOnClientID: "kycalendar", KySignOnSecret: "s"}
	srv := api.NewServer(cfg, st)
	k.t.Cleanup(srv.StopDetached)
	return srv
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
	srv := newKyIdentityOrgs(t).command(st)
	runCLI := func(org store.OrgID) error {
		_, err := purgeOrg(ctx, st, org, srv.ConfirmDeletion, nil, func(ctx context.Context, id store.OrgID) error {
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
