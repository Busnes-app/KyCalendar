package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// Due links take turns between people, and on cells between organisations.
func TestDueSubscriptionsTakeTurns(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		orgs := []MirroredOrg{
			{ID: "busy", Status: "active", Revision: 1, Enabled: true, HomeRegion: "us-east-2"},
			{ID: "quiet", Status: "active", Revision: 2, Enabled: true, HomeRegion: "us-east-2"},
			{ID: "remote", Status: "active", Revision: 3, Enabled: true, HomeRegion: "us-east-1"},
		}
		if err := s.ApplyOrgs(ctx, "org-staff", orgs, 3); err != nil {
			t.Fatal(err)
		}
		for _, org := range orgs {
			id := string(org.ID)
			u := &User{ID: id, Username: id, Role: "user", Status: "active", OrgID: org.ID}
			if err := s.Users().CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
		}
		for i, owner := range []string{"remote", "busy", "busy", "busy", "quiet", "quiet"} {
			id := fmt.Sprintf("feed-%d", i)
			c := &Calendar{ID: id, OwnerKind: "user", OwnerID: owner, Slug: id, Name: id}
			sub := &Subscription{URLSealed: "test", URLHost: "example.test", NextCheckAt: now.Add(time.Duration(i-6) * time.Minute)}
			if err := s.Calendars().CreateSubscribedCalendar(ctx, c, sub, 0, 0); err != nil {
				t.Fatal(err)
			}
		}
		check := func(want ...string) {
			t.Helper()
			due, err := s.Calendars().DueSubscriptions(ctx, now, len(want))
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, sub := range due {
				ids = append(ids, sub.CalendarID)
			}
			if !slices.Equal(ids, want) {
				t.Fatalf("due order = %v, want %v", ids, want)
			}
		}
		check("feed-0", "feed-1", "feed-4", "feed-2", "feed-5", "feed-3")
		if err := s.ServeCells([]string{"us-east-2"}); err != nil {
			t.Fatal(err)
		}
		check("feed-1", "feed-4", "feed-2", "feed-5")
	})
}
