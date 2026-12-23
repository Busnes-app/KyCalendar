package scheduling

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// pausingStore pauses the sender once DueOutbox has read the messages.
type pausingStore struct {
	store.Store
	sender string
}

type pausingCalendars struct {
	store.CalendarStore
	s pausingStore
}

func (s pausingStore) Calendars() store.CalendarStore {
	return pausingCalendars{s.Store.Calendars(), s}
}

func (c pausingCalendars) DueOutbox(ctx context.Context, now time.Time, limit int) ([]*store.OutboxMessage, error) {
	due, err := c.CalendarStore.DueOutbox(ctx, now, limit)
	if err == nil {
		err = c.s.Users().PauseSSOUser(ctx, c.s.sender, store.DirectoryOrder{Revision: 1})
	}
	return due, err
}

// A sender paused after the message was picked: it is neither failed nor counted as a try, also when
// it is old enough to be given up, and it goes out after the return.
func TestAPauseUnderTheOutboxKeepsTheMessage(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Seeded(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.RequireSealed(false)
	bob := &store.User{ID: "usr_bob", Username: "bob", Email: "bob@example.com", Role: "user", Status: "active"}
	ann := &store.User{ID: "usr_ann", Username: "ann", Email: "ann@example.com", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "ann", SSOIssuer: "kyidentity https://id.example"}
	for _, u := range []*store.User{ann, bob} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		if err := EnsureDefault(ctx, st, u.ID, 0); err != nil {
			t.Fatal(err)
		}
	}
	cals, err := st.Calendars().ListCalendarsByOwner(ctx, "user", ann.ID)
	if err != nil || len(cals) != 1 {
		t.Fatalf("%v %v", cals, err)
	}
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:u1\r\nDTSTAMP:20261206T120000Z\r\nDTSTART:20301210T120000Z\r\nDTEND:20301210T130000Z\r\n" +
		"ORGANIZER:mailto:ann@example.com\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:bob@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	cal, err := ical.NewDecoder(strings.NewReader(raw)).Decode()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(outboxGiveUp + time.Hour)
	sched := &Scheduler{Store: st, Now: func() time.Time { return now }}
	if _, err := Write(ctx, st, cals[0], "u1.ics", cal, []byte(raw), "", true, store.OwnerLimits{}, sched.Plan(ctx, ann, cal), ann.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Scheduler{Store: pausingStore{st, ann.ID}, Now: sched.Now}).DeliverDue(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.Users().ResumeSSOUser(ctx, ann.ID, store.DirectoryOrder{Revision: 2, Signed: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}
	due, err := st.Calendars().DueOutbox(ctx, now, 10)
	if err != nil || len(due) != 1 || due[0].Attempts != 0 {
		t.Fatalf("after the pause: %+v %v", due, err)
	}
	if n, err := sched.DeliverDue(ctx); err != nil || n != 1 {
		t.Fatalf("resumed: %d %v", n, err)
	}
	if due, err := st.Calendars().DueOutbox(ctx, now, 10); err != nil || len(due) != 0 {
		t.Fatalf("not delivered: %+v %v", due, err)
	}
}
