// Package openexport opens a sealed `kycalendar export-org` archive on a client with a member's
// recovery code (E2EE spec, Org lifecycle; build plan P8). It does what a client does: recovery
// slot, then account key versions, then calendar key versions, then each part, checking every
// signed record against the archive's own chains. It trusts nothing in the archive that a chain
// does not vouch for.
//
// Client only: it opens slots, wraps and parts, so no server package imports it
// (TestServerForbiddenImports).
package openexport

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calexport"
	ck "github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// ErrNoMember is a recovery code that opens no member of the archive.
var ErrNoMember = errors.New("openexport: this recovery code opens no member of the archive")

// Calendar is one calendar a member's keys opened.
type Calendar struct {
	ID, Name, Description string
	ICS                   []byte
	Items                 int
	// Problems are objects that did not open or merge, by object name, with the reason. A calendar
	// with problems is never reported as whole.
	Problems []string
}

// Result is what one member's recovery code opened.
type Result struct {
	UserID    string
	Calendars []Calendar
	// Unopened are sealed calendars this member's keys do not open, with the reason.
	Unopened []string
}

type manifest struct {
	Format    string   `json:"format"`
	Members   []string `json:"members"`
	Calendars []struct {
		ID     string `json:"id"`
		File   string `json:"file"`
		Sealed bool   `json:"sealed"`
	} `json:"calendars"`
}

func readJSON(root *os.Root, file string, v any) error {
	if !filepath.IsLocal(file) {
		return fmt.Errorf("openexport: %q is outside the archive", file)
	}
	f, err := root.Open(filepath.FromSlash(file))
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > sealedexport.MaxFileBytes {
		return fmt.Errorf("openexport: %s is unreadable or too large", file)
	}
	lr := &io.LimitedReader{R: f, N: sealedexport.MaxFileBytes + 1}
	if err := json.NewDecoder(lr).Decode(v); err != nil {
		return err
	}
	if lr.N == 0 {
		return fmt.Errorf("openexport: %s is unreadable or too large", file)
	}
	return nil
}

func records(raw [][]byte) []ck.Record {
	var out []ck.Record
	for _, b := range raw {
		if r, err := ck.DecodeRecord(b); err == nil {
			out = append(out, r) // a record that does not decode is simply absent from its chain
		}
	}
	return out
}

// Open opens the sealed archive in dir with a recovery code's secret (ck.ParseRecoveryCode). It
// returns one Result per member the code opens, which is one in practice, and ErrNoMember when it
// opens none.
func Open(dir string, secret []byte) ([]Result, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var man manifest
	if err := readJSON(root, sealedexport.ManifestFile, &man); err != nil {
		return nil, err
	}
	if man.Format != sealedexport.Format {
		return nil, fmt.Errorf("openexport: unknown archive format %q", man.Format)
	}
	var d sealedexport.Directory
	if err := readJSON(root, sealedexport.DirectoryFile, &d); err != nil {
		return nil, err
	}
	a := newArchive(d)
	var out []Result
	for _, id := range man.Members {
		var m sealedexport.Member
		if err := readJSON(root, sealedexport.MemberFile(id), &m); err != nil {
			return nil, err
		}
		if m.UserID != id {
			return nil, fmt.Errorf("openexport: member file of %s names %s", id, m.UserID)
		}
		keys := a.accountKeys(&m, secret)
		if len(keys) == 0 {
			continue
		}
		r := Result{UserID: id}
		groups := a.groupKeys(&m, keys)
		for _, c := range man.Calendars {
			if !c.Sealed {
				continue
			}
			var cal sealedexport.Calendar
			if err := readJSON(root, c.File, &cal); err != nil {
				return nil, err
			}
			oc, why, err := a.openCalendar(root, &m, keys, groups, &cal)
			if err != nil {
				return nil, err
			}
			if oc == nil {
				r.Unopened = append(r.Unopened, fmt.Sprintf("%s: %s", cal.ID, why))
				continue
			}
			r.Calendars = append(r.Calendars, *oc)
		}
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil, ErrNoMember
	}
	return out, nil
}

type archive struct {
	org  string
	d    sealedexport.Directory
	dir  ck.Directory
	root *ck.OrgRoot
	// rosters are the verified roster chains, built once.
	rosters map[string]*ck.AuthChain
}

func newArchive(d sealedexport.Directory) *archive {
	a := &archive{org: d.OrgID, d: d, dir: ck.Directory{}, rosters: map[string]*ck.AuthChain{}}
	for id, ac := range d.Accounts {
		bc := ck.VerifyBundles(a.org, id, records(ac.Bundle))
		a.dir[id] = &ck.Account{Bundles: bc, Devices: ck.VerifyDeviceChain(a.org, id, bc.Identities, records(ac.Device))}
	}
	if len(d.OrgRoot) > 0 {
		a.root = ck.VerifyOrgRoot(a.org, a.dir, nil, records(d.OrgRoot))
	}
	for id, g := range d.Groups {
		if len(g.Roster) > 0 {
			a.rosters[id] = ck.VerifyRoster(a.org, id, a.dir, a.root, records(g.Roster))
		}
	}
	return a
}

// accountKeys opens m's recovery slots with secret, then walks the previous-key chain back. It
// returns the account key versions that opened, none when the code is not m's.
func (a *archive) accountKeys(m *sealedexport.Member, secret []byte) map[uint64]*ck.KeyPair {
	acct := a.dir[m.UserID]
	if acct == nil {
		return nil
	}
	sc := ck.VerifySlotChain(a.org, m.UserID, acct.Bundles.Identities, acct.Devices, records(a.d.Accounts[m.UserID].Slot))
	keys := map[uint64]*ck.KeyPair{}
	for _, s := range m.Slots {
		if s.Kind != string(ck.SlotRecovery) {
			continue
		}
		slot, err := ck.OpenSlotV2(a.org, m.UserID, s.ID, ck.SlotRecovery, secret, s.Wrapped)
		if err != nil {
			continue
		}
		aw, err := ck.DecodeRecord(s.AccountWrapRecord)
		if err != nil {
			continue
		}
		d, signed := sc.Slots[s.ID]
		signed = signed && d.Kind == s.Kind && bytes.Equal(d.PublicKey, s.PublicKey)
		k, err := ck.OpenAccountFromSlotV2(a.org, m.UserID, slot, ck.SlotRecovery, s.ID, aw, s.AccountWrap, signed, acct)
		if err != nil {
			continue
		}
		keys[aw.FieldInt("account key version")] = k
	}
	for more := len(keys) > 0; more; {
		more = false
		for _, p := range m.PreviousKeys {
			rec, err := ck.DecodeRecord(p.Record)
			if err != nil || keys[rec.FieldInt("older version")] != nil {
				continue
			}
			newer := keys[rec.FieldInt("newer version")]
			if newer == nil {
				continue
			}
			if k, err := ck.OpenPreviousAccountV2(a.org, m.UserID, newer, rec, p.Sealed, acct); err == nil {
				keys[rec.FieldInt("older version")] = k
				more = true
			}
		}
	}
	return keys
}

// groupKeys opens the group key versions m holds, each checked against the group's key chain.
func (a *archive) groupKeys(m *sealedexport.Member, acctKeys map[uint64]*ck.KeyPair) map[string]map[uint64]*ck.KeyPair {
	out := map[string]map[uint64]*ck.KeyPair{}
	chains := map[string]*ck.KeyChain{}
	for _, w := range m.GroupWraps {
		kc, ok := chains[w.ScopeID]
		if !ok {
			g := a.d.Groups[w.ScopeID]
			kc = ck.VerifyKeyChain(a.org, ck.KeyChainIn{Scope: "group", ID: w.ScopeID, Dir: a.dir, Authority: a.rosters[w.ScopeID]}, records(g.Key))
			chains[w.ScopeID] = kc
		}
		rec, err := ck.DecodeRecord(w.Record)
		if err != nil {
			continue
		}
		k, _, err := ck.OpenGroupKeyV2(a.org, w.ScopeID, kc, a.dir, acctKeys, rec, w.Sealed)
		if err != nil {
			continue
		}
		if out[w.ScopeID] == nil {
			out[w.ScopeID] = map[uint64]*ck.KeyPair{}
		}
		out[w.ScopeID][w.Version] = k
	}
	return out
}

// openCalendar opens cal with m's keys. It returns nil and a reason when no key version opens.
func (a *archive) openCalendar(root *os.Root, m *sealedexport.Member, acctKeys map[uint64]*ck.KeyPair, groups map[string]map[uint64]*ck.KeyPair, cal *sealedexport.Calendar) (*Calendar, string, error) {
	owner := ""
	if cal.OwnerKind == "user" {
		owner = cal.OwnerID
	}
	grants := ck.VerifyGrants(a.org, ck.Grants{Calendar: cal.ID, Owner: owner, Dir: a.dir, Root: a.root, Rosters: a.rosters}, records(cal.Grant))
	kc := ck.VerifyKeyChain(a.org, ck.KeyChainIn{Scope: "calendar", ID: cal.ID, Owner: owner, Dir: a.dir, Authority: grants, Rosters: a.rosters}, records(cal.Key))
	if len(kc.Heads) == 0 {
		return nil, "its key chain does not verify", nil
	}
	keys := map[uint64]*ck.CalendarKey{}
	for _, w := range m.CalendarWraps {
		if rec, err := ck.DecodeRecord(w.Record); err == nil && w.ScopeID == cal.ID {
			if k, _, err := ck.OpenCalendarKeyDirectV2(a.org, cal.ID, kc, a.dir, acctKeys, rec, w.Sealed); err == nil {
				keys[w.Version] = k
			}
		}
	}
	for _, w := range m.ViaGroupWraps {
		if rec, err := ck.DecodeRecord(w.Record); err == nil && w.ScopeID == cal.ID {
			if k, _, err := ck.OpenCalendarKeyViaGroupV2(a.org, cal.ID, kc, groups[w.Holder], a.dir, rec, w.Sealed); err == nil && keys[w.Version] == nil {
				keys[w.Version] = k
			}
		}
	}
	if len(keys) == 0 {
		return nil, "this member holds no key that opens it", nil
	}
	out := &Calendar{ID: cal.ID}
	var err error
	if len(cal.SealedMetadata) > 0 {
		v, ok := ck.CalendarMetaVersion(cal.SealedMetadata)
		if !ok || keys[v] == nil {
			out.Problems = append(out.Problems, "name and description: the key version that seals them is not held")
		} else if out.Name, out.Description, err = keys[v].OpenCalendarMeta(a.org, cal.SealedMetadata); err != nil {
			out.Problems = append(out.Problems, "name and description: do not open")
		}
	}
	workers := map[string][]byte{}
	for _, w := range cal.Workers {
		workers[w.ID] = w.Wrapped
	}
	var bodies []*store.CalendarObject
	var objProblems []string
	seenNames := map[string]bool{}
	seenUIDs := map[string]bool{}
	process := func(objs []sealedexport.Object) error {
		for _, o := range objs {
			if o.Name == "" || o.UID == "" {
				return fmt.Errorf("openexport: object in calendar %s is missing name or UID", cal.ID)
			}
			if seenNames[o.Name] {
				return fmt.Errorf("openexport: duplicate object name %q in calendar %s", o.Name, cal.ID)
			}
			if seenUIDs[o.UID] {
				return fmt.Errorf("openexport: duplicate object UID %q in calendar %s", o.UID, cal.ID)
			}
			seenNames[o.Name] = true
			seenUIDs[o.UID] = true
			body, err := a.openObject(cal.ID, kc, keys, workers, &o)
			if err != nil {
				objProblems = append(objProblems, fmt.Sprintf("%s: %v", o.Name, err))
				continue
			}
			bodies = append(bodies, &store.CalendarObject{Name: o.Name, Data: body})
		}
		return nil
	}
	if err := process(cal.Objects); err != nil {
		return nil, "", err
	}
	seenParts := map[string]bool{}
	for _, pf := range cal.ObjectFiles {
		clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(pf)))
		if !filepath.IsLocal(pf) || strings.Contains(pf, "\\") || !strings.HasPrefix(clean, sealedexport.CalendarsDir+"/") {
			return nil, "", fmt.Errorf("openexport: object chunk %q is outside %s", pf, sealedexport.CalendarsDir)
		}
		if seenParts[clean] {
			return nil, "", fmt.Errorf("openexport: duplicate object chunk %q", pf)
		}
		seenParts[clean] = true
		var chunk sealedexport.ObjectChunk
		if err := readJSON(root, pf, &chunk); err != nil {
			return nil, "", err
		}
		if err := process(chunk.Objects); err != nil {
			return nil, "", err
		}
	}
	sort.Slice(bodies, func(i, j int) bool { return bodies[i].Name < bodies[j].Name })
	sort.Strings(objProblems)
	out.Problems = append(out.Problems, objProblems...)
	ics, items, unmerged, err := calexport.MergeICS(bodies)
	if err != nil {
		out.Problems = append(out.Problems, "merge: "+err.Error())
	}
	for _, u := range unmerged {
		out.Problems = append(out.Problems, u.Name+": could not be merged into the calendar file")
	}
	out.ICS, out.Items = ics, items
	return out, "", nil
}

var (
	errNoKey     = errors.New("no key version this member holds opens it")
	errInboxPart = errors.New("inbox-key part cannot be opened from a calendar archive (invitations live in scheduling_inbox until folded under a calendar key)")
)

// openObject is the object a reader is shown: its skeleton with the opened parts merged in (EE4).
func (a *archive) openObject(calID string, kc *ck.KeyChain, keys map[uint64]*ck.CalendarKey, workers map[string][]byte, o *sealedexport.Object) ([]byte, error) {
	if len(o.Sealed) == 0 {
		if err := skeleton.ValidateV2(o.Skeleton); err != nil {
			return nil, fmt.Errorf("invalid skeleton: %w", err)
		}
		uid, err := objectUID(o.Skeleton)
		if err != nil {
			return nil, err
		}
		if uid != o.UID {
			return nil, fmt.Errorf("opened UID %q does not match declared UID %q", uid, o.UID)
		}
		return o.Skeleton, nil // a skeleton-only write holds nothing sealed
	}
	parts, err := ck.DecodePartsV2(o.Sealed)
	if err != nil {
		return nil, err
	}
	var layers []skeleton.LayerV2
	for _, p := range parts {
		if p.Ref == ck.RefInbox {
			// Delivered invitations sit in scheduling_inbox until clients fold them under a
			// calendar key (RefCalendar); calendar_objects carries neither the envelope record
			// needed for OpenEnvelope's AAD nor wrapped inbox private keys in the server schema.
			return nil, errInboxPart
		}
		key := keys[p.KeyVersion]
		if key == nil {
			return nil, errNoKey
		}
		pt, err := key.OpenV2(a.org, p, o.UID, func(id string) ([]byte, error) {
			if w, ok := workers[id]; ok {
				return w, nil
			}
			return nil, ck.ErrOpen
		})
		if err != nil {
			return nil, ck.ErrOpen
		}
		src := skeleton.Holder
		if p.Kind == ck.PartBase {
			src = "" // a trusted base keeps its own trust map
		}
		if kc.PartUntrusted(p, 0, 0) {
			// No holder vouches for it: its provenance label, or "mail" when it claims "client".
			src = skeleton.Source("mail")
			if p.Provenance != "client" {
				src = skeleton.Source(p.Provenance)
			}
		}
		layers = append(layers, skeleton.LayerV2{Layer: skeleton.Layer{Base: p.Kind == ck.PartBase, KeepAlarms: p.KeepAlarms, Seq: p.Seq, Plaintext: pt}, Source: src})
	}
	m, err := skeleton.MergeV2(o.Skeleton, layers, nil)
	if err != nil {
		return nil, err
	}
	uid, err := objectUID(m.ICal)
	if err != nil {
		return nil, err
	}
	if uid != o.UID {
		return nil, fmt.Errorf("opened UID %q does not match declared UID %q", uid, o.UID)
	}
	return m.ICal, nil
}

// objectUID returns the single UID carried by all non-VTIMEZONE components of data.
func objectUID(data []byte) (string, error) {
	cal, err := ical.NewDecoder(bytes.NewReader(data)).Decode()
	if err != nil {
		return "", fmt.Errorf("invalid iCalendar: %w", err)
	}
	uid := ""
	for _, c := range cal.Children {
		if c.Name == ical.CompTimezone {
			continue
		}
		p := c.Props.Get(ical.PropUID)
		if p == nil || p.Value == "" {
			return "", errors.New("component missing UID")
		}
		if uid != "" && p.Value != uid {
			return "", fmt.Errorf("mixed component UIDs %q and %q", uid, p.Value)
		}
		uid = p.Value
	}
	if uid == "" {
		return "", errors.New("object has no component UID")
	}
	return uid, nil
}
