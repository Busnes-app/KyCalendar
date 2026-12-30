package api_test

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// The owner stops a share in the browser: the member is out with the first record, the calendar
// takes no writes until its key changed, and the change goes through although another member is
// switched off, whose access comes back with their account.
func TestHostedStopSharing(t *testing.T) {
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
	carol := env.enrollHosted(isolationUser(t, st, "carol", "user", env.org))
	owner := alice.user.ID
	const calID = "5b0c1d5e-7a35-4c1b-9d53-2f6a1e0c4b7d"
	base := "/api/e2ee/v1/calendars/" + calID
	dir := alice.fetchDir(alice, bob, carol)
	alice.pinContacts(dir, bob, carol)
	keys := map[uint64]*contentkey.CalendarKey{1: alice.createPersonalCalendar(calID, dir)}
	must := func(what string, res *http.Response, err error) {
		t.Helper()
		if err != nil || res.StatusCode != http.StatusCreated {
			t.Fatalf("%s: %v %v", what, err, res)
		}
	}
	for who, role := range map[*p4Client]string{bob: "manager", carol: "editor"} {
		g, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: alice.dev, CalendarID: calID, Owner: owner, Pins: alice.pins,
			Grants: alice.fetchGrants(calID, owner, nil, nil, dir), TargetKind: "account", TargetID: who.user.ID, Role: role})
		if err != nil {
			t.Fatal(err)
		}
		must("grant", alice.postGrant(calID, g), nil)
	}
	gc := alice.fetchGrants(calID, owner, nil, nil, dir)
	share := func(who *p4Client) *http.Response {
		t.Helper()
		plan, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{Dev: alice.dev, CalendarID: calID, Owner: owner, Dir: dir, Pins: alice.pins,
			Chain: alice.fetchCalChain(calID, owner, gc, nil, dir), Grants: gc, HeldKeys: keys, AccountTargets: map[string][]uint64{who.user.ID: {1}}})
		if err != nil {
			t.Fatal(err)
		}
		return alice.postCalPlan(calID, plan)
	}
	must("share", share(bob), nil)

	put := func(name string, replace bool, version uint64, seqs ...uint64) int {
		t.Helper()
		// The first of several parts is the one stored before, under the first key.
		var ps []contentkey.PartV2
		for _, seq := range seqs {
			v := version
			if seq == 1 && len(seqs) > 1 {
				v = 1
			}
			ps = append(ps, contentkey.PartV2{Kind: contentkey.PartBase, Seq: seq, Ref: contentkey.RefCalendar, KeyVersion: v, Provenance: "client", Sealed: []byte("ct")})
		}
		h := alice.proof("PUT", base+"/objects/"+name)
		body := map[string]any{"skeleton": e2eeV2Skel(name), "sealed": e2eeMustKCP2(t, ps...)}
		if replace {
			h["If-Match"] = "*"
			body["expect_parts_version"] = 1
		} else {
			h["If-None-Match"] = "*"
		}
		return e2eeReq(t, srv, alice.sess, "PUT", base+"/objects/"+name, body, h).Code
	}
	if code := put("kept", false, 1, 1); code != http.StatusCreated {
		t.Fatalf("write before: %d", code)
	}

	setStatus := func(who *p4Client, status string) {
		t.Helper()
		u := *who.user
		u.Status = status
		if err := st.Users().UpdateUser(t.Context(), &u); err != nil {
			t.Fatal(err)
		}
	}
	sealName := func(key *contentkey.CalendarKey, name string) []byte {
		t.Helper()
		meta, err := key.SealCalendarMeta(string(env.org), name, "")
		if err != nil {
			t.Fatal(err)
		}
		return meta
	}
	// A manager may change the key, but the name of a personal calendar is its owner's alone, beside
	// a key change and by itself.
	byBob, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{Dev: bob.dev, CalendarID: calID, Owner: owner,
		Chain: alice.fetchCalChain(calID, owner, gc, nil, dir), Grants: gc, Dir: dir, Pins: alice.pins})
	if err != nil {
		t.Fatal(err)
	}
	before, err := st.Calendars().GetCalendarByID(t.Context(), calID)
	if err != nil {
		t.Fatal(err)
	}
	if res := bob.postCalPlan(calID, byBob, sealName(byBob.CalendarKey, "Theirs")...); res.StatusCode != http.StatusForbidden {
		t.Fatalf("a manager's name beside a key change: %d", res.StatusCode)
	}
	if w := e2eeReq(t, srv, bob.sess, "PUT", base+"/metadata", map[string]any{"sealed_metadata": sealName(keys[1], "Theirs")},
		bob.proof("PUT", base+"/metadata")); w.Code != http.StatusForbidden {
		t.Fatalf("a manager's rename: %d %s", w.Code, w.Body)
	}
	if cal, err := st.Calendars().GetCalendarByID(t.Context(), calID); err != nil || !bytes.Equal(cal.SealedMetadata, before.SealedMetadata) {
		t.Fatalf("the name after a manager's: %v", err)
	}
	// Carol's account is switched off before they were given the key; the owner doesn't know.
	setStatus(carol, "disabled")
	if res := share(carol); res.StatusCode != http.StatusForbidden {
		t.Fatalf("a share with a member who is switched off: %d", res.StatusCode)
	}
	revoke, err := contentkey.PlanGrantRevoke(contentkey.GrantRevokeIn{Dev: alice.dev, CalendarID: calID, Owner: owner, Grants: gc, Pins: alice.pins,
		TargetKind: "account", TargetID: bob.user.ID,
		Cutoffs: []contentkey.Cutoff{{ChainID: contentkey.ChainID("calendar", calID), Head: alice.fetchCalChain(calID, owner, gc, nil, dir).Heads[0], Current: true}}})
	if err != nil {
		t.Fatal(err)
	}
	must("revoke", alice.postGrant(calID, revoke), nil)
	if w := e2eeReq(t, srv, bob.sess, "GET", base+"/objects", nil, nil); w.Code != http.StatusNotFound {
		t.Fatalf("the removed member lists events: %d", w.Code)
	}
	if got := bob.fetchWraps(false); len(got.Calendar) != 2 {
		t.Fatalf("the removed member is served %d keys, want their own two", len(got.Calendar))
	}
	if code := put("waits", false, 1, 1); code != http.StatusConflict {
		t.Fatalf("a write before the key change: %d", code)
	}

	gc = alice.fetchGrants(calID, owner, nil, nil, dir)
	rotate, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{Dev: alice.dev, CalendarID: calID, Owner: owner,
		Chain: alice.fetchCalChain(calID, owner, gc, nil, dir), Grants: gc, Dir: dir, Pins: alice.pins})
	if err != nil {
		t.Fatal(err)
	}
	// The name comes with the new key, or the calendar has none: it must be under that very key and
	// sealed. A refused one leaves the key as it was.
	for what, c := range map[string]struct {
		res  *http.Response
		want int
	}{
		"a name under the replaced key": {alice.postCalPlan(calID, rotate, sealName(keys[1], "Home")...), http.StatusBadRequest},
		"a name that isn't sealed":      {alice.postCalPlan(calID, rotate, []byte("Home")...), http.StatusUnprocessableEntity},
	} {
		if c.res.StatusCode != c.want {
			t.Fatalf("%s: %d, want %d", what, c.res.StatusCode, c.want)
		}
	}
	if code := put("waits", false, 1, 1); code != http.StatusConflict {
		t.Fatalf("a write after refused key changes: %d", code)
	}
	named := sealName(rotate.CalendarKey, "Home")
	must("rotate", alice.postCalPlan(calID, rotate, named...), nil)
	if cal, err := st.Calendars().GetCalendarByID(t.Context(), calID); err != nil || !bytes.Equal(cal.SealedMetadata, named) {
		t.Fatalf("the name after the key change: %v", err)
	}
	keys[2] = rotate.CalendarKey

	// A tab that missed the change still holds the first key.
	if code := put("stale", false, 1, 1); code != http.StatusConflict {
		t.Fatalf("new content under the replaced key: %d", code)
	}
	if code := put("kept", true, 1, 2); code != http.StatusConflict {
		t.Fatalf("an edit under the replaced key: %d", code)
	}
	if code := put("kept", true, 2, 1, 2); code != http.StatusOK {
		t.Fatalf("an edit under the new key beside what was stored: %d", code)
	}
	if code := put("new", false, 2, 1); code != http.StatusCreated {
		t.Fatalf("a write under the new key: %d", code)
	}
	rename := func(version uint32) int {
		return e2eeReq(t, srv, alice.sess, "PUT", base+"/metadata", map[string]any{
			"sealed_metadata": e2eeTestMeta(t, string(env.org), calID, version, "Renamed")}, alice.proof("PUT", base+"/metadata")).Code
	}
	if old, now := rename(1), rename(2); old == http.StatusOK || now != http.StatusOK {
		t.Fatalf("a new name under the old and the new key: %d %d", old, now)
	}

	// Carol is back: the new key was kept for them, and the owner can share the first one now.
	setStatus(carol, "active")
	carol.sess = makeE2EESession(t, st, cfg, carol.user)
	plan, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{Dev: alice.dev, CalendarID: calID, Owner: owner, Dir: dir, Pins: alice.pins,
		Chain: alice.fetchCalChain(calID, owner, gc, nil, dir), Grants: gc, HeldKeys: keys, AccountTargets: map[string][]uint64{carol.user.ID: {1}}})
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postCalPlan(calID, plan, sealName(keys[2], "Garden")...); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("a name beside a share: %d", res.StatusCode)
	}
	withKey := *plan
	withKey.CalendarKey = keys[2]
	if res := alice.postCalPlan(calID, &withKey, sealName(keys[2], "Garden")...); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("a name beside a share that names the key: %d", res.StatusCode)
	}
	must("share again", alice.postCalPlan(calID, plan), nil)
	if got := carol.openMyCalKeysDirect(calID, carol.fetchCalChain(calID, owner, gc, nil, dir), dir); len(got) != 2 {
		t.Fatalf("back again, the member opens %d keys, want 2", len(got))
	}

	// An administrator's approval carries no calendar's name.
	api.SetOrgAdminClaimForTest(srv, env.org, owner, crypto.SHA256Hex([]byte(alice.sess.token)))
	const root = "/api/e2ee/v1/org/root"
	for what, c := range map[string]struct {
		body map[string]any
		want int
	}{
		"with a name": {map[string]any{"sealed_metadata": sealName(keys[2], "Garden")}, http.StatusForbidden},
		"empty":       {map[string]any{}, http.StatusBadRequest},
	} {
		if w := e2eeReq(t, srv, alice.sess, "POST", root, c.body, alice.proof("POST", root)); w.Code != c.want {
			t.Fatalf("an approval %s: %d %s, want %d", what, w.Code, w.Body, c.want)
		}
	}
}
