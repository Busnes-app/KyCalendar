package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
)

// Only an empty group calendar of a customer organization goes. Whatever it got since it was listed
// keeps it.
func TestDeleteEmptyGroupCalendar(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	const staff = store.OrgID("org-staff")
	db, q := store.DBForTest(st)
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q(stmt), args...); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for _, org := range []store.OrgID{staff, "org-a"} {
		exec(`INSERT INTO orgs (id, status, revision, enabled, quotas_json) VALUES (?, 'active', 1, TRUE, '{}')`, org)
	}
	add := func(group string, org store.OrgID) string {
		t.Helper()
		if _, err := st.Org(org).ReconcileSuiteGroup(ctx, store.SCIMScope{}, store.SuiteGroup{ID: group, Name: "Name of " + group, Active: true}); err != nil {
			t.Fatal(err)
		}
		var id string
		if err := db.QueryRowContext(ctx, q(`SELECT calendar_id FROM suite_group_calendars WHERE suite_group_id = ?`), group).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	empty, event, sealed, key, record, worker := add("g-empty", "org-a"), add("g-event", "org-a"), add("g-sealed", "org-a"), add("g-key", "org-a"), add("g-record", "org-a"), add("g-worker", "org-a")
	ofStaff, ofDefault := add("g-staff", staff), add("g-default", store.DefaultOrg)
	exec(`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, components, created_at, org_id) VALUES ('cal_plain', 'group', 'cal_plain', 'group', 'Made by hand', 'VEVENT', ?, 'org-a')`, time.Now().UTC())

	listed, err := st.ListGroupCalendars(ctx, staff)
	if err != nil || len(listed) != 8 {
		t.Fatalf("listed %+v %v", listed, err)
	}
	for _, g := range listed {
		if want := g.ID != ofStaff && g.ID != ofDefault; g.Removable() != want {
			t.Errorf("before: %+v", g)
		}
	}
	// All of this arrives after the list.
	if _, err := st.Calendars().PutObject(ctx, obj(event, "a.ics", "u1", "v1", 100, nil), "", false, store.OwnerLimits{}); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE calendars SET sealed_metadata = ? WHERE id = ?`, []byte{1}, sealed)
	exec(`INSERT INTO calendar_keys (calendar_id, version, public_key) VALUES (?, 1, ?)`, key, []byte{1})
	exec(`INSERT INTO calendar_chain_records (calendar_id, chain, seq, hash, record, created_at) VALUES (?, 'calendar', 1, ?, ?, ?)`, record, make([]byte, 32), []byte{1}, time.Now().UTC())
	exec(`INSERT INTO worker_keys (id, calendar_id, wrapped, created_at) VALUES ('wk', ?, ?, ?)`, worker, []byte{1}, time.Now().UTC())
	for _, id := range []string{event, sealed, key, record, worker, ofStaff, ofDefault, "cal_plain", "cal_none"} {
		if ok, err := st.DeleteEmptyGroupCalendar(ctx, staff, id); ok || err != nil {
			t.Errorf("%s: %v %v", id, ok, err)
		}
	}
	if ok, err := st.DeleteEmptyGroupCalendar(ctx, staff, empty); !ok || err != nil {
		t.Fatalf("empty: %v %v", ok, err)
	}
	if ok, err := st.DeleteEmptyGroupCalendar(ctx, staff, empty); ok || err != nil {
		t.Fatalf("again: %v %v", ok, err)
	}
	left, err := st.ListGroupCalendars(ctx, staff)
	if err != nil || len(left) != 7 {
		t.Fatalf("left %+v %v", left, err)
	}
	for _, g := range left {
		if g.Removable() {
			t.Errorf("after: %+v", g)
		}
	}
	if n, err := store.RowCountForTest(st, "audit_records", "action = 'platform.group_calendar_removed'"); err != nil || n != 1 {
		t.Errorf("%d audit rows, %v", n, err)
	}
}
