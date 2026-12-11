package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/openexport"
)

// IDs that sanitize or case-fold alike get distinct files: none is overwritten, and report.json
// carries verified org_id, exported_at, and signer_key_id.
func TestWriteKeepsCollidingCalendarIDsDistinct(t *testing.T) {
	out := filepath.Join(t.TempDir(), "o")
	exportedAt := time.Date(2026, 12, 11, 15, 30, 0, 0, time.UTC)
	cals := []openexport.Calendar{{ID: "a b", Name: "Alpha", Description: "Team notes", ICS: []byte("one")}, {ID: "a_b", ICS: []byte("two")}, {ID: "A_B", ICS: []byte("three")}}
	arch := &openexport.Archive{
		OrgID:       "org-acme",
		ExportedAt:  exportedAt,
		SignerKeyID: "mldsa65+ed25519:deadbeef",
		Members:     []openexport.Result{{UserID: "u", Calendars: cals}},
	}
	var stdout, stderr bytes.Buffer
	if err := write(out, arch, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]string{"a_b.ics": "one", "a_b~2.ics": "two", "A_B~3.ics": "three"} {
		if b, err := os.ReadFile(filepath.Join(out, "u", f)); err != nil || string(b) != want {
			t.Errorf("%s: %q %v, want %q", f, b, err, want)
		}
	}
	var rep report
	rb, err := os.ReadFile(filepath.Join(out, "u", "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rb, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.OrgID != "org-acme" || !rep.ExportedAt.Equal(exportedAt) || rep.SignerKeyID != "mldsa65+ed25519:deadbeef" {
		t.Fatalf("report metadata mismatch: %+v", rep)
	}
	if len(rep.Calendars) != 3 || rep.Calendars[0].Name != "Alpha" || rep.Calendars[0].Description != "Team notes" {
		t.Fatalf("report calendar metadata mismatch: %+v", rep.Calendars)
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
	arch := &openexport.Archive{OrgID: "default", ExportedAt: time.Now().UTC()}
	var stdout, stderr bytes.Buffer
	if err := write(link, arch, &stdout, &stderr); err == nil {
		t.Fatal("wrote into an existing symlink")
	}
	out := filepath.Join(dir, "o")
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := write(out, arch, &stdout, &stderr); err == nil {
		t.Fatal("wrote into an existing directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := writeNewInRoot(root, "victim", []byte("x")); err == nil {
		t.Fatal("overwrote an existing file")
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("victim is %q", b)
	}
}

// Swapping either the output root or a member subdirectory with a symlink at any point during
// write must never redirect writes into the symlink target: directory handles stay pinned with
// os.Root and OpenRoot refuses symlinks.
func TestWriteResistsParentSymlinkSwap(t *testing.T) {
	makeArch := func() *openexport.Archive {
		return &openexport.Archive{
			OrgID:       "org-swap",
			ExportedAt:  time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC),
			SignerKeyID: "mldsa65+ed25519:abcd",
			Members: []openexport.Result{{
				UserID:    "usr_alice",
				Calendars: []openexport.Calendar{{ID: "cal_secret", Name: "Secret", ICS: []byte("BEGIN:VCALENDAR\r\nSUMMARY:Private\r\nEND:VCALENDAR\r\n"), Items: 1}},
			}},
		}
	}

	assertVictimEmpty := func(t *testing.T, victimDir string) {
		t.Helper()
		entries, err := os.ReadDir(victimDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("symlink swap redirected writes into victim directory: %v", names)
		}
	}

	t.Run("swap output root with symlink after opening outRoot", func(t *testing.T) {
		base := t.TempDir()
		out := filepath.Join(base, "out")
		moved := filepath.Join(base, "out.moved")
		victim := filepath.Join(base, "victim")
		if err := os.Mkdir(victim, 0o700); err != nil {
			t.Fatal(err)
		}
		swapped := false
		prev := afterOutRootOpen
		afterOutRootOpen = func() {
			swapped = true
			if err := os.Rename(out, moved); err != nil {
				t.Errorf("rename out: %v", err)
				return
			}
			if err := os.Symlink(victim, out); err != nil {
				t.Errorf("symlink out -> victim: %v", err)
			}
		}
		t.Cleanup(func() { afterOutRootOpen = prev })

		var stdout, stderr bytes.Buffer
		if err := write(out, makeArch(), &stdout, &stderr); err != nil {
			t.Fatalf("write failed after outRoot swap: %v", err)
		}
		if !swapped {
			t.Fatal("swap hook did not run")
		}
		assertVictimEmpty(t, victim)
		b, err := os.ReadFile(filepath.Join(moved, "usr_alice", "cal_secret.ics"))
		if err != nil || !strings.Contains(string(b), "SUMMARY:Private") {
			t.Fatalf("expected pinned writes in original directory %s, got %q %v", moved, b, err)
		}
	})

	t.Run("swap member dir with symlink between Mkdir and OpenRoot", func(t *testing.T) {
		base := t.TempDir()
		out := filepath.Join(base, "out")
		victim := filepath.Join(base, "victim")
		if err := os.Mkdir(victim, 0o700); err != nil {
			t.Fatal(err)
		}
		swapped := false
		prev := afterUserDirMkdir
		afterUserDirMkdir = func(folder string) {
			swapped = true
			target := filepath.Join(out, folder)
			if err := os.Remove(target); err != nil {
				t.Errorf("remove %s: %v", target, err)
				return
			}
			if err := os.Symlink(victim, target); err != nil {
				t.Errorf("symlink %s -> victim: %v", target, err)
			}
		}
		t.Cleanup(func() { afterUserDirMkdir = prev })

		var stdout, stderr bytes.Buffer
		if err := write(out, makeArch(), &stdout, &stderr); err == nil {
			t.Fatal("expected OpenRoot to refuse symlink swapped into member folder")
		}
		if !swapped {
			t.Fatal("swap hook did not run")
		}
		assertVictimEmpty(t, victim)
	})

	t.Run("swap member dir with symlink after opening userRoot", func(t *testing.T) {
		base := t.TempDir()
		out := filepath.Join(base, "out")
		victim := filepath.Join(base, "victim")
		if err := os.Mkdir(victim, 0o700); err != nil {
			t.Fatal(err)
		}
		var moved string
		swapped := false
		prev := afterUserRootOpen
		afterUserRootOpen = func(folder string) {
			swapped = true
			target := filepath.Join(out, folder)
			moved = filepath.Join(base, folder+".moved")
			if err := os.Rename(target, moved); err != nil {
				t.Errorf("rename %s: %v", target, err)
				return
			}
			if err := os.Symlink(victim, target); err != nil {
				t.Errorf("symlink %s -> victim: %v", target, err)
			}
		}
		t.Cleanup(func() { afterUserRootOpen = prev })

		var stdout, stderr bytes.Buffer
		if err := write(out, makeArch(), &stdout, &stderr); err != nil {
			t.Fatalf("write failed after userRoot swap: %v", err)
		}
		if !swapped {
			t.Fatal("swap hook did not run")
		}
		assertVictimEmpty(t, victim)
		b, err := os.ReadFile(filepath.Join(moved, "cal_secret.ics"))
		if err != nil || !strings.Contains(string(b), "SUMMARY:Private") {
			t.Fatalf("expected pinned writes in original member directory %s, got %q %v", moved, b, err)
		}
	})
}
