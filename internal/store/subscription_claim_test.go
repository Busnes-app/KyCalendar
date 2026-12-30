package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// claimedCalendar is an outside calendar of a new user, claimed until the given time.
func claimedCalendar(t *testing.T, s *SQLStore, until time.Time) *Subscription {
	t.Helper()
	ctx := context.Background()
	if err := s.Users().CreateUser(ctx, &User{ID: "usr_a", Username: "a", Role: "user", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	c := &Calendar{ID: "cal_sub", OwnerKind: "user", OwnerID: "usr_a", Slug: "s", Name: "Work"}
	sub := &Subscription{URLSealed: "sealed", URLHost: "outlook.office365.com", NextCheckAt: until.Add(-SubscriptionClaim), ClaimedUntil: &until}
	if err := s.Calendars().CreateSubscribedCalendar(ctx, c, sub, 0, 0); err != nil {
		t.Fatal(err)
	}
	return sub
}

// PostgreSQL writes a time as the session's DateStyle and TimeZone say. A claim is the same in all of them: one
// server's session made it, another one ends it, and no two claims look alike.
func TestAClaimIsTheSameInEverySession(t *testing.T) {
	t.Parallel()
	onPostgres(t)
	ctx := context.Background()
	dsn := testdb.Migrated(t).DSN
	var sessions []*SQLStore
	for _, set := range []struct{ style, zone string }{{"SQL, DMY", "UTC"}, {"SQL, MDY", "UTC"}, {"German, DMY", "America/St_Johns"}} {
		join := "?"
		if strings.Contains(dsn, "?") {
			join = "&"
		}
		st, err := openPostgres(ctx, dsn+join+"DateStyle="+strings.ReplaceAll(set.style, " ", "%20")+"&TimeZone="+set.zone, 4, 1, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		s := st.(*SQLStore)
		var style, zone string
		if err := s.db.QueryRowContext(ctx, `SELECT current_setting('DateStyle'), current_setting('TimeZone')`).Scan(&style, &zone); err != nil || style != set.style || zone != set.zone {
			t.Fatalf("a session with %q, %q (%v), want %+v: the test shows nothing", style, zone, err, set)
		}
		sessions = append(sessions, s)
	}
	claim := func(s *SQLStore, until time.Time) Claim {
		t.Helper()
		c, err := s.Calendars().ClaimSubscription(ctx, "cal_sub", until.Add(-SubscriptionClaim))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	until := time.Date(2027, 1, 2, 3, 4, 5, 678901000, time.UTC)
	sub := claimedCalendar(t, sessions[0], until)
	if err := sessions[1].Calendars().ReleaseSubscription(ctx, sub.CalendarID, sub.Claim); err != nil {
		t.Fatal(err)
	}
	for i, from := range sessions {
		for j, to := range sessions {
			c := claim(from, until)
			if c == "" {
				t.Fatalf("session %d: no claim, the one before is still there", i)
			}
			if err := to.Calendars().ReplaceSubscriptionObjects(ctx, "usr_a", "cal_sub", nil, OwnerLimits{}, c, nil); err != nil {
				t.Errorf("a claim of session %d, stored under by %d: %v", i, j, err)
			}
			if err := to.Calendars().ReleaseSubscription(ctx, "cal_sub", c); err != nil {
				t.Error(err)
			}
		}
	}
	// Exact, too: the next claim can be a microsecond later.
	last := claim(sessions[0], until.Add(-time.Microsecond))
	if err := sessions[0].Calendars().ReleaseSubscription(ctx, "cal_sub", last); err != nil {
		t.Fatal(err)
	}
	// 2 January in the first session is written as 1 February in the second.
	first := claim(sessions[0], until)
	if last == first {
		t.Fatalf("two claims a microsecond apart are both %q", first)
	}
	second := claim(sessions[1], time.Date(2027, 2, 1, 3, 4, 5, 678901000, time.UTC))
	if first == "" || second == "" || first == second {
		t.Fatalf("claims %q and %q, want two", first, second)
	}
	for i, s := range sessions {
		if err := s.Calendars().ReleaseSubscription(ctx, "cal_sub", first); err != nil {
			t.Fatal(err)
		}
		if c := claim(s, until); c != "" {
			t.Fatalf("session %d ended the second claim with the first", i)
		}
	}
}

// Nobody claims a subscription while a write under its claim is under way, not even once that has run out:
// the claim waits, and then finds the events stored.
func TestAClaimWaitsForAWriteUnderWay(t *testing.T) {
	onPostgres(t)
	eachDialectPair(t, func(t *testing.T, a, b *SQLStore) {
		if a.driver != "postgres" {
			t.Skip("SQLite has one writer")
		}
		ctx := t.Context()
		now := time.Now().UTC()
		sub := claimedCalendar(t, a, now.Add(-time.Minute))
		replace := func(data string) error {
			return a.Calendars().ReplaceSubscriptionObjects(ctx, "usr_a", sub.CalendarID, []*CalendarObject{{Name: "a.ics", Component: "VEVENT", UID: "a", Data: []byte(data), FirstStart: 1}}, OwnerLimits{}, sub.Claim, nil)
		}
		if err := replace("BEFORE"); err != nil {
			t.Fatal(err)
		}
		hold, err := a.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer hold.Rollback()
		if _, err := hold.ExecContext(ctx, `SELECT 1 FROM calendar_objects WHERE calendar_id = $1 FOR UPDATE`, sub.CalendarID); err != nil {
			t.Fatal(err)
		}
		written := make(chan error, 1)
		go func() { written <- replace("AFTER") }()
		waitForBlocked(t, a, hold, 1)
		type outcome struct {
			claim Claim
			data  string
			err   error
		}
		claimed := make(chan outcome, 1)
		go func() {
			var o outcome
			if o.claim, o.err = b.Calendars().ClaimDueSubscription(ctx, sub.CalendarID, now); o.err == nil {
				o.err = b.db.QueryRowContext(ctx, `SELECT data FROM calendar_objects WHERE calendar_id = $1`, sub.CalendarID).Scan(&o.data)
			}
			claimed <- o
		}()
		waitForBlocked(t, a, hold, 2)
		if err := hold.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := <-written; err != nil {
			t.Errorf("the write: %v", err)
		}
		if o := <-claimed; o.err != nil || o.claim == "" || o.data != "AFTER" {
			t.Errorf("the next claim: %+v, want one, with the events stored", o)
		}
	})
}
