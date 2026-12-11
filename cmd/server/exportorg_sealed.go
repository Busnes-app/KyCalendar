package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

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
var maxSealedChunkBytes = 64 << 20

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
	if len(b) > sealedexport.MaxFileBytes {
		return fmt.Errorf("%s exceeds archive file size limit (%d > %d bytes)", file, len(b), sealedexport.MaxFileBytes)
	}
	return writeExport(filepath.Join(tmp, filepath.FromSlash(file)), b)
}

func estimateObjectJSONBytes(o sealedexport.Object) int {
	return ((len(o.Skeleton)+len(o.Sealed))*4)/3 + 6*(len(o.Name)+len(o.UID)) + 256
}

// writeSealedCalendar writes calendar c's chains, worker keys and sealed/v2-skeleton objects to file
// (splitting large calendars across bounded ObjectFiles chunks) and returns the sealed object count
// plus any legacy plaintext objects from a mixed calendar so exportOrg can write them separately.
// When objs is nil it reads the calendar's objects from snap.
func writeSealedCalendar(ctx context.Context, snap store.E2EEExportReader, org store.OrgID, c *store.Calendar, objs []*store.CalendarObject, tmp, file string, unique func(string) string, now time.Time) (int, []*store.CalendarObject, error) {
	out := sealedexport.Calendar{ID: c.ID, OwnerKind: c.OwnerKind, OwnerID: c.OwnerID, SealedMetadata: c.SealedMetadata, ExportedAt: now, Objects: []sealedexport.Object{}}
	var err error
	if out.Grant, err = chainRecords(ctx, snap, org, "grant", c.ID); err != nil {
		return 0, nil, err
	}
	if out.Key, err = chainRecords(ctx, snap, org, "calendar", c.ID); err != nil {
		return 0, nil, err
	}
	if afterSealedChainRead != nil {
		afterSealedChainRead()
	}
	if objs == nil {
		objs, err = snap.ListCalendarObjects(ctx, org, c.ID)
		if err != nil {
			return 0, nil, err
		}
	}
	workers := map[string]bool{}
	var sealedObjs []sealedexport.Object
	var plainObjs []*store.CalendarObject
	var estTotal int
	for _, o := range objs {
		if len(o.Sealed) == 0 && skeleton.ValidateV2(o.Data) != nil {
			// Legacy plaintext object in a mixed self-hosted calendar: keep it out of the sealed
			// archive (where openexport refuses non-v2 skeletons) so exportOrg writes a plaintext
			// .ics alongside it.
			plainObjs = append(plainObjs, o)
			continue
		}
		so := sealedexport.Object{Name: o.Name, UID: o.UID, Skeleton: o.Data, Sealed: o.Sealed}
		sealedObjs = append(sealedObjs, so)
		estTotal += estimateObjectJSONBytes(so)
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
		return 0, nil, err
	}
	for _, id := range ids {
		if w, ok := wraps[id]; ok {
			out.Workers = append(out.Workers, sealedexport.Worker{ID: w.ID, Version: w.Version, Wrapped: w.Wrapped})
		}
	}
	chunkLimit := maxSealedChunkBytes
	if chunkLimit <= 0 || chunkLimit > sealedexport.MaxFileBytes {
		chunkLimit = sealedexport.MaxFileBytes
	}
	if len(sealedObjs) == 0 || estTotal <= chunkLimit {
		out.Objects = sealedObjs
		if out.Objects == nil {
			out.Objects = []sealedexport.Object{}
		}
		b, err := json.MarshalIndent(out, "", " ")
		if err != nil {
			return 0, nil, err
		}
		b = append(b, '\n')
		if len(b) <= chunkLimit && len(b) <= sealedexport.MaxFileBytes {
			return len(sealedObjs), plainObjs, writeExport(filepath.Join(tmp, filepath.FromSlash(file)), b)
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
				return 0, nil, err
			}
		}
		chunk = append(chunk, so)
		chunkBytes += sz
	}
	if err := flush(); err != nil {
		return 0, nil, err
	}
	return len(sealedObjs), plainObjs, writeJSON(tmp, file, out)
}

// writeSealedDirectory writes directory.json and a member file for every account in org that has
// a key slot, and returns those accounts' IDs.
func writeSealedDirectory(ctx context.Context, snap store.E2EEExportReader, org store.OrgID, users []*store.User, tmp string) ([]string, error) {
	dir := sealedexport.Directory{OrgID: string(org), Accounts: map[string]sealedexport.AccountChains{}, Groups: map[string]sealedexport.GroupChains{}}
	var err error
	if dir.OrgRoot, err = chainRecords(ctx, snap, org, "org-root", string(org)); err != nil {
		return nil, err
	}
	groups, err := snap.ListOrgGroups(ctx, org)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		var gc sealedexport.GroupChains
		if gc.Roster, err = chainRecords(ctx, snap, org, "roster", g.ID); err != nil {
			return nil, err
		}
		if gc.Key, err = chainRecords(ctx, snap, org, "group", g.ID); err != nil {
			return nil, err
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
				return nil, err
			}
		}
		if len(ac.Bundle) == 0 && len(ac.Device) == 0 {
			continue // never enrolled: nothing sealed to it
		}
		dir.Accounts[u.ID] = ac
		m, err := memberFile(ctx, snap, org, u)
		if err != nil {
			return nil, err
		}
		if len(m.Slots) == 0 {
			continue
		}
		file := sealedexport.MemberFile(u.ID)
		if err := writeJSON(tmp, file, m); err != nil {
			return nil, err
		}
		members = append(members, u.ID)
	}
	return members, writeJSON(tmp, sealedexport.DirectoryFile, dir)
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
