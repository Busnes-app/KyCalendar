package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// Sealed calendars are exported as the server stores them (E2EE spec, Org lifecycle): this code
// opens nothing and decodes only the part list, to learn which worker keys to include.

// isSealed reports whether c is an E2EE calendar: it has sealed metadata or any sealed object. A sealed calendar never goes through calexport, which would write a skeleton
// that looks like the whole calendar.
func isSealed(ctx context.Context, st store.Store, c *store.Calendar) (bool, error) {
	if len(c.SealedMetadata) > 0 {
		return true, nil
	}
	objs, err := st.Calendars().ListObjects(ctx, c.ID)
	if err != nil {
		return false, err
	}
	for _, o := range objs {
		if o.Sealed != nil {
			return true, nil
		}
	}
	return false, nil
}

// chainRecords is every stored record of one chain, as encoded.
func chainRecords(ctx context.Context, st store.Store, org store.OrgID, kind, scope string) ([][]byte, error) {
	var out [][]byte
	var after uint64
	for {
		batch, err := st.E2EEExport().ListChainRecords(ctx, org, kind, scope, after, store.E2EEMaxPageSize)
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
	return writeExport(filepath.Join(tmp, filepath.FromSlash(file)), append(b, '\n'))
}

// writeSealedCalendar writes calendar c's chains, worker keys and objects to file and returns
// the object count.
func writeSealedCalendar(ctx context.Context, st store.Store, org store.OrgID, c *store.Calendar, tmp, file string, now time.Time) (int, error) {
	out := sealedexport.Calendar{ID: c.ID, OwnerKind: c.OwnerKind, OwnerID: c.OwnerID, SealedMetadata: c.SealedMetadata, ExportedAt: now, Objects: []sealedexport.Object{}}
	var err error
	if out.Grant, err = chainRecords(ctx, st, org, "grant", c.ID); err != nil {
		return 0, err
	}
	if out.Key, err = chainRecords(ctx, st, org, "calendar", c.ID); err != nil {
		return 0, err
	}
	objs, err := st.Calendars().ListObjects(ctx, c.ID)
	if err != nil {
		return 0, err
	}
	workers := map[string]bool{}
	for _, o := range objs {
		out.Objects = append(out.Objects, sealedexport.Object{Name: o.Name, UID: o.UID, Skeleton: o.Data, Sealed: o.Sealed})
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
	wraps, err := st.Calendars().WorkerWraps(ctx, c.ID, ids)
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if w, ok := wraps[id]; ok {
			out.Workers = append(out.Workers, sealedexport.Worker{ID: w.ID, Version: w.Version, Wrapped: w.Wrapped})
		}
	}
	return len(out.Objects), writeJSON(tmp, file, out)
}

// writeSealedDirectory writes directory.json and a member file for every account in org that has
// a key slot, and returns those accounts' IDs.
func writeSealedDirectory(ctx context.Context, st store.Store, org store.OrgID, tmp string, unique func(string) string) ([]string, error) {
	dir := sealedexport.Directory{OrgID: string(org), Accounts: map[string]sealedexport.AccountChains{}, Groups: map[string]sealedexport.GroupChains{}}
	var err error
	if dir.OrgRoot, err = chainRecords(ctx, st, org, "org-root", string(org)); err != nil {
		return nil, err
	}
	var users []*store.User
	for off := 0; ; {
		page, total, err := st.Users().ListUsers(ctx, off, 200, store.UserFilter{Org: org})
		if err != nil {
			return nil, err
		}
		users = append(users, page...)
		if off += len(page); len(page) == 0 || off >= total {
			break
		}
	}
	groups, err := st.E2EEExport().ListOrgGroups(ctx, org)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		var gc sealedexport.GroupChains
		if gc.Roster, err = chainRecords(ctx, st, org, "roster", g.ID); err != nil {
			return nil, err
		}
		if gc.Key, err = chainRecords(ctx, st, org, "group", g.ID); err != nil {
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
			if *k.to, err = chainRecords(ctx, st, org, k.kind, u.ID); err != nil {
				return nil, err
			}
		}
		if len(ac.Bundle) == 0 && len(ac.Device) == 0 {
			continue // never enrolled: nothing sealed to it
		}
		dir.Accounts[u.ID] = ac
		m, err := memberFile(ctx, st, org, u)
		if err != nil {
			return nil, err
		}
		if len(m.Slots) == 0 {
			continue
		}
		file := unique(sealedexport.MembersDir + "/" + unsafeName.ReplaceAllString(u.ID, "_") + ".json")
		if err := writeJSON(tmp, file, m); err != nil {
			return nil, err
		}
		members = append(members, u.ID)
	}
	return members, writeJSON(tmp, sealedexport.DirectoryFile, dir)
}

func memberFile(ctx context.Context, st store.Store, org store.OrgID, u *store.User) (*sealedexport.Member, error) {
	m := &sealedexport.Member{UserID: u.ID, Username: u.Username, Email: u.Email, Slots: []sealedexport.Slot{}}
	slots, err := st.E2EEExport().ListAccountKeySlots(ctx, org, u.ID)
	if err != nil {
		return nil, err
	}
	for _, s := range slots {
		m.Slots = append(m.Slots, sealedexport.Slot{ID: s.SlotID, Kind: s.Kind, Wrapped: s.Wrapped, PublicKey: s.PublicKey,
			AccountWrap: s.AccountWrap, AccountKeyVersion: s.AccountKeyVersion, AccountWrapRecord: s.AccountWrapRecord})
	}
	prev, err := st.E2EEExport().ListAccountPreviousKeys(ctx, org, u.ID)
	if err != nil {
		return nil, err
	}
	for _, p := range prev {
		m.PreviousKeys = append(m.PreviousKeys, sealedexport.PreviousKey{KeyVersion: p.KeyVersion, Sealed: p.SealedSeed, Record: p.Record})
	}
	w, err := st.E2EEExport().ListAccountWraps(ctx, org, u.ID, false)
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
