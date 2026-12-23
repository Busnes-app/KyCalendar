package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func exportFixture(t *testing.T, st store.Store, calID, name, summary string) {
	t.Helper()
	exportFixtureZone(t, st, calID, name, summary, "Europe/Berlin", "+0100")
}

// exportFixtureZone stores an event in zone tzid, whose standard offset is offset.
func exportFixtureZone(t *testing.T, st store.Store, calID, name, summary, tzid, offset string) {
	t.Helper()
	ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VTIMEZONE\r\nTZID:" + tzid + "\r\nBEGIN:STANDARD\r\n" +
		"DTSTART:19701025T030000\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:" + offset + "\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\nBEGIN:VEVENT\r\nUID:" + name +
		"\r\nDTSTAMP:20261101T000000Z\r\nDTSTART;TZID=" + tzid + ":20261110T090000\r\nDTEND;TZID=" + tzid + ":20261110T100000\r\nSUMMARY:" + summary +
		"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	cal, err := ical.NewDecoder(strings.NewReader(ics)).Decode()
	if err != nil {
		t.Fatal(err)
	}
	o, err := scheduling.Prepare(calID, name+".ics", cal, []byte(ics))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Calendars().PutObject(context.Background(), o, "", true, store.OwnerLimits{}); err != nil {
		t.Fatal(err)
	}
}

// export-org writes exactly one org's calendars, a file per calendar in a folder per member or
// for groups, with a manifest, private file modes and each time zone once. Another org's events
// never appear, an existing output directory is refused, and so is an unknown org.
func TestExportOrgWritesOnlyThatOrg(t *testing.T) {
	st := openBootstrapStore(t)
	ctx := context.Background()
	if err := st.ApplyOrgs(ctx, "", []store.MirroredOrg{{ID: "org-b", Status: "deletion_scheduled", Revision: 1, Quotas: `{}`}}, 1); err != nil {
		t.Fatal(err)
	}
	for _, u := range []*store.User{
		{ID: "usr_alice", Username: "alice@example.com", Email: "alice@example.com", Role: "user", Status: "active", SSOProvider: "local"},
		{ID: "usr_bert", Username: "bert", Email: "bert@example.com", Role: "user", Status: "active", SSOProvider: "local", OrgID: "org-b"},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		if err := scheduling.EnsureDefault(ctx, st, u.ID, 0); err != nil {
			t.Fatal(err)
		}
	}
	calOf := func(user string) string {
		c, err := st.Calendars().GetCalendarBySlug(ctx, "user", user, "default")
		if err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	exportFixture(t, st, calOf("usr_alice"), "a1", "Alice dentist")
	exportFixture(t, st, calOf("usr_alice"), "a2", "Alice gym")
	exportFixture(t, st, calOf("usr_bert"), "b1", "Bert secret")
	if err := st.Calendars().CreateCalendar(ctx, &store.Calendar{ID: "cal_team", OwnerKind: "group", OwnerID: "cal_team", Slug: "team", Name: "Team", Components: []string{"VEVENT"}}, 0); err != nil {
		t.Fatal(err)
	}
	exportFixture(t, st, "cal_team", "t1", "Team sync")
	// Two clients' different rules under one non-IANA TZID: neither may be read with the other's.
	exportFixtureZone(t, st, "cal_team", "t2", "Outlook one", "Customized Time Zone", "+0100")
	exportFixtureZone(t, st, "cal_team", "t3", "Outlook two", "Customized Time Zone", "-0500")
	// A third object reuses the renamed definition: it must point at the renamed zone too.
	exportFixtureZone(t, st, "cal_team", "t4", "Outlook three", "Customized Time Zone", "-0500")

	out := filepath.Join(t.TempDir(), "export")
	m, err := exportOrg(ctx, st, store.DefaultOrg, out, time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC), nil)
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	files := map[string]fs.FileMode{}
	if err := filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(out, p)
		files[filepath.ToSlash(rel)] = info.Mode().Perm()
		if !d.IsDir() {
			b, err := os.ReadFile(p)
			all.Write(b)
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for f, mode := range files {
		if want := fs.FileMode(0o600); strings.HasSuffix(f, ".ics") || strings.HasSuffix(f, ".json") {
			if mode != want {
				t.Errorf("%s mode %o", f, mode)
			}
		} else if mode != 0o700 {
			t.Errorf("folder %s mode %o", f, mode)
		}
	}
	alice := "members/usr_alice/" + calOf("usr_alice") + ".ics"
	if _, ok := files[alice]; !ok {
		t.Errorf("no %s in %v", alice, files)
	}
	if _, ok := files["groups/cal_team.ics"]; !ok {
		t.Errorf("no group calendar in %v", files)
	}
	text := all.String()
	for _, s := range []string{"SUMMARY:Alice dentist", "SUMMARY:Alice gym", "SUMMARY:Team sync"} {
		if !strings.Contains(text, s) {
			t.Errorf("export lacks %s", s)
		}
	}
	if strings.Contains(text, "Bert") {
		t.Error("another org's event is in the export")
	}
	b, _ := os.ReadFile(filepath.Join(out, filepath.FromSlash(alice)))
	if n := strings.Count(string(b), "BEGIN:VTIMEZONE"); n != 1 {
		t.Errorf("alice's calendar has %d VTIMEZONEs, want 1", n)
	}
	team, _ := os.ReadFile(filepath.Join(out, "groups", "cal_team.ics"))
	tz := string(team)
	if !strings.Contains(tz, "TZID:Customized Time Zone\r\n") || !strings.Contains(tz, "TZID:Customized Time Zone (2)\r\n") ||
		!strings.Contains(tz, "TZOFFSETTO:-0500") || !strings.Contains(tz, "DTSTART;TZID=Customized Time Zone (2):20261110T090000") {
		t.Errorf("colliding zones were not kept apart:\n%s", tz)
	}
	if n := strings.Count(tz, "DTSTART;TZID=Customized Time Zone (2):20261110T090000"); n != 2 {
		t.Errorf("%d events point at the renamed zone, want 2 (the object that renamed it and the one that reuses it):\n%s", n, tz)
	}
	if strings.Count(tz, "BEGIN:VTIMEZONE") != 3 {
		t.Errorf("team calendar has %d VTIMEZONEs, want 3 (Berlin and two distinct customized zones)", strings.Count(tz, "BEGIN:VTIMEZONE"))
	}
	var read exportManifest
	mb, _ := os.ReadFile(filepath.Join(out, "manifest.json"))
	if err := json.Unmarshal(mb, &read); err != nil || read.OrgID != store.DefaultOrg || read.Items != 6 || len(read.Calendars) != len(m.Calendars) {
		t.Errorf("manifest %+v %v", read, err)
	}
	for _, c := range read.Calendars {
		if c.OwnerID == "usr_alice" && (c.Email != "alice@example.com" || c.Items != 2 || c.File != alice) {
			t.Errorf("alice's entry %+v", c)
		}
	}

	if _, err := exportOrg(ctx, st, store.DefaultOrg, out, time.Now(), nil); err == nil {
		t.Error("an existing output directory was written over")
	}
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := exportOrg(ctx, st, store.DefaultOrg, empty, time.Now(), nil); err == nil {
		t.Error("an existing empty output directory was replaced")
	}
	if _, err := exportOrg(ctx, st, "org-none", filepath.Join(t.TempDir(), "x"), time.Now(), nil); err == nil {
		t.Error("an unknown org was exported")
	}
	// Nothing stored is left out: an object that does not parse, and one that parses but go-ical
	// cannot write back (an old row with no UID line), are copied as stored next to their calendar
	// and listed, and the export still succeeds.
	garbled := &store.CalendarObject{CalendarID: calOf("usr_bert"), Name: "garbled.ics", UID: "garbled", Component: "VEVENT", Data: []byte("not a calendar")}
	noUID := &store.CalendarObject{CalendarID: calOf("usr_bert"), Name: "no uid.ics", UID: "nouid", Component: "VEVENT",
		Data: []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nDTSTAMP:20261101T000000Z\r\nDTSTART:20261110T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")}
	for _, o := range []*store.CalendarObject{garbled, noUID} {
		if _, err := st.Calendars().PutObject(ctx, o, "", true, store.OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	kept := filepath.Join(t.TempDir(), "kept")
	mk, err := exportOrg(ctx, st, "org-b", kept, time.Now(), nil)
	if err != nil || mk.Items != 1 || mk.unmerged() != 2 {
		t.Fatalf("export with unmergeable objects: %+v %v", mk, err)
	}
	for _, c := range mk.Calendars {
		for _, f := range c.Unmerged {
			b, err := os.ReadFile(filepath.Join(kept, filepath.FromSlash(f.File)))
			if err != nil || (!bytes.Equal(b, garbled.Data) && !bytes.Equal(b, noUID.Data)) {
				t.Errorf("unmerged copy %+v: %q %v", f, b, err)
			}
		}
	}

	// Names that become the same safe name (a b.ics, a_b.ics) each keep their own file.
	twins := []*store.CalendarObject{
		{CalendarID: calOf("usr_bert"), Name: "a b.ics", UID: "twin-1", Component: "VEVENT", Data: []byte("first twin")},
		{CalendarID: calOf("usr_bert"), Name: "a_b.ics", UID: "twin-2", Component: "VEVENT", Data: []byte("second twin")},
	}
	for _, o := range twins {
		if _, err := st.Calendars().PutObject(ctx, o, "", true, store.OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	twinOut := filepath.Join(t.TempDir(), "twins")
	mt, err := exportOrg(ctx, st, "org-b", twinOut, time.Now(), nil)
	if err != nil || mt.unmerged() != 4 {
		t.Fatalf("export with colliding names: %+v %v", mt, err)
	}
	seen := map[string]string{}
	for _, c := range mt.Calendars {
		for _, f := range c.Unmerged {
			b, err := os.ReadFile(filepath.Join(twinOut, filepath.FromSlash(f.File)))
			if err != nil {
				t.Fatal(err)
			}
			if prev, ok := seen[f.File]; ok {
				t.Errorf("%s written for both %s and %s", f.File, prev, f.Name)
			}
			seen[f.File] = f.Name
			for _, o := range twins {
				if o.Name == f.Name && !bytes.Equal(b, o.Data) {
					t.Errorf("%s (%s) holds %q, want %q", f.File, f.Name, b, o.Data)
				}
			}
		}
	}
	for _, o := range twins {
		if err := st.Calendars().DeleteObject(ctx, o.CalendarID, o.Name, ""); err != nil {
			t.Fatal(err)
		}
	}

	// A failed write leaves nothing behind, so the same -out works on the retry.
	parent := t.TempDir()
	failed := filepath.Join(parent, "export")
	writeExport = func(path string, data []byte) error {
		if filepath.Base(path) == "manifest.json" {
			return errors.New("disk full")
		}
		return writePrivate(path, data)
	}
	_, err = exportOrg(ctx, st, "org-b", failed, time.Now(), nil)
	writeExport = writePrivate
	if err == nil {
		t.Fatal("an export whose manifest write failed succeeded")
	}
	if left, _ := os.ReadDir(parent); len(left) != 0 {
		t.Errorf("a failed export left %v", left)
	}
	if _, err := exportOrg(ctx, st, "org-b", failed, time.Now(), nil); err != nil {
		t.Errorf("the retry with the same -out: %v", err)
	}
	for _, o := range []*store.CalendarObject{garbled, noUID} {
		if err := st.Calendars().DeleteObject(ctx, o.CalendarID, o.Name, ""); err != nil {
			t.Fatal(err)
		}
	}
	outB := filepath.Join(t.TempDir(), "b")
	if mb, err := exportOrg(ctx, st, "org-b", outB, time.Now(), nil); err != nil || mb.Items != 1 {
		t.Fatalf("org-b, deletion scheduled: %+v %v", mb, err)
	}
}

// export-org opens nothing sealed: a calendar holding sealed content goes out as the stored
// ciphertext in the sealed layout, never as a skeleton .ics that looks complete (H9), and the
// manifest says so.
func TestExportOrgNeverWritesSealedContentAsReadable(t *testing.T) {
	cfg := testdb.Config(t)
	st, err := store.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_alice", Username: "alice", Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	if err := scheduling.EnsureDefault(ctx, st, "usr_alice", 0); err != nil {
		t.Fatal(err)
	}
	c, err := st.Calendars().GetCalendarBySlug(ctx, "user", "usr_alice", "default")
	if err != nil {
		t.Fatal(err)
	}
	exportFixture(t, st, c.ID, "a1", "Alice dentist")
	driver, q, qCal := "sqlite", `UPDATE calendar_objects SET sealed = ?, plain_size = LENGTH(data) WHERE calendar_id = ?`, `UPDATE calendars SET name = '', description = '' WHERE id = ?`
	if cfg.Driver == "postgres" {
		driver, q, qCal = "pgx", `UPDATE calendar_objects SET sealed = $1, plain_size = LENGTH(data) WHERE calendar_id = $2`, `UPDATE calendars SET name = '', description = '' WHERE id = $1`
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(q, []byte{1}, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(qCal, c.ID); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "export")
	if _, err := exportOrg(ctx, st, store.DefaultOrg, out, time.Now(), nil); err == nil {
		t.Fatal("sealed export succeeded without an authorized export signing key")
	}
	signer, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	m, err := exportOrg(ctx, st, store.DefaultOrg, out, time.Now(), signer)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Calendars) != 1 || !m.Calendars[0].Sealed || m.Format == "" || m.Notice == "" {
		t.Fatalf("manifest does not say the calendar is sealed: %+v", m)
	}
	_ = filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
		if strings.HasSuffix(p, ".ics") {
			t.Errorf("a sealed calendar was written as %s", p)
		}
		return nil
	})
}

// A plaintext calendar's ID is client-chosen too: a long one must not abort the export, and two
// long IDs that differ only past the cut stay two files.
func TestExportOrgPlaintextLongCalendarID(t *testing.T) {
	if os.Getenv("KY_TEST_POSTGRES_DSN") != "" {
		t.Skip("PostgreSQL stores calendar IDs in 64 bytes; long legacy IDs exist on SQLite only")
	}
	st := openBootstrapStore(t)
	ctx := context.Background()
	ids := []string{"cal_" + strings.Repeat("x", 300) + "1", "cal_" + strings.Repeat("x", 300) + "2"}
	for _, id := range ids {
		if err := st.Calendars().CreateCalendar(ctx, &store.Calendar{ID: id, OwnerKind: "group", OwnerID: id, Slug: id, Name: "Team", Components: []string{"VEVENT"}}, 0); err != nil {
			t.Fatal(err)
		}
		exportFixture(t, st, id, "e1", "Long id "+id[len(id)-1:])
	}
	out := filepath.Join(t.TempDir(), "export")
	m, err := exportOrg(ctx, st, store.DefaultOrg, out, time.Now().UTC(), nil)
	if err != nil {
		t.Fatalf("export-org: %v", err)
	}
	seen := map[string]bool{}
	for _, c := range m.Calendars {
		if len(filepath.Base(c.File)) > 255 || seen[c.File] {
			t.Fatalf("bad file for %q: %q", c.ID, c.File)
		}
		seen[c.File] = true
		if b, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(c.File))); err != nil || !strings.Contains(string(b), "Long id "+c.ID[len(c.ID)-1:]) {
			t.Fatalf("calendar %q file unreadable or wrong: %v", c.ID, err)
		}
	}
	if len(m.Calendars) != 2 {
		t.Fatalf("calendars: %+v", m.Calendars)
	}
	if got := fileStem("a b"); got != "a_b" {
		t.Fatalf("short names are kept readable, got %q", got)
	}
}

// A finished export is synced before it is reported: every file and folder before it is moved
// into place and the parent folder after. A failed sync is a failed export that leaves nothing,
// and a folder that appears at -out while the export runs, even an empty one, is never replaced.
func TestExportOrgPublishIsDurableAndNeverReplaces(t *testing.T) {
	st := openBootstrapStore(t)
	ctx := context.Background()
	if err := st.Calendars().CreateCalendar(ctx, &store.Calendar{ID: "cal_team", OwnerKind: "group", OwnerID: "cal_team", Slug: "team", Name: "Team", Components: []string{"VEVENT"}}, 0); err != nil {
		t.Fatal(err)
	}
	exportFixture(t, st, "cal_team", "e1", "Team meeting")
	t.Cleanup(func() { syncExportPath, beforeExportPublish, removeExport = syncPath, nil, os.RemoveAll })

	parent := t.TempDir()
	out := filepath.Join(parent, "export")
	var synced []string
	syncExportPath = func(p string) error {
		synced = append(synced, p)
		return syncPath(p)
	}
	if _, err := exportOrg(ctx, st, store.DefaultOrg, out, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if len(synced) == 0 || synced[len(synced)-1] != parent {
		t.Fatalf("the parent folder was not synced last after publishing: %q", synced)
	}
	syncedRel := map[string]bool{}
	for _, p := range synced[:len(synced)-1] {
		rel, err := filepath.Rel(synced[0], p) // the walk starts at the private sibling folder
		if err != nil {
			t.Fatal(err)
		}
		syncedRel[filepath.ToSlash(rel)] = true
	}
	if err := filepath.WalkDir(out, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(out, p)
		if !syncedRel[filepath.ToSlash(rel)] {
			t.Errorf("%s was not synced before publishing", rel)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, failAt := range []string{"manifest.json", "parent"} {
		failed := filepath.Join(t.TempDir(), "export")
		syncExportPath = func(p string) error {
			if filepath.Base(p) == failAt || (failAt == "parent" && p == filepath.Dir(failed)) {
				return errors.New("I/O error")
			}
			return syncPath(p)
		}
		if _, err := exportOrg(ctx, st, store.DefaultOrg, failed, time.Now(), nil); err == nil {
			t.Fatalf("an export whose %s sync failed succeeded", failAt)
		}
		if left, _ := os.ReadDir(filepath.Dir(failed)); len(left) != 0 {
			t.Errorf("an export whose %s sync failed left %v", failAt, left)
		}
	}
	// The parent sync fails and so does removing the export: the error says it may still be there.
	stuck := filepath.Join(t.TempDir(), "export")
	syncExportPath = func(p string) error {
		if p == filepath.Dir(stuck) {
			return errors.New("I/O error")
		}
		return syncPath(p)
	}
	removeExport = func(string) error { return errors.New("permission denied") }
	_, err := exportOrg(ctx, st, store.DefaultOrg, stuck, time.Now(), nil)
	removeExport = os.RemoveAll
	if err == nil || !strings.Contains(err.Error(), stuck+" may still be there") || strings.Contains(err.Error(), "was removed") {
		t.Fatalf("an export that could be neither synced nor removed: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(stuck, "manifest.json")); serr != nil {
		t.Fatalf("the test expected the export to stay: %v", serr)
	}
	syncExportPath = syncPath

	raced := filepath.Join(t.TempDir(), "export")
	beforeExportPublish = func() {
		if err := os.Mkdir(raced, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := exportOrg(ctx, st, store.DefaultOrg, raced, time.Now(), nil); err == nil || !strings.Contains(err.Error(), "must not exist yet") {
		t.Fatalf("an export over a folder that appeared meanwhile: %v", err)
	}
	if left, _ := os.ReadDir(raced); len(left) != 0 {
		t.Fatalf("the folder that appeared meanwhile was written into or replaced: %v", left)
	}
	if left, _ := os.ReadDir(filepath.Dir(raced)); len(left) != 1 {
		t.Fatalf("the raced export left %v", left)
	}
}

// renameNoReplace refuses an existing empty folder atomically, where rename(2) itself would
// replace it (os.Rename only checks first, leaving a window before the rename).
func TestRenameNoReplaceRefusesAnEmptyFolder(t *testing.T) {
	d := t.TempDir()
	from, to := filepath.Join(d, "from"), filepath.Join(d, "to")
	if err := os.Mkdir(from, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(to, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplace(from, to); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("renameNoReplace onto an empty folder = %v, want fs.ErrExist", err)
	}
	if left, _ := os.ReadDir(to); len(left) != 0 {
		t.Fatalf("the empty folder was replaced: %v", left)
	}
	if err := os.Remove(to); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplace(from, to); err != nil {
		t.Fatalf("renameNoReplace to a free name: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(to, "f")); err != nil || string(b) != "x" {
		t.Fatalf("moved folder: %q %v", b, err)
	}
}

// The fallback for filesystems without an atomic no-replace rename never replaces an existing
// -out: whatever is there first (an empty folder, a symlink, a file) is refused untouched;
// whatever tries to appear between its claim and its rename either fails or loses nothing
// (a folder with content is never replaced, a symlink is replaced without being followed); and of
// several exports to one name exactly one wins.
func TestRenameClaimedNeverReplacesAnExistingOutput(t *testing.T) {
	t.Cleanup(func() { beforeClaimedRename = nil })
	export := func(t *testing.T, dir, id string) string {
		t.Helper()
		from := filepath.Join(dir, ".export-"+id)
		if err := os.Mkdir(from, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(from, "manifest.json"), []byte(id), 0o600); err != nil {
			t.Fatal(err)
		}
		return from
	}
	ours := func(t *testing.T, to, id string) {
		t.Helper()
		if fi, err := os.Lstat(to); err != nil || !fi.IsDir() {
			t.Fatalf("-out is not a real folder: %v %v", fi, err)
		}
		if b, err := os.ReadFile(filepath.Join(to, "manifest.json")); err != nil || string(b) != id {
			t.Fatalf("-out holds %q %v, want export %s", b, err, id)
		}
	}
	plant := map[string]func(to, victim string) error{
		"empty folder":     func(to, _ string) error { return os.Mkdir(to, 0o700) },
		"symlink":          func(to, victim string) error { return os.Symlink(victim, to) },
		"dangling symlink": func(to, victim string) error { return os.Symlink(filepath.Join(victim, "none"), to) },
		"file":             func(to, _ string) error { return os.WriteFile(to, []byte("theirs"), 0o600) },
	}
	for kind, put := range plant {
		t.Run("there first: "+kind, func(t *testing.T) {
			dir := t.TempDir()
			victim, to := filepath.Join(dir, "victim"), filepath.Join(dir, "out")
			if err := os.Mkdir(victim, 0o700); err != nil {
				t.Fatal(err)
			}
			from := export(t, dir, "a")
			if err := put(to, victim); err != nil {
				t.Fatal(err)
			}
			if err := renameClaimed(from, to); !errors.Is(err, fs.ErrExist) {
				t.Fatalf("renameClaimed over a %s = %v, want fs.ErrExist", kind, err)
			}
			if _, err := os.Stat(filepath.Join(from, "manifest.json")); err != nil {
				t.Fatalf("the export moved: %v", err)
			}
			if left, _ := os.ReadDir(victim); len(left) != 0 {
				t.Fatalf("written through the %s: %v", kind, left)
			}
		})
		// What appears between the check and the rename must never be replaced: with a claim
		// there is nothing to plant in that moment.
		if kind == "empty folder" || kind == "symlink" {
			t.Run("appears before the rename: "+kind, func(t *testing.T) {
				dir := t.TempDir()
				victim, to := filepath.Join(dir, "victim"), filepath.Join(dir, "out")
				if err := os.Mkdir(victim, 0o700); err != nil {
					t.Fatal(err)
				}
				from := export(t, dir, "a")
				planted := false
				beforeClaimedRename = func(string) { planted = put(to, victim) == nil }
				err := renameClaimed(from, to)
				beforeClaimedRename = nil
				if planted && err == nil {
					t.Fatalf("an export replaced a %s that appeared at -out", kind)
				}
				if err != nil {
					t.Fatalf("the export failed: %v", err)
				}
				ours(t, to, "a")
				if left, _ := os.ReadDir(victim); len(left) != 0 {
					t.Fatalf("written through the %s: %v", kind, left)
				}
			})
		}
	}
	t.Run("claim swapped for a folder with content", func(t *testing.T) {
		dir := t.TempDir()
		to := filepath.Join(dir, "out")
		from := export(t, dir, "a")
		beforeClaimedRename = func(to string) {
			if err := os.Remove(to); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(to, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(to, "manifest.json"), []byte("theirs"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		err := renameClaimed(from, to)
		beforeClaimedRename = nil
		if !errors.Is(err, fs.ErrExist) {
			t.Fatalf("renameClaimed onto a folder with content = %v, want fs.ErrExist", err)
		}
		ours(t, to, "theirs")
	})
	t.Run("several exports at once", func(t *testing.T) {
		dir := t.TempDir()
		to := filepath.Join(dir, "out")
		const n = 8
		froms := make([]string, n)
		for i := range froms {
			froms[i] = export(t, dir, fmt.Sprint(i))
		}
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range froms {
			wg.Go(func() { errs[i] = renameClaimed(froms[i], to) })
		}
		wg.Wait()
		winner := -1
		for i, err := range errs {
			switch {
			case err == nil && winner >= 0:
				t.Fatalf("exports %d and %d both won", winner, i)
			case err == nil:
				winner = i
			case !errors.Is(err, fs.ErrExist):
				t.Fatalf("export %d: %v", i, err)
			}
		}
		if winner < 0 {
			t.Fatal("no export won")
		}
		ours(t, to, fmt.Sprint(winner))
	})
}
