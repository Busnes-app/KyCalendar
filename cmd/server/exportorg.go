package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/calexport"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// runExportOrg writes one org's calendars for its account holder, on their request (tenancy spec,
// Lifecycle, Export): members export their own calendars, and this covers the rest of the org.
func runExportOrg(args []string) error {
	fs := flag.NewFlagSet("export-org", flag.ContinueOnError)
	org := fs.String("org", "", "ID of the org to export (required)")
	out := fs.String("out", "", "new directory to write the export into (required)")
	signingKeyPath := fs.String("signing-key", "", "path to the 0600 export signing key file (or KY_EXPORT_SIGNING_KEY_FILE; required for sealed orgs)")
	allowLarge := fs.Bool("allow-large", false, "allow publishing a sealed archive that exceeds kycalendar-open-export's default limits (requires explicit limit flags on open)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *org == "" || *out == "" || fs.NArg() > 0 {
		return errors.New("usage: kycalendar export-org -org <id> -out <dir> [-signing-key <file>] [-allow-large]")
	}
	keyPath := strings.TrimSpace(*signingKeyPath)
	if keyPath == "" {
		keyPath = strings.TrimSpace(os.Getenv("KY_EXPORT_SIGNING_KEY_FILE"))
	}
	var signer *hybridsig.PrivateKey
	if keyPath != "" {
		var err error
		signer, err = sealedexport.LoadSigningKey(keyPath)
		if err != nil {
			return err
		}
	}
	cfg, err := config.LoadFromEnv()
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer st.Close()
	m, err := exportOrgWithOptions(ctx, st, store.OrgID(*org), *out, time.Now().UTC(), exportOptions{
		Signer:     signer,
		AllowLarge: *allowLarge,
	})
	if err != nil {
		return err
	}
	log.Printf("✓ org %s exported to %s: %d calendars, %d items, %d copied as stored because they could not be merged (see manifest.json)", *org, *out, len(m.Calendars), m.Items, m.unmerged())
	if m.sealed() > 0 {
		log.Printf("! %d calendars are sealed (signed by %s): this export holds ciphertext, not their content. Each member opens theirs with kycalendar-open-export and a recovery code.", m.sealed(), signer.Public().ID())
	}
	return nil
}

// exportManifest is manifest.json: which file holds which calendar, by ID.
type exportManifest struct {
	OrgID      store.OrgID      `json:"org_id"`
	ExportedAt time.Time        `json:"exported_at"`
	Items      int              `json:"items"`
	Calendars  []exportCalendar `json:"calendars"`
	// Set only when a calendar is sealed (sealedexport).
	Format  string   `json:"format,omitempty"`
	Notice  string   `json:"notice,omitempty"`
	Members []string `json:"members,omitempty"`
}

func (m *exportManifest) sealed() int {
	n := 0
	for _, c := range m.Calendars {
		if c.Sealed {
			n++
		}
	}
	return n
}

func (m *exportManifest) unmerged() int {
	n := 0
	for _, c := range m.Calendars {
		n += len(c.Unmerged)
	}
	return n
}

type exportCalendar struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	OwnerKind  string   `json:"owner_kind"` // user or group
	OwnerID    string   `json:"owner_id"`
	Username   string   `json:"username,omitempty"`
	Email      string   `json:"email,omitempty"`
	Components []string `json:"components"`
	Subscribed bool     `json:"subscribed,omitempty"`
	File       string   `json:"file"`
	Items      int      `json:"items"`
	// Sealed: File is a sealedexport.Calendar, ciphertext this export did not open.
	Sealed bool `json:"sealed,omitempty"`
	// PlaintextFile holds pre-E2EE plaintext objects from a mixed calendar that cannot enter the
	// sealed archive as v2 skeletons (exported as-is by the server, separate from File).
	PlaintextFile  string `json:"plaintext_file,omitempty"`
	PlaintextItems int    `json:"plaintext_items,omitempty"`
	// Unmerged are stored objects that could not go into File (they do not parse, or go-ical cannot
	// write them back), each copied byte for byte into its own file.
	Unmerged []unmergedCopy `json:"unmerged,omitempty"`
}

// unmergedCopy is one object copied as stored: its file and the object name it was stored under.
type unmergedCopy struct {
	File string `json:"file"`
	Name string `json:"name"`
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// exportOrg writes org's calendars under dir, which must not exist yet: one .ics per calendar,
// in a folder per member (members/<user ID>/) or groups/, and manifest.json. Every file is 0600
// and every folder 0700, since they hold calendar content. Nothing stored is ever left out: an
// object that cannot be merged into its calendar's file is copied as stored next to it
// (<calendar ID>.unmerged/<object name>) and listed in the manifest, so an export handed over
// before a purge is never short and no single object can stop it.
type exportOptions struct {
	Signer     *hybridsig.PrivateKey
	AllowLarge bool
}

func exportOrg(ctx context.Context, st store.Store, org store.OrgID, dir string, now time.Time, signer *hybridsig.PrivateKey) (*exportManifest, error) {
	return exportOrgWithOptions(ctx, st, org, dir, now, exportOptions{Signer: signer})
}

func exportOrgWithOptions(ctx context.Context, st store.Store, org store.OrgID, dir string, now time.Time, opts exportOptions) (*exportManifest, error) {
	signer := opts.Signer
	now = now.UTC().Truncate(0)
	var m *exportManifest
	var sealedDir *sealedexport.Directory
	var sealedCals []sealedCalendarSnapshot
	var calHolders map[string][]string
	var tmp string
	done := false
	defer func() {
		if !done && tmp != "" {
			_ = os.RemoveAll(tmp)
		}
	}()
	err := st.E2EEExport().Snapshot(ctx, func(snap store.E2EEExportReader) error {
		ok, err := snap.OrgExists(ctx, org)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("no org %s here", org)
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("the output directory must not exist yet: %s", dir)
		}
		// Written into a private sibling and renamed into place only when complete, so a failed
		// export leaves nothing that looks like one and a retry can use the same -out.
		tmp, err = os.MkdirTemp(filepath.Dir(dir), "."+filepath.Base(dir)+".partial-")
		if err != nil {
			return err
		}
		cals, err := snap.ListOrgCalendars(ctx, org)
		if err != nil {
			return err
		}
		users, err := snap.ListOrgUsers(ctx, org)
		if err != nil {
			return err
		}
		userByID := make(map[string]*store.User, len(users))
		for _, u := range users {
			userByID[u.ID] = u
		}
		m = &exportManifest{OrgID: org, ExportedAt: now, Calendars: []exportCalendar{}}
		// Names are made safe by replacing characters, so two can collide (a b.ics, a_b.ics): every
		// path gets a numbered suffix until it is unused, and nothing is written over.
		used := map[string]bool{sealedexport.ManifestFile: true, sealedexport.CommitmentFile: true}
		unique := func(path string) string {
			ext := filepath.Ext(path)
			stem := strings.TrimSuffix(path, ext)
			p := path
			for n := 2; used[strings.ToLower(p)]; n++ {
				p = fmt.Sprintf("%s~%d%s", stem, n, ext)
			}
			used[strings.ToLower(p)] = true
			return p
		}
		for _, c := range cals {
			e := exportCalendar{ID: c.ID, Name: c.Name, OwnerKind: c.OwnerKind, OwnerID: c.OwnerID, Components: c.Components, Subscribed: c.Subscribed}
			folder := "groups"
			if c.OwnerKind == "user" {
				u := userByID[c.OwnerID]
				if u == nil {
					return fmt.Errorf("owner of calendar %s: %w", c.ID, store.ErrNotFound)
				}
				e.Username, e.Email = u.Username, u.Email
				folder = filepath.Join("members", unsafeName.ReplaceAllString(u.ID, "_"))
			}
			plainPath := filepath.ToSlash(filepath.Join(folder, unsafeName.ReplaceAllString(c.ID, "_")+".ics"))
			if len(c.SealedMetadata) > 0 {
				if signer == nil {
					return errors.New("sealed org export requires an authorized export signing key (-signing-key or KY_EXPORT_SIGNING_KEY_FILE; generate one with 'kycalendar export-signing-key generate')")
				}
				e.Sealed = true
				e.File = unique(sealedexport.CalendarsDir + "/" + unsafeName.ReplaceAllString(c.ID, "_") + ".json")
				sealedItems, plainObjs, calSnap, err := writeSealedCalendar(ctx, snap, org, c, nil, tmp, e.File, unique, now)
				if err != nil {
					return fmt.Errorf("calendar %s: %w", c.ID, err)
				}
				sealedCals = append(sealedCals, calSnap)
				e.Items = sealedItems
				if len(plainObjs) > 0 {
					e.PlaintextFile = unique(plainPath)
					if err := writePlaintextCalendar(tmp, e.PlaintextFile, plainObjs, unique, &e.PlaintextItems, &e.Unmerged); err != nil {
						return fmt.Errorf("calendar %s: %w", c.ID, err)
					}
				}
				m.Items += e.Items + e.PlaintextItems
				m.Calendars = append(m.Calendars, e)
				continue
			}
			objs, err := snap.ListCalendarObjects(ctx, org, c.ID)
			if err != nil {
				return fmt.Errorf("calendar %s: %w", c.ID, err)
			}
			if hasSealedObject(objs) {
				if signer == nil {
					return errors.New("sealed org export requires an authorized export signing key (-signing-key or KY_EXPORT_SIGNING_KEY_FILE; generate one with 'kycalendar export-signing-key generate')")
				}
				e.Sealed = true
				e.File = unique(sealedexport.CalendarsDir + "/" + unsafeName.ReplaceAllString(c.ID, "_") + ".json")
				sealedItems, plainObjs, calSnap, err := writeSealedCalendar(ctx, snap, org, c, objs, tmp, e.File, unique, now)
				if err != nil {
					return fmt.Errorf("calendar %s: %w", c.ID, err)
				}
				sealedCals = append(sealedCals, calSnap)
				e.Items = sealedItems
				if len(plainObjs) > 0 {
					e.PlaintextFile = unique(plainPath)
					if err := writePlaintextCalendar(tmp, e.PlaintextFile, plainObjs, unique, &e.PlaintextItems, &e.Unmerged); err != nil {
						return fmt.Errorf("calendar %s: %w", c.ID, err)
					}
				}
				m.Items += e.Items + e.PlaintextItems
				m.Calendars = append(m.Calendars, e)
				continue
			}
			e.File = unique(plainPath)
			if err := writePlaintextCalendar(tmp, e.File, objs, unique, &e.Items, &e.Unmerged); err != nil {
				return fmt.Errorf("calendar %s: %w", c.ID, err)
			}
			m.Items += e.Items
			m.Calendars = append(m.Calendars, e)
		}
		if m.sealed() > 0 {
			var dirVal sealedexport.Directory
			if m.Members, dirVal, calHolders, err = writeSealedDirectory(ctx, snap, org, users, tmp); err != nil {
				return err
			}
			sealedDir = &dirVal
			m.Format, m.Notice = sealedexport.Format, sealedexport.Notice
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	manifest, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	manifest = append(manifest, '\n')
	if m.sealed() > 0 && int64(len(manifest)) > sealedexport.MaxFileBytes {
		return nil, fmt.Errorf("manifest.json exceeds archive file size limit (%d > %d bytes)", len(manifest), sealedexport.MaxFileBytes)
	}
	if err := writeExport(filepath.Join(tmp, "manifest.json"), manifest); err != nil {
		return nil, err
	}
	if m.sealed() > 0 {
		if err := writeSealedCommitment(tmp, org, now, *sealedDir, m.Members, len(m.Calendars), sealedCals, calHolders, signer, opts.AllowLarge); err != nil {
			return nil, err
		}
	}
	if err := os.Rename(tmp, dir); err != nil {
		return nil, err
	}
	done = true
	return m, nil
}

func writePlaintextCalendar(tmp, file string, objs []*store.CalendarObject, unique func(string) string, itemsOut *int, unmergedOut *[]unmergedCopy) error {
	body, items, unmerged, err := calexport.MergeICS(objs)
	*itemsOut = items
	if err != nil {
		return err
	}
	if err := writeExport(filepath.Join(tmp, filepath.FromSlash(file)), body); err != nil {
		return err
	}
	for _, o := range unmerged {
		f := unique(strings.TrimSuffix(file, ".ics") + ".unmerged/" + unsafeName.ReplaceAllString(o.Name, "_"))
		if err := writeExport(filepath.Join(tmp, filepath.FromSlash(f)), o.Data); err != nil {
			return err
		}
		*unmergedOut = append(*unmergedOut, unmergedCopy{File: f, Name: o.Name})
	}
	return nil
}

// writeExport writes one export file; a test replaces it to fail a write.
var writeExport = writePrivate

func writePrivate(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}
