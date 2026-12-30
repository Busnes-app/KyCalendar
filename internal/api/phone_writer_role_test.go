package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

func (e midWriteE2EE) PutPhoneObject(ctx context.Context, org store.OrgID, by store.PhoneWriteAuth, o *store.CalendarObject, base store.PhoneBase, lim store.OwnerLimits) (bool, error) {
	e.s.run()
	return e.E2EEStore.PutPhoneObject(ctx, org, by, o, base, lim)
}

func (e midWriteE2EE) DeletePhoneObject(ctx context.Context, org store.OrgID, by store.PhoneWriteAuth, calendarID, name string, base store.PhoneBase, writer *store.WriterCheck) error {
	e.s.run()
	return e.E2EEStore.DeletePhoneObject(ctx, org, by, calendarID, name, base, writer)
}

// A phone's write asks for the writer's role as the web's does, and beside it for a calendar nobody else
// ever had. Both hold at the write itself: what changes after the handler decided counts.
func TestPhoneWriterRoleInTheWrite(t *testing.T) {
	w := newP6WorldWith(t, func(c *config.Config) { c.Tenancy.Sharing = true })
	mid := &midWriteStore{Store: w.st}
	w.srv = api.NewServer(w.env.cfg, mid)
	t.Cleanup(w.srv.Close)
	w.env.srv = w.srv
	alice, bob, owner := w.alice, w.bob, w.alice.user.ID
	dir := alice.fetchDir(alice, bob)
	alice.pinContacts(dir, bob)
	alicePhone, bobPhone := w.newPhone(alice, 0), w.newPhone(bob, 0)
	alicePhone.mustRegister()
	bobPhone.mustRegister()

	post := func(t *testing.T, calID string, g contentkey.Record, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if res := alice.postGrant(calID, g); res.StatusCode != http.StatusCreated {
			t.Fatalf("grant: %d", res.StatusCode)
		}
	}
	cutoffs := func(calID string) []contentkey.Cutoff {
		gc := alice.fetchGrants(calID, owner, nil, nil, dir)
		return []contentkey.Cutoff{{ChainID: contentkey.ChainID("calendar", calID), Head: alice.fetchCalChain(calID, owner, gc, nil, dir).Heads[0], Current: true}}
	}
	give := func(t *testing.T, calID, role string, cut []contentkey.Cutoff) {
		t.Helper()
		g, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: alice.dev, CalendarID: calID, Owner: owner, Pins: alice.pins,
			Grants: alice.fetchGrants(calID, owner, nil, nil, dir), TargetKind: "account", TargetID: bob.user.ID, Role: role, Cutoffs: cut})
		post(t, calID, g, err)
	}
	share := func(role string) func(*testing.T, string) {
		return func(t *testing.T, calID string) { t.Helper(); give(t, calID, role, nil) }
	}
	lower := func(t *testing.T, calID string) { t.Helper(); give(t, calID, "reader", cutoffs(calID)) }
	stop := func(t *testing.T, calID string) {
		t.Helper()
		g, err := contentkey.PlanGrantRevoke(contentkey.GrantRevokeIn{Dev: alice.dev, CalendarID: calID, Owner: owner, Pins: alice.pins,
			Grants: alice.fetchGrants(calID, owner, nil, nil, dir), TargetKind: "account", TargetID: bob.user.ID, Cutoffs: cutoffs(calID)})
		post(t, calID, g, err)
	}
	shareAndStop := func(t *testing.T, calID string) { t.Helper(); share("editor")(t, calID); stop(t, calID) }

	n := 0
	for name, c := range map[string]struct {
		who            *phone
		before, during func(*testing.T, string)
		status         int
		code           string
	}{
		"a reader":                                 {bobPhone, share("reader"), nil, http.StatusForbidden, "phone_writer_scope"},
		"an editor":                                {bobPhone, share("editor"), nil, http.StatusForbidden, "phone_writer_scope"},
		"after a stop":                             {bobPhone, shareAndStop, nil, http.StatusNotFound, "not_found"},
		"lowered on the way":                       {bobPhone, share("editor"), lower, http.StatusForbidden, "forbidden"},
		"stopped on the way":                       {bobPhone, share("editor"), stop, http.StatusNotFound, "not_found"},
		"the owner, shared":                        {alicePhone, share("reader"), nil, http.StatusForbidden, "phone_writer_scope"},
		"the owner, after a stop":                  {alicePhone, shareAndStop, nil, http.StatusForbidden, "phone_writer_scope"},
		"the owner, shared on the way":             {alicePhone, nil, share("reader"), http.StatusForbidden, "phone_writer_scope"},
		"the owner, shared and stopped on the way": {alicePhone, nil, shareAndStop, http.StatusForbidden, "phone_writer_scope"},
	} {
		for _, what := range []string{"create", "change", "delete"} {
			t.Run(name+"/"+what, func(t *testing.T) {
				n++
				calID := fmt.Sprintf("5b0c1d5e-7a35-4c1b-9d53-2f6a1e0c5b%02d", n)
				key := alice.createPersonalCalendar(calID, dir)
				made := alicePhone.write("PUT", objectPath(calID, "e1.ics"), w.eventBody(key, "e1", "one", 0), newEntry)
				wantCode(t, "before", made, http.StatusCreated, "")
				base := baseOf(t, made)
				if c.before != nil {
					c.before(t, calID)
				}
				if c.during != nil {
					mid.meanwhile = func() { c.during(t, calID) }
				}
				match := map[string]string{"If-Match": base.ETag}
				var rec *httptest.ResponseRecorder
				switch what {
				case "create":
					rec = c.who.write("PUT", objectPath(calID, "e2.ics"), w.eventBody(key, "e2", "two", 0), newEntry)
				case "change":
					rec = c.who.write("PUT", objectPath(calID, "e1.ics"), w.eventBody(key, "e1", "two", base.PartsVersion), match)
				case "delete":
					rec = c.who.write("DELETE", deletePath(objectPath(calID, "e1.ics"), base), "", match)
				}
				wantCode(t, what, rec, c.status, c.code)
				if mid.meanwhile != nil {
					t.Error("the write never reached the store")
				}
				if got := w.objects(calID); len(got) != 1 || got["e1.ics"] == nil || got["e1.ics"].ETag != base.ETag {
					t.Error("the entries changed")
				}
			})
		}
	}
}

// The role and the limit are read under the lock a share takes: a write that began first waits for a share
// under way, and is then refused by it.
func TestPhoneWriteWaitsForAShare(t *testing.T) {
	w := newP6World(t)
	if w.db.Driver == "sqlite" {
		t.Skip("PostgreSQL only: SQLite has one writer")
	}
	alice, bob := w.newPhone(w.alice, 0), w.newPhone(w.bob, 0)
	alice.mustRegister()
	bob.mustRegister()
	lock := `SELECT pg_advisory_xact_lock(hashtextextended('calendar-total:` + string(w.env.org) + `', 0)); `
	give := `INSERT INTO calendar_account_grants (calendar_id, user_id, role, org_id) VALUES ('CAL', '` + w.bob.user.ID + `', 'editor', 'org-a')`
	for i, c := range []struct {
		name          string
		who           *phone
		before, while string
		code          string
	}{
		{"the owner, a share", alice, "", give, "phone_writer_scope"},
		{"an editor, lowered", bob, give, `UPDATE calendar_account_grants SET role = 'reader' WHERE calendar_id = 'CAL'`, "forbidden"},
		{"an editor, removed", bob, give, `DELETE FROM calendar_account_grants WHERE calendar_id = 'CAL'`, "not_found"},
	} {
		for _, what := range []string{"change", "delete"} {
			t.Run(c.name+"/"+what, func(t *testing.T) {
				calID := api.CalendarIDForTest(fmt.Sprintf("phone-share-race %d %s", i, what))
				key := w.createFeedCalendar(w.alice, calID, "Mine", "")
				base := baseOf(t, alice.write("PUT", objectPath(calID, "e1.ics"), w.eventBody(key, "e1", "one", 0), newEntry))
				if c.before != "" {
					if _, err := w.raw().ExecContext(w.ctx, strings.ReplaceAll(c.before, "CAL", calID)); err != nil {
						t.Fatal(err)
					}
				}
				method, path, body := "PUT", objectPath(calID, "e1.ics"), w.eventBody(key, "e1", "two", base.PartsVersion)
				if what == "delete" {
					method, path, body = "DELETE", deletePath(path, base), ""
				}
				err := w.meanwhile(t, lock+strings.ReplaceAll(c.while, "CAL", calID), func() error {
					return errors.New(c.who.write(method, path, body, map[string]string{"If-Match": base.ETag}).Body.String())
				})
				if !strings.Contains(err.Error(), `"code":"`+c.code+`"`) {
					t.Fatalf("%v, want %s", err, c.code)
				}
				if o := w.objects(calID)["e1.ics"]; o == nil || o.ETag != base.ETag {
					t.Fatal("the entry changed")
				}
			})
		}
	}
}
