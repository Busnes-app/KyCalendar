package api_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// What sharing does today once the sharer's keys name another address than their account.
func TestShareAfterTheSharersAddressChanged(t *testing.T) {
	srv, st, cfg := newHostedTestServer(t)
	cfg.Tenancy.Sharing = true
	if err := st.ApplyOrgs(t.Context(), store.OrgID(cfg.Tenancy.StaffOrg), []store.MirroredOrg{
		{ID: "org-a", Status: "active", Revision: 2, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
	}, 2); err != nil {
		t.Fatal(err)
	}
	env := &p4Env{t: t, srv: srv, st: st, cfg: cfg, org: "org-a"}
	alice := env.enrollHosted(isolationUser(t, st, "alice", "user", env.org))
	bob := env.enrollHosted(isolationUser(t, st, "bob", "user", env.org))
	const calID = "5b0c1d5e-7a35-4c1b-9d53-2f6a1e0c4b7d"
	dir := alice.fetchDir(alice, bob)
	alice.pinContacts(dir, bob)
	key := alice.createPersonalCalendar(calID, dir)

	signed := alice.user.Email
	if _, err := env.db().ExecContext(t.Context(), "UPDATE users SET email = 'alicia@example.com' WHERE id = '"+alice.user.ID+"'"); err != nil {
		t.Fatal(err)
	}
	g, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: alice.dev, CalendarID: calID, Owner: alice.user.ID, Pins: alice.pins,
		Grants: alice.fetchGrants(calID, alice.user.ID, nil, nil, dir), TargetKind: "account", TargetID: bob.user.ID, Role: "reader"})
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postGrant(calID, g); res.StatusCode != http.StatusCreated {
		t.Fatalf("grant: %d", res.StatusCode)
	}
	gc := alice.fetchGrants(calID, alice.user.ID, nil, nil, dir)
	plan, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{Dev: alice.dev, CalendarID: calID, Owner: alice.user.ID, Dir: dir, Pins: alice.pins,
		Chain: alice.fetchCalChain(calID, alice.user.ID, gc, nil, dir), Grants: gc, HeldKeys: map[uint64]*contentkey.CalendarKey{1: key}, AccountTargets: map[string][]uint64{bob.user.ID: {1}}})
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postCalPlan(calID, plan); res.StatusCode != http.StatusCreated {
		t.Fatalf("wrap: %d", res.StatusCode)
	}
	// Bob's page asks for the address alice signed, and nobody has it.
	if r := e2eeReq(t, srv, bob.sess, "GET", "/api/e2ee/v1/accounts/lookup?email="+url.QueryEscape(signed), nil, nil); r.Code != http.StatusNotFound {
		t.Fatalf("lookup: %d %s", r.Code, r.Body.String())
	}
}
