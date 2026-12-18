package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/resource"
	"github.com/Busnes-app/kycalendar/internal/testdb"
	"github.com/emersion/go-ical"
)

func TestRoomNeutralReplyBetweenYearlyWindows(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, testdb.Seeded(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	oldClock := resourceNow
	resourceNow = func() time.Time { return now }
	defer func() { resourceNow = oldClock }()
	if err := st.Users().CreateUser(ctx, &User{ID: "alice", Username: "alice", Email: "alice@example.com", Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	r := &resource.Resource{ID: strings.Repeat("ab", 16), Kind: resource.Room, Name: "Fjord", Enabled: true, Audience: resource.Everyone, Approval: resource.Auto, MaxMinutes: 120, HorizonDays: 30}
	if err := st.Resources().CreateResource(ctx, r); err != nil {
		t.Fatal(err)
	}
	c := &Calendar{ID: "cal", OwnerKind: "user", OwnerID: "alice", Slug: "default", Name: "Calendar"}
	if err := st.Calendars().CreateCalendar(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	master := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:yearly\r\nDTSTAMP:20261101T000000Z\r\nDTSTART:20261120T090000Z\r\nDTEND:20261120T100000Z\r\nRRULE:FREQ=YEARLY\r\nORGANIZER:mailto:alice@example.com\r\nATTENDEE:" + string(resource.Address(r.ID)) + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	put := func(data, writer, name string) {
		t.Helper()
		cal, err := ical.NewDecoder(strings.NewReader(data)).Decode()
		if err != nil {
			t.Fatal(err)
		}
		info, err := calendar.Inspect(cal)
		if err != nil {
			t.Fatal(err)
		}
		o := &CalendarObject{CalendarID: c.ID, Name: name, UID: info.UID, Component: info.Component, Data: []byte(data), FirstStart: info.FirstStart, LastEnd: info.LastEnd, WriterID: writer}
		if _, err := st.Calendars().PutObject(ctx, o, "", false, OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	put(master, "alice", "yearly.ics")
	check := func() *ResourceBooking {
		t.Helper()
		bs, err := st.Resources().BookingsIn(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		b := bs["yearly.ics"][r.ID]
		if b == nil || b.Status != resource.Accepted {
			t.Fatalf("booking: %+v", b)
		}
		from := time.Date(2027, 11, 20, 9, 0, 0, 0, time.UTC).Unix()
		busy, err := st.Resources().Busy(ctx, r.ID, from, from+3600, "", "")
		if err != nil || len(busy) != 1 {
			t.Fatalf("future reservation: %v %v", busy, err)
		}
		return b
	}
	before := check()
	now = time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	answer := "BEGIN:VEVENT\r\nUID:yearly\r\nDTSTAMP:20270301T000000Z\r\nRECURRENCE-ID:20271120T090000Z\r\nDTSTART:20271120T090000Z\r\nDTEND:20271120T100000Z\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:bob@example.com\r\nEND:VEVENT\r\n"
	put(strings.Replace(master, "END:VCALENDAR", answer+"END:VCALENDAR", 1), "", "yearly.ics")
	after := check()
	if before.ID != after.ID || before.OpenAfter != after.OpenAfter {
		t.Fatalf("neutral reply replaced held booking: before=%+v after=%+v", before, after)
	}
	got, err := st.Calendars().GetObject(ctx, c.ID, "yearly.ics")
	if err != nil || !bytes.Contains(got.Data, []byte("PARTSTAT=ACCEPTED")) {
		t.Fatalf("answer missing: %v", err)
	}
	// A cancellation between yearly windows releases that occurrence. Restoring the original
	// bytes later must not reuse a fingerprint from before the cancellation.
	cancelled := strings.Replace(master, "END:VCALENDAR", strings.Replace(answer, "DTSTAMP:", "STATUS:CANCELLED\r\nDTSTAMP:", 1)+"END:VCALENDAR", 1)
	for _, tc := range []struct{ name, writer, status, reason string }{
		{"authorization", "", resource.Declined, resource.ReasonNotAllowed},
		{"approval", "alice", resource.Pending, ""},
		{"conflict", "alice", resource.Declined, resource.ReasonBusy},
	} {
		if err := st.Calendars().DeleteObject(ctx, c.ID, "yearly.ics", ""); err != nil {
			t.Fatal(err)
		}
		r.Approval, r.Approvers = resource.Auto, nil
		if err := st.Resources().UpdateResource(ctx, r); err != nil {
			t.Fatal(err)
		}
		now = time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
		put(master, "alice", "yearly.ics")
		now = time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
		put(cancelled, "", "yearly.ics")
		cal, err := ical.NewDecoder(strings.NewReader(cancelled)).Decode()
		if err != nil {
			t.Fatal(err)
		}
		var fingerprint string
		db := st.(*SQLStore)
		if err := db.db.QueryRowContext(ctx, db.rebind(`SELECT fingerprint FROM resource_bookings WHERE calendar_id = ? AND object_name = ?`), c.ID, "yearly.ics").Scan(&fingerprint); err != nil {
			t.Fatal(err)
		}
		if fingerprint != resource.Fingerprint(cal) {
			t.Errorf("%s: preserved fingerprint is stale", tc.name)
		}
		from := time.Date(2027, 11, 20, 9, 0, 0, 0, time.UTC).Unix()
		if busy, err := st.Resources().Busy(ctx, r.ID, from, from+3600, "", ""); err != nil || len(busy) != 0 {
			t.Fatalf("cancelled occurrence is busy: %v %v", busy, err)
		}
		now = time.Date(2027, 11, 1, 0, 0, 0, 0, time.UTC)
		if tc.name == "approval" {
			r.Approval, r.Approvers = resource.Approvers, []string{"alice"}
			if err := st.Resources().UpdateResource(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		if tc.name == "conflict" {
			other := strings.ReplaceAll(master, "UID:yearly", "UID:other")
			other = strings.ReplaceAll(other, "20261120", "20271120")
			// The competing hold is one occurrence; a second infinite yearly rule
			// would itself conflict with this reservation in later years.
			other = strings.ReplaceAll(other, "RRULE:FREQ=YEARLY\r\n", "")
			put(other, "alice", "other.ics")
		}
		put(master, tc.writer, "yearly.ics")
		bs, err := st.Resources().BookingsIn(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		b := bs["yearly.ics"][r.ID]
		if b.Status != tc.status || b.Reason != tc.reason {
			t.Errorf("%s: restored occurrence bypassed new decision: %+v", tc.name, b)
		}
	}

}

func putResourceEvent(t *testing.T, st Store, calID, name, uid, writerID, resourceID string, start time.Time) {
	t.Helper()
	end := start.Add(time.Hour)
	data := fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:%s\r\nDTSTAMP:20261101T000000Z\r\nDTSTART:%s\r\nDTEND:%s\r\nORGANIZER:mailto:alice@example.com\r\nATTENDEE:%s\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
		uid, start.UTC().Format("20060102T150405Z"), end.UTC().Format("20060102T150405Z"), resource.Address(resourceID))
	cal, err := ical.NewDecoder(strings.NewReader(data)).Decode()
	if err != nil {
		t.Fatal(err)
	}
	info, err := calendar.Inspect(cal)
	if err != nil {
		t.Fatal(err)
	}
	o := &CalendarObject{
		CalendarID: calID, Name: name, UID: info.UID, Component: info.Component,
		Data: []byte(data), FirstStart: info.FirstStart, LastEnd: info.LastEnd, WriterID: writerID,
	}
	if _, err := st.Calendars().PutObject(context.Background(), o, "", false, OwnerLimits{}); err != nil {
		t.Fatal(err)
	}
}

func orgUsageBytes(t *testing.T, s *SQLStore, org OrgID) int64 {
	t.Helper()
	var n int64
	if err := s.db.QueryRowContext(context.Background(), s.rebind(`SELECT bytes FROM org_usage WHERE org_id = ?`), org).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestResourceDecideEnforcesMaxBytes verifies that resourceStore.Decide enforces org max_bytes
// when rewriting a plaintext event grows bytes, rolls back both the booking decision and event
// rewrite on refusal, and still allows shrinking or same-size decisions at the quota ceiling.
func TestResourceDecideEnforcesMaxBytes(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
		oldClock := resourceNow
		resourceNow = func() time.Time { return now }
		defer func() { resourceNow = oldClock }()

		w := newQuotaWorld(t, s, `{}`, "alice", "bob")
		// Room 1 will be renamed to a much longer CN before Decide so accepting strictly grows bytes.
		growRoom := &resource.Resource{
			ID: strings.Repeat("1a", 16), Kind: resource.Room, Name: "R1",
			Enabled: true, Audience: resource.Everyone, Approval: resource.Approvers,
			Approvers: []string{"usr_bob"}, MaxMinutes: 120, HorizonDays: 30,
		}
		// Room 2 keeps its name so PARTSTAT=NEEDS-ACTION -> ACCEPTED shrinks by 4 bytes.
		shrinkRoom := &resource.Resource{
			ID: strings.Repeat("2b", 16), Kind: resource.Room, Name: "Small",
			Enabled: true, Audience: resource.Everyone, Approval: resource.Approvers,
			Approvers: []string{"usr_bob"}, MaxMinutes: 120, HorizonDays: 30,
		}
		// Room 3 grows CN by exactly 4 bytes to offset PARTSTAT=NEEDS-ACTION -> ACCEPTED (-4 bytes) = 0 delta.
		sameRoom := &resource.Resource{
			ID: strings.Repeat("3c", 16), Kind: resource.Room, Name: "Rm",
			Enabled: true, Audience: resource.Everyone, Approval: resource.Approvers,
			Approvers: []string{"usr_bob"}, MaxMinutes: 120, HorizonDays: 30,
		}
		for _, r := range []*resource.Resource{growRoom, shrinkRoom, sameRoom} {
			if err := s.Resources().CreateResource(ctx, r); err != nil {
				t.Fatal(err)
			}
		}

		putResourceEvent(t, s, w.cal["alice"], "grow.ics", "uid-grow", "usr_alice", growRoom.ID, now.Add(24*time.Hour))
		putResourceEvent(t, s, w.cal["alice"], "shrink.ics", "uid-shrink", "usr_alice", shrinkRoom.ID, now.Add(48*time.Hour))
		putResourceEvent(t, s, w.cal["alice"], "same.ics", "uid-same", "usr_alice", sameRoom.ID, now.Add(72*time.Hour))

		// Rename growRoom (+50 bytes) and sameRoom (+4 bytes) before approval so Decide rewrites CN.
		growRoom.Name = "Grand-Conference-Auditorium-Building-North-Wing-Suite"
		if err := s.Resources().UpdateResource(ctx, growRoom); err != nil {
			t.Fatal(err)
		}
		sameRoom.Name = "RmFour"
		if err := s.Resources().UpdateResource(ctx, sameRoom); err != nil {
			t.Fatal(err)
		}

		// Pin max_bytes right at current org usage (zero headroom).
		used := orgUsageBytes(t, s, "org-a")
		if err := s.ApplyOrgs(ctx, "org-staff", []MirroredOrg{{
			ID: "org-a", Status: "active", Revision: 2, Enabled: true,
			Quotas: fmt.Sprintf(`{"max_bytes":%d}`, used),
		}}, 2); err != nil {
			t.Fatal(err)
		}

		bookings, err := s.Resources().BookingsIn(ctx, w.cal["alice"])
		if err != nil {
			t.Fatal(err)
		}
		growBefore, err := s.Calendars().GetObject(ctx, w.cal["alice"], "grow.ics")
		if err != nil {
			t.Fatal(err)
		}
		calBefore, err := s.Calendars().GetCalendarByID(ctx, w.cal["alice"])
		if err != nil {
			t.Fatal(err)
		}

		// 1. Growing acceptance at max_bytes must fail with ErrQuotaExceeded and roll back everything.
		err = s.Resources().Decide(ctx, bookings["grow.ics"][growRoom.ID].ID, "usr_bob", true)
		if !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("growing Decide at max_bytes: got %v, want ErrQuotaExceeded", err)
		}
		bookingsAfter, err := s.Resources().BookingsIn(ctx, w.cal["alice"])
		if err != nil {
			t.Fatal(err)
		}
		if got := bookingsAfter["grow.ics"][growRoom.ID].Status; got != resource.Pending {
			t.Fatalf("refused Decide mutated booking status to %q", got)
		}
		growAfter, err := s.Calendars().GetObject(ctx, w.cal["alice"], "grow.ics")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(growBefore.Data, growAfter.Data) || growBefore.ETag != growAfter.ETag {
			t.Fatalf("refused Decide modified calendar_objects")
		}
		calAfter, err := s.Calendars().GetCalendarByID(ctx, w.cal["alice"])
		if err != nil {
			t.Fatal(err)
		}
		if calAfter.Seq != calBefore.Seq {
			t.Fatalf("refused Decide bumped calendar seq: %d -> %d", calBefore.Seq, calAfter.Seq)
		}
		if got := orgUsageBytes(t, s, "org-a"); got != used {
			t.Fatalf("org_usage changed after refused Decide: got %d, want %d", got, used)
		}

		// 2. Exact same-size acceptance at max_bytes must be allowed and commit cleanly.
		sameBefore, err := s.Calendars().GetObject(ctx, w.cal["alice"], "same.ics")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Resources().Decide(ctx, bookings["same.ics"][sameRoom.ID].ID, "usr_bob", true); err != nil {
			t.Fatalf("same-size Decide at max_bytes failed: %v", err)
		}
		sameAfter, err := s.Calendars().GetObject(ctx, w.cal["alice"], "same.ics")
		if err != nil {
			t.Fatal(err)
		}
		if len(sameAfter.Data) != len(sameBefore.Data) {
			t.Fatalf("expected same-size rewrite: %d -> %d", len(sameBefore.Data), len(sameAfter.Data))
		}
		if !bytes.Contains(sameAfter.Data, []byte("PARTSTAT=ACCEPTED")) {
			t.Fatalf("same-size Decide did not write PARTSTAT=ACCEPTED")
		}

		// 3. Shrinking acceptance at max_bytes must be allowed and commit cleanly.
		shrinkBefore, err := s.Calendars().GetObject(ctx, w.cal["alice"], "shrink.ics")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Resources().Decide(ctx, bookings["shrink.ics"][shrinkRoom.ID].ID, "usr_bob", true); err != nil {
			t.Fatalf("shrinking Decide at max_bytes failed: %v", err)
		}
		shrinkAfter, err := s.Calendars().GetObject(ctx, w.cal["alice"], "shrink.ics")
		if err != nil {
			t.Fatal(err)
		}
		if len(shrinkAfter.Data) >= len(shrinkBefore.Data) {
			t.Fatalf("expected shrinking rewrite: %d -> %d", len(shrinkBefore.Data), len(shrinkAfter.Data))
		}
		if !bytes.Contains(shrinkAfter.Data, []byte("PARTSTAT=ACCEPTED")) {
			t.Fatalf("shrinking Decide did not write PARTSTAT=ACCEPTED")
		}
	})
}

// TestResourceDecideEnforcesPoolCeiling verifies that resourceStore.Decide enforces storage
// pool_ceiling (including ErrStorageGrantRefreshing when an unexpired grant is refreshing) while
// allowing shrinking decisions at the pool ceiling.
func TestResourceDecideEnforcesPoolCeiling(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
		oldClock := resourceNow
		resourceNow = func() time.Time { return now }
		defer func() { resourceNow = oldClock }()

		w := poolWorld(t, s)
		growRoom := &resource.Resource{
			ID: strings.Repeat("4d", 16), Kind: resource.Room, Name: "P1",
			Enabled: true, Audience: resource.Everyone, Approval: resource.Approvers,
			Approvers: []string{"usr_bob"}, MaxMinutes: 120, HorizonDays: 30,
		}
		shrinkRoom := &resource.Resource{
			ID: strings.Repeat("5e", 16), Kind: resource.Room, Name: "PoolShrink",
			Enabled: true, Audience: resource.Everyone, Approval: resource.Approvers,
			Approvers: []string{"usr_bob"}, MaxMinutes: 120, HorizonDays: 30,
		}
		for _, r := range []*resource.Resource{growRoom, shrinkRoom} {
			if err := s.Resources().CreateResource(ctx, r); err != nil {
				t.Fatal(err)
			}
		}

		// Grant headroom for initial seeding.
		poolGrant(t, s, 4096)
		putResourceEvent(t, s, w.cal["alice"], "grow.ics", "uid-pgrow", "usr_alice", growRoom.ID, now.Add(24*time.Hour))
		putResourceEvent(t, s, w.cal["alice"], "shrink.ics", "uid-pshrink", "usr_alice", shrinkRoom.ID, now.Add(48*time.Hour))

		growRoom.Name = "Pool-Ceiling-Growth-Conference-Room-Executive-Hall"
		if err := s.Resources().UpdateResource(ctx, growRoom); err != nil {
			t.Fatal(err)
		}

		// Pin pool_ceiling at exact current usage (0 headroom).
		poolGrant(t, s, 0)
		used := orgUsageBytes(t, s, "org-a")

		bookings, err := s.Resources().BookingsIn(ctx, w.cal["alice"])
		if err != nil {
			t.Fatal(err)
		}
		growBefore, err := s.Calendars().GetObject(ctx, w.cal["alice"], "grow.ics")
		if err != nil {
			t.Fatal(err)
		}

		// 1. Growing Decide at pool_ceiling must fail with plain ErrQuotaExceeded and roll back.
		err = s.Resources().Decide(ctx, bookings["grow.ics"][growRoom.ID].ID, "usr_bob", true)
		if !errors.Is(err, ErrQuotaExceeded) || errors.Is(err, ErrStorageGrantRefreshing) {
			t.Fatalf("growing Decide at pool_ceiling: got %v, want plain ErrQuotaExceeded", err)
		}
		bookingsAfter, err := s.Resources().BookingsIn(ctx, w.cal["alice"])
		if err != nil {
			t.Fatal(err)
		}
		if bookingsAfter["grow.ics"][growRoom.ID].Status != resource.Pending {
			t.Fatalf("refused Decide changed status: %+v", bookingsAfter["grow.ics"][growRoom.ID])
		}
		growAfter, err := s.Calendars().GetObject(ctx, w.cal["alice"], "grow.ics")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(growBefore.Data, growAfter.Data) {
			t.Fatalf("refused Decide modified calendar_objects")
		}

		// 2. Shrinking Decide at pool_ceiling must still succeed.
		if err := s.Resources().Decide(ctx, bookings["shrink.ics"][shrinkRoom.ID].ID, "usr_bob", true); err != nil {
			t.Fatalf("shrinking Decide at pool_ceiling failed: %v", err)
		}

		// 3. With a larger unexpired grant in flight (pool_inflight=TRUE, report_used=current),
		// growing Decide fitting under ceiling returns ErrStorageGrantRefreshing; once the grant
		// lands, Decide succeeds cleanly.
		poolGrant(t, s, 512)
		smallFlight(t)
		storageFlightBytes = 0
		rep, err := s.BeginStorageReport(ctx, "org-a", 512)
		if err != nil {
			t.Fatal(err)
		}
		err = s.Resources().Decide(ctx, bookings["grow.ics"][growRoom.ID].ID, "usr_bob", true)
		if !errors.Is(err, ErrStorageGrantRefreshing) {
			t.Fatalf("growing Decide during inflight refresh: got %v, want ErrStorageGrantRefreshing", err)
		}
		if err := s.ApplyStorageGrant(ctx, "org-a", rep.Seq, rep.UsedBytes+512, StorageGrantTTL); err != nil {
			t.Fatal(err)
		}
		if err := s.Resources().Decide(ctx, bookings["grow.ics"][growRoom.ID].ID, "usr_bob", true); err != nil {
			t.Fatalf("growing Decide after grant refresh failed: %v", err)
		}
		if got := orgUsageBytes(t, s, "org-a"); got <= used-4 {
			t.Fatalf("expected org_usage growth after Decide: before=%d after=%d", used, got)
		}
	})
}

// TestResourceDecidePoolCeilingTwoStoresConcurrentWriter races a growing resourceStore.Decide on
// store 1 against a PutObject on a different calendar in the same org on store 2 with pool_ceiling
// headroom for only one of them, proving zero overshoot and atomic rollback on PostgreSQL.
func TestResourceDecidePoolCeilingTwoStoresConcurrentWriter(t *testing.T) {
	ctx := context.Background()
	dsn := pgTarget(t)
	replicas := make([]*SQLStore, 2)
	for i := range replicas {
		st, err := openPostgres(ctx, dsn, 4, 4, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		replicas[i] = st.(*SQLStore)
	}

	now := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	oldClock := resourceNow
	resourceNow = func() time.Time { return now }
	defer func() { resourceNow = oldClock }()

	w := poolWorld(t, replicas[0])
	smallFlight(t)
	storageFlightBytes = 0

	for round := range 5 {
		room := &resource.Resource{
			ID: fmt.Sprintf("%032x", round+100), Kind: resource.Room, Name: fmt.Sprintf("R%d", round),
			Enabled: true, Audience: resource.Everyone, Approval: resource.Approvers,
			Approvers: []string{"usr_bob"}, MaxMinutes: 120, HorizonDays: 30,
		}
		if err := replicas[0].Resources().CreateResource(ctx, room); err != nil {
			t.Fatal(err)
		}
		poolGrant(t, replicas[0], 4096)

		evName := fmt.Sprintf("race-%d.ics", round)
		putResourceEvent(t, replicas[0], w.cal["alice"], evName, fmt.Sprintf("uid-race-%d", round), "usr_alice", room.ID, now.Add(time.Duration(24*(round+1))*time.Hour))

		// Rename the room so accepting adds ~120 bytes (net growth > 100 bytes).
		room.Name = fmt.Sprintf("Concurrent-Pool-Ceiling-Auditorium-Room-%d-", round) + strings.Repeat("X", 80)
		if err := replicas[0].Resources().UpdateResource(ctx, room); err != nil {
			t.Fatal(err)
		}

		bookings, err := replicas[0].Resources().BookingsIn(ctx, w.cal["alice"])
		if err != nil {
			t.Fatal(err)
		}
		bookingID := bookings[evName][room.ID].ID
		beforeObj, err := replicas[0].Calendars().GetObject(ctx, w.cal["alice"], evName)
		if err != nil {
			t.Fatal(err)
		}

		// Measure exact growth bytes using a dry-run copy of SetAnswers logic: len(room.Name)-len("R0") - 4 = ~116 bytes.
		// Give 160 bytes of pool headroom and have the concurrent writer on bob's calendar write a 120-byte object:
		// either Decide (~116B) OR PutObject (120B) fits within 160B, NEVER both (~236B > 160B).
		const (
			headroom  = 160
			otherSize = 120
		)
		usedBefore := orgUsageBytes(t, replicas[0], "org-a")
		// Set pool_ceiling to the exact byte boundary (usedBefore + headroom) without adding a
		// prior grant's flight reservation.
		rep, err := replicas[0].BeginStorageReport(ctx, "org-a", headroom)
		if err != nil {
			t.Fatal(err)
		}
		ceiling := usedBefore + headroom
		if err := replicas[0].ApplyStorageGrant(ctx, "org-a", rep.Seq, ceiling, StorageGrantTTL); err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		var decideErr, putErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			decideErr = replicas[0].Resources().Decide(ctx, bookingID, "usr_bob", true)
		}()
		go func() {
			defer wg.Done()
			<-start
			putErr = w.put(replicas[1], "bob", fmt.Sprintf("comp-%d", round), otherSize)
		}()
		close(start)
		wg.Wait()

		ok := 0
		for _, err := range []error{decideErr, putErr} {
			if err == nil {
				ok++
			} else if !errors.Is(err, ErrQuotaExceeded) {
				t.Fatalf("round %d: unexpected error: decide=%v put=%v", round, decideErr, putErr)
			}
		}
		if ok != 1 {
			t.Fatalf("round %d: expected exactly 1 winner out of Decide and concurrent PutObject, got %d (decide=%v put=%v)", round, ok, decideErr, putErr)
		}
		usedAfter := orgUsageBytes(t, replicas[0], "org-a")
		if usedAfter > ceiling {
			t.Fatalf("round %d: pool_ceiling overshoot: used=%d ceiling=%d (decide=%v put=%v)", round, usedAfter, ceiling, decideErr, putErr)
		}
		if decideErr != nil {
			afterBookings, err := replicas[0].Resources().BookingsIn(ctx, w.cal["alice"])
			if err != nil {
				t.Fatal(err)
			}
			if afterBookings[evName][room.ID].Status != resource.Pending {
				t.Fatalf("round %d: rejected Decide left booking status=%q", round, afterBookings[evName][room.ID].Status)
			}
			afterObj, err := replicas[0].Calendars().GetObject(ctx, w.cal["alice"], evName)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(beforeObj.Data, afterObj.Data) {
				t.Fatalf("round %d: rejected Decide mutated event data", round)
			}
		}
		if putErr != nil {
			if _, err := replicas[0].Calendars().GetObject(ctx, w.cal["bob"], fmt.Sprintf("comp-%d.ics", round)); !errors.Is(err, ErrNotFound) {
				t.Fatalf("round %d: rejected PutObject still exists: %v", round, err)
			}
		}
	}
}
