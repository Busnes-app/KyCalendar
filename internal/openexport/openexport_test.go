package openexport

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	ck "github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

func writeTestJSON(t *testing.T, dir, rel string, v any) {
	t.Helper()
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

func makeSealedObject(t *testing.T, org string, key *ck.CalendarKey, name, uid, summary string) sealedexport.Object {
	t.Helper()
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:" + uid +
		"\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\nSUMMARY:" + summary +
		"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	sk, base, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := skeleton.EncodeBase(base, 0)
	if err != nil {
		t.Fatal(err)
	}
	part, err := key.SealV2(org, ck.PartV2{Kind: ck.PartBase, Seq: 1, Provenance: "client"}, uid, plain)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := ck.EncodePartsV2([]ck.PartV2{part})
	if err != nil {
		t.Fatal(err)
	}
	return sealedexport.Object{Name: name, UID: uid, Skeleton: sk, Sealed: sealed}
}

type testArchiveFixture struct {
	dir        string
	org        string
	userID     string
	calID      string
	calFile    string
	exportedAt time.Time
	secret     []byte
	signer     *hybridsig.PrivateKey
	pub        *hybridsig.PublicKey
	calKey     *ck.CalendarKey
}

func signTestArchive(t *testing.T, dir string, signer *hybridsig.PrivateKey, org string, exportedAt time.Time, members []string, cals []sealedexport.CommittedCalendar, chains sealedexport.CommittedOrgChains) sealedexport.Commitment {
	t.Helper()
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
	sortedMembers := append([]string(nil), members...)
	sort.Strings(sortedMembers)
	sort.Slice(cals, func(i, j int) bool { return cals[i].ID < cals[j].ID })
	c := sealedexport.Commitment{
		Format:     sealedexport.Format,
		OrgID:      org,
		ExportedAt: exportedAt.UTC().Truncate(0),
		Files:      files,
		Members:    sortedMembers,
		Calendars:  cals,
		Chains:     chains,
	}
	if err := sealedexport.SignCommitment(&c, signer); err != nil {
		t.Fatalf("SignCommitment: %v", err)
	}
	writeTestJSON(t, dir, sealedexport.CommitmentFile, c)
	return c
}

func buildTestArchiveAt(t *testing.T, exportedAt time.Time, signer *hybridsig.PrivateKey, inline []sealedexport.Object, chunks [][]sealedexport.Object) testArchiveFixture {
	t.Helper()
	const (
		org    = "default"
		userID = "usr_alice"
		calID  = "cal_alice"
	)
	if signer == nil {
		var err error
		signer, err = hybridsig.Generate()
		if err != nil {
			t.Fatal(err)
		}
	}
	exportedAt = exportedAt.UTC().Truncate(0)
	_, res, err := ck.EnrollVerified(ck.VerifiedEnrollIn{
		Org: org, Account: userID, Email: "alice@example.com",
		DeviceID: "dev-alice", ClientKind: "bridge",
		DeviceSlotID: "sd-alice", RecoverySlotID: "sr-alice",
		PersonalCalendarID: calID, DefaultTaskListID: "tasks_alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	pc := res.PersonalCalendar
	meta, err := pc.Key.SealCalendarMeta(org, "Alice", "")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	calFile := sealedexport.CalendarsDir + "/" + calID + ".json"
	writeTestJSON(t, dir, sealedexport.ManifestFile, map[string]any{
		"org_id":      org,
		"exported_at": exportedAt,
		"format":      sealedexport.Format,
		"notice":      sealedexport.Notice,
		"members":     []string{userID},
		"calendars": []map[string]any{{
			"id":     calID,
			"file":   calFile,
			"sealed": true,
		}},
	})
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
	writeTestJSON(t, dir, sealedexport.DirectoryFile, sealedexport.Directory{
		OrgID: org,
		Accounts: map[string]sealedexport.AccountChains{
			userID: {
				Bundle: [][]byte{res.Bundle.Encode()},
				Device: [][]byte{res.DeviceRecord.Encode()},
				Slot:   slotChain,
			},
		},
	})
	writeTestJSON(t, dir, sealedexport.MemberFile(userID), sealedexport.Member{
		UserID:   userID,
		Username: "alice",
		Email:    "alice@example.com",
		Slots:    slots,
		CalendarWraps: []sealedexport.Wrap{{
			ScopeID: calID, Version: 1, Sealed: pc.SelfWrapBytes, Record: pc.SelfWrapRecord.Encode(),
		}},
	})

	obj1 := makeSealedObject(t, org, pc.Key, "obj-1", "uid-1", "First event")
	obj2 := makeSealedObject(t, org, pc.Key, "obj-2", "uid-2", "Second event")
	resolve := func(src []sealedexport.Object) []sealedexport.Object {
		out := make([]sealedexport.Object, len(src))
		for i, o := range src {
			switch o.Name {
			case "$OBJ1":
				out[i] = obj1
			case "$OBJ1_RENAMED":
				cp := obj1
				cp.Name = "obj-1-copy"
				out[i] = cp
			case "$OBJ2":
				out[i] = obj2
			case "$OBJ2_SAME_NAME":
				cp := obj2
				cp.Name = obj1.Name
				out[i] = cp
			case "$OBJ1_MISMATCH_SKELETON":
				cp := obj1
				cp.Name = "obj-mismatch"
				cp.UID = "uid-declared-other"
				cp.Sealed = nil
				out[i] = cp
			default:
				out[i] = o
			}
		}
		return out
	}

	cal := sealedexport.Calendar{
		ID: calID, OwnerKind: "user", OwnerID: userID,
		SealedMetadata: meta,
		Key:            [][]byte{pc.CreateRecord.Encode()},
		Objects:        resolve(inline),
		ExportedAt:     exportedAt,
	}
	for i, ch := range chunks {
		pf := sealedexport.CalendarsDir + "/cal_alice.parts/" + strconv.Itoa(i+1) + ".json"
		writeTestJSON(t, dir, pf, sealedexport.ObjectChunk{Objects: resolve(ch)})
		cal.ObjectFiles = append(cal.ObjectFiles, pf)
	}
	writeTestJSON(t, dir, calFile, cal)

	bc := ck.VerifyBundles(org, userID, []ck.Record{res.Bundle})
	dc := ck.VerifyDeviceChain(org, userID, bc.Identities, []ck.Record{*res.DeviceRecord})
	sc := ck.VerifySlotChain(org, userID, bc.Identities, dc, slotRecs)
	ckDir := ck.Directory{userID: {Bundles: bc, Devices: dc}}
	kc := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: calID, Owner: userID, Dir: ckDir}, []ck.Record{pc.CreateRecord})

	signTestArchive(t, dir, signer, org, exportedAt, []string{userID}, []sealedexport.CommittedCalendar{{
		ID:          calID,
		File:        calFile,
		ObjectFiles: cal.ObjectFiles,
		KeyHeads:    sealedexport.FormatHeads(kc.Heads),
	}}, sealedexport.CommittedOrgChains{
		Accounts: map[string]sealedexport.CommittedAccountChains{
			userID: {
				BundleHeads: sealedexport.FormatHeads(bc.Heads),
				DeviceHeads: sealedexport.FormatHeads(dc.Heads),
				SlotHeads:   sealedexport.FormatHeads(sc.Heads),
			},
		},
	})

	return testArchiveFixture{
		dir: dir, org: org, userID: userID, calID: calID, calFile: calFile,
		exportedAt: exportedAt, secret: res.RecoverySecret, signer: signer, pub: signer.Public(), calKey: pc.Key,
	}
}

func resignFixtureCommitment(t *testing.T, dir string, signer *hybridsig.PrivateKey, mutate func(*sealedexport.Commitment)) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, sealedexport.CommitmentFile))
	if err != nil {
		t.Fatal(err)
	}
	var c sealedexport.Commitment
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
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
	c.Files = files
	if mutate != nil {
		mutate(&c)
	}
	if err := sealedexport.SignCommitment(&c, signer); err != nil {
		t.Fatalf("SignCommitment: %v", err)
	}
	writeTestJSON(t, dir, sealedexport.CommitmentFile, c)
}

func TestOpenRejectsDuplicateObjectsAcrossChunks(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	t.Run("distinct chunks succeed", func(t *testing.T) {
		fx := buildTestArchiveAt(t, now, nil, nil, [][]sealedexport.Object{
			{{Name: "$OBJ1"}},
			{{Name: "$OBJ2"}},
		})
		arch, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub})
		if err != nil || len(arch.Members) != 1 || len(arch.Members[0].Calendars) != 1 {
			t.Fatalf("open valid chunks: %+v %v", arch, err)
		}
		if arch.OrgID != fx.org || !arch.ExportedAt.Equal(fx.exportedAt) || arch.SignerKeyID != fx.pub.ID() {
			t.Fatalf("archive metadata mismatch: %+v", arch)
		}
		c := arch.Members[0].Calendars[0]
		if len(c.Problems) != 0 || c.Items != 2 {
			t.Fatalf("unexpected result: items=%d problems=%v", c.Items, c.Problems)
		}
		ics := string(c.ICS)
		if !strings.Contains(ics, "SUMMARY:First event") || !strings.Contains(ics, "SUMMARY:Second event") {
			t.Fatalf("missing opened events:\n%s", ics)
		}
	})

	t.Run("same object repeated in two differently named chunks", func(t *testing.T) {
		fx := buildTestArchiveAt(t, now, nil, nil, [][]sealedexport.Object{
			{{Name: "$OBJ1"}},
			{{Name: "$OBJ1"}},
		})
		if _, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub}); err == nil {
			t.Fatal("accepted replayed object across distinct chunks")
		}
	})

	t.Run("same object repeated with different name and same UID", func(t *testing.T) {
		fx := buildTestArchiveAt(t, now, nil, nil, [][]sealedexport.Object{
			{{Name: "$OBJ1"}},
			{{Name: "$OBJ1_RENAMED"}},
		})
		if _, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub}); err == nil {
			t.Fatal("accepted replayed object with renamed name across chunks")
		}
	})

	t.Run("same object repeated in inline and chunk", func(t *testing.T) {
		fx := buildTestArchiveAt(t, now, nil, []sealedexport.Object{{Name: "$OBJ1"}}, [][]sealedexport.Object{
			{{Name: "$OBJ1"}},
		})
		if _, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub}); err == nil {
			t.Fatal("accepted replayed object across inline and chunk")
		}
	})

	t.Run("different UIDs colliding on object name", func(t *testing.T) {
		fx := buildTestArchiveAt(t, now, nil, nil, [][]sealedexport.Object{
			{{Name: "$OBJ1"}},
			{{Name: "$OBJ2_SAME_NAME"}},
		})
		if _, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub}); err == nil {
			t.Fatal("accepted duplicate object name across chunks")
		}
	})

	t.Run("mismatched declared UID rejected before merge", func(t *testing.T) {
		fx := buildTestArchiveAt(t, now, nil, nil, [][]sealedexport.Object{
			{{Name: "$OBJ1"}},
			{{Name: "$OBJ1_MISMATCH_SKELETON"}},
		})
		arch, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub})
		if err != nil || len(arch.Members) != 1 || len(arch.Members[0].Calendars) != 1 {
			t.Fatalf("open: %+v %v", arch, err)
		}
		c := arch.Members[0].Calendars[0]
		if len(c.Problems) != 1 || !strings.Contains(c.Problems[0], "does not match declared UID") {
			t.Fatalf("expected UID mismatch problem, got %v", c.Problems)
		}
		if c.Items != 1 {
			t.Fatalf("mismatched UID object was merged (items=%d)", c.Items)
		}
	})
}

// Signed snapshot commitment, freshness, inventory completeness, ID binding, and strict malformed
// record refusal guard against replay, substitution, omission, and duplication.
func TestOpenCommitmentReplaySubstitutionOmissionDuplicationAndMalformedRecords(t *testing.T) {
	t1 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	otherSigner, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("missing or unauthorized export key refused", func(t *testing.T) {
		fx := buildTestArchiveAt(t, t2, signer, []sealedexport.Object{{Name: "$OBJ1"}}, nil)
		if _, err := Open(fx.dir, fx.secret, Options{}); err == nil {
			t.Fatal("opened archive without an authorized export public key")
		}
		if _, err := Open(fx.dir, fx.secret, Options{ExportKey: otherSigner.Public()}); err == nil {
			t.Fatal("opened archive with wrong export public key")
		}
		if err := os.Remove(filepath.Join(fx.dir, sealedexport.CommitmentFile)); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub}); err == nil {
			t.Fatal("opened archive without commitment.json")
		}
	})

	t.Run("replay of older archive and wrong org refused", func(t *testing.T) {
		oldFx := buildTestArchiveAt(t, t1, signer, []sealedexport.Object{{Name: "$OBJ1"}}, nil)
		newFx := buildTestArchiveAt(t, t2, signer, []sealedexport.Object{{Name: "$OBJ1"}, {Name: "$OBJ2"}}, nil)

		if _, err := Open(oldFx.dir, oldFx.secret, Options{ExportKey: signer.Public(), NotBefore: t2}); err == nil {
			t.Fatal("accepted replayed archive older than NotBefore")
		}
		if _, err := Open(newFx.dir, newFx.secret, Options{ExportKey: signer.Public(), ExpectedOrgID: "other-org"}); err == nil {
			t.Fatal("accepted archive for a different org")
		}
		arch, err := Open(newFx.dir, newFx.secret, Options{ExportKey: signer.Public(), ExpectedOrgID: newFx.org, NotBefore: t2})
		if err != nil {
			t.Fatalf("fresh archive failed: %v", err)
		}
		if arch.OrgID != newFx.org || !arch.ExportedAt.Equal(t2) {
			t.Fatalf("unexpected archive metadata: %+v", arch)
		}
	})

	t.Run("substitution of calendar file or mismatched manifest ID refused", func(t *testing.T) {
		oldFx := buildTestArchiveAt(t, t1, signer, []sealedexport.Object{{Name: "$OBJ1"}}, nil)
		newFx := buildTestArchiveAt(t, t2, signer, []sealedexport.Object{{Name: "$OBJ1"}, {Name: "$OBJ2"}}, nil)

		// Substitute an older calendar file into the newer archive without re-signing.
		oldCalBytes, err := os.ReadFile(filepath.Join(oldFx.dir, filepath.FromSlash(oldFx.calFile)))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(newFx.dir, filepath.FromSlash(newFx.calFile)), oldCalBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(newFx.dir, newFx.secret, Options{ExportKey: signer.Public()}); err == nil {
			t.Fatal("accepted substituted older calendar file")
		}

		// Even if re-signed, a manifest calendar ID that disagrees with the calendar file's ID is refused.
		fx := buildTestArchiveAt(t, t2, signer, []sealedexport.Object{{Name: "$OBJ1"}}, nil)
		writeTestJSON(t, fx.dir, sealedexport.ManifestFile, map[string]any{
			"org_id":      fx.org,
			"exported_at": fx.exportedAt,
			"format":      sealedexport.Format,
			"members":     []string{fx.userID},
			"calendars": []map[string]any{{
				"id":     "cal_substituted",
				"file":   fx.calFile,
				"sealed": true,
			}},
		})
		resignFixtureCommitment(t, fx.dir, signer, func(c *sealedexport.Commitment) {
			c.Calendars[0].ID = "cal_substituted"
		})
		if _, err := Open(fx.dir, fx.secret, Options{ExportKey: signer.Public()}); err == nil {
			t.Fatal("accepted calendar file whose internal ID differs from manifest/commitment ID")
		}

		// Manifest org_id and exported_at must match commitment even if re-signed.
		fxOrg := buildTestArchiveAt(t, t2, signer, []sealedexport.Object{{Name: "$OBJ1"}}, nil)
		writeTestJSON(t, fxOrg.dir, sealedexport.ManifestFile, map[string]any{
			"org_id":      "wrong-org",
			"exported_at": fxOrg.exportedAt,
			"format":      sealedexport.Format,
			"members":     []string{fxOrg.userID},
			"calendars":   []map[string]any{{"id": fxOrg.calID, "file": fxOrg.calFile, "sealed": true}},
		})
		resignFixtureCommitment(t, fxOrg.dir, signer, nil)
		if _, err := Open(fxOrg.dir, fxOrg.secret, Options{ExportKey: signer.Public()}); err == nil {
			t.Fatal("accepted manifest with mismatched org_id")
		}

		fxTime := buildTestArchiveAt(t, t2, signer, []sealedexport.Object{{Name: "$OBJ1"}}, nil)
		writeTestJSON(t, fxTime.dir, sealedexport.ManifestFile, map[string]any{
			"org_id":      fxTime.org,
			"exported_at": t1,
			"format":      sealedexport.Format,
			"members":     []string{fxTime.userID},
			"calendars":   []map[string]any{{"id": fxTime.calID, "file": fxTime.calFile, "sealed": true}},
		})
		resignFixtureCommitment(t, fxTime.dir, signer, nil)
		if _, err := Open(fxTime.dir, fxTime.secret, Options{ExportKey: signer.Public()}); err == nil {
			t.Fatal("accepted manifest with mismatched exported_at")
		}
	})

	t.Run("omission of committed file or injection of uncommitted file refused", func(t *testing.T) {
		fx := buildTestArchiveAt(t, t2, signer, nil, [][]sealedexport.Object{{{Name: "$OBJ1"}}, {{Name: "$OBJ2"}}})
		// Inject extra uncommitted file.
		extra := filepath.Join(fx.dir, sealedexport.CalendarsDir, "extra.json")
		if err := os.WriteFile(extra, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(fx.dir, fx.secret, Options{ExportKey: signer.Public()}); err == nil {
			t.Fatal("accepted archive with uncommitted extra file")
		}
		if err := os.Remove(extra); err != nil {
			t.Fatal(err)
		}
		// Inject symlink inside archive.
		sym := filepath.Join(fx.dir, "link")
		if err := os.Symlink(filepath.Join(fx.dir, sealedexport.ManifestFile), sym); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(fx.dir, fx.secret, Options{ExportKey: signer.Public()}); err == nil {
			t.Fatal("accepted archive containing a symlink")
		}
		if err := os.Remove(sym); err != nil {
			t.Fatal(err)
		}
		// Delete a committed chunk file (omission).
		chunk2 := filepath.Join(fx.dir, sealedexport.CalendarsDir, "cal_alice.parts", "2.json")
		if err := os.Remove(chunk2); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(fx.dir, fx.secret, Options{ExportKey: signer.Public()}); err == nil {
			t.Fatal("accepted archive with omitted committed chunk file")
		}
	})

	t.Run("duplication in manifest refused even when re-signed", func(t *testing.T) {
		fx := buildTestArchiveAt(t, t2, signer, []sealedexport.Object{{Name: "$OBJ1"}}, nil)
		writeTestJSON(t, fx.dir, sealedexport.ManifestFile, map[string]any{
			"org_id":      fx.org,
			"exported_at": fx.exportedAt,
			"format":      sealedexport.Format,
			"members":     []string{fx.userID, fx.userID},
			"calendars":   []map[string]any{{"id": fx.calID, "file": fx.calFile, "sealed": true}},
		})
		resignFixtureCommitment(t, fx.dir, signer, nil)
		if _, err := Open(fx.dir, fx.secret, Options{ExportKey: signer.Public()}); err == nil {
			t.Fatal("accepted duplicate member in manifest")
		}

		fx2 := buildTestArchiveAt(t, t2, signer, []sealedexport.Object{{Name: "$OBJ1"}}, nil)
		writeTestJSON(t, fx2.dir, sealedexport.ManifestFile, map[string]any{
			"org_id":      fx2.org,
			"exported_at": fx2.exportedAt,
			"format":      sealedexport.Format,
			"members":     []string{fx2.userID},
			"calendars": []map[string]any{
				{"id": fx2.calID, "file": fx2.calFile, "sealed": true},
				{"id": fx2.calID, "file": fx2.calFile, "sealed": true},
			},
		})
		resignFixtureCommitment(t, fx2.dir, signer, nil)
		if _, err := Open(fx2.dir, fx2.secret, Options{ExportKey: signer.Public()}); err == nil {
			t.Fatal("accepted duplicate calendar entry in manifest")
		}
	})

	t.Run("malformed chain and wrap records refused instead of silently dropped", func(t *testing.T) {
		badRec := []byte("not-a-valid-v2-record")
		cases := []struct {
			name   string
			mutate func(t *testing.T, fx testArchiveFixture)
		}{
			{
				name: "directory bundle record",
				mutate: func(t *testing.T, fx testArchiveFixture) {
					var d sealedexport.Directory
					b, _ := os.ReadFile(filepath.Join(fx.dir, sealedexport.DirectoryFile))
					_ = json.Unmarshal(b, &d)
					ac := d.Accounts[fx.userID]
					ac.Bundle = append(ac.Bundle, badRec)
					d.Accounts[fx.userID] = ac
					writeTestJSON(t, fx.dir, sealedexport.DirectoryFile, d)
				},
			},
			{
				name: "directory device record",
				mutate: func(t *testing.T, fx testArchiveFixture) {
					var d sealedexport.Directory
					b, _ := os.ReadFile(filepath.Join(fx.dir, sealedexport.DirectoryFile))
					_ = json.Unmarshal(b, &d)
					ac := d.Accounts[fx.userID]
					ac.Device = append(ac.Device, badRec)
					d.Accounts[fx.userID] = ac
					writeTestJSON(t, fx.dir, sealedexport.DirectoryFile, d)
				},
			},
			{
				name: "directory slot record",
				mutate: func(t *testing.T, fx testArchiveFixture) {
					var d sealedexport.Directory
					b, _ := os.ReadFile(filepath.Join(fx.dir, sealedexport.DirectoryFile))
					_ = json.Unmarshal(b, &d)
					ac := d.Accounts[fx.userID]
					ac.Slot = append(ac.Slot, badRec)
					d.Accounts[fx.userID] = ac
					writeTestJSON(t, fx.dir, sealedexport.DirectoryFile, d)
				},
			},
			{
				name: "calendar key record",
				mutate: func(t *testing.T, fx testArchiveFixture) {
					var cal sealedexport.Calendar
					b, _ := os.ReadFile(filepath.Join(fx.dir, filepath.FromSlash(fx.calFile)))
					_ = json.Unmarshal(b, &cal)
					cal.Key = append(cal.Key, badRec)
					writeTestJSON(t, fx.dir, fx.calFile, cal)
				},
			},
			{
				name: "calendar grant record",
				mutate: func(t *testing.T, fx testArchiveFixture) {
					var cal sealedexport.Calendar
					b, _ := os.ReadFile(filepath.Join(fx.dir, filepath.FromSlash(fx.calFile)))
					_ = json.Unmarshal(b, &cal)
					cal.Grant = append(cal.Grant, badRec)
					writeTestJSON(t, fx.dir, fx.calFile, cal)
				},
			},
			{
				name: "member slot account-wrap record",
				mutate: func(t *testing.T, fx testArchiveFixture) {
					var m sealedexport.Member
					b, _ := os.ReadFile(filepath.Join(fx.dir, filepath.FromSlash(sealedexport.MemberFile(fx.userID))))
					_ = json.Unmarshal(b, &m)
					m.Slots[0].AccountWrapRecord = badRec
					writeTestJSON(t, fx.dir, sealedexport.MemberFile(fx.userID), m)
				},
			},
			{
				name: "member calendar wrap record",
				mutate: func(t *testing.T, fx testArchiveFixture) {
					var m sealedexport.Member
					b, _ := os.ReadFile(filepath.Join(fx.dir, filepath.FromSlash(sealedexport.MemberFile(fx.userID))))
					_ = json.Unmarshal(b, &m)
					m.CalendarWraps = append(m.CalendarWraps, sealedexport.Wrap{ScopeID: fx.calID, Version: 1, Sealed: []byte{1}, Record: badRec})
					writeTestJSON(t, fx.dir, sealedexport.MemberFile(fx.userID), m)
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fx := buildTestArchiveAt(t, t2, signer, []sealedexport.Object{{Name: "$OBJ1"}}, nil)
				tc.mutate(t, fx)
				resignFixtureCommitment(t, fx.dir, signer, nil)
				if _, err := Open(fx.dir, fx.secret, Options{ExportKey: signer.Public()}); err == nil {
					t.Fatalf("silently dropped malformed %s instead of refusing", tc.name)
				}
			})
		}
	})
}

// Multi-file archive bomb tests: even when every individual file is well below MaxFileBytes,
// cumulative byte, file, member, calendar, chunk, object, and decoded output limits halt opening
// cleanly with ErrLimitExceeded.
func TestOpenMultiFileArchiveBomb(t *testing.T) {
	def := DefaultLimits()
	if def.MaxFileBytes <= 0 || def.MaxFileBytes > 64<<20 {
		t.Fatalf("DefaultLimits.MaxFileBytes=%d is not conservative", def.MaxFileBytes)
	}
	if def.MaxTotalBytes <= 0 || def.MaxArchiveFiles <= 0 || def.MaxMembers <= 0 ||
		def.MaxCalendars <= 0 || def.MaxChunksPerCalendar <= 0 || def.MaxTotalChunks <= 0 ||
		def.MaxObjectsPerCalendar <= 0 || def.MaxTotalObjects <= 0 || def.MaxDecodedOutputBytes <= 0 {
		t.Fatalf("DefaultLimits has unbounded field: %+v", def)
	}

	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}

	// Build a multi-chunk archive with 6 distinct chunks, each containing 2 sealed objects with ~4 KiB
	// summaries (each chunk well below 32 KiB, combined archive ~80 KiB).
	fx := buildTestArchiveAt(t, now, signer, nil, nil)
	bigText := strings.Repeat("A", 4096)
	var chunkFiles []string
	for ci := 0; ci < 6; ci++ {
		var objs []sealedexport.Object
		for oi := 0; oi < 2; oi++ {
			id := strconv.Itoa(ci*2 + oi + 1)
			objs = append(objs, makeSealedObject(t, fx.org, fx.calKey, "bomb-"+id, "uid-bomb-"+id, bigText+"-"+id))
		}
		pf := sealedexport.CalendarsDir + "/cal_alice.parts/" + strconv.Itoa(ci+1) + ".json"
		writeTestJSON(t, fx.dir, pf, sealedexport.ObjectChunk{Objects: objs})
		chunkFiles = append(chunkFiles, pf)
	}
	var cal sealedexport.Calendar
	calBytes, err := os.ReadFile(filepath.Join(fx.dir, filepath.FromSlash(fx.calFile)))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(calBytes, &cal); err != nil {
		t.Fatal(err)
	}
	cal.ObjectFiles = chunkFiles
	writeTestJSON(t, fx.dir, fx.calFile, cal)
	resignFixtureCommitment(t, fx.dir, signer, func(c *sealedexport.Commitment) {
		c.Calendars[0].ObjectFiles = chunkFiles
	})

	// Baseline succeeds under default limits.
	arch, err := Open(fx.dir, fx.secret, Options{ExportKey: signer.Public()})
	if err != nil || len(arch.Members) != 1 || arch.Members[0].Calendars[0].Items != 12 {
		t.Fatalf("baseline multi-chunk archive failed: %+v %v", arch, err)
	}

	cases := []struct {
		name   string
		limits Limits
	}{
		{
			name:   "cumulative total bytes across many small files",
			limits: Limits{MaxFileBytes: 64 << 10, MaxTotalBytes: 40 << 10},
		},
		{
			name:   "per-file limit",
			limits: Limits{MaxFileBytes: 4 << 10},
		},
		{
			name:   "archive file count",
			limits: Limits{MaxArchiveFiles: 5},
		},
		{
			name:   "chunks per calendar",
			limits: Limits{MaxChunksPerCalendar: 4},
		},
		{
			name:   "total chunks",
			limits: Limits{MaxTotalChunks: 5},
		},
		{
			name:   "objects per calendar (streaming mid-chunk)",
			limits: Limits{MaxObjectsPerCalendar: 7},
		},
		{
			name:   "total objects (streaming mid-chunk)",
			limits: Limits{MaxTotalObjects: 9},
		},
		{
			name:   "decoded output bytes",
			limits: Limits{MaxDecodedOutputBytes: 16 << 10},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Open(fx.dir, fx.secret, Options{ExportKey: signer.Public(), Limits: tc.limits})
			if !errors.Is(err, ErrLimitExceeded) {
				t.Fatalf("expected ErrLimitExceeded for %s, got: %v", tc.name, err)
			}
		})
	}

	t.Run("member count and calendar count limits", func(t *testing.T) {
		fx2 := buildTestArchiveAt(t, now, signer, []sealedexport.Object{{Name: "$OBJ1"}}, nil)
		// Add a second member file and second calendar file, then re-sign commitment so both
		// MaxMembers: 1 and MaxCalendars: 1 are exercised against a valid signed archive.
		mem2File := sealedexport.MemberFile("usr_bob")
		writeTestJSON(t, fx2.dir, mem2File, sealedexport.Member{UserID: "usr_bob", Username: "bob", Email: "bob@example.com"})
		cal2File := sealedexport.CalendarsDir + "/cal_bob.json"
		writeTestJSON(t, fx2.dir, cal2File, sealedexport.Calendar{ID: "cal_bob", OwnerKind: "user", OwnerID: "usr_bob", ExportedAt: fx2.exportedAt})
		writeTestJSON(t, fx2.dir, sealedexport.ManifestFile, map[string]any{
			"org_id":      fx2.org,
			"exported_at": fx2.exportedAt,
			"format":      sealedexport.Format,
			"members":     []string{fx2.userID, "usr_bob"},
			"calendars": []map[string]any{
				{"id": fx2.calID, "file": fx2.calFile, "sealed": true},
				{"id": "cal_bob", "file": cal2File, "sealed": true},
			},
		})
		resignFixtureCommitment(t, fx2.dir, signer, func(c *sealedexport.Commitment) {
			c.Members = []string{fx2.userID, "usr_bob"}
			sort.Strings(c.Members)
			c.Chains.Accounts["usr_bob"] = sealedexport.CommittedAccountChains{}
			c.Calendars = append(c.Calendars, sealedexport.CommittedCalendar{ID: "cal_bob", File: cal2File})
			sort.Slice(c.Calendars, func(i, j int) bool { return c.Calendars[i].ID < c.Calendars[j].ID })
		})
		if _, err := Open(fx2.dir, fx2.secret, Options{ExportKey: signer.Public(), Limits: Limits{MaxMembers: 1}}); !errors.Is(err, ErrLimitExceeded) {
			t.Fatalf("expected ErrLimitExceeded for MaxMembers=1, got %v", err)
		}
		if _, err := Open(fx2.dir, fx2.secret, Options{ExportKey: signer.Public(), Limits: Limits{MaxCalendars: 1}}); !errors.Is(err, ErrLimitExceeded) {
			t.Fatalf("expected ErrLimitExceeded for MaxCalendars=1, got %v", err)
		}
	})

	t.Run("oversized commitment.json rejected before parsing", func(t *testing.T) {
		badDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(badDir, sealedexport.CommitmentFile), bytes.Repeat([]byte(" "), 8192), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Open(badDir, fx.secret, Options{ExportKey: signer.Public(), Limits: Limits{MaxFileBytes: 4096}})
		if !errors.Is(err, ErrLimitExceeded) {
			t.Fatalf("expected ErrLimitExceeded for oversized commitment.json, got: %v", err)
		}
	})
}

// When a recovery code opens two members in one archive, calendar files, chunks, and objects are
// read and counted exactly once against archive-wide budgets (no double-counting).
// sharedCodeArchive is two members, usr_alice and usr_bob, each with a personal calendar
// (cal_alice, cal_bob, one chunk each), where Alice's recovery code opens both members.
type sharedCodeArchive struct {
	dir    string
	secret []byte
	pub    *hybridsig.PublicKey
	commit sealedexport.Commitment
}

// buildSharedCodeArchive writes and signs a sharedCodeArchive whose chunks hold the objects
// objsA and objsB make with each calendar's org and key.
func buildSharedCodeArchive(t *testing.T, objsA, objsB func(org string, key *ck.CalendarKey) []sealedexport.Object) sharedCodeArchive {
	t.Helper()
	const (
		org   = "default"
		alice = "usr_alice"
		bob   = "usr_bob"
		calA  = "cal_alice"
		calB  = "cal_bob"
	)
	now := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	_, resA, err := ck.EnrollVerified(ck.VerifiedEnrollIn{
		Org: org, Account: alice, Email: "alice@example.com",
		DeviceID: "dev-a", ClientKind: "bridge",
		DeviceSlotID: "sd-a", RecoverySlotID: "sr-a",
		PersonalCalendarID: calA, DefaultTaskListID: "tasks_a",
	})
	if err != nil {
		t.Fatal(err)
	}
	devB, resB, err := ck.EnrollVerified(ck.VerifiedEnrollIn{
		Org: org, Account: bob, Email: "bob@example.com",
		DeviceID: "dev-b", ClientKind: "bridge",
		DeviceSlotID: "sd-b", RecoverySlotID: "sr-b",
		PersonalCalendarID: calB, DefaultTaskListID: "tasks_b",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Add a second recovery slot to Bob wrapped under Alice's recovery secret so one recovery code
	// opens both Alice and Bob.
	sharedSlot, sharedWrapped, err := ck.SealSlotV2(org, bob, "sr-shared", ck.SlotRecovery, resA.RecoverySecret)
	if err != nil {
		t.Fatal(err)
	}
	prevSlotHash := resB.Slots[len(resB.Slots)-1].Descriptor.Hash()
	prevHashes, err := ck.EncodeHashes(prevSlotHash)
	if err != nil {
		t.Fatal(err)
	}
	emptyList, err := ck.EncodeHashes()
	if err != nil {
		t.Fatal(err)
	}
	sharedDesc, err := ck.NewRecord(ck.TypeSlot, org,
		[]byte(bob), []byte("sr-shared"), []byte(ck.SlotRecovery), sharedSlot.PublicKey(),
		[]byte(strconv.Itoa(len(resB.Slots)+1)), prevHashes, []byte("add"), emptyList,
	)
	if err != nil {
		t.Fatal(err)
	}
	devBRef := ck.SignerRef{Kind: ck.SignerDevice, ID: bob, Version: devB.DeviceID}
	if err := sharedDesc.Sign(devBRef, devB.DeviceSign); err != nil {
		t.Fatal(err)
	}
	awBytes, err := ck.SealAccountToSlotV2(org, bob, "sr-shared", ck.SlotRecovery, sharedSlot.PublicKey(), devB.AccountVer, devB.AccountKey)
	if err != nil {
		t.Fatal(err)
	}
	awHash := sha256.Sum256(awBytes)
	awRec, err := ck.NewRecord(ck.TypeAccountWrap, org,
		[]byte(bob), []byte("sr-shared"), sharedSlot.PublicKey(),
		[]byte(strconv.FormatUint(devB.AccountVer, 10)), awHash[:],
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := awRec.Sign(devBRef, devB.DeviceSign); err != nil {
		t.Fatal(err)
	}
	resB.Slots = append(resB.Slots, ck.EnrollSlot{
		Slot:    ck.Slot{ID: "sr-shared", Kind: string(ck.SlotRecovery), PublicKey: sharedSlot.PublicKey()},
		Wrapped: sharedWrapped, Descriptor: sharedDesc, AccountWrap: awRec, AccountWrapBytes: awBytes,
	})

	dir := t.TempDir()
	calAFile := sealedexport.CalendarsDir + "/" + calA + ".json"
	calBFile := sealedexport.CalendarsDir + "/" + calB + ".json"
	chunkA := sealedexport.CalendarsDir + "/" + calA + ".parts/0001.json"
	chunkB := sealedexport.CalendarsDir + "/" + calB + ".parts/0001.json"

	writeTestJSON(t, dir, sealedexport.ManifestFile, map[string]any{
		"org_id":      org,
		"exported_at": now,
		"format":      sealedexport.Format,
		"notice":      sealedexport.Notice,
		"members":     []string{alice, bob},
		"calendars": []map[string]any{
			{"id": calA, "file": calAFile, "sealed": true},
			{"id": calB, "file": calBFile, "sealed": true},
		},
	})

	buildMember := func(uid, uname, email, cid string, res *ck.EnrollResult) (sealedexport.AccountChains, sealedexport.Member, sealedexport.CommittedAccountChains, sealedexport.CommittedCalendar) {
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
		ac := sealedexport.AccountChains{
			Bundle: [][]byte{res.Bundle.Encode()},
			Device: [][]byte{res.DeviceRecord.Encode()},
			Slot:   slotChain,
		}
		m := sealedexport.Member{
			UserID: uid, Username: uname, Email: email, Slots: slots,
			CalendarWraps: []sealedexport.Wrap{{
				ScopeID: cid, Version: 1, Sealed: res.PersonalCalendar.SelfWrapBytes, Record: res.PersonalCalendar.SelfWrapRecord.Encode(),
			}},
		}
		bc := ck.VerifyBundles(org, uid, []ck.Record{res.Bundle})
		dc := ck.VerifyDeviceChain(org, uid, bc.Identities, []ck.Record{*res.DeviceRecord})
		sc := ck.VerifySlotChain(org, uid, bc.Identities, dc, slotRecs)
		ckDir := ck.Directory{uid: {Bundles: bc, Devices: dc}}
		kc := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: cid, Owner: uid, Dir: ckDir}, []ck.Record{res.PersonalCalendar.CreateRecord})
		heads := sealedexport.CommittedAccountChains{
			BundleHeads: sealedexport.FormatHeads(bc.Heads),
			DeviceHeads: sealedexport.FormatHeads(dc.Heads),
			SlotHeads:   sealedexport.FormatHeads(sc.Heads),
		}
		cc := sealedexport.CommittedCalendar{
			ID:       cid,
			File:     sealedexport.CalendarsDir + "/" + cid + ".json",
			KeyHeads: sealedexport.FormatHeads(kc.Heads),
		}
		return ac, m, heads, cc
	}

	acA, memA, headsA, ccA := buildMember(alice, "alice", "alice@example.com", calA, resA)
	acB, memB, headsB, ccB := buildMember(bob, "bob", "bob@example.com", calB, resB)
	ccA.ObjectFiles = []string{chunkA}
	ccB.ObjectFiles = []string{chunkB}

	writeTestJSON(t, dir, sealedexport.DirectoryFile, sealedexport.Directory{
		OrgID:    org,
		Accounts: map[string]sealedexport.AccountChains{alice: acA, bob: acB},
	})
	writeTestJSON(t, dir, sealedexport.MemberFile(alice), memA)
	writeTestJSON(t, dir, sealedexport.MemberFile(bob), memB)

	writeTestJSON(t, dir, chunkA, sealedexport.ObjectChunk{Objects: objsA(org, resA.PersonalCalendar.Key)})
	writeTestJSON(t, dir, chunkB, sealedexport.ObjectChunk{Objects: objsB(org, resB.PersonalCalendar.Key)})
	writeTestJSON(t, dir, calAFile, sealedexport.Calendar{ID: calA, OwnerKind: "user", OwnerID: alice, Key: [][]byte{resA.PersonalCalendar.CreateRecord.Encode()}, ObjectFiles: []string{chunkA}, ExportedAt: now})
	writeTestJSON(t, dir, calBFile, sealedexport.Calendar{ID: calB, OwnerKind: "user", OwnerID: bob, Key: [][]byte{resB.PersonalCalendar.CreateRecord.Encode()}, ObjectFiles: []string{chunkB}, ExportedAt: now})

	commit := signTestArchive(t, dir, signer, org, now, []string{alice, bob}, []sealedexport.CommittedCalendar{ccA, ccB}, sealedexport.CommittedOrgChains{
		Accounts: map[string]sealedexport.CommittedAccountChains{alice: headsA, bob: headsB},
	})
	return sharedCodeArchive{dir: dir, secret: resA.RecoverySecret, pub: signer.Public(), commit: commit}
}

func TestOpenSharedRecoveryCodeAcrossTwoMembersDoesNotRecountArchiveInventory(t *testing.T) {
	fx := buildSharedCodeArchive(t, func(org string, key *ck.CalendarKey) []sealedexport.Object {
		return []sealedexport.Object{makeSealedObject(t, org, key, "a1", "uid-a1", "Alice secret")}
	}, func(org string, key *ck.CalendarKey) []sealedexport.Object {
		return []sealedexport.Object{makeSealedObject(t, org, key, "b1", "uid-b1", "Bob secret")}
	})
	dir, commit := fx.dir, fx.commit

	// Compute exact total archive bytes (commitment.json + every committed file).
	fi, err := os.Stat(filepath.Join(dir, sealedexport.CommitmentFile))
	if err != nil {
		t.Fatal(err)
	}
	exactTotal := fi.Size()
	for _, f := range commit.Files {
		exactTotal += f.Size
	}

	// Set budgets to the EXACT archive totals (exactTotal bytes, 2 chunks, 2 objects): if
	// calendars/chunks/objects were double-counted across the two matched members, Open would fail.
	arch, err := Open(dir, fx.secret, Options{
		ExportKey: fx.pub,
		Limits: Limits{
			MaxTotalBytes:   exactTotal,
			MaxTotalChunks:  2,
			MaxTotalObjects: 2,
		},
	})
	if err != nil {
		t.Fatalf("expected multi-member open at exact archive budgets to succeed, got: %v", err)
	}
	if len(arch.Members) != 2 || len(arch.Members[0].Calendars) != 1 || len(arch.Members[1].Calendars) != 1 {
		t.Fatalf("unexpected multi-member result: %+v", arch.Members)
	}
	// Verify BOTH archive-wide MaxDecodedOutputBytes and per-member MaxMemberDecodedOutputBytes:
	// two members together must fit within MaxDecodedOutputBytes, and each individually must fit
	// within MaxMemberDecodedOutputBytes (with explicit MaxMemoryBytes headroom for the merge
	// working set while testing the exact decoded-output boundaries).
	icsA := int64(len(arch.Members[0].Calendars[0].ICS))
	icsB := int64(len(arch.Members[1].Calendars[0].ICS))
	totalICS := icsA + icsB
	maxMemberICS := max(icsA, icsB)
	mergeMemHeadroom := totalICS*4 + 256<<10
	if _, err := Open(dir, fx.secret, Options{
		ExportKey: fx.pub,
		Limits: Limits{
			MaxTotalBytes:               exactTotal,
			MaxTotalChunks:              2,
			MaxTotalObjects:             2,
			MaxDecodedOutputBytes:       totalICS,
			MaxMemberDecodedOutputBytes: maxMemberICS,
			MaxMemoryBytes:              mergeMemHeadroom,
		},
	}); err != nil {
		t.Fatalf("expected multi-member open at exact archive (%d) and per-member (%d) budgets to succeed, got: %v", totalICS, maxMemberICS, err)
	}
	if _, err := Open(dir, fx.secret, Options{
		ExportKey: fx.pub,
		Limits: Limits{
			MaxTotalBytes:               exactTotal,
			MaxTotalChunks:              2,
			MaxTotalObjects:             2,
			MaxDecodedOutputBytes:       totalICS - 1,
			MaxMemberDecodedOutputBytes: maxMemberICS,
			MaxMemoryBytes:              mergeMemHeadroom,
		},
	}); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded when combined members exceed archive MaxDecodedOutputBytes (%d), got: %v", totalICS-1, err)
	}
	if _, err := Open(dir, fx.secret, Options{
		ExportKey: fx.pub,
		Limits: Limits{
			MaxTotalBytes:               exactTotal,
			MaxTotalChunks:              2,
			MaxTotalObjects:             2,
			MaxDecodedOutputBytes:       totalICS,
			MaxMemberDecodedOutputBytes: maxMemberICS - 1,
			MaxMemoryBytes:              mergeMemHeadroom,
		},
	}); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded below per-member MaxMemberDecodedOutputBytes (%d), got: %v", maxMemberICS-1, err)
	}
}

// One recovery code that opens many members cannot bypass the archive-wide decoded output or
// memory budget even when every individual member stays well below the per-member cap. Streaming
// via OpenStream bounds live memory to the active calendar while still enforcing the archive-wide
// decoded output budget.
func TestOpenManyMembersExceedArchiveDecodedAndMemoryBudget(t *testing.T) {
	const numMembers = 8
	org := "org-many-budget"
	now := time.Date(2026, 12, 11, 21, 0, 0, 0, time.UTC)
	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}

	// Enroll member 0 to get a recovery secret, then enroll additional members and bind each to
	// that same recovery secret so one Open call matches all numMembers.
	var sharedSecret []byte
	var memberIDs []string
	var manifestCals []map[string]any
	dirAccounts := map[string]sealedexport.AccountChains{}
	commitAccounts := map[string]sealedexport.CommittedAccountChains{}
	var commitCals []sealedexport.CommittedCalendar

	dir := t.TempDir()
	summaryPad := strings.Repeat("Z", 96<<10)

	for i := 0; i < numMembers; i++ {
		uid := fmt.Sprintf("u%02d", i)
		cid := fmt.Sprintf("cal_%02d", i)
		dev, res, err := ck.EnrollVerified(ck.VerifiedEnrollIn{
			Org: org, Account: uid, Email: uid + "@example.com",
			DeviceID: fmt.Sprintf("dev-%02d", i), ClientKind: "bridge",
			DeviceSlotID: fmt.Sprintf("sd-%02d", i), RecoverySlotID: fmt.Sprintf("sr-%02d", i),
			PersonalCalendarID: cid, DefaultTaskListID: fmt.Sprintf("tasks_%02d", i),
		})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			sharedSecret = res.RecoverySecret
		} else {
			sharedSlot, sharedWrapped, err := ck.SealSlotV2(org, uid, "sr-shared", ck.SlotRecovery, sharedSecret)
			if err != nil {
				t.Fatal(err)
			}
			prevSlotHash := res.Slots[len(res.Slots)-1].Descriptor.Hash()
			prevHashes, err := ck.EncodeHashes(prevSlotHash)
			if err != nil {
				t.Fatal(err)
			}
			emptyList, err := ck.EncodeHashes()
			if err != nil {
				t.Fatal(err)
			}
			slotDesc, err := ck.NewRecord(ck.TypeSlot, org,
				[]byte(uid), []byte("sr-shared"), []byte(ck.SlotRecovery), sharedSlot.PublicKey(),
				[]byte(strconv.Itoa(len(res.Slots)+1)), prevHashes, []byte("add"), emptyList,
			)
			if err != nil {
				t.Fatal(err)
			}
			devRef := ck.SignerRef{Kind: ck.SignerDevice, ID: uid, Version: dev.DeviceID}
			if err := slotDesc.Sign(devRef, dev.DeviceSign); err != nil {
				t.Fatal(err)
			}
			awBytes, err := ck.SealAccountToSlotV2(org, uid, "sr-shared", ck.SlotRecovery, sharedSlot.PublicKey(), dev.AccountVer, dev.AccountKey)
			if err != nil {
				t.Fatal(err)
			}
			awHash := sha256.Sum256(awBytes)
			awRec, err := ck.NewRecord(ck.TypeAccountWrap, org,
				[]byte(uid), []byte("sr-shared"), sharedSlot.PublicKey(),
				[]byte(strconv.FormatUint(dev.AccountVer, 10)), awHash[:],
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := awRec.Sign(devRef, dev.DeviceSign); err != nil {
				t.Fatal(err)
			}
			res.Slots = append(res.Slots, ck.EnrollSlot{
				Slot:    ck.Slot{ID: "sr-shared", Kind: string(ck.SlotRecovery), PublicKey: sharedSlot.PublicKey()},
				Wrapped: sharedWrapped, Descriptor: slotDesc, AccountWrap: awRec, AccountWrapBytes: awBytes,
			})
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
		dirAccounts[uid] = sealedexport.AccountChains{
			Bundle: [][]byte{res.Bundle.Encode()},
			Device: [][]byte{res.DeviceRecord.Encode()},
			Slot:   slotChain,
		}
		bc := ck.VerifyBundles(org, uid, []ck.Record{res.Bundle})
		dc := ck.VerifyDeviceChain(org, uid, bc.Identities, []ck.Record{*res.DeviceRecord})
		sc := ck.VerifySlotChain(org, uid, bc.Identities, dc, slotRecs)
		ckDir := ck.Directory{uid: {Bundles: bc, Devices: dc}}
		kc := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: cid, Owner: uid, Dir: ckDir}, []ck.Record{res.PersonalCalendar.CreateRecord})
		commitAccounts[uid] = sealedexport.CommittedAccountChains{
			BundleHeads: sealedexport.FormatHeads(bc.Heads),
			DeviceHeads: sealedexport.FormatHeads(dc.Heads),
			SlotHeads:   sealedexport.FormatHeads(sc.Heads),
		}

		writeTestJSON(t, dir, sealedexport.MemberFile(uid), sealedexport.Member{
			UserID: uid, Username: uid, Email: uid + "@example.com", Slots: slots,
			CalendarWraps: []sealedexport.Wrap{{
				ScopeID: cid, Version: 1, Sealed: res.PersonalCalendar.SelfWrapBytes, Record: res.PersonalCalendar.SelfWrapRecord.Encode(),
			}},
		})

		calFile := sealedexport.CalendarsDir + "/" + cid + ".json"
		chunkFile := sealedexport.CalendarsDir + "/" + cid + ".parts/0001.json"
		writeTestJSON(t, dir, chunkFile, sealedexport.ObjectChunk{
			Objects: []sealedexport.Object{
				makeSealedObject(t, org, res.PersonalCalendar.Key, fmt.Sprintf("ev-%02d", i), fmt.Sprintf("uid-%02d", i), fmt.Sprintf("Member %d %s", i, summaryPad)),
			},
		})
		writeTestJSON(t, dir, calFile, sealedexport.Calendar{
			ID: cid, OwnerKind: "user", OwnerID: uid,
			Key: [][]byte{res.PersonalCalendar.CreateRecord.Encode()}, ObjectFiles: []string{chunkFile}, ExportedAt: now,
		})

		memberIDs = append(memberIDs, uid)
		manifestCals = append(manifestCals, map[string]any{"id": cid, "file": calFile, "sealed": true})
		commitCals = append(commitCals, sealedexport.CommittedCalendar{
			ID: cid, File: calFile, ObjectFiles: []string{chunkFile}, KeyHeads: sealedexport.FormatHeads(kc.Heads),
		})
	}

	writeTestJSON(t, dir, sealedexport.ManifestFile, map[string]any{
		"org_id":      org,
		"exported_at": now,
		"format":      sealedexport.Format,
		"notice":      sealedexport.Notice,
		"members":     memberIDs,
		"calendars":   manifestCals,
	})
	writeTestJSON(t, dir, sealedexport.DirectoryFile, sealedexport.Directory{
		OrgID:    org,
		Accounts: dirAccounts,
	})
	signTestArchive(t, dir, signer, org, now, memberIDs, commitCals, sealedexport.CommittedOrgChains{
		Accounts: commitAccounts,
	})

	// Baseline open with default limits measures exact per-member and total decoded sizes.
	baseline, err := Open(dir, sharedSecret, Options{ExportKey: signer.Public()})
	if err != nil {
		t.Fatalf("baseline open: %v", err)
	}
	if len(baseline.Members) != numMembers {
		t.Fatalf("matched %d members, want %d", len(baseline.Members), numMembers)
	}
	var perMemberMax, totalDecoded int64
	for _, m := range baseline.Members {
		sz := int64(len(m.Calendars[0].ICS))
		totalDecoded += sz
		if sz > perMemberMax {
			perMemberMax = sz
		}
	}

	// 1. Archive-wide decoded-output refusal: each member is ~1/8 of the total (well below the
	// generous per-member cap), yet all 8 members combined exceed MaxDecodedOutputBytes and must
	// be refused in both Open and OpenStream.
	tightArchiveCap := perMemberMax * 3
	if _, err := Open(dir, sharedSecret, Options{
		ExportKey: signer.Public(),
		Limits: Limits{
			MaxDecodedOutputBytes:       tightArchiveCap,
			MaxMemberDecodedOutputBytes: perMemberMax * 2,
			MaxMemoryBytes:              totalDecoded * 2,
		},
	}); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("Open: expected ErrLimitExceeded when %d members exceed archive cap %d (total %d), got: %v", numMembers, tightArchiveCap, totalDecoded, err)
	}
	if _, err := OpenStream(dir, sharedSecret, Options{
		ExportKey: signer.Public(),
		Limits: Limits{
			MaxDecodedOutputBytes:       tightArchiveCap,
			MaxMemberDecodedOutputBytes: perMemberMax * 2,
			MaxMemoryBytes:              totalDecoded * 2,
		},
	}, func(string, Calendar) error { return nil }); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("OpenStream: expected ErrLimitExceeded when %d members exceed archive cap %d, got: %v", numMembers, tightArchiveCap, err)
	}

	// 2. Archive-wide memory budget vs streaming: set MaxMemoryBytes to hold structural archive
	// state (directory + matched members) plus one active calendar's merge working set (bodies +
	// active parser + output), still well below all 8 calendars retained simultaneously. In-memory
	// Open must refuse because it retains all 8 ICS buffers; OpenStream must succeed because it
	// emits and releases each calendar's ICS buffer as it goes.
	streamMemCap := perMemberMax*4 + 320<<10
	if _, err := Open(dir, sharedSecret, Options{
		ExportKey: signer.Public(),
		Limits: Limits{
			MaxDecodedOutputBytes:       totalDecoded * 2,
			MaxMemberDecodedOutputBytes: perMemberMax * 2,
			MaxMemoryBytes:              streamMemCap,
		},
	}); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("Open: expected ErrLimitExceeded when retained ICS exceeds MaxMemoryBytes=%d (total %d), got: %v", streamMemCap, totalDecoded, err)
	}
	streamedCount := 0
	streamedArch, err := OpenStream(dir, sharedSecret, Options{
		ExportKey: signer.Public(),
		Limits: Limits{
			MaxDecodedOutputBytes:       totalDecoded * 2,
			MaxMemberDecodedOutputBytes: perMemberMax * 2,
			MaxMemoryBytes:              streamMemCap,
		},
	}, func(_ string, cal Calendar) error {
		if len(cal.ICS) == 0 {
			t.Errorf("streamed calendar %s had empty ICS", cal.ID)
		}
		streamedCount++
		return nil
	})
	if err != nil {
		t.Fatalf("OpenStream with per-calendar MaxMemoryBytes=%d failed: %v", streamMemCap, err)
	}
	if streamedCount != numMembers {
		t.Fatalf("streamed %d calendars, want %d", streamedCount, numMembers)
	}
	for _, m := range streamedArch.Members {
		if len(m.Calendars) != 1 || m.Calendars[0].ICS != nil {
			t.Fatalf("expected OpenStream to drop retained ICS buffer for %s, got len=%d", m.UserID, len(m.Calendars[0].ICS))
		}
	}

	// 3. Single-calendar memory cap: even OpenStream refuses if one calendar exceeds MaxMemoryBytes.
	if _, err := OpenStream(dir, sharedSecret, Options{
		ExportKey: signer.Public(),
		Limits: Limits{
			MaxDecodedOutputBytes:       totalDecoded * 2,
			MaxMemberDecodedOutputBytes: perMemberMax * 2,
			MaxMemoryBytes:              perMemberMax - 1,
		},
	}, func(string, Calendar) error { return nil }); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("OpenStream: expected ErrLimitExceeded when single calendar exceeds MaxMemoryBytes=%d, got: %v", perMemberMax-1, err)
	}
}

// Merging decrypted objects into a calendar ICS holds the retained bodies, active parser state, and
// output buffer concurrently; OpenStream must reject a calendar whose merge peak exceeds
// MaxMemoryBytes even when both the decrypted bodies alone and the final ICS alone fit under it.
func TestOpenStreamRejectsMergePeakOverMemoryLimit(t *testing.T) {
	org := "org-merge-peak"
	userID := "usr_alice"
	calID := "cal_shared"
	now := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)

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

	buildArchive := func(t *testing.T, objCount, padBytes int) string {
		t.Helper()
		dir := t.TempDir()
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

		calFile := sealedexport.CalendarsDir + "/" + calID + ".json"
		chunkFile := sealedexport.CalendarsDir + "/" + calID + ".parts/0001.json"
		pad := strings.Repeat("M", padBytes)
		objs := make([]sealedexport.Object, 0, objCount)
		for i := 0; i < objCount; i++ {
			objs = append(objs, makeSealedObject(t, org, res.PersonalCalendar.Key, fmt.Sprintf("ev-%03d", i), fmt.Sprintf("uid-%03d", i), fmt.Sprintf("Event %d %s", i, pad)))
		}
		writeTestJSON(t, dir, sealedexport.ManifestFile, map[string]any{
			"org_id":      org,
			"exported_at": now,
			"format":      sealedexport.Format,
			"notice":      sealedexport.Notice,
			"members":     []string{userID},
			"calendars":   []map[string]any{{"id": calID, "file": calFile, "sealed": true}},
		})
		writeTestJSON(t, dir, sealedexport.DirectoryFile, sealedexport.Directory{
			OrgID: org,
			Accounts: map[string]sealedexport.AccountChains{
				userID: {Bundle: [][]byte{res.Bundle.Encode()}, Device: [][]byte{res.DeviceRecord.Encode()}, Slot: slotChain},
			},
		})
		writeTestJSON(t, dir, sealedexport.MemberFile(userID), sealedexport.Member{
			UserID: userID, Username: "alice", Email: "alice@example.com", Slots: slots,
			CalendarWraps: []sealedexport.Wrap{{
				ScopeID: calID, Version: 1, Sealed: res.PersonalCalendar.SelfWrapBytes, Record: res.PersonalCalendar.SelfWrapRecord.Encode(),
			}},
		})
		writeTestJSON(t, dir, chunkFile, sealedexport.ObjectChunk{Objects: objs})
		writeTestJSON(t, dir, calFile, sealedexport.Calendar{
			ID: calID, OwnerKind: "user", OwnerID: userID,
			Key: [][]byte{res.PersonalCalendar.CreateRecord.Encode()}, ObjectFiles: []string{chunkFile}, ExportedAt: now,
		})
		signTestArchive(t, dir, signer, org, now, []string{userID}, []sealedexport.CommittedCalendar{{
			ID: calID, File: calFile, ObjectFiles: []string{chunkFile}, KeyHeads: sealedexport.FormatHeads(kc.Heads),
		}}, sealedexport.CommittedOrgChains{
			Accounts: map[string]sealedexport.CommittedAccountChains{
				userID: {
					BundleHeads: sealedexport.FormatHeads(bc.Heads),
					DeviceHeads: sealedexport.FormatHeads(dc.Heads),
					SlotHeads:   sealedexport.FormatHeads(sc.Heads),
				},
			},
		})
		return dir
	}

	for _, tc := range []struct {
		name     string
		objCount int
		padBytes int
	}{
		{name: "multi-object shared calendar merge peak", objCount: 8, padBytes: 16384},
		{name: "single large object merge peak", objCount: 1, padBytes: 65536},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := buildArchive(t, tc.objCount, tc.padBytes)
			baseline, err := Open(dir, res.RecoverySecret, Options{ExportKey: signer.Public()})
			if err != nil {
				t.Fatalf("baseline open: %v", err)
			}
			icsLen := int64(len(baseline.Members[0].Calendars[0].ICS))
			// Pick MaxMemoryBytes comfortably above structural archive state + decrypted bodies
			// alone and above the final ICS size, yet below the simultaneous bodies + parser +
			// output merge working set.
			tightMem := icsLen + int64(tc.objCount)*128 + 48<<10
			delivered := 0
			_, err = OpenStream(dir, res.RecoverySecret, Options{
				ExportKey: signer.Public(),
				Limits: Limits{
					MaxDecodedOutputBytes:       icsLen * 4,
					MaxMemberDecodedOutputBytes: icsLen * 4,
					MaxMemoryBytes:              tightMem,
				},
			}, func(string, Calendar) error {
				delivered++
				return nil
			})
			if !errors.Is(err, ErrLimitExceeded) {
				t.Fatalf("expected ErrLimitExceeded when merge working set exceeds MaxMemoryBytes=%d (icsLen=%d), got err=%v delivered=%d", tightMem, icsLen, err, delivered)
			}
			if delivered != 0 {
				t.Fatalf("expected 0 calendars delivered after merge memory limit failure, got %d", delivered)
			}

			// Positive control: a budget large enough for structural state plus the simultaneous
			// merge working set succeeds, and setting MaxDecodedOutputBytes to the exact final
			// merged ICS size (strictly smaller than the sum of unmerged per-object VCALENDAR
			// wrappers on multi-object calendars) also succeeds while icsLen-1 is refused.
			var streamedICS []byte
			if _, err := OpenStream(dir, res.RecoverySecret, Options{
				ExportKey: signer.Public(),
				Limits: Limits{
					MaxDecodedOutputBytes:       icsLen,
					MaxMemberDecodedOutputBytes: icsLen,
					MaxMemoryBytes:              icsLen*4 + 128<<10,
				},
			}, func(_ string, cal Calendar) error {
				streamedICS = append([]byte(nil), cal.ICS...)
				return nil
			}); err != nil {
				t.Fatalf("expected OpenStream at exact final icsLen=%d with adequate merge working-set budget to succeed, got: %v", icsLen, err)
			}
			if !bytes.Equal(streamedICS, baseline.Members[0].Calendars[0].ICS) {
				t.Fatalf("streamed ICS differed from baseline Open output")
			}
			if _, err := OpenStream(dir, res.RecoverySecret, Options{
				ExportKey: signer.Public(),
				Limits: Limits{
					MaxDecodedOutputBytes:       icsLen - 1,
					MaxMemberDecodedOutputBytes: icsLen,
					MaxMemoryBytes:              icsLen*4 + 128<<10,
				},
			}, func(string, Calendar) error { return nil }); !errors.Is(err, ErrLimitExceeded) {
				t.Fatalf("expected ErrLimitExceeded below final icsLen=%d, got: %v", icsLen-1, err)
			}
		})
	}
}

// Hostile iCalendar payloads sealed inside encrypted base parts (malformed parameter syntax that
// panics go-ical and multi-megabyte parameters that trigger quadratic decoding) must be contained
// as per-object problems without panicking, stalling, or preventing healthy sibling objects from
// opening.
func TestOpenExportContainsHostileICal(t *testing.T) {
	org := "org-hostile-ical"
	userID := "usr_alice"
	calID := "cal_hostile"
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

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

	makeHostileSealedObj := func(name, uid, hostileBaseICal string) sealedexport.Object {
		// Valid readable skeleton; the hostile iCalendar lives strictly inside the encrypted base
		// payload where the server cannot inspect it.
		validSkel := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:" + uid +
			"\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
		plain, err := skeleton.EncodeBase(skeleton.Base{ICal: []byte(hostileBaseICal)}, 0)
		if err != nil {
			t.Fatal(err)
		}
		part, err := res.PersonalCalendar.Key.SealV2(org, ck.PartV2{Kind: ck.PartBase, Seq: 1, Provenance: "client"}, uid, plain)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := ck.EncodePartsV2([]ck.PartV2{part})
		if err != nil {
			t.Fatal(err)
		}
		return sealedexport.Object{Name: name, UID: uid, Skeleton: validSkel, Sealed: sealed}
	}

	head := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:u\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260101T090000Z\r\n"
	tail := "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	big := strings.Repeat("a", 512<<10) // 512 KiB parameter value triggers quadratic stall in unguarded go-ical

	hostileCases := []struct {
		name string
		body string
	}{
		{"hostile-junk-after-quoted", "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nX-A;P=\"v\"x:1\r\nEND:VCALENDAR\r\n"},
		{"hostile-param-eol", "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nX-A;P=\r\nEND:VCALENDAR\r\n"},
		{"hostile-missing-end", "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\n"},
		{"hostile-long-plain", head + "X-A;P=" + big + ":v" + tail},
		{"hostile-long-folded", head + "X-A;P=" + strings.Repeat("a", 70) + strings.Repeat("\r\n "+strings.Repeat("a", 70), 8000) + ":v" + tail},
		{"hostile-long-after-colon", head + "X-A;A:=" + big + ":v" + tail},
		{"hostile-long-quoted", head + `X-A;P="` + strings.Repeat("a:", 256<<10) + `":v` + tail},
		{"hostile-long-unterminated", head + `X-A;P="` + big + tail},
	}

	objs := make([]sealedexport.Object, 0, len(hostileCases)+1)
	objs = append(objs, makeSealedObject(t, org, res.PersonalCalendar.Key, "healthy.ics", "uid-healthy", "Healthy sibling event"))
	for i, hc := range hostileCases {
		objs = append(objs, makeHostileSealedObj(hc.name, fmt.Sprintf("uid-hostile-%d", i), hc.body))
	}

	dir := t.TempDir()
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

	calFile := sealedexport.CalendarsDir + "/" + calID + ".json"
	chunkFile := sealedexport.CalendarsDir + "/" + calID + ".parts/0001.json"
	writeTestJSON(t, dir, sealedexport.ManifestFile, map[string]any{
		"org_id": org, "exported_at": now, "format": sealedexport.Format, "notice": sealedexport.Notice,
		"members":   []string{userID},
		"calendars": []map[string]any{{"id": calID, "file": calFile, "sealed": true}},
	})
	writeTestJSON(t, dir, sealedexport.DirectoryFile, sealedexport.Directory{
		OrgID: org,
		Accounts: map[string]sealedexport.AccountChains{
			userID: {Bundle: [][]byte{res.Bundle.Encode()}, Device: [][]byte{res.DeviceRecord.Encode()}, Slot: slotChain},
		},
	})
	writeTestJSON(t, dir, sealedexport.MemberFile(userID), sealedexport.Member{
		UserID: userID, Username: "alice", Email: "alice@example.com", Slots: slots,
		CalendarWraps: []sealedexport.Wrap{{
			ScopeID: calID, Version: 1, Sealed: res.PersonalCalendar.SelfWrapBytes, Record: res.PersonalCalendar.SelfWrapRecord.Encode(),
		}},
	})
	writeTestJSON(t, dir, chunkFile, sealedexport.ObjectChunk{Objects: objs})
	writeTestJSON(t, dir, calFile, sealedexport.Calendar{
		ID: calID, OwnerKind: "user", OwnerID: userID,
		Key: [][]byte{res.PersonalCalendar.CreateRecord.Encode()}, ObjectFiles: []string{chunkFile}, ExportedAt: now,
	})
	signTestArchive(t, dir, signer, org, now, []string{userID}, []sealedexport.CommittedCalendar{{
		ID: calID, File: calFile, ObjectFiles: []string{chunkFile}, KeyHeads: sealedexport.FormatHeads(kc.Heads),
	}}, sealedexport.CommittedOrgChains{
		Accounts: map[string]sealedexport.CommittedAccountChains{
			userID: {
				BundleHeads: sealedexport.FormatHeads(bc.Heads),
				DeviceHeads: sealedexport.FormatHeads(dc.Heads),
				SlotHeads:   sealedexport.FormatHeads(sc.Heads),
			},
		},
	})

	start := time.Now()
	arch, err := Open(dir, res.RecoverySecret, Options{ExportKey: signer.Public()})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Open failed on calendar with hostile sibling objects: %v", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("Open stalled on hostile iCalendar parameters: took %v", elapsed)
	}
	cal := arch.Members[0].Calendars[0]
	if cal.Items != 1 || !strings.Contains(string(cal.ICS), "SUMMARY:Healthy sibling event") {
		t.Fatalf("expected healthy sibling event to open, got items=%d ics=%q", cal.Items, string(cal.ICS))
	}
	if len(cal.Problems) != len(hostileCases) {
		t.Fatalf("expected %d hostile object problems, got %d: %v", len(hostileCases), len(cal.Problems), cal.Problems)
	}
	for _, hc := range hostileCases {
		found := false
		for _, prob := range cal.Problems {
			if strings.HasPrefix(prob, hc.name+":") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing problem entry for hostile object %q in %v", hc.name, cal.Problems)
		}
	}
}

type rotatedArchive struct {
	dir    string
	secret []byte
	pub    *hybridsig.PublicKey
}

// buildRotatedArchive is a one-member archive of a calendar whose key was replaced once, with the
// objects objs seals under the old and the current key. holdsOld says whether the member still has
// the old key.
func buildRotatedArchive(t *testing.T, holdsOld bool, objs func(org string, old, cur *ck.CalendarKey) []sealedexport.Object) rotatedArchive {
	t.Helper()
	org := "org-superseded"
	userID := "usr_alice"
	calID := "cal_rotated"
	now := time.Date(2026, 12, 12, 12, 30, 0, 0, time.UTC)

	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	dev, res, err := ck.EnrollVerified(ck.VerifiedEnrollIn{
		Org: org, Account: userID, Email: "alice@example.com",
		DeviceID: "dev-1", ClientKind: "bridge",
		DeviceSlotID: "sd-1", RecoverySlotID: "sr-1",
		PersonalCalendarID: calID, DefaultTaskListID: "tasks_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	bc := ck.VerifyBundles(org, userID, []ck.Record{res.Bundle})
	dc := ck.VerifyDeviceChain(org, userID, bc.Identities, []ck.Record{*res.DeviceRecord})
	ckDir := ck.Directory{userID: {Bundles: bc, Devices: dc}}
	kcV1 := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: calID, Owner: userID, Dir: ckDir}, []ck.Record{res.PersonalCalendar.CreateRecord})

	rot, err := ck.PlanCalendarRotate(ck.CalendarChainIn{
		Dev: dev, CalendarID: calID, Owner: userID, Chain: kcV1, Dir: ckDir,
	})
	if err != nil {
		t.Fatalf("PlanCalendarRotate: %v", err)
	}
	calRecs := []ck.Record{res.PersonalCalendar.CreateRecord, rot.Record}
	kcV2 := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: calID, Owner: userID, Dir: ckDir}, calRecs)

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
	sc := ck.VerifySlotChain(org, userID, bc.Identities, dc, slotRecs)

	var wraps []sealedexport.Wrap
	if holdsOld {
		wraps = append(wraps, sealedexport.Wrap{
			ScopeID: calID, Version: 1, Sealed: res.PersonalCalendar.SelfWrapBytes, Record: res.PersonalCalendar.SelfWrapRecord.Encode(),
		})
	}
	for _, w := range rot.Wraps {
		if w.TargetID == userID {
			wraps = append(wraps, sealedexport.Wrap{
				ScopeID: calID, Version: uint64(rot.CalendarKey.Version()), Sealed: w.Ciphertext, Record: w.Record.Encode(),
			})
		}
	}

	dir := t.TempDir()
	calFile := sealedexport.CalendarsDir + "/" + calID + ".json"
	chunkFile := sealedexport.CalendarsDir + "/" + calID + ".parts/0001.json"
	writeTestJSON(t, dir, sealedexport.ManifestFile, map[string]any{
		"org_id": org, "exported_at": now, "format": sealedexport.Format, "notice": sealedexport.Notice,
		"members":   []string{userID},
		"calendars": []map[string]any{{"id": calID, "file": calFile, "sealed": true}},
	})
	writeTestJSON(t, dir, sealedexport.DirectoryFile, sealedexport.Directory{
		OrgID: org,
		Accounts: map[string]sealedexport.AccountChains{
			userID: {Bundle: [][]byte{res.Bundle.Encode()}, Device: [][]byte{res.DeviceRecord.Encode()}, Slot: slotChain},
		},
	})
	writeTestJSON(t, dir, sealedexport.MemberFile(userID), sealedexport.Member{
		UserID: userID, Username: "alice", Email: "alice@example.com", Slots: slots, CalendarWraps: wraps,
	})
	writeTestJSON(t, dir, chunkFile, sealedexport.ObjectChunk{
		Objects: objs(org, res.PersonalCalendar.Key, rot.CalendarKey),
	})
	writeTestJSON(t, dir, calFile, sealedexport.Calendar{
		ID: calID, OwnerKind: "user", OwnerID: userID,
		Key: [][]byte{res.PersonalCalendar.CreateRecord.Encode(), rot.Record.Encode()}, ObjectFiles: []string{chunkFile}, ExportedAt: now,
	})
	signTestArchive(t, dir, signer, org, now, []string{userID}, []sealedexport.CommittedCalendar{{
		ID: calID, File: calFile, ObjectFiles: []string{chunkFile}, KeyHeads: sealedexport.FormatHeads(kcV2.Heads),
	}}, sealedexport.CommittedOrgChains{
		Accounts: map[string]sealedexport.CommittedAccountChains{
			userID: {
				BundleHeads: sealedexport.FormatHeads(bc.Heads),
				DeviceHeads: sealedexport.FormatHeads(dc.Heads),
				SlotHeads:   sealedexport.FormatHeads(sc.Heads),
			},
		},
	})

	return rotatedArchive{dir: dir, secret: res.RecoverySecret, pub: signer.Public()}
}

func staleAndCurrent(t *testing.T) func(org string, old, cur *ck.CalendarKey) []sealedexport.Object {
	return func(org string, old, cur *ck.CalendarKey) []sealedexport.Object {
		return []sealedexport.Object{
			makeSealedObject(t, org, old, "obj-stale-v1", "uid-v1", "Before the key change"),
			makeSealedObject(t, org, cur, "obj-current-v2", "uid-v2", "After the key change"),
		}
	}
}

// An offline archive can't show when a part under a replaced calendar key was written, so what is
// sealed that way opens apart from the calendar's own file: neither mixed in nor lost.
func TestOpenKeepsSupersededCalendarKeyPartApart(t *testing.T) {
	fx := buildRotatedArchive(t, true, staleAndCurrent(t))
	arch, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cal := arch.Members[0].Calendars[0]
	if cal.Items != 1 || strings.Contains(string(cal.ICS), "Before the key change") || !strings.Contains(string(cal.ICS), "SUMMARY:After the key change") {
		t.Fatalf("calendar file: %d items\n%s", cal.Items, cal.ICS)
	}
	if cal.Older == nil || cal.Older.Items != 1 || !strings.Contains(string(cal.Older.ICS), "SUMMARY:Before the key change") || strings.Contains(string(cal.Older.ICS), "After the key change") {
		t.Fatalf("older content: %+v", cal.Older)
	}
	if cal.Missing != 0 || len(cal.Problems) != 0 {
		t.Fatalf("missing %d, problems %q", cal.Missing, cal.Problems)
	}
}

// Content under a key version the member doesn't hold is missing, and is named with that version.
func TestOpenNamesTheKeyVersionThatIsNotHeld(t *testing.T) {
	fx := buildRotatedArchive(t, false, staleAndCurrent(t))
	arch, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cal := arch.Members[0].Calendars[0]
	if cal.Items != 1 || cal.Older != nil || cal.Missing != 1 || len(cal.Problems) != 1 ||
		!strings.HasPrefix(cal.Problems[0], "obj-stale-v1: ") || !strings.Contains(cal.Problems[0], "key version 1") {
		t.Fatalf("items %d, older %+v, missing %d, problems %q", cal.Items, cal.Older, cal.Missing, cal.Problems)
	}
}

// One part under a replaced key is enough to set an object apart, whichever part it is.
func TestOpenSetsMixedKeyObjectsApart(t *testing.T) {
	fx := buildRotatedArchive(t, true, func(org string, old, cur *ck.CalendarKey) []sealedexport.Object {
		mixed := func(name, uid string, base, patch *ck.CalendarKey) sealedexport.Object {
			o := makeSealedObject(t, org, base, name, uid, "First title")
			parts, err := ck.DecodePartsV2(o.Sealed)
			if err != nil {
				t.Fatal(err)
			}
			plain, err := skeleton.EncodePatchV2([]skeleton.Op{{Op: "set", Component: "VEVENT", Property: "SUMMARY", Values: []skeleton.PropValue{{Value: "Changed " + name}}}})
			if err != nil {
				t.Fatal(err)
			}
			p, err := patch.SealV2(org, ck.PartV2{Kind: ck.PartPatch, Seq: 2, Provenance: "client", Label: "set SUMMARY VEVENT"}, uid, plain)
			if err != nil {
				t.Fatal(err)
			}
			if o.Sealed, err = ck.EncodePartsV2(append(parts, p)); err != nil {
				t.Fatal(err)
			}
			return o
		}
		return []sealedexport.Object{
			mixed("old-base", "uid-1", old, cur),
			mixed("old-patch", "uid-2", cur, old),
			mixed("all-new", "uid-3", cur, cur),
		}
	})
	arch, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cal := arch.Members[0].Calendars[0]
	if cal.Items != 1 || !strings.Contains(string(cal.ICS), "Changed all-new") || cal.Missing != 0 {
		t.Fatalf("items %d, problems %q\n%s", cal.Items, cal.Problems, cal.ICS)
	}
	if cal.Older == nil || cal.Older.Items != 2 || !strings.Contains(string(cal.Older.ICS), "Changed old-base") || !strings.Contains(string(cal.Older.ICS), "Changed old-patch") {
		t.Fatalf("older content: %+v", cal.Older)
	}
}

// An object under a replaced key that only a person can import says so in its note.
func TestOpenMarksHandImportsUnderAnEarlierKey(t *testing.T) {
	fx := buildRotatedArchive(t, true, func(org string, old, cur *ck.CalendarKey) []sealedexport.Object {
		long := func(name, uid string, key *ck.CalendarKey) sealedexport.Object {
			o := makeSealedObject(t, org, key, name, uid, "Long")
			o.Skeleton = bytes.Replace(o.Skeleton, []byte("DTSTART:"), []byte("DTSTART;X-LONG="+strings.Repeat("a", calendar.MaxParamValue+1)+":"), 1)
			return o
		}
		return []sealedexport.Object{long("cur-long", "uid-1", cur), long("old-long", "uid-2", old)}
	})
	arch, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	hand := arch.Members[0].Calendars[0].HandImports
	const note = "sealed under an earlier version of the calendar's key"
	if len(hand) != 2 || strings.Contains(hand[0].Note, note) || !strings.Contains(hand[1].Note, note) {
		t.Fatalf("hand imports %+v", hand)
	}
}

// The time zone limit counts each file by itself: over it, the older content is reported with the
// value that opens it and the calendar's own file is still recovered.
func TestOpenTimezoneLimitOnOlderContentKeepsTheCalendar(t *testing.T) {
	fx := buildRotatedArchive(t, true, func(org string, old, cur *ck.CalendarKey) []sealedexport.Object {
		return []sealedexport.Object{
			makeSealedObject(t, org, cur, "obj-current-v2", "uid-v2", "After the key change"),
			makeTZObject(t, org, old, 1, "ONE"), makeTZObject(t, org, old, 2, "TWO"), makeTZObject(t, org, old, 3, "THREE"),
		}
	})
	arch, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub, Limits: Limits{MaxTimezones: 2}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	m := arch.Members[0]
	if len(m.Calendars) != 1 || m.Calendars[0].Items != 1 || m.Calendars[0].Older != nil {
		t.Fatalf("calendars %+v", m.Calendars)
	}
	if len(m.NotRecovered) != 1 || !strings.Contains(m.NotRecovered[0], "content under an earlier key") || !strings.Contains(m.NotRecovered[0], "-max-timezones 3") {
		t.Fatalf("not recovered %q", m.NotRecovered)
	}
	arch, err = Open(fx.dir, fx.secret, Options{ExportKey: fx.pub, Limits: Limits{MaxTimezones: 3}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if o := arch.Members[0].Calendars[0].Older; o == nil || o.Items != 3 || len(arch.Members[0].NotRecovered) != 0 {
		t.Fatalf("older %+v, not recovered %q", o, arch.Members[0].NotRecovered)
	}
}

// The other way round: when the calendar's own part is over the limit, the older content is still
// recovered and the calendar is marked as not merged.
func TestOpenTimezoneLimitOnTheCalendarKeepsOlderContent(t *testing.T) {
	fx := buildRotatedArchive(t, true, func(org string, old, cur *ck.CalendarKey) []sealedexport.Object {
		return []sealedexport.Object{
			makeSealedObject(t, org, old, "obj-old-v1", "uid-v1", "Before the key change"),
			makeTZObject(t, org, cur, 1, "ONE"), makeTZObject(t, org, cur, 2, "TWO"), makeTZObject(t, org, cur, 3, "THREE"),
		}
	})
	arch, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub, Limits: Limits{MaxTimezones: 2}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	m := arch.Members[0]
	if len(m.Calendars) != 1 || !m.Calendars[0].NotMerged || m.Calendars[0].Items != 0 || len(m.Calendars[0].ICS) != 0 {
		t.Fatalf("calendars %+v", m.Calendars)
	}
	if o := m.Calendars[0].Older; o == nil || o.Items != 1 || !strings.Contains(string(o.ICS), "Before the key change") {
		t.Fatalf("older %+v", o)
	}
	if len(m.NotRecovered) != 1 || strings.Contains(m.NotRecovered[0], "earlier key") || !strings.Contains(m.NotRecovered[0], "-max-timezones 3") {
		t.Fatalf("not recovered %q", m.NotRecovered)
	}
	arch, err = Open(fx.dir, fx.secret, Options{ExportKey: fx.pub, Limits: Limits{MaxTimezones: 3}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if c := arch.Members[0].Calendars[0]; c.NotMerged || c.Items != 3 || c.Older == nil || len(arch.Members[0].NotRecovered) != 0 {
		t.Fatalf("calendar %+v, not recovered %q", c, arch.Members[0].NotRecovered)
	}
}

// Streaming commitment decoding must reject an unauthenticated commitment.json whose collection
// counts exceed limits (or whose entries exceed the commitment memory budget) with ErrLimitExceeded
// without allocating memory proportional to the whole file.
func TestOpenCommitmentStreamRejectsOversizedEntryCountInMemoryLimitedSubprocess(t *testing.T) {
	dir := t.TempDir()
	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	pubPath := filepath.Join(t.TempDir(), "export.pub")
	if err := os.WriteFile(pubPath, sealedexport.EncodePublicKey(signer.Public()), 0o600); err != nil {
		t.Fatal(err)
	}

	// Build a ~12 MiB (well below 64 MiB MaxFileBytes) unauthenticated commitment.json containing
	// 4,000,000 empty objects in "files", far above DefaultLimits().MaxArchiveFiles (10,000).
	commitPath := filepath.Join(dir, sealedexport.CommitmentFile)
	f, err := os.OpenFile(commitPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"format":"kycalendar-sealed-export/1","org_id":"org-bomb","files":[`); err != nil {
		f.Close()
		t.Fatal(err)
	}
	chunk := strings.Repeat("{},", 10000)
	for i := 0; i < 400; i++ {
		if _, err := f.WriteString(chunk); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if _, err := f.WriteString(`{}]}`); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// Run inside a memory-limited subprocess (GOMEMLIMIT=48MiB) and verify normal ErrLimitExceeded
	// with low heap usage rather than OOM or huge slice materialization.
	cmd := exec.Command(os.Args[0], "-test.run=^TestOpenCommitmentStreamMemoryLimitHelper$")
	cmd.Env = append(os.Environ(),
		"KY_COMMIT_SUBPROC_DIR="+dir,
		"KY_COMMIT_SUBPROC_PUB="+pubPath,
		"GOMEMLIMIT=48MiB",
		"GOGC=20",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("memory-limited subprocess failed: %v\n%s", err, out)
	}
}

func TestOpenCommitmentStreamMemoryLimitHelper(t *testing.T) {
	dir := os.Getenv("KY_COMMIT_SUBPROC_DIR")
	pubPath := os.Getenv("KY_COMMIT_SUBPROC_PUB")
	if dir == "" || pubPath == "" {
		t.Skip("helper subprocess test")
	}
	debug.SetMemoryLimit(48 << 20)
	pub, err := sealedexport.LoadPublicKey(pubPath)
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err = Open(dir, make([]byte, 32), Options{ExportKey: pub})
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded for oversized unauthenticated commitment files array, got: %v", err)
	}
	allocDelta := after.TotalAlloc - before.TotalAlloc
	if allocDelta > 32<<20 {
		t.Fatalf("commitment decoding allocated %d bytes (>32 MiB) before rejecting", allocDelta)
	}
}

// Calendar metadata sealed under a replaced calendar key version is not the calendar's name: it is
// given apart, and current-key content still opens cleanly.
func TestOpenKeepsSupersededCalendarMetadataApart(t *testing.T) {
	org := "org_superseded_meta"
	userID := "usr_alice"
	calID := "cal_alice"
	now := time.Date(2026, 12, 12, 6, 0, 0, 0, time.UTC)

	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	dev, res, err := ck.EnrollVerified(ck.VerifiedEnrollIn{
		Org: org, Account: userID, Email: "alice@example.com",
		DeviceID: "dev-1", ClientKind: "bridge",
		DeviceSlotID: "sd-1", RecoverySlotID: "sr-1",
		PersonalCalendarID: calID, DefaultTaskListID: "tasks_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	bc := ck.VerifyBundles(org, userID, []ck.Record{res.Bundle})
	dc := ck.VerifyDeviceChain(org, userID, bc.Identities, []ck.Record{*res.DeviceRecord})
	ckDir := ck.Directory{userID: {Bundles: bc, Devices: dc}}
	kcV1 := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: calID, Owner: userID, Dir: ckDir}, []ck.Record{res.PersonalCalendar.CreateRecord})

	rot, err := ck.PlanCalendarRotate(ck.CalendarChainIn{
		Dev: dev, CalendarID: calID, Owner: userID, Chain: kcV1, Dir: ckDir,
	})
	if err != nil {
		t.Fatalf("PlanCalendarRotate: %v", err)
	}
	kcV2 := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: calID, Owner: userID, Dir: ckDir}, []ck.Record{res.PersonalCalendar.CreateRecord, rot.Record})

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
	sc := ck.VerifySlotChain(org, userID, bc.Identities, dc, slotRecs)

	wraps := []sealedexport.Wrap{{
		ScopeID: calID, Version: 1, Sealed: res.PersonalCalendar.SelfWrapBytes, Record: res.PersonalCalendar.SelfWrapRecord.Encode(),
	}}
	for _, w := range rot.Wraps {
		if w.TargetID == userID {
			wraps = append(wraps, sealedexport.Wrap{
				ScopeID: calID, Version: uint64(rot.CalendarKey.Version()), Sealed: w.Ciphertext, Record: w.Record.Encode(),
			})
		}
	}

	v1Meta, err := res.PersonalCalendar.Key.SealCalendarMeta(org, "Rolled-Back Name", "Rolled-Back Description")
	if err != nil {
		t.Fatal(err)
	}
	v2Meta, err := rot.CalendarKey.SealCalendarMeta(org, "Current v2 Name", "Current v2 Description")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	calFile := sealedexport.CalendarsDir + "/" + calID + ".json"
	chunkFile := sealedexport.CalendarsDir + "/" + calID + ".parts/0001.json"
	writeTestJSON(t, dir, sealedexport.ManifestFile, map[string]any{
		"org_id": org, "exported_at": now, "format": sealedexport.Format, "notice": sealedexport.Notice,
		"members":   []string{userID},
		"calendars": []map[string]any{{"id": calID, "file": calFile, "sealed": true}},
	})
	writeTestJSON(t, dir, sealedexport.DirectoryFile, sealedexport.Directory{
		OrgID: org,
		Accounts: map[string]sealedexport.AccountChains{
			userID: {Bundle: [][]byte{res.Bundle.Encode()}, Device: [][]byte{res.DeviceRecord.Encode()}, Slot: slotChain},
		},
	})
	writeTestJSON(t, dir, sealedexport.MemberFile(userID), sealedexport.Member{
		UserID: userID, Username: "alice", Email: "alice@example.com", Slots: slots, CalendarWraps: wraps,
	})
	writeTestJSON(t, dir, chunkFile, sealedexport.ObjectChunk{
		Objects: []sealedexport.Object{
			makeSealedObject(t, org, rot.CalendarKey, "obj-current-v2", "uid-v2", "Current post-rotation secret"),
		},
	})
	chains := sealedexport.CommittedOrgChains{
		Accounts: map[string]sealedexport.CommittedAccountChains{
			userID: {
				BundleHeads: sealedexport.FormatHeads(bc.Heads),
				DeviceHeads: sealedexport.FormatHeads(dc.Heads),
				SlotHeads:   sealedexport.FormatHeads(sc.Heads),
			},
		},
	}
	committedCals := []sealedexport.CommittedCalendar{{
		ID: calID, File: calFile, ObjectFiles: []string{chunkFile}, KeyHeads: sealedexport.FormatHeads(kcV2.Heads),
	}}

	// Case 1: v1 SealedMetadata under verified v2 calendar key chain is given apart.
	writeTestJSON(t, dir, calFile, sealedexport.Calendar{
		ID: calID, OwnerKind: "user", OwnerID: userID, SealedMetadata: v1Meta,
		Key: [][]byte{res.PersonalCalendar.CreateRecord.Encode(), rot.Record.Encode()}, ObjectFiles: []string{chunkFile}, ExportedAt: now,
	})
	signTestArchive(t, dir, signer, org, now, []string{userID}, committedCals, chains)

	arch, err := Open(dir, res.RecoverySecret, Options{ExportKey: signer.Public()})
	if err != nil {
		t.Fatalf("Open(superseded metadata): %v", err)
	}
	if len(arch.Members) != 1 || len(arch.Members[0].Calendars) != 1 {
		t.Fatalf("unexpected opened archive shape: %+v", arch)
	}
	cal := arch.Members[0].Calendars[0]
	if cal.Name != "" || cal.Description != "" {
		t.Fatalf("superseded v1 metadata became the calendar's name: name=%q desc=%q", cal.Name, cal.Description)
	}
	if cal.Items != 1 || !strings.Contains(string(cal.ICS), "Current post-rotation secret") {
		t.Fatalf("current v2 event did not open cleanly: items=%d ics=%s", cal.Items, cal.ICS)
	}
	if o := cal.Older; o == nil || o.Name != "Rolled-Back Name" || o.Description != "Rolled-Back Description" || o.ICS != nil || cal.Missing != 0 {
		t.Fatalf("older %+v, missing %d, problems %q", o, cal.Missing, cal.Problems)
	}

	// Case 2: fresh v2 SealedMetadata under the same v2 calendar chain opens cleanly.
	writeTestJSON(t, dir, calFile, sealedexport.Calendar{
		ID: calID, OwnerKind: "user", OwnerID: userID, SealedMetadata: v2Meta,
		Key: [][]byte{res.PersonalCalendar.CreateRecord.Encode(), rot.Record.Encode()}, ObjectFiles: []string{chunkFile}, ExportedAt: now,
	})
	signTestArchive(t, dir, signer, org, now, []string{userID}, committedCals, chains)

	arch2, err := Open(dir, res.RecoverySecret, Options{ExportKey: signer.Public()})
	if err != nil {
		t.Fatalf("Open(current v2 metadata): %v", err)
	}
	cal2 := arch2.Members[0].Calendars[0]
	if cal2.Name != "Current v2 Name" || cal2.Description != "Current v2 Description" || cal2.Older != nil || len(cal2.Problems) != 0 {
		t.Fatalf("current v2 metadata did not open cleanly: name=%q desc=%q problems=%v", cal2.Name, cal2.Description, cal2.Problems)
	}
}

// Merging many calendar objects with distinct VTIMEZONE definitions sharing one TZID must run in
// linear time (not quadratic scanning) and fail with ErrLimitExceeded once total distinct timezone
// variants exceed the cap.
// makeTZObject seals an event that uses its own VTIMEZONE variant of the shared TZID Custom/Shared.
func makeTZObject(t *testing.T, org string, key *ck.CalendarKey, idx int, tzName string) sealedexport.Object {
	t.Helper()
	uid := fmt.Sprintf("uid-tz-%04d", idx)
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\n" +
		"BEGIN:VTIMEZONE\r\nTZID:Custom/Shared\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0000\r\nTZOFFSETTO:+0000\r\nTZNAME:" + tzName + "\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
		"BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Custom/Shared:20261210T090000\r\nDTEND;TZID=Custom/Shared:20261210T100000\r\nSUMMARY:TZ event " + strconv.Itoa(idx) + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	sk, base, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := skeleton.EncodeBase(base, 0)
	if err != nil {
		t.Fatal(err)
	}
	part, err := key.SealV2(org, ck.PartV2{Kind: ck.PartBase, Seq: 1, Provenance: "client"}, uid, pb)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := ck.EncodePartsV2([]ck.PartV2{part})
	if err != nil {
		t.Fatal(err)
	}
	return sealedexport.Object{Name: fmt.Sprintf("obj-%04d", idx), UID: uid, Skeleton: sk, Sealed: sealed}
}

// A sealed object whose opened content carries a parameter value over calendar.MaxParamValue
// (which our clients refuse to seal) cannot be merged; the calendar is kept, marked partly
// recovered, the report names the object and why, and its text is kept byte for byte to import
// by hand.
func TestOpenReportsObjectWithOverlongParameter(t *testing.T) {
	var sealedICal []byte
	fx := buildSharedCodeArchive(t, func(org string, key *ck.CalendarKey) []sealedexport.Object {
		raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:uid-long\r\nDTSTAMP:20261201T000000Z\r\n" +
			"DTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\nSUMMARY:Long\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		sk, base, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
		if err != nil {
			t.Fatal(err)
		}
		long := strings.Repeat("a", calendar.MaxParamValue+1)
		base.ICal = bytes.Replace(base.ICal, []byte("SUMMARY:Long"), []byte("SUMMARY;ALTREP=\"https://x.test/"+long+"\":Long"), 1)
		if !bytes.Contains(base.ICal, []byte(long)) {
			t.Fatalf("the sealed content carries no SUMMARY to lengthen:\n%s", base.ICal)
		}
		sealedICal = base.ICal
		plain, err := skeleton.EncodeBase(base, 0)
		if err != nil {
			t.Fatal(err)
		}
		part, err := key.SealV2(org, ck.PartV2{Kind: ck.PartBase, Seq: 1, Provenance: "client"}, "uid-long", plain)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := ck.EncodePartsV2([]ck.PartV2{part})
		if err != nil {
			t.Fatal(err)
		}
		return []sealedexport.Object{
			makeSealedObject(t, org, key, "a-good", "uid-good", "Kept"),
			{Name: "a-long", UID: "uid-long", Skeleton: sk, Sealed: sealed},
		}
	}, func(org string, key *ck.CalendarKey) []sealedexport.Object {
		return []sealedexport.Object{makeSealedObject(t, org, key, "b1", "uid-b1", "Bob event")}
	})
	arch, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub})
	if err != nil {
		t.Fatal(err)
	}
	alice := arch.Members[0]
	if len(alice.Calendars) != 1 {
		t.Fatalf("alice: calendars %+v, not recovered %q", alice.Calendars, alice.NotRecovered)
	}
	c := alice.Calendars[0]
	if c.Items != 1 || c.Missing != 1 || !strings.Contains(string(c.ICS), "Kept") ||
		len(c.Problems) != 1 || !strings.HasPrefix(c.Problems[0], "a-long: ") || !strings.Contains(c.Problems[0], "parameter value too long; kept to import by hand") {
		t.Fatalf("items %d, missing %d, problems %q", c.Items, c.Missing, c.Problems)
	}
	// The object is kept byte for byte, to import by hand.
	if len(c.HandImports) != 1 || c.HandImports[0].Name != "a-long" || !bytes.Equal(c.HandImports[0].ICal, sealedICal) ||
		!strings.Contains(c.HandImports[0].Note, "as last sealed in full") {
		t.Fatalf("hand imports %+v", c.HandImports)
	}
}

// A calendar over the time zone variant limit is not recovered, and says so, while a calendar
// after it in the same archive still opens: the limit never aborts the whole archive.
func TestOpenTimezoneLimitFailsOnlyThatCalendar(t *testing.T) {
	fx := buildSharedCodeArchive(t, func(org string, key *ck.CalendarKey) []sealedexport.Object {
		objs := make([]sealedexport.Object, 1030)
		for i := range objs {
			objs[i] = makeTZObject(t, org, key, i, fmt.Sprintf("BOMB%04d", i))
		}
		return objs
	}, func(org string, key *ck.CalendarKey) []sealedexport.Object {
		return []sealedexport.Object{makeSealedObject(t, org, key, "b1", "uid-b1", "Bob event")}
	})
	var streamed []string
	arch, err := OpenStream(fx.dir, fx.secret, Options{ExportKey: fx.pub}, func(userID string, c Calendar) error {
		streamed = append(streamed, userID+"/"+c.ID)
		return nil
	})
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	if len(arch.Members) != 2 {
		t.Fatalf("members = %+v", arch.Members)
	}
	alice, bob := arch.Members[0], arch.Members[1]
	if len(alice.Calendars) != 0 || len(alice.NotRecovered) != 1 || !strings.HasPrefix(alice.NotRecovered[0], "cal_alice: ") ||
		!strings.Contains(alice.NotRecovered[0], "time zone") {
		t.Fatalf("alice: calendars %+v, not recovered %q", alice.Calendars, alice.NotRecovered)
	}
	if len(bob.Calendars) != 1 || bob.Calendars[0].ID != "cal_bob" || bob.Calendars[0].Items != 1 || len(bob.NotRecovered) != 0 {
		t.Fatalf("bob: calendars %+v, not recovered %q", bob.Calendars, bob.NotRecovered)
	}
	if strings.Join(streamed, ",") != "usr_bob/cal_bob" {
		t.Fatalf("streamed %q, want only usr_bob/cal_bob", streamed)
	}
}

func TestOpenExportBoundsTimezoneVariants(t *testing.T) {
	org := "org_tz_variants"
	userID := "usr_alice"
	calID := "cal_alice"
	now := time.Date(2026, 12, 12, 6, 0, 0, 0, time.UTC)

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
	bc := ck.VerifyBundles(org, userID, []ck.Record{res.Bundle})
	dc := ck.VerifyDeviceChain(org, userID, bc.Identities, []ck.Record{*res.DeviceRecord})
	ckDir := ck.Directory{userID: {Bundles: bc, Devices: dc}}
	kc := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: calID, Owner: userID, Dir: ckDir}, []ck.Record{res.PersonalCalendar.CreateRecord})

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
	sc := ck.VerifySlotChain(org, userID, bc.Identities, dc, slotRecs)

	makeTZObj := func(idx int, tzName string) sealedexport.Object {
		return makeTZObject(t, org, res.PersonalCalendar.Key, idx, tzName)
	}

	writeArchive := func(t *testing.T, objs []sealedexport.Object) string {
		t.Helper()
		dir := t.TempDir()
		calFile := sealedexport.CalendarsDir + "/" + calID + ".json"
		chunkFile := sealedexport.CalendarsDir + "/" + calID + ".parts/0001.json"
		writeTestJSON(t, dir, sealedexport.ManifestFile, map[string]any{
			"org_id": org, "exported_at": now, "format": sealedexport.Format, "notice": sealedexport.Notice,
			"members":   []string{userID},
			"calendars": []map[string]any{{"id": calID, "file": calFile, "sealed": true}},
		})
		writeTestJSON(t, dir, sealedexport.DirectoryFile, sealedexport.Directory{
			OrgID: org,
			Accounts: map[string]sealedexport.AccountChains{
				userID: {Bundle: [][]byte{res.Bundle.Encode()}, Device: [][]byte{res.DeviceRecord.Encode()}, Slot: slotChain},
			},
		})
		writeTestJSON(t, dir, sealedexport.MemberFile(userID), sealedexport.Member{
			UserID: userID, Username: "alice", Email: "alice@example.com", Slots: slots,
			CalendarWraps: []sealedexport.Wrap{{
				ScopeID: calID, Version: 1, Sealed: res.PersonalCalendar.SelfWrapBytes, Record: res.PersonalCalendar.SelfWrapRecord.Encode(),
			}},
		})
		writeTestJSON(t, dir, chunkFile, sealedexport.ObjectChunk{Objects: objs})
		writeTestJSON(t, dir, calFile, sealedexport.Calendar{
			ID: calID, OwnerKind: "user", OwnerID: userID,
			Key: [][]byte{res.PersonalCalendar.CreateRecord.Encode()}, ObjectFiles: []string{chunkFile}, ExportedAt: now,
		})
		signTestArchive(t, dir, signer, org, now, []string{userID}, []sealedexport.CommittedCalendar{{
			ID: calID, File: calFile, ObjectFiles: []string{chunkFile}, KeyHeads: sealedexport.FormatHeads(kc.Heads),
		}}, sealedexport.CommittedOrgChains{
			Accounts: map[string]sealedexport.CommittedAccountChains{
				userID: {
					BundleHeads: sealedexport.FormatHeads(bc.Heads),
					DeviceHeads: sealedexport.FormatHeads(dc.Heads),
					SlotHeads:   sealedexport.FormatHeads(sc.Heads),
				},
			},
		})
		return dir
	}

	// Subcase 1: within-cap distinct variants + duplicates deduplicate cleanly and rename in O(1).
	okObjs := make([]sealedexport.Object, 0, 12)
	for i := 0; i < 6; i++ {
		okObjs = append(okObjs, makeTZObj(i, fmt.Sprintf("V%d", i)))
	}
	for i := 0; i < 6; i++ {
		okObjs = append(okObjs, makeTZObj(6+i, fmt.Sprintf("V%d", i))) // exact duplicate of V0..V5
	}
	okDir := writeArchive(t, okObjs)
	arch, err := Open(okDir, res.RecoverySecret, Options{ExportKey: signer.Public()})
	if err != nil {
		t.Fatalf("Open(within-cap variants): %v", err)
	}
	cal := arch.Members[0].Calendars[0]
	if cal.Items != 12 || len(cal.Problems) != 0 {
		t.Fatalf("within-cap variants items=%d problems=%v", cal.Items, cal.Problems)
	}
	if got := strings.Count(string(cal.ICS), "BEGIN:VTIMEZONE"); got != 6 {
		t.Fatalf("expected 6 deduplicated VTIMEZONEs, got %d", got)
	}
	if !strings.Contains(string(cal.ICS), "DTSTART;TZID=\"Custom/Shared (6)\"") && !strings.Contains(string(cal.ICS), "DTSTART;TZID=Custom/Shared (6)") {
		t.Fatalf("expected renamed TZID Custom/Shared (6) in merged ICS:\n%s", cal.ICS)
	}

	// Subcase 2: exceeding DefaultMaxTimezones (1024) distinct variants sharing one TZID must fail
	// that calendar promptly, reported as not recovered.
	bombObjs := make([]sealedexport.Object, 1030)
	for i := range bombObjs {
		bombObjs[i] = makeTZObj(i, fmt.Sprintf("BOMB%04d", i))
	}
	bombDir := writeArchive(t, bombObjs)
	start := time.Now()
	bomb, err := Open(bombDir, res.RecoverySecret, Options{ExportKey: signer.Public()})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Open(1030 distinct VTIMEZONE variants): %v (in %v)", err, elapsed)
	}
	if m := bomb.Members[0]; len(m.Calendars) != 0 || len(m.NotRecovered) != 1 || !strings.Contains(m.NotRecovered[0], "1030 distinct time zone definitions, over the limit of 1024; open the archive again with -max-timezones 1030") {
		t.Fatalf("expected the calendar to be reported not recovered with the limit that opens it, got calendars %+v, not recovered %q", m.Calendars, m.NotRecovered)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("timezone variant check took too long (%v), suspected quadratic lookup", elapsed)
	}

	// Subcase 3: the value the report names opens the calendar.
	opened, err := Open(bombDir, res.RecoverySecret, Options{ExportKey: signer.Public(), Limits: Limits{MaxTimezones: 1030}})
	if err != nil {
		t.Fatal(err)
	}
	if m := opened.Members[0]; len(m.Calendars) != 1 || len(m.NotRecovered) != 0 || strings.Count(string(m.Calendars[0].ICS), "BEGIN:VTIMEZONE") != 1030 {
		t.Fatalf("-max-timezones 1030: calendars %d, not recovered %q", len(m.Calendars), m.NotRecovered)
	}

	// Subcase 4: a raised limit does not lift the memory ceiling; past it the open stops cleanly.
	if _, err := Open(bombDir, res.RecoverySecret, Options{ExportKey: signer.Public(), Limits: Limits{MaxTimezones: 1 << 30, MaxMemoryBytes: 1 << 20}}); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("over the memory ceiling with an unbounded time zone limit: %v", err)
	}
}

// Worker-key parts whose wrapping calendar key version has been superseded by a newer verified
// key-chain head must be rejected and reported as problems rather than opened and merged, while
// current-version worker-key parts and current calendar-key parts still open cleanly.
func TestOpenKeepsSupersededWorkerKeyPartApart(t *testing.T) {
	org := "org_superseded_worker"
	userID := "usr_alice"
	calID := "cal_alice"
	now := time.Date(2026, 12, 12, 7, 0, 0, 0, time.UTC)

	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	dev, res, err := ck.EnrollVerified(ck.VerifiedEnrollIn{
		Org: org, Account: userID, Email: "alice@example.com",
		DeviceID: "dev-1", ClientKind: "bridge",
		DeviceSlotID: "sd-1", RecoverySlotID: "sr-1",
		PersonalCalendarID: calID, DefaultTaskListID: "tasks_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	bc := ck.VerifyBundles(org, userID, []ck.Record{res.Bundle})
	dc := ck.VerifyDeviceChain(org, userID, bc.Identities, []ck.Record{*res.DeviceRecord})
	ckDir := ck.Directory{userID: {Bundles: bc, Devices: dc}}
	kcV1 := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: calID, Owner: userID, Dir: ckDir}, []ck.Record{res.PersonalCalendar.CreateRecord})

	rot, err := ck.PlanCalendarRotate(ck.CalendarChainIn{
		Dev: dev, CalendarID: calID, Owner: userID, Chain: kcV1, Dir: ckDir,
	})
	if err != nil {
		t.Fatalf("PlanCalendarRotate: %v", err)
	}
	kcV2 := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: calID, Owner: userID, Dir: ckDir}, []ck.Record{res.PersonalCalendar.CreateRecord, rot.Record})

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
	sc := ck.VerifySlotChain(org, userID, bc.Identities, dc, slotRecs)

	wraps := []sealedexport.Wrap{{
		ScopeID: calID, Version: 1, Sealed: res.PersonalCalendar.SelfWrapBytes, Record: res.PersonalCalendar.SelfWrapRecord.Encode(),
	}}
	for _, w := range rot.Wraps {
		if w.TargetID == userID {
			wraps = append(wraps, sealedexport.Wrap{
				ScopeID: calID, Version: uint64(rot.CalendarKey.Version()), Sealed: w.Ciphertext, Record: w.Record.Encode(),
			})
		}
	}

	makeWorkerObj := func(name, uid, summary string, calKey *ck.CalendarKey) (sealedexport.Object, sealedexport.Worker) {
		wk, err := ck.NewWorkerKey()
		if err != nil {
			t.Fatal(err)
		}
		raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:" + uid +
			"\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261215T090000Z\r\nDTEND:20261215T100000Z\r\nSUMMARY:" + summary +
			"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		sk, base, err := skeleton.SplitV2([]byte(raw), "feed")
		if err != nil {
			t.Fatal(err)
		}
		pb, err := skeleton.EncodeBase(base, 0)
		if err != nil {
			t.Fatal(err)
		}
		ver := calKey.Version()
		part, err := wk.SealV2(org, ck.PartV2{Kind: ck.PartBase, Seq: 1, Provenance: "feed"}, calID, ver, uid, pb)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := ck.EncodePartsV2([]ck.PartV2{part})
		if err != nil {
			t.Fatal(err)
		}
		wrapped, err := wk.WrapForV2(org, calID, ver, calKey.PublicKey())
		if err != nil {
			t.Fatal(err)
		}
		return sealedexport.Object{Name: name, UID: uid, Skeleton: sk, Sealed: sealed},
			sealedexport.Worker{ID: wk.ID, Version: uint64(ver), Wrapped: wrapped}
	}

	staleWorkerObj, staleWorkerWrap := makeWorkerObj("obj-stale-worker-v1", "uid-worker-v1", "Stale v1 worker injection", res.PersonalCalendar.Key)
	freshWorkerObj, freshWorkerWrap := makeWorkerObj("obj-fresh-worker-v2", "uid-worker-v2", "Current v2 worker feed", rot.CalendarKey)

	dir := t.TempDir()
	calFile := sealedexport.CalendarsDir + "/" + calID + ".json"
	chunkFile := sealedexport.CalendarsDir + "/" + calID + ".parts/0001.json"
	writeTestJSON(t, dir, sealedexport.ManifestFile, map[string]any{
		"org_id": org, "exported_at": now, "format": sealedexport.Format, "notice": sealedexport.Notice,
		"members":   []string{userID},
		"calendars": []map[string]any{{"id": calID, "file": calFile, "sealed": true}},
	})
	writeTestJSON(t, dir, sealedexport.DirectoryFile, sealedexport.Directory{
		OrgID: org,
		Accounts: map[string]sealedexport.AccountChains{
			userID: {Bundle: [][]byte{res.Bundle.Encode()}, Device: [][]byte{res.DeviceRecord.Encode()}, Slot: slotChain},
		},
	})
	writeTestJSON(t, dir, sealedexport.MemberFile(userID), sealedexport.Member{
		UserID: userID, Username: "alice", Email: "alice@example.com", Slots: slots, CalendarWraps: wraps,
	})
	writeTestJSON(t, dir, chunkFile, sealedexport.ObjectChunk{
		Objects: []sealedexport.Object{
			staleWorkerObj,
			freshWorkerObj,
			makeSealedObject(t, org, rot.CalendarKey, "obj-current-v2", "uid-v2", "Current post-rotation secret"),
		},
	})
	writeTestJSON(t, dir, calFile, sealedexport.Calendar{
		ID: calID, OwnerKind: "user", OwnerID: userID,
		Key:         [][]byte{res.PersonalCalendar.CreateRecord.Encode(), rot.Record.Encode()},
		Workers:     []sealedexport.Worker{staleWorkerWrap, freshWorkerWrap},
		ObjectFiles: []string{chunkFile}, ExportedAt: now,
	})
	signTestArchive(t, dir, signer, org, now, []string{userID}, []sealedexport.CommittedCalendar{{
		ID: calID, File: calFile, ObjectFiles: []string{chunkFile}, KeyHeads: sealedexport.FormatHeads(kcV2.Heads),
	}}, sealedexport.CommittedOrgChains{
		Accounts: map[string]sealedexport.CommittedAccountChains{
			userID: {
				BundleHeads: sealedexport.FormatHeads(bc.Heads),
				DeviceHeads: sealedexport.FormatHeads(dc.Heads),
				SlotHeads:   sealedexport.FormatHeads(sc.Heads),
			},
		},
	})

	arch, err := Open(dir, res.RecoverySecret, Options{ExportKey: signer.Public()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cal := arch.Members[0].Calendars[0]
	if cal.Items != 2 {
		t.Fatalf("expected 2 current v2 items (1 holder + 1 worker) and 0 stale v1 worker items, got items=%d problems=%v", cal.Items, cal.Problems)
	}
	ics := string(cal.ICS)
	if strings.Contains(ics, "Stale v1 worker injection") {
		t.Fatalf("superseded v1 worker-key object leaked into merged ICS:\n%s", ics)
	}
	if !strings.Contains(ics, "Current v2 worker feed") || !strings.Contains(ics, "Current post-rotation secret") {
		t.Fatalf("missing current v2 items in merged ICS:\n%s", ics)
	}
	if o := cal.Older; o == nil || o.Items != 1 || !strings.Contains(string(o.ICS), "Stale v1 worker injection") || cal.Missing != 0 {
		t.Fatalf("older %+v, missing %d, problems %q", o, cal.Missing, cal.Problems)
	}
}

// Signed archives carrying many large distinct object names/UIDs and failing objects must be
// charged against MaxMemoryBytes (and oversized identifiers rejected immediately) so OpenStream
// returns ErrLimitExceeded before invoking its callback rather than exhausting memory.
func TestOpenStreamBoundsRetainedIdentifiersAndDiagnosticsInSubprocess(t *testing.T) {
	org := "org_id_mem_bomb"
	userID := "usr_alice"
	calID := "cal_alice"
	now := time.Date(2026, 12, 12, 7, 0, 0, 0, time.UTC)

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
	bc := ck.VerifyBundles(org, userID, []ck.Record{res.Bundle})
	dc := ck.VerifyDeviceChain(org, userID, bc.Identities, []ck.Record{*res.DeviceRecord})
	ckDir := ck.Directory{userID: {Bundles: bc, Devices: dc}}
	kc := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: calID, Owner: userID, Dir: ckDir}, []ck.Record{res.PersonalCalendar.CreateRecord})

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
	sc := ck.VerifySlotChain(org, userID, bc.Identities, dc, slotRecs)

	// Build 3,000 distinct objects with 512-byte names and 512-byte UIDs (~3 MiB of distinct
	// identifiers + corrupt Sealed bytes so every object also generates a diagnostic).
	namePad := strings.Repeat("n", 500)
	uidPad := strings.Repeat("u", 500)
	objs := make([]sealedexport.Object, 3000)
	for i := range objs {
		objs[i] = sealedexport.Object{
			Name:   fmt.Sprintf("o-%05d-%s", i, namePad),
			UID:    fmt.Sprintf("u-%05d-%s", i, uidPad),
			Sealed: []byte("corrupt-sealed-part"),
		}
	}

	dir := t.TempDir()
	calFile := sealedexport.CalendarsDir + "/" + calID + ".json"
	chunkFile := sealedexport.CalendarsDir + "/" + calID + ".parts/0001.json"
	writeTestJSON(t, dir, sealedexport.ManifestFile, map[string]any{
		"org_id": org, "exported_at": now, "format": sealedexport.Format, "notice": sealedexport.Notice,
		"members":   []string{userID},
		"calendars": []map[string]any{{"id": calID, "file": calFile, "sealed": true}},
	})
	writeTestJSON(t, dir, sealedexport.DirectoryFile, sealedexport.Directory{
		OrgID: org,
		Accounts: map[string]sealedexport.AccountChains{
			userID: {Bundle: [][]byte{res.Bundle.Encode()}, Device: [][]byte{res.DeviceRecord.Encode()}, Slot: slotChain},
		},
	})
	writeTestJSON(t, dir, sealedexport.MemberFile(userID), sealedexport.Member{
		UserID: userID, Username: "alice", Email: "alice@example.com", Slots: slots,
		CalendarWraps: []sealedexport.Wrap{{
			ScopeID: calID, Version: 1, Sealed: res.PersonalCalendar.SelfWrapBytes, Record: res.PersonalCalendar.SelfWrapRecord.Encode(),
		}},
	})
	writeTestJSON(t, dir, chunkFile, sealedexport.ObjectChunk{Objects: objs})
	writeTestJSON(t, dir, calFile, sealedexport.Calendar{
		ID: calID, OwnerKind: "user", OwnerID: userID,
		Key: [][]byte{res.PersonalCalendar.CreateRecord.Encode()}, ObjectFiles: []string{chunkFile}, ExportedAt: now,
	})
	signTestArchive(t, dir, signer, org, now, []string{userID}, []sealedexport.CommittedCalendar{{
		ID: calID, File: calFile, ObjectFiles: []string{chunkFile}, KeyHeads: sealedexport.FormatHeads(kc.Heads),
	}}, sealedexport.CommittedOrgChains{
		Accounts: map[string]sealedexport.CommittedAccountChains{
			userID: {
				BundleHeads: sealedexport.FormatHeads(bc.Heads),
				DeviceHeads: sealedexport.FormatHeads(dc.Heads),
				SlotHeads:   sealedexport.FormatHeads(sc.Heads),
			},
		},
	})

	pubPath := filepath.Join(t.TempDir(), "export.pub")
	if err := os.WriteFile(pubPath, sealedexport.EncodePublicKey(signer.Public()), 0o600); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(t.TempDir(), "secret.bin")
	if err := os.WriteFile(secretPath, res.RecoverySecret, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestOpenStreamRetainedIdentifiersSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		"KY_IDMEM_SUBPROC_DIR="+dir,
		"KY_IDMEM_SUBPROC_PUB="+pubPath,
		"KY_IDMEM_SUBPROC_SECRET="+secretPath,
		"GOMEMLIMIT=48MiB",
		"GOGC=20",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("memory-limited subprocess failed: %v\n%s", err, out)
	}

	// Also verify bounded diagnostics when MaxMemoryBytes is generous: 3,000 failing objects must
	// be capped at maxDiagnosticsPerHolder + 1 summary entry rather than retaining 3,000 strings, and
	// the returned Archive must preserve calendar metadata and bounded Problems while omitting ICS.
	var streamedProblems []string
	arch, err := OpenStream(dir, res.RecoverySecret, Options{
		ExportKey: signer.Public(),
		Limits: Limits{
			MaxDecodedOutputBytes: 16 << 20,
			MaxMemoryBytes:        16 << 20,
		},
	}, func(userID string, c Calendar) error {
		streamedProblems = append([]string(nil), c.Problems...)
		return nil
	})
	if err != nil {
		t.Fatalf("OpenStream(generous memory) failed: %v", err)
	}
	if len(streamedProblems) != maxDiagnosticsPerHolder+1 || !strings.Contains(streamedProblems[len(streamedProblems)-1], "omitted") {
		t.Fatalf("expected %d bounded problems + omitted summary, got %d (last=%q)", maxDiagnosticsPerHolder, len(streamedProblems), streamedProblems[len(streamedProblems)-1])
	}
	if len(arch.Members) != 1 || len(arch.Members[0].Calendars) != 1 {
		t.Fatalf("unexpected OpenStream archive shape: %+v", arch)
	}
	retCal := arch.Members[0].Calendars[0]
	if retCal.ICS != nil {
		t.Fatalf("OpenStream retained ICS bytes in returned archive: len=%d", len(retCal.ICS))
	}
	if len(retCal.Problems) != len(streamedProblems) {
		t.Fatalf("OpenStream dropped Problems from returned archive: got %d, want %d", len(retCal.Problems), len(streamedProblems))
	}

	// Oversized individual object Name or UID (> maxObjectNameBytes / maxObjectUIDBytes) in an
	// existing signed archive must be isolated as a bounded per-object problem rather than aborting
	// recovery of unaffected objects in the calendar.
	validObj := makeSealedObject(t, org, res.PersonalCalendar.Key, "obj-good", "uid-good", "Unaffected recovery secret")
	for _, tc := range []struct {
		label string
		obj   sealedexport.Object
	}{
		{"oversized_name", sealedexport.Object{Name: strings.Repeat("a", maxObjectNameBytes+1), UID: "uid-ok", Sealed: []byte("x")}},
		{"oversized_uid", sealedexport.Object{Name: "name-ok", UID: strings.Repeat("u", maxObjectUIDBytes+1), Sealed: []byte("x")}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			writeTestJSON(t, dir, chunkFile, sealedexport.ObjectChunk{Objects: []sealedexport.Object{tc.obj, validObj}})
			signTestArchive(t, dir, signer, org, now, []string{userID}, []sealedexport.CommittedCalendar{{
				ID: calID, File: calFile, ObjectFiles: []string{chunkFile}, KeyHeads: sealedexport.FormatHeads(kc.Heads),
			}}, sealedexport.CommittedOrgChains{
				Accounts: map[string]sealedexport.CommittedAccountChains{
					userID: {
						BundleHeads: sealedexport.FormatHeads(bc.Heads),
						DeviceHeads: sealedexport.FormatHeads(dc.Heads),
						SlotHeads:   sealedexport.FormatHeads(sc.Heads),
					},
				},
			})
			var gotCal Calendar
			var gotICS []byte
			cbs := 0
			_, err := OpenStream(dir, res.RecoverySecret, Options{ExportKey: signer.Public()}, func(_ string, c Calendar) error {
				cbs++
				gotCal = c
				gotICS = append([]byte(nil), c.ICS...)
				return nil
			})
			if err != nil || cbs != 1 {
				t.Fatalf("%s: expected isolated recovery with 1 callback, got err=%v cbs=%d", tc.label, err, cbs)
			}
			if gotCal.Items != 1 || !strings.Contains(string(gotICS), "Unaffected recovery secret") {
				t.Fatalf("%s: unaffected object did not recover cleanly: items=%d ics=%s", tc.label, gotCal.Items, gotICS)
			}
			if len(gotCal.Problems) != 1 || !strings.Contains(gotCal.Problems[0], "skipped") || len(gotCal.Problems[0]) > maxProblemBytes {
				t.Fatalf("%s: expected 1 bounded problem for oversized object, got: %v", tc.label, gotCal.Problems)
			}
		})
	}
}

func TestOpenStreamRetainedIdentifiersSubprocessHelper(t *testing.T) {
	dir := os.Getenv("KY_IDMEM_SUBPROC_DIR")
	pubPath := os.Getenv("KY_IDMEM_SUBPROC_PUB")
	secretPath := os.Getenv("KY_IDMEM_SUBPROC_SECRET")
	if dir == "" || pubPath == "" || secretPath == "" {
		t.Skip("helper subprocess test")
	}
	debug.SetMemoryLimit(48 << 20)
	pub, err := sealedexport.LoadPublicKey(pubPath)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	callbacks := 0
	_, err = OpenStream(dir, secret, Options{
		ExportKey: pub,
		Limits: Limits{
			MaxDecodedOutputBytes: 16 << 20,
			MaxMemoryBytes:        512 << 10, // 512 KiB: far below ~3 MiB of distinct identifiers + problems
		},
	}, func(userID string, c Calendar) error {
		callbacks++
		return nil
	})
	if !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded for large retained object identifiers/diagnostics, got: %v (callbacks=%d)", err, callbacks)
	}
	if callbacks != 0 {
		t.Fatalf("OpenStream invoked callback %d times despite exceeding memory limit", callbacks)
	}
}

// Same-length tampered committed JSON and chunk files must be rejected on digest mismatch BEFORE
// any JSON decoding or object processing occurs, using bounded staging memory.
func TestOpenRejectsTamperedCommittedFileBeforeDecodingInSubprocess(t *testing.T) {
	org := "org_tamper_stage"
	userID := "usr_alice"
	calID := "cal_alice"
	now := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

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
	bc := ck.VerifyBundles(org, userID, []ck.Record{res.Bundle})
	dc := ck.VerifyDeviceChain(org, userID, bc.Identities, []ck.Record{*res.DeviceRecord})
	ckDir := ck.Directory{userID: {Bundles: bc, Devices: dc}}
	kc := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: calID, Owner: userID, Dir: ckDir}, []ck.Record{res.PersonalCalendar.CreateRecord})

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
	sc := ck.VerifySlotChain(org, userID, bc.Identities, dc, slotRecs)

	// Build a valid ~8 MiB committed object chunk file (1 large padded valid object).
	dir := t.TempDir()
	calFile := sealedexport.CalendarsDir + "/" + calID + ".json"
	chunkFile := sealedexport.CalendarsDir + "/" + calID + ".parts/0001.json"
	writeTestJSON(t, dir, sealedexport.ManifestFile, map[string]any{
		"org_id": org, "exported_at": now, "format": sealedexport.Format, "notice": sealedexport.Notice,
		"members":   []string{userID},
		"calendars": []map[string]any{{"id": calID, "file": calFile, "sealed": true}},
	})
	writeTestJSON(t, dir, sealedexport.DirectoryFile, sealedexport.Directory{
		OrgID: org,
		Accounts: map[string]sealedexport.AccountChains{
			userID: {Bundle: [][]byte{res.Bundle.Encode()}, Device: [][]byte{res.DeviceRecord.Encode()}, Slot: slotChain},
		},
	})
	writeTestJSON(t, dir, sealedexport.MemberFile(userID), sealedexport.Member{
		UserID: userID, Username: "alice", Email: "alice@example.com", Slots: slots,
		CalendarWraps: []sealedexport.Wrap{{
			ScopeID: calID, Version: 1, Sealed: res.PersonalCalendar.SelfWrapBytes, Record: res.PersonalCalendar.SelfWrapRecord.Encode(),
		}},
	})
	// Write an 8 MiB chunk file padded with trailing JSON whitespace so it is valid JSON of size 8 MiB.
	validChunkBytes, err := json.Marshal(sealedexport.ObjectChunk{
		Objects: []sealedexport.Object{makeSealedObject(t, org, res.PersonalCalendar.Key, "obj-1", "uid-1", "Valid event")},
	})
	if err != nil {
		t.Fatal(err)
	}
	const targetSize = 8 << 20
	chunkPath := filepath.Join(dir, filepath.FromSlash(chunkFile))
	if err := os.MkdirAll(filepath.Dir(chunkPath), 0o700); err != nil {
		t.Fatal(err)
	}
	padded := make([]byte, targetSize)
	copy(padded, validChunkBytes)
	for i := len(validChunkBytes); i < targetSize; i++ {
		padded[i] = ' '
	}
	if err := os.WriteFile(chunkPath, padded, 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestJSON(t, dir, calFile, sealedexport.Calendar{
		ID: calID, OwnerKind: "user", OwnerID: userID,
		Key: [][]byte{res.PersonalCalendar.CreateRecord.Encode()}, ObjectFiles: []string{chunkFile}, ExportedAt: now,
	})
	signTestArchive(t, dir, signer, org, now, []string{userID}, []sealedexport.CommittedCalendar{{
		ID: calID, File: calFile, ObjectFiles: []string{chunkFile}, KeyHeads: sealedexport.FormatHeads(kc.Heads),
	}}, sealedexport.CommittedOrgChains{
		Accounts: map[string]sealedexport.CommittedAccountChains{
			userID: {
				BundleHeads: sealedexport.FormatHeads(bc.Heads),
				DeviceHeads: sealedexport.FormatHeads(dc.Heads),
				SlotHeads:   sealedexport.FormatHeads(sc.Heads),
			},
		},
	})

	// Subcase 1: Replace the 8 MiB committed chunk file with an EXACT same-length hostile JSON
	// payload full of corrupt objects (which would trigger object decoding/limits/allocations if
	// decoded before digest verification).
	var hostile bytes.Buffer
	hostile.Grow(targetSize)
	hostile.WriteString(`{"objects":[`)
	entry := `{"name":"x","uid":"x"},`
	for hostile.Len()+len(entry)+32 < targetSize {
		hostile.WriteString(entry)
	}
	hostile.WriteString(`{"name":"z","uid":"z"}]}`)
	for hostile.Len() < targetSize {
		hostile.WriteByte(' ')
	}
	if err := os.WriteFile(chunkPath, hostile.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	pubPath := filepath.Join(t.TempDir(), "export.pub")
	if err := os.WriteFile(pubPath, sealedexport.EncodePublicKey(signer.Public()), 0o600); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(t.TempDir(), "secret.bin")
	if err := os.WriteFile(secretPath, res.RecoverySecret, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestOpenTamperedCommittedFileSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		"KY_TAMPER_SUBPROC_DIR="+dir,
		"KY_TAMPER_SUBPROC_PUB="+pubPath,
		"KY_TAMPER_SUBPROC_SECRET="+secretPath,
		"GOMEMLIMIT=48MiB",
		"GOGC=20",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("tampered committed chunk subprocess failed: %v\n%s", err, out)
	}

	// Subcase 2: Also verify readCommittedJSON authenticates before decoding JSON by overwriting
	// directory.json with exact same-length non-JSON garbage; must fail with "digest mismatch"
	// rather than a JSON syntax error.
	dirPath := filepath.Join(dir, sealedexport.DirectoryFile)
	origDirBytes, err := os.ReadFile(dirPath)
	if err != nil {
		t.Fatal(err)
	}
	garbage := bytes.Repeat([]byte{'!'}, len(origDirBytes))
	if err := os.WriteFile(dirPath, garbage, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Open(dir, res.RecoverySecret, Options{ExportKey: signer.Public()})
	if err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("expected readCommittedJSON to reject same-length tampered directory.json with digest mismatch before JSON decoding, got: %v", err)
	}
}

func TestOpenTamperedCommittedFileSubprocessHelper(t *testing.T) {
	dir := os.Getenv("KY_TAMPER_SUBPROC_DIR")
	pubPath := os.Getenv("KY_TAMPER_SUBPROC_PUB")
	secretPath := os.Getenv("KY_TAMPER_SUBPROC_SECRET")
	if dir == "" || pubPath == "" || secretPath == "" {
		t.Skip("helper subprocess test")
	}
	debug.SetMemoryLimit(48 << 20)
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
	callbacks := 0
	_, err = OpenStream(dir, secret, Options{
		ExportKey: pub,
		Limits: Limits{
			MaxDecodedOutputBytes: 16 << 20,
			MaxMemoryBytes:        512 << 10,
		},
	}, func(string, Calendar) error {
		callbacks++
		return nil
	})
	runtime.ReadMemStats(&after)
	if err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("expected digest mismatch before JSON/object processing, got: %v", err)
	}
	if callbacks != 0 {
		t.Fatalf("OpenStream invoked callback %d times on tampered chunk", callbacks)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 4<<20 {
		t.Fatalf("tampered 8 MiB chunk allocated %d bytes (>4 MiB) before digest rejection", delta)
	}
}

// A wide directory containing far more entries than MaxArchiveFiles must be rejected incrementally
// during batched ReadDir enumeration without reading or sorting the entire directory into memory.
func TestOpenRejectsWideDirectoryWithinMemoryBudget(t *testing.T) {
	org := "org_wide_dir"
	userID := "usr_alice"
	calID := "cal_alice"
	now := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)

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
	bc := ck.VerifyBundles(org, userID, []ck.Record{res.Bundle})
	dc := ck.VerifyDeviceChain(org, userID, bc.Identities, []ck.Record{*res.DeviceRecord})
	ckDir := ck.Directory{userID: {Bundles: bc, Devices: dc}}
	kc := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: calID, Owner: userID, Dir: ckDir}, []ck.Record{res.PersonalCalendar.CreateRecord})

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
	sc := ck.VerifySlotChain(org, userID, bc.Identities, dc, slotRecs)

	dir := t.TempDir()
	calFile := sealedexport.CalendarsDir + "/" + calID + ".json"
	chunkFile := sealedexport.CalendarsDir + "/" + calID + ".parts/0001.json"
	writeTestJSON(t, dir, sealedexport.ManifestFile, map[string]any{
		"org_id": org, "exported_at": now, "format": sealedexport.Format, "notice": sealedexport.Notice,
		"members":   []string{userID},
		"calendars": []map[string]any{{"id": calID, "file": calFile, "sealed": true}},
	})
	writeTestJSON(t, dir, sealedexport.DirectoryFile, sealedexport.Directory{
		OrgID: org,
		Accounts: map[string]sealedexport.AccountChains{
			userID: {Bundle: [][]byte{res.Bundle.Encode()}, Device: [][]byte{res.DeviceRecord.Encode()}, Slot: slotChain},
		},
	})
	writeTestJSON(t, dir, sealedexport.MemberFile(userID), sealedexport.Member{
		UserID: userID, Username: "alice", Email: "alice@example.com", Slots: slots,
		CalendarWraps: []sealedexport.Wrap{{
			ScopeID: calID, Version: 1, Sealed: res.PersonalCalendar.SelfWrapBytes, Record: res.PersonalCalendar.SelfWrapRecord.Encode(),
		}},
	})
	writeTestJSON(t, dir, chunkFile, sealedexport.ObjectChunk{
		Objects: []sealedexport.Object{makeSealedObject(t, org, res.PersonalCalendar.Key, "obj-1", "uid-1", "Valid secret")},
	})
	writeTestJSON(t, dir, calFile, sealedexport.Calendar{
		ID: calID, OwnerKind: "user", OwnerID: userID,
		Key: [][]byte{res.PersonalCalendar.CreateRecord.Encode()}, ObjectFiles: []string{chunkFile}, ExportedAt: now,
	})
	signTestArchive(t, dir, signer, org, now, []string{userID}, []sealedexport.CommittedCalendar{{
		ID: calID, File: calFile, ObjectFiles: []string{chunkFile}, KeyHeads: sealedexport.FormatHeads(kc.Heads),
	}}, sealedexport.CommittedOrgChains{
		Accounts: map[string]sealedexport.CommittedAccountChains{
			userID: {
				BundleHeads: sealedexport.FormatHeads(bc.Heads),
				DeviceHeads: sealedexport.FormatHeads(dc.Heads),
				SlotHeads:   sealedexport.FormatHeads(sc.Heads),
			},
		},
	})

	// Add 20,000 extra files with 200-byte names in a wide subdirectory; fs.WalkDir would read
	// and sort all 20,000 DirEntry objects (>10 MiB allocated) before rejecting.
	wideSub := filepath.Join(dir, "wide")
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

	pubPath := filepath.Join(t.TempDir(), "export.pub")
	if err := os.WriteFile(pubPath, sealedexport.EncodePublicKey(signer.Public()), 0o600); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(t.TempDir(), "secret.bin")
	if err := os.WriteFile(secretPath, res.RecoverySecret, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestOpenWideDirectorySubprocessHelper$")
	cmd.Env = append(os.Environ(),
		"KY_WIDEDIR_SUBPROC_DIR="+dir,
		"KY_WIDEDIR_SUBPROC_PUB="+pubPath,
		"KY_WIDEDIR_SUBPROC_SECRET="+secretPath,
		"GOMEMLIMIT=32MiB",
		"GOGC=20",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("wide directory subprocess failed: %v\n%s", err, out)
	}
}

func TestOpenWideDirectorySubprocessHelper(t *testing.T) {
	dir := os.Getenv("KY_WIDEDIR_SUBPROC_DIR")
	pubPath := os.Getenv("KY_WIDEDIR_SUBPROC_PUB")
	secretPath := os.Getenv("KY_WIDEDIR_SUBPROC_SECRET")
	if dir == "" || pubPath == "" || secretPath == "" {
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
	_, err = Open(dir, secret, Options{
		ExportKey: pub,
		Limits: Limits{
			MaxArchiveFiles: 200,
		},
	})
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatal("expected wide directory archive to be rejected")
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 4<<20 {
		t.Fatalf("wide directory rejection allocated %d bytes (>4 MiB), suspected full-directory fs.WalkDir materialization", delta)
	}
}

// MaxMemoryBytes must cover decoded directory.json, calendar JSON, and retained matched-member
// structures, while streaming and reducing transient member records (such as non-retained Slots)
// immediately so archives with many members sharing one recovery secret stay strictly within the
// live-memory budget in a memory-limited subprocess.
func TestOpenBoundsDirectoryMemberAndCalendarMemoryInSubprocess(t *testing.T) {
	const numMembers = 16
	org := "org_struct_mem"
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}

	type memberFixture struct {
		uid       string
		cid       string
		slots     []sealedexport.Slot
		wrap      sealedexport.Wrap
		calCreate []byte
		calKey    *ck.CalendarKey
		calHeads  []string
		dirAcct   sealedexport.AccountChains
		commitAcc sealedexport.CommittedAccountChains
	}

	var sharedSecret []byte
	fixtures := make([]memberFixture, numMembers)
	for i := 0; i < numMembers; i++ {
		uid := fmt.Sprintf("u%02d", i)
		cid := fmt.Sprintf("cal_%02d", i)
		dev, res, err := ck.EnrollVerified(ck.VerifiedEnrollIn{
			Org: org, Account: uid, Email: uid + "@example.com",
			DeviceID: fmt.Sprintf("dev-%02d", i), ClientKind: "bridge",
			DeviceSlotID: fmt.Sprintf("sd-%02d", i), RecoverySlotID: fmt.Sprintf("sr-%02d", i),
			PersonalCalendarID: cid, DefaultTaskListID: fmt.Sprintf("tasks_%02d", i),
		})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			sharedSecret = res.RecoverySecret
		} else {
			sharedSlot, sharedWrapped, err := ck.SealSlotV2(org, uid, "sr-shared", ck.SlotRecovery, sharedSecret)
			if err != nil {
				t.Fatal(err)
			}
			prevHashes, err := ck.EncodeHashes(res.Slots[len(res.Slots)-1].Descriptor.Hash())
			if err != nil {
				t.Fatal(err)
			}
			emptyList, err := ck.EncodeHashes()
			if err != nil {
				t.Fatal(err)
			}
			slotDesc, err := ck.NewRecord(ck.TypeSlot, org,
				[]byte(uid), []byte("sr-shared"), []byte(ck.SlotRecovery), sharedSlot.PublicKey(),
				[]byte(strconv.Itoa(len(res.Slots)+1)), prevHashes, []byte("add"), emptyList,
			)
			if err != nil {
				t.Fatal(err)
			}
			devRef := ck.SignerRef{Kind: ck.SignerDevice, ID: uid, Version: dev.DeviceID}
			if err := slotDesc.Sign(devRef, dev.DeviceSign); err != nil {
				t.Fatal(err)
			}
			awBytes, err := ck.SealAccountToSlotV2(org, uid, "sr-shared", ck.SlotRecovery, sharedSlot.PublicKey(), dev.AccountVer, dev.AccountKey)
			if err != nil {
				t.Fatal(err)
			}
			awHash := sha256.Sum256(awBytes)
			awRec, err := ck.NewRecord(ck.TypeAccountWrap, org,
				[]byte(uid), []byte("sr-shared"), sharedSlot.PublicKey(),
				[]byte(strconv.FormatUint(dev.AccountVer, 10)), awHash[:],
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := awRec.Sign(devRef, dev.DeviceSign); err != nil {
				t.Fatal(err)
			}
			res.Slots = append(res.Slots, ck.EnrollSlot{
				Slot:    ck.Slot{ID: "sr-shared", Kind: string(ck.SlotRecovery), PublicKey: sharedSlot.PublicKey()},
				Wrapped: sharedWrapped, Descriptor: slotDesc, AccountWrap: awRec, AccountWrapBytes: awBytes,
			})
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
		bc := ck.VerifyBundles(org, uid, []ck.Record{res.Bundle})
		dc := ck.VerifyDeviceChain(org, uid, bc.Identities, []ck.Record{*res.DeviceRecord})
		sc := ck.VerifySlotChain(org, uid, bc.Identities, dc, slotRecs)
		ckDir := ck.Directory{uid: {Bundles: bc, Devices: dc}}
		kc := ck.VerifyKeyChain(org, ck.KeyChainIn{Scope: "calendar", ID: cid, Owner: uid, Dir: ckDir}, []ck.Record{res.PersonalCalendar.CreateRecord})

		fixtures[i] = memberFixture{
			uid:   uid,
			cid:   cid,
			slots: slots,
			wrap: sealedexport.Wrap{
				ScopeID: cid, Version: 1, Sealed: res.PersonalCalendar.SelfWrapBytes, Record: res.PersonalCalendar.SelfWrapRecord.Encode(),
			},
			calCreate: res.PersonalCalendar.CreateRecord.Encode(),
			calKey:    res.PersonalCalendar.Key,
			calHeads:  sealedexport.FormatHeads(kc.Heads),
			dirAcct: sealedexport.AccountChains{
				Bundle: [][]byte{res.Bundle.Encode()},
				Device: [][]byte{res.DeviceRecord.Encode()},
				Slot:   slotChain,
			},
			commitAcc: sealedexport.CommittedAccountChains{
				BundleHeads: sealedexport.FormatHeads(bc.Heads),
				DeviceHeads: sealedexport.FormatHeads(dc.Heads),
				SlotHeads:   sealedexport.FormatHeads(sc.Heads),
			},
		}
	}

	buildManyMemberArchive := func(t *testing.T, extraTransientSlots int, repeatCalWraps int) string {
		t.Helper()
		dir := t.TempDir()
		var memberIDs []string
		var manifestCals []map[string]any
		var commitCals []sealedexport.CommittedCalendar
		dirAccounts := make(map[string]sealedexport.AccountChains, numMembers)
		commitAccounts := make(map[string]sealedexport.CommittedAccountChains, numMembers)
		padWrapped := bytes.Repeat([]byte("S"), 4096)

		for i, fx := range fixtures {
			slots := append([]sealedexport.Slot(nil), fx.slots...)
			for j := 0; j < extraTransientSlots; j++ {
				slots = append(slots, sealedexport.Slot{
					ID:        fmt.Sprintf("dev-extra-%03d", j),
					Kind:      string(ck.SlotDevice),
					Wrapped:   padWrapped,
					PublicKey: padWrapped[:1024],
				})
			}
			wraps := make([]sealedexport.Wrap, 0, repeatCalWraps)
			for j := 0; j < repeatCalWraps; j++ {
				wraps = append(wraps, fx.wrap)
			}
			writeTestJSON(t, dir, sealedexport.MemberFile(fx.uid), sealedexport.Member{
				UserID: fx.uid, Username: fx.uid, Email: fx.uid + "@example.com",
				Slots: slots, CalendarWraps: wraps,
			})
			calFile := sealedexport.CalendarsDir + "/" + fx.cid + ".json"
			chunkFile := sealedexport.CalendarsDir + "/" + fx.cid + ".parts/0001.json"
			writeTestJSON(t, dir, chunkFile, sealedexport.ObjectChunk{
				Objects: []sealedexport.Object{
					makeSealedObject(t, org, fx.calKey, fmt.Sprintf("ev-%02d", i), fmt.Sprintf("uid-%02d", i), fmt.Sprintf("Event %d", i)),
				},
			})
			writeTestJSON(t, dir, calFile, sealedexport.Calendar{
				ID: fx.cid, OwnerKind: "user", OwnerID: fx.uid,
				Key: [][]byte{fx.calCreate}, ObjectFiles: []string{chunkFile}, ExportedAt: now,
			})
			memberIDs = append(memberIDs, fx.uid)
			manifestCals = append(manifestCals, map[string]any{"id": fx.cid, "file": calFile, "sealed": true})
			commitCals = append(commitCals, sealedexport.CommittedCalendar{
				ID: fx.cid, File: calFile, ObjectFiles: []string{chunkFile}, KeyHeads: fx.calHeads,
			})
			dirAccounts[fx.uid] = fx.dirAcct
			commitAccounts[fx.uid] = fx.commitAcc
		}
		writeTestJSON(t, dir, sealedexport.ManifestFile, map[string]any{
			"org_id": org, "exported_at": now, "format": sealedexport.Format, "notice": sealedexport.Notice,
			"members": memberIDs, "calendars": manifestCals,
		})
		writeTestJSON(t, dir, sealedexport.DirectoryFile, sealedexport.Directory{
			OrgID: org, Accounts: dirAccounts,
		})
		signTestArchive(t, dir, signer, org, now, memberIDs, commitCals, sealedexport.CommittedOrgChains{
			Accounts: commitAccounts,
		})
		return dir
	}

	// 1. Archive with 16 matched members each carrying 48 valid CalendarWraps (~3.5 MiB retained
	// matched-member wraps, ~400 KiB directory.json, ~5 KiB decoded ICS).
	retainedMembersDir := buildManyMemberArchive(t, 0, 48)
	// 2. Archive with 16 matched members each carrying 64 transient non-recovery device slots
	// (~5 MiB raw member structs across the 16 members) and 1 CalendarWrap each; streaming and
	// immediate reduction must keep live memory well below 1.5 MiB.
	transientMembersDir := buildManyMemberArchive(t, 64, 1)

	// 3. Single-member archive with a large calendar JSON (~2 MiB of worker wraps) while directory,
	// member, and decoded ICS are all tiny.
	largeCalDir := t.TempDir()
	fx0 := fixtures[0]
	calFile := sealedexport.CalendarsDir + "/" + fx0.cid + ".json"
	chunkFile := sealedexport.CalendarsDir + "/" + fx0.cid + ".parts/0001.json"
	workers := make([]sealedexport.Worker, 2048)
	workerPad := bytes.Repeat([]byte("W"), 1024)
	for i := range workers {
		workers[i] = sealedexport.Worker{
			ID:      fmt.Sprintf("wk-%04d", i),
			Version: 1,
			Wrapped: workerPad,
		}
	}
	writeTestJSON(t, largeCalDir, sealedexport.ManifestFile, map[string]any{
		"org_id": org, "exported_at": now, "format": sealedexport.Format, "notice": sealedexport.Notice,
		"members": []string{fx0.uid}, "calendars": []map[string]any{{"id": fx0.cid, "file": calFile, "sealed": true}},
	})
	writeTestJSON(t, largeCalDir, sealedexport.DirectoryFile, sealedexport.Directory{
		OrgID: org, Accounts: map[string]sealedexport.AccountChains{fx0.uid: fx0.dirAcct},
	})
	writeTestJSON(t, largeCalDir, sealedexport.MemberFile(fx0.uid), sealedexport.Member{
		UserID: fx0.uid, Username: fx0.uid, Email: fx0.uid + "@example.com",
		Slots: fx0.slots, CalendarWraps: []sealedexport.Wrap{fx0.wrap},
	})
	writeTestJSON(t, largeCalDir, chunkFile, sealedexport.ObjectChunk{
		Objects: []sealedexport.Object{
			makeSealedObject(t, org, fx0.calKey, "ev-0", "uid-0", "Tiny event"),
		},
	})
	writeTestJSON(t, largeCalDir, calFile, sealedexport.Calendar{
		ID: fx0.cid, OwnerKind: "user", OwnerID: fx0.uid,
		Key: [][]byte{fx0.calCreate}, Workers: workers, ObjectFiles: []string{chunkFile}, ExportedAt: now,
	})
	signTestArchive(t, largeCalDir, signer, org, now, []string{fx0.uid}, []sealedexport.CommittedCalendar{{
		ID: fx0.cid, File: calFile, ObjectFiles: []string{chunkFile}, KeyHeads: fx0.calHeads,
	}}, sealedexport.CommittedOrgChains{
		Accounts: map[string]sealedexport.CommittedAccountChains{fx0.uid: fx0.commitAcc},
	})

	pubPath := filepath.Join(t.TempDir(), "export.pub")
	if err := os.WriteFile(pubPath, sealedexport.EncodePublicKey(signer.Public()), 0o600); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(t.TempDir(), "secret.bin")
	if err := os.WriteFile(secretPath, sharedSecret, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestOpenStructureMemorySubprocessHelper$")
	cmd.Env = append(os.Environ(),
		"KY_STRUCTMEM_RETAINED_DIR="+retainedMembersDir,
		"KY_STRUCTMEM_TRANSIENT_DIR="+transientMembersDir,
		"KY_STRUCTMEM_CALENDAR_DIR="+largeCalDir,
		"KY_STRUCTMEM_PUB="+pubPath,
		"KY_STRUCTMEM_SECRET="+secretPath,
		"GOMEMLIMIT=48MiB",
		"GOGC=20",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("structure memory subprocess failed: %v\n%s", err, out)
	}
}

func TestOpenStructureMemorySubprocessHelper(t *testing.T) {
	retainedDir := os.Getenv("KY_STRUCTMEM_RETAINED_DIR")
	transientDir := os.Getenv("KY_STRUCTMEM_TRANSIENT_DIR")
	calendarDir := os.Getenv("KY_STRUCTMEM_CALENDAR_DIR")
	pubPath := os.Getenv("KY_STRUCTMEM_PUB")
	secretPath := os.Getenv("KY_STRUCTMEM_SECRET")
	if retainedDir == "" || transientDir == "" || calendarDir == "" || pubPath == "" || secretPath == "" {
		t.Skip("helper subprocess test")
	}
	debug.SetMemoryLimit(48 << 20)
	pub, err := sealedexport.LoadPublicKey(pubPath)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. directory.json (~400 KiB) must be refused under MaxMemoryBytes = 200 KiB.
	callbacks := 0
	_, err = OpenStream(retainedDir, secret, Options{
		ExportKey: pub,
		Limits: Limits{
			MaxDecodedOutputBytes: 16 << 20,
			MaxMemoryBytes:        200 << 10,
		},
	}, func(string, Calendar) error {
		callbacks++
		return nil
	})
	if !errors.Is(err, ErrLimitExceeded) || callbacks != 0 {
		t.Fatalf("directory.json over MaxMemoryBytes=200KiB: want ErrLimitExceeded with 0 callbacks, got err=%v callbacks=%d", err, callbacks)
	}

	// 2. Retained matched-member wraps (~3.5 MiB across 16 members sharing one recovery secret)
	// must be refused under MaxMemoryBytes = 1 MiB (above directory.json, below retained members).
	callbacks = 0
	_, err = OpenStream(retainedDir, secret, Options{
		ExportKey: pub,
		Limits: Limits{
			MaxDecodedOutputBytes: 16 << 20,
			MaxMemoryBytes:        1 << 20,
		},
	}, func(string, Calendar) error {
		callbacks++
		return nil
	})
	if !errors.Is(err, ErrLimitExceeded) || callbacks != 0 {
		t.Fatalf("retained matched members over MaxMemoryBytes=1MiB: want ErrLimitExceeded with 0 callbacks, got err=%v callbacks=%d", err, callbacks)
	}

	// 3. Transient non-recovery slots (~5 MiB raw across 16 members) must be streamed and reduced
	// immediately so OpenStream succeeds under MaxMemoryBytes = 1.5 MiB and delivers all 16 calendars.
	callbacks = 0
	arch, err := OpenStream(transientDir, secret, Options{
		ExportKey: pub,
		Limits: Limits{
			MaxDecodedOutputBytes: 16 << 20,
			MaxMemoryBytes:        1536 << 10,
		},
	}, func(string, Calendar) error {
		callbacks++
		return nil
	})
	if err != nil || callbacks != 16 || len(arch.Members) != 16 {
		t.Fatalf("streaming transient member records under MaxMemoryBytes=1.5MiB failed: err=%v callbacks=%d members=%d", err, callbacks, len(arch.Members))
	}

	// 4. Large calendar JSON (~2 MiB of workers) must be refused under MaxMemoryBytes = 512 KiB.
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	callbacks = 0
	_, err = OpenStream(calendarDir, secret, Options{
		ExportKey: pub,
		Limits: Limits{
			MaxDecodedOutputBytes: 16 << 20,
			MaxMemoryBytes:        512 << 10,
		},
	}, func(string, Calendar) error {
		callbacks++
		return nil
	})
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrLimitExceeded) || callbacks != 0 {
		t.Fatalf("large calendar JSON over MaxMemoryBytes=512KiB: want ErrLimitExceeded with 0 callbacks, got err=%v callbacks=%d", err, callbacks)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 12<<20 {
		t.Fatalf("large calendar JSON rejection allocated %d bytes (>12 MiB)", delta)
	}
}

// A signed but malformed object chunk is a format error whether or not the recovery code opens its
// calendar: an unopened calendar's chunks get the same structure and object checks as an opened
// one's, instead of passing on their hash alone and ending in ErrNoMember.
func TestOpenRejectsMalformedChunkOfUnopenedCalendar(t *testing.T) {
	chunk := sealedexport.CalendarsDir + "/cal_alice.parts/1.json"
	for name, body := range map[string]string{
		"truncated":         `{"objects":[{"name":"obj-1","uid":`,
		"no objects":        `{}`,
		"null objects":      `{"objects":null}`,
		"empty object":      `{"objects":[{}]}`,
		"missing uid":       `{"objects":[{"name":"obj-1","skeleton":null}]}`,
		"duplicate name":    `{"objects":[{"name":"a","uid":"1","skeleton":null},{"name":"a","uid":"2","skeleton":null}]}`,
		"duplicate uid":     `{"objects":[{"name":"a","uid":"1","skeleton":null},{"name":"b","uid":"1","skeleton":null}]}`,
		"null object entry": `{"objects":[null]}`,
	} {
		t.Run(name, func(t *testing.T) {
			fx := buildTestArchiveAt(t, time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC), nil, nil, [][]sealedexport.Object{{{Name: "$OBJ1"}}})
			if err := os.WriteFile(filepath.Join(fx.dir, filepath.FromSlash(chunk)), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			resignFixtureCommitment(t, fx.dir, fx.signer, nil)
			for code, secret := range map[string][]byte{"unopened": bytes.Repeat([]byte{7}, 16), "opened": fx.secret} {
				if _, err := Open(fx.dir, secret, Options{ExportKey: fx.pub}); err == nil || errors.Is(err, ErrNoMember) || errors.Is(err, ErrLimitExceeded) {
					t.Fatalf("%s: Open = %v, want a format error", code, err)
				}
			}
		})
	}
}

// An unopened calendar's objects are charged to the same object limits as an opened one's, inline
// or in chunks.
func TestOpenChargesObjectLimitsOnUnopenedCalendar(t *testing.T) {
	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	two := []sealedexport.Object{{Name: "$OBJ1"}, {Name: "$OBJ2"}}
	for name, fx := range map[string]testArchiveFixture{
		"chunk":  buildTestArchiveAt(t, at, nil, nil, [][]sealedexport.Object{two}),
		"inline": buildTestArchiveAt(t, at, nil, two, nil),
	} {
		wrongCode := bytes.Repeat([]byte{7}, 16)
		if _, err := Open(fx.dir, wrongCode, Options{ExportKey: fx.pub}); !errors.Is(err, ErrNoMember) {
			t.Fatalf("%s within limits: %v, want ErrNoMember", name, err)
		}
		for limit, l := range map[string]Limits{"per calendar": {MaxObjectsPerCalendar: 1}, "total": {MaxTotalObjects: 1}} {
			if _, err := Open(fx.dir, wrongCode, Options{ExportKey: fx.pub, Limits: l}); !errors.Is(err, ErrLimitExceeded) {
				t.Fatalf("%s, %s object limit of one: %v, want ErrLimitExceeded", name, limit, err)
			}
		}
	}
}

// garbageObjects are objects whose sealed parts do not decode: each is one problem when opened.
func garbageObjects(n int) []sealedexport.Object {
	objs := make([]sealedexport.Object, n)
	for i := range objs {
		objs[i] = sealedexport.Object{Name: fmt.Sprintf("bad-%04d", i), UID: fmt.Sprintf("uid-bad-%04d", i), Skeleton: []byte("x"), Sealed: []byte("not parts")}
	}
	return objs
}

// Calendar status never depends on the shared diagnostic cap: a calendar that fails after its
// member's cap is used up is still listed as not recovered, and a partly recovered calendar's
// Missing counts every object that did not open, not just those whose text fits.
func TestOpenCalendarStatusSurvivesDiagnosticCap(t *testing.T) {
	over := sealedexport.MaxDiagnosticsPerHolder + 44
	fx := buildSharedCodeArchive(t, func(org string, key *ck.CalendarKey) []sealedexport.Object {
		objs := garbageObjects(over)
		for i := 0; i < 1030; i++ {
			objs = append(objs, makeTZObject(t, org, key, i, fmt.Sprintf("BOMB%04d", i)))
		}
		return objs
	}, func(org string, key *ck.CalendarKey) []sealedexport.Object {
		return append(garbageObjects(over), makeSealedObject(t, org, key, "b1", "uid-b1", "Bob event"))
	})
	arch, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub})
	if err != nil {
		t.Fatal(err)
	}
	alice, bob := arch.Members[0], arch.Members[1]
	if len(alice.Calendars) != 0 || len(alice.NotRecovered) != 1 || !strings.HasPrefix(alice.NotRecovered[0], "cal_alice: ") {
		t.Fatalf("alice: calendars %d, not recovered %q", len(alice.Calendars), alice.NotRecovered)
	}
	if len(bob.Calendars) != 1 || bob.Calendars[0].Items != 1 || bob.Calendars[0].Missing != over || len(bob.Calendars[0].Problems) > sealedexport.MaxDiagnosticsPerHolder+1 {
		t.Fatalf("bob: %d calendars, items %d, missing %d, %d problems", len(bob.Calendars), bob.Calendars[0].Items, bob.Calendars[0].Missing, len(bob.Calendars[0].Problems))
	}
}

// Resolving previous account keys is linear in the number of records whatever their order: a
// chain listed oldest first, where each record opens only after the one after it, does not
// re-decode every record once per key it opens.
func TestResolvePreviousKeysIsLinearInChainLength(t *testing.T) {
	kp, err := ck.NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	devSign, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	work := func(n int) int {
		var prev []sealedexport.PreviousKey
		for older := 1; older < n; older++ {
			rec, err := ck.NewRecord(ck.TypePreviousKey, "default", []byte("usr_alice"), []byte(strconv.Itoa(older)),
				kp.PublicKey(), []byte(strconv.Itoa(older+1)), make([]byte, 32))
			if err != nil {
				t.Fatal(err)
			}
			if err := rec.Sign(ck.SignerRef{Kind: ck.SignerDevice, ID: "usr_alice", Version: "dev-alice"}, devSign); err != nil {
				t.Fatal(err)
			}
			prev = append(prev, sealedexport.PreviousKey{Record: rec.Encode()})
		}
		keys := map[uint64]*ck.KeyPair{uint64(n): kp}
		steps := 0
		decode := func(b []byte) (ck.Record, error) {
			steps++
			return ck.DecodeRecord(b)
		}
		open := func(*ck.KeyPair, ck.Record, []byte) (*ck.KeyPair, error) {
			steps++
			return kp, nil
		}
		b := &budget{limits: DefaultLimits()}
		if err := resolvePreviousKeys(prev, keys, &memLease{b: b}, decode, open); err != nil {
			t.Fatal(err)
		}
		if len(keys) != n {
			t.Fatalf("resolved %d of %d key versions", len(keys), n)
		}
		return steps
	}
	small, large := work(200), work(400)
	if large > small*5/2 {
		t.Fatalf("doubling the chain from 200 to 400 records took %d steps instead of %d: not linear", large, small)
	}
}

// A calendar whose key chain does not verify is reported as not recovered to a member who holds a
// key for it, not filed with the calendars that member has no key for.
func TestOpenReportsUnverifiedChainAsNotRecoveredForKeyHolder(t *testing.T) {
	fx := buildTestArchiveAt(t, time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC), nil, []sealedexport.Object{{Name: "$OBJ1"}}, nil)
	b, err := os.ReadFile(filepath.Join(fx.dir, filepath.FromSlash(fx.calFile)))
	if err != nil {
		t.Fatal(err)
	}
	var cal sealedexport.Calendar
	if err := json.Unmarshal(b, &cal); err != nil {
		t.Fatal(err)
	}
	cal.Key = nil
	writeTestJSON(t, fx.dir, fx.calFile, cal)
	resignFixtureCommitment(t, fx.dir, fx.signer, func(c *sealedexport.Commitment) { c.Calendars[0].KeyHeads = nil })
	arch, err := Open(fx.dir, fx.secret, Options{ExportKey: fx.pub})
	if err != nil {
		t.Fatal(err)
	}
	m := arch.Members[0]
	if len(m.Calendars) != 0 || len(m.Unopened) != 0 || len(m.NotRecovered) != 1 || m.NotRecovered[0] != fx.calID+": its key chain does not verify" {
		t.Fatalf("calendars %+v, unopened %q, not recovered %q", m.Calendars, m.Unopened, m.NotRecovered)
	}
}
