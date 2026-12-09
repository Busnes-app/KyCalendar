package clientbooking_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/booking"
	"github.com/Busnes-app/kycalendar/internal/clientbooking"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// Prepare seals everything the visitor typed: nothing in the hold body is readable, the
// manage link's secrets are separate, and the host's key opens the event and the hold.
func TestPrepareSealsTheVisitor(t *testing.T) {
	ck, err := contentkey.CalendarKeyFromSeed("cal-1", 1, bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	kp, _ := contentkey.NewKeyPair()
	s := booking.Seal{Org: "org-a", Cell: "c1", CalendarID: "cal-1", KeyVersion: 1, PublicKey: ck.PublicKey(),
		TypeID: "t1", Title: "Intro", Organizer: "host@example.com", Zone: "Europe/London", ManagePrefix: "https://cal.example/book/m#"}
	start := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	h, sec, err := clientbooking.Prepare(s, contentkey.KyPostKey{Version: 2, PublicKey: kp.PublicKey()}, start, time.Hour,
		" Carol@Example.NET ", "  MARKER Carol  ", "MARKER note\r\nline 2", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if h.Email != "carol@example.net" || h.UID != sec.UID || h.KeyVersion != 1 || h.MailKeyVersion != 2 ||
		h.AccessHash != clientbooking.AccessHash(sec.Token) || h.Start != "2026-12-20T10:00:00Z" {
		t.Fatalf("hold %+v", h)
	}
	for name, b := range map[string][]byte{"hold": h.Hold, "parts": h.Parts, "copy": h.Copy, "mail": h.Mail, "wrap": h.WorkerWrap} {
		if bytes.Contains(b, []byte("MARKER")) || bytes.Contains(b, []byte(sec.CopyKey)) {
			t.Errorf("%s is readable", name)
		}
	}
	if sec.Link != s.ManagePrefix+sec.UID+"."+sec.Token+"."+sec.CopyKey {
		t.Fatalf("link %q", sec.Link)
	}
	uid, token, copyKey, ok := clientbooking.ParseLink(sec.Link)
	if !ok || uid != sec.UID || token != sec.Token || copyKey != sec.CopyKey {
		t.Fatalf("ParseLink(%q)", sec.Link)
	}
	if !contentkey.BookingParts(h.Parts, h.WorkerID, 1) || !contentkey.BookingParts(h.Hold, h.WorkerID, 1) {
		t.Fatal("parts are not in the booking shape")
	}
	if name, note, err := ck.OpenBookingHold("org-a", sec.UID, h.Hold, h.WorkerWrap); err != nil || name != "MARKER Carol" || note != "MARKER note\nline 2" {
		t.Fatalf("hold: %q %q %v", name, note, err)
	}
	parts, _ := contentkey.DecodePartsV2(h.Parts)
	pt, err := ck.OpenV2("org-a", parts[0], sec.UID, func(string) ([]byte, error) { return h.WorkerWrap, nil })
	if err != nil {
		t.Fatal(err)
	}
	base, err := skeleton.DecodeBase(pt)
	if err != nil {
		t.Fatal(err)
	}
	ics := strings.ReplaceAll(string(base.ICal), "\r\n ", "")
	for _, want := range []string{"Intro (MARKER Carol)", "MARKER note", sec.Link} {
		if !strings.Contains(ics, want) {
			t.Errorf("event content lacks %q:\n%s", want, ics)
		}
	}
	if n, note, link, err := contentkey.OpenBookingMail(kp, "org-a", sec.UID, h.Mail); err != nil || n != "MARKER Carol" || note != "MARKER note\nline 2" || link != sec.Link {
		t.Fatalf("mail: %q %q %q %v", n, note, link, err)
	}

	// The manage page re-seals the payload from the booker copy and the link alone.
	again, err := clientbooking.Remail("org-a", sec.Link, h.Copy, contentkey.KyPostKey{Version: 2, PublicKey: kp.PublicKey()})
	if err != nil {
		t.Fatal(err)
	}
	if n, _, link, err := contentkey.OpenBookingMail(kp, "org-a", sec.UID, again); err != nil || n != "MARKER Carol" || link != sec.Link {
		t.Fatalf("remail: %q %q %v", n, link, err)
	}
	if _, err := clientbooking.Remail("org-a", strings.TrimSuffix(sec.Link, sec.CopyKey)+strings.Repeat("A", 43), h.Copy, contentkey.KyPostKey{Version: 2, PublicKey: kp.PublicKey()}); err == nil {
		t.Error("remail with another copy key")
	}
}

func TestPrepareRefusesBadInput(t *testing.T) {
	ck, _ := contentkey.CalendarKeyFromSeed("cal-1", 1, bytes.Repeat([]byte{9}, 32))
	kp, _ := contentkey.NewKeyPair()
	good := booking.Seal{Org: "org-a", CalendarID: "cal-1", KeyVersion: 1, PublicKey: ck.PublicKey(), Zone: "UTC",
		Organizer: "host@example.com", ManagePrefix: "https://cal.example/book/m#"}
	mk := contentkey.KyPostKey{Version: 1, PublicKey: kp.PublicKey()}
	start := time.Now().Add(48 * time.Hour)
	for name, tc := range map[string]struct {
		s                 booking.Seal
		email, name, note string
	}{
		"a name with a quote":    {good, "c@example.net", `Carol "x"`, ""},
		"an empty name":          {good, "c@example.net", "  ", ""},
		"a long note":            {good, "c@example.net", "Carol", strings.Repeat("n", 1001)},
		"no email":               {good, "", "Carol", ""},
		"a page with no prefix":  {booking.Seal{Org: "org-a", CalendarID: "cal-1", KeyVersion: 1, PublicKey: ck.PublicKey(), Zone: "UTC"}, "c@example.net", "Carol", ""},
		"a page with no version": {booking.Seal{Org: "org-a", CalendarID: "cal-1", PublicKey: ck.PublicKey(), Zone: "UTC", ManagePrefix: "https://cal.example/book/m#"}, "c@example.net", "Carol", ""},
	} {
		if _, _, err := clientbooking.Prepare(tc.s, mk, start, time.Hour, tc.email, tc.name, tc.note, time.Now()); err == nil {
			t.Errorf("Prepare took %s", name)
		}
	}
}
