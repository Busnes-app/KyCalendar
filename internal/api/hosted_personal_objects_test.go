package api_test

import (
	"encoding/json"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/store"
)

func TestHostedPersonalObjectListing(t *testing.T) {
	srv, st, cfg := newHostedTestServer(t)
	if err := st.ApplyOrgs(t.Context(), store.OrgID(cfg.Tenancy.StaffOrg), []store.MirroredOrg{
		{ID: "org-a", Status: "active", Revision: 2, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
		{ID: "org-b", Status: "active", Revision: 2, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
	}, 2); err != nil {
		t.Fatal(err)
	}
	env := p4Env{t: t, srv: srv, st: st, cfg: cfg, org: "org-a"}
	u := isolationUser(t, st, "owner", "user", env.org)
	owner := env.enrollHosted(u)
	path := "/api/e2ee/v1/calendars/" + api.CalendarIDForTest("cal-init-owner") + "/objects?limit=2"
	reply := e2eeReq(t, srv, owner.sess, "GET", path, nil, nil)
	var page struct {
		Names []string
		More  bool `json:"has_more"`
	}
	if reply.Code != 200 || json.Unmarshal(reply.Body.Bytes(), &page) != nil || page.Names == nil || len(page.Names) != 0 || page.More {
		t.Fatalf("empty personal collection returned %d %s", reply.Code, reply.Body.String())
	}
	for _, org := range []store.OrgID{"org-a", "org-b"} {
		other := isolationUser(t, st, "reader-"+string(org), "user", org)
		r := e2eeReq(t, srv, makeE2EESession(t, st, cfg, other), "GET", path, nil, nil)
		if r.Code != 404 {
			t.Fatalf("non-holder in %s got %d", org, r.Code)
		}
	}
}
