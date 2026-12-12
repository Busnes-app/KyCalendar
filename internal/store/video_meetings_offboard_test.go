package store

import (
	"context"
	"testing"
	"time"
)

func seedMeetingUser(t *testing.T, s *SQLStore, id, provider, sub, issuer string) (*User, *Calendar) {
	t.Helper()
	ctx := context.Background()
	u := &User{
		ID:          id,
		Username:    id,
		Email:       id + "@example.com",
		DisplayName: id,
		Role:        "user",
		Status:      "active",
		SSOProvider: provider,
		SSOSubject:  sub,
		SSOIssuer:   issuer,
	}
	if err := s.Users().CreateUser(ctx, u); err != nil {
		t.Fatalf("CreateUser(%s): %v", id, err)
	}
	cal := &Calendar{
		ID:         "cal_" + id,
		OwnerKind:  "user",
		OwnerID:    id,
		Slug:       "personal",
		Name:       "Personal",
		Components: []string{"VEVENT"},
	}
	if err := s.Calendars().CreateCalendar(ctx, cal, 0); err != nil {
		t.Fatalf("CreateCalendar(%s): %v", id, err)
	}
	return u, cal
}

func seedOpenMeeting(t *testing.T, s *SQLStore, calID, writerID, name, meetingID string) {
	t.Helper()
	ctx := context.Background()
	obj := &CalendarObject{
		CalendarID: calID,
		Name:       name,
		Component:  "VEVENT",
		UID:        meetingID,
		Data:       []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:" + meetingID + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"),
		WriterID:   writerID,
		Meeting:    &MeetingSwitch{Open: true, NewID: meetingID},
	}
	if _, err := s.Calendars().PutObject(ctx, obj, "", true, OwnerLimits{}); err != nil {
		t.Fatalf("PutObject(%s): %v", meetingID, err)
	}
}

func TestRevokeSSOUserClosesOpenMeetings(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const binding = "kyidentity https://id.example"
		alice, calA := seedMeetingUser(t, s, "usr_alice", "kysignon", "sub-alice", binding)
		bob, calB := seedMeetingUser(t, s, "usr_bob", "kysignon", "sub-bob", binding)

		seedOpenMeeting(t, s, calA.ID, alice.ID, "a1.ics", "meet_alice_open_0001")
		seedOpenMeeting(t, s, calA.ID, alice.ID, "a2.ics", "meet_alice_done_0002")
		seedOpenMeeting(t, s, calB.ID, bob.ID, "b1.ics", "meet_bob_open_000001")

		// Mark a1 synced and a2 already closed.
		if err := s.Calendars().SyncedMeeting(ctx, "meet_alice_open_0001", 1, "dig", "https://chat.example/r/1"); err != nil {
			t.Fatal(err)
		}
		if err := s.Calendars().ClosedMeeting(ctx, "meet_alice_done_0002"); err != nil {
			t.Fatal(err)
		}

		// Revoke without deactivation (e.g. MFA reset) leaves open meetings open.
		if err := s.Users().RevokeSSOUser(ctx, alice.ID, false); err != nil {
			t.Fatalf("RevokeSSOUser(false): %v", err)
		}
		m, err := s.Calendars().OpenMeeting(ctx, calA.ID, "a1.ics")
		if err != nil || m.State != "open" || m.Rev != m.DoneRev {
			t.Fatalf("after non-deactivating revoke: %+v %v", m, err)
		}

		// Revoke with deactivation marks alice's open meetings closing and due, leaves closed
		// meetings closed and bob's meeting open.
		if err := s.Users().RevokeSSOUser(ctx, alice.ID, true); err != nil {
			t.Fatalf("RevokeSSOUser(true): %v", err)
		}
		if _, err := s.Calendars().OpenMeeting(ctx, calA.ID, "a1.ics"); err != ErrNotFound {
			t.Fatalf("expected ErrNotFound for alice's closing meeting, got %v", err)
		}
		unclosed, err := s.Calendars().UnclosedMeetings(ctx, alice.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(unclosed) != 1 || unclosed[0].ID != "meet_alice_open_0001" || unclosed[0].State != "closing" || unclosed[0].Rev <= unclosed[0].DoneRev {
			t.Fatalf("alice unclosed meetings: %+v", unclosed)
		}
		if bm, err := s.Calendars().OpenMeeting(ctx, calB.ID, "b1.ics"); err != nil || bm.State != "open" {
			t.Fatalf("bob's meeting was affected: %+v %v", bm, err)
		}
	})
}

func TestSCIMRoleAndBindSignInCloseOpenMeetings(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const binding = "kyidentity https://id.example"
		scope := SCIMScope{Issuer: binding, Providers: []string{"kysignon", "scim"}}

		scimUser, scimCal := seedMeetingUser(t, s, "usr_scim", "scim", "sub-scim", binding)
		roleUser, roleCal := seedMeetingUser(t, s, "usr_role", "kysignon", "sub-role", binding)
		bindUser, bindCal := seedMeetingUser(t, s, "usr_bind", "kysignon", "sub-bind", binding)

		seedOpenMeeting(t, s, scimCal.ID, scimUser.ID, "s.ics", "meet_scim_0000000001")
		seedOpenMeeting(t, s, roleCal.ID, roleUser.ID, "r.ics", "meet_role_0000000001")
		seedOpenMeeting(t, s, bindCal.ID, bindUser.ID, "b.ics", "meet_bind_0000000001")

		// SCIM deactivation marks open meetings closing.
		deact := *scimUser
		deact.Status = "inactive"
		if err := s.Users().UpdateSCIMUser(ctx, scope, &deact, "user", "active"); err != nil {
			t.Fatalf("UpdateSCIMUser: %v", err)
		}
		if got, err := s.Calendars().UnclosedMeetings(ctx, scimUser.ID); err != nil || len(got) != 1 || got[0].State != "closing" {
			t.Fatalf("scim unclosed: %+v %v", got, err)
		}

		// RevokeSCIMUser deactivates and closes meetings only for accounts in scope.
		revUser, revCal := seedMeetingUser(t, s, "usr_scim_rev", "scim", "sub-scim-rev", binding)
		otherUser, otherCal := seedMeetingUser(t, s, "usr_other_iss", "scim", "sub-other", "kyidentity https://other.example")
		seedOpenMeeting(t, s, revCal.ID, revUser.ID, "rev.ics", "meet_scim_rev_000001")
		seedOpenMeeting(t, s, otherCal.ID, otherUser.ID, "oth.ics", "meet_other_iss_00001")
		if err := s.Users().RevokeSCIMUser(ctx, scope, otherUser.ID); err != ErrNotFound {
			t.Fatalf("RevokeSCIMUser outside scope: %v, want ErrNotFound", err)
		}
		if m, err := s.Calendars().OpenMeeting(ctx, otherCal.ID, "oth.ics"); err != nil || m.State != "open" {
			t.Fatalf("out-of-scope meeting touched: %+v %v", m, err)
		}
		if err := s.Users().RevokeSCIMUser(ctx, scope, revUser.ID); err != nil {
			t.Fatalf("RevokeSCIMUser: %v", err)
		}
		if u, err := s.Users().GetUserByID(ctx, revUser.ID); err != nil || u.Status != "inactive" {
			t.Fatalf("RevokeSCIMUser status: %+v %v", u, err)
		}
		if got, err := s.Calendars().UnclosedMeetings(ctx, revUser.ID); err != nil || len(got) != 1 || got[0].State != "closing" {
			t.Fatalf("RevokeSCIMUser unclosed: %+v %v", got, err)
		}

		// Promoting an everyday SSO user to admin marks open meetings closing.
		if err := s.Users().SetSSORole(ctx, roleUser.ID, "admin", ""); err != nil {
			t.Fatalf("SetSSORole: %v", err)
		}
		if got, err := s.Calendars().UnclosedMeetings(ctx, roleUser.ID); err != nil || len(got) != 1 || got[0].State != "closing" {
			t.Fatalf("role unclosed: %+v %v", got, err)
		}

		// BindSignIn disabling a provider marks its disabled accounts' open meetings closing.
		if _, err := s.Users().BindSignIn(ctx, System, SignInBinding{Disable: []string{"kysignon"}}, nil); err != nil {
			t.Fatalf("BindSignIn: %v", err)
		}
		if got, err := s.Calendars().UnclosedMeetings(ctx, bindUser.ID); err != nil || len(got) != 1 || got[0].State != "closing" {
			t.Fatalf("bind unclosed: %+v %v", got, err)
		}
	})
}

func TestCloseUserMeetingsTouchGuardAndDeleteUserCalendarCleanup(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const binding = "kyidentity https://id.example"
		alice, calA := seedMeetingUser(t, s, "usr_alice2", "kysignon", "sub-alice2", binding)
		bob, _ := seedMeetingUser(t, s, "usr_bob2", "kysignon", "sub-bob2", binding)

		seedOpenMeeting(t, s, calA.ID, alice.ID, "m1.ics", "meet_close_000000001")
		if err := s.Calendars().CloseUserMeetings(ctx, alice.ID); err != nil {
			t.Fatalf("CloseUserMeetings: %v", err)
		}
		if got, err := s.Calendars().UnclosedMeetings(ctx, alice.ID); err != nil || len(got) != 1 || got[0].State != "closing" {
			t.Fatalf("after CloseUserMeetings: %+v %v", got, err)
		}

		// Deactivated writer cannot open a new meeting row via touchMeeting.
		if err := s.Users().RevokeSSOUser(ctx, alice.ID, true); err != nil {
			t.Fatal(err)
		}
		seedOpenMeeting(t, s, calA.ID, alice.ID, "m2.ics", "meet_after_revoke_01")
		if _, err := s.Calendars().OpenMeeting(ctx, calA.ID, "m2.ics"); err != ErrNotFound {
			t.Fatalf("inactive user opened a meeting row: %v", err)
		}

		// Another active user's meeting on alice's personal calendar is marked closing when
		// DeleteUser deletes that personal calendar.
		seedOpenMeeting(t, s, calA.ID, bob.ID, "b_on_a.ics", "meet_bob_on_alice_01")
		if err := s.Users().DeleteUser(ctx, alice.ID); err != nil {
			t.Fatalf("DeleteUser: %v", err)
		}
		got, err := s.Calendars().UnclosedMeetings(ctx, bob.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].ID != "meet_bob_on_alice_01" || got[0].State != "closing" {
			t.Fatalf("bob's meeting on deleted personal calendar: %+v", got)
		}
		due, err := s.Calendars().DueMeetings(ctx, time.Now().UTC().Add(time.Minute), 10)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, m := range due {
			if m.ID == "meet_bob_on_alice_01" && m.State == "closing" {
				found = true
			}
		}
		if !found {
			t.Fatalf("bob's closing meeting not in DueMeetings: %+v", due)
		}
	})
}

func TestDueMeetingsProcessesClosingRowsAcrossEveryStoppedOrgState(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const staff OrgID = "org-staff"
		if err := s.RecordTenancy(ctx, true, staff, []string{"us-east-2"}); err != nil {
			t.Fatalf("RecordTenancy: %v", err)
		}
		if err := s.ServeCells([]string{"us-east-2"}); err != nil {
			t.Fatalf("ServeCells: %v", err)
		}

		type orgCase struct {
			name    string
			org     MirroredOrg
			stale   bool
			serving bool
		}
		cases := []orgCase{
			{name: "serving", org: MirroredOrg{ID: "org-serving", Status: "active", Revision: 1, Enabled: true, Quotas: `{}`, HomeRegion: "us-east-2"}, serving: true},
			{name: "suspended", org: MirroredOrg{ID: "org-suspended", Status: "suspended", Revision: 2, Enabled: true, Quotas: `{}`, HomeRegion: "us-east-2"}},
			{name: "disabled", org: MirroredOrg{ID: "org-disabled", Status: "active", Revision: 3, Enabled: false, Quotas: `{}`, HomeRegion: "us-east-2"}},
			{name: "stale", org: MirroredOrg{ID: "org-stale", Status: "active", Revision: 4, Enabled: true, Quotas: `{}`, HomeRegion: "us-east-2"}, stale: true},
			{name: "deletion_scheduled", org: MirroredOrg{ID: "org-del-sched", Status: "deletion_scheduled", Revision: 5, Enabled: true, Quotas: `{}`, HomeRegion: "us-east-2"}},
			{name: "deleted", org: MirroredOrg{ID: "org-deleted", Status: "deleted", Revision: 6, Enabled: false, Quotas: `{}`, HomeRegion: "us-east-2"}},
			{name: "off_cell", org: MirroredOrg{ID: "org-offcell", Status: "active", Revision: 7, Enabled: true, Quotas: `{}`, HomeRegion: "us-east-1"}},
		}

		// Seed every org active first so seedOpenMeeting can create open rows before stopping them.
		var initial []MirroredOrg
		for i, tc := range cases {
			initial = append(initial, MirroredOrg{
				ID:         tc.org.ID,
				Status:     "active",
				Revision:   int64(i + 1),
				Enabled:    true,
				Quotas:     `{}`,
				HomeRegion: "us-east-2",
			})
		}
		if err := s.ApplyOrgs(ctx, staff, initial, int64(len(initial))); err != nil {
			t.Fatalf("initial ApplyOrgs: %v", err)
		}

		wantDue := map[string]bool{}
		for _, tc := range cases {
			uid := "usr_" + tc.name
			u := &User{
				ID:          uid,
				Username:    uid,
				Email:       uid + "@example.com",
				DisplayName: uid,
				Role:        "user",
				Status:      "active",
				SSOProvider: "kysignon",
				SSOSubject:  "sub-" + tc.name,
				SSOIssuer:   "kyidentity https://id.example",
				OrgID:       tc.org.ID,
			}
			if err := s.Users().CreateUser(ctx, u); err != nil {
				t.Fatalf("CreateUser(%s): %v", tc.name, err)
			}
			cal := &Calendar{
				ID:         "cal_" + tc.name,
				OwnerKind:  "user",
				OwnerID:    uid,
				Slug:       "personal",
				Name:       "Personal",
				Components: []string{"VEVENT"},
			}
			if err := s.Calendars().CreateCalendar(ctx, cal, 0); err != nil {
				t.Fatalf("CreateCalendar(%s): %v", tc.name, err)
			}

			closingID := "meet_close_" + tc.name + "_0001"
			openID := "meet_open_" + tc.name + "_00001"
			closedID := "meet_done_" + tc.name + "_00001"
			backoffID := "meet_wait_" + tc.name + "_00001"

			seedOpenMeeting(t, s, cal.ID, uid, "closing.ics", closingID)
			seedOpenMeeting(t, s, cal.ID, uid, "open.ics", openID)
			seedOpenMeeting(t, s, cal.ID, uid, "closed.ics", closedID)
			seedOpenMeeting(t, s, cal.ID, uid, "backoff.ics", backoffID)

			if err := s.Calendars().ClosedMeeting(ctx, closedID); err != nil {
				t.Fatalf("ClosedMeeting(%s): %v", tc.name, err)
			}
			// Mark closingID and backoffID closing (keep openID open).
			if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE video_meetings SET state = 'closing', rev = rev + 1, next_attempt_at = ? WHERE id = ?`), time.Now().UTC().Add(-time.Minute), closingID); err != nil {
				t.Fatalf("mark closing(%s): %v", tc.name, err)
			}
			if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE video_meetings SET state = 'closing', rev = rev + 1, next_attempt_at = ? WHERE id = ?`), time.Now().UTC().Add(time.Hour), backoffID); err != nil {
				t.Fatalf("mark backoff(%s): %v", tc.name, err)
			}
			if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE video_meetings SET next_attempt_at = ? WHERE id = ?`), time.Now().UTC().Add(-time.Minute), openID); err != nil {
				t.Fatalf("mark open due(%s): %v", tc.name, err)
			}

			wantDue[closingID] = true
			if tc.serving {
				wantDue[openID] = true
			}
		}

		// Transition each org to its target state. Note: ApplyOrgs(deleted) also marks open rows
		// closing, so restore org-deleted's open row afterwards to test open-vs-closing filtering.
		var updates []MirroredOrg
		rev := int64(len(cases) + 1)
		for _, tc := range cases {
			o := tc.org
			o.Revision = rev
			rev++
			updates = append(updates, o)
		}
		if err := s.ApplyOrgs(ctx, staff, updates, rev); err != nil {
			t.Fatalf("target ApplyOrgs: %v", err)
		}
		// Age org-stale past OrgFresh.
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE orgs SET seen_at = seen_at - ? WHERE id = ?`), int64(OrgFresh.Seconds())+60, OrgID("org-stale")); err != nil {
			t.Fatalf("age org-stale: %v", err)
		}
		// Restore org-deleted's open row to state='open' to confirm DueMeetings still excludes open
		// rows in deleted orgs while including closing rows.
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE video_meetings SET state = 'open', next_attempt_at = ? WHERE id = ?`), time.Now().UTC().Add(-time.Minute), "meet_open_deleted_00001"); err != nil {
			t.Fatalf("restore open row for org-deleted: %v", err)
		}

		for _, tc := range cases {
			ok, err := s.OrgServes(ctx, tc.org.ID)
			if err != nil {
				t.Fatalf("OrgServes(%s): %v", tc.name, err)
			}
			if ok != tc.serving {
				t.Fatalf("OrgServes(%s) = %v, want %v", tc.name, ok, tc.serving)
			}
		}

		due, err := s.Calendars().DueMeetings(ctx, time.Now().UTC(), 100)
		if err != nil {
			t.Fatalf("DueMeetings: %v", err)
		}
		gotDue := map[string]bool{}
		for _, m := range due {
			gotDue[m.ID] = true
		}
		for id := range wantDue {
			if !gotDue[id] {
				t.Errorf("missing expected due meeting %s (got %v)", id, gotDue)
			}
		}
		for id := range gotDue {
			if !wantDue[id] {
				t.Errorf("unexpected due meeting %s (want %v)", id, wantDue)
			}
		}

		// Defense-in-depth: FailedMeeting must not mark a closing meeting done, while it still
		// marks an open meeting done.
		var closingRev, openRev int64
		for _, m := range due {
			switch m.ID {
			case "meet_close_suspended_0001":
				closingRev = m.Rev
			case "meet_open_serving_00001":
				openRev = m.Rev
			}
		}
		if err := s.Calendars().FailedMeeting(ctx, "meet_close_suspended_0001", closingRev, "no_user"); err != nil {
			t.Fatalf("FailedMeeting(closing): %v", err)
		}
		if err := s.Calendars().FailedMeeting(ctx, "meet_open_serving_00001", openRev, "no_user"); err != nil {
			t.Fatalf("FailedMeeting(open): %v", err)
		}
		after, err := s.Calendars().DueMeetings(ctx, time.Now().UTC(), 100)
		if err != nil {
			t.Fatalf("DueMeetings after FailedMeeting: %v", err)
		}
		afterIDs := map[string]bool{}
		for _, m := range after {
			afterIDs[m.ID] = true
		}
		if !afterIDs["meet_close_suspended_0001"] {
			t.Fatalf("FailedMeeting cleared a closing meeting from DueMeetings")
		}
		if afterIDs["meet_open_serving_00001"] {
			t.Fatalf("FailedMeeting did not clear an open meeting from DueMeetings")
		}
	})
}
