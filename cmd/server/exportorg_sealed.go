package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/calexport"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// Sealed calendars are exported as the server stores them (E2EE spec, Org lifecycle): this code
// opens nothing and decodes only the part list, to learn which worker keys to include.

// hasSealedObject reports whether any object in objs holds sealed parts. A sealed calendar never
// goes through calexport, which would write a skeleton that looks like the whole calendar.
func hasSealedObject(objs []*store.CalendarObject) bool {
	for _, o := range objs {
		if len(o.Sealed) > 0 {
			return true
		}
	}
	return false
}

// maxSealedChunkBytes bounds each serialized calendar object chunk file so large calendars stay
// well below sealedexport.MaxFileBytes after JSON/base64 expansion. Overridden in tests.
var maxSealedChunkBytes = 16 << 20

// sealedCalendarSnapshot captures the calendar chains and files needed to sign commitment.json
// and verify opener compatibility before publishing.
type sealedCalendarSnapshot struct {
	ID                  string
	File                string
	OwnerKind           string
	OwnerID             string
	ObjectFiles         []string
	ObjectCount         int
	OversizedIdentCount int
	PlainBytes          int64
	MetaBytes           int64
	MaxObjBytes         int64
	IdentBytes          int64
	BodyNameBytes       int64
	Grant               [][]byte
	Key                 [][]byte
	GrantBytes          int64 // retained size of the verified grants chain, as the opener charges it
	// TimezoneVariants is the number of distinct VTIMEZONE blocks in the calendar's skeletons,
	// counted up to one past maxTimezones.
	TimezoneVariants int
}

type exportLimits struct {
	maxFileBytes                int64
	maxTotalBytes               int64
	maxArchiveFiles             int
	maxMembers                  int
	maxCalendars                int
	maxChunksPerCalendar        int
	maxTotalChunks              int
	maxObjectsPerCalendar       int
	maxTotalObjects             int
	maxDecodedOutputBytes       int64
	maxMemberDecodedOutputBytes int64
	maxMemoryBytes              int64
	maxTimezones                int
}

// defaultOpenerLimits mirrors openexport.DefaultLimits so export-org refuses by default to publish
// a sealed archive that default kycalendar-open-export cannot open. Overridden in tests.
var defaultOpenerLimits = exportLimits{
	maxFileBytes:                sealedexport.MaxFileBytes,
	maxTotalBytes:               sealedexport.MaxTotalBytes,
	maxArchiveFiles:             sealedexport.MaxArchiveFiles,
	maxMembers:                  sealedexport.MaxMembers,
	maxCalendars:                sealedexport.MaxCalendars,
	maxChunksPerCalendar:        sealedexport.MaxChunksPerCalendar,
	maxTotalChunks:              sealedexport.MaxTotalChunks,
	maxObjectsPerCalendar:       sealedexport.MaxObjectsPerCalendar,
	maxTotalObjects:             sealedexport.MaxTotalObjects,
	maxDecodedOutputBytes:       sealedexport.MaxDecodedOutputBytes,
	maxMemberDecodedOutputBytes: sealedexport.MaxMemberDecodedOutputBytes,
	maxMemoryBytes:              sealedexport.MaxMemoryBytes,
	maxTimezones:                calexport.DefaultMaxTimezones,
}

// skeletonZones adds a digest of each VTIMEZONE block in a skeleton to seen, until seen holds
// more than limit. A skeleton keeps a zone's TZID and rules but not its sealed properties, so two
// variants that differ only there count once: the count is a lower bound on what the opener sees.
func skeletonZones(data []byte, seen map[[32]byte]bool, limit int) {
	for len(seen) <= limit {
		i := bytes.Index(data, []byte("BEGIN:VTIMEZONE"))
		if i < 0 {
			return
		}
		j := bytes.Index(data[i:], []byte("END:VTIMEZONE"))
		if j < 0 {
			return
		}
		seen[sha256.Sum256(data[i:i+j])] = true
		data = data[i+j:]
	}
}

// afterSealedChainRead, when set by a test, runs after reading a calendar's chains and before
// reading its objects, to verify that concurrent rotations do not split the export snapshot.
var afterSealedChainRead func()

// chainRecords is every stored record of one chain, as encoded.
func chainRecords(ctx context.Context, snap store.E2EEExportReader, org store.OrgID, kind, scope string) ([][]byte, error) {
	var out [][]byte
	var after uint64
	for {
		batch, err := snap.ListChainRecords(ctx, org, kind, scope, after, store.E2EEMaxPageSize)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return out, nil
			}
			return nil, err
		}
		if len(batch) == 0 {
			return out, nil
		}
		for _, r := range batch {
			out = append(out, r.Record)
			after = r.Seq
		}
	}
}

func writeJSON(tmp, file string, v any) error {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if int64(len(b)) > sealedexport.MaxFileBytes {
		return fmt.Errorf("%s exceeds archive file size limit (%d > %d bytes)", file, len(b), sealedexport.MaxFileBytes)
	}
	return writeExport(filepath.Join(tmp, filepath.FromSlash(file)), b)
}

func estimateObjectJSONBytes(o sealedexport.Object) int {
	return ((len(o.Skeleton)+len(o.Sealed))*4)/3 + 6*(len(o.Name)+len(o.UID)) + 256
}

// writeSealedCalendar writes calendar c's chains, worker keys and sealed/v2-skeleton objects to file
// (splitting large calendars across bounded ObjectFiles chunks). Any legacy plaintext object or
// unsealed plaintext calendar metadata is refused so a sealed archive distributed to members never
// exposes plaintext content. When objs is nil it reads the calendar's objects from snap.
func writeSealedCalendar(ctx context.Context, snap store.E2EEExportReader, org store.OrgID, c *store.Calendar, objs []*store.CalendarObject, tmp, file string, unique func(string) string, now time.Time) (int, sealedCalendarSnapshot, error) {
	var calSnap sealedCalendarSnapshot
	if len(c.SealedMetadata) == 0 && (c.Name != "" || c.Description != "") {
		return 0, calSnap, fmt.Errorf("calendar %s has unsealed plaintext name or description; mixed plaintext/sealed archives are refused", c.ID)
	}
	out := sealedexport.Calendar{ID: c.ID, OwnerKind: c.OwnerKind, OwnerID: c.OwnerID, SealedMetadata: c.SealedMetadata, ExportedAt: now, Objects: []sealedexport.Object{}}
	var err error
	if out.Grant, err = chainRecords(ctx, snap, org, "grant", c.ID); err != nil {
		return 0, calSnap, err
	}
	if out.Key, err = chainRecords(ctx, snap, org, "calendar", c.ID); err != nil {
		return 0, calSnap, err
	}
	if afterSealedChainRead != nil {
		afterSealedChainRead()
	}
	if objs == nil {
		objs, err = snap.ListCalendarObjects(ctx, org, c.ID)
		if err != nil {
			return 0, calSnap, err
		}
	}
	workers := map[string]bool{}
	zones := map[[32]byte]bool{}
	var sealedObjs []sealedexport.Object
	var estTotal, oversizedIdents int
	var plainBytes, maxObjBytes, identBytes, bodyNameBytes int64
	for _, o := range objs {
		if len(o.Sealed) == 0 && skeleton.ValidateV2(o.Data) != nil {
			return 0, calSnap, fmt.Errorf("calendar %s contains legacy plaintext object %q; mixed plaintext/sealed archives are refused", c.ID, o.Name)
		}
		if len(o.Name) > sealedexport.MaxObjectNameBytes || len(o.UID) > sealedexport.MaxObjectUIDBytes {
			oversizedIdents++
		}
		skeletonZones(o.Data, zones, defaultOpenerLimits.maxTimezones)
		so := sealedexport.Object{Name: o.Name, UID: o.UID, Skeleton: o.Data, Sealed: o.Sealed}
		sealedObjs = append(sealedObjs, so)
		estTotal += estimateObjectJSONBytes(so)
		// Account for RFC 5545 75-octet line folding (+3 bytes per 74 octets), LF->CRLF
		// normalization, and per-object TZID/property serialization overhead so the estimate
		// upper-bounds emitted merged ICS bytes even for unfolded skeleton-only objects.
		rawBytes := int64(len(o.Data) + len(o.Sealed))
		objBytes := rawBytes + rawBytes/8 + int64(bytes.Count(o.Data, []byte{'\n'})) + 128
		plainBytes += objBytes
		identBytes += int64(len(o.Name)) + int64(len(o.UID)) + 192
		bodyNameBytes += int64(len(o.Name)) + 64
		if objBytes > maxObjBytes {
			maxObjBytes = objBytes
		}
		if len(o.Sealed) == 0 {
			continue
		}
		parts, err := contentkey.DecodePartsV2(o.Sealed)
		if err != nil {
			continue // copied as stored; the opener reports it
		}
		for _, p := range parts {
			if p.WorkerKey != "" {
				workers[p.WorkerKey] = true
			}
		}
	}
	ids := make([]string, 0, len(workers))
	for id := range workers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	wraps, err := snap.WorkerWraps(ctx, org, c.ID, ids)
	if err != nil {
		return 0, calSnap, err
	}
	for _, id := range ids {
		if w, ok := wraps[id]; ok {
			out.Workers = append(out.Workers, sealedexport.Worker{ID: w.ID, Version: w.Version, Wrapped: w.Wrapped})
		}
	}
	metaBytes := int64(len(c.SealedMetadata))
	// Include merged VCALENDAR header/footer wrapper overhead (even for empty calendars).
	const icsWrapperOverheadBytes = 256
	calSnap = sealedCalendarSnapshot{
		ID:                  c.ID,
		File:                file,
		OwnerKind:           c.OwnerKind,
		OwnerID:             c.OwnerID,
		ObjectCount:         len(sealedObjs),
		OversizedIdentCount: oversizedIdents,
		PlainBytes:          plainBytes + metaBytes + icsWrapperOverheadBytes,
		MetaBytes:           metaBytes,
		MaxObjBytes:         maxObjBytes,
		IdentBytes:          identBytes,
		BodyNameBytes:       bodyNameBytes,
		Grant:               out.Grant,
		Key:                 out.Key,
		TimezoneVariants:    len(zones),
	}
	chunkLimit := maxSealedChunkBytes
	if chunkLimit <= 0 || int64(chunkLimit) > sealedexport.MaxFileBytes {
		chunkLimit = int(sealedexport.MaxFileBytes)
	}
	if len(sealedObjs) == 0 || estTotal <= chunkLimit {
		out.Objects = sealedObjs
		if out.Objects == nil {
			out.Objects = []sealedexport.Object{}
		}
		b, err := json.MarshalIndent(out, "", " ")
		if err != nil {
			return 0, calSnap, err
		}
		b = append(b, '\n')
		if len(b) <= chunkLimit && int64(len(b)) <= sealedexport.MaxFileBytes {
			return len(sealedObjs), calSnap, writeExport(filepath.Join(tmp, filepath.FromSlash(file)), b)
		}
		out.Objects = []sealedexport.Object{}
	}
	stem := strings.TrimSuffix(file, ".json")
	var chunk []sealedexport.Object
	chunkBytes := 0
	partNum := 0
	flush := func() error {
		if len(chunk) == 0 {
			return nil
		}
		partNum++
		partFile := unique(fmt.Sprintf("%s.parts/%04d.json", stem, partNum))
		if err := writeJSON(tmp, partFile, sealedexport.ObjectChunk{Objects: chunk}); err != nil {
			return err
		}
		out.ObjectFiles = append(out.ObjectFiles, partFile)
		chunk = nil
		chunkBytes = 0
		return nil
	}
	for _, so := range sealedObjs {
		sz := estimateObjectJSONBytes(so)
		if len(chunk) > 0 && chunkBytes+sz > chunkLimit {
			if err := flush(); err != nil {
				return 0, calSnap, err
			}
		}
		chunk = append(chunk, so)
		chunkBytes += sz
	}
	if err := flush(); err != nil {
		return 0, calSnap, err
	}
	calSnap.ObjectFiles = out.ObjectFiles
	return len(sealedObjs), calSnap, writeJSON(tmp, file, out)
}

// writeSealedDirectory writes directory.json and a member file for every account in org that has
// a key slot, and returns those accounts' sorted IDs, the directory written, and a per-calendar
// map of member user IDs that hold a wrap opening that calendar.
func writeSealedDirectory(ctx context.Context, snap store.E2EEExportReader, org store.OrgID, users []*store.User, tmp string) ([]string, sealedexport.Directory, map[string][]string, error) {
	dir := sealedexport.Directory{OrgID: string(org), Accounts: map[string]sealedexport.AccountChains{}, Groups: map[string]sealedexport.GroupChains{}}
	calHolders := map[string][]string{}
	var err error
	if dir.OrgRoot, err = chainRecords(ctx, snap, org, "org-root", string(org)); err != nil {
		return nil, dir, nil, err
	}
	groups, err := snap.ListOrgGroups(ctx, org)
	if err != nil {
		return nil, dir, nil, err
	}
	for _, g := range groups {
		var gc sealedexport.GroupChains
		if gc.Roster, err = chainRecords(ctx, snap, org, "roster", g.ID); err != nil {
			return nil, dir, nil, err
		}
		if gc.Key, err = chainRecords(ctx, snap, org, "group", g.ID); err != nil {
			return nil, dir, nil, err
		}
		dir.Groups[g.ID] = gc
	}
	var members []string
	for _, u := range users {
		var ac sealedexport.AccountChains
		for _, k := range []struct {
			kind string
			to   *[][]byte
		}{{"bundle", &ac.Bundle}, {"device", &ac.Device}, {"slot", &ac.Slot}} {
			if *k.to, err = chainRecords(ctx, snap, org, k.kind, u.ID); err != nil {
				return nil, dir, nil, err
			}
		}
		if len(ac.Bundle) == 0 && len(ac.Device) == 0 {
			continue // never enrolled: nothing sealed to it
		}
		dir.Accounts[u.ID] = ac
		m, err := memberFile(ctx, snap, org, u)
		if err != nil {
			return nil, dir, nil, err
		}
		if len(m.Slots) == 0 {
			continue
		}
		file := sealedexport.MemberFile(u.ID)
		if err := writeJSON(tmp, file, m); err != nil {
			return nil, dir, nil, err
		}
		members = append(members, u.ID)
		groupHeld := make(map[string]bool, len(m.GroupWraps))
		for _, gw := range m.GroupWraps {
			groupHeld[gw.ScopeID] = true
		}
		seenCals := map[string]bool{}
		for _, cw := range m.CalendarWraps {
			if !seenCals[cw.ScopeID] {
				seenCals[cw.ScopeID] = true
				calHolders[cw.ScopeID] = append(calHolders[cw.ScopeID], u.ID)
			}
		}
		for _, vgw := range m.ViaGroupWraps {
			if groupHeld[vgw.Holder] && !seenCals[vgw.ScopeID] {
				seenCals[vgw.ScopeID] = true
				calHolders[vgw.ScopeID] = append(calHolders[vgw.ScopeID], u.ID)
			}
		}
	}
	sort.Strings(members)
	return members, dir, calHolders, writeJSON(tmp, sealedexport.DirectoryFile, dir)
}

func decodeExportRecords(label string, raw [][]byte) ([]contentkey.Record, error) {
	out := make([]contentkey.Record, 0, len(raw))
	for i, b := range raw {
		r, err := contentkey.DecodeRecord(b)
		if err != nil {
			return nil, fmt.Errorf("malformed %s record %d: %w", label, i, err)
		}
		out = append(out, r)
	}
	return out, nil
}

// writeSealedCommitment hashes every file in tmp, verifies current chain heads across the exported
// directory and sealed calendars, signs commitment.json with signer, checks default opener limits
// (refusing unless allowLarge is set), and writes commitment.json to tmp.
func writeSealedCommitment(tmp string, org store.OrgID, now time.Time, dir sealedexport.Directory, members []string, manifestCalendars int, cals []sealedCalendarSnapshot, calHolders map[string][]string, signer *hybridsig.PrivateKey, allowLarge bool) error {
	orgStr := string(org)
	ckDir := contentkey.Directory{}
	chains := sealedexport.CommittedOrgChains{
		Accounts: make(map[string]sealedexport.CommittedAccountChains, len(dir.Accounts)),
		Groups:   make(map[string]sealedexport.CommittedGroupChains, len(dir.Groups)),
	}
	for id, ac := range dir.Accounts {
		bRecs, err := decodeExportRecords("bundle "+id, ac.Bundle)
		if err != nil {
			return err
		}
		dRecs, err := decodeExportRecords("device "+id, ac.Device)
		if err != nil {
			return err
		}
		sRecs, err := decodeExportRecords("slot "+id, ac.Slot)
		if err != nil {
			return err
		}
		bc := contentkey.VerifyBundles(orgStr, id, bRecs)
		dc := contentkey.VerifyDeviceChain(orgStr, id, bc.Identities, dRecs)
		sc := contentkey.VerifySlotChain(orgStr, id, bc.Identities, dc, sRecs)
		ckDir[id] = &contentkey.Account{Bundles: bc, Devices: dc}
		chains.Accounts[id] = sealedexport.CommittedAccountChains{
			BundleHeads: sealedexport.FormatHeads(bc.Heads),
			DeviceHeads: sealedexport.FormatHeads(dc.Heads),
			SlotHeads:   sealedexport.FormatHeads(sc.Heads),
		}
	}
	var root *contentkey.OrgRoot
	var retainedDirBytes int64 // org-root and roster chains the opener keeps for its whole run
	if len(dir.OrgRoot) > 0 {
		rRecs, err := decodeExportRecords("org-root", dir.OrgRoot)
		if err != nil {
			return err
		}
		root = contentkey.VerifyOrgRoot(orgStr, ckDir, nil, rRecs)
		chains.OrgRootHeads = sealedexport.FormatHeads(root.Heads)
		retainedDirBytes += root.RetainedBytes()
	}
	rosters := make(map[string]*contentkey.AuthChain, len(dir.Groups))
	for id, g := range dir.Groups {
		rRecs, err := decodeExportRecords("roster "+id, g.Roster)
		if err != nil {
			return err
		}
		kRecs, err := decodeExportRecords("group "+id, g.Key)
		if err != nil {
			return err
		}
		var rc *contentkey.AuthChain
		var gc sealedexport.CommittedGroupChains
		if len(rRecs) > 0 {
			rc = contentkey.VerifyRoster(orgStr, id, ckDir, root, rRecs)
			rosters[id] = rc
			gc.RosterHeads = sealedexport.FormatHeads(rc.Heads)
			retainedDirBytes += rc.RetainedBytes() + int64(len(id)) + 64
		}
		if len(kRecs) > 0 {
			gkc := contentkey.VerifyKeyChain(orgStr, contentkey.KeyChainIn{Scope: "group", ID: id, Dir: ckDir, Authority: rc}, kRecs)
			gc.KeyHeads = sealedexport.FormatHeads(gkc.Heads)
		}
		chains.Groups[id] = gc
	}
	committedCals := make([]sealedexport.CommittedCalendar, 0, len(cals))
	for i := range cals {
		c := &cals[i]
		owner := ""
		if c.OwnerKind == "user" {
			owner = c.OwnerID
		}
		gRecs, err := decodeExportRecords("grant "+c.ID, c.Grant)
		if err != nil {
			return err
		}
		kRecs, err := decodeExportRecords("calendar "+c.ID, c.Key)
		if err != nil {
			return err
		}
		grants := contentkey.VerifyGrants(orgStr, contentkey.Grants{Calendar: c.ID, Owner: owner, Dir: ckDir, Root: root, Rosters: rosters}, gRecs)
		c.GrantBytes = grants.RetainedBytes()
		kc := contentkey.VerifyKeyChain(orgStr, contentkey.KeyChainIn{Scope: "calendar", ID: c.ID, Owner: owner, Dir: ckDir, Authority: grants, Rosters: rosters}, kRecs)
		committedCals = append(committedCals, sealedexport.CommittedCalendar{
			ID:          c.ID,
			File:        c.File,
			ObjectFiles: c.ObjectFiles,
			GrantHeads:  sealedexport.FormatHeads(grants.Heads),
			KeyHeads:    sealedexport.FormatHeads(kc.Heads),
		})
	}
	sort.Slice(committedCals, func(i, j int) bool { return committedCals[i].ID < committedCals[j].ID })

	tmpRoot, err := os.OpenRoot(tmp)
	if err != nil {
		return err
	}
	defer tmpRoot.Close()
	var files []sealedexport.CommittedFile
	if err := fs.WalkDir(tmpRoot.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel := filepath.ToSlash(p)
		if rel == sealedexport.CommitmentFile {
			return nil
		}
		sz, sum, err := sealedexport.HashFile(tmpRoot, rel)
		if err != nil {
			return err
		}
		files = append(files, sealedexport.CommittedFile{Path: rel, Size: sz, SHA256: sum})
		return nil
	}); err != nil {
		return err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })

	sortedMembers := append([]string(nil), members...)
	sort.Strings(sortedMembers)
	commit := sealedexport.Commitment{
		Format:     sealedexport.Format,
		OrgID:      orgStr,
		ExportedAt: now,
		Files:      files,
		Members:    sortedMembers,
		Calendars:  committedCals,
		Chains:     chains,
	}
	if err := sealedexport.SignCommitment(&commit, signer); err != nil {
		return err
	}
	commitBytes, err := json.MarshalIndent(commit, "", " ")
	if err != nil {
		return err
	}
	commitBytes = append(commitBytes, '\n')
	if int64(len(commitBytes)) > sealedexport.MaxFileBytes {
		return fmt.Errorf("%s exceeds archive file size limit (%d > %d bytes)", sealedexport.CommitmentFile, len(commitBytes), sealedexport.MaxFileBytes)
	}
	if exceeded, flags := checkOpenerCompatibility(int64(len(commitBytes)), &commit, manifestCalendars, cals, calHolders, retainedDirBytes, defaultOpenerLimits); len(exceeded) > 0 {
		hint := ""
		if len(flags) > 0 {
			hint = fmt.Sprintf(" and open with: kycalendar-open-export %s ...", strings.Join(flags, " "))
		}
		if !allowLarge {
			return fmt.Errorf("sealed archive exceeds default kycalendar-open-export limits (%s); rerun export-org with -allow-large%s", strings.Join(exceeded, "; "), hint)
		}
		if len(flags) > 0 {
			log.Printf("! sealed archive exceeds default kycalendar-open-export limits (%s); open with: kycalendar-open-export %s ...", strings.Join(exceeded, "; "), strings.Join(flags, " "))
		} else {
			log.Printf("! sealed archive exceeds default kycalendar-open-export limits (%s)", strings.Join(exceeded, "; "))
		}
	}
	// The opener skips a calendar over its time zone limit and recovers the rest, so this warns
	// instead of refusing; no -max-* flag raises it.
	for _, c := range cals {
		if c.TimezoneVariants > defaultOpenerLimits.maxTimezones {
			log.Printf("! calendar %s has more than %d distinct time zone definitions: kycalendar-open-export will report it as not recovered (the other calendars are unaffected)", c.ID, defaultOpenerLimits.maxTimezones)
		}
	}
	return writeExport(filepath.Join(tmp, filepath.FromSlash(sealedexport.CommitmentFile)), commitBytes)
}

func checkOpenerCompatibility(commitBytes int64, commit *sealedexport.Commitment, manifestCalendars int, cals []sealedCalendarSnapshot, calHolders map[string][]string, retainedDirBytes int64, lim exportLimits) (exceeded, flags []string) {
	totalFiles := len(commit.Files) + 1
	if lim.maxArchiveFiles > 0 && totalFiles > lim.maxArchiveFiles {
		exceeded = append(exceeded, fmt.Sprintf("files=%d>%d", totalFiles, lim.maxArchiveFiles))
		flags = append(flags, fmt.Sprintf("-max-files %d", totalFiles))
	}
	totalBytes := commitBytes
	var maxFile int64 = commitBytes
	var dirFileBytes, memberTotalBytes int64
	calFileBytes := make(map[string]int64, len(cals))
	for _, f := range commit.Files {
		totalBytes += f.Size
		if f.Size > maxFile {
			maxFile = f.Size
		}
		switch {
		case f.Path == sealedexport.DirectoryFile:
			dirFileBytes = f.Size
		case strings.HasPrefix(f.Path, sealedexport.MembersDir+"/"):
			memberTotalBytes += f.Size
		case strings.HasPrefix(f.Path, sealedexport.CalendarsDir+"/"):
			calFileBytes[f.Path] = f.Size
		}
	}
	if lim.maxFileBytes > 0 && maxFile > lim.maxFileBytes {
		exceeded = append(exceeded, fmt.Sprintf("max_file_bytes=%d>%d", maxFile, lim.maxFileBytes))
		flags = append(flags, fmt.Sprintf("-max-file-bytes %d", maxFile))
	}
	if lim.maxTotalBytes > 0 && totalBytes > lim.maxTotalBytes {
		exceeded = append(exceeded, fmt.Sprintf("total_bytes=%d>%d", totalBytes, lim.maxTotalBytes))
		flags = append(flags, fmt.Sprintf("-max-total-bytes %d", totalBytes))
	}
	memberCount := max(len(commit.Members), len(commit.Chains.Accounts))
	if lim.maxMembers > 0 && memberCount > lim.maxMembers {
		exceeded = append(exceeded, fmt.Sprintf("members=%d>%d", memberCount, lim.maxMembers))
		flags = append(flags, fmt.Sprintf("-max-members %d", memberCount))
	}
	calCount := max(manifestCalendars, len(commit.Calendars))
	effMaxMembers := max(lim.maxMembers, memberCount)
	effMaxCalendars := max(lim.maxCalendars, calCount)
	if lim.maxCalendars > 0 && lim.maxMembers > 0 && len(commit.Chains.Groups) > max(effMaxCalendars, effMaxMembers) {
		calCount = len(commit.Chains.Groups)
	}
	if lim.maxCalendars > 0 && calCount > lim.maxCalendars {
		exceeded = append(exceeded, fmt.Sprintf("calendars=%d>%d", calCount, lim.maxCalendars))
		flags = append(flags, fmt.Sprintf("-max-calendars %d", calCount))
	}
	maxChunksCal, totalChunks := 0, 0
	maxObjsCal, totalObjs, oversizedIdents := 0, 0, 0
	var decodedBytes, maxMemberDecodedBytes, totalMetaBytes, maxMergeMemBytes int64
	memberDecoded := map[string]int64{}
	// Diagnostics the opener keeps until the run ends: per member, at most one string per object
	// (plus metadata and merge) of each calendar it holds, and one per calendar it does not. The ""
	// member holds nothing: the worst case for a member who matches but holds no calendar.
	diagCands, held := map[string]int{"": 0}, map[string]int{}
	var resultBytes int64
	for _, c := range cals {
		oversizedIdents += c.OversizedIdentCount
		if len(c.ObjectFiles) > maxChunksCal {
			maxChunksCal = len(c.ObjectFiles)
		}
		totalChunks += len(c.ObjectFiles)
		if c.ObjectCount > maxObjsCal {
			maxObjsCal = c.ObjectCount
		}
		totalObjs += c.ObjectCount
		holdersList := calHolders[c.ID]
		holders := int64(max(1, len(holdersList)))
		decodedBytes += c.PlainBytes * holders
		totalMetaBytes += c.MetaBytes * holders
		resultBytes += holders * (int64(len(c.ID)) + sealedexport.CalendarResultBytes + sealedexport.DiagnosticSummaryBytes)
		who := holdersList
		if len(who) == 0 {
			who = []string{""}
		}
		for _, uid := range who {
			diagCands[uid] += c.ObjectCount + 2
			held[uid]++
		}
		if len(holdersList) == 0 {
			if c.PlainBytes > maxMemberDecodedBytes {
				maxMemberDecodedBytes = c.PlainBytes
			}
		} else {
			for _, uid := range holdersList {
				memberDecoded[uid] += c.PlainBytes
				if memberDecoded[uid] > maxMemberDecodedBytes {
					maxMemberDecodedBytes = memberDecoded[uid]
				}
			}
		}
	}
	// Account for decoded commitment, directory, and retained matched-member structures that
	// openexport charges to MaxMemoryBytes across the archive lifecycle.
	structBase := commitBytes + dirFileBytes + memberTotalBytes + retainedDirBytes + 4096
	if memberPhasePeak := structBase + 32768; memberPhasePeak > maxMergeMemBytes {
		maxMergeMemBytes = memberPhasePeak
	}
	// Each member also gets one Unopened string per calendar it does not hold, and one omitted
	// line; every retained string is at most MaxProblemBytes.
	diagBytes := resultBytes
	for uid, n := range diagCands {
		n += len(cals) - held[uid]
		diagBytes += int64(min(n, sealedexport.MaxDiagnosticsPerHolder))*(sealedexport.MaxProblemBytes+sealedexport.DiagnosticOverheadBytes) + sealedexport.DiagnosticSummaryBytes
	}
	for _, c := range cals {
		// Conservative upper bound for OpenStream's simultaneous live memory on calendar c when
		// every member holding a wrap for c matches the same recovery code: decoded archive
		// structure + calendar file chains/workers + retained calendar metadata across all holders
		// + one decrypted body slice per holder + active merged ICS output + active object
		// parser/VTIMEZONE headroom.
		holders := int64(max(1, len(calHolders[c.ID])))
		calBodies := c.PlainBytes - c.MetaBytes
		if calBodies < 0 {
			calBodies = 0
		}
		calBase := structBase + diagBytes + calFileBytes[c.File]
		// The grants chain lives only while the calendar key chain is verified against it, and
		// the opener holds every calendar's retained metadata beside it.
		grantPeak := calBase + totalMetaBytes + c.GrantBytes
		estMem := max(calBase+totalMetaBytes+256, grantPeak)
		if c.ObjectCount > 0 {
			readPeak := calBase + totalMetaBytes + c.IdentBytes + (calBodies+c.BodyNameBytes)*holders
			mergePeak := calBase + totalMetaBytes + (calBodies+c.BodyNameBytes)*(holders+1) + c.MaxObjBytes*3 + 4096
			estMem = max(estMem, grantPeak, readPeak, mergePeak)
		}
		if estMem > maxMergeMemBytes {
			maxMergeMemBytes = estMem
		}
	}
	if lim.maxChunksPerCalendar > 0 && maxChunksCal > lim.maxChunksPerCalendar {
		exceeded = append(exceeded, fmt.Sprintf("chunks_per_calendar=%d>%d", maxChunksCal, lim.maxChunksPerCalendar))
		flags = append(flags, fmt.Sprintf("-max-chunks-per-calendar %d", maxChunksCal))
	}
	if lim.maxTotalChunks > 0 && totalChunks > lim.maxTotalChunks {
		exceeded = append(exceeded, fmt.Sprintf("total_chunks=%d>%d", totalChunks, lim.maxTotalChunks))
		flags = append(flags, fmt.Sprintf("-max-total-chunks %d", totalChunks))
	}
	if lim.maxObjectsPerCalendar > 0 && maxObjsCal > lim.maxObjectsPerCalendar {
		exceeded = append(exceeded, fmt.Sprintf("objects_per_calendar=%d>%d", maxObjsCal, lim.maxObjectsPerCalendar))
		flags = append(flags, fmt.Sprintf("-max-objects-per-calendar %d", maxObjsCal))
	}
	if lim.maxTotalObjects > 0 && totalObjs > lim.maxTotalObjects {
		exceeded = append(exceeded, fmt.Sprintf("total_objects=%d>%d", totalObjs, lim.maxTotalObjects))
		flags = append(flags, fmt.Sprintf("-max-total-objects %d", totalObjs))
	}
	if lim.maxDecodedOutputBytes > 0 && decodedBytes > lim.maxDecodedOutputBytes {
		exceeded = append(exceeded, fmt.Sprintf("decoded_bytes=%d>%d", decodedBytes, lim.maxDecodedOutputBytes))
		flags = append(flags, fmt.Sprintf("-max-decoded-bytes %d", decodedBytes))
	}
	if lim.maxMemberDecodedOutputBytes > 0 && maxMemberDecodedBytes > lim.maxMemberDecodedOutputBytes {
		exceeded = append(exceeded, fmt.Sprintf("member_decoded_bytes=%d>%d", maxMemberDecodedBytes, lim.maxMemberDecodedOutputBytes))
		flags = append(flags, fmt.Sprintf("-max-member-decoded-bytes %d", maxMemberDecodedBytes))
	}
	effMaxMemory := lim.maxMemoryBytes
	if lim.maxDecodedOutputBytes > 0 && decodedBytes > lim.maxDecodedOutputBytes {
		effMaxMemory = decodedBytes
	}
	if lim.maxMemoryBytes > 0 && (maxMergeMemBytes > lim.maxMemoryBytes || maxMergeMemBytes > effMaxMemory) {
		exceeded = append(exceeded, fmt.Sprintf("memory_bytes=%d>%d", maxMergeMemBytes, min(lim.maxMemoryBytes, effMaxMemory)))
		flags = append(flags, fmt.Sprintf("-max-memory-bytes %d", maxMergeMemBytes))
	}
	if oversizedIdents > 0 {
		exceeded = append(exceeded, fmt.Sprintf("oversized_object_identifiers=%d", oversizedIdents))
	}
	return exceeded, flags
}

func memberFile(ctx context.Context, snap store.E2EEExportReader, org store.OrgID, u *store.User) (*sealedexport.Member, error) {
	m := &sealedexport.Member{UserID: u.ID, Username: u.Username, Email: u.Email, Slots: []sealedexport.Slot{}}
	slots, err := snap.ListAccountKeySlots(ctx, org, u.ID)
	if err != nil {
		return nil, err
	}
	for _, s := range slots {
		m.Slots = append(m.Slots, sealedexport.Slot{ID: s.SlotID, Kind: s.Kind, Wrapped: s.Wrapped, PublicKey: s.PublicKey,
			AccountWrap: s.AccountWrap, AccountKeyVersion: s.AccountKeyVersion, AccountWrapRecord: s.AccountWrapRecord})
	}
	prev, err := snap.ListAccountPreviousKeys(ctx, org, u.ID)
	if err != nil {
		return nil, err
	}
	for _, p := range prev {
		m.PreviousKeys = append(m.PreviousKeys, sealedexport.PreviousKey{KeyVersion: p.KeyVersion, Sealed: p.SealedSeed, Record: p.Record})
	}
	// Include eligible former handover wraps (EE6) so a holderless calendar whose group was
	// deleted can still be opened offline by eligible former group members before org purge.
	w, err := snap.ListAccountWraps(ctx, org, u.ID, true)
	if err != nil {
		return nil, err
	}
	for _, x := range w.Calendar {
		m.CalendarWraps = append(m.CalendarWraps, sealedexport.Wrap{ScopeID: x.CalendarID, Version: x.Version, Sealed: x.WrappedSeed, Record: x.WrapRecord})
	}
	for _, x := range w.Group {
		m.GroupWraps = append(m.GroupWraps, sealedexport.Wrap{ScopeID: x.GroupID, Version: x.Version, Sealed: x.WrappedSeed, Record: x.WrapRecord})
	}
	for _, x := range w.CalendarGroup {
		m.ViaGroupWraps = append(m.ViaGroupWraps, sealedexport.Wrap{ScopeID: x.CalendarID, Holder: x.GroupID, Version: x.Version, Sealed: x.WrappedSeed, Record: x.WrapRecord})
	}
	return m, nil
}
