package scheduling_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func sealedKCP2(t *testing.T) []byte {
	t.Helper()
	b, err := contentkey.EncodePartsV2([]contentkey.PartV2{{
		Kind:       contentkey.PartBase,
		Seq:        1,
		Ref:        contentkey.RefCalendar,
		KeyVersion: 1,
		Provenance: "client",
		Sealed:     []byte("sealed-kcp2-payload"),
	}})
	if err != nil {
		t.Fatalf("EncodePartsV2: %v", err)
	}
	return b
}

// An organizer sending a plaintext iTIP REQUEST over an attendee's KCP2 sealed copy on a
// single-tenant install must fail closed (permanent delivery refusal, never clobbering Sealed).
func TestSchedulerDeliveryRefusesOverwritingSealedObject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testdb.Seeded(t)
	st, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.RequireSealed(false)

	org := &store.User{ID: "usr_org", Username: "org", Email: "org@example.com", Role: "user", Status: "active"}
	att := &store.User{ID: "usr_att", Username: "att", Email: "att@example.com", Role: "user", Status: "active"}
	for _, u := range []*store.User{org, att} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		if err := scheduling.EnsureDefault(ctx, st, u.ID, 0); err != nil {
			t.Fatal(err)
		}
	}
	attCals, err := st.Calendars().ListCalendarsByOwner(ctx, "user", att.ID)
	if err != nil || len(attCals) != 1 {
		t.Fatalf("att calendars: %v %v", attCals, err)
	}

	testdb.CalendarKey(t, db, attCals[0].ID)
	kcp2 := sealedKCP2(t)
	skel := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//KyCalendar//E2EE//EN\r\nBEGIN:VEVENT\r\n" +
		"UID:sealed-sched-1\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\n" +
		"ORGANIZER:mailto:org@example.com\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:att@example.com\r\n" +
		"SEQUENCE:0\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	seeded := &store.CalendarObject{
		CalendarID: attCals[0].ID, Name: "sealed-sched-1.ics", Component: "VEVENT", UID: "sealed-sched-1",
		Data: []byte(skel), Sealed: kcp2,
	}
	if _, err := st.Calendars().PutObject(ctx, seeded, "", true, store.OwnerLimits{}); err != nil {
		t.Fatalf("seed attendee sealed object: %v", err)
	}

	reqICS := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\n" +
		"UID:sealed-sched-1\r\nDTSTAMP:20261206T110000Z\r\nDTSTART:20261210T110000Z\r\nDTEND:20261210T120000Z\r\n" +
		"SUMMARY:Plaintext Organizer Update\r\nORGANIZER:mailto:org@example.com\r\n" +
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:att@example.com\r\nSEQUENCE:1\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	sched := &scheduling.Scheduler{Store: st}
	outcome, err := sched.Inbound(ctx, att, itip.Address("mailto:org@example.com"), decode(t, reqICS))
	if err != nil {
		t.Fatalf("Inbound: unexpected transient error %v", err)
	}
	if outcome != scheduling.InboundIgnored {
		t.Fatalf("Inbound outcome: got %q, want %q", outcome, scheduling.InboundIgnored)
	}

	// Internal outbox delivery must also fail permanently (not retry forever) and leave Sealed intact.
	orgCals, err := st.Calendars().ListCalendarsByOwner(ctx, "user", org.ID)
	if err != nil || len(orgCals) != 1 {
		t.Fatalf("org calendars: %v %v", orgCals, err)
	}
	orgEv := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\n" +
		"UID:sealed-sched-1\r\nDTSTAMP:20261206T120000Z\r\nDTSTART:20261210T120000Z\r\nDTEND:20261210T130000Z\r\n" +
		"SUMMARY:Internal Organizer Update\r\nORGANIZER:mailto:org@example.com\r\n" +
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:att@example.com\r\nSEQUENCE:2\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if _, err := scheduling.Write(ctx, st, orgCals[0], "org-sched.ics", decode(t, orgEv), []byte(orgEv), "", true, store.OwnerLimits{}, sched.Plan(ctx, org, decode(t, orgEv)), org.ID); err != nil {
		t.Fatalf("organizer Write: %v", err)
	}
	n, err := sched.DeliverDue(ctx)
	if err != nil || n == 0 {
		t.Fatalf("DeliverDue #1: n=%d err=%v", n, err)
	}
	// Permanent failure means nothing remains due for retry.
	n2, err := sched.DeliverDue(ctx)
	if err != nil || n2 != 0 {
		t.Fatalf("DeliverDue #2 after permanent failure: n=%d err=%v, want 0", n2, err)
	}

	got, err := st.Calendars().GetObject(ctx, attCals[0].ID, "sealed-sched-1.ics")
	if err != nil {
		t.Fatalf("GetObject after iTIP deliveries: %v", err)
	}
	if !bytes.Equal(got.Sealed, kcp2) || got.PartsVersion != seeded.PartsVersion {
		t.Fatalf("attendee sealed object altered by iTIP delivery: sealed=%q pv=%d, want sealed=%q pv=%d",
			got.Sealed, got.PartsVersion, kcp2, seeded.PartsVersion)
	}
}
