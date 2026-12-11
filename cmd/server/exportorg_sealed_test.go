package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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

func exportSealed(t *testing.T, st store.Store) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "export")
	if _, err := exportOrg(context.Background(), st, store.DefaultOrg, out, time.Now().UTC()); err != nil {
		t.Fatalf("export-org: %v", err)
	}
	return out
}

// An export-org archive of sealed calendars opens on a client with the member's recovery code,
// holds no content the server could read, and says it is ciphertext. Another member's code opens
// none of it.
func TestExportOrgSealedArchiveOpensWithRecoveryCode(t *testing.T) {
	st := openBootstrapStore(t)
	alice, bob := enrollSealed(t, st, "alice"), enrollSealed(t, st, "bob")
	out := exportSealed(t, st)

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

	res, err := openexport.Open(out, alice.secret)
	if err != nil || len(res) != 1 || res[0].UserID != alice.user.ID {
		t.Fatalf("alice's code: %+v %v", res, err)
	}
	if len(res[0].Calendars) != 1 || res[0].Calendars[0].ID != alice.cal || res[0].Calendars[0].Name != "Calendar of alice" || len(res[0].Calendars[0].Problems) != 0 {
		t.Fatalf("alice's calendars: %+v", res[0])
	}
	if ics := string(res[0].Calendars[0].ICS); !strings.Contains(ics, "SUMMARY:Secret alice dentist") || strings.Contains(ics, "bob") {
		t.Fatalf("alice's ICS: %s", ics)
	}
	if len(res[0].Unopened) != 1 || !strings.HasPrefix(res[0].Unopened[0], bob.cal+":") {
		t.Fatalf("bob's calendar is not alice's to open: %v", res[0].Unopened)
	}
	if _, err := openexport.Open(out, bytes.Repeat([]byte{7}, 16)); !errors.Is(err, openexport.ErrNoMember) {
		t.Fatalf("a wrong code opened something: %v", err)
	}
}

// A calendar key chain the server cut or altered is refused, not opened on faith.
func TestOpenExportRefusesAnAlteredChain(t *testing.T) {
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	out := exportSealed(t, st)
	f := filepath.Join(out, sealedexport.CalendarsDir, "cal_alice.json")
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
	res, err := openexport.Open(out, alice.secret)
	if err != nil || len(res[0].Calendars) != 0 || len(res[0].Unopened) != 1 {
		t.Fatalf("an altered key chain opened: %+v %v", res, err)
	}
}

// A sealed part the member's keys cannot open is reported, never dropped from a calendar that
// then looks whole.
func TestOpenExportReportsAnObjectThatDoesNotOpen(t *testing.T) {
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	out := exportSealed(t, st)
	f := filepath.Join(out, sealedexport.CalendarsDir, "cal_alice.json")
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
	res, err := openexport.Open(out, alice.secret)
	if err != nil || len(res[0].Calendars) != 1 || len(res[0].Calendars[0].Problems) != 1 {
		t.Fatalf("a part that does not open was not reported: %+v %v", res, err)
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
	res, err := openexport.Open(exportSealed(t, st), alice.secret)
	if err != nil || len(res[0].Calendars) != 1 || len(res[0].Calendars[0].Problems) != 0 || res[0].Calendars[0].Items != 2 {
		t.Fatalf("worker part: %+v %v", res, err)
	}
	if !strings.Contains(string(res[0].Calendars[0].ICS), "Feed holiday") {
		t.Fatalf("the worker part did not open:\n%s", res[0].Calendars[0].ICS)
	}
}

// The command opens an archive from the recovery code on standard input, writes 0600 files and a
// report, and refuses a wrong code, an existing output directory and a code on the command line.
func TestOpenExportCommand(t *testing.T) {
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	in := exportSealed(t, st)
	bin := filepath.Join(t.TempDir(), "open-export")
	if out, err := exec.Command("go", "build", "-o", bin, "../kycalendar-open-export").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	code := alice.code
	run := func(stdin string, args ...string) error {
		c := exec.Command(bin, args...)
		c.Stdin = strings.NewReader(stdin)
		return c.Run()
	}
	out := filepath.Join(t.TempDir(), "opened")
	if err := run(code+"\n", "-in", in, "-out", out, "-recovery-code", "-"); err != nil {
		t.Fatalf("open: %v", err)
	}
	ics := filepath.Join(out, "usr_alice", "cal_alice.ics")
	if b, err := os.ReadFile(ics); err != nil || !strings.Contains(string(b), "Secret alice dentist") {
		t.Fatalf("opened file: %v", err)
	}
	if fi, _ := os.Stat(ics); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if err := run(code+"\n", "-in", in, "-out", out, "-recovery-code", "-"); err == nil {
		t.Fatal("wrote over an existing directory")
	}
	if err := run("AAAA-AAAA-AAAA-AAAA-AAAAA-AAAAA\n", "-in", in, "-out", filepath.Join(t.TempDir(), "x"), "-recovery-code", "-"); err == nil {
		t.Fatal("a wrong code opened the archive")
	}
	if err := run("", "-in", in, "-out", filepath.Join(t.TempDir(), "y"), "-recovery-code", code); err == nil {
		t.Fatal("accepted a recovery code on the command line")
	}
}

// A calendar whose name key version the member does not hold is reported, not exported as
// a nameless calendar that looks whole.
func TestOpenExportReportsMetadataItCannotOpen(t *testing.T) {
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	out := exportSealed(t, st)
	f := filepath.Join(out, sealedexport.CalendarsDir, "cal_alice.json")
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
	res, err := openexport.Open(out, alice.secret)
	if err != nil || len(res[0].Calendars) != 1 || len(res[0].Calendars[0].Problems) != 1 || !strings.Contains(res[0].Calendars[0].Problems[0], "name and description") {
		t.Fatalf("metadata that does not open was not reported: %+v %v", res, err)
	}
}

// Two members whose IDs sanitize to the same file name both open: member files are named by a hash
// of the ID, not by a name an exporter has to make unique.
func TestOpenExportOpensMembersWhoseIDsSanitizeAlike(t *testing.T) {
	st := openBootstrapStore(t)
	a, b := enrollSealed(t, st, "x y"), enrollSealed(t, st, "x_y")
	out := exportSealed(t, st)
	for _, m := range []sealedMember{a, b} {
		res, err := openexport.Open(out, m.secret)
		if err != nil || len(res) != 1 || res[0].UserID != m.user.ID || len(res[0].Calendars) != 1 || len(res[0].Calendars[0].Problems) != 0 {
			t.Fatalf("%s: %+v %v", m.user.ID, res, err)
		}
	}
}

// A skeleton-only object carrying properties outside the EE3 readable set is reported and excluded
// from the opened calendar; a valid skeleton-only object still merges cleanly.
func TestOpenExportRejectsForgedSkeletonOnlyObject(t *testing.T) {
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	out := exportSealed(t, st)
	f := filepath.Join(out, sealedexport.CalendarsDir, "cal_alice.json")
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

	res, err := openexport.Open(out, alice.secret)
	if err != nil || len(res) != 1 || len(res[0].Calendars) != 1 {
		t.Fatalf("open: %+v %v", res, err)
	}
	got := res[0].Calendars[0]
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
	out := exportSealed(t, st)
	f := filepath.Join(out, sealedexport.CalendarsDir, "cal_alice.json")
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
	res, err := openexport.Open(out, alice.secret)
	if err != nil || len(res) != 1 || len(res[0].Calendars) != 1 {
		t.Fatalf("open: %+v %v", res, err)
	}
	got := res[0].Calendars[0]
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

	out := filepath.Join(t.TempDir(), "export-snap")
	if _, err := exportOrg(ctx, st1, org, out, time.Now().UTC()); err != nil {
		t.Fatalf("exportOrg: %v", err)
	}
	if !rotated {
		t.Fatal("afterSealedChainRead hook did not fire")
	}
	if rotateErr != nil {
		t.Fatalf("concurrent rotation via second handle failed: %v", rotateErr)
	}

	// The archive must open cleanly with 0 problems (pre-rotation snapshot: v1 chain + v1 object).
	res, err := openexport.Open(out, alice.secret)
	if err != nil || len(res) != 1 || len(res[0].Calendars) != 1 {
		t.Fatalf("open snapshot export: %+v %v", res, err)
	}
	got := res[0].Calendars[0]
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
	must(st.E2EE().UpdateSealedCalendarMetadata(ctx, org, calID, meta))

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

	out := exportSealed(t, st)

	// Alice (active member when g1 was deleted) recovers the holderless calendar cleanly.
	aRes, err := openexport.Open(out, alice.secret)
	if err != nil || len(aRes) != 1 {
		t.Fatalf("alice open: %+v %v", aRes, err)
	}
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
		res, err := openexport.Open(out, member.secret)
		if err != nil || len(res) != 1 {
			t.Fatalf("%s open: %+v %v", name, res, err)
		}
		for _, c := range res[0].Calendars {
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

// A mixed self-hosted calendar holding both legacy plaintext objects and sealed objects exports
// the plaintext objects to a separate plaintext .ics file while keeping only sealed and valid v2
// skeleton-only objects in the sealed archive so kycalendar-open-export opens it cleanly.
func TestExportOrgMixedSealedAndPlaintextCalendar(t *testing.T) {
	st := openBootstrapStore(t)
	ctx, org := context.Background(), store.DefaultOrg
	alice := enrollSealed(t, st, "alice")

	// Add a valid v2 skeleton-only object and a legacy plaintext object (SUMMARY/DESCRIPTION, no
	// Sealed bytes) to alice's sealed calendar.
	validSkel := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:skel-only\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261213T090000Z\r\nDTEND:20261213T100000Z\r\nSTATUS:CONFIRMED\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if _, err := st.Calendars().PutObject(ctx, &store.CalendarObject{
		CalendarID: alice.cal, Name: "skel-only", UID: "skel-only", Component: "VEVENT", Data: []byte(validSkel),
	}, "", true, store.OwnerLimits{}); err != nil {
		t.Fatalf("put skeleton-only: %v", err)
	}
	legacyPlain := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:legacy-plain\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261214T120000Z\r\nDTEND:20261214T130000Z\r\nSUMMARY:Legacy plaintext lunch\r\nDESCRIPTION:Plaintext notes\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if _, err := st.Calendars().PutObject(ctx, &store.CalendarObject{
		CalendarID: alice.cal, Name: "legacy-plain", UID: "legacy-plain", Component: "VEVENT", Data: []byte(legacyPlain),
	}, "", true, store.OwnerLimits{}); err != nil {
		t.Fatalf("put legacy plaintext: %v", err)
	}

	// Also create a second mixed calendar without SealedMetadata (exercising the hasSealedObject
	// branch) holding one legacy plaintext object and one sealed object.
	cal2 := "cal_mixed_nometa"
	bc := contentkey.VerifyBundles(string(org), alice.user.ID, []contentkey.Record{alice.bundleRec})
	dc := contentkey.VerifyDeviceChain(string(org), alice.user.ID, bc.Identities, []contentkey.Record{alice.deviceRec})
	dir := contentkey.Directory{alice.user.ID: {Bundles: bc, Devices: dc}}
	cal2Plan, err := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{
		Dev: alice.dev, CalendarID: cal2, Owner: alice.user.ID, Dir: dir,
	})
	if err != nil {
		t.Fatalf("PlanCalendarCreate: %v", err)
	}
	if err := st.Calendars().CreateCalendar(ctx, &store.Calendar{
		ID: cal2, OrgID: org, OwnerKind: "user", OwnerID: alice.user.ID, Slug: "mixed", Name: "Mixed Calendar", Components: []string{"VEVENT"},
	}, 0); err != nil {
		t.Fatalf("CreateCalendar cal2: %v", err)
	}
	if err := st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{
		ChainKind:   "calendar",
		ScopeID:     cal2,
		Record:      cal2Plan.Record.Encode(),
		CalendarKey: &store.E2EEKeyVersion{ScopeID: cal2, Version: 1, PublicKey: cal2Plan.CalendarKey.PublicKey()},
		CalendarWraps: []store.E2EECalendarWrap{{
			CalendarID: cal2, Version: 1, UserID: alice.user.ID, WrappedSeed: cal2Plan.Wraps[0].Ciphertext,
			WrapperID: alice.user.ID, WrapperDevice: alice.dev.DeviceID, WrapRecord: cal2Plan.Wraps[0].Record.Encode(),
		}},
	}); err != nil {
		t.Fatalf("AppendChainRecord cal2: %v", err)
	}
	plain2 := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:pre-e2ee\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261215T090000Z\r\nDTEND:20261215T100000Z\r\nSUMMARY:Pre-E2EE standup\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if _, err := st.Calendars().PutObject(ctx, &store.CalendarObject{
		CalendarID: cal2, Name: "pre-e2ee", UID: "pre-e2ee", Component: "VEVENT", Data: []byte(plain2),
	}, "", true, store.OwnerLimits{}); err != nil {
		t.Fatalf("put plain2: %v", err)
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
	if _, err := st.E2EE().PutSealedObject(ctx, org, &store.CalendarObject{
		CalendarID: cal2, Name: "post-e2ee", UID: "post-e2ee", Component: "VEVENT", Data: sk2, Sealed: sealed2,
	}, "", true, nil, store.OwnerLimits{}); err != nil {
		t.Fatalf("put sealed2: %v", err)
	}

	out := filepath.Join(t.TempDir(), "export")
	man, err := exportOrg(ctx, st, org, out, time.Now().UTC())
	if err != nil {
		t.Fatalf("export-org: %v", err)
	}
	byID := map[string]exportCalendar{}
	for _, c := range man.Calendars {
		byID[c.ID] = c
	}
	for _, tc := range []struct {
		id           string
		wantSealed   int
		wantPlain    int
		plainSummary string
	}{
		{alice.cal, 2, 1, "SUMMARY:Legacy plaintext lunch"},
		{cal2, 1, 1, "SUMMARY:Pre-E2EE standup"},
	} {
		ec := byID[tc.id]
		if !ec.Sealed || ec.Items != tc.wantSealed || ec.PlaintextItems != tc.wantPlain || ec.PlaintextFile == "" {
			t.Fatalf("%s manifest entry = %+v", tc.id, ec)
		}
		pb, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(ec.PlaintextFile)))
		if err != nil {
			t.Fatalf("read plaintext file for %s: %v", tc.id, err)
		}
		if fi, err := os.Stat(filepath.Join(out, filepath.FromSlash(ec.PlaintextFile))); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s plaintext file mode: %v %v", tc.id, fi, err)
		}
		if !strings.Contains(string(pb), tc.plainSummary) || strings.Contains(string(pb), "Secret alice dentist") || strings.Contains(string(pb), "Post-E2EE secret") {
			t.Fatalf("%s plaintext file unexpected content:\n%s", tc.id, pb)
		}
	}

	res, err := openexport.Open(out, alice.secret)
	if err != nil || len(res) != 1 || len(res[0].Calendars) != 2 {
		t.Fatalf("open mixed archive: %+v %v", res, err)
	}
	opened := map[string]openexport.Calendar{}
	for _, c := range res[0].Calendars {
		opened[c.ID] = c
	}
	c1 := opened[alice.cal]
	if len(c1.Problems) != 0 || c1.Items != 2 || !strings.Contains(string(c1.ICS), "SUMMARY:Secret alice dentist") || !strings.Contains(string(c1.ICS), "UID:skel-only") {
		t.Fatalf("opened cal_alice: %+v\n%s", c1.Problems, c1.ICS)
	}
	if strings.Contains(string(c1.ICS), "Legacy plaintext lunch") {
		t.Fatalf("legacy plaintext leaked into sealed output:\n%s", c1.ICS)
	}
	c2 := opened[cal2]
	if len(c2.Problems) != 0 || c2.Items != 1 || !strings.Contains(string(c2.ICS), "SUMMARY:Post-E2EE secret") {
		t.Fatalf("opened cal2: %+v\n%s", c2.Problems, c2.ICS)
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

	out := exportSealed(t, st)
	calPath := filepath.Join(out, sealedexport.CalendarsDir, "cal_alice.json")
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

	res, err := openexport.Open(out, alice.secret)
	if err != nil || len(res) != 1 || len(res[0].Calendars) != 1 {
		t.Fatalf("open chunked archive: %+v %v", res, err)
	}
	got := res[0].Calendars[0]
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
	if _, err := openexport.Open(out, alice.secret); err == nil {
		t.Fatal("duplicate object chunk was accepted")
	}
	writeCal([]string{"../directory.json"})
	if _, err := openexport.Open(out, alice.secret); err == nil {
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
	if _, err := openexport.Open(out, alice.secret); err == nil {
		t.Fatal("symlink object chunk escaping archive root was accepted")
	}
}
