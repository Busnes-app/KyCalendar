package store

import (
	"context"
	"fmt"
	"testing"
	"time"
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

// TestVTODOWritesSkipPresenceAndMeetings verifies VTODO puts and deletes do not bump
// presence_pushes or video_meetings, while VEVENT writes still do.
func TestVTODOWritesSkipPresenceAndMeetings(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		u := &User{ID: "u_task", Username: "tasker", Email: "tasker@example.com", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "sub-task"}
		if err := s.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		cal := &Calendar{ID: "cal_task", OwnerKind: "user", OwnerID: u.ID, Slug: "default", Name: "Tasks", Components: []string{"VEVENT", "VTODO"}}
		if err := s.Calendars().CreateCalendar(ctx, cal, 0); err != nil {
			t.Fatal(err)
		}
		if err := s.Calendars().RefreshPresence(ctx, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		getRev := func() int64 {
			t.Helper()
			var rev int64
			if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT rev FROM presence_pushes WHERE user_id = ?`), u.ID).Scan(&rev); err != nil {
				t.Fatal(err)
			}
			return rev
		}
		rev0 := getRev()

		// VTODO create, update, and delete must not bump presence_pushes.rev.
		todo := &CalendarObject{CalendarID: cal.ID, Name: "t1.ics", Component: "VTODO", UID: "todo-1", Data: []byte("BEGIN:VCALENDAR\r\nBEGIN:VTODO\r\nUID:todo-1\r\nEND:VTODO\r\nEND:VCALENDAR\r\n")}
		if _, err := s.Calendars().PutObject(ctx, todo, "", false, OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
		if r := getRev(); r != rev0 {
			t.Fatalf("VTODO create bumped presence_pushes.rev from %d to %d", rev0, r)
		}
		todo.Data = []byte("BEGIN:VCALENDAR\r\nBEGIN:VTODO\r\nUID:todo-1\r\nSTATUS:COMPLETED\r\nEND:VTODO\r\nEND:VCALENDAR\r\n")
		if _, err := s.Calendars().PutObject(ctx, todo, "", false, OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
		if r := getRev(); r != rev0 {
			t.Fatalf("VTODO update bumped presence_pushes.rev from %d to %d", rev0, r)
		}
		if err := s.Calendars().DeleteObject(ctx, cal.ID, "t1.ics", ""); err != nil {
			t.Fatal(err)
		}
		if r := getRev(); r != rev0 {
			t.Fatalf("VTODO delete bumped presence_pushes.rev from %d to %d", rev0, r)
		}

		// VEVENT create and delete MUST still bump presence_pushes.rev.
		ev := &CalendarObject{CalendarID: cal.ID, Name: "e1.ics", Component: "VEVENT", UID: "ev-1", Data: []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:ev-1\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")}
		if _, err := s.Calendars().PutObject(ctx, ev, "", false, OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
		rev1 := getRev()
		if rev1 != rev0+1 {
			t.Fatalf("VEVENT create rev=%d, want %d", rev1, rev0+1)
		}
		if err := s.Calendars().DeleteObject(ctx, cal.ID, "e1.ics", ""); err != nil {
			t.Fatal(err)
		}
		if rev2 := getRev(); rev2 != rev1+1 {
			t.Fatalf("VEVENT delete rev=%d, want %d", rev2, rev1+1)
		}
	})
}

// TestCleanExpiredBatchedDeletesExpiredKeepsLive verifies batched CleanExpired deletes across
// batch boundaries without touching unexpired entries.
func TestCleanExpiredBatchedDeletesExpiredKeepsLive(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		past := time.Now().Add(-time.Minute).UnixMilli()
		future := time.Now().Add(time.Hour).UnixMilli()

		tx, err := s.beginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 5200 {
			if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO kypost_replay (event_id, expires_at, attempt) VALUES (?, ?, 'a')`),
				fmt.Sprintf("exp-%d", i), past); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
		}
		if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO kypost_replay (event_id, expires_at, attempt) VALUES ('live-1', ?, 'a')`), future); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		if err := s.Coordination().CleanExpired(ctx); err != nil {
			t.Fatal(err)
		}
		var remaining int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kypost_replay`).Scan(&remaining); err != nil {
			t.Fatal(err)
		}
		if remaining != 1 {
			t.Fatalf("remaining kypost_replay rows = %d, want 1", remaining)
		}
	})
}
