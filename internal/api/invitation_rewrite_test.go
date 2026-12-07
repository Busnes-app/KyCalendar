package api_test

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/store"
)

func TestCalDAVSponsoredRewritePaysWriterQuota(t *testing.T) {
	t.Setenv("KYCALENDAR_SCHEDULING", "true")
	srv, st, cfg := setupTestServer(t)
	w := &schedWorld{t: t, srv: srv, st: st, users: map[string]*store.User{}}
	for _, name := range []string{"alice", "bob"} {
		w.users[name] = schedUser(t, st, name)
	}
	body := meeting("sponsored", "alice", "ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:bob@example.com")
	if code, _ := w.put("alice", "sponsored.ics", body, ""); code != http.StatusCreated {
		t.Fatalf("invite: %d", code)
	}
	w.deliver()
	original, copy := w.copyOf("bob", "sponsored")
	if copy == nil || copy.InvitationSender != "usr_alice" {
		t.Fatal("missing sponsored copy")
	}
	filler := meeting("own", "bob", "DESCRIPTION:"+strings.Repeat("x", 4000))
	if code, _ := w.put("bob", "own.ics", filler, ""); code != http.StatusCreated {
		t.Fatalf("fill recipient quota: %d", code)
	}
	_, filled := w.copyOf("bob", "own")
	cfg.Calendar.MaxBytesPerUser = int64(len(filled.Data))
	driver := "sqlite"
	if cfg.Database.Driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	senderUsage := func() int64 {
		t.Helper()
		var n int64
		err := db.QueryRow(`SELECT COALESCE(SUM(LENGTH(o.data)),0) FROM calendar_objects o JOIN calendars c ON c.id=o.calendar_id WHERE o.invitation_sender='usr_alice' OR (o.invitation_sender='' AND o.invitation_recipient='' AND c.owner_kind='user' AND c.owner_id='usr_alice')`).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if !strings.Contains(original, "X-KYCALENDAR-ORGANIZER-SEQUENCE:0\r\n") {
		t.Fatal("missing original delivery binding")
	}
	beforeUsage := senderUsage()
	grown := strings.Replace(original, "END:VEVENT", "DESCRIPTION:"+strings.Repeat("g", 1000)+"\r\nEND:VEVENT", 1)
	for _, rewrite := range []struct{ name, body string }{{"growth", grown}, {"uid", strings.ReplaceAll(original, "UID:sponsored", "UID:different")}, {"organizer", strings.ReplaceAll(original, "mailto:alice@example.com", "mailto:carol@example.com")}, {"delivery_binding", strings.Replace(original, "X-KYCALENDAR-ORGANIZER-SEQUENCE:0", "X-KYCALENDAR-ORGANIZER-SEQUENCE:9", 1)}, {"removed_binding", strings.Replace(original, "X-KYCALENDAR-ORGANIZER-SEQUENCE:0\r\n", "", 1)}} {
		t.Run(rewrite.name, func(t *testing.T) {
			if code, _ := w.put("bob", copy.Name, rewrite.body, `"`+copy.ETag+`"`); code != http.StatusInsufficientStorage {
				t.Fatalf("writer at quota changed a sponsored copy: %d", code)
			}
			got, err := st.Calendars().GetObject(context.Background(), copy.CalendarID, copy.Name)
			if err != nil {
				t.Fatal(err)
			}
			if got.ETag != copy.ETag || got.InvitationSender != "usr_alice" || string(got.Data) != original || senderUsage() != beforeUsage {
				t.Fatal("refused rewrite changed sender usage or invitation")
			}
		})
	}
	// Once the writer has room, the same enlargement is theirs to store and pay for.
	if err := st.Calendars().DeleteObject(context.Background(), filled.CalendarID, filled.Name, filled.ETag); err != nil {
		t.Fatal(err)
	}
	ownedMarker := strings.Replace(original, "X-KYCALENDAR-ORGANIZER-SEQUENCE:0", "X-KYCALENDAR-ORGANIZER-SEQUENCE:9", 1)
	if code, _ := w.put("bob", copy.Name, ownedMarker, `"`+copy.ETag+`"`); code != 201 && code != 204 {
		t.Fatalf("writer-paid marker edit: %d", code)
	}
	markerCopy, err := st.Calendars().GetObject(context.Background(), copy.CalendarID, copy.Name)
	if err != nil {
		t.Fatal(err)
	}
	if markerCopy.InvitationSender != "" || markerCopy.InvitationRecipient != "usr_bob" {
		t.Fatal("marker rewrite not charged to its writer")
	}
	if code, _ := w.put("bob", copy.Name, grown, `"`+markerCopy.ETag+`"`); code != 201 && code != 204 {
		t.Fatalf("writer with room: %d", code)
	}
	got, err := st.Calendars().GetObject(context.Background(), copy.CalendarID, copy.Name)
	if err != nil {
		t.Fatal(err)
	}
	if got.InvitationSender != "" || got.InvitationRecipient != "usr_bob" || senderUsage() != beforeUsage-int64(len(copy.Data)) {
		t.Fatal("enlarged copy was not transferred to writer")
	}
}
