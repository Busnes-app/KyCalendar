package api_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// sharer is somebody with a calendar of their own, and what their browser does with it.
type sharer struct {
	*p4Client
	owner string
	calID string
	dir   contentkey.Directory
	keys  map[uint64]*contentkey.CalendarKey
}

func newSharer(c *p4Client, calID string, with ...*p4Client) *sharer {
	dir := c.fetchDir(append(with, c)...)
	c.pinContacts(dir, with...)
	return &sharer{p4Client: c, owner: c.user.ID, calID: calID, dir: dir, keys: map[uint64]*contentkey.CalendarKey{1: c.createPersonalCalendar(calID, dir)}}
}

// by is what c, who has the calendar too, does with it.
func (s *sharer) by(c *p4Client) *sharer {
	c.pins = s.pins
	return &sharer{p4Client: c, owner: s.owner, calID: s.calID, dir: s.dir}
}

func (s *sharer) grants() *contentkey.AuthChain {
	return s.fetchGrants(s.calID, s.owner, nil, nil, s.dir)
}

func (s *sharer) chain() *contentkey.KeyChain {
	return s.fetchCalChain(s.calID, s.user.ID, s.grants(), nil, s.dir)
}

func (s *sharer) cutoff() contentkey.Cutoff {
	return contentkey.Cutoff{ChainID: contentkey.ChainID("calendar", s.calID), Head: s.chain().Heads[0], Current: true}
}

func (s *sharer) grant(who *p4Client, role string, cutoffs ...contentkey.Cutoff) (int, string) {
	s.env.t.Helper()
	owner := s.owner
	if owner != s.user.ID {
		owner = "" // our planner leaves a personal calendar to its owner; the chain takes a manager's grant too
	}
	rec, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: s.dev, CalendarID: s.calID, Owner: owner, Pins: s.pins,
		Grants: s.grants(), TargetKind: "account", TargetID: who.user.ID, Role: role, Cutoffs: cutoffs})
	if err != nil {
		s.env.t.Fatal(err)
	}
	res := s.postGrant(s.calID, rec)
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body)
}

func (s *sharer) giveKey(who *p4Client) int {
	s.env.t.Helper()
	plan, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{Dev: s.dev, CalendarID: s.calID, Owner: s.user.ID, Dir: s.dir, Pins: s.pins,
		Chain: s.chain(), Grants: s.grants(), HeldKeys: s.keys, AccountTargets: map[string][]uint64{who.user.ID: {1}}})
	if err != nil {
		s.env.t.Fatal(err)
	}
	return s.postCalPlan(s.calID, plan).StatusCode
}

func (s *sharer) revoke(who *p4Client) int {
	s.env.t.Helper()
	rec, err := contentkey.PlanGrantRevoke(contentkey.GrantRevokeIn{Dev: s.dev, CalendarID: s.calID, Owner: s.user.ID, Grants: s.grants(), Pins: s.pins,
		TargetKind: "account", TargetID: who.user.ID, Cutoffs: []contentkey.Cutoff{s.cutoff()}})
	if err != nil {
		s.env.t.Fatal(err)
	}
	return s.postGrant(s.calID, rec).StatusCode
}

// changeKey gives the calendar its next key, for everyone who still has access.
func (s *sharer) changeKey() int {
	s.env.t.Helper()
	plan, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{Dev: s.dev, CalendarID: s.calID, Owner: s.user.ID,
		Chain: s.chain(), Grants: s.grants(), Dir: s.dir, Pins: s.pins})
	if err != nil {
		s.env.t.Fatal(err)
	}
	return s.postCalPlan(s.calID, plan).StatusCode
}

// sees reports whether the server hands c the calendar.
func (s *sharer) sees(c *p4Client) bool {
	return e2eeReq(s.env.t, s.env.srv, c.sess, "GET", "/api/e2ee/v1/calendars/"+s.calID+"/objects", nil, nil).Code == http.StatusOK
}

func (e *p4Env) moveAddress(c *p4Client, to string) {
	e.t.Helper()
	if _, err := e.db().ExecContext(e.t.Context(), "UPDATE users SET email = '"+to+"' WHERE id = '"+c.user.ID+"'"); err != nil {
		e.t.Fatal(err)
	}
}

const addressSyncSecret = "directory-secret-of-at-least-32-bytes"

// addressWorld is a hosted server with sharing open and two organizations: alice shares a calendar
// with bob (manager) and carol (reader) in org-a, where dan has none; erin has one of her own in org-b.
func addressWorld(t *testing.T) (env *p4Env, alice *sharer, bob, carol, dan *p4Client, erin *sharer, frank *p4Client) {
	t.Helper()
	srv, st, cfg := newHostedTestServer(t, func(c *config.Config) { c.SSO.KySignOnHMACSecret = addressSyncSecret })
	cfg.Tenancy.Sharing = true
	var orgs []store.MirroredOrg
	for _, id := range []store.OrgID{"org-a", "org-b"} {
		orgs = append(orgs, store.MirroredOrg{ID: id, Status: "active", Revision: 2, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"})
	}
	if err := st.ApplyOrgs(t.Context(), store.OrgID(cfg.Tenancy.StaffOrg), orgs, 2); err != nil {
		t.Fatal(err)
	}
	env = &p4Env{t: t, srv: srv, st: st, cfg: cfg, org: "org-a"}
	other := &p4Env{t: t, srv: srv, st: st, cfg: cfg, org: "org-b"}
	member := func(e *p4Env, name string) *p4Client {
		return e.enrollHosted(isolationUser(t, st, name, "user", e.org))
	}
	a := member(env, "alice")
	bob, carol, dan = member(env, "bob"), member(env, "carol"), member(env, "dan")
	e := member(other, "erin")
	frank = member(other, "frank")
	alice = newSharer(a, "5b0c1d5e-7a35-4c1b-9d53-2f6a1e0c4b7d", bob, carol, dan)
	erin = newSharer(e, "6c1d2e6f-8b46-4d2c-8e64-307b2f1d5c8e", frank)
	for who, role := range map[*p4Client]string{bob: "manager", carol: "reader"} {
		if code, body := alice.grant(who, role); code != http.StatusCreated {
			t.Fatalf("a share before the change: %d %s", code, body)
		}
		if code := alice.giveKey(who); code != http.StatusCreated {
			t.Fatalf("the key before the change: %d", code)
		}
	}
	return env, alice, bob, carol, dan, erin, frank
}

// Whoever gets a calendar looks up the address its owner signed. Once that isn't the owner's any more,
// nobody gets more access; what was shared before stays, and all of it can be taken away.
func TestNoShareOnceTheOwnersAddressChanged(t *testing.T) {
	env, alice, bob, carol, dan, erin, frank := addressWorld(t)
	env.moveAddress(alice.p4Client, "alicia@example.test")

	records := func() (n int) {
		t.Helper()
		if err := env.db().QueryRow(`SELECT COUNT(*) FROM calendar_chain_records WHERE chain = 'grant'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := records()
	for what, c := range map[string]struct {
		who  *p4Client
		role string
	}{
		"another person": {dan, "reader"},
		"a higher role":  {carol, "editor"},
	} {
		if code, body := alice.grant(c.who, c.role); code != http.StatusForbidden || !strings.Contains(body, `"address_changed"`) {
			t.Errorf("%s: %d %s", what, code, body)
		}
	}
	if code, body := alice.by(bob).grant(dan, "reader"); code != http.StatusForbidden || !strings.Contains(body, `"owner_address_changed"`) {
		t.Errorf("a manager's share: %d %s", code, body)
	}
	if now := records(); now != before {
		t.Fatalf("%d grants, want the %d of before", now, before)
	}
	var refusals int
	if err := env.db().QueryRow(`SELECT COUNT(*) FROM audit_records WHERE action = 'e2ee.grant_refused' AND details LIKE '%another address%'`).Scan(&refusals); err != nil || refusals != 3 {
		t.Errorf("%d refusals on record, %v", refusals, err)
	}
	// Another organization's owner isn't concerned.
	if code, body := erin.grant(frank, "reader"); code != http.StatusCreated {
		t.Errorf("another organization's share: %d %s", code, body)
	}

	// A recipient's own change stops nothing either.
	env.moveAddress(carol, "caroline@example.test")
	if !alice.sees(bob) || !alice.sees(carol) {
		t.Fatal("what was shared before is gone")
	}
	if code, body := alice.grant(bob, "reader", alice.cutoff()); code != http.StatusCreated {
		t.Fatalf("a lower role: %d %s", code, body)
	}
	if code := alice.revoke(carol); code != http.StatusCreated {
		t.Fatalf("taking access away: %d", code)
	}
	if code := alice.changeKey(); code != http.StatusCreated {
		t.Fatalf("the key change after it: %d", code)
	}
	if !alice.sees(bob) || alice.sees(carol) {
		t.Fatalf("after it bob sees %v, carol %v", alice.sees(bob), alice.sees(carol))
	}

	env.moveAddress(alice.p4Client, "Alice@Example.test") // the case of an address says nothing
	if code, body := alice.grant(dan, "reader"); code != http.StatusCreated {
		t.Fatalf("with the signed address back: %d %s", code, body)
	}
}

// Only the owner's address is looked up: a manager whose own changed goes on.
func TestAManagersShareOnceTheirAddressChanged(t *testing.T) {
	env, alice, bob, _, dan, _, _ := addressWorld(t)
	env.moveAddress(bob, "robert@example.test")
	if code, body := alice.by(bob).grant(dan, "reader"); code != http.StatusCreated {
		t.Fatalf("a manager's share: %d %s", code, body)
	}
}

// Somebody whose address changed is deleted and erased like anybody, as the owner of a shared calendar
// and as a person one is shared with.
func TestRemovalOnceTheAddressChanged(t *testing.T) {
	env, alice, bob, carol, _, erin, _ := addressWorld(t)
	env.moveAddress(alice.p4Client, "alicia@example.test")
	env.moveAddress(bob, "robert@example.test")
	if err := env.st.Settings().SetSetting(t.Context(), sso.KeyBound, "kyidentity https://id.example"); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	send := func(event string, c *p4Client) {
		t.Helper()
		at = at.Add(time.Second)
		raw, _ := json.Marshal(map[string]any{"id": c.user.SSOSubject, "org_id": "org-a", "active": false, "roles": []any{}, "emails": []any{}, "meta": map[string]any{"version": `W/"2"`}})
		h, err := syncauth.Sign([]byte(addressSyncSecret), at, event, event+c.user.ID, raw)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/api/sso/kysignon/sync", bytes.NewReader(raw))
		h.Apply(r)
		w := httptest.NewRecorder()
		env.srv.ServeHTTP(w, r)
		if w.Code != http.StatusNoContent {
			t.Fatalf("%s of %s: %d %s", event, c.user.ID, w.Code, w.Body)
		}
	}
	gone := func(c *p4Client) {
		t.Helper()
		if _, err := env.st.Users().GetUserByID(t.Context(), c.user.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s after the erasure: %v", c.user.ID, err)
		}
		var keys int
		if err := env.db().QueryRow(`SELECT COUNT(*) FROM account_chain_records WHERE user_id = '` + c.user.ID + `'`).Scan(&keys); err != nil || keys != 0 {
			t.Fatalf("%s left %d records with their address (%v)", c.user.ID, keys, err)
		}
	}

	send("user.deleted", bob)
	if alice.sees(bob) || !alice.sees(carol) {
		t.Fatal("the deletion of one person it is shared with")
	}
	send("user.erased", bob)
	gone(bob)
	if !alice.sees(alice.p4Client) || !alice.sees(carol) {
		t.Fatal("the erasure of one person took the calendar from others")
	}
	send("user.deleted", alice.p4Client)
	if alice.sees(alice.p4Client) {
		t.Fatal("the owner is still signed in")
	}
	send("user.erased", alice.p4Client)
	gone(alice.p4Client)
	if _, err := env.st.Calendars().GetCalendarByID(t.Context(), alice.calID); !errors.Is(err, store.ErrNotFound) || alice.sees(carol) {
		t.Fatalf("the erased owner's calendar: %v", err)
	}
	if !erin.sees(erin.p4Client) {
		t.Fatal("another organization's calendar is gone")
	}
}

// A self-hosted server names people by their account: a changed address stops no share there.
func TestSelfHostedShareOnceTheAddressChanged(t *testing.T) {
	env := newP4Env(t)
	bob := env.enroll("usr_bob", "bob@example.test", "user")
	alice := newSharer(env.enroll("usr_alice", "alice@example.test", "user"), "5b0c1d5e-7a35-4c1b-9d53-2f6a1e0c4b7d", bob)
	env.moveAddress(alice.p4Client, "alicia@example.test")
	if code, body := alice.grant(bob, "reader"); code != http.StatusCreated {
		t.Fatalf("a share: %d %s", code, body)
	}
}
