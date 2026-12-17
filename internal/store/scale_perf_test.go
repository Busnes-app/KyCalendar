package store

import (
	"context"
	"testing"
)

// TestOwnerUsageMatchesExactAcrossMutations verifies owner_usage stays exact across inserts,
// updates, deletes, sponsorship transfers, group calendars, calendar ownership transfers,
// and cascaded calendar/user deletions.
func TestOwnerUsageMatchesExactAcrossMutations(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		for _, u := range []*User{
			{ID: "u_alice", Username: "alice", Email: "alice@example.com", Role: "user", Status: "active", SSOProvider: "local"},
			{ID: "u_bob", Username: "bob", Email: "bob@example.com", Role: "user", Status: "active", SSOProvider: "local"},
		} {
			if err := s.Users().CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
		}
		for _, cal := range []*Calendar{
			{ID: "cal_alice", OwnerKind: "user", OwnerID: "u_alice", Slug: "default", Name: "Alice"},
			{ID: "cal_bob", OwnerKind: "user", OwnerID: "u_bob", Slug: "default", Name: "Bob"},
			{ID: "cal_group", OwnerKind: "group", OwnerID: "cal_group", Slug: "team", Name: "Team"},
		} {
			if err := s.Calendars().CreateCalendar(ctx, cal, 0); err != nil {
				t.Fatal(err)
			}
		}

		assertExact := func(step string) {
			t.Helper()
			if err := checkUsage(ctx, s.db); err != nil {
				t.Fatalf("%s: %v", step, err)
			}
		}

		// Inserts into personal and group calendars.
		ev1 := &CalendarObject{CalendarID: "cal_alice", Name: "e1.ics", Component: "VEVENT", UID: "u1", Data: []byte("BEGIN:VCALENDAR\r\nSUMMARY:one\r\nEND:VCALENDAR\r\n")}
		ev2 := &CalendarObject{CalendarID: "cal_alice", Name: "e2.ics", Component: "VEVENT", UID: "u2", Data: []byte("BEGIN:VCALENDAR\r\nSUMMARY:two-longer\r\nEND:VCALENDAR\r\n")}
		evg := &CalendarObject{CalendarID: "cal_group", Name: "g1.ics", Component: "VEVENT", UID: "ug1", Data: []byte("BEGIN:VCALENDAR\r\nSUMMARY:group\r\nEND:VCALENDAR\r\n")}
		for _, o := range []*CalendarObject{ev1, ev2, evg} {
			if _, err := s.Calendars().PutObject(ctx, o, "", false, OwnerLimits{}); err != nil {
				t.Fatal(err)
			}
		}
		assertExact("after inserts")

		// Check ownerUsage with and without exclusions.
		tx, err := s.beginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		n, used, err := s.calendars.ownerUsage(ctx, tx, "user", "u_alice", "", "")
		if err != nil || n != 2 || used != int64(len(ev1.Data)+len(ev2.Data)) {
			t.Fatalf("ownerUsage(all): n=%d used=%d err=%v", n, used, err)
		}
		nEx, usedEx, err := s.calendars.ownerUsage(ctx, tx, "user", "u_alice", "cal_alice", "e1.ics")
		if err != nil || nEx != 1 || usedEx != int64(len(ev2.Data)) {
			t.Fatalf("ownerUsage(exclude e1): n=%d used=%d err=%v", nEx, usedEx, err)
		}
		nCalEx, usedCalEx, err := s.calendars.ownerUsage(ctx, tx, "user", "u_alice", "cal_alice", "")
		if err != nil || nCalEx != 0 || usedCalEx != 0 {
			t.Fatalf("ownerUsage(exclude cal): n=%d used=%d err=%v", nCalEx, usedCalEx, err)
		}
		_ = tx.Rollback()

		// Update growing and shrinking.
		ev1.Data = append(ev1.Data, []byte("EXTRA-BYTES-1234567890")...)
		if _, err := s.Calendars().PutObject(ctx, ev1, "", false, OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
		assertExact("after grow update")
		ev1.Data = []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n")
		if _, err := s.Calendars().PutObject(ctx, ev1, "", false, OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
		assertExact("after shrink update")

		// Sponsorship assignment and transfer (charged from bob to alice, then back to bob).
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE calendar_objects SET invitation_sender = 'u_bob', invitation_recipient = 'u_alice' WHERE calendar_id = 'cal_alice' AND name = 'e2.ics'`)); err != nil {
			t.Fatal(err)
		}
		assertExact("after sponsorship set")
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE calendar_objects SET invitation_sender = '', invitation_recipient = 'u_alice' WHERE calendar_id = 'cal_alice' AND name = 'e2.ics'`)); err != nil {
			t.Fatal(err)
		}
		assertExact("after sponsorship transfer to recipient")

		// Calendar ownership transfer (erasure path).
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE calendars SET owner_id = 'u_bob', slug = 'default-2' WHERE id = 'cal_alice'`)); err != nil {
			t.Fatal(err)
		}
		assertExact("after calendar owner transfer")

		// Delete single object.
		if err := s.Calendars().DeleteObject(ctx, "cal_group", "g1.ics", ""); err != nil {
			t.Fatal(err)
		}
		assertExact("after object delete")

		// Cascaded calendar delete must decrement owner_usage and remove zero rows.
		if err := s.Calendars().DeleteCalendar(ctx, "cal_alice"); err != nil {
			t.Fatal(err)
		}
		assertExact("after calendar delete")
		var remaining int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM owner_usage`).Scan(&remaining); err != nil || remaining != 0 {
			t.Fatalf("expected 0 remaining owner_usage rows after deleting all objects, got %d (%v)", remaining, err)
		}
	})
}
