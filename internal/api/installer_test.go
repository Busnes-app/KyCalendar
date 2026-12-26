package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fmt"
	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/store"
	"strings"
)

func TestInstallerLiveActivationRolesAndSignedRevocation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, cfg := setupSQLiteServer(t) // installer-managed deployments are single-server SQLite
	cfg.Server.AppURL = "https://message.example.test"
	dir := t.TempDir()
	secret, directory := filepath.Join(dir, "client"), filepath.Join(dir, "directory")
	for _, p := range []string{secret, directory} {
		if err := os.WriteFile(p, []byte("private-fixture-secret"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	b := applysetup.Common{Schema: applysetup.Schema, Service: "kycalendar", SetupID: "271333e2-c221-4601-b249-563b3d828530", SSO: &applysetup.SSO{IssuerURL: "https://identity.example.test", ClientID: "message", ClientSecretFile: secret, DirectorySecretFile: directory, RedirectURI: cfg.Server.AppURL + "/api/sso/kysignon/callback"}, Admins: []applysetup.Identity{{Issuer: "https://identity.example.test", Subject: "owner-sub", Username: "owner-admin"}}, Everyday: []applysetup.Identity{{Issuer: "https://identity.example.test", Subject: "daily-sub", Username: "everyday"}}}
	raw, _ := json.Marshal(b)
	makeServer := func() *api.Server { return api.NewServer(cfg, st) }
	srv := makeServer()
	socket, err := config.InstallerSocket(cfg.Database.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	closeSetup, err := applysetup.StartLocal(ctx, socket, srv.ApplyInstaller, nil)
	if err != nil {
		t.Fatal(err)
	}
	report, err := applysetup.CallLocal(ctx, socket, raw, false)
	if err != nil || len(report.Created) != 3 || len(report.Pending) != 1 {
		t.Fatal(report, err)
	}
	if cfg.SSO.KySignOnIssuer != "" {
		t.Fatal("mutable runtime snapshot")
	}
	if err = closeSetup(); err != nil {
		t.Fatal(err)
	}
	if err = config.ApplyInstallerConfiguration(cfg, b); err != nil {
		t.Fatal(err)
	}
	srv = makeServer()
	closeSetup, err = applysetup.StartLocal(ctx, socket, srv.ApplyInstaller, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSetup()
	report, err = applysetup.CallLocal(ctx, socket, raw, true)
	if err != nil || len(report.Present) != 3 || len(report.Pending) != 0 {
		t.Fatal(report, err)
	}
	for _, sub := range []string{"owner-sub", "daily-sub"} {
		user, err := st.Users().GetUserBySSO(ctx, "kysignon", sub)
		if err != nil {
			t.Fatal(err)
		}
		login := httptest.NewRecorder()
		if _, _, err = auth.NewSessionManager(st, cfg.Security).IssueSession(ctx, login, httptest.NewRequest("GET", "/", nil), user); err != nil {
			t.Fatal(err)
		}
		request := func() *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodGet, "/api/backup/status", nil)
			for _, c := range login.Result().Cookies() {
				r.AddCookie(c)
			}
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, r)
			return w
		}
		expected := 200
		if sub == "daily-sub" {
			expected = 403
		}
		if w := request(); w.Code != expected {
			t.Fatal(sub, w.Code, w.Body.String())
		}
		update := func(event string, version int, active, admin bool, reason string) {
			t.Helper()
			roles := "[]"
			if admin {
				roles = `[{"value":"kycalendar.admin"}]`
			}
			body := fmt.Sprintf(`{"id":%q,"active":%v,"roles":%s,"ky_reason":%q,"meta":{"version":"W/\"%d\""}}`, sub, active, roles, reason, version)
			syncRequest := httptest.NewRequest("POST", "/api/installer/directory", strings.NewReader(body))
			headers, err := syncauth.Sign([]byte(cfg.SSO.KySignOnHMACSecret), time.Now(), event, fmt.Sprintf("fixture-%s-%d", sub, version), []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			headers.Apply(syncRequest)
			synced := httptest.NewRecorder()
			srv.ServeHTTP(synced, syncRequest)
			if synced.Code != 204 {
				t.Fatalf("signed %s %d: %d %s", event, version, synced.Code, synced.Body)
			}
		}
		// The app turned off for everyone pauses; turned on again, the same session works.
		update("user.updated", 2, false, false, store.ReasonOrgNotActive)
		if w := request(); w.Code != 403 || !strings.Contains(w.Body.String(), `"org_not_active"`) {
			t.Fatalf("%s paused: %d %s", sub, w.Code, w.Body)
		}
		if managed, allowed, err := st.InstallerIdentity(ctx, cfg.SSO.KySignOnIssuer, sub); err != nil || !managed || !allowed {
			t.Fatalf("%s paused: managed %v allowed %v %v", sub, managed, allowed, err)
		}
		update("user.updated", 3, true, sub == "owner-sub", "")
		if w := request(); w.Code != expected {
			t.Fatalf("%s resumed: %d %s", sub, w.Code, w.Body)
		}
		update("user.updated", 4, false, false, store.ReasonOrgNotActive)
		update("user.updated", 5, false, false, "access_ended")
		if w := request(); w.Code != 401 {
			t.Fatalf("%s, access ended after a pause: %d %s", sub, w.Code, w.Body)
		}
		update("user.updated", 6, false, false, store.ReasonOrgNotActive)
		if u, err := st.Users().GetUserBySSO(ctx, "kysignon", sub); err != nil || u.Status != "inactive" {
			t.Fatalf("%s, a pause after the access ended: %+v %v", sub, u, err)
		}
		update("user.deactivated", 7, false, false, "")
		if w := request(); w.Code != 401 {
			t.Fatal("inactive identity retained session", sub, w.Code)
		}
	}
}

func TestInstallerNetworkRejectsUntrustedForwardedHeaders(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	for _, trusted := range []bool{false, true} {
		cfg.Security.TrustedProxies = nil
		if trusted {
			cfg.Security.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("192.0.2.10/32")}
		}
		srv := api.NewServer(cfg, st)
		r := httptest.NewRequest("GET", "/api/installer/network", nil)
		r.RemoteAddr = "192.0.2.10:1234"
		r.Header.Set("X-Forwarded-For", "198.51.100.8")
		r.Header.Set("X-Forwarded-Proto", "https")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		var result struct {
			IP      string `json:"clientIp"`
			Trusted bool   `json:"proxyHeadersTrusted"`
			Scheme  string `json:"scheme"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		ip, scheme := "192.0.2.10", "http"
		if trusted {
			ip, scheme = "198.51.100.8", "https"
		}
		if result.IP != ip || result.Scheme != scheme || result.Trusted != trusted || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("network %+v", result)
		}
	}
}

func TestInstallerOffboardingRevokesSessionsAndPreservesCalendars(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, cfg := setupTestServer(t)
	cfg.Server.AppURL = "https://calendar.example.test"
	dir := t.TempDir()
	secret, directory := filepath.Join(dir, "client"), filepath.Join(dir, "directory")
	for _, p := range []string{secret, directory} {
		if err := os.WriteFile(p, []byte("private-fixture-credential"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	b := applysetup.Common{Schema: applysetup.Schema, Service: "kycalendar", SetupID: "271333e2-c221-4601-b249-563b3d828530", SSO: &applysetup.SSO{IssuerURL: "https://identity.example", ClientID: "kc", ClientSecretFile: secret, DirectorySecretFile: directory, RedirectURI: cfg.Server.AppURL + "/api/sso/kysignon/callback"}, Admins: []applysetup.Identity{{Issuer: "https://identity.example", Subject: "owner", Username: "owner-admin"}}, Everyday: []applysetup.Identity{{Issuer: "https://identity.example", Subject: "daily", Username: "everyday"}}}
	if _, err := st.ApplyInstaller(ctx, b, false); err != nil {
		t.Fatal(err)
	}
	if err := config.ApplyInstallerConfiguration(cfg, b); err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(cfg, st)
	for _, sub := range []string{"owner", "daily"} {
		user, err := st.Users().GetUserBySSO(ctx, "kysignon", sub)
		if err != nil {
			t.Fatal(err)
		}
		cookie := sessionFor(t, st, user)
		if got := call(t, srv, "GET", "/api/calendars", "", cookie); sub == "owner" && got.Code != 403 || sub == "daily" && got.Code != 200 {
			t.Fatal(sub, got.Code, got.Body.String())
		}
		if sub == "owner" {
			continue
		}
		cal := &store.Calendar{ID: "cal_fixture", OwnerKind: "user", OwnerID: user.ID, Slug: "personal", Name: "Retained calendar"}
		if err = st.Calendars().CreateCalendar(ctx, cal, 0); err != nil {
			t.Fatal(err)
		}
		if err = st.ApplyInstallerDirectory(ctx, b.SSO.IssuerURL, sub, "user.deleted", "5", "delete", false, false, "", time.Time{}); err != nil {
			t.Fatal(err)
		}
		if got := call(t, srv, "GET", "/api/calendars", "", cookie); got.Code != 401 {
			t.Fatal("session survived offboarding", got.Code)
		}
		if _, err = st.Calendars().GetCalendarByID(ctx, cal.ID); err != nil {
			t.Fatal("offboarding erased calendar", err)
		}
		if _, err = st.Users().GetUserByID(ctx, user.ID); err != nil {
			t.Fatal("offboarding erased identity", err)
		}
	}
}

// postgresDriver reports PostgreSQL for a SQLite fixture, so the PostgreSQL refusal is tested
// on every run.
type postgresDriver struct{ store.Store }

func (postgresDriver) Driver() string { return "postgres" }

// On PostgreSQL apply-setup activation is refused before anything is written; --check still
// inspects.
func TestInstallerRefusedOnPostgres(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, cfg := setupSQLiteServer(t)
	srv := api.NewServer(cfg, postgresDriver{st})
	b := applysetup.Common{Schema: applysetup.Schema, Service: "kycalendar", SetupID: "271333e2-c221-4601-b249-563b3d828530",
		SSO:    &applysetup.SSO{IssuerURL: "https://identity.example.test", ClientID: "cal", ClientSecretFile: filepath.Join(t.TempDir(), "c"), DirectorySecretFile: filepath.Join(t.TempDir(), "d"), RedirectURI: cfg.Server.AppURL + "/api/sso/kysignon/callback"},
		Admins: []applysetup.Identity{{Issuer: "https://identity.example.test", Subject: "owner-sub", Username: "owner-admin"}}}
	raw, _ := json.Marshal(b)
	if _, err := srv.ApplyInstaller(ctx, raw, false); !errors.Is(err, api.ErrInstallerPostgres) {
		t.Fatalf("apply on PostgreSQL: %v", err)
	}
	if _, err := st.Settings().GetSetting(ctx, store.InstallerConfigKey); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused apply wrote the installer configuration: %v", err)
	}
	if _, err := srv.ApplyInstaller(ctx, raw, true); errors.Is(err, api.ErrInstallerPostgres) {
		t.Fatal("--check must still inspect on PostgreSQL")
	}
}
