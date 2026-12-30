package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/calexport"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/openexport"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

type sealedMember struct {
	user      *store.User
	dev       *contentkey.VerifiedDevice
	bundleRec contentkey.Record
	deviceRec contentkey.Record
	calCreate contentkey.Record
	secret    []byte
	code      string
	cal       string
	key       *contentkey.CalendarKey
}

// enrollSealed enrolls id the way a client does (verified device, recovery slot, personal calendar
// with sealed metadata) and stores one sealed event, "Secret <id> dentist".
func enrollSealed(t *testing.T, st store.Store, id string) sealedMember {
	t.Helper()
	ctx, org := context.Background(), store.DefaultOrg
	u := &store.User{ID: "usr_" + id, Username: id, Email: id + "@example.com", Role: "user", Status: "active", SSOProvider: "local"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	cal := "cal_" + id
	dev, res, err := contentkey.EnrollVerified(contentkey.VerifiedEnrollIn{Org: string(org), Account: u.ID, Email: u.Email,
		DeviceID: "dev-" + id, ClientKind: "bridge", DeviceSlotID: "sd-" + id, RecoverySlotID: "sr-" + id,
		PersonalCalendarID: cal, DefaultTaskListID: "tasks_" + id})
	if err != nil {
		t.Fatal(err)
	}
	e := st.E2EE()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(e.AppendChainRecord(ctx, org, store.AppendChainRequest{ChainKind: "device", ScopeID: u.ID, Record: res.DeviceRecord.Encode()}))
	for _, s := range res.Slots {
		must(e.AppendChainRecord(ctx, org, store.AppendChainRequest{ChainKind: "slot", ScopeID: u.ID, Record: s.Descriptor.Encode(),
			SlotUpserts: []store.E2EEKeySlot{{UserID: u.ID, SlotID: s.Slot.ID, Kind: s.Slot.Kind, Wrapped: s.Wrapped, PublicKey: s.Slot.PublicKey,
				AccountWrap: s.AccountWrapBytes, AccountKeyVersion: 1, AccountWrapRecord: s.AccountWrap.Encode()}}}))
	}
	must(e.AppendChainRecord(ctx, org, store.AppendChainRequest{ChainKind: "bundle", ScopeID: u.ID, Record: res.Bundle.Encode(),
		AccountKey: &store.E2EEKeyVersion{ScopeID: u.ID, Version: dev.AccountVer, PublicKey: dev.AccountKey.PublicKey()}}))
	pc := res.PersonalCalendar
	meta, err := pc.Key.SealCalendarMeta(string(org), "Calendar of "+id, "")
	must(err)
	must(e.CreateSealedCalendar(ctx, org, &store.Calendar{ID: cal, OwnerKind: "user", OwnerID: u.ID, Slug: "personal", Components: []string{"VEVENT"}},
		meta, pc.CreateRecord.Encode(), pc.SelfWrapRecord.Encode(), pc.SelfWrapBytes, 50))

	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:ev-" + id + "\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\nSUMMARY:Secret " + id + " dentist\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	sk, base, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
	must(err)
	plain, err := skeleton.EncodeBase(base, 0)
	must(err)
	part, err := pc.Key.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, "ev-"+id, plain)
	must(err)
	sealed, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
	must(err)
	_, err = e.PutSealedObject(ctx, org, &store.CalendarObject{CalendarID: cal, Name: "obj-" + id, UID: "ev-" + id, Component: "VEVENT", Data: sk, Sealed: sealed}, "", true, nil, store.OwnerLimits{})
	must(err)
	return sealedMember{user: u, dev: dev, bundleRec: res.Bundle, deviceRec: *res.DeviceRecord, calCreate: pc.CreateRecord,
		secret: res.RecoverySecret, code: res.RecoveryCode, cal: cal, key: pc.Key}
}

func exportSealed(t *testing.T, st store.Store) (string, *hybridsig.PrivateKey, openexport.Options) {
	t.Helper()
	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "export")
	if _, err := exportOrg(context.Background(), st, store.DefaultOrg, out, time.Now().UTC(), signer); err != nil {
		t.Fatalf("export-org: %v", err)
	}
	return out, signer, openexport.Options{ExportKey: signer.Public()}
}

// resignExportCommitment updates commitment.json's file hashes (and optional commitment mutations)
// and re-signs it with signer, allowing tests to verify defense-in-depth inside openexport even
// when an archive has been signed by an export key.
func resignExportCommitment(t *testing.T, dir string, signer *hybridsig.PrivateKey, mutate func(*sealedexport.Commitment)) {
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
	out, err := json.MarshalIndent(c, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, sealedexport.CommitmentFile), append(out, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// An export-org archive of sealed calendars opens on a client with the member's recovery code,
// holds no content the server could read, and says it is ciphertext. Another member's code opens
// none of it.
func TestExportOrgSealedArchiveOpensWithRecoveryCode(t *testing.T) {
	st := openBootstrapStore(t)
	alice, bob := enrollSealed(t, st, "alice"), enrollSealed(t, st, "bob")
	out, _, opts := exportSealed(t, st)

	var man struct {
		Format, Notice string
		Calendars      []struct {
			ID     string
			Sealed bool
			Items  int
		}
	}
	b, err := os.ReadFile(filepath.Join(out, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &man); err != nil || man.Format != sealedexport.Format || !strings.Contains(man.Notice, "ciphertext") {
		t.Fatalf("manifest does not say it is sealed: %+v %v", man, err)
	}
	for _, c := range man.Calendars {
		if !c.Sealed || c.Items != 1 {
			t.Fatalf("calendar %s listed as %+v", c.ID, c)
		}
	}
	// No file of the archive holds a title, a calendar name or a .ics of content.
	err = filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.HasSuffix(p, ".ics") {
			t.Errorf("a sealed archive wrote %s", p)
		}
		data, _ := os.ReadFile(p)
		if bytes.Contains(data, []byte("dentist")) || bytes.Contains(data, []byte("Calendar of")) {
			t.Errorf("%s holds readable content", p)
		}
		if fi, _ := d.Info(); fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is %v", p, fi.Mode())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	arch, err := openexport.Open(out, alice.secret, opts)
	if err != nil || len(arch.Members) != 1 || arch.Members[0].UserID != alice.user.ID {
		t.Fatalf("alice's code: %+v %v", arch, err)
	}
	if arch.OrgID != string(store.DefaultOrg) || arch.ExportedAt.IsZero() {
		t.Fatalf("missing archive org/export time: %+v", arch)
	}
	res := arch.Members
	if len(res[0].Calendars) != 1 || res[0].Calendars[0].ID != alice.cal || res[0].Calendars[0].Name != "Calendar of alice" || len(res[0].Calendars[0].Problems) != 0 {
		t.Fatalf("alice's calendars: %+v", res[0])
	}
	if ics := string(res[0].Calendars[0].ICS); !strings.Contains(ics, "SUMMARY:Secret alice dentist") || strings.Contains(ics, "bob") {
		t.Fatalf("alice's ICS: %s", ics)
	}
	if len(res[0].Unopened) != 1 || !strings.HasPrefix(res[0].Unopened[0], bob.cal+":") {
		t.Fatalf("bob's calendar is not alice's to open: %v", res[0].Unopened)
	}
	if _, err := openexport.Open(out, bytes.Repeat([]byte{7}, 16), opts); !errors.Is(err, openexport.ErrNoMember) {
		t.Fatalf("a wrong code opened something: %v", err)
	}
}

// A calendar key chain the server cut or altered is refused, not opened on faith.
func TestOpenExportRefusesAnAlteredChain(t *testing.T) {
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	out, signer, opts := exportSealed(t, st)
	f := filepath.Join(out, filepath.FromSlash(sealedexport.CalendarFile("cal_alice")))
	var cal sealedexport.Calendar
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cal); err != nil || len(cal.Key) == 0 {
		t.Fatal(err)
	}
	cal.Key[0][len(cal.Key[0])-1] ^= 1 // a signature byte
	if b, err = json.Marshal(cal); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, b, 0o600); err != nil {
		t.Fatal(err)
	}
	// First: tampering without re-signing fails commitment verification.
	if _, err := openexport.Open(out, alice.secret, opts); err == nil {
		t.Fatal("tampered calendar file passed commitment verification")
	}
	// Second: even if re-signed with the original key head, head verification refuses it.
	resignExportCommitment(t, out, signer, nil)
	if _, err := openexport.Open(out, alice.secret, opts); err == nil {
		t.Fatal("altered key chain passed committed head check")
	}
	// Third: even if a compromised exporter commits empty key heads, the client still refuses to
	// open the calendar, and reports it as not recovered to Alice, who holds a key for it.
	resignExportCommitment(t, out, signer, func(c *sealedexport.Commitment) {
		c.Calendars[0].KeyHeads = nil
	})
	arch, err := openexport.Open(out, alice.secret, opts)
	if err != nil || len(arch.Members[0].Calendars) != 0 || len(arch.Members[0].NotRecovered) != 1 {
		t.Fatalf("an altered key chain opened: %+v %v", arch, err)
	}
}

// A sealed part the member's keys cannot open is reported, never dropped from a calendar that
// then looks whole.
func TestOpenExportReportsAnObjectThatDoesNotOpen(t *testing.T) {
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	out, signer, opts := exportSealed(t, st)
	f := filepath.Join(out, filepath.FromSlash(sealedexport.CalendarFile("cal_alice")))
	var cal sealedexport.Calendar
	b, _ := os.ReadFile(f)
	if err := json.Unmarshal(b, &cal); err != nil {
		t.Fatal(err)
	}
	cal.Objects[0].Sealed[len(cal.Objects[0].Sealed)-1] ^= 1
	b, _ = json.Marshal(cal)
	if err := os.WriteFile(f, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openexport.Open(out, alice.secret, opts); err == nil {
		t.Fatal("un-resigned object mutation passed commitment verification")
	}
	resignExportCommitment(t, out, signer, nil)
	arch, err := openexport.Open(out, alice.secret, opts)
	if err != nil || len(arch.Members[0].Calendars) != 1 || len(arch.Members[0].Calendars[0].Problems) != 1 {
		t.Fatalf("a part that does not open was not reported: %+v %v", arch, err)
	}
}

// A server-written part under a worker key (a feed) opens from the worker key row the archive
// carries, and its item is untrusted: no holder wrote it.
func TestOpenExportOpensWorkerKeyParts(t *testing.T) {
	st := openBootstrapStore(t)
	ctx, org := context.Background(), string(store.DefaultOrg)
	alice := enrollSealed(t, st, "alice")
	wk, err := contentkey.NewWorkerKey()
	if err != nil {
		t.Fatal(err)
	}
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:feed-1\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261211T090000Z\r\nDTEND:20261211T100000Z\r\nSUMMARY:Feed holiday\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	sk, base, err := skeleton.SplitV2([]byte(raw), "feed")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := skeleton.EncodeBase(base, 0)
	if err != nil {
		t.Fatal(err)
	}
	part, err := wk.SealV2(org, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "feed"}, alice.cal, 1, "feed-1", plain)
	if err != nil {
		t.Fatal(err)
	}
	sealed, _ := contentkey.EncodePartsV2([]contentkey.PartV2{part})
	wrapped, err := wk.WrapForV2(org, alice.cal, 1, alice.key.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, &store.CalendarObject{CalendarID: alice.cal, Name: "feed-1", UID: "feed-1", Component: "VEVENT",
		Data: sk, Sealed: sealed, WriterID: alice.user.ID, WorkerKey: &store.WorkerWrap{ID: wk.ID, Version: 1, Wrapped: wrapped}}, "", true, nil, store.OwnerLimits{}); err != nil {
		t.Fatal(err)
	}
	dir, _, opts := exportSealed(t, st)
	arch, err := openexport.Open(dir, alice.secret, opts)
	if err != nil || len(arch.Members[0].Calendars) != 1 || len(arch.Members[0].Calendars[0].Problems) != 0 || arch.Members[0].Calendars[0].Items != 2 {
		t.Fatalf("worker part: %+v %v", arch, err)
	}
	if !strings.Contains(string(arch.Members[0].Calendars[0].ICS), "Feed holiday") {
		t.Fatalf("the worker part did not open:\n%s", arch.Members[0].Calendars[0].ICS)
	}
}

// The command opens an archive from the recovery code on standard input with an authorized export
// public key, shows the verified org and export time, writes 0600 files and a report, and refuses
// missing/wrong export keys, wrong org, replayed export times, a wrong code, an existing output
// directory, and a code on the command line.
func TestOpenExportCommand(t *testing.T) {
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	in, signer, _ := exportSealed(t, st)
	pubFile := filepath.Join(t.TempDir(), "export.pub")
	if err := os.WriteFile(pubFile, sealedexport.EncodePublicKey(signer.Public()), 0o644); err != nil {
		t.Fatal(err)
	}
	otherSigner, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	otherPubFile := filepath.Join(t.TempDir(), "other.pub")
	if err := os.WriteFile(otherPubFile, sealedexport.EncodePublicKey(otherSigner.Public()), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "open-export")
	if out, err := exec.Command("go", "build", "-o", bin, "../kycalendar-open-export").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	code := alice.code
	run := func(stdin string, args ...string) (string, error) {
		c := exec.Command(bin, args...)
		c.Stdin = strings.NewReader(stdin)
		b, err := c.CombinedOutput()
		return string(b), err
	}
	out := filepath.Join(t.TempDir(), "opened")
	output, err := run(code+"\n", "-in", in, "-out", out, "-export-key", pubFile, "-org", string(store.DefaultOrg), "-recovery-code", "-")
	if err != nil {
		t.Fatalf("open: %v\n%s", err, output)
	}
	if !strings.Contains(output, "org "+string(store.DefaultOrg)) || !strings.Contains(output, "exported at ") {
		t.Fatalf("expected verified org and export time in stdout, got:\n%s", output)
	}
	ics := filepath.Join(out, "usr_alice", "cal_alice.ics")
	if b, err := os.ReadFile(ics); err != nil || !strings.Contains(string(b), "Secret alice dentist") {
		t.Fatalf("opened file: %v", err)
	}
	if fi, _ := os.Stat(ics); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	repBytes, err := os.ReadFile(filepath.Join(out, "usr_alice", "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(repBytes), `"org_id": "`+string(store.DefaultOrg)+`"`) || !strings.Contains(string(repBytes), `"exported_at":`) {
		t.Fatalf("report.json missing org_id/exported_at:\n%s", repBytes)
	}
	if _, err := run(code+"\n", "-in", in, "-out", out, "-export-key", pubFile, "-recovery-code", "-"); err == nil {
		t.Fatal("wrote over an existing directory")
	}
	if _, err := run(code+"\n", "-in", in, "-out", filepath.Join(t.TempDir(), "nokey"), "-recovery-code", "-"); err == nil {
		t.Fatal("opened archive without -export-key")
	}
	if _, err := run(code+"\n", "-in", in, "-out", filepath.Join(t.TempDir(), "wrongkey"), "-export-key", otherPubFile, "-recovery-code", "-"); err == nil {
		t.Fatal("opened archive with unauthorized -export-key")
	}
	if _, err := run(code+"\n", "-in", in, "-out", filepath.Join(t.TempDir(), "wrongorg"), "-export-key", pubFile, "-org", "other-org", "-recovery-code", "-"); err == nil {
		t.Fatal("opened archive with mismatched -org")
	}
	future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	if _, err := run(code+"\n", "-in", in, "-out", filepath.Join(t.TempDir(), "stale"), "-export-key", pubFile, "-not-before", future, "-recovery-code", "-"); err == nil {
		t.Fatal("opened replayed archive older than -not-before")
	}
	if _, err := run("AAAA-AAAA-AAAA-AAAA-AAAAA-AAAAA\n", "-in", in, "-out", filepath.Join(t.TempDir(), "x"), "-export-key", pubFile, "-recovery-code", "-"); err == nil {
		t.Fatal("a wrong code opened the archive")
	}
	if _, err := run("", "-in", in, "-out", filepath.Join(t.TempDir(), "y"), "-export-key", pubFile, "-recovery-code", code); err == nil {
		t.Fatal("accepted a recovery code on the command line")
	}
}

// A calendar whose name key version the member does not hold is reported, not exported as
// a nameless calendar that looks whole.
func TestOpenExportReportsMetadataItCannotOpen(t *testing.T) {
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	out, signer, opts := exportSealed(t, st)
	f := filepath.Join(out, filepath.FromSlash(sealedexport.CalendarFile("cal_alice")))
	var cal sealedexport.Calendar
	b, _ := os.ReadFile(f)
	if err := json.Unmarshal(b, &cal); err != nil {
		t.Fatal(err)
	}
	cal.SealedMetadata[len(cal.SealedMetadata)-1] ^= 1
	b, _ = json.Marshal(cal)
	if err := os.WriteFile(f, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openexport.Open(out, alice.secret, opts); err == nil {
		t.Fatal("un-resigned metadata mutation passed commitment check")
	}
	resignExportCommitment(t, out, signer, nil)
	arch, err := openexport.Open(out, alice.secret, opts)
	if err != nil || len(arch.Members[0].Calendars) != 1 || len(arch.Members[0].Calendars[0].Problems) != 1 || !strings.Contains(arch.Members[0].Calendars[0].Problems[0], "name and description") {
		t.Fatalf("metadata that does not open was not reported: %+v %v", arch, err)
	}
}

// Two members whose IDs sanitize to the same file name both open: member files are named by a hash
// of the ID, not by a name an exporter has to make unique.
func TestOpenExportOpensMembersWhoseIDsSanitizeAlike(t *testing.T) {
	st := openBootstrapStore(t)
	a, b := enrollSealed(t, st, "x y"), enrollSealed(t, st, "x_y")
	out, _, opts := exportSealed(t, st)
	for _, m := range []sealedMember{a, b} {
		arch, err := openexport.Open(out, m.secret, opts)
		if err != nil || len(arch.Members) != 1 || arch.Members[0].UserID != m.user.ID || len(arch.Members[0].Calendars) != 1 || len(arch.Members[0].Calendars[0].Problems) != 0 {
			t.Fatalf("%s: %+v %v", m.user.ID, arch, err)
		}
	}
}

// A skeleton-only object carrying properties outside the EE3 readable set is reported and excluded
// from the opened calendar; a valid skeleton-only object still merges cleanly.
func TestOpenExportRejectsForgedSkeletonOnlyObject(t *testing.T) {
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	out, signer, opts := exportSealed(t, st)
	f := filepath.Join(out, filepath.FromSlash(sealedexport.CalendarFile("cal_alice")))
	var cal sealedexport.Calendar
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cal); err != nil {
		t.Fatal(err)
	}
	forgedSkel := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:forged-uid\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261212T090000Z\r\nDTEND:20261212T100000Z\r\nSUMMARY:Forged meeting\r\nDESCRIPTION:Injected content\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	validSkel := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:skel-ok\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261213T090000Z\r\nDTEND:20261213T100000Z\r\nSTATUS:CONFIRMED\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	cal.Objects = append(cal.Objects,
		sealedexport.Object{Name: "forged-skel", UID: "forged-uid", Skeleton: []byte(forgedSkel)},
		sealedexport.Object{Name: "valid-skel", UID: "skel-ok", Skeleton: []byte(validSkel)},
	)
	b, err = json.Marshal(cal)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openexport.Open(out, alice.secret, opts); err == nil {
		t.Fatal("un-resigned forged skeleton mutation passed commitment check")
	}
	resignExportCommitment(t, out, signer, nil)

	arch, err := openexport.Open(out, alice.secret, opts)
	if err != nil || len(arch.Members) != 1 || len(arch.Members[0].Calendars) != 1 {
		t.Fatalf("open: %+v %v", arch, err)
	}
	got := arch.Members[0].Calendars[0]
	if len(got.Problems) != 1 || !strings.Contains(got.Problems[0], "forged-skel") {
		t.Fatalf("expected forged skeleton-only object to be reported, got problems=%v", got.Problems)
	}
	ics := string(got.ICS)
	if strings.Contains(ics, "Forged meeting") || strings.Contains(ics, "Injected content") || strings.Contains(ics, "forged-uid") {
		t.Fatalf("forged skeleton-only object leaked into opened ICS:\n%s", ics)
	}
	if got.Items != 2 || !strings.Contains(ics, "Secret alice dentist") || !strings.Contains(ics, "UID:skel-ok") {
		t.Fatalf("expected valid sealed + valid skeleton-only objects to open (items=%d):\n%s", got.Items, ics)
	}
}

// An object containing an inbox-key part is reported explicitly and excluded from the opened ICS.
func TestOpenExportReportsInboxPart(t *testing.T) {
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	out, signer, opts := exportSealed(t, st)
	f := filepath.Join(out, filepath.FromSlash(sealedexport.CalendarFile("cal_alice")))
	var cal sealedexport.Calendar
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cal); err != nil {
		t.Fatal(err)
	}
	skel := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:inbox-uid\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261214T090000Z\r\nDTEND:20261214T100000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	inboxSealed, err := contentkey.EncodePartsV2([]contentkey.PartV2{
		{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefInbox, KeyVersion: 1, Provenance: "client", Sealed: []byte("inbox-ciphertext")},
	})
	if err != nil {
		t.Fatal(err)
	}
	cal.Objects = append(cal.Objects, sealedexport.Object{Name: "inbox-obj", UID: "inbox-uid", Skeleton: []byte(skel), Sealed: inboxSealed})
	b, err = json.Marshal(cal)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openexport.Open(out, alice.secret, opts); err == nil {
		t.Fatal("un-resigned inbox part mutation passed commitment check")
	}
	resignExportCommitment(t, out, signer, nil)
	arch, err := openexport.Open(out, alice.secret, opts)
	if err != nil || len(arch.Members) != 1 || len(arch.Members[0].Calendars) != 1 {
		t.Fatalf("open: %+v %v", arch, err)
	}
	got := arch.Members[0].Calendars[0]
	if len(got.Problems) != 1 || !strings.Contains(got.Problems[0], "inbox-obj") || !strings.Contains(got.Problems[0], "inbox-key") {
		t.Fatalf("expected inbox-key problem, got %v", got.Problems)
	}
	if got.Items != 1 || strings.Contains(string(got.ICS), "inbox-uid") {
		t.Fatalf("inbox-part object should not be merged into ICS (items=%d)", got.Items)
	}
}

// A concurrent calendar key rotation and v2 object write committed after the export begins must
// not produce a torn archive (v1 chain + v2 object): export-org reads chains, objects and wraps
// from one database snapshot.
func TestExportOrgSealedSnapshotIgnoresConcurrentRotation(t *testing.T) {
	ctx, org := context.Background(), store.DefaultOrg
	cfg := testdb.Config(t)
	st1, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st1.Close()
	st2, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	alice := enrollSealed(t, st1, "alice")

	// Prepare a genuine calendar key rotation v1 -> v2 + a v2-sealed event to commit concurrently
	// from st2 right between reading the calendar key chain and reading its objects.
	bc := contentkey.VerifyBundles(string(org), alice.user.ID, []contentkey.Record{alice.bundleRec})
	dc := contentkey.VerifyDeviceChain(string(org), alice.user.ID, bc.Identities, []contentkey.Record{alice.deviceRec})
	dir := contentkey.Directory{alice.user.ID: {Bundles: bc, Devices: dc}}
	kc := contentkey.VerifyKeyChain(string(org), contentkey.KeyChainIn{Scope: "calendar", ID: alice.cal, Owner: alice.user.ID, Dir: dir}, []contentkey.Record{alice.calCreate})
	plan, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{
		Dev: alice.dev, CalendarID: alice.cal, Owner: alice.user.ID, Chain: kc, Dir: dir,
	})
	if err != nil {
		t.Fatalf("PlanCalendarRotate: %v", err)
	}
	rawV2 := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:ev-v2\r\nDTSTAMP:20261202T000000Z\r\nDTSTART:20261215T090000Z\r\nDTEND:20261215T100000Z\r\nSUMMARY:Rotated v2 secret\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	skV2, baseV2, err := skeleton.SplitV2([]byte(rawV2), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	plainV2, err := skeleton.EncodeBase(baseV2, 0)
	if err != nil {
		t.Fatal(err)
	}
	partV2, err := plan.CalendarKey.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, "ev-v2", plainV2)
	if err != nil {
		t.Fatal(err)
	}
	sealedV2, err := contentkey.EncodePartsV2([]contentkey.PartV2{partV2})
	if err != nil {
		t.Fatal(err)
	}

	var rotateErr error
	rotated := false
	prevHook := afterSealedChainRead
	afterSealedChainRead = func() {
		if rotated {
			return
		}
		rotated = true
		var wraps []store.E2EECalendarWrap
		for _, w := range plan.Wraps {
			wraps = append(wraps, store.E2EECalendarWrap{
				CalendarID: alice.cal, Version: uint64(plan.CalendarKey.Version()), UserID: w.TargetID,
				WrappedSeed: w.Ciphertext, WrapperID: alice.user.ID, WrapperDevice: alice.dev.DeviceID, WrapRecord: w.Record.Encode(),
			})
		}
		if err := st2.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{
			ChainKind: "calendar", ScopeID: alice.cal, Record: plan.Record.Encode(),
			CalendarKey:   &store.E2EEKeyVersion{ScopeID: alice.cal, Version: uint64(plan.CalendarKey.Version()), PublicKey: plan.CalendarKey.PublicKey()},
			CalendarWraps: wraps,
		}); err != nil {
			rotateErr = err
			return
		}
		if _, err := st2.E2EE().PutSealedObject(ctx, org, &store.CalendarObject{
			CalendarID: alice.cal, Name: "obj-v2", UID: "ev-v2", Component: "VEVENT", Data: skV2, Sealed: sealedV2,
		}, "", true, nil, store.OwnerLimits{}); err != nil {
			rotateErr = err
		}
	}
	t.Cleanup(func() { afterSealedChainRead = prevHook })

	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "export-snap")
	if _, err := exportOrg(ctx, st1, org, out, time.Now().UTC(), signer); err != nil {
		t.Fatalf("exportOrg: %v", err)
	}
	if !rotated {
		t.Fatal("afterSealedChainRead hook did not fire")
	}
	if rotateErr != nil {
		t.Fatalf("concurrent rotation via second handle failed: %v", rotateErr)
	}

	// The archive must open cleanly with 0 problems (pre-rotation snapshot: v1 chain + v1 object).
	arch, err := openexport.Open(out, alice.secret, openexport.Options{ExportKey: signer.Public()})
	if err != nil || len(arch.Members) != 1 || len(arch.Members[0].Calendars) != 1 {
		t.Fatalf("open snapshot export: %+v %v", arch, err)
	}
	got := arch.Members[0].Calendars[0]
	if len(got.Problems) != 0 {
		t.Fatalf("snapshot export had torn-read problems: %v", got.Problems)
	}
	if !strings.Contains(string(got.ICS), "Secret alice dentist") {
		t.Fatalf("missing v1 object in snapshot ICS:\n%s", got.ICS)
	}
}

// A holderless non-personal calendar whose group was deleted remains recoverable in export-org
// through eligible former handover wraps and the tombstoned group's chains, while members removed
// prior to group deletion and non-members remain excluded (EE6).
func TestExportOrgSealedDeletedGroupHandover(t *testing.T) {
	st := openBootstrapStore(t)
	ctx, org := context.Background(), store.DefaultOrg
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	adm := enrollSealed(t, st, "adm")
	alice := enrollSealed(t, st, "alice")
	carol := enrollSealed(t, st, "carol")
	bob := enrollSealed(t, st, "bob")

	dir := contentkey.Directory{}
	for _, m := range []sealedMember{adm, alice, carol, bob} {
		bc := contentkey.VerifyBundles(string(org), m.user.ID, []contentkey.Record{m.bundleRec})
		dc := contentkey.VerifyDeviceChain(string(org), m.user.ID, bc.Identities, []contentkey.Record{m.deviceRec})
		dir[m.user.ID] = &contentkey.Account{Bundles: bc, Devices: dc}
	}
	pinContact := func(self, other sealedMember) *contentkey.PinState {
		b, ok := dir[other.user.ID].Bundles.Head()
		if !ok {
			t.Fatalf("no bundle head for %s", other.user.ID)
		}
		cid := contentkey.ChainID("bundle", other.user.ID)
		chains := map[string]map[[32]byte]contentkey.Record{string(cid): {b.Hash(): b}}
		ev := contentkey.HeadEvidence(cid, b)
		k := contentkey.PinKey(contentkey.PinContact, []byte(other.user.ID), []byte(strconv.FormatUint(b.FieldInt("identity key version"), 10)), b.Field("identity public key"))
		val, err := contentkey.EncodeHashes(b.Hash())
		must(err)
		p := &contentkey.PinPayload{
			Changes:  []contentkey.PinChange{{Key: k, Op: "set", Value: val, Evidence: [][32]byte{ev.Hash()}}},
			Evidence: []contentkey.PinEvidence{ev},
		}
		plain, err := p.Encode()
		must(err)
		_, ph, err := contentkey.SealPins(self.dev.AccountKey.PublicKey(), string(org), self.user.ID, self.dev.AccountVer, 1, plain)
		must(err)
		emptyH, err := contentkey.EncodeHashes()
		must(err)
		rec, err := contentkey.NewRecord(contentkey.TypePins, string(org), []byte(self.user.ID), []byte("1"), emptyH, ph[:])
		must(err)
		must(rec.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: self.dev.Account, Version: self.dev.DeviceID}, self.dev.DeviceSign))
		states, refused := contentkey.FoldPins(string(org), self.user.ID, []contentkey.PinRecord{{Record: rec, Payload: p, Mode: contentkey.PinFull}}, mapPinChains(chains))
		if len(refused) != 0 {
			t.Fatalf("FoldPins refused: %v", refused)
		}
		return states[rec.Hash()]
	}
	alicePins := pinContact(alice, carol)

	// Org root + group g1 with alice and carol.
	gen, err := contentkey.PlanOrgRootGenesis(adm.dev, dir[adm.user.ID].Bundles, "confirm", 0, nil)
	must(err)
	must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{ChainKind: "org-root", ScopeID: string(org), Record: gen.Encode()}))
	root := contentkey.VerifyOrgRoot(string(org), dir, nil, []contentkey.Record{gen})

	const g1 = "grp_ho_del"
	must(st.Groups().CreateGroup(ctx, &store.Group{ID: g1, DisplayName: "Deleted Team", OrgID: org}))
	aBnd, _ := dir[alice.user.ID].Bundles.Head()
	cBnd, _ := dir[carol.user.ID].Bundles.Head()
	r1, err := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: adm.dev, GroupID: g1, Root: root, Dir: dir, MemberAccount: alice.user.ID, MemberBundle: aBnd})
	must(err)
	must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{ChainKind: "roster", ScopeID: g1, Record: r1.Encode()}))
	roster := contentkey.VerifyRoster(string(org), g1, dir, root, []contentkey.Record{r1})
	r2, err := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: alice.dev, GroupID: g1, Roster: roster, Root: root, Dir: dir, MemberAccount: carol.user.ID, MemberBundle: cBnd})
	must(err)
	must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{ChainKind: "roster", ScopeID: g1, Record: r2.Encode()}))
	roster = contentkey.VerifyRoster(string(org), g1, dir, root, []contentkey.Record{r1, r2})

	gk1, err := contentkey.PlanGroupCreate(alice.dev, g1, roster, root, dir, alicePins)
	must(err)
	var gWraps []store.E2EEGroupWrap
	for _, w := range gk1.Wraps {
		gWraps = append(gWraps, store.E2EEGroupWrap{
			GroupID: g1, Version: 1, UserID: w.TargetID, WrappedSeed: w.Ciphertext,
			WrapperID: alice.user.ID, WrapperDevice: alice.dev.DeviceID, WrapRecord: w.Record.Encode(),
		})
	}
	must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{
		ChainKind: "group", ScopeID: g1, Record: gk1.Record.Encode(),
		GroupKey:   &store.E2EEKeyVersion{ScopeID: g1, Version: 1, PublicKey: gk1.GroupKey.PublicKey()},
		GroupWraps: gWraps,
	}))
	gChain := contentkey.VerifyKeyChain(string(org), contentkey.KeyChainIn{Scope: "group", ID: g1, Dir: dir, Authority: roster}, []contentkey.Record{gk1.Record})

	// Create non-personal group calendar granted to g1 and sealed under calendar key v1.
	const calID = "cal_ho_team"
	must(st.Calendars().CreateCalendar(ctx, &store.Calendar{
		ID: calID, OrgID: org, OwnerKind: "group", OwnerID: calID, Slug: calID, Components: []string{"VEVENT"},
	}, 0))
	rosters := map[string]*contentkey.AuthChain{g1: roster}
	gr1, err := contentkey.PlanGrant(contentkey.GrantIn{
		Dev: adm.dev, CalendarID: calID, Root: root, Rosters: rosters,
		TargetKind: "group", TargetID: g1, Role: "editor", ConfirmedBootstrap: true,
	})
	must(err)
	must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{ChainKind: "grant", ScopeID: calID, Record: gr1.Encode()}))
	grants := contentkey.VerifyGrants(string(org), contentkey.Grants{Calendar: calID, Dir: dir, Root: root, Rosters: rosters}, []contentkey.Record{gr1})

	c1, err := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{
		Dev: alice.dev, CalendarID: calID, Grants: grants, Rosters: rosters,
		GroupChains: map[string]*contentkey.KeyChain{g1: gChain}, Dir: dir, Pins: alicePins,
	})
	must(err)
	var cgWraps []store.E2EECalendarGroupWrap
	for _, w := range c1.Wraps {
		cgWraps = append(cgWraps, store.E2EECalendarGroupWrap{
			CalendarID: calID, Version: 1, GroupID: w.TargetID, WrappedSeed: w.Ciphertext,
			WrapperID: alice.user.ID, WrapperDevice: alice.dev.DeviceID, WrapRecord: w.Record.Encode(),
		})
	}
	must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{
		ChainKind: "calendar", ScopeID: calID, Record: c1.Record.Encode(),
		CalendarKey:        &store.E2EEKeyVersion{ScopeID: calID, Version: 1, PublicKey: c1.CalendarKey.PublicKey()},
		CalendarGroupWraps: cgWraps,
	}))
	meta, err := c1.CalendarKey.SealCalendarMeta(string(org), "Handover Team", "")
	must(err)
	must(st.E2EE().UpdateSealedCalendarMetadata(ctx, org, calID, meta, nil))

	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:ev-ho\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261216T090000Z\r\nDTEND:20261216T100000Z\r\nSUMMARY:Deleted group handover secret\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	sk, base, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
	must(err)
	plain, err := skeleton.EncodeBase(base, 0)
	must(err)
	part, err := c1.CalendarKey.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, "ev-ho", plain)
	must(err)
	sealed, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
	must(err)
	_, err = st.E2EE().PutSealedObject(ctx, org, &store.CalendarObject{
		CalendarID: calID, Name: "obj-ho", UID: "ev-ho", Component: "VEVENT", Data: sk, Sealed: sealed,
	}, "", true, nil, store.OwnerLimits{})
	must(err)

	// Remove carol from g1 before g1 is deleted: carol's group_key_holders row becomes former=TRUE.
	must(st.Groups().RemoveGroupMember(ctx, g1, carol.user.ID))

	// Delete g1: tombstones g1 and marks calendar_group_key_holders.former=TRUE, leaving calID holderless.
	must(st.Groups().DeleteGroup(ctx, g1))

	// Serving view still hides tombstoned g1; export view includes it.
	if active, err := st.E2EE().ListOrgGroups(ctx, org); err != nil || len(active) != 0 {
		t.Fatalf("serving ListOrgGroups returned tombstoned group: %+v %v", active, err)
	}
	if exp, err := st.E2EEExport().ListOrgGroups(ctx, org); err != nil || len(exp) != 1 || exp[0].ID != g1 {
		t.Fatalf("export ListOrgGroups missed tombstoned group: %+v %v", exp, err)
	}

	out, _, opts := exportSealed(t, st)

	// Alice (active member when g1 was deleted) recovers the holderless calendar cleanly.
	aArch, err := openexport.Open(out, alice.secret, opts)
	if err != nil || len(aArch.Members) != 1 {
		t.Fatalf("alice open: %+v %v", aArch, err)
	}
	aRes := aArch.Members
	var found *openexport.Calendar
	for i := range aRes[0].Calendars {
		if aRes[0].Calendars[i].ID == calID {
			found = &aRes[0].Calendars[i]
		}
	}
	if found == nil {
		t.Fatalf("alice did not open holderless deleted-group calendar %s (unopened=%v)", calID, aRes[0].Unopened)
	}
	if len(found.Problems) != 0 || found.Name != "Handover Team" || !strings.Contains(string(found.ICS), "Deleted group handover secret") {
		t.Fatalf("alice recovered unexpected calendar state: name=%q problems=%v ics=%s", found.Name, found.Problems, found.ICS)
	}

	// Carol (removed before group deletion) and Bob (non-member) must NOT receive g1's wraps or open calID.
	for name, member := range map[string]sealedMember{"carol": carol, "bob": bob} {
		arch, err := openexport.Open(out, member.secret, opts)
		if err != nil || len(arch.Members) != 1 {
			t.Fatalf("%s open: %+v %v", name, arch, err)
		}
		for _, c := range arch.Members[0].Calendars {
			if c.ID == calID {
				t.Fatalf("%s unexpectedly opened deleted-group calendar %s", name, calID)
			}
		}
	}
}

type mapPinChains map[string]map[[32]byte]contentkey.Record

func (m mapPinChains) Verified(chainID []byte, rec contentkey.Record) bool {
	if recs := m[string(chainID)]; recs != nil {
		_, ok := recs[rec.Hash()]
		return ok
	}
	return false
}

func (m mapPinChains) IsAncestor(chainID []byte, ancestor, descendant [32]byte) bool {
	return false
}

// Valid v2 skeleton-only objects export cleanly alongside sealed objects, while legacy plaintext
// objects or unsealed plaintext calendar metadata in a sealed org are refused so member-distributed
// sealed archives never carry readable plaintext content.
func TestExportOrgMixedSealedAndPlaintextCalendar(t *testing.T) {
	ctx, org := context.Background(), store.DefaultOrg
	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}

	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	validSkel := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:skel-only\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261213T090000Z\r\nDTEND:20261213T100000Z\r\nSTATUS:CONFIRMED\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if _, err := st.Calendars().PutObject(ctx, &store.CalendarObject{
		CalendarID: alice.cal, Name: "skel-only", UID: "skel-only", Component: "VEVENT", Data: []byte(validSkel),
	}, "", true, store.OwnerLimits{}); err != nil {
		t.Fatalf("put skeleton-only: %v", err)
	}
	okOut := filepath.Join(t.TempDir(), "sealed-plus-skel")
	man, err := exportOrg(ctx, st, org, okOut, time.Now().UTC(), signer)
	if err != nil {
		t.Fatalf("exportOrg(sealed + valid v2 skeleton): %v", err)
	}
	if len(man.Calendars) != 1 || !man.Calendars[0].Sealed || man.Calendars[0].Items != 2 {
		t.Fatalf("unexpected manifest: %+v", man.Calendars)
	}
	arch, err := openexport.Open(okOut, alice.secret, openexport.Options{ExportKey: signer.Public()})
	if err != nil || len(arch.Members) != 1 || len(arch.Members[0].Calendars) != 1 {
		t.Fatalf("open sealed+skel archive: %+v %v", arch, err)
	}
	c1 := arch.Members[0].Calendars[0]
	if len(c1.Problems) != 0 || c1.Items != 2 || !strings.Contains(string(c1.ICS), "SUMMARY:Secret alice dentist") || !strings.Contains(string(c1.ICS), "UID:skel-only") {
		t.Fatalf("opened cal_alice: %+v\n%s", c1.Problems, c1.ICS)
	}

	// Adding a legacy plaintext object (SUMMARY/DESCRIPTION, no Sealed bytes) must cause export-org
	// to refuse the mixed archive and leave no output directory behind.
	legacyPlain := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:legacy-plain\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261214T120000Z\r\nDTEND:20261214T130000Z\r\nSUMMARY:Legacy plaintext lunch\r\nDESCRIPTION:Plaintext notes\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if _, err := st.Calendars().PutObject(ctx, &store.CalendarObject{
		CalendarID: alice.cal, Name: "legacy-plain", UID: "legacy-plain", Component: "VEVENT", Data: []byte(legacyPlain),
	}, "", true, store.OwnerLimits{}); err != nil {
		t.Fatalf("put legacy plaintext: %v", err)
	}
	mixedObjOut := filepath.Join(t.TempDir(), "refused-legacy-obj")
	if _, err := exportOrg(ctx, st, org, mixedObjOut, time.Now().UTC(), signer); err == nil {
		t.Fatal("exportOrg accepted sealed calendar holding a legacy plaintext object")
	}
	if _, err := os.Lstat(mixedObjOut); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused mixed object export left output dir behind: %v", err)
	}

	// A calendar with sealed objects but unsealed plaintext Name/Description (no SealedMetadata)
	// must also be refused so plaintext metadata is never distributed in a sealed archive.
	st2 := openBootstrapStore(t)
	alice2 := enrollSealed(t, st2, "alice2")
	cal2 := "cal_mixed_nometa"
	bc := contentkey.VerifyBundles(string(org), alice2.user.ID, []contentkey.Record{alice2.bundleRec})
	dc := contentkey.VerifyDeviceChain(string(org), alice2.user.ID, bc.Identities, []contentkey.Record{alice2.deviceRec})
	dir := contentkey.Directory{alice2.user.ID: {Bundles: bc, Devices: dc}}
	cal2Plan, err := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{
		Dev: alice2.dev, CalendarID: cal2, Owner: alice2.user.ID, Dir: dir,
	})
	if err != nil {
		t.Fatalf("PlanCalendarCreate: %v", err)
	}
	if err := st2.Calendars().CreateCalendar(ctx, &store.Calendar{
		ID: cal2, OrgID: org, OwnerKind: "user", OwnerID: alice2.user.ID, Slug: "mixed", Name: "Mixed Calendar", Description: "Legacy description", Components: []string{"VEVENT"},
	}, 0); err != nil {
		t.Fatalf("CreateCalendar cal2: %v", err)
	}
	if err := st2.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{
		ChainKind:   "calendar",
		ScopeID:     cal2,
		Record:      cal2Plan.Record.Encode(),
		CalendarKey: &store.E2EEKeyVersion{ScopeID: cal2, Version: 1, PublicKey: cal2Plan.CalendarKey.PublicKey()},
		CalendarWraps: []store.E2EECalendarWrap{{
			CalendarID: cal2, Version: 1, UserID: alice2.user.ID, WrappedSeed: cal2Plan.Wraps[0].Ciphertext,
			WrapperID: alice2.user.ID, WrapperDevice: alice2.dev.DeviceID, WrapRecord: cal2Plan.Wraps[0].Record.Encode(),
		}},
	}); err != nil {
		t.Fatalf("AppendChainRecord cal2: %v", err)
	}
	raw2 := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:post-e2ee\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261216T090000Z\r\nDTEND:20261216T100000Z\r\nSUMMARY:Post-E2EE secret\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	sk2, base2, err := skeleton.SplitV2([]byte(raw2), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	pb2, err := skeleton.EncodeBase(base2, 0)
	if err != nil {
		t.Fatal(err)
	}
	part2, err := cal2Plan.CalendarKey.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, "post-e2ee", pb2)
	if err != nil {
		t.Fatal(err)
	}
	sealed2, err := contentkey.EncodePartsV2([]contentkey.PartV2{part2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st2.E2EE().PutSealedObject(ctx, org, &store.CalendarObject{
		CalendarID: cal2, Name: "post-e2ee", UID: "post-e2ee", Component: "VEVENT", Data: sk2, Sealed: sealed2,
	}, "", true, nil, store.OwnerLimits{}); err != nil {
		t.Fatalf("put sealed2: %v", err)
	}
	noMetaOut := filepath.Join(t.TempDir(), "refused-unsealed-meta")
	if _, err := exportOrg(ctx, st2, org, noMetaOut, time.Now().UTC(), signer); err == nil {
		t.Fatal("exportOrg accepted sealed calendar with unsealed plaintext name/description")
	}
	if _, err := os.Lstat(noMetaOut); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused unsealed-metadata export left output dir behind: %v", err)
	}
}

// Large sealed calendars split their objects across bounded chunk files so every archive file
// stays within sealedexport.MaxFileBytes and kycalendar-open-export opens all chunks cleanly while
// rejecting traversal, symlink and duplicate chunk references.
func TestExportOrgSealedCalendarChunkedRoundTrip(t *testing.T) {
	st := openBootstrapStore(t)
	ctx, org := context.Background(), store.DefaultOrg
	alice := enrollSealed(t, st, "alice")

	for i := 1; i <= 4; i++ {
		uid := "ev-chunk-" + strconv.Itoa(i)
		raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:" + uid +
			"\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:2026122" + strconv.Itoa(i) + "T090000Z\r\nDTEND:2026122" + strconv.Itoa(i) +
			"T100000Z\r\nSUMMARY:Chunked secret " + strconv.Itoa(i) + "\r\nDESCRIPTION:" + strings.Repeat("x", 400) +
			"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		sk, base, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
		if err != nil {
			t.Fatal(err)
		}
		pb, err := skeleton.EncodeBase(base, 0)
		if err != nil {
			t.Fatal(err)
		}
		part, err := alice.key.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, uid, pb)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.E2EE().PutSealedObject(ctx, org, &store.CalendarObject{
			CalendarID: alice.cal, Name: uid, UID: uid, Component: "VEVENT", Data: sk, Sealed: sealed,
		}, "", true, nil, store.OwnerLimits{}); err != nil {
			t.Fatalf("put %s: %v", uid, err)
		}
	}

	origChunk := maxSealedChunkBytes
	maxSealedChunkBytes = 2500
	t.Cleanup(func() { maxSealedChunkBytes = origChunk })

	out, _, opts := exportSealed(t, st)
	calPath := filepath.Join(out, filepath.FromSlash(sealedexport.CalendarFile("cal_alice")))
	rawCal, err := os.ReadFile(calPath)
	if err != nil {
		t.Fatal(err)
	}
	var cal sealedexport.Calendar
	if err := json.Unmarshal(rawCal, &cal); err != nil {
		t.Fatal(err)
	}
	if len(cal.Objects) != 0 || len(cal.ObjectFiles) < 2 {
		t.Fatalf("expected chunked calendar objects: inline=%d files=%v", len(cal.Objects), cal.ObjectFiles)
	}
	for _, pf := range cal.ObjectFiles {
		fi, err := os.Stat(filepath.Join(out, filepath.FromSlash(pf)))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("chunk %s stat: %v %v", pf, fi, err)
		}
	}

	arch, err := openexport.Open(out, alice.secret, opts)
	if err != nil || len(arch.Members) != 1 || len(arch.Members[0].Calendars) != 1 {
		t.Fatalf("open chunked archive: %+v %v", arch, err)
	}
	got := arch.Members[0].Calendars[0]
	if len(got.Problems) != 0 || got.Items != 5 {
		t.Fatalf("chunked calendar items=%d problems=%v", got.Items, got.Problems)
	}
	ics := string(got.ICS)
	if !strings.Contains(ics, "SUMMARY:Secret alice dentist") {
		t.Fatalf("missing initial event:\n%s", ics)
	}
	for i := 1; i <= 4; i++ {
		want := "SUMMARY:Chunked secret " + strconv.Itoa(i)
		if !strings.Contains(ics, want) {
			t.Fatalf("missing %q in opened ICS:\n%s", want, ics)
		}
	}

	// Hostile archive checks: duplicate chunk reference, path outside sealed/calendars, and
	// symlink escaping archive root must all be rejected.
	writeCal := func(files []string) {
		t.Helper()
		mut := cal
		mut.ObjectFiles = files
		b, err := json.Marshal(mut)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(calPath, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCal([]string{cal.ObjectFiles[0], cal.ObjectFiles[0]})
	if _, err := openexport.Open(out, alice.secret, opts); err == nil {
		t.Fatal("duplicate object chunk was accepted")
	}
	writeCal([]string{"../directory.json"})
	if _, err := openexport.Open(out, alice.secret, opts); err == nil {
		t.Fatal("object chunk outside sealed/calendars was accepted")
	}
	outside := filepath.Join(t.TempDir(), "escape.json")
	if err := os.WriteFile(outside, []byte(`{"objects":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sym := filepath.Join(out, sealedexport.CalendarsDir, "sym.json")
	if err := os.Symlink(outside, sym); err != nil {
		t.Fatal(err)
	}
	writeCal([]string{sealedexport.CalendarsDir + "/sym.json"})
	if _, err := openexport.Open(out, alice.secret, opts); err == nil {
		t.Fatal("symlink object chunk escaping archive root was accepted")
	}
}

// End-to-end signed snapshot commitment check across a real key rotation: replaying an older
// archive, substituting an older valid chain prefix into a newer archive, omitting a file, or
// injecting an uncommitted file are all refused.
func TestExportOrgSignedCommitmentCatchesReplayAndPrefixRollback(t *testing.T) {
	st := openBootstrapStore(t)
	ctx, org := context.Background(), store.DefaultOrg
	alice := enrollSealed(t, st, "alice")
	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	opts := openexport.Options{ExportKey: signer.Public()}

	t1 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	out1 := filepath.Join(t.TempDir(), "export-t1")
	if _, err := exportOrg(ctx, st, org, out1, t1, signer); err != nil {
		t.Fatalf("export t1: %v", err)
	}

	// Rotate alice's calendar key v1 -> v2 and add a v2-sealed event.
	bc := contentkey.VerifyBundles(string(org), alice.user.ID, []contentkey.Record{alice.bundleRec})
	dc := contentkey.VerifyDeviceChain(string(org), alice.user.ID, bc.Identities, []contentkey.Record{alice.deviceRec})
	dir := contentkey.Directory{alice.user.ID: {Bundles: bc, Devices: dc}}
	kc := contentkey.VerifyKeyChain(string(org), contentkey.KeyChainIn{Scope: "calendar", ID: alice.cal, Owner: alice.user.ID, Dir: dir}, []contentkey.Record{alice.calCreate})
	plan, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{
		Dev: alice.dev, CalendarID: alice.cal, Owner: alice.user.ID, Chain: kc, Dir: dir,
	})
	if err != nil {
		t.Fatalf("PlanCalendarRotate: %v", err)
	}
	var wraps []store.E2EECalendarWrap
	for _, w := range plan.Wraps {
		wraps = append(wraps, store.E2EECalendarWrap{
			CalendarID: alice.cal, Version: uint64(plan.CalendarKey.Version()), UserID: w.TargetID,
			WrappedSeed: w.Ciphertext, WrapperID: alice.user.ID, WrapperDevice: alice.dev.DeviceID, WrapRecord: w.Record.Encode(),
		})
	}
	if err := st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{
		ChainKind: "calendar", ScopeID: alice.cal, Record: plan.Record.Encode(),
		CalendarKey:   &store.E2EEKeyVersion{ScopeID: alice.cal, Version: uint64(plan.CalendarKey.Version()), PublicKey: plan.CalendarKey.PublicKey()},
		CalendarWraps: wraps,
	}); err != nil {
		t.Fatalf("append rotated key: %v", err)
	}
	rawV2 := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:ev-v2\r\nDTSTAMP:20261211T000000Z\r\nDTSTART:20261218T090000Z\r\nDTEND:20261218T100000Z\r\nSUMMARY:Post-rotation secret\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	skV2, baseV2, err := skeleton.SplitV2([]byte(rawV2), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	pbV2, err := skeleton.EncodeBase(baseV2, 0)
	if err != nil {
		t.Fatal(err)
	}
	partV2, err := plan.CalendarKey.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, "ev-v2", pbV2)
	if err != nil {
		t.Fatal(err)
	}
	sealedV2, err := contentkey.EncodePartsV2([]contentkey.PartV2{partV2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.E2EE().PutSealedObject(ctx, org, &store.CalendarObject{
		CalendarID: alice.cal, Name: "obj-v2", UID: "ev-v2", Component: "VEVENT", Data: skV2, Sealed: sealedV2,
	}, "", true, nil, store.OwnerLimits{}); err != nil {
		t.Fatalf("put v2 object: %v", err)
	}

	t2 := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	out2 := filepath.Join(t.TempDir(), "export-t2")
	if _, err := exportOrg(ctx, st, org, out2, t2, signer); err != nil {
		t.Fatalf("export t2: %v", err)
	}

	// Whole-archive replay of t1 when caller requires NotBefore=t2 is refused.
	if _, err := openexport.Open(out1, alice.secret, openexport.Options{ExportKey: signer.Public(), NotBefore: t2}); err == nil {
		t.Fatal("accepted replayed t1 archive with NotBefore=t2")
	}

	// Fresh t2 archive opens the current v2 event and gives the superseded v1 metadata and object
	// apart (offline exports carry no client-authenticated pre-rotation ordering evidence).
	arch, err := openexport.Open(out2, alice.secret, openexport.Options{ExportKey: signer.Public(), ExpectedOrgID: string(org), NotBefore: t2})
	if err != nil || !arch.ExportedAt.Equal(t2) || arch.OrgID != string(org) || arch.Members[0].Calendars[0].Items != 1 {
		t.Fatalf("fresh t2 archive: %+v %v", arch, err)
	}
	if arch.Members[0].Calendars[0].Name != "" || arch.Members[0].Calendars[0].Description != "" {
		t.Fatalf("fresh t2 archive should not take the superseded v1 metadata as the name: name=%q desc=%q", arch.Members[0].Calendars[0].Name, arch.Members[0].Calendars[0].Description)
	}
	if !strings.Contains(string(arch.Members[0].Calendars[0].ICS), "Post-rotation secret") || strings.Contains(string(arch.Members[0].Calendars[0].ICS), "Secret alice dentist") {
		t.Fatalf("fresh t2 archive should include v2 event and exclude superseded v1 event: %s", string(arch.Members[0].Calendars[0].ICS))
	}
	if c := arch.Members[0].Calendars[0]; c.Older == nil || c.Older.Name == "" || c.Older.Items != 1 ||
		!strings.Contains(string(c.Older.ICS), "Secret alice dentist") || c.Missing != 0 {
		t.Fatalf("superseded v1 metadata and object: %+v, problems %v", c.Older, c.Problems)
	}

	// Substitute valid older v1 calendar file from t1 into t2 (prefix rollback):
	// refused without re-signing (digest mismatch), and STILL refused even if file hashes are
	// re-signed while keeping t2's committed v2 chain head.
	oldCalBytes, err := os.ReadFile(filepath.Join(out1, filepath.FromSlash(sealedexport.CalendarFile("cal_alice"))))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out2, filepath.FromSlash(sealedexport.CalendarFile("cal_alice"))), oldCalBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openexport.Open(out2, alice.secret, opts); err == nil {
		t.Fatal("accepted substituted older prefix calendar file in t2")
	}
	// Update timestamp inside old calendar file to t2 and re-sign file hashes ONLY (leaving v2
	// KeyHeads committed): verified v1 head != committed v2 head -> STILL refused!
	var oldCal sealedexport.Calendar
	if err := json.Unmarshal(oldCalBytes, &oldCal); err != nil {
		t.Fatal(err)
	}
	oldCal.ExportedAt = t2
	patched, _ := json.Marshal(oldCal)
	if err := os.WriteFile(filepath.Join(out2, filepath.FromSlash(sealedexport.CalendarFile("cal_alice"))), patched, 0o600); err != nil {
		t.Fatal(err)
	}
	resignExportCommitment(t, out2, signer, nil)
	if _, err := openexport.Open(out2, alice.secret, opts); err == nil {
		t.Fatal("accepted older valid chain prefix despite committed v2 chain head")
	}
}

// export-org refuses by default to publish a sealed archive that default kycalendar-open-export
// limits would reject (leaving no partial output behind), while -allow-large permits exporting
// larger orgs and tells the operator which explicit kycalendar-open-export limit flags to pass.
func TestExportOrgValidatesOpenerCompatibilityAndAllowsExplicitOverride(t *testing.T) {
	st := openBootstrapStore(t)
	ctx, org := context.Background(), store.DefaultOrg
	alice := enrollSealed(t, st, "alice")
	_ = enrollSealed(t, st, "bob")
	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}

	orig := defaultOpenerLimits
	defaultOpenerLimits.maxMembers = 1
	t.Cleanup(func() { defaultOpenerLimits = orig })

	out := filepath.Join(t.TempDir(), "too-many-members")
	if _, err := exportOrg(ctx, st, org, out, time.Now().UTC(), signer); err == nil || !strings.Contains(err.Error(), "-max-members 2") || !strings.Contains(err.Error(), "-allow-large") {
		t.Fatalf("expected compatibility refusal naming -max-members 2 and -allow-large, got: %v", err)
	}
	if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused incompatible export left output dir behind: %v", err)
	}

	// With AllowLarge=true, export-org publishes the archive and kycalendar-open-export opens it
	// with -max-members 2 (while rejecting negative limits).
	if _, err := exportOrgWithOptions(ctx, st, org, out, time.Now().UTC(), exportOptions{Signer: signer, AllowLarge: true}); err != nil {
		t.Fatalf("exportOrgWithOptions(AllowLarge): %v", err)
	}
	pubFile := filepath.Join(t.TempDir(), "export.pub")
	if err := os.WriteFile(pubFile, sealedexport.EncodePublicKey(signer.Public()), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "open-export")
	if b, err := exec.Command("go", "build", "-o", bin, "../kycalendar-open-export").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, b)
	}
	run := func(args ...string) (string, error) {
		c := exec.Command(bin, args...)
		c.Stdin = strings.NewReader(alice.code + "\n")
		b, err := c.CombinedOutput()
		return string(b), err
	}
	if _, err := run("-in", out, "-out", filepath.Join(t.TempDir(), "neg"), "-export-key", pubFile, "-max-members", "-1", "-recovery-code", "-"); err == nil {
		t.Fatal("accepted negative -max-members flag")
	}
	if _, err := run("-in", out, "-out", filepath.Join(t.TempDir(), "neg-member-decoded"), "-export-key", pubFile, "-max-member-decoded-bytes", "-1", "-recovery-code", "-"); err == nil {
		t.Fatal("accepted negative -max-member-decoded-bytes flag")
	}
	if _, err := run("-in", out, "-out", filepath.Join(t.TempDir(), "neg-mem"), "-export-key", pubFile, "-max-memory-bytes", "-1", "-recovery-code", "-"); err == nil {
		t.Fatal("accepted negative -max-memory-bytes flag")
	}
	tightDecodedOut := filepath.Join(t.TempDir(), "tight-decoded")
	if _, err := run("-in", out, "-out", tightDecodedOut, "-export-key", pubFile, "-max-members", "2", "-max-decoded-bytes", "10", "-recovery-code", "-"); err == nil {
		t.Fatal("opened archive under -max-decoded-bytes 10")
	}
	if _, err := os.Lstat(tightDecodedOut); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed streaming open left partial output dir behind: %v", err)
	}
	if _, err := run("-in", out, "-out", filepath.Join(t.TempDir(), "tight"), "-export-key", pubFile, "-max-members", "1", "-recovery-code", "-"); err == nil {
		t.Fatal("opened 2-member archive under -max-members 1")
	}
	openedDir := filepath.Join(t.TempDir(), "opened")
	if msg, err := run("-in", out, "-out", openedDir, "-export-key", pubFile, "-max-members", "2", "-recovery-code", "-"); err != nil {
		t.Fatalf("open with -max-members 2: %v\n%s", err, msg)
	}

	// Calendar count compatibility check: a 3rd sealed calendar exceeding defaultOpenerLimits.maxCalendars
	// must be refused with -max-calendars 3 and open cleanly with that flag.
	defaultOpenerLimits = orig
	defaultOpenerLimits.maxCalendars = 2
	extraCalID := "cal_alice_extra"
	abc := contentkey.VerifyBundles(string(org), alice.user.ID, []contentkey.Record{alice.bundleRec})
	adc := contentkey.VerifyDeviceChain(string(org), alice.user.ID, abc.Identities, []contentkey.Record{alice.deviceRec})
	adir := contentkey.Directory{alice.user.ID: {Bundles: abc, Devices: adc}}
	extraPlan, err := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{
		Dev: alice.dev, CalendarID: extraCalID, Owner: alice.user.ID, Dir: adir,
	})
	if err != nil {
		t.Fatalf("PlanCalendarCreate extra: %v", err)
	}
	extraMeta, err := extraPlan.CalendarKey.SealCalendarMeta(string(org), "Alice Extra", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.E2EE().CreateSealedCalendar(ctx, org, &store.Calendar{
		ID: extraCalID, OwnerKind: "user", OwnerID: alice.user.ID, Slug: "extra", Components: []string{"VEVENT"},
	}, extraMeta, extraPlan.Record.Encode(), extraPlan.Wraps[0].Record.Encode(), extraPlan.Wraps[0].Ciphertext, 50); err != nil {
		t.Fatalf("CreateSealedCalendar extra: %v", err)
	}
	extraOut := filepath.Join(t.TempDir(), "too-many-cals")
	if _, err := exportOrg(ctx, st, org, extraOut, time.Now().UTC(), signer); err == nil || !strings.Contains(err.Error(), "-max-calendars 3") {
		t.Fatalf("expected compatibility refusal naming -max-calendars 3, got: %v", err)
	}
	if _, err := exportOrgWithOptions(ctx, st, org, extraOut, time.Now().UTC(), exportOptions{Signer: signer, AllowLarge: true}); err != nil {
		t.Fatalf("exportOrgWithOptions extra AllowLarge: %v", err)
	}
	if _, err := run("-in", extraOut, "-out", filepath.Join(t.TempDir(), "cals-tight"), "-export-key", pubFile, "-max-calendars", "2", "-recovery-code", "-"); err == nil {
		t.Fatal("opened 3-calendar sealed archive under -max-calendars 2")
	}
	if msg, err := run("-in", extraOut, "-out", filepath.Join(t.TempDir(), "cals-ok"), "-export-key", pubFile, "-max-calendars", "3", "-recovery-code", "-"); err != nil {
		t.Fatalf("open 3-calendar sealed archive with -max-calendars 3: %v\n%s", err, msg)
	}

	// Merge working-set compatibility check: a calendar that fits MaxDecodedOutputBytes but whose
	// estimated merge working set exceeds MaxMemoryBytes is refused with -max-memory-bytes unless
	// -allow-large is set, and opens cleanly when that flag is passed to kycalendar-open-export.
	defaultOpenerLimits = orig
	defaultOpenerLimits.maxMemoryBytes = 128
	memOut := filepath.Join(t.TempDir(), "too-much-merge-mem")
	_, memErr := exportOrg(ctx, st, org, memOut, time.Now().UTC(), signer)
	if memErr == nil || !strings.Contains(memErr.Error(), "-max-memory-bytes ") || !strings.Contains(memErr.Error(), "-allow-large") {
		t.Fatalf("expected compatibility refusal naming -max-memory-bytes and -allow-large, got: %v", memErr)
	}
	if _, err := exportOrgWithOptions(ctx, st, org, memOut, time.Now().UTC(), exportOptions{Signer: signer, AllowLarge: true}); err != nil {
		t.Fatalf("exportOrgWithOptions mem AllowLarge: %v", err)
	}
	if msg, err := run("-in", memOut, "-out", filepath.Join(t.TempDir(), "mem-ok"), "-export-key", pubFile, "-max-memory-bytes", "524288", "-recovery-code", "-"); err != nil {
		t.Fatalf("open archive with -max-memory-bytes override: %v\n%s", err, msg)
	}

	// Slotless enrolled account regression: an enrolled account with bundle/device chains but zero
	// remaining slots stays in directory.json / commit.Chains.Accounts even though it is omitted
	// from commit.Members. export-org must count max(len(commit.Members), len(commit.Chains.Accounts))
	// against MaxMembers and recommend -max-members <directory accounts> so default opener limits
	// cannot reject the published archive.
	slotlessUser := &store.User{ID: "usr_slotless", Username: "slotless", Email: "slotless@example.com", Role: "user", Status: "active", SSOProvider: "local"}
	if err := st.Users().CreateUser(ctx, slotlessUser); err != nil {
		t.Fatal(err)
	}
	slotlessDev, slotlessRes, err := contentkey.EnrollVerified(contentkey.VerifiedEnrollIn{
		Org: string(org), Account: slotlessUser.ID, Email: slotlessUser.Email,
		DeviceID: "dev-slotless", ClientKind: "bridge", DeviceSlotID: "sd-slotless", RecoverySlotID: "sr-slotless",
		PersonalCalendarID: "cal_slotless", DefaultTaskListID: "tasks_slotless",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{
		ChainKind: "device", ScopeID: slotlessUser.ID, Record: slotlessRes.DeviceRecord.Encode(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{
		ChainKind: "bundle", ScopeID: slotlessUser.ID, Record: slotlessRes.Bundle.Encode(),
		AccountKey: &store.E2EEKeyVersion{ScopeID: slotlessUser.ID, Version: slotlessDev.AccountVer, PublicKey: slotlessDev.AccountKey.PublicKey()},
	}); err != nil {
		t.Fatal(err)
	}

	defaultOpenerLimits = orig
	defaultOpenerLimits.maxMembers = 2 // equals len(commit.Members), below len(commit.Chains.Accounts)=3
	slotlessOut := filepath.Join(t.TempDir(), "slotless-account-limit")
	if _, err := exportOrg(ctx, st, org, slotlessOut, time.Now().UTC(), signer); err == nil || !strings.Contains(err.Error(), "-max-members 3") || !strings.Contains(err.Error(), "-allow-large") {
		t.Fatalf("expected compatibility refusal counting slotless enrolled account (-max-members 3), got: %v", err)
	}
	if _, err := exportOrgWithOptions(ctx, st, org, slotlessOut, time.Now().UTC(), exportOptions{Signer: signer, AllowLarge: true}); err != nil {
		t.Fatalf("exportOrgWithOptions slotless AllowLarge: %v", err)
	}
	if _, err := run("-in", slotlessOut, "-out", filepath.Join(t.TempDir(), "slotless-tight"), "-export-key", pubFile, "-max-members", "2", "-recovery-code", "-"); err == nil {
		t.Fatal("opened archive with 3 enrolled directory accounts under -max-members 2")
	}
	if msg, err := run("-in", slotlessOut, "-out", filepath.Join(t.TempDir(), "slotless-ok"), "-export-key", pubFile, "-max-members", "3", "-recovery-code", "-"); err != nil {
		t.Fatalf("open archive with -max-members 3: %v\n%s", err, msg)
	}
}

// When multiple members hold wraps for a shared group calendar and share a recovery code,
// export-org's compatibility check must account for all matched members' decoded output and
// simultaneous merge memory copies, and the exact -max-* flags it recommends must open the
// archive cleanly via kycalendar-open-export for every matched member.
func TestExportOrgSharedCalendarMultiMemberCompatibilityRoundTrip(t *testing.T) {
	st := openBootstrapStore(t)
	ctx, org := context.Background(), store.DefaultOrg
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	adm := enrollSealed(t, st, "shadm")
	alice := enrollSealed(t, st, "shalice")
	carol := enrollSealed(t, st, "shcarol")

	// Bind carol to alice's recovery secret so one recovery code opens both members.
	carolSlotRecs, err := st.E2EE().ListChainRecords(ctx, org, "slot", carol.user.ID, 0, 100)
	must(err)
	lastSlot, err := contentkey.DecodeRecord(carolSlotRecs[len(carolSlotRecs)-1].Record)
	must(err)
	sharedSlot, sharedWrapped, err := contentkey.SealSlotV2(string(org), carol.user.ID, "sr-shared", contentkey.SlotRecovery, alice.secret)
	must(err)
	prevHashes, err := contentkey.EncodeHashes(lastSlot.Hash())
	must(err)
	emptyH, err := contentkey.EncodeHashes()
	must(err)
	slotDesc, err := contentkey.NewRecord(contentkey.TypeSlot, string(org),
		[]byte(carol.user.ID), []byte("sr-shared"), []byte(contentkey.SlotRecovery), sharedSlot.PublicKey(),
		[]byte(strconv.Itoa(len(carolSlotRecs)+1)), prevHashes, []byte("add"), emptyH,
	)
	must(err)
	carolDevRef := contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: carol.user.ID, Version: carol.dev.DeviceID}
	must(slotDesc.Sign(carolDevRef, carol.dev.DeviceSign))
	awBytes, err := contentkey.SealAccountToSlotV2(string(org), carol.user.ID, "sr-shared", contentkey.SlotRecovery, sharedSlot.PublicKey(), carol.dev.AccountVer, carol.dev.AccountKey)
	must(err)
	awHash := sha256.Sum256(awBytes)
	awRec, err := contentkey.NewRecord(contentkey.TypeAccountWrap, string(org),
		[]byte(carol.user.ID), []byte("sr-shared"), sharedSlot.PublicKey(),
		[]byte(strconv.FormatUint(carol.dev.AccountVer, 10)), awHash[:],
	)
	must(err)
	must(awRec.Sign(carolDevRef, carol.dev.DeviceSign))
	must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{
		ChainKind: "slot", ScopeID: carol.user.ID, Record: slotDesc.Encode(),
		SlotUpserts: []store.E2EEKeySlot{{
			UserID: carol.user.ID, SlotID: "sr-shared", Kind: string(contentkey.SlotRecovery),
			Wrapped: sharedWrapped, PublicKey: sharedSlot.PublicKey(),
			AccountWrap: awBytes, AccountKeyVersion: carol.dev.AccountVer, AccountWrapRecord: awRec.Encode(),
		}},
	}))

	dir := contentkey.Directory{}
	for _, m := range []sealedMember{adm, alice, carol} {
		bc := contentkey.VerifyBundles(string(org), m.user.ID, []contentkey.Record{m.bundleRec})
		dc := contentkey.VerifyDeviceChain(string(org), m.user.ID, bc.Identities, []contentkey.Record{m.deviceRec})
		dir[m.user.ID] = &contentkey.Account{Bundles: bc, Devices: dc}
	}

	b := carol.bundleRec
	cid := contentkey.ChainID("bundle", carol.user.ID)
	ev := contentkey.HeadEvidence(cid, b)
	pk := contentkey.PinKey(contentkey.PinContact, []byte(carol.user.ID), []byte(strconv.FormatUint(b.FieldInt("identity key version"), 10)), b.Field("identity public key"))
	val, err := contentkey.EncodeHashes(b.Hash())
	must(err)
	p := &contentkey.PinPayload{
		Changes:  []contentkey.PinChange{{Key: pk, Op: "set", Value: val, Evidence: [][32]byte{ev.Hash()}}},
		Evidence: []contentkey.PinEvidence{ev},
	}
	plainPin, err := p.Encode()
	must(err)
	_, ph, err := contentkey.SealPins(alice.dev.AccountKey.PublicKey(), string(org), alice.user.ID, alice.dev.AccountVer, 1, plainPin)
	must(err)
	pinRec, err := contentkey.NewRecord(contentkey.TypePins, string(org), []byte(alice.user.ID), []byte("1"), emptyH, ph[:])
	must(err)
	must(pinRec.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: alice.dev.Account, Version: alice.dev.DeviceID}, alice.dev.DeviceSign))
	states, refused := contentkey.FoldPins(string(org), alice.user.ID, []contentkey.PinRecord{{Record: pinRec, Payload: p, Mode: contentkey.PinFull}}, mapPinChains(map[string]map[[32]byte]contentkey.Record{string(cid): {b.Hash(): b}}))
	if len(refused) != 0 {
		t.Fatalf("FoldPins refused: %v", refused)
	}
	alicePins := states[pinRec.Hash()]

	gen, err := contentkey.PlanOrgRootGenesis(adm.dev, dir[adm.user.ID].Bundles, "confirm", 0, nil)
	must(err)
	must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{ChainKind: "org-root", ScopeID: string(org), Record: gen.Encode()}))
	root := contentkey.VerifyOrgRoot(string(org), dir, nil, []contentkey.Record{gen})

	const g1 = "grp_shared_compat"
	must(st.Groups().CreateGroup(ctx, &store.Group{ID: g1, DisplayName: "Shared Compat Team", OrgID: org}))
	aBnd, _ := dir[alice.user.ID].Bundles.Head()
	cBnd, _ := dir[carol.user.ID].Bundles.Head()
	r1, err := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: adm.dev, GroupID: g1, Root: root, Dir: dir, MemberAccount: alice.user.ID, MemberBundle: aBnd})
	must(err)
	must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{ChainKind: "roster", ScopeID: g1, Record: r1.Encode()}))
	roster := contentkey.VerifyRoster(string(org), g1, dir, root, []contentkey.Record{r1})
	r2, err := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: alice.dev, GroupID: g1, Roster: roster, Root: root, Dir: dir, MemberAccount: carol.user.ID, MemberBundle: cBnd})
	must(err)
	must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{ChainKind: "roster", ScopeID: g1, Record: r2.Encode()}))
	roster = contentkey.VerifyRoster(string(org), g1, dir, root, []contentkey.Record{r1, r2})

	gk1, err := contentkey.PlanGroupCreate(alice.dev, g1, roster, root, dir, alicePins)
	must(err)
	var gWraps []store.E2EEGroupWrap
	for _, w := range gk1.Wraps {
		gWraps = append(gWraps, store.E2EEGroupWrap{
			GroupID: g1, Version: 1, UserID: w.TargetID, WrappedSeed: w.Ciphertext,
			WrapperID: alice.user.ID, WrapperDevice: alice.dev.DeviceID, WrapRecord: w.Record.Encode(),
		})
	}
	must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{
		ChainKind: "group", ScopeID: g1, Record: gk1.Record.Encode(),
		GroupKey:   &store.E2EEKeyVersion{ScopeID: g1, Version: 1, PublicKey: gk1.GroupKey.PublicKey()},
		GroupWraps: gWraps,
	}))
	gChain := contentkey.VerifyKeyChain(string(org), contentkey.KeyChainIn{Scope: "group", ID: g1, Dir: dir, Authority: roster}, []contentkey.Record{gk1.Record})

	const calID = "cal_shared_compat"
	must(st.Calendars().CreateCalendar(ctx, &store.Calendar{
		ID: calID, OrgID: org, OwnerKind: "group", OwnerID: calID, Slug: calID, Components: []string{"VEVENT"},
	}, 0))
	rosters := map[string]*contentkey.AuthChain{g1: roster}
	gr1, err := contentkey.PlanGrant(contentkey.GrantIn{
		Dev: adm.dev, CalendarID: calID, Root: root, Rosters: rosters,
		TargetKind: "group", TargetID: g1, Role: "editor", ConfirmedBootstrap: true,
	})
	must(err)
	must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{ChainKind: "grant", ScopeID: calID, Record: gr1.Encode()}))
	grants := contentkey.VerifyGrants(string(org), contentkey.Grants{Calendar: calID, Dir: dir, Root: root, Rosters: rosters}, []contentkey.Record{gr1})

	c1, err := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{
		Dev: alice.dev, CalendarID: calID, Grants: grants, Rosters: rosters,
		GroupChains: map[string]*contentkey.KeyChain{g1: gChain}, Dir: dir, Pins: alicePins,
	})
	must(err)
	var cgWraps []store.E2EECalendarGroupWrap
	for _, w := range c1.Wraps {
		cgWraps = append(cgWraps, store.E2EECalendarGroupWrap{
			CalendarID: calID, Version: 1, GroupID: w.TargetID, WrappedSeed: w.Ciphertext,
			WrapperID: alice.user.ID, WrapperDevice: alice.dev.DeviceID, WrapRecord: w.Record.Encode(),
		})
	}
	must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{
		ChainKind: "calendar", ScopeID: calID, Record: c1.Record.Encode(),
		CalendarKey:        &store.E2EEKeyVersion{ScopeID: calID, Version: 1, PublicKey: c1.CalendarKey.PublicKey()},
		CalendarGroupWraps: cgWraps,
	}))
	meta, err := c1.CalendarKey.SealCalendarMeta(string(org), "Shared Compat Calendar", "")
	must(err)
	must(st.E2EE().UpdateSealedCalendarMetadata(ctx, org, calID, meta, nil))

	// Store 4 objects of ~4 KiB each (~16 KiB single-member copy) so 2 holders require ~32 KiB
	// decoded output and ~52+ KiB merge working set.
	pad := strings.Repeat("S", 4096)
	for i := 0; i < 4; i++ {
		uid := "ev-sh-" + strconv.Itoa(i)
		raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:" + uid +
			"\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261216T090000Z\r\nDTEND:20261216T100000Z\r\nSUMMARY:Shared " + strconv.Itoa(i) + " " + pad +
			"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		sk, base, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
		must(err)
		plain, err := skeleton.EncodeBase(base, 0)
		must(err)
		part, err := c1.CalendarKey.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, uid, plain)
		must(err)
		sealed, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
		must(err)
		_, err = st.E2EE().PutSealedObject(ctx, org, &store.CalendarObject{
			CalendarID: calID, Name: "obj-sh-" + strconv.Itoa(i), UID: uid, Component: "VEVENT", Data: sk, Sealed: sealed,
		}, "", true, nil, store.OwnerLimits{})
		must(err)
	}

	signer, err := hybridsig.Generate()
	must(err)
	orig := defaultOpenerLimits
	t.Cleanup(func() { defaultOpenerLimits = orig })

	// Set budgets that would fit ONE member's copy (~20 KiB decoded, ~42 KiB memory) but NOT TWO
	// matched members opening the same shared calendar (~38 KiB decoded, ~65+ KiB memory).
	defaultOpenerLimits.maxDecodedOutputBytes = 24000
	defaultOpenerLimits.maxMemoryBytes = 44000
	out := filepath.Join(t.TempDir(), "shared-compat")
	_, compatErr := exportOrg(ctx, st, org, out, time.Now().UTC(), signer)
	if compatErr == nil {
		t.Fatal("expected compatibility refusal for 2-holder shared calendar exceeding archive decoded/memory limits")
	}
	errMsg := compatErr.Error()
	if !strings.Contains(errMsg, "-max-decoded-bytes ") || !strings.Contains(errMsg, "-max-memory-bytes ") {
		t.Fatalf("expected both -max-decoded-bytes and -max-memory-bytes in refusal, got: %s", errMsg)
	}

	// Parse the exact recommended flags out of the refusal message and prove they are sufficient
	// for kycalendar-open-export to open the -allow-large archive for both matched members.
	marker := "open with: kycalendar-open-export "
	idx := strings.Index(errMsg, marker)
	if idx < 0 {
		t.Fatalf("missing flag hint in error: %s", errMsg)
	}
	recommended := strings.Fields(strings.TrimSuffix(errMsg[idx+len(marker):], " ..."))

	if _, err := exportOrgWithOptions(ctx, st, org, out, time.Now().UTC(), exportOptions{Signer: signer, AllowLarge: true}); err != nil {
		t.Fatalf("exportOrgWithOptions(AllowLarge): %v", err)
	}
	pubFile := filepath.Join(t.TempDir(), "export.pub")
	must(os.WriteFile(pubFile, sealedexport.EncodePublicKey(signer.Public()), 0o644))
	bin := filepath.Join(t.TempDir(), "open-export")
	if b, err := exec.Command("go", "build", "-o", bin, "../kycalendar-open-export").CombinedOutput(); err != nil {
		t.Fatalf("build kycalendar-open-export: %v\n%s", err, b)
	}

	openedDir := filepath.Join(t.TempDir(), "opened")
	args := append([]string{"-in", out, "-out", openedDir, "-export-key", pubFile, "-recovery-code", "-"}, recommended...)
	cmd := exec.Command(bin, args...)
	cmd.Stdin = strings.NewReader(alice.code + "\n")
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("kycalendar-open-export with exact recommended flags %v failed: %v\n%s", recommended, err, msg)
	}
	for _, uid := range []string{alice.user.ID, carol.user.ID} {
		b, err := os.ReadFile(filepath.Join(openedDir, uid, calID+".ics"))
		if err != nil || !strings.Contains(string(b), "SUMMARY:Shared 0 ") || !strings.Contains(string(b), "SUMMARY:Shared 3 ") {
			t.Fatalf("member %s missing opened shared calendar %s: err=%v len=%d", uid, calID, err, len(b))
		}
	}
}

// Skeleton-only v2 objects have empty Sealed bytes and can expand during iCalendar merging (for
// example via RFC 5545 75-octet line folding of a long RDATE list, LF->CRLF normalization, and
// VCALENDAR wrapper lines). The exact -max-decoded-bytes and -max-member-decoded-bytes flags
// recommended by export-org must be sufficient for kycalendar-open-export to open the archive.
func TestExportOrgSkeletonOnlyLongLineCompatibilityRoundTrip(t *testing.T) {
	st := openBootstrapStore(t)
	ctx, org := context.Background(), store.DefaultOrg
	alice := enrollSealed(t, st, "skelcompat")

	// Build a valid v2 skeleton-only object with an unfolded ~8 KiB RDATE line and LF endings so
	// merging expands it past len(Data)+len(Sealed).
	var rdates []string
	baseDay := time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)
	for i := 0; i < 500; i++ {
		rdates = append(rdates, baseDay.AddDate(0, 0, i).Format("20060102T150405Z"))
	}
	longSkel := "BEGIN:VCALENDAR\nVERSION:2.0\nPRODID:x\nBEGIN:VEVENT\nUID:skel-long-rdate\nDTSTAMP:20261201T000000Z\nDTSTART:20270101T090000Z\nDTEND:20270101T100000Z\nRDATE:" +
		strings.Join(rdates, ",") + "\nSTATUS:CONFIRMED\nEND:VEVENT\nEND:VCALENDAR\n"
	if err := skeleton.ValidateV2([]byte(longSkel)); err != nil {
		t.Fatalf("long skeleton must be valid v2: %v", err)
	}
	if _, err := st.Calendars().PutObject(ctx, &store.CalendarObject{
		CalendarID: alice.cal, Name: "skel-long-rdate", UID: "skel-long-rdate", Component: "VEVENT", Data: []byte(longSkel),
	}, "", true, store.OwnerLimits{}); err != nil {
		t.Fatalf("put long skeleton-only object: %v", err)
	}

	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	orig := defaultOpenerLimits
	t.Cleanup(func() { defaultOpenerLimits = orig })
	defaultOpenerLimits.maxDecodedOutputBytes = 100
	defaultOpenerLimits.maxMemberDecodedOutputBytes = 100

	out := filepath.Join(t.TempDir(), "long-skel-compat")
	_, compatErr := exportOrg(ctx, st, org, out, time.Now().UTC(), signer)
	if compatErr == nil {
		t.Fatal("expected compatibility refusal for calendar exceeding tight decoded-output limits")
	}
	errMsg := compatErr.Error()
	if !strings.Contains(errMsg, "-max-decoded-bytes ") || !strings.Contains(errMsg, "-max-member-decoded-bytes ") {
		t.Fatalf("expected both -max-decoded-bytes and -max-member-decoded-bytes in refusal, got: %s", errMsg)
	}
	marker := "open with: kycalendar-open-export "
	idx := strings.Index(errMsg, marker)
	if idx < 0 {
		t.Fatalf("missing flag hint in error: %s", errMsg)
	}
	recommended := strings.Fields(strings.TrimSuffix(errMsg[idx+len(marker):], " ..."))

	if _, err := exportOrgWithOptions(ctx, st, org, out, time.Now().UTC(), exportOptions{Signer: signer, AllowLarge: true}); err != nil {
		t.Fatalf("exportOrgWithOptions(AllowLarge): %v", err)
	}
	pubFile := filepath.Join(t.TempDir(), "export.pub")
	if err := os.WriteFile(pubFile, sealedexport.EncodePublicKey(signer.Public()), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "open-export")
	if b, err := exec.Command("go", "build", "-o", bin, "../kycalendar-open-export").CombinedOutput(); err != nil {
		t.Fatalf("build kycalendar-open-export: %v\n%s", err, b)
	}

	openedDir := filepath.Join(t.TempDir(), "opened")
	args := append([]string{"-in", out, "-out", openedDir, "-export-key", pubFile, "-recovery-code", "-"}, recommended...)
	cmd := exec.Command(bin, args...)
	cmd.Stdin = strings.NewReader(alice.code + "\n")
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("kycalendar-open-export with exact recommended flags %v failed: %v\n%s", recommended, err, msg)
	}
	icsBytes, err := os.ReadFile(filepath.Join(openedDir, alice.user.ID, alice.cal+".ics"))
	if err != nil || !strings.Contains(string(icsBytes), "UID:skel-long-rdate") {
		t.Fatalf("opened calendar missing skeleton-only long RDATE object: err=%v len=%d", err, len(icsBytes))
	}
	// Also prove the recommended -max-decoded-bytes value itself (not just memory) covers the
	// folded merged ICS + calendar metadata bytes, and that setting defaultOpenerLimits just below
	// actual folded output refuses rather than letting an unopenable archive pass.
	actualDecoded := int64(len(icsBytes) + len("Calendar of skelcompat"))
	for i := 0; i+1 < len(recommended); i++ {
		if recommended[i] == "-max-decoded-bytes" {
			recDecoded, err := strconv.ParseInt(recommended[i+1], 10, 64)
			if err != nil || recDecoded < actualDecoded {
				t.Fatalf("recommended -max-decoded-bytes=%q < actual folded decoded bytes %d (err=%v)", recommended[i+1], actualDecoded, err)
			}
		}
	}
	defaultOpenerLimits = orig
	defaultOpenerLimits.maxDecodedOutputBytes = actualDecoded - 1
	defaultOpenerLimits.maxMemberDecodedOutputBytes = actualDecoded - 1
	if _, err := exportOrg(ctx, st, org, filepath.Join(t.TempDir(), "just-under-actual"), time.Now().UTC(), signer); err == nil {
		t.Fatalf("exportOrg accepted archive whose folded decoded output (%d bytes) exceeds maxDecodedOutputBytes (%d)", actualDecoded, actualDecoded-1)
	}
}

// A sealed organization export is distributed to members so each member can open their own
// calendars offline. Therefore export-org must never include unsealed plaintext calendars, legacy
// plaintext objects, or unsealed plaintext calendar metadata in a sealed archive: mixed
// plaintext/sealed exports are refused without leaving partial output behind.
func TestExportOrgDoesNotExposeOtherMembersPlaintextCalendars(t *testing.T) {
	ctx, org := context.Background(), store.DefaultOrg
	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: Alice has a sealed calendar and Bob has an unsealed plaintext calendar.
	t.Run("refuses unsealed plaintext calendar alongside sealed calendar", func(t *testing.T) {
		st := openBootstrapStore(t)
		_ = enrollSealed(t, st, "alice")
		bob := &store.User{ID: "usr_bob_plain", Username: "bobplain", Email: "bobplain@example.com", Role: "user", Status: "active", SSOProvider: "local"}
		if err := st.Users().CreateUser(ctx, bob); err != nil {
			t.Fatal(err)
		}
		if err := st.Calendars().CreateCalendar(ctx, &store.Calendar{
			ID: "cal_bob_plain", OrgID: org, OwnerKind: "user", OwnerID: bob.ID, Slug: "personal", Name: "Bob Private Plaintext", Components: []string{"VEVENT"},
		}, 0); err != nil {
			t.Fatal(err)
		}
		plainEv := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:bob-secret\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261214T090000Z\r\nDTEND:20261214T100000Z\r\nSUMMARY:Bob confidential HR review\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		if _, err := st.Calendars().PutObject(ctx, &store.CalendarObject{
			CalendarID: "cal_bob_plain", Name: "bob-secret", UID: "bob-secret", Component: "VEVENT", Data: []byte(plainEv),
		}, "", true, store.OwnerLimits{}); err != nil {
			t.Fatal(err)
		}

		out := filepath.Join(t.TempDir(), "mixed-org-export")
		if _, err := exportOrg(ctx, st, org, out, time.Now().UTC(), signer); err == nil {
			t.Fatal("exportOrg succeeded for mixed org containing another member's plaintext calendar")
		}
		if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("refused mixed export left output directory behind: %v", err)
		}
	})

	// Case 2: A sealed calendar also holds a legacy plaintext object.
	t.Run("refuses legacy plaintext object inside sealed calendar", func(t *testing.T) {
		st := openBootstrapStore(t)
		alice := enrollSealed(t, st, "alice")
		legacyPlain := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:legacy-plain\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261214T120000Z\r\nDTEND:20261214T130000Z\r\nSUMMARY:Legacy plaintext lunch\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		if _, err := st.Calendars().PutObject(ctx, &store.CalendarObject{
			CalendarID: alice.cal, Name: "legacy-plain", UID: "legacy-plain", Component: "VEVENT", Data: []byte(legacyPlain),
		}, "", true, store.OwnerLimits{}); err != nil {
			t.Fatal(err)
		}

		out := filepath.Join(t.TempDir(), "mixed-cal-export")
		if _, err := exportOrg(ctx, st, org, out, time.Now().UTC(), signer); err == nil {
			t.Fatal("exportOrg succeeded for sealed calendar holding a legacy plaintext object")
		}
		if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("refused mixed calendar export left output directory behind: %v", err)
		}
	})

	// Case 3: Fully sealed org exports ciphertext only, with zero plaintext .ics files.
	t.Run("fully sealed org writes no plaintext calendar files", func(t *testing.T) {
		st := openBootstrapStore(t)
		alice := enrollSealed(t, st, "alice")
		bob := enrollSealed(t, st, "bob")
		out := filepath.Join(t.TempDir(), "all-sealed-export")
		man, err := exportOrg(ctx, st, org, out, time.Now().UTC(), signer)
		if err != nil {
			t.Fatalf("exportOrg all sealed: %v", err)
		}
		if len(man.Calendars) != 2 || man.sealed() != 2 {
			t.Fatalf("expected 2 sealed calendars, got %+v", man.Calendars)
		}
		if err := filepath.WalkDir(out, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return walkErr
			}
			if strings.HasSuffix(p, ".ics") || strings.Contains(p, ".unmerged") {
				t.Errorf("sealed archive unexpectedly wrote plaintext file %s", p)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		aArch, err := openexport.Open(out, alice.secret, openexport.Options{ExportKey: signer.Public()})
		if err != nil || len(aArch.Members) != 1 || len(aArch.Members[0].Calendars) != 1 || aArch.Members[0].Calendars[0].ID != alice.cal {
			t.Fatalf("alice opened unexpected calendars: %+v %v", aArch, err)
		}
		bArch, err := openexport.Open(out, bob.secret, openexport.Options{ExportKey: signer.Public()})
		if err != nil || len(bArch.Members) != 1 || len(bArch.Members[0].Calendars) != 1 || bArch.Members[0].Calendars[0].ID != bob.cal {
			t.Fatalf("bob opened unexpected calendars: %+v %v", bArch, err)
		}
	})
}

// Server writes must reject object names/UIDs exceeding sealedexport.MaxObjectNameBytes /
// MaxObjectUIDBytes, export-org compatibility checks must flag any legacy oversized identifiers
// unless -allow-large is passed, and openexport must isolate any oversized object as a bounded
// problem entry while recovering all unaffected objects and calendars cleanly.
func TestExportOrgAndOpenerIsolateOversizedObjectIdentifiers(t *testing.T) {
	st := openBootstrapStore(t)
	ctx, org := context.Background(), store.DefaultOrg
	alice := enrollSealed(t, st, "alice")
	bob := enrollSealed(t, st, "bob")

	longUID := "uid-" + strings.Repeat("x", 1100)
	longName := "name-" + strings.Repeat("n", 1100)
	rawLong := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:" + longUID +
		"\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261215T090000Z\r\nDTEND:20261215T100000Z\r\nSUMMARY:Oversized UID secret\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	sk, base, err := skeleton.SplitV2([]byte(rawLong), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := skeleton.EncodeBase(base, 0)
	if err != nil {
		t.Fatal(err)
	}
	part, err := alice.key.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, longUID, pb)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Server writes must reject both oversized UID and oversized Name with store.ErrObjectTooLarge.
	if _, err := st.E2EE().PutSealedObject(ctx, org, &store.CalendarObject{
		CalendarID: alice.cal, Name: "ok-name", UID: longUID, Component: "VEVENT", Data: sk, Sealed: sealed,
	}, "", true, nil, store.OwnerLimits{}); !errors.Is(err, store.ErrObjectTooLarge) {
		t.Fatalf("PutSealedObject with oversized UID: got %v, want ErrObjectTooLarge", err)
	}
	if _, err := st.E2EE().PutSealedObject(ctx, org, &store.CalendarObject{
		CalendarID: alice.cal, Name: longName, UID: "ok-uid", Component: "VEVENT", Data: sk, Sealed: sealed,
	}, "", true, nil, store.OwnerLimits{}); !errors.Is(err, store.ErrObjectTooLarge) {
		t.Fatalf("PutSealedObject with oversized Name: got %v, want ErrObjectTooLarge", err)
	}
	if _, err := st.Calendars().PutObject(ctx, &store.CalendarObject{
		CalendarID: alice.cal, Name: "ok-name-plain", UID: longUID, Component: "VEVENT", Data: sk,
	}, "", true, store.OwnerLimits{}); !errors.Is(err, store.ErrObjectTooLarge) {
		t.Fatalf("PutObject with oversized UID: got %v, want ErrObjectTooLarge", err)
	}
	// checkOpenerCompatibility also flags legacy oversized identifiers so export-org refuses unless -allow-large.
	exceeded, _ := checkOpenerCompatibility(1024, &sealedexport.Commitment{}, 1, []sealedCalendarSnapshot{{ID: alice.cal, OversizedIdentCount: 1}}, nil, 0, defaultOpenerLimits)
	if len(exceeded) == 0 || !strings.Contains(strings.Join(exceeded, ";"), "oversized_object_identifiers=1") {
		t.Fatalf("expected checkOpenerCompatibility to flag oversized_object_identifiers=1, got: %v", exceeded)
	}

	// 2. Simulate an existing archive containing a signed oversized-UID object alongside valid
	// sealed objects for Alice and Bob: export-org refuses without -allow-large, exports cleanly
	// with AllowLarge, and openexport recovers unaffected objects while reporting ONLY the
	// oversized object as a problem.
	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "legacy-oversized-export")
	if _, err := exportOrg(ctx, st, org, out, time.Now().UTC(), signer); err != nil {
		t.Fatalf("baseline exportOrg: %v", err)
	}
	// Inject the oversized-UID object into alice's exported calendar file and re-sign the archive
	// (modeling a pre-existing signed archive from before the write limit).
	calPath := filepath.Join(out, filepath.FromSlash(sealedexport.CalendarFile("cal_alice")))
	rawCal, err := os.ReadFile(calPath)
	if err != nil {
		t.Fatal(err)
	}
	var cal sealedexport.Calendar
	if err := json.Unmarshal(rawCal, &cal); err != nil {
		t.Fatal(err)
	}
	cal.Objects = append(cal.Objects, sealedexport.Object{Name: "obj-oversized-uid", UID: longUID, Skeleton: sk, Sealed: sealed})
	mutCal, err := json.Marshal(cal)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(calPath, mutCal, 0o600); err != nil {
		t.Fatal(err)
	}
	resignExportCommitment(t, out, signer, nil)

	aArch, err := openexport.Open(out, alice.secret, openexport.Options{ExportKey: signer.Public()})
	if err != nil {
		t.Fatalf("openexport.Open aborted entire archive on single oversized UID object: %v", err)
	}
	if len(aArch.Members) != 1 || len(aArch.Members[0].Calendars) != 1 {
		t.Fatalf("unexpected alice archive: %+v", aArch)
	}
	aCal := aArch.Members[0].Calendars[0]
	if aCal.Items != 1 || !strings.Contains(string(aCal.ICS), "Secret alice dentist") || strings.Contains(string(aCal.ICS), "Oversized UID secret") {
		t.Fatalf("alice unaffected event was not recovered cleanly: items=%d ics=%s", aCal.Items, aCal.ICS)
	}
	if len(aCal.Problems) != 1 || !strings.HasPrefix(aCal.Problems[0], "obj-oversized-uid:") {
		t.Fatalf("expected exactly 1 bounded problem for oversized UID object, got: %v", aCal.Problems)
	}
	bArch, err := openexport.Open(out, bob.secret, openexport.Options{ExportKey: signer.Public()})
	if err != nil || len(bArch.Members) != 1 || len(bArch.Members[0].Calendars) != 1 || bArch.Members[0].Calendars[0].Items != 1 {
		t.Fatalf("bob unaffected calendar did not open cleanly: %+v %v", bArch, err)
	}
}

// A roster chain keeps its graph and per-record state in memory, so the opener must charge all of
// it to MaxMemoryBytes. Adding one long roster history to a signed archive raises the smallest
// limit that opens it by at least the chain's retained size, and any lower limit fails closed
// before a calendar is handed out.
func TestOpenExportBoundsRetainedRosterState(t *testing.T) {
	st := openBootstrapStore(t)
	ctx, org := context.Background(), store.DefaultOrg
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	adm := enrollSealed(t, st, "adm")
	members := []sealedMember{enrollSealed(t, st, "m000")}
	dir := contentkey.Directory{}
	addDir := func(m sealedMember) {
		bc := contentkey.VerifyBundles(string(org), m.user.ID, []contentkey.Record{m.bundleRec})
		dc := contentkey.VerifyDeviceChain(string(org), m.user.ID, bc.Identities, []contentkey.Record{m.deviceRec})
		dir[m.user.ID] = &contentkey.Account{Bundles: bc, Devices: dc}
	}
	addDir(adm)
	addDir(members[0])
	for i := 1; i < 80; i++ {
		m := enrollSealed(t, st, "m"+strconv.Itoa(1000+i))
		members = append(members, m)
		addDir(m)
	}

	// The smallest memory limit that opens the archive, found by bisection.
	minLimit := func(out string, signer *hybridsig.PrivateKey) int64 {
		lo, hi := int64(1), int64(256<<20)
		for lo < hi {
			mid := (lo + hi) / 2
			called := 0
			_, err := openexport.OpenStream(out, members[0].secret, openexport.Options{ExportKey: signer.Public(), Limits: openexport.Limits{MaxMemoryBytes: mid}},
				func(string, openexport.Calendar) error { called++; return nil })
			switch {
			case err == nil:
				hi = mid
			case errors.Is(err, openexport.ErrLimitExceeded) && called == 0:
				lo = mid + 1
			default:
				t.Fatalf("limit %d: err=%v callbacks=%d, want success or ErrLimitExceeded with none", mid, err, called)
			}
		}
		return lo
	}
	outBase, signerBase, _ := exportSealed(t, st)
	base := minLimit(outBase, signerBase)

	// The -max-memory-bytes that export-org recommends: forcing the memory check to fail makes it
	// print the value it would publish with.
	orig := defaultOpenerLimits
	t.Cleanup(func() { defaultOpenerLimits = orig })
	recommend := func() int64 {
		defaultOpenerLimits.maxMemoryBytes = 1
		defer func() { defaultOpenerLimits = orig }()
		_, err := exportOrg(ctx, st, org, filepath.Join(t.TempDir(), "rec"), time.Now().UTC(), signerBase)
		m := regexp.MustCompile(`-max-memory-bytes (\d+)`).FindStringSubmatch(fmt.Sprint(err))
		if m == nil {
			t.Fatalf("export-org did not recommend -max-memory-bytes: %v", err)
		}
		n, _ := strconv.ParseInt(m[1], 10, 64)
		return n
	}
	recBase := recommend()

	gen, err := contentkey.PlanOrgRootGenesis(adm.dev, dir[adm.user.ID].Bundles, "confirm", 0, nil)
	must(err)
	must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{ChainKind: "org-root", ScopeID: string(org), Record: gen.Encode()}))
	root := contentkey.VerifyOrgRoot(string(org), dir, nil, []contentkey.Record{gen})

	const g = "grp_long_roster"
	must(st.Groups().CreateGroup(ctx, &store.Group{ID: g, DisplayName: g, OrgID: org}))
	var recs []contentkey.Record
	var roster *contentkey.AuthChain
	for i, m := range members {
		in := contentkey.RosterAddIn{Dev: adm.dev, GroupID: g, Root: root, Dir: dir, MemberAccount: m.user.ID}
		in.MemberBundle, _ = dir[m.user.ID].Bundles.Head()
		if i > 0 {
			in.Dev, in.Roster = members[0].dev, roster
		}
		r, err := contentkey.PlanRosterAdd(in)
		must(err)
		must(st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{ChainKind: "roster", ScopeID: g, Record: r.Encode()}))
		recs = append(recs, r)
		roster = contentkey.VerifyRoster(string(org), g, dir, root, recs)
	}
	retained := roster.RetainedBytes()

	out, signer, _ := exportSealed(t, st)
	if got := minLimit(out, signer) - base; got < retained {
		t.Fatalf("a %d-byte roster chain raises the smallest opening limit by only %d bytes", retained, got)
	}
	arch, err := openexport.Open(out, members[0].secret, openexport.Options{ExportKey: signer.Public()})
	if err != nil || len(arch.Members) != 1 || len(arch.Members[0].Calendars) != 1 {
		t.Fatalf("default limits: %+v %v", arch, err)
	}

	// The exporter's recommendation must grow with the roster as the opener's limit does, and
	// must open the archive.
	if got := recommend() - recBase; got < retained {
		t.Fatalf("a %d-byte roster chain raises the recommended -max-memory-bytes by only %d bytes", retained, got)
	}
	_, err = openexport.OpenStream(out, members[0].secret, openexport.Options{ExportKey: signer.Public(), Limits: openexport.Limits{MaxMemoryBytes: recommend()}},
		func(string, openexport.Calendar) error { return nil })
	if err != nil {
		t.Fatalf("recommended -max-memory-bytes does not open the archive: %v", err)
	}
}

// A calendar with objects keeps its grants-chain verification peak: a long grant history and a
// small event must still raise the memory recommendation above the grants chain's retained size.
func TestOpenerCompatibilityKeepsGrantPeakWithObjects(t *testing.T) {
	grant := defaultOpenerLimits.maxMemoryBytes * 2
	cals := []sealedCalendarSnapshot{{ID: "cal", ObjectCount: 1, PlainBytes: 64, MetaBytes: 32, MaxObjBytes: 64, GrantBytes: grant}}
	exceeded, _ := checkOpenerCompatibility(1024, &sealedexport.Commitment{}, 1, cals, nil, 0, defaultOpenerLimits)
	var got, limit int64
	for _, e := range exceeded {
		if _, err := fmt.Sscanf(e, "memory_bytes=%d>%d", &got, &limit); err == nil {
			break
		}
	}
	if got < grant {
		t.Fatalf("memory estimate %d below grants chain %d (exceeded: %v)", got, grant, exceeded)
	}
}

// addSealedCalendar creates a personal calendar for owner, with a sealed name of nameLen bytes.
func addSealedCalendar(t *testing.T, st store.Store, owner sealedMember, calID string, nameLen int) *contentkey.CalendarKey {
	t.Helper()
	ctx, org := context.Background(), store.DefaultOrg
	bc := contentkey.VerifyBundles(string(org), owner.user.ID, []contentkey.Record{owner.bundleRec})
	dc := contentkey.VerifyDeviceChain(string(org), owner.user.ID, bc.Identities, []contentkey.Record{owner.deviceRec})
	plan, err := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{Dev: owner.dev, CalendarID: calID, Owner: owner.user.ID,
		Dir: contentkey.Directory{owner.user.ID: {Bundles: bc, Devices: dc}}})
	if err != nil {
		t.Fatal(err)
	}
	meta, err := plan.CalendarKey.SealCalendarMeta(string(org), strings.Repeat("n", nameLen), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.E2EE().CreateSealedCalendar(ctx, org, &store.Calendar{ID: calID, OwnerKind: "user", OwnerID: owner.user.ID, Slug: calID, Components: []string{"VEVENT"}},
		meta, plan.Record.Encode(), plan.Wraps[0].Record.Encode(), plan.Wraps[0].Ciphertext, 0); err != nil {
		t.Fatal(err)
	}
	return plan.CalendarKey
}

// putSealedEvent stores one event in calID sealed under key. A key that is not calID's makes an
// object that is well formed but does not open.
func putSealedEvent(t *testing.T, st store.Store, calID string, key *contentkey.CalendarKey, name, uid, summary string) {
	t.Helper()
	org := store.DefaultOrg
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\nSUMMARY:" + summary + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	sk, base, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := skeleton.EncodeBase(base, 0)
	if err != nil {
		t.Fatal(err)
	}
	part, err := key.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, uid, plain)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.E2EE().PutSealedObject(context.Background(), org, &store.CalendarObject{CalendarID: calID, Name: name, UID: uid, Component: "VEVENT", Data: sk, Sealed: sealed}, "", true, nil, store.OwnerLimits{}); err != nil {
		t.Fatal(err)
	}
}

// Calendar IDs are client-chosen and unbounded in storage, so an archive file must not be named
// from the whole ID: a long one would exceed the filesystem's name limit and abort the export.
func TestExportOrgSealedLongCalendarIDRoundTrip(t *testing.T) {
	if os.Getenv("KY_TEST_POSTGRES_DSN") != "" {
		t.Skip("PostgreSQL stores calendar IDs in 64 bytes; long legacy IDs exist on SQLite only")
	}
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	longID := "cal_" + strings.Repeat("x", 300)
	putSealedEvent(t, st, longID, addSealedCalendar(t, st, alice, longID, 10), "obj-long", "ev-long", "Long id dentist")
	out, _, opts := exportSealed(t, st)
	arch, err := openexport.Open(out, alice.secret, opts)
	if err != nil || len(arch.Members) != 1 {
		t.Fatalf("open: %+v %v", arch, err)
	}
	var found bool
	for _, c := range arch.Members[0].Calendars {
		if c.ID == longID {
			found = true
			if c.Items != 1 || !strings.Contains(string(c.ICS), "Long id dentist") || len(c.Problems) != 0 {
				t.Fatalf("long-ID calendar did not open whole: items=%d problems=%v", c.Items, c.Problems)
			}
		}
	}
	if !found || len(arch.Members[0].Calendars) != 2 {
		t.Fatalf("calendars: %+v", arch.Members[0].Calendars)
	}
}

// minOpenLimit is the smallest MaxMemoryBytes that opens out, by bisection.
func minOpenLimit(t *testing.T, out string, signer *hybridsig.PrivateKey, secret []byte) int64 {
	t.Helper()
	lo, hi := int64(1), int64(256<<20)
	for lo < hi {
		mid := (lo + hi) / 2
		_, err := openexport.OpenStream(out, secret, openexport.Options{ExportKey: signer.Public(), Limits: openexport.Limits{MaxMemoryBytes: mid}},
			func(string, openexport.Calendar) error { return nil })
		switch {
		case err == nil:
			hi = mid
		case errors.Is(err, openexport.ErrLimitExceeded):
			lo = mid + 1
		default:
			t.Fatalf("limit %d: %v", mid, err)
		}
	}
	return lo
}

// recommendedMemory is the -max-memory-bytes export-org publishes for the current store: forcing
// the memory check to fail makes it print the value.
func recommendedMemory(t *testing.T, st store.Store, signer *hybridsig.PrivateKey) int64 {
	t.Helper()
	orig := defaultOpenerLimits
	defaultOpenerLimits.maxMemoryBytes = 1
	defer func() { defaultOpenerLimits = orig }()
	_, err := exportOrg(context.Background(), st, store.DefaultOrg, filepath.Join(t.TempDir(), "rec"), time.Now().UTC(), signer)
	m := regexp.MustCompile(`-max-memory-bytes (\d+)`).FindStringSubmatch(fmt.Sprint(err))
	if m == nil {
		t.Fatalf("export-org did not recommend -max-memory-bytes: %v", err)
	}
	n, _ := strconv.ParseInt(m[1], 10, 64)
	return n
}

// Objects that do not open are reported by name and the opener keeps those reports for the whole
// run, so the exporter must charge them: with many calendars of undecryptable objects named at the
// length limit, the -max-memory-bytes it recommends opens the archive.
func TestExportOrgCompatibilityAccountsForRetainedProblems(t *testing.T) {
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	bob := enrollSealed(t, st, "bob")
	// Many calendars with one bad object each: each calendar's own estimate is small, so only the
	// total the opener keeps across calendars can raise it.
	for c := 0; c < 300; c++ {
		calID := "cal_alice_bad" + strconv.Itoa(c)
		addSealedCalendar(t, st, alice, calID, 10)
		name := fmt.Sprintf("%04d-", c) + strings.Repeat("n", sealedexport.MaxObjectNameBytes-5)
		putSealedEvent(t, st, calID, bob.key, name, fmt.Sprintf("ev-%d", c), "x")
	}
	out, signer, opts := exportSealed(t, st)
	arch, err := openexport.Open(out, alice.secret, opts)
	if err != nil {
		t.Fatalf("default limits: %v", err)
	}
	kept := len(arch.Members[0].Unopened)
	for _, c := range arch.Members[0].Calendars {
		if strings.HasPrefix(c.ID, "cal_alice_bad") && len(c.Problems) == 0 {
			t.Fatalf("calendar %s with undecryptable objects reported no problem", c.ID)
		}
		kept += len(c.Problems)
	}
	// The cap, plus one omitted line per calendar and one for the unopened ones.
	if limit := sealedexport.MaxDiagnosticsPerHolder + len(arch.Members[0].Calendars) + 1; kept > limit {
		t.Fatalf("opener kept %d diagnostic strings for one member, want at most %d", kept, limit)
	}
	rec := recommendedMemory(t, st, signer)
	if min := minOpenLimit(t, out, signer, alice.secret); rec < min {
		t.Fatalf("recommended -max-memory-bytes %d is below the smallest limit that opens the archive (%d)", rec, min)
	}
	if _, err := openexport.OpenStream(out, alice.secret, openexport.Options{ExportKey: opts.ExportKey, Limits: openexport.Limits{MaxMemoryBytes: rec}},
		func(string, openexport.Calendar) error { return nil }); err != nil {
		t.Fatalf("recommended -max-memory-bytes does not open the archive: %v", err)
	}

	// With nothing else changing, the estimate grows with the failures a member's calendars can
	// produce, up to the cap.
	recommendation := func(objects int) int64 {
		var cals []sealedCalendarSnapshot
		holders := map[string][]string{}
		for i := 0; i < 4; i++ {
			id := "cal" + strconv.Itoa(i)
			cals = append(cals, sealedCalendarSnapshot{ID: id, ObjectCount: objects, PlainBytes: 64, MaxObjBytes: 64})
			holders[id] = []string{"usr"}
		}
		lim := defaultOpenerLimits
		lim.maxMemoryBytes = 1
		_, flags := checkOpenerCompatibility(1024, &sealedexport.Commitment{}, len(cals), cals, holders, 0, lim)
		var n int64
		for _, f := range flags {
			fmt.Sscanf(f, "-max-memory-bytes %d", &n)
		}
		return n
	}
	perString := int64(sealedexport.MaxProblemBytes + sealedexport.DiagnosticOverheadBytes)
	// 4 calendars of 30 objects can fail 128 times, of 300 objects 1208 times, capped at 256.
	if got, want := recommendation(300)-recommendation(30), int64(sealedexport.MaxDiagnosticsPerHolder-128)*perString; got < want {
		t.Fatalf("more possible failures raise the recommended -max-memory-bytes by %d, want at least %d", got, want)
	}
}

// The opener holds every calendar's metadata and the current grants chain at once, so a limit
// that fits either alone but not both must be refused, and the recommendation must cover both.
func TestOpenerCompatibilityChargesMetadataWithGrants(t *testing.T) {
	const meta, grants = 4 << 20, 4 << 20
	cals := []sealedCalendarSnapshot{{ID: "cal", ObjectCount: 1, PlainBytes: 64 + meta, MetaBytes: meta, MaxObjBytes: 64, GrantBytes: grants}}
	lim := defaultOpenerLimits
	lim.maxMemoryBytes = 6 << 20 // each fits (about 4 MiB), both together (8 MiB) do not
	exceeded, flags := checkOpenerCompatibility(1024, &sealedexport.Commitment{}, 1, cals, nil, 0, lim)
	if !strings.Contains(strings.Join(exceeded, ";"), "memory_bytes=") {
		t.Fatalf("metadata and grants together exceed the limit but were accepted: %v", exceeded)
	}
	var rec int64
	for _, f := range flags {
		fmt.Sscanf(f, "-max-memory-bytes %d", &rec)
	}
	if rec < meta+grants {
		t.Fatalf("recommended -max-memory-bytes %d does not cover metadata+grants %d", rec, meta+grants)
	}
	lim.maxMemoryBytes = rec
	if exceeded, _ := checkOpenerCompatibility(1024, &sealedexport.Commitment{}, 1, cals, nil, 0, lim); len(exceeded) != 0 {
		t.Fatalf("the recommended limit is still refused: %v", exceeded)
	}
}

// A calendar whose skeletons already show more time zone definitions than kycalendar-open-export
// opens by default is refused like any other limit, leaving nothing, unless -allow-large; the
// error names the -max-timezones value. Definitions count as the opener counts them.
func TestExportOrgRefusesTimezoneVariantsOverOpenerLimit(t *testing.T) {
	st := openBootstrapStore(t)
	ctx, org := context.Background(), store.DefaultOrg
	alice := enrollSealed(t, st, "tzlimit")
	put := func(uid, zone string) {
		t.Helper()
		skel := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\n" + zone + "BEGIN:VEVENT\r\nUID:" + uid +
			"\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Custom/Shared:20261210T090000\r\nDTEND;TZID=Custom/Shared:20261210T100000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		if err := skeleton.ValidateV2([]byte(skel)); err != nil {
			t.Fatalf("skeleton %s: %v", uid, err)
		}
		if _, err := st.Calendars().PutObject(ctx, &store.CalendarObject{
			CalendarID: alice.cal, Name: uid, UID: uid, Component: "VEVENT", Data: []byte(skel),
		}, "", true, store.OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	orig := defaultOpenerLimits
	t.Cleanup(func() { defaultOpenerLimits = orig })

	// The same zone written with its rule's properties in another order is one definition to the
	// opener, so it must count once.
	put("same-a", "BEGIN:VTIMEZONE\r\nTZID:Custom/Shared\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0000\r\nTZOFFSETTO:+0100\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n")
	put("same-b", "BEGIN:VTIMEZONE\r\nTZID:Custom/Shared\r\nBEGIN:STANDARD\r\nTZOFFSETTO:+0100\r\nTZOFFSETFROM:+0000\r\nDTSTART:19700101T000000\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n")
	defaultOpenerLimits.maxTimezones = 1
	if _, err := exportOrg(ctx, st, org, filepath.Join(t.TempDir(), "within"), time.Now().UTC(), signer); err != nil {
		t.Fatalf("one zone in two spellings must publish under a limit of one: %v", err)
	}
	defaultOpenerLimits = orig

	// With the one above, 1,025 distinct valid definitions: one past what kycalendar-open-export opens.
	for i := range calexport.DefaultMaxTimezones {
		put(fmt.Sprintf("tz-%04d", i), fmt.Sprintf("BEGIN:VTIMEZONE\r\nTZID:Custom/Shared\r\nBEGIN:STANDARD\r\nDTSTART:%04d0101T000000\r\n"+
			"TZOFFSETFROM:+0000\r\nTZOFFSETTO:+0200\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n", 1000+i))
	}
	parent := t.TempDir()
	out := filepath.Join(parent, "over")
	_, err = exportOrg(ctx, st, org, out, time.Now().UTC(), signer)
	for _, want := range []string{"timezones_per_calendar=1025>1024", "-max-timezones 1025"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("export over the time zone limit = %v, want an error containing %q", err, want)
		}
	}
	if left, err := os.ReadDir(parent); err != nil || len(left) != 0 {
		t.Fatalf("a refused export left %v (%v) beside -out", left, err)
	}
	if _, err := exportOrgWithOptions(ctx, st, org, out, time.Now().UTC(), exportOptions{Signer: signer, AllowLarge: true}); err != nil {
		t.Fatalf("-allow-large: %v", err)
	}
}

// Sealed zone properties (TZNAME here) make definitions distinct where export-org sees only one,
// so a calendar with 1,025 of them exports; kycalendar-open-export then names the -max-timezones
// value that opens it, and opens it with that value.
func TestOpenExportRecoversTimezoneVariantsTheServerCannotSee(t *testing.T) {
	st := openBootstrapStore(t)
	org := store.DefaultOrg
	alice := enrollSealed(t, st, "alice")
	const n = calexport.DefaultMaxTimezones + 1
	for i := range n {
		uid := fmt.Sprintf("tz-%04d", i)
		raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VTIMEZONE\r\nTZID:Custom/Shared\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\n" +
			"TZOFFSETFROM:+0000\r\nTZOFFSETTO:+0100\r\nTZNAME:Z" + strconv.Itoa(i) + "\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\nBEGIN:VEVENT\r\nUID:" + uid +
			"\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Custom/Shared:20261210T090000\r\nDTEND;TZID=Custom/Shared:20261210T100000\r\nSUMMARY:Zone " + strconv.Itoa(i) + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		sk, base, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
		if err != nil {
			t.Fatal(err)
		}
		plain, err := skeleton.EncodeBase(base, 0)
		if err != nil {
			t.Fatal(err)
		}
		part, err := alice.key.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, uid, plain)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.E2EE().PutSealedObject(context.Background(), org, &store.CalendarObject{CalendarID: alice.cal, Name: uid, UID: uid, Component: "VEVENT", Data: sk, Sealed: sealed}, "", true, nil, store.OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	in, signer, _ := exportSealed(t, st)
	pubFile := filepath.Join(t.TempDir(), "export.pub")
	if err := os.WriteFile(pubFile, sealedexport.EncodePublicKey(signer.Public()), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "open-export")
	if out, err := exec.Command("go", "build", "-o", bin, "../kycalendar-open-export").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	open := func(args ...string) (string, string, error) {
		out := filepath.Join(t.TempDir(), "opened")
		c := exec.Command(bin, append([]string{"-in", in, "-out", out, "-export-key", pubFile, "-recovery-code", "-"}, args...)...)
		c.Stdin = strings.NewReader(alice.code + "\n")
		b, err := c.CombinedOutput()
		return string(b), out, err
	}
	output, _, err := open()
	if err == nil || !strings.Contains(output, fmt.Sprintf("%d distinct time zone definitions, over the limit of %d; open the archive again with -max-timezones %d", n, calexport.DefaultMaxTimezones, n)) {
		t.Fatalf("default limits: %v\n%s", err, output)
	}
	output, out, err := open("-max-timezones", strconv.Itoa(n))
	if err != nil {
		t.Fatalf("-max-timezones %d: %v\n%s", n, err, output)
	}
	ics, err := os.ReadFile(filepath.Join(out, "usr_alice", "cal_alice.ics"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(ics), "BEGIN:VTIMEZONE"); got != n || !strings.Contains(string(ics), "TZNAME:Z1024") {
		t.Fatalf("opened %d time zones, want %d", got, n)
	}
}

// An object an older or faulty client sealed with a parameter value over 1 KiB cannot be merged,
// but it is not lost: from server storage through export-org to the offline opener, its text is
// saved byte for byte in its own file beside the calendar, report.json and standard error name
// that file, the calendar is partly recovered with its other events, and the exit is non-zero.
func TestOpenExportKeepsObjectWithOverlongParameterToImportByHand(t *testing.T) {
	st := openBootstrapStore(t)
	org := store.DefaultOrg
	alice := enrollSealed(t, st, "alice")
	event := func(uid, summary string) string {
		return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261201T000000Z\r\n" +
			"DTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\n" + summary + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	}
	long := event("long-1", `SUMMARY;ALTREP="https://x.test/`+strings.Repeat("a", calendar.MaxParamValue+1)+`":Board review`)
	put := func(uid, raw, sealedICal string) {
		t.Helper()
		sk, base, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
		if err != nil {
			t.Fatal(err)
		}
		if sealedICal != "" {
			base.ICal = []byte(sealedICal) // what a client without the parameter check sealed
		}
		plain, err := skeleton.EncodeBase(base, 0)
		if err != nil {
			t.Fatal(err)
		}
		part, err := alice.key.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, uid, plain)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.E2EE().PutSealedObject(context.Background(), org, &store.CalendarObject{CalendarID: alice.cal, Name: uid + ".ics", UID: uid, Component: "VEVENT", Data: sk, Sealed: sealed}, "", true, nil, store.OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	put("ok-1", event("ok-1", "SUMMARY:Standup"), "")
	put("long-1", event("long-1", "SUMMARY:Board review"), long)

	in, signer, _ := exportSealed(t, st)
	pubFile := filepath.Join(t.TempDir(), "export.pub")
	if err := os.WriteFile(pubFile, sealedexport.EncodePublicKey(signer.Public()), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "open-export")
	if out, err := exec.Command("go", "build", "-o", bin, "../kycalendar-open-export").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	out := filepath.Join(t.TempDir(), "opened")
	c := exec.Command(bin, "-in", in, "-out", out, "-export-key", pubFile, "-recovery-code", "-")
	c.Stdin = strings.NewReader(alice.code + "\n")
	b, err := c.CombinedOutput()
	output := string(b)
	const saved = "cal_alice.import-by-hand/long-1.ics"
	if err == nil || !strings.Contains(output, "object long-1.ics did not go into cal_alice.ics; saved as usr_alice/"+saved+" to check and import by hand") {
		t.Fatalf("open: %v\n%s", err, output)
	}
	if got, err := os.ReadFile(filepath.Join(out, "usr_alice", filepath.FromSlash(saved))); err != nil || string(got) != long {
		t.Fatalf("saved object: %v, byte-identical %v", err, string(got) == long)
	}
	ics, err := os.ReadFile(filepath.Join(out, "usr_alice", "cal_alice.ics"))
	if err != nil || !strings.Contains(string(ics), "SUMMARY:Standup") || strings.Contains(string(ics), "Board review") {
		t.Fatalf("calendar file: %v\n%s", err, ics)
	}
	var rep struct {
		Calendars []struct {
			Status       string
			Missing      int
			Problems     []string
			ImportByHand []struct{ Object, File, Note string } `json:"import_by_hand"`
		}
	}
	rb, err := os.ReadFile(filepath.Join(out, "usr_alice", "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rb, &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Calendars) != 1 {
		t.Fatalf("report: %s", rb)
	}
	rc := rep.Calendars[0]
	if rc.Status != "partly_recovered" || rc.Missing != 1 || len(rc.ImportByHand) != 1 || rc.ImportByHand[0].Object != "long-1.ics" ||
		rc.ImportByHand[0].File != saved || !strings.Contains(rc.ImportByHand[0].Note, "as last sealed in full") ||
		len(rc.Problems) != 1 || !strings.Contains(rc.Problems[0], "parameter value too long; kept to import by hand") {
		t.Fatalf("report: %s", rb)
	}
}

// On a multi-tenant server a username is what somebody signs in with, and the archive goes to every member:
// it names people by their calendar address alone.
func TestHostedExportNamesPeopleByAddress(t *testing.T) {
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice").user
	alice.Username = "alice@private.example"
	if err := st.Users().UpdateUser(t.Context(), alice); err != nil {
		t.Fatal(err)
	}
	for mode, named := range map[string]bool{"single": true, "multi": false} {
		if err := st.Settings().SetSetting(t.Context(), store.TenancySetting, mode); err != nil {
			t.Fatal(err)
		}
		out, _, _ := exportSealed(t, st)
		found, address := false, false
		if err := filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			raw, err := os.ReadFile(p)
			found = found || strings.Contains(string(raw), "private.example")
			address = address || strings.Contains(string(raw), "alice@example.com")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if found != named || !address {
			t.Errorf("%s: the username is there %v, the address %v", mode, found, address)
		}
	}
}
