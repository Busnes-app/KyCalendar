package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

func TestHostedKeyringLoginStart(t *testing.T) {
	base, idp := multiTenantSignIn(t, "org-staff", nil)
	cfg := *base.config
	cfg.Tenancy.Multi = true
	s := NewServer(&cfg, base.store)
	t.Cleanup(s.Close)
	s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kycalendar", "", idp.Client()))
	const path = "/api/sso/kysignon/login"
	seed, err := xwing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	pk := base64.RawURLEncoding.EncodeToString(seed.Public().Bytes())
	start := func(method, route, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, route, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		for _, c := range cookies {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	if got := start("GET", path+"?keyring_pk="+pk, ""); got.Code != 400 || len(got.Result().Cookies()) != 0 {
		t.Errorf("GET with a handoff key: %d", got.Code)
	}
	for _, tc := range []struct{ key, landing string }{{"", "/"}, {"invalid", "/"}, {pk, "//outside.test"}, {pk, "/#/tasks"}, {pk, "/api/settings"}} {
		body, _ := json.Marshal(map[string]string{"keyring_pk": tc.key, "return_to": tc.landing})
		if got := start("POST", path, string(body)); got.Code != 400 || len(got.Result().Cookies()) != 0 {
			t.Errorf("invalid input: %d", got.Code)
		}
	}
	body, _ := json.Marshal(map[string]any{"keyring_pk": pk, "return_to": "/calendar", "auto": true})
	got := start("POST", path, string(body))
	var result struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
	if got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &result) != nil || got.Header().Get("Cache-Control") != "no-store" || got.Header().Get("Location") != "" {
		t.Fatalf("POST status %d, expected no-store JSON", got.Code)
	}
	target, err := url.Parse(result.AuthorizeURL)
	if err != nil || target.Query().Get("keyring_pk") != pk || !strings.HasPrefix(result.AuthorizeURL, idp.URL+"/authorize?") || target.Query().Get("code_challenge_method") != "S256" {
		t.Fatal("authorize response did not bind recipient and PKCE")
	}
	if repeated := start("POST", path, string(body), got.Result().Cookies()...); repeated.Code != http.StatusConflict {
		t.Errorf("repeated automatic start: %d", repeated.Code)
	}
}

func TestHostedCalendarHandoffPrincipals(t *testing.T) {
	base, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active", "org-staff": "active"})
	cfg := *base.config
	cfg.Tenancy.Multi = true
	cfg.Tenancy.StaffOrg = "org-staff"
	s := NewServer(&cfg, base.store)
	t.Cleanup(s.Close)
	s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kycalendar", "", idp.Client()))
	for _, tc := range []struct {
		name, org, appRole, localRole string
		delivered, expected           bool
	}{
		{"member", "org-a", "", "user", true, true}, {"member-skip", "org-a", "", "user", false, true},
		{"tenant-admin", "org-a", "kycalendar.admin", "signing_admin", true, true},
		{"wrong-grant", "org-a", "other.admin", "user", true, true}, {"staff", "org-staff", "kycalendar.admin", "admin", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, err := xwing.Generate()
			if err != nil {
				t.Fatal(err)
			}
			pk := base64.RawURLEncoding.EncodeToString(key.Public().Bytes())
			startBody, _ := json.Marshal(map[string]any{"return_to": "/calendar", "keyring_pk": pk, "auto": false})
			start := httptest.NewRequest("POST", "/api/sso/kysignon/login", strings.NewReader(string(startBody)))
			start.Header.Set("Content-Type", "application/json")
			login := httptest.NewRecorder()
			s.ServeHTTP(login, start)
			var response struct {
				URL string `json:"authorizeUrl"`
			}
			if login.Code != 200 || json.Unmarshal(login.Body.Bytes(), &response) != nil {
				t.Fatalf("start: %d", login.Code)
			}
			target, err := url.Parse(response.URL)
			if err != nil {
				t.Fatal(err)
			}
			idp.nonce = target.Query().Get("nonce")
			idp.sub = tc.name
			idp.roles = nil
			if tc.appRole != "" {
				idp.roles = []string{tc.appRole}
			}
			idp.extra = map[string]any{"aud": "kycalendar", "email": tc.name + "@example.test", "auth_time": time.Now().Unix(), "org_id": tc.org, "keyring_handoff": map[string]any{"org_id": tc.org, "delivered": tc.delivered, "key_version": 1}}
			cb := httptest.NewRequest("GET", "/api/sso/kysignon/callback?code=spent&state="+target.Query().Get("state"), nil)
			for _, c := range login.Result().Cookies() {
				cb.AddCookie(c)
			}
			landing := httptest.NewRecorder()
			s.ServeHTTP(landing, cb)
			if landing.Code != 302 || landing.Header().Get("Location") != "/calendar" || ssoSession(landing) == nil {
				t.Fatalf("callback: %d %s", landing.Code, landing.Header().Get("Location"))
			}
			u, err := base.store.Users().GetUserBySSO(t.Context(), "kysignon", tc.name)
			if err != nil || u.Role != tc.localRole {
				t.Fatalf("role: %v %v", u, err)
			}
			request := func(method, path, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				for _, c := range landing.Result().Cookies() {
					r.AddCookie(c)
					if c.Name == "ky_csrf" {
						r.Header.Set("X-CSRF-Token", c.Value)
					}
				}
				w := httptest.NewRecorder()
				s.ServeHTTP(w, r)
				return w
			}
			if tc.localRole == "signing_admin" {
				for _, path := range []string{"/api/calendars", "/api/e2ee/v1/calendars", "/api/e2ee/v1/accounts/me/pending-shares", "/api/booking-types", "/api/admin/users"} {
					if w := request("GET", path, ""); w.Code != 403 {
						t.Errorf("%s: %d", path, w.Code)
					}
				}
			}
			if tc.localRole == "admin" {
				if w := request("POST", "/api/e2ee/v1/org/root", "{}"); w.Code != 403 {
					t.Errorf("staff signing: %d", w.Code)
				}
			}
			const path = "/api/auth/sso/keyring-binding"
			w := request("POST", path, `{"delivered":true}`)
			var b struct {
				Expected  bool   `json:"handoff_expected"`
				Delivered bool   `json:"delivered"`
				Cap       string `json:"enrollment_cap_sealed"`
				PK        string `json:"keyring_pk"`
			}
			if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &b) != nil || b.Expected != tc.expected || b.Delivered != tc.delivered || b.PK != pk || (b.Cap != "") != tc.delivered {
				t.Fatalf("unexpected handoff, status %d, expected=%v delivered=%v sealed=%v", w.Code, b.Expected, b.Delivered, b.Cap != "")
			}
			if b.Cap != "" {
				packet, err := base64.RawURLEncoding.DecodeString(b.Cap)
				if err != nil {
					t.Fatal(err)
				}
				aad, _ := json.Marshal([]string{calendarCapLabel, tc.org, tc.name, "spent", pk})
				secret, err := xwing.Open(key, append([]byte(calendarCapLabel+"\x00"), aad...), aad, packet)
				if err != nil || len(secret) != 32 {
					t.Fatal("recipient could not open its enrollment capability")
				}
				verifyHostedEnrollment(t, s, u, secret, pk, request)
				clear(secret)
			}
			if again := request("POST", path, ""); again.Code != 404 {
				t.Fatalf("second claim: %d", again.Code)
			}
		})
	}
}

func verifyHostedEnrollment(t *testing.T, s *Server, u *store.User, capability []byte, pk string, request func(string, string, string) *httptest.ResponseRecorder) {
	t.Helper()
	slot, err := contentkey.NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	device, err := contentkey.NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	signing, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	idKey, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	org := string(store.OrgOf(u))
	in := contentkey.WebEnrollmentInput{Org: org, Account: u.ID, Email: u.Email, Device: contentkey.Device{ID: "browser", Kind: contentkey.ClientWebKeyring, XWing: device.PublicKey(), Signing: signing.Public().Bytes()}, SlotPublic: slot.PublicKey(), Wrapped: append([]byte{1, 0, 0, 0, 1}, bytes.Repeat([]byte{7}, 64)...)}
	if u.Role == "user" {
		in.CalendarID = "cal-" + u.ID
		in.TaskListID = "tasks-" + u.ID
	}
	batch, err := contentkey.BuildWebEnrollment(in, idKey)
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/e2ee/v1/accounts/me/enroll"
	submit := func(c contentkey.EnrollmentCommitment, want int) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"batch": batch, "enrollment_proof": c.Proof, "enrollment_commit_sig": c.Signature})
		if err != nil {
			t.Fatal(err)
		}
		w := request("POST", path, string(body))
		if w.Code != want {
			t.Fatalf("enroll: got %d %s, want %d", w.Code, w.Body.String(), want)
		}
	}
	sign := func() contentkey.EnrollmentCommitment {
		t.Helper()
		c, err := batch.SignCommitment(idKey, capability, org, u.SSOSubject, "spent", pk)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	signed := sign()
	submit(contentkey.EnrollmentCommitment{}, 403)
	batch.Wrapped[5] ^= 1
	submit(signed, 403)
	batch.Wrapped[5] ^= 1
	if u.Role == store.SigningAdminRole {
		batch.Tasks = &contentkey.WebEnrollmentCalendar{}
		submit(sign(), 400)
		batch.Tasks = nil
	}
	saved := batch.Device
	batch.Device = batch.Bundle
	submit(sign(), 400)
	batch.Device = saved
	slots, err := s.store.E2EE().ListAccountKeySlots(t.Context(), store.OrgOf(u), u.ID)
	if err != nil || len(slots) != 0 {
		t.Fatalf("refused setup wrote a slot: %v", err)
	}
	// A failure creating the second personal collection must roll back even the
	// consumed setup allowance, so the same signed request may succeed on retry.
	if u.Role == "user" {
		limit := s.config.Calendar.MaxCalendarsPerUser
		s.config.Calendar.MaxCalendarsPerUser = 1
		submit(signed, 507)
		s.config.Calendar.MaxCalendarsPerUser = limit
	}
	submit(signed, 201)
	submit(signed, 409)
	slots, err = s.store.E2EE().ListAccountKeySlots(t.Context(), store.OrgOf(u), u.ID)
	if err != nil || len(slots) != 1 || slots[0].SlotID != "keyring" || !bytes.Equal(slots[0].Wrapped, batch.Wrapped) {
		t.Fatalf("missing committed keyring: %v", err)
	}
	cals, err := s.store.Calendars().ListCalendarsByOwner(t.Context(), "user", u.ID)
	want := 2
	if u.Role == store.SigningAdminRole {
		want = 0
	}
	if err != nil || len(cals) != want {
		t.Fatalf("committed %d collections, want %d: %v", len(cals), want, err)
	}
}
