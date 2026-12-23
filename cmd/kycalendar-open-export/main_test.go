package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	ck "github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/openexport"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// openArchive runs streamOpenAndWrite into out with the opener replaced: it hands over each
// member's calendars in arch, as the real opener streams them, and then returns arch.
func openArchive(t *testing.T, out string, arch *openexport.Archive, stdout, stderr io.Writer) error {
	t.Helper()
	in := filepath.Join(t.TempDir(), "archive")
	if err := os.Mkdir(in, 0o700); err != nil {
		t.Fatal(err)
	}
	prev := openStreamRoot
	t.Cleanup(func() { openStreamRoot = prev })
	openStreamRoot = func(_ *os.Root, _ []byte, _ openexport.Options, on openexport.CalendarHandler) (*openexport.Archive, error) {
		for _, m := range arch.Members {
			for _, c := range m.Calendars {
				if err := on(m.UserID, c); err != nil {
					return nil, err
				}
			}
		}
		return arch, nil
	}
	return streamOpenAndWrite(in, out, nil, openexport.Options{}, stdout, stderr)
}

// IDs that sanitize or case-fold alike get distinct files: none is overwritten, and report.json
// carries verified org_id, exported_at, and signer_key_id.
func TestStreamOpenKeepsCollidingCalendarIDsDistinct(t *testing.T) {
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
	if err := openArchive(t, out, arch, &stdout, &stderr); err != nil {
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
func TestStreamOpenDoesNotFollowRacedOutputSymlink(t *testing.T) {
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
	if err := openArchive(t, link, arch, &stdout, &stderr); err == nil {
		t.Fatal("wrote into an existing symlink")
	}
	out := filepath.Join(dir, "o")
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := openArchive(t, out, arch, &stdout, &stderr); err == nil {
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
// the run must never redirect writes into the symlink target: directory handles stay pinned with
// os.Root and OpenRoot refuses symlinks.
func TestStreamOpenResistsParentSymlinkSwap(t *testing.T) {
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
		if err := openArchive(t, out, makeArch(), &stdout, &stderr); err != nil {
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
		if err := openArchive(t, out, makeArch(), &stdout, &stderr); err == nil {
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
		// The calendar goes to the pinned folder; report.json, written through a fresh handle,
		// meets the symlink and the run stops rather than follow it.
		if err := openArchive(t, out, makeArch(), &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "without following symlinks") {
			t.Fatalf("run after userRoot swap = %v, want a refused symlink", err)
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

func buildSignedTestArchive(t *testing.T, dir string) (secret []byte, pub *hybridsig.PublicKey) {
	t.Helper()
	return buildSignedTestArchiveIDs(t, dir, "usr_alice", "cal_alice")
}

// buildSignedTestArchiveIDs is buildSignedTestArchive for the given member and calendar IDs.
func buildSignedTestArchiveIDs(t *testing.T, dir, userID, calID string) (secret []byte, pub *hybridsig.PublicKey) {
	t.Helper()
	return buildSignedTestArchiveObjects(t, dir, userID, calID, nil)
}

// buildSignedTestArchiveObjects is buildSignedTestArchiveIDs with extra objects after the one
// readable event in the calendar's chunk.
func buildSignedTestArchiveObjects(t *testing.T, dir, userID, calID string, extra []sealedexport.Object) (secret []byte, pub *hybridsig.PublicKey) {
	t.Helper()
	org := "org-path-check"
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	_, res, err := ck.EnrollVerified(ck.VerifiedEnrollIn{
		Org: org, Account: userID, Email: "alice@example.com",
		DeviceID: "dev-1", ClientKind: "bridge",
		DeviceSlotID: "sd-1", RecoverySlotID: "sr-1",
		PersonalCalendarID: calID, DefaultTaskListID: "tasks_1",
	})
	if err != nil {
		t.Fatal(err)
	}

	writeJSON := func(rel string, v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var slotChain [][]byte
	var slotRecs []ck.Record
	var slots []sealedexport.Slot
	for _, s := range res.Slots {
		slotChain = append(slotChain, s.Descriptor.Encode())
		slotRecs = append(slotRecs, s.Descriptor)
		slots = append(slots, sealedexport.Slot{
			ID: s.Slot.ID, Kind: s.Slot.Kind, Wrapped: s.Wrapped, PublicKey: s.Slot.PublicKey,
			AccountWrap: s.AccountWrapBytes, AccountKeyVersion: 1, AccountWrapRecord: s.AccountWrap.Encode(),
		})
	}
	bc := ck.VerifyBundles(org, userID, []ck.Record{res.Bundle})
	dc := ck.VerifyDeviceChain(org, userID, bc.Identities, []ck.Record{*res.DeviceRecord})
	sc := ck.VerifySlotChain(org, userID, bc.Identities, dc, slotRecs)
	ckDir := ck.Directory{userID: {Bundles: bc, Devices: dc}}
	kc := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: calID, Owner: userID, Dir: ckDir}, []ck.Record{res.PersonalCalendar.CreateRecord})

	calFile := sealedexport.CalendarFile(calID)
	chunkFile := strings.TrimSuffix(calFile, ".json") + ".parts/0001.json"

	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:uid-1\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\nSUMMARY:Confidential\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	sk, base, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := skeleton.EncodeBase(base, 0)
	if err != nil {
		t.Fatal(err)
	}
	part, err := res.PersonalCalendar.Key.SealV2(org, ck.PartV2{Kind: ck.PartBase, Seq: 1, Provenance: "client"}, "uid-1", plain)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := ck.EncodePartsV2([]ck.PartV2{part})
	if err != nil {
		t.Fatal(err)
	}

	writeJSON(sealedexport.ManifestFile, map[string]any{
		"org_id":      org,
		"exported_at": now,
		"format":      sealedexport.Format,
		"notice":      sealedexport.Notice,
		"members":     []string{userID},
		"calendars":   []map[string]any{{"id": calID, "file": calFile, "sealed": true}},
	})
	writeJSON(sealedexport.DirectoryFile, sealedexport.Directory{
		OrgID: org,
		Accounts: map[string]sealedexport.AccountChains{
			userID: {Bundle: [][]byte{res.Bundle.Encode()}, Device: [][]byte{res.DeviceRecord.Encode()}, Slot: slotChain},
		},
	})
	writeJSON(sealedexport.MemberFile(userID), sealedexport.Member{
		UserID: userID, Username: "alice", Email: "alice@example.com", Slots: slots,
		CalendarWraps: []sealedexport.Wrap{{
			ScopeID: calID, Version: 1, Sealed: res.PersonalCalendar.SelfWrapBytes, Record: res.PersonalCalendar.SelfWrapRecord.Encode(),
		}},
	})
	writeJSON(chunkFile, sealedexport.ObjectChunk{
		Objects: append([]sealedexport.Object{{Name: "ev1", UID: "uid-1", Skeleton: sk, Sealed: sealed}}, extra...),
	})
	writeJSON(calFile, sealedexport.Calendar{
		ID: calID, OwnerKind: "user", OwnerID: userID,
		Key: [][]byte{res.PersonalCalendar.CreateRecord.Encode()}, ObjectFiles: []string{chunkFile}, ExportedAt: now,
	})

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var files []sealedexport.CommittedFile
	if err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		rel := filepath.ToSlash(p)
		if rel == sealedexport.CommitmentFile {
			return nil
		}
		sz, sum, err := sealedexport.HashFile(root, rel)
		if err != nil {
			return err
		}
		files = append(files, sealedexport.CommittedFile{Path: rel, Size: sz, SHA256: sum})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	commit := sealedexport.Commitment{
		Format:     sealedexport.Format,
		OrgID:      org,
		ExportedAt: now,
		Files:      files,
		Members:    []string{userID},
		Calendars: []sealedexport.CommittedCalendar{{
			ID: calID, File: calFile, ObjectFiles: []string{chunkFile}, KeyHeads: sealedexport.FormatHeads(kc.Heads),
		}},
		Chains: sealedexport.CommittedOrgChains{
			Accounts: map[string]sealedexport.CommittedAccountChains{
				userID: {
					BundleHeads: sealedexport.FormatHeads(bc.Heads),
					DeviceHeads: sealedexport.FormatHeads(dc.Heads),
					SlotHeads:   sealedexport.FormatHeads(sc.Heads),
				},
			},
		},
	}
	if err := sealedexport.SignCommitment(&commit, signer); err != nil {
		t.Fatal(err)
	}
	writeJSON(sealedexport.CommitmentFile, commit)
	return res.RecoverySecret, signer.Public()
}

// Output directories inside the input archive (directly, nested, or via symlinks on either side)
// must be refused before creating any output directory or decrypted file, while sibling paths that
// merely share a name prefix remain allowed.
func TestStreamOpenRejectsOutputInsideInputArchive(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, base, inDir string) (in, out, checkPath string)
	}{
		{
			name: "direct child of input archive",
			setup: func(_ *testing.T, _, inDir string) (string, string, string) {
				out := filepath.Join(inDir, "opened")
				return inDir, out, out
			},
		},
		{
			name: "nested inside archive subdirectory",
			setup: func(_ *testing.T, _, inDir string) (string, string, string) {
				out := filepath.Join(inDir, "sealed", "opened")
				return inDir, out, out
			},
		},
		{
			name: "output parent symlinked to input archive",
			setup: func(t *testing.T, base, inDir string) (string, string, string) {
				link := filepath.Join(base, "link-to-in")
				if err := os.Symlink(inDir, link); err != nil {
					t.Fatal(err)
				}
				return inDir, filepath.Join(link, "via-link"), filepath.Join(inDir, "via-link")
			},
		},
		{
			name: "output parent symlinked to archive subdirectory",
			setup: func(t *testing.T, base, inDir string) (string, string, string) {
				link := filepath.Join(base, "link-to-sub")
				if err := os.Symlink(filepath.Join(inDir, "sealed"), link); err != nil {
					t.Fatal(err)
				}
				return inDir, filepath.Join(link, "via-sub-link"), filepath.Join(inDir, "sealed", "via-sub-link")
			},
		},
		{
			name: "input opened via symlink and output inside real archive",
			setup: func(t *testing.T, base, inDir string) (string, string, string) {
				link := filepath.Join(base, "in-link")
				if err := os.Symlink(inDir, link); err != nil {
					t.Fatal(err)
				}
				out := filepath.Join(inDir, "via-in-link")
				return link, out, out
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			inDir := filepath.Join(base, "archive")
			secret, pub := buildSignedTestArchive(t, inDir)
			in, out, checkPath := tc.setup(t, base, inDir)
			var stdout, stderr bytes.Buffer
			err := streamOpenAndWrite(in, out, secret, openexport.Options{ExportKey: pub}, &stdout, &stderr)
			if err == nil {
				t.Fatalf("expected refusal for in=%q out=%q, got nil (stdout=%q)", in, out, stdout.String())
			}
			if _, statErr := os.Lstat(checkPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("refused open created output at %q: statErr=%v", checkPath, statErr)
			}
		})
	}

	// Sibling with a shared prefix is outside the archive and must succeed without touching inDir.
	base := t.TempDir()
	inDir := filepath.Join(base, "archive")
	secret, pub := buildSignedTestArchive(t, inDir)
	siblingOut := filepath.Join(base, "archive-opened")
	var stdout, stderr bytes.Buffer
	if err := streamOpenAndWrite(inDir, siblingOut, secret, openexport.Options{ExportKey: pub}, &stdout, &stderr); err != nil {
		t.Fatalf("expected sibling output %q to succeed, got: %v", siblingOut, err)
	}
	b, err := os.ReadFile(filepath.Join(siblingOut, "usr_alice", "cal_alice.ics"))
	if err != nil || !strings.Contains(string(b), "SUMMARY:Confidential") {
		t.Fatalf("expected decrypted calendar in sibling output, got %q %v", b, err)
	}
}

// Because streamOpenAndWrite pins both the input archive and the output parent via os.Root before
// checking containment and never reopens either by pathname, swapping the output parent pathname
// to an archive subdirectory after validation cannot redirect decrypted plaintext into the archive.
func TestStreamOpenPinsOutputParentBeforeContainmentCheck(t *testing.T) {
	base := t.TempDir()
	inDir := filepath.Join(base, "archive")
	secret, pub := buildSignedTestArchive(t, inDir)

	outParent := filepath.Join(base, "outparent")
	if err := os.Mkdir(outParent, 0o700); err != nil {
		t.Fatal(err)
	}
	movedParent := filepath.Join(base, "outparent.moved")
	archiveSub := filepath.Join(inDir, "sealed")
	outPath := filepath.Join(outParent, "opened")

	swapped := false
	prev := afterParentRootValidate
	afterParentRootValidate = func() {
		swapped = true
		if err := os.Rename(outParent, movedParent); err != nil {
			t.Errorf("rename outParent: %v", err)
			return
		}
		if err := os.Symlink(archiveSub, outParent); err != nil {
			t.Errorf("symlink outParent -> archiveSub: %v", err)
		}
	}
	t.Cleanup(func() { afterParentRootValidate = prev })

	var stdout, stderr bytes.Buffer
	if err := streamOpenAndWrite(inDir, outPath, secret, openexport.Options{ExportKey: pub}, &stdout, &stderr); err != nil {
		t.Fatalf("streamOpenAndWrite failed after parent pathname swap: %v", err)
	}
	if !swapped {
		t.Fatal("swap hook did not run")
	}
	// Confirm ZERO output or plaintext was created inside the archive subdirectory.
	if _, err := os.Lstat(filepath.Join(archiveSub, "opened")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("swapped output parent wrote decrypted output into archive subdirectory: %v", err)
	}
	// Confirm the archive itself still verifies cleanly with no uncommitted files.
	if _, err := openexport.Open(inDir, secret, openexport.Options{ExportKey: pub}); err != nil {
		t.Fatalf("archive verification failed after swapped parent open: %v", err)
	}
	// Confirm writes landed strictly inside the originally pinned parent directory.
	b, err := os.ReadFile(filepath.Join(movedParent, "opened", "usr_alice", "cal_alice.ics"))
	if err != nil || !strings.Contains(string(b), "SUMMARY:Confidential") {
		t.Fatalf("expected decrypted calendar in originally pinned parent, got %q %v", b, err)
	}
}

// The pre-validation archive walk in streamOpenAndWrite must enumerate directories in bounded
// ReadDir batches and enforce file/directory limits before materializing wide directories or
// creating any output directory.
func TestStreamOpenRejectsWideDirectoryArchiveInSubprocess(t *testing.T) {
	base := t.TempDir()
	inDir := filepath.Join(base, "in")
	outDir := filepath.Join(base, "out")
	secret, pub := buildSignedTestArchive(t, inDir)

	wideSub := filepath.Join(inDir, "wide")
	if err := os.MkdirAll(wideSub, 0o700); err != nil {
		t.Fatal(err)
	}
	pad := strings.Repeat("w", 190)
	for i := 0; i < 20000; i++ {
		f, err := os.OpenFile(filepath.Join(wideSub, fmt.Sprintf("f-%06d-%s", i, pad)), os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}

	pubPath := filepath.Join(base, "export.pub")
	if err := os.WriteFile(pubPath, sealedexport.EncodePublicKey(pub), 0o600); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(base, "secret.bin")
	if err := os.WriteFile(secretPath, secret, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestStreamOpenWideDirectorySubprocessHelper$")
	cmd.Env = append(os.Environ(),
		"KY_CLI_WIDEDIR_IN="+inDir,
		"KY_CLI_WIDEDIR_OUT="+outDir,
		"KY_CLI_WIDEDIR_PUB="+pubPath,
		"KY_CLI_WIDEDIR_SECRET="+secretPath,
		"GOMEMLIMIT=32MiB",
		"GOGC=20",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("CLI wide directory subprocess failed: %v\n%s", err, out)
	}
	if _, err := os.Lstat(outDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected wide directory open created output directory: %v", err)
	}
}

func TestStreamOpenWideDirectorySubprocessHelper(t *testing.T) {
	inDir := os.Getenv("KY_CLI_WIDEDIR_IN")
	outDir := os.Getenv("KY_CLI_WIDEDIR_OUT")
	pubPath := os.Getenv("KY_CLI_WIDEDIR_PUB")
	secretPath := os.Getenv("KY_CLI_WIDEDIR_SECRET")
	if inDir == "" || outDir == "" || pubPath == "" || secretPath == "" {
		t.Skip("helper subprocess test")
	}
	debug.SetMemoryLimit(32 << 20)
	pub, err := sealedexport.LoadPublicKey(pubPath)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var stdout, stderr bytes.Buffer
	err = streamOpenAndWrite(inDir, outDir, secret, openexport.Options{
		ExportKey: pub,
		Limits: openexport.Limits{
			MaxArchiveFiles: 200,
		},
	}, &stdout, &stderr)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, openexport.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded on wide directory archive, got: %v", err)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 4<<20 {
		t.Fatalf("CLI wide directory rejection allocated %d bytes (>4 MiB), suspected full-directory fs.WalkDir materialization", delta)
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// A piped recovery-code line longer than the limit is refused rather than buffered whole.
func TestReadLineRefusesOverlongInput(t *testing.T) {
	in := &countingReader{r: strings.NewReader(strings.Repeat("A", 1<<20) + "\n")}
	if _, err := readLine(in); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("readLine(1 MiB line) = %v, want a size error", err)
	}
	if in.n > 4096 {
		t.Fatalf("readLine read %d bytes of an overlong line before refusing it", in.n)
	}
	const code = "ABCDE-FGHIJ-KLMNO-PQRST-UVWXY-Z\n"
	if got, err := readLine(strings.NewReader(code + "trailing")); err != nil || got != code {
		t.Fatalf("readLine(code) = %q, %v", got, err)
	}
}

// Calendar and member IDs too long for one file name, or named like a Windows device, are written
// under bounded, portable names instead of failing the write and losing the recovered output.
func TestStreamOpenWritesLongAndReservedIDsUnderSafeNames(t *testing.T) {
	longID := "cal_" + strings.Repeat("x", 300)
	for _, tc := range []struct{ userID, calID, folder, file string }{
		{"usr_alice", longID, "usr_alice", safeName(longID, "calendar") + ".ics"},
		{"con", "NUL", "_con", "_NUL.ics"},
		{"usr_alice", "com1.x", "usr_alice", "_com1.x.ics"},
		{"usr_alice", "trailing.", "usr_alice", "trailing._.ics"},
	} {
		t.Run(tc.calID[:min(len(tc.calID), 12)], func(t *testing.T) {
			base := t.TempDir()
			in := filepath.Join(base, "archive")
			if err := os.Mkdir(in, 0o700); err != nil {
				t.Fatal(err)
			}
			secret, pub := buildSignedTestArchiveIDs(t, in, tc.userID, tc.calID)
			out := filepath.Join(base, "opened")
			var stdout, stderr bytes.Buffer
			if err := streamOpenAndWrite(in, out, secret, openexport.Options{ExportKey: pub}, &stdout, &stderr); err != nil {
				t.Fatalf("streamOpenAndWrite: %v\nstderr: %s", err, stderr.String())
			}
			if len(tc.file) > 100 {
				t.Fatalf("file name %q is %d bytes", tc.file, len(tc.file))
			}
			if b, err := os.ReadFile(filepath.Join(out, tc.folder, tc.file)); err != nil || !bytes.Contains(b, []byte("Confidential")) {
				t.Fatalf("%s/%s: %v\nstdout: %s", tc.folder, tc.file, err, stdout.String())
			}
		})
	}
}

// One calendar that is not recovered (reported by the opener, or failing to write) never stops or
// deletes the others: they are written, every failure is named in report.json and on stderr, and
// the run returns an error so the command exits non-zero.
func TestStreamOpenKeepsOtherCalendarsWhenOneIsNotRecovered(t *testing.T) {
	base := t.TempDir()
	in := filepath.Join(base, "archive")
	if err := os.Mkdir(in, 0o700); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(base, "opened")
	prevOpen, prevHook := openStreamRoot, afterUserRootOpen
	t.Cleanup(func() { openStreamRoot, afterUserRootOpen = prevOpen, prevHook })
	openStreamRoot = func(_ *os.Root, _ []byte, _ openexport.Options, on openexport.CalendarHandler) (*openexport.Archive, error) {
		for _, c := range []openexport.Calendar{
			{ID: "good-1", ICS: []byte("one"), Items: 1},
			{ID: "blocked", ICS: []byte("two"), Items: 1},
			{ID: "good-2", ICS: []byte("three"), Items: 1},
		} {
			if err := on("u", c); err != nil {
				return nil, err
			}
		}
		return &openexport.Archive{OrgID: "org", Members: []openexport.Result{{
			UserID:       "u",
			NotRecovered: []string{"cal-tz: more than 1024 distinct time zone definitions (the limit for one calendar)"},
		}}}, nil
	}
	// A file already in the way makes the "blocked" calendar's exclusive write fail.
	planted := false
	afterUserRootOpen = func(folder string) {
		if !planted {
			planted = true
			if err := os.WriteFile(filepath.Join(out, folder, "blocked.ics"), []byte("planted"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	var stdout, stderr bytes.Buffer
	err := streamOpenAndWrite(in, out, nil, openexport.Options{}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "2 calendar(s) not recovered and 0 partly recovered") {
		t.Fatalf("streamOpenAndWrite = %v, want a not-recovered error", err)
	}
	for f, want := range map[string]string{"good-1.ics": "one", "good-2.ics": "three", "blocked.ics": "planted"} {
		if b, err := os.ReadFile(filepath.Join(out, "u", f)); err != nil || string(b) != want {
			t.Fatalf("%s: %q %v, want %q", f, b, err, want)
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
	if len(rep.Calendars) != 2 || len(rep.NotRecovered) != 2 ||
		!strings.HasPrefix(rep.NotRecovered[0], "cal-tz: ") || !strings.HasPrefix(rep.NotRecovered[1], "blocked: could not be written") {
		t.Fatalf("report calendars %+v, not recovered %q", rep.Calendars, rep.NotRecovered)
	}
	for _, want := range []string{"u: 2 calendars recovered, 0 partly recovered, 2 not recovered", "recovered good-1 -> u/good-1.ics", "recovered good-2 -> u/good-2.ics"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("stdout lacks %q:\n%s", want, stdout.String())
		}
	}
	for _, want := range []string{"! u: not recovered: cal-tz:", "! u: not recovered: blocked:"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr lacks %q:\n%s", want, stderr.String())
		}
	}
}

// What is sealed under an earlier key goes to a file of its own beside the calendar's, with a note in
// report.json and on standard error. Nothing is missing, so the command succeeds.
func TestStreamOpenSavesOlderKeyContentApart(t *testing.T) {
	out := filepath.Join(t.TempDir(), "opened")
	var stdout, stderr bytes.Buffer
	err := openArchive(t, out, &openexport.Archive{OrgID: "org", Members: []openexport.Result{{UserID: "u", Calendars: []openexport.Calendar{
		{ID: "cal", Name: "Team", ICS: []byte("new"), Items: 1, Older: &openexport.Older{Name: "Old team", ICS: []byte("old"), Items: 2}},
		{ID: "cal.older-key", ICS: []byte("other"), Items: 1},
		{ID: "named", ICS: []byte("named"), Items: 1, Older: &openexport.Older{Name: "Old name"}},
		{ID: "described", ICS: []byte("described"), Items: 1, Older: &openexport.Older{Description: "Old text"}},
	}}}}, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]string{"cal.ics": "new", "cal.older-key.ics": "old", "cal.older-key~2.ics": "other", "named.ics": "named"} {
		if b, err := os.ReadFile(filepath.Join(out, "u", f)); err != nil || string(b) != want {
			t.Fatalf("%s: %q %v, want %q", f, b, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "u", "named.older-key.ics")); !os.IsNotExist(err) {
		t.Fatalf("a file without items was written: %v", err)
	}
	var rep report
	rb, err := os.ReadFile(filepath.Join(out, "u", "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rb, &rep); err != nil {
		t.Fatal(err)
	}
	if c := rep.Calendars[0]; c.Name != "Team" || c.Items != 1 || c.Status != statusRecovered || c.OlderKey == nil ||
		*c.OlderKey != (reportOlderKey{Name: "Old team", File: "cal.older-key.ics", Items: 2, Note: olderKeyNote}) {
		t.Fatalf("report %+v, older %+v", c, c.OlderKey)
	}
	if c := rep.Calendars[2]; c.Name != "" || c.OlderKey == nil || *c.OlderKey != (reportOlderKey{Name: "Old name", Note: olderKeyNote}) {
		t.Fatalf("report %+v, older %+v", c, c.OlderKey)
	}
	for _, want := range []string{"! u: cal: 2 items are not in cal.ics; saved as u/cal.older-key.ics. ", "! u: cal: an older name is under older_key in report.json. ", "! u: named: an older name is under older_key in report.json. ", "! u: described: an older description is under older_key in report.json. "} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr lacks %q:\n%s", want, stderr.String())
		}
	}
}

// A calendar over a limit whose older content fits is saved with that alone: the report says that the
// calendar itself is missing and the command fails.
func TestStreamOpenSavesOlderKeyContentOfAnUnrecoveredCalendar(t *testing.T) {
	out := filepath.Join(t.TempDir(), "opened")
	var stdout, stderr bytes.Buffer
	err := openArchive(t, out, &openexport.Archive{OrgID: "org", Members: []openexport.Result{{UserID: "u",
		Calendars:    []openexport.Calendar{{ID: "cal", Name: "Team", NotMerged: true, Older: &openexport.Older{ICS: []byte("old"), Items: 2}}},
		NotRecovered: []string{"cal: too many time zones"},
	}}}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "1 calendar(s) not recovered and 0 partly") {
		t.Fatalf("err %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(out, "u", "cal.older-key.ics")); err != nil || string(b) != "old" {
		t.Fatalf("cal.older-key.ics: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(out, "u", "cal.ics")); !os.IsNotExist(err) {
		t.Fatalf("an empty calendar file was written: %v", err)
	}
	var rep report
	rb, err := os.ReadFile(filepath.Join(out, "u", "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rb, &rep); err != nil {
		t.Fatal(err)
	}
	if c := rep.Calendars[0]; c.Name != "Team" || c.File != "" || c.Items != 0 || c.Status != statusNotRecovered || c.OlderKey == nil ||
		c.OlderKey.File != "cal.older-key.ics" || c.OlderKey.Items != 2 || len(rep.NotRecovered) != 1 {
		t.Fatalf("report %+v, older %+v, not recovered %q", c, c.OlderKey, rep.NotRecovered)
	}
	if !strings.Contains(stdout.String(), "u: 0 calendars recovered, 0 partly recovered, 1 not recovered") || strings.Contains(stdout.String(), "recovered cal ->") {
		t.Fatalf("stdout:\n%s", stdout.String())
	}
	for _, want := range []string{"! u: cal: 2 items are not in the calendar's file; saved as u/cal.older-key.ics. ", "! u: not recovered: cal: too many time zones"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr lacks %q:\n%s", want, stderr.String())
		}
	}
}

// Older content that can't be written costs only itself, and the command says so and fails.
func TestStreamOpenReportsUnwrittenOlderKeyContent(t *testing.T) {
	out := filepath.Join(t.TempDir(), "opened")
	prev := afterUserRootOpen
	t.Cleanup(func() { afterUserRootOpen = prev })
	afterUserRootOpen = func(folder string) {
		if err := os.WriteFile(filepath.Join(out, folder, "cal.older-key.ics"), []byte("planted"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	err := openArchive(t, out, &openexport.Archive{OrgID: "org", Members: []openexport.Result{{UserID: "u", Calendars: []openexport.Calendar{
		{ID: "cal", ICS: []byte("new"), Items: 1, Older: &openexport.Older{ICS: []byte("old"), Items: 2}},
	}}}}, &stdout, &stderr)
	if err == nil || !strings.Contains(stderr.String(), "! u: not recovered: cal: the 2 items under an earlier key could not be written") {
		t.Fatalf("err %v, stderr:\n%s", err, stderr.String())
	}
	if b, err := os.ReadFile(filepath.Join(out, "u", "cal.ics")); err != nil || string(b) != "new" {
		t.Fatalf("cal.ics: %q %v", b, err)
	}
}

// A calendar with an object that does not open is written with everything that did open, marked
// partly recovered with what is missing, and the command exits non-zero.
func TestStreamOpenMarksCalendarWithUnopenedObjectPartlyRecovered(t *testing.T) {
	base := t.TempDir()
	in := filepath.Join(base, "archive")
	if err := os.Mkdir(in, 0o700); err != nil {
		t.Fatal(err)
	}
	secret, pub := buildSignedTestArchiveObjects(t, in, "usr_alice", "cal_alice", []sealedexport.Object{
		{Name: "ev2", UID: "uid-2", Skeleton: []byte("x"), Sealed: []byte("not parts")},
	})
	out := filepath.Join(base, "opened")
	var stdout, stderr bytes.Buffer
	err := streamOpenAndWrite(in, out, secret, openexport.Options{ExportKey: pub}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "0 calendar(s) not recovered and 1 partly recovered") {
		t.Fatalf("streamOpenAndWrite = %v, want a partly-recovered error", err)
	}
	if b, err := os.ReadFile(filepath.Join(out, "usr_alice", "cal_alice.ics")); err != nil || !bytes.Contains(b, []byte("Confidential")) {
		t.Fatalf("the usable calendar file was not kept: %v", err)
	}
	var rep report
	rb, err := os.ReadFile(filepath.Join(out, "usr_alice", "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rb, &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Calendars) != 1 {
		t.Fatalf("report calendars %+v", rep.Calendars)
	}
	c := rep.Calendars[0]
	if c.Status != statusPartlyRecovered || c.Missing != 1 || c.Items != 1 || len(c.Problems) != 1 || !strings.HasPrefix(c.Problems[0], "ev2: ") {
		t.Fatalf("report calendar %+v", c)
	}
	if !strings.Contains(stdout.String(), "usr_alice: 0 calendars recovered, 1 partly recovered") ||
		!strings.Contains(stdout.String(), "PARTLY recovered cal_alice -> usr_alice/cal_alice.ics (1 items; 1 objects or metadata missing)") {
		t.Fatalf("stdout:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "! usr_alice: partly recovered: cal_alice:") {
		t.Fatalf("stderr:\n%s", stderr.String())
	}
}
