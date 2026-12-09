package contentkey_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// EE14: the booker copy opens only with its copy key for its booking; the mail payload opens only
// with KyPost's key for its org and UID; a server sees only the parts' shape.
func TestV2BookingSeals(t *testing.T) {
	const org, uid = "org-a", "0123456789abcdef0123456789abcdef"
	cp, key, err := contentkey.SealBookingCopy(org, uid, "Carol", "a note")
	if err != nil || len(key) != contentkey.CopyKeyLen || bytes.Contains(cp, []byte("Carol")) {
		t.Fatalf("copy: %v key %q", err, key)
	}
	if n, note, err := contentkey.OpenBookingCopy(org, uid, key, cp); err != nil || n != "Carol" || note != "a note" {
		t.Fatalf("open copy: %q %q %v", n, note, err)
	}
	_, other, _ := contentkey.SealBookingCopy(org, uid, "x", "")
	for name, open := range map[string]func() error{
		"another copy key": func() error { _, _, err := contentkey.OpenBookingCopy(org, uid, other, cp); return err },
		"another UID": func() error {
			_, _, err := contentkey.OpenBookingCopy(org, strings.Repeat("1", 32), key, cp)
			return err
		},
		"another org": func() error { _, _, err := contentkey.OpenBookingCopy("org-b", uid, key, cp); return err },
		"a short key": func() error { _, _, err := contentkey.OpenBookingCopy(org, uid, key[:42], cp); return err },
	} {
		if open() == nil {
			t.Errorf("copy opened with %s", name)
		}
	}

	kp, err := contentkey.NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	mk := contentkey.KyPostKey{Version: 1, PublicKey: kp.PublicKey()}
	mail, err := contentkey.SealBookingMail(org, uid, mk, "Carol", "a note", "https://cal.example/book/m#x")
	if err != nil {
		t.Fatal(err)
	}
	if n, note, link, err := contentkey.OpenBookingMail(kp, org, uid, mail); err != nil || n != "Carol" || note != "a note" || link != "https://cal.example/book/m#x" {
		t.Fatalf("open mail: %q %q %q %v", n, note, link, err)
	}
	if _, _, _, err := contentkey.OpenBookingMail(kp, org, strings.Repeat("1", 32), mail); err == nil {
		t.Error("mail opened for another booking")
	}
	if _, _, _, err := contentkey.OpenBookingMail(kp, "org-b", uid, mail); err == nil {
		t.Error("mail opened for another org")
	}
	if _, err := contentkey.SealBookingMail(org, uid, contentkey.KyPostKey{PublicKey: kp.PublicKey()}, "a", "", "l"); err == nil {
		t.Error("sealed to a key with no version")
	}

	wk, _ := contentkey.NewWorkerKey()
	hold, err := wk.SealBookingHold(org, "cal-1", 1, uid, "Carol", "a note")
	if err != nil || bytes.Contains(hold, []byte("Carol")) {
		t.Fatalf("hold: %v", err)
	}
	if !contentkey.BookingParts(hold, wk.ID, 1) || contentkey.BookingParts(hold, wk.ID, 2) || contentkey.BookingParts(hold, strings.Repeat("0", 32), 1) {
		t.Error("BookingParts misjudges the hold's worker key or version")
	}
	ck, _ := contentkey.CalendarKeyFromSeed("cal-1", 1, bytes.Repeat([]byte{7}, 32))
	wrap, err := wk.WrapForV2(org, "cal-1", 1, ck.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	if n, note, err := ck.OpenBookingHold(org, uid, hold, wrap); err != nil || n != "Carol" || note != "a note" {
		t.Fatalf("open hold: %q %q %v", n, note, err)
	}
	p, _ := wk.SealV2(org, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "feed"}, "cal-1", 1, uid, []byte("x"))
	feed, _ := contentkey.EncodePartsV2([]contentkey.PartV2{p})
	if contentkey.BookingParts(feed, wk.ID, 1) {
		t.Error("BookingParts took a feed part")
	}
}
