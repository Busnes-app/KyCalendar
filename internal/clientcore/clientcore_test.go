package clientcore

import (
	"bytes"
	"testing"

	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

const event = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:obj-1\r\nDTSTAMP:20261215T090000Z\r\nDTSTART:20261216T100000Z\r\nDTEND:20261216T103000Z\r\nSUMMARY:MARKER title\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func TestHandoffRoundTrip(t *testing.T) {
	seed, public, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pub, err := xwing.ParsePublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	info, aad, secret := []byte("handoff info"), []byte("bound coordinates"), []byte("fixture")
	sealed, err := xwing.Seal(pub, info, aad, secret)
	if err != nil {
		t.Fatal(err)
	}
	got, err := OpenHandoff(seed, info, aad, sealed)
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("open: %q %v", got, err)
	}
	if _, err := OpenHandoff(seed, info, nil, sealed); err == nil {
		t.Fatal("opened with the wrong coordinates")
	}
	other, _, _ := GenerateKeyPair()
	if _, err := OpenHandoff(other, info, aad, sealed); err == nil {
		t.Fatal("opened with another key")
	}
}

func TestSplitKeepsContentOutOfTheSkeleton(t *testing.T) {
	skel, base, err := SplitObject([]byte(event))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(skel, []byte("MARKER")) || !bytes.Contains(skel, []byte("DTSTART")) {
		t.Fatalf("skeleton %q", skel)
	}
	decoded, err := skeleton.DecodeBase(base)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(decoded.ICal, []byte("MARKER title")) {
		t.Fatal("base does not carry the title")
	}
	if _, _, err := SplitObject([]byte("not a calendar")); err == nil {
		t.Fatal("split a non-calendar")
	}
}

func TestBounded(t *testing.T) {
	if !Bounded(nil, make([]byte, MaxInput)) || Bounded(make([]byte, MaxInput+1)) {
		t.Fatal("bound")
	}
}
