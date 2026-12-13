package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/store"
)

func isolationUser(t *testing.T, st store.Store, id, role string, org store.OrgID) *store.User {
	t.Helper()
	u := &store.User{ID: id, Username: id, Email: id + "@example.test", Role: role, Status: "active",
		OrgID: org, SSOProvider: "kysignon", SSOSubject: "sub-" + id, SSOIssuer: "kyidentity https://id.example"}
	if err := st.Users().CreateUser(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	return u
}

func TestHostedSigningSessionCredentials(t *testing.T) {
	srv, st, cfg := newHostedTestServer(t)
	ctx := t.Context()
	if err := st.ApplyOrgs(ctx, store.OrgID(cfg.Tenancy.StaffOrg), []store.MirroredOrg{
		{ID: "org-a", Status: "active", Revision: 2, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
		{ID: "org-staff", Status: "active", Revision: 2, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
	}, 2); err != nil {
		t.Fatal(err)
	}
	member := isolationUser(t, st, "member", "user", "org-a")
	admin := isolationUser(t, st, "org-admin", "user", "org-a")
	staff := isolationUser(t, st, "staff", "admin", "org-staff")
	adminSession := makeE2EESession(t, st, cfg, admin)
	api.SetOrgAdminClaimForTest(srv, "org-a", admin.ID, adminSession.tokenHash)
	principals := []e2eeSession{makeE2EESession(t, st, cfg, member), adminSession, makeE2EESession(t, st, cfg, staff)}
	const path = "/api/e2ee/v1/org/root"
	for _, cookie := range principals {
		for _, bearer := range principals {
			t.Run(cookie.user.ID+"-cookie/"+bearer.user.ID+"-bearer", func(t *testing.T) {
				resp := e2eeReq(t, srv, cookie, "POST", path, nil, map[string]string{"Authorization": "Bearer " + bearer.token})
				var failure struct{ Code string }
				if resp.Code != http.StatusForbidden || json.Unmarshal(resp.Body.Bytes(), &failure) != nil || failure.Code != "mixed_credentials" {
					t.Fatalf("expected mixed credentials refusal, got %d %s", resp.Code, resp.Body.String())
				}
			})
		}
	}

}

func TestHostedEnrollmentCommitmentIsolation(t *testing.T) {
	for _, scenario := range []string{"other-session", "other-org", "expired-allowance", "deleted-owner"} {
		t.Run(scenario, func(t *testing.T) {
			srv, st, cfg := newHostedTestServer(t)
			ctx := t.Context()
			env := p4Env{t: t, srv: srv, st: st, cfg: cfg, org: "org-a"}
			db := rawDB(t, cfg.Database.Driver, cfg.Database.DSN)
			u := isolationUser(t, st, "member-a", "user", env.org)
			valid := env.prepareWebEnrollment(u)
			submitter := valid.session
			switch scenario {
			case "other-session":
				submitter = env.prepareWebEnrollment(u).session
			case "other-org":
				if err := st.ApplyOrgs(ctx, store.OrgID(cfg.Tenancy.StaffOrg), []store.MirroredOrg{
					{ID: "org-a", Status: "active", Revision: 2, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
					{ID: "org-b", Status: "active", Revision: 2, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
				}, 2); err != nil {
					t.Fatal(err)
				}
				env.org = "org-b"
				submitter = env.prepareWebEnrollment(isolationUser(t, st, "member-b", "user", env.org)).session
			case "expired-allowance":
				result, err := db.ExecContext(ctx, "UPDATE calendar_initial_key_setup SET expires_ms=0")
				if err != nil {
					t.Fatal(err)
				}
				if count, err := result.RowsAffected(); err != nil || count != 1 {
					t.Fatalf("expire one allowance: %d %v", count, err)
				}
			case "deleted-owner":
				if err := st.Sessions().DeleteSession(ctx, valid.session.tokenHash); err != nil {
					t.Fatal(err)
				}
				var allowances int
				if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM calendar_initial_key_setup").Scan(&allowances); err != nil || allowances != 0 {
					t.Fatalf("setup allowances after deleting the owning session: %d, %v", allowances, err)
				}
				const enroll = "/api/e2ee/v1/accounts/me/enroll"
				revoked := e2eeReq(t, srv, valid.session, "POST", enroll, valid.body, nil)
				if revoked.Code != http.StatusUnauthorized {
					t.Fatalf("deleted session: %d", revoked.Code)
				}
				// A revoked cookie is unauthenticated. Test authorization of the old
				// commitment using the same member's new, authenticated session.
				submitter = makeE2EESession(t, st, cfg, u)
			}

			resp := e2eeReq(t, srv, submitter, "POST", "/api/e2ee/v1/accounts/me/enroll", valid.body, nil)
			var failure struct{ Code string }
			if resp.Code != http.StatusForbidden || json.Unmarshal(resp.Body.Bytes(), &failure) != nil || failure.Code != "enrollment_proof_required" {
				t.Fatalf("enroll: %d %s", resp.Code, resp.Body.String())
			}
			for _, table := range []string{"key_slots", "account_keys", "account_chain_records", "calendars", "calendar_keys", "calendar_chain_records", "calendar_key_holders"} {
				var count int
				if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil || count != 0 {
					t.Errorf("%s after refusal: %d rows, %v", table, count, err)
				}
			}
			if scenario == "other-session" || scenario == "other-org" {
				if res := e2eeReq(t, srv, valid.session, "POST", "/api/e2ee/v1/accounts/me/enroll", valid.body, nil); res.Code != http.StatusCreated {
					t.Fatalf("owning session lost its valid allowance: %d %s", res.Code, res.Body.String())
				}
			}
		})
	}
}
