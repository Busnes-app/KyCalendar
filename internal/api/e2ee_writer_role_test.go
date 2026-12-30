package api_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// midWriteStore runs meanwhile once, after a handler decided a write and before the store starts it:
// where somebody else's change of the writer's role lands when a body is slow to arrive.
type midWriteStore struct {
	store.Store
	meanwhile func()
}

func (s *midWriteStore) E2EE() store.E2EEStore { return midWriteE2EE{s.Store.E2EE(), s} }

func (s *midWriteStore) run() {
	if f := s.meanwhile; f != nil {
		s.meanwhile = nil
		f()
	}
}

type midWriteE2EE struct {
	store.E2EEStore
	s *midWriteStore
}

func (e midWriteE2EE) PutSealedObject(ctx context.Context, org store.OrgID, o *store.CalendarObject, ifMatch string, ifNoneMatch bool, version *int64, lim store.OwnerLimits) (bool, error) {
	e.s.run()
	return e.E2EEStore.PutSealedObject(ctx, org, o, ifMatch, ifNoneMatch, version, lim)
}

func (e midWriteE2EE) DeleteSealedObject(ctx context.Context, org store.OrgID, calendarID, name, ifMatch string, version *int64, writer *store.WriterCheck) error {
	e.s.run()
	return e.E2EEStore.DeleteSealedObject(ctx, org, calendarID, name, ifMatch, version, writer)
}

func (e midWriteE2EE) UpdateSealedCalendarMetadata(ctx context.Context, org store.OrgID, calendarID string, meta []byte, writer *store.WriterCheck) error {
	e.s.run()
	return e.E2EEStore.UpdateSealedCalendarMetadata(ctx, org, calendarID, meta, writer)
}

func (e midWriteE2EE) AppendChainRecord(ctx context.Context, org store.OrgID, req store.AppendChainRequest) error {
	e.s.run()
	return e.E2EEStore.AppendChainRecord(ctx, org, req)
}

func (e midWriteE2EE) PutGuestObject(ctx context.Context, org store.OrgID, o *store.CalendarObject, ifMatch string, version *int64, messages []*store.OutboxMessage, lim store.OwnerLimits) (bool, error) {
	e.s.run()
	return e.E2EEStore.PutGuestObject(ctx, org, o, ifMatch, version, messages, lim)
}

func (e midWriteE2EE) BootstrapGroupGrant(ctx context.Context, org store.OrgID, calID, groupID string, roster, grant []byte, actor string, emptyLocal bool, writer *store.WriterCheck) error {
	e.s.run()
	return e.E2EEStore.BootstrapGroupGrant(ctx, org, calID, groupID, roster, grant, actor, emptyLocal, writer)
}

// Nobody proves who wrote an entry in a shared calendar, so the server alone keeps out whoever may
// not write: a reader, somebody removed, and an editor whose role changed while their write was on
// its way.
func TestHostedWriterRole(t *testing.T) {
	_, st, cfg := newHostedTestServer(t)
	cfg.Tenancy.Sharing = true
	if err := st.ApplyOrgs(t.Context(), store.OrgID(cfg.Tenancy.StaffOrg), []store.MirroredOrg{
		{ID: "org-a", Status: "active", Revision: 2, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
	}, 2); err != nil {
		t.Fatal(err)
	}
	mid := &midWriteStore{Store: st}
	srv := api.NewServer(cfg, mid)
	t.Cleanup(srv.Close)
	env := &p4Env{t: t, srv: srv, st: st, cfg: cfg, org: "org-a"}
	alice := env.enrollHosted(isolationUser(t, st, "alice", "user", env.org))
	bob := env.enrollHosted(isolationUser(t, st, "bob", "user", env.org))
	owner := alice.user.ID
	dir := alice.fetchDir(alice, bob)
	alice.pinContacts(dir, bob)

	n := 0
	// shared is a new calendar of Alice's with one entry, in which Bob has role.
	shared := func(t *testing.T, role string) string {
		t.Helper()
		n++
		calID := fmt.Sprintf("5b0c1d5e-7a35-4c1b-9d53-2f6a1e0c4b%02d", n)
		alice.createPersonalCalendar(calID, dir)
		g, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: alice.dev, CalendarID: calID, Owner: owner, Pins: alice.pins,
			Grants: alice.fetchGrants(calID, owner, nil, nil, dir), TargetKind: "account", TargetID: bob.user.ID, Role: role})
		if err != nil {
			t.Fatal(err)
		}
		if res := alice.postGrant(calID, g); res.StatusCode != http.StatusCreated {
			t.Fatalf("grant: %d", res.StatusCode)
		}
		return calID
	}
	write := func(t *testing.T, who *p4Client, method, calID, name string, version uint64) int {
		t.Helper()
		path := "/api/e2ee/v1/calendars/" + calID + "/objects/" + name
		h := who.proof(method, path)
		if method == "DELETE" {
			h["If-Match"] = "*"
			return e2eeReq(t, srv, who.sess, method, path, nil, h).Code
		}
		body := map[string]any{"skeleton": e2eeV2Skel(name), "sealed": e2eeMustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase,
			Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: version, Provenance: "client", Sealed: []byte("by " + who.user.ID)})}
		if _, err := st.Calendars().GetObject(t.Context(), calID, name); errors.Is(err, store.ErrNotFound) {
			h["If-None-Match"] = "*"
		} else {
			h["If-Match"], body["expect_parts_version"] = "*", 1
		}
		return e2eeReq(t, srv, who.sess, method, path, body, h).Code
	}
	entry := func(t *testing.T, calID string) string {
		t.Helper()
		o, err := st.Calendars().GetObject(t.Context(), calID, "kept")
		if err != nil {
			t.Fatal(err)
		}
		return o.ETag
	}
	cutoffs := func(t *testing.T, calID string) []contentkey.Cutoff {
		t.Helper()
		gc := alice.fetchGrants(calID, owner, nil, nil, dir)
		return []contentkey.Cutoff{{ChainID: contentkey.ChainID("calendar", calID), Head: alice.fetchCalChain(calID, owner, gc, nil, dir).Heads[0], Current: true}}
	}
	lower := func(t *testing.T, calID string) {
		t.Helper()
		g, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: alice.dev, CalendarID: calID, Owner: owner, Pins: alice.pins,
			Grants: alice.fetchGrants(calID, owner, nil, nil, dir), TargetKind: "account", TargetID: bob.user.ID, Role: "reader", Cutoffs: cutoffs(t, calID)})
		if err != nil {
			t.Fatal(err)
		}
		if res := alice.postGrant(calID, g); res.StatusCode != http.StatusCreated {
			t.Fatalf("lower: %d", res.StatusCode)
		}
	}
	remove := func(t *testing.T, calID string) {
		t.Helper()
		g, err := contentkey.PlanGrantRevoke(contentkey.GrantRevokeIn{Dev: alice.dev, CalendarID: calID, Owner: owner, Pins: alice.pins,
			Grants: alice.fetchGrants(calID, owner, nil, nil, dir), TargetKind: "account", TargetID: bob.user.ID, Cutoffs: cutoffs(t, calID)})
		if err != nil {
			t.Fatal(err)
		}
		if res := alice.postGrant(calID, g); res.StatusCode != http.StatusCreated {
			t.Fatalf("remove: %d", res.StatusCode)
		}
	}
	rotate := func(t *testing.T, who *p4Client, calID string) *contentkey.ChainPlan {
		t.Helper()
		gc := alice.fetchGrants(calID, owner, nil, nil, dir)
		plan, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{Dev: who.dev, CalendarID: calID, Owner: owner,
			Chain: alice.fetchCalChain(calID, owner, gc, nil, dir), Grants: gc, Dir: dir, Pins: alice.pins})
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	// refused has Bob try every write, which must all give want and leave Alice's entry alone.
	refused := func(t *testing.T, calID string, version uint64, want int) {
		t.Helper()
		before := entry(t, calID)
		for what, code := range map[string]int{
			"a new entry": write(t, bob, "PUT", calID, "theirs", version),
			"a change":    write(t, bob, "PUT", calID, "kept", version),
			"a deletion":  write(t, bob, "DELETE", calID, "kept", version),
		} {
			if code != want {
				t.Errorf("%s: %d, want %d", what, code, want)
			}
		}
		if _, err := st.Calendars().GetObject(t.Context(), calID, "theirs"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("the refused entry: %v", err)
		}
		if after := entry(t, calID); after != before {
			t.Error("the owner's entry changed")
		}
	}

	t.Run("a reader", func(t *testing.T) {
		calID := shared(t, "reader")
		if code := write(t, alice, "PUT", calID, "kept", 1); code != http.StatusCreated {
			t.Fatal(code)
		}
		refused(t, calID, 1, http.StatusForbidden)
	})
	t.Run("somebody removed", func(t *testing.T) {
		calID := shared(t, "editor")
		if code := write(t, bob, "PUT", calID, "kept", 1); code != http.StatusCreated {
			t.Fatalf("an editor's entry: %d", code)
		}
		remove(t, calID)
		refused(t, calID, 1, http.StatusNotFound)
		if res := alice.postCalPlan(calID, rotate(t, alice, calID)); res.StatusCode != http.StatusCreated {
			t.Fatalf("rotate: %d", res.StatusCode)
		}
		refused(t, calID, 1, http.StatusNotFound)
		refused(t, calID, 2, http.StatusNotFound)
	})
	for change, c := range map[string]struct {
		do   func(*testing.T, string)
		want int
	}{"lowered": {lower, http.StatusForbidden}, "removed": {remove, http.StatusNotFound}} {
		for what, name := range map[string]string{"PUT new": "theirs", "PUT change": "kept", "DELETE": "kept"} {
			t.Run(change+" during "+what, func(t *testing.T) {
				calID := shared(t, "editor")
				if code := write(t, alice, "PUT", calID, "kept", 1); code != http.StatusCreated {
					t.Fatal(code)
				}
				before := entry(t, calID)
				method := what
				if name == "theirs" || what == "PUT change" {
					method = "PUT"
				}
				mid.meanwhile = func() { c.do(t, calID) }
				if code := write(t, bob, method, calID, name, 1); code != c.want {
					t.Errorf("%d, want %d", code, c.want)
				}
				if mid.meanwhile != nil {
					t.Error("the write never reached the store")
				}
				if _, err := st.Calendars().GetObject(t.Context(), calID, "theirs"); !errors.Is(err, store.ErrNotFound) {
					t.Errorf("the refused entry: %v", err)
				}
				if after := entry(t, calID); after != before {
					t.Error("the owner's entry changed")
				}
			})
		}
		t.Run(change+" during a key change", func(t *testing.T) {
			calID := shared(t, "manager")
			plan := rotate(t, bob, calID)
			mid.meanwhile = func() { c.do(t, calID) }
			if res := bob.postCalPlan(calID, plan); res.StatusCode != c.want {
				t.Errorf("%d, want %d", res.StatusCode, c.want)
			}
		})
	}

	// An owner who is erased leaves a calendar a group has to a member of it, and what they had under way
	// is a stranger's. The owner stored at the write decides, also where the old one still has an account.
	if err := st.Groups().CreateGroup(t.Context(), &store.Group{ID: "grp-heirs", DisplayName: "Heirs", OrgID: env.org}); err != nil {
		t.Fatal(err)
	}
	if err := st.Org(env.org).AddGroupMember(t.Context(), "grp-heirs", bob.user.ID); err != nil {
		t.Fatal(err)
	}
	for i, what := range []string{"PUT new", "PUT change", "DELETE", "a rename", "a key change",
		"PUT new", "PUT change", "DELETE", "a rename", "a key change"} {
		erased := i < 5
		t.Run(map[bool]string{true: "the owner erased", false: "another owner"}[erased]+" during "+what, func(t *testing.T) {
			n++
			calID := fmt.Sprintf("5b0c1d5e-7a35-4c1b-9d53-2f6a1e0c4b%02d", n)
			carol := env.enrollHosted(isolationUser(t, st, fmt.Sprintf("carol%d", n), "user", env.org))
			dir := carol.fetchDir(carol, bob)
			carol.createPersonalCalendar(calID, dir)
			execSQL(t, cfg, `INSERT INTO calendar_grants (calendar_id, group_id, role, org_id) VALUES ('`+calID+`', 'grp-heirs', 'reader', 'org-a')`)
			if code := write(t, carol, "PUT", calID, "kept", 1); code != http.StatusCreated {
				t.Fatal(code)
			}
			before := entry(t, calID)
			named, err := st.Calendars().GetCalendarByID(t.Context(), calID)
			if err != nil {
				t.Fatal(err)
			}
			chain := carol.fetchCalChain(calID, carol.user.ID, nil, nil, dir)
			plan, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{Dev: carol.dev, CalendarID: calID, Owner: carol.user.ID,
				Chain: chain, Dir: dir, Pins: carol.pins})
			if err != nil {
				t.Fatal(err)
			}
			mid.meanwhile = func() {
				if !erased {
					execSQL(t, cfg, `UPDATE calendars SET owner_id = 'bob' WHERE id = '`+calID+`'`)
				} else if err := st.Users().DeleteUser(t.Context(), carol.user.ID); err != nil {
					t.Error(err)
				}
			}
			var code int
			switch what {
			case "PUT new":
				code = write(t, carol, "PUT", calID, "theirs", 1)
			case "PUT change":
				code = write(t, carol, "PUT", calID, "kept", 1)
			case "DELETE":
				code = write(t, carol, "DELETE", calID, "kept", 1)
			case "a rename":
				path := "/api/e2ee/v1/calendars/" + calID + "/metadata"
				code = e2eeReq(t, srv, carol.sess, "PUT", path, map[string]any{"sealed_metadata": e2eeTestMeta(t, string(env.org), calID, 1, "Theirs")}, carol.proof("PUT", path)).Code
			default:
				code = carol.postCalPlan(calID, plan).StatusCode
			}
			if code != http.StatusNotFound {
				t.Errorf("%d, want 404", code)
			}
			if mid.meanwhile != nil {
				t.Fatal("the write never reached the store")
			}
			cal, err := st.Calendars().GetCalendarByID(t.Context(), calID)
			if err != nil || cal.OwnerID != bob.user.ID {
				t.Fatalf("the calendar wasn't handed over: %v", err)
			}
			if !bytes.Equal(cal.SealedMetadata, named.SealedMetadata) {
				t.Error("the name changed")
			}
			if _, err := st.Calendars().GetObject(t.Context(), calID, "theirs"); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("the refused entry: %v", err)
			}
			if after := entry(t, calID); after != before {
				t.Error("the entry changed")
			}
		})
	}
}

// A group's manager names its calendar, and no longer does once their role changed on the way.
func TestGroupNameRoleInTheWrite(t *testing.T) {
	env := newP4Env(t)
	mid := &midWriteStore{Store: env.st}
	env.srv = api.NewServer(env.cfg, mid)
	t.Cleanup(env.srv.Close)
	adm := env.enroll("u_gn_adm", "gn-adm@example.com", "admin")
	alice := env.enroll("u_gn_alice", "gn-alice@example.com", "user")
	dir := alice.fetchDir(adm, alice)
	const gid, calID = "grp_gn", "cal_gn"
	created := func(what string, res *http.Response) {
		t.Helper()
		if res.StatusCode != http.StatusCreated {
			t.Fatalf("%s: %d", what, res.StatusCode)
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	gen, err := contentkey.PlanOrgRootGenesis(adm.dev, dir[adm.user.ID].Bundles, "confirm", 0, nil)
	must(err)
	created("org root", adm.postOrgRoot(gen))
	root := adm.fetchOrgRoot(dir)
	must(env.st.Groups().CreateGroup(t.Context(), &store.Group{ID: gid, DisplayName: gid, OrgID: env.org}))
	bundle, _ := dir[alice.user.ID].Bundles.Head()
	add, err := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: adm.dev, GroupID: gid, Root: root, Dir: dir, MemberAccount: alice.user.ID, MemberBundle: bundle})
	must(err)
	created("roster", adm.postRoster(gid, add))
	rosters := map[string]*contentkey.AuthChain{gid: alice.fetchRoster(gid, root, dir)}
	groupKey, err := contentkey.PlanGroupCreate(alice.dev, gid, rosters[gid], root, dir, alice.pins)
	must(err)
	created("group key", alice.postGroupPlan(gid, groupKey))
	groups := map[string]*contentkey.KeyChain{gid: alice.fetchGroupChain(gid, rosters[gid], dir)}
	must(env.st.Calendars().CreateCalendar(t.Context(), &store.Calendar{
		ID: calID, OrgID: env.org, OwnerKind: "group", OwnerID: calID, Slug: calID, Components: []string{"VEVENT"}}, 0))
	grant, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: adm.dev, CalendarID: calID, Root: root, Rosters: rosters,
		TargetKind: "group", TargetID: gid, Role: "manager", ConfirmedBootstrap: true})
	must(err)
	created("grant", adm.postGrant(calID, grant))
	gc := alice.fetchGrants(calID, "", root, rosters, dir)
	in := contentkey.CalendarChainIn{Dev: alice.dev, CalendarID: calID, Grants: gc, Rosters: rosters, GroupChains: groups, Dir: dir, Pins: alice.pins}
	first, err := contentkey.PlanCalendarCreate(in)
	must(err)
	created("calendar key", alice.postCalPlan(calID, first))
	in.Chain = alice.fetchCalChain(calID, "", gc, rosters, dir)
	next, err := contentkey.PlanCalendarRotate(in)
	must(err)

	seal := func(key *contentkey.CalendarKey, name string) []byte {
		meta, err := key.SealCalendarMeta(string(env.org), name, "")
		must(err)
		return meta
	}
	rename := func(name string) int {
		const path = "/api/e2ee/v1/calendars/" + calID + "/metadata"
		return e2eeReq(t, env.srv, alice.sess, "PUT", path, map[string]any{"sealed_metadata": seal(first.CalendarKey, name)}, alice.proof("PUT", path)).Code
	}
	keyChange := func(name string) int {
		return alice.postCalPlan(calID, next, seal(next.CalendarKey, name)...).StatusCode
	}
	setRole := func(role string) {
		must(env.st.Org(env.org).SetGrant(t.Context(), store.CalendarGrant{CalendarID: calID, GroupID: gid, Role: role}))
	}
	if code := rename("Team"); code != http.StatusOK {
		t.Fatalf("a manager's rename: %d", code)
	}
	named, err := env.st.Calendars().GetCalendarByID(t.Context(), calID)
	must(err)
	for what, do := range map[string]func(string) int{"a rename": rename, "a name beside a key change": keyChange} {
		for change, c := range map[string]struct {
			do, undo func()
			want     int
		}{
			"lowered": {func() { setRole("editor") }, func() { setRole("manager") }, http.StatusForbidden},
			"removed": {func() { must(env.st.Groups().RemoveGroupMember(t.Context(), gid, alice.user.ID)) },
				func() { must(env.st.Org(env.org).AddGroupMember(t.Context(), gid, alice.user.ID)) }, http.StatusNotFound},
		} {
			mid.meanwhile = c.do
			if code := do("Theirs"); code != c.want {
				t.Errorf("%s during %s: %d, want %d", change, what, code, c.want)
			}
			c.undo()
		}
	}
	if cal, err := env.st.Calendars().GetCalendarByID(t.Context(), calID); err != nil || !bytes.Equal(cal.SealedMetadata, named.SealedMetadata) {
		t.Fatalf("the name changed: %v", err)
	}
	if code := keyChange("Team"); code != http.StatusCreated {
		t.Fatalf("a manager's name beside a key change: %d", code)
	}
}
