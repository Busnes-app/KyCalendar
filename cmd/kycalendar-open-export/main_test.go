package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/openexport"
)

// IDs that sanitize or case-fold alike get distinct files: none is overwritten.
func TestWriteKeepsCollidingCalendarIDsDistinct(t *testing.T) {
	out := filepath.Join(t.TempDir(), "o")
	cals := []openexport.Calendar{{ID: "a b", ICS: []byte("one")}, {ID: "a_b", ICS: []byte("two")}, {ID: "A_B", ICS: []byte("three")}}
	if err := write(out, []openexport.Result{{UserID: "u", Calendars: cals}}); err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]string{"a_b.ics": "one", "a_b~2.ics": "two", "A_B~3.ics": "three"} {
		if b, err := os.ReadFile(filepath.Join(out, "u", f)); err != nil || string(b) != want {
			t.Errorf("%s: %q %v, want %q", f, b, err, want)
		}
	}
}

// An output path that already exists, a planted symlink included, is refused, and a file planted
// in a new folder is never written through.
func TestWriteDoesNotFollowRacedOutputSymlink(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := write(link, nil); err == nil {
		t.Fatal("wrote into an existing symlink")
	}
	out := filepath.Join(dir, "o")
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := write(out, nil); err == nil {
		t.Fatal("wrote into an existing directory")
	}
	if err := writeNew(filepath.Join(dir, "link", "victim"), []byte("x")); err == nil {
		t.Fatal("overwrote an existing file")
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("victim is %q", b)
	}
}
