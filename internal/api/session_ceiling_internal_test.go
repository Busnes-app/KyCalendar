package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// Hosted multi-tenant mode enforces the 24 h absolute / 8 h sliding idle web session ceiling
// (and keeps export-only at 1 h), even if Config.Security starts with zero or 7-day defaults.
// Single-tenant mode keeps the existing 7-day fixed session unchanged.
func TestHostedVsSingleSessionCeilingHTTP(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newEnv := func(t *testing.T, multi bool) (*Server, *signingIdP, *time.Time) {
		t.Helper()
		st, err := store.Open(ctx, testdb.Config(t))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		sec := config.SecurityConfig{
			SessionSecret: strings.Repeat("s", 32),
			EncryptionKey: []byte(strings.Repeat("k", 32)),
			SessionTTL:    config.DefaultSessionTTL,
		}
		cfg := &config.Config{
			Server:   config.ServerConfig{AppURL: "https://cal.example.test", Environment: "test"},
			Security: sec,
			SSO:      config.SSOConfig{Enabled: true, AutoProvision: true},
		}
		if multi {
			cfg.Tenancy = config.TenancyConfig{Multi: true, StaffOrg: "org-staff", Cells: []string{"us-east-1"}}
			if err := st.RecordTenancy(ctx, true, "org-staff", []string{"us-east-1"}); err != nil {
				t.Fatal(err)
			}
			if err := st.ServeCells([]string{"us-east-1"}); err != nil {
				t.Fatal(err)
			}
			if err := st.ApplyOrgs(ctx, "org-staff", []store.MirroredOrg{
				{ID: "org-a", Status: "active", Enabled: true, HomeRegion: "us-east-1"},
				{ID: "org-del", Status: "deletion_scheduled", Enabled: true, HomeRegion: "us-east-1"},
			}, 1); err != nil {
				t.Fatal(err)
			}
		}
		srv := NewServer(cfg, st)
		now := time.Now().UTC().Truncate(time.Second)
		srv.sessions.Now = func() time.Time { return now }

		idp := newSigningIdP(t)
		if _, _, err := srv.bindAccounts(ctx, kyidentityAt(idp.URL)); err != nil {
			t.Fatal(err)
		}
		srv.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kc", "", idp.Client()))
		return srv, idp, &now
	}

	getMe := func(s *Server, c *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
		req.AddCookie(c)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}

	t.Run("hosted multi-tenant 24h abs / 8h idle and 1h export-only", func(t *testing.T) {
		srv, idp, clock := newEnv(t, true)
		t0 := *clock

		idp.extra = map[string]any{"org_id": "org-a"}
		w := ssoLogin(t, srv, idp, "alice", "sid-a1")
		c := ssoSession(w)
		if w.Code != http.StatusFound || c == nil {
			t.Fatalf("hosted SSO login: %d, cookie=%v", w.Code, c)
		}
		if !c.Expires.Equal(t0.Add(24*time.Hour)) || c.MaxAge != 24*3600 {
			t.Fatalf("hosted cookie Expires=%v MaxAge=%d, want +24h and 86400", c.Expires, c.MaxAge)
		}

		// Slide at +7h -> valid at +14h (past initial 8h), still alive at +23h59m59s.
		*clock = t0.Add(7 * time.Hour)
		if me := getMe(srv, c); !strings.Contains(me.Body.String(), `"authenticated":true`) {
			t.Fatalf("me at +7h: %s", me.Body.String())
		}
		*clock = t0.Add(14 * time.Hour)
		if me := getMe(srv, c); !strings.Contains(me.Body.String(), `"authenticated":true`) {
			t.Fatalf("me at +14h after slide: %s", me.Body.String())
		}
		*clock = t0.Add(21 * time.Hour)
		if me := getMe(srv, c); !strings.Contains(me.Body.String(), `"authenticated":true`) {
			t.Fatalf("me at +21h after slide: %s", me.Body.String())
		}
		// Hard cap at +24h -> signed out even though idle was only 3h.
		*clock = t0.Add(24 * time.Hour)
		if me := getMe(srv, c); !strings.Contains(me.Body.String(), `"authenticated":false`) {
			t.Fatalf("me at +24h cap: %s", me.Body.String())
		}

		// Fresh login left idle for exact 8h -> signed out.
		*clock = t0
		w2 := ssoLogin(t, srv, idp, "alice", "sid-a2")
		c2 := ssoSession(w2)
		if w2.Code != http.StatusFound || c2 == nil {
			t.Fatalf("second hosted SSO login: %d", w2.Code)
		}
		*clock = t0.Add(8 * time.Hour)
		if me := getMe(srv, c2); !strings.Contains(me.Body.String(), `"authenticated":false`) {
			t.Fatalf("me at +8h idle: %s", me.Body.String())
		}

		// Export-only stays capped at 1 h absolute.
		*clock = t0
		uDel := &store.User{
			ID: "usr_del", OrgID: "org-del", Username: "deluser", Role: "user", Status: "active",
			SSOProvider: "kysignon", SSOSubject: "del-sub", SSOIssuer: srv.signin.Load().Binding,
			CreatedAt: t0, UpdatedAt: t0,
		}
		if err := srv.store.Users().CreateUser(ctx, uDel); err != nil {
			t.Fatal(err)
		}
		idp.extra = map[string]any{"org_id": "org-del", "export_only": true}
		wExp := ssoLogin(t, srv, idp, "del-sub", "sid-exp")
		cExp := ssoSession(wExp)
		if wExp.Code != http.StatusFound || cExp == nil {
			t.Fatalf("export_only login: %d", wExp.Code)
		}
		if !cExp.Expires.Equal(t0.Add(auth.ExportOnlyTTL)) || cExp.MaxAge != 3600 {
			t.Fatalf("export_only cookie Expires=%v MaxAge=%d, want +1h and 3600", cExp.Expires, cExp.MaxAge)
		}
		*clock = t0.Add(30 * time.Minute)
		if me := getMe(srv, cExp); !strings.Contains(me.Body.String(), `"exportOnly":true`) {
			t.Fatalf("export_only me at +30m: %s", me.Body.String())
		}
		*clock = t0.Add(auth.ExportOnlyTTL)
		if me := getMe(srv, cExp); !strings.Contains(me.Body.String(), `"authenticated":false`) {
			t.Fatalf("export_only me at +1h: %s", me.Body.String())
		}
	})

	t.Run("single-tenant remains 7d fixed", func(t *testing.T) {
		srv, idp, clock := newEnv(t, false)
		t0 := *clock

		w := ssoLogin(t, srv, idp, "bob", "sid-b1")
		c := ssoSession(w)
		if w.Code != http.StatusFound || c == nil {
			t.Fatalf("single SSO login: %d", w.Code)
		}
		if !c.Expires.Equal(t0.Add(7*24*time.Hour)) || c.MaxAge != 0 {
			t.Fatalf("single cookie Expires=%v MaxAge=%d, want +7d and 0", c.Expires, c.MaxAge)
		}
		// Idle 25 hours -> still signed in on single-tenant.
		*clock = t0.Add(25 * time.Hour)
		if me := getMe(srv, c); !strings.Contains(me.Body.String(), `"authenticated":true`) {
			t.Fatalf("single me at +25h idle: %s", me.Body.String())
		}
		// Exact 7d -> signed out.
		*clock = t0.Add(7 * 24 * time.Hour)
		if me := getMe(srv, c); !strings.Contains(me.Body.String(), `"authenticated":false`) {
			t.Fatalf("single me at +7d: %s", me.Body.String())
		}
	})
}
