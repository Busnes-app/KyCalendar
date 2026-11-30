package api

import (
	"context"
	"net/http"
	"os"
	"testing"

	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// Tenancy spec step 6: two multi-tenant servers on one PostgreSQL database, sharing nothing
// in memory. A sign-in on one is a session on the other, suspension takes effect on both,
// and neither replica admits staff by password. TestLimitsAreSharedAcrossReplicas retains
// password window coverage for single-tenant replicas.
const staffPassword = "StaffPassword-123!"

func TestTwoMultiTenantReplicasShareOneDatabase(t *testing.T) {
	if os.Getenv("KY_TEST_POSTGRES_DSN") == "" {
		t.Skip("PostgreSQL only: set KY_TEST_POSTGRES_DSN")
	}
	a, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active", "org-staff": "active"})
	cfg := *a.config
	cfg.Database.DataDir = t.TempDir()
	st, err := store.Open(context.Background(), cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	b := NewServer(&cfg, st)
	t.Cleanup(b.StopDetached)
	b.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kc", "", idp.Client()))

	idp.extra, idp.roles = map[string]any{"org_id": "org-a"}, nil
	session := ssoSession(ssoLogin(t, a, idp, "alice", "sid-alice"))
	if session == nil || !signedIn(a, session) || !signedIn(b, session) {
		t.Fatal("a sign-in on A is not a session on B")
	}

	list := &orgList{orgs: `{"id":"org-a","status":"suspended","revision":2,"enabled":true,"quotas":{}}`}
	idp.suite = list.serve
	a.SyncOrgs(context.Background())
	if signedIn(a, session) || signedIn(b, session) {
		t.Fatal("a suspension polled on A did not refuse both servers")
	}

	hash, err := password.Hash(staffPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.store.Users().CreateUser(context.Background(), &store.User{ID: "usr_breakglass", Username: "breakglass", PasswordHash: hash,
		Role: "admin", Status: "active", SSOProvider: "local", OrgID: "org-staff"}); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]*Server{"A": a, "B": b} {
		if code := passwordLogin(t, s, "breakglass", staffPassword); code != http.StatusNotFound {
			t.Errorf("%s: hosted staff password sign-in: %d, want 404", name, code)
		}
	}
}
