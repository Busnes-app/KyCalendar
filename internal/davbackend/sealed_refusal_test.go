package davbackend_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/caldav"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/davbackend"
	"github.com/Busnes-app/kycalendar/internal/itip"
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

func assertHTTPForbidden(t *testing.T, label string, err error) {
	t.Helper()
	if err == nil || !strings.HasPrefix(err.Error(), "403 ") {
		t.Fatalf("%s: got %v, want HTTP 403 error", label, err)
	}
}

// On single-tenant installs (RequireSealed=false), CalDAV must refuse reads of KCP2 sealed rows
// with 403 (never serving the skeleton as if it were the full event) and refuse plaintext PUTs
// over sealed rows with 403 while leaving the sealed parts untouched.
func TestCalDAVRefusesSealedReadsAndPlaintextPut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Seeded(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.RequireSealed(false)

	if err := davbackend.EnsureDefault(ctx, st, "usr_s", 0); err != nil {
		t.Fatal(err)
	}
	cals, err := st.Calendars().ListCalendarsByOwner(ctx, "user", "usr_s")
	if err != nil || len(cals) != 1 {
		t.Fatalf("calendars: %v %v", cals, err)
	}
	cal := cals[0]
	b := &davbackend.Backend{Store: st, User: &store.User{ID: "usr_s"}}
	calPath := "/dav/usr_s/calendars/default/"
	objPath := calPath + "sealed.ics"

	// Obtain a valid sync token before the sealed object is written so incremental sync also hits it.
	initialSync, err := b.SyncCalendar(ctx, calPath, "")
	if err != nil {
		t.Fatalf("initial SyncCalendar: %v", err)
	}

	kcp2 := sealedKCP2(t)
	skel := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//KyCalendar//E2EE//EN\r\nBEGIN:VEVENT\r\n" +
		"UID:sealed-dav-1\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n"
	obj := &store.CalendarObject{
		CalendarID: cal.ID, Name: "sealed.ics", Component: "VEVENT", UID: "sealed-dav-1",
		Data: []byte(skel), Sealed: kcp2,
	}
	if _, err := st.Calendars().PutObject(ctx, obj, "", true, store.OwnerLimits{}); err != nil {
		t.Fatalf("seed sealed object: %v", err)
	}

	_, err = b.GetCalendarObject(ctx, objPath, nil)
	assertHTTPForbidden(t, "GetCalendarObject", err)

	_, err = b.ListCalendarObjects(ctx, calPath, nil)
	assertHTTPForbidden(t, "ListCalendarObjects", err)

	_, err = b.QueryCalendarObjects(ctx, calPath, &caldav.CalendarQuery{
		CompFilter: caldav.CompFilter{Name: "VCALENDAR"},
	})
	assertHTTPForbidden(t, "QueryCalendarObjects", err)

	_, err = b.SyncCalendar(ctx, calPath, "")
	assertHTTPForbidden(t, "SyncCalendar initial", err)

	_, err = b.SyncCalendar(ctx, calPath, initialSync.SyncToken)
	assertHTTPForbidden(t, "SyncCalendar incremental", err)

	plainICS := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\n" +
		"UID:sealed-dav-1\r\nDTSTAMP:20261206T100000Z\r\nDTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\n" +
		"SUMMARY:Plaintext Overwrite\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	_, err = b.PutCalendarObject(ctx, objPath, decode(t, plainICS), &caldav.PutCalendarObjectOptions{
		IfMatch: webdav.ConditionalMatch(`"` + obj.ETag + `"`),
		Raw:     []byte(plainICS),
	})
	assertHTTPForbidden(t, "PutCalendarObject over sealed", err)

	// Verify real HTTP handler maps both GET and PUT to HTTP 403.
	h := &caldav.Handler{Backend: b}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, objPath, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("HTTP GET sealed object: got %d, want 403", rec.Code)
	}
	rec = httptest.NewRecorder()
	putReq := httptest.NewRequest(http.MethodPut, objPath, strings.NewReader(plainICS))
	putReq.Header.Set("Content-Type", "text/calendar; charset=utf-8")
	putReq.Header.Set("If-Match", `"`+obj.ETag+`"`)
	h.ServeHTTP(rec, putReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("HTTP PUT plaintext over sealed object: got %d, want 403", rec.Code)
	}

	got, err := st.Calendars().GetObject(ctx, cal.ID, "sealed.ics")
	if err != nil {
		t.Fatalf("GetObject after CalDAV refusals: %v", err)
	}
	if !bytes.Equal(got.Sealed, kcp2) || got.PartsVersion != obj.PartsVersion {
		t.Fatalf("sealed object altered: sealed=%q pv=%d, want sealed=%q pv=%d", got.Sealed, got.PartsVersion, kcp2, obj.PartsVersion)
	}
}

// An organizer sending a plaintext iTIP REQUEST over an attendee's KCP2 sealed copy on a
// single-tenant install must fail closed (permanent delivery refusal, never clobbering Sealed).
func TestSchedulerDeliveryRefusesOverwritingSealedObject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Seeded(t))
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
		if err := davbackend.EnsureDefault(ctx, st, u.ID, 0); err != nil {
			t.Fatal(err)
		}
	}
	attCals, err := st.Calendars().ListCalendarsByOwner(ctx, "user", att.ID)
	if err != nil || len(attCals) != 1 {
		t.Fatalf("att calendars: %v %v", attCals, err)
	}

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
	sched := &davbackend.Scheduler{Store: st}
	outcome, err := sched.Inbound(ctx, att, itip.Address("mailto:org@example.com"), decode(t, reqICS))
	if err != nil {
		t.Fatalf("Inbound: unexpected transient error %v", err)
	}
	if outcome != davbackend.InboundIgnored {
		t.Fatalf("Inbound outcome: got %q, want %q", outcome, davbackend.InboundIgnored)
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
	if _, err := davbackend.Write(ctx, st, orgCals[0], "org-sched.ics", decode(t, orgEv), []byte(orgEv), "", true, store.OwnerLimits{}, sched.Plan(ctx, org, decode(t, orgEv)), org.ID); err != nil {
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
