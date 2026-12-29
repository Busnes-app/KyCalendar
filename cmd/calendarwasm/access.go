//go:build js && wasm

package main

import (
	"encoding/hex"
	"encoding/json"
	"net/url"
	"slices"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// maxWrapsPerShare keeps one share under the server's 2 MiB body: a wrap with its signed record
// is under 10 KiB of JSON.
const maxWrapsPerShare = 100

// keyWrites plans signed records on one of the account's own calendar chains, each on top of the
// ones before it.
type keyWrites struct {
	a           *unlockedAccount
	dev         *contentkey.VerifiedDevice
	id, binding string
	dir         contentkey.Directory
	pins        *contentkey.PinState
	grants      *contentkey.AuthChain
	chain       *contentkey.KeyChain
	row         personalSnapshot        // the served calendar, its chain growing with each record
	opened      *clientcore.Collection  // nil while this account can't open it
	keys        clientcore.CalendarKeys // what others may be given of opened's keys; nil for nothing
	name        string                  // the calendar's name as the owner just confirmed it, "" for none
	steps       []any
}

// add signs plan's upload, with the calendar's name under the key it brings, and continues from it.
func (w *keyWrites) add(plan *contentkey.ChainPlan, name []byte) error {
	wraps := make([]map[string]any, 0, len(plan.Wraps))
	for _, sw := range plan.Wraps {
		if sw.TargetKind != "account" {
			return errInput
		}
		wraps = append(wraps, map[string]any{"calendar_id": w.id, "version": sw.Version, "user_id": sw.TargetID,
			"wrapped_seed": sw.Ciphertext, "wrap_record": sw.Record.Encode()})
	}
	body := map[string]any{"record": plan.Record.Encode(), "calendar_wraps": wraps}
	if plan.CalendarKey != nil {
		body["calendar_key"] = map[string]any{"version": plan.CalendarKey.Version(), "public_key": plan.CalendarKey.PublicKey()}
	}
	if len(name) > 0 {
		body["sealed_metadata"] = name
	}
	s, err := w.a.step(w.dev, "/api/e2ee/v1/calendars/"+url.PathEscape(w.id)+"/chains/calendar", w.binding, body)
	if err != nil {
		return err
	}
	w.steps = append(w.steps, s)
	w.row.Chain = append(slices.Clone(w.row.Chain), plan.Record.Encode())
	w.chain, err = w.a.VerifyCalendarChain(w.a.Account, w.row, w.dir, w.grants)
	return err
}

// rotate makes a new key for exactly the people the owner's grants still name, when the newest
// one is due or force says so. Somebody whose changed key isn't confirmed is listed without it. A name
// under a replaced key doesn't count, so one goes along: by itself only while nobody else ever held a
// key, else the one the owner just confirmed. Without either the calendar waits for a new name.
func (w *keyWrites) rotate(force bool) error {
	if !force && !w.a.Due(w.chain, w.dir, w.pins, w.grants) {
		return nil
	}
	if len(w.grants.GrantTargets("group")) != 0 {
		return errInput // this browser holds no group keys: the group would be left without the new one
	}
	plan, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{Dev: w.dev, CalendarID: w.id, Owner: w.a.Account,
		Chain: w.chain, Grants: w.grants, Dir: w.dir, Pins: w.pins})
	if err != nil {
		return err
	}
	var name []byte
	if w.opened != nil {
		name, err = w.opened.Under(plan.CalendarKey)
	}
	if err == nil && name == nil && nameable(w.name) {
		name, err = plan.CalendarKey.SealCalendarMeta(w.a.Org, w.name, "")
	}
	if err != nil {
		plan.CalendarKey.Wipe()
		return err
	}
	if w.keys != nil {
		w.keys[uint64(plan.CalendarKey.Version())] = plan.CalendarKey
	} else {
		defer plan.CalendarKey.Wipe()
	}
	return w.add(plan, name)
}

// share gives target every version it lacks and this account holds, the newest first.
func (w *keyWrites) share(target string) error {
	if w.dir[target] == nil {
		return nil
	}
	lacks := w.keys.Lacking(w.chain, target, w.dir)
	// ponytail: more than maxWrapsPerShare missing versions take another share to finish.
	lacks = lacks[max(0, len(lacks)-maxWrapsPerShare):]
	if len(lacks) == 0 {
		return nil
	}
	plan, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{Dev: w.dev, CalendarID: w.id, Owner: w.a.Account, Chain: w.chain, Grants: w.grants,
		Dir: w.dir, Pins: w.pins, HeldKeys: w.keys, AccountTargets: map[string][]uint64{target: lacks}})
	if err != nil || plan == nil {
		return err
	}
	return w.add(plan, nil)
}

type accessRequest struct {
	Binding  string
	Calendar personalSnapshot
	Grants   [][]byte
	Pins     []pinSnapshot
	Contacts map[string]contactChains
	// Target's access ends (Role "") or goes down to Role. With no Target the calendar only gets
	// the key change it is due, which a stop that was interrupted left behind.
	Target, Role string
	// Rotate asks for the key change even if the signed records don't: the server refuses writes
	// until it sees one.
	Rotate bool
	// Name is the calendar's name as the page showed it when the owner agreed to keep it, "" when nobody
	// was asked. One that can't be a name counts as none: it must not keep the key from being replaced.
	Name string
}

// changeAccess signs what ends or lowers a member's access to one of the account's own calendars:
// the owner's signed record first, which closes the calendar to them at once, then a new key for
// those who stay. It works while a member's key change keeps the calendar closed here, since that
// may be why the owner stops: a new key doesn't rest on what the unconfirmed member signed.
func changeAccess(in [][]byte) (any, error) {
	a := &activeAccount
	var req accessRequest
	if a.Account == "" || json.Unmarshal(in[0], &req) != nil || req.Calendar.ID == "" || req.Target == a.Account ||
		(req.Role != "" && req.Role != "reader") || (req.Target == "" && req.Role != "") {
		return nil, errInput
	}
	if b, err := hex.DecodeString(req.Binding); err != nil || len(b) != 32 {
		return nil, errInput
	}
	dir, chains := a.Contacts(req.Contacts)
	dev, err := a.device()
	if err != nil {
		return nil, err
	}
	// Only what the pins say is needed here: this session's own unsaved ones stay with it.
	p := &pinWriter{a: a, dev: dev, binding: req.Binding, chains: chains}
	if err := p.open(req.Pins); err != nil {
		return nil, err
	}
	state := p.state
	id := req.Calendar.ID
	grantRecs, err := clientcore.DecodeOptional(req.Grants, contentkey.TypeGrant)
	if err != nil {
		return nil, err
	}
	verify := func(recs []contentkey.Record) (*contentkey.AuthChain, *contentkey.KeyChain, error) {
		grants := contentkey.VerifyGrants(a.Org, contentkey.Grants{Calendar: id, Owner: a.Account, Dir: dir}, recs)
		// Refused before anything is signed: rotate can't make the new key for a group.
		if len(grants.Refused) != 0 || len(grants.GrantTargets("group")) != 0 {
			return nil, nil, errInput
		}
		chain, err := a.VerifyCalendarChain(a.Account, req.Calendar, dir, grants)
		return grants, chain, err
	}
	grants, chain, err := verify(grantRecs)
	if err != nil {
		return nil, err
	}
	steps := []any{}
	if held := grants.GrantRole("account", req.Target); req.Target != "" && held != "" && held != req.Role {
		// The record names the key chain as it stands: what the member signed before keeps its place.
		cutoffs := []contentkey.Cutoff{{ChainID: contentkey.ChainID("calendar", id), Head: chain.Heads[0], Current: true}}
		var g contentkey.Record
		if req.Role == "" {
			g, err = contentkey.PlanGrantRevoke(contentkey.GrantRevokeIn{Dev: dev, CalendarID: id, Owner: a.Account, Grants: grants, Pins: state,
				TargetKind: "account", TargetID: req.Target, Cutoffs: cutoffs})
		} else {
			g, err = contentkey.PlanGrant(contentkey.GrantIn{Dev: dev, CalendarID: id, Owner: a.Account, Grants: grants, Pins: state,
				TargetKind: "account", TargetID: req.Target, Role: req.Role, Cutoffs: cutoffs})
		}
		if err != nil {
			return nil, err
		}
		s, err := a.step(dev, "/api/e2ee/v1/calendars/"+url.PathEscape(id)+"/chains/grant", req.Binding, map[string]any{"record": g.Encode()})
		if err != nil {
			return nil, err
		}
		steps = append(steps, s)
		if grants, chain, err = verify(append(slices.Clone(grantRecs), g)); err != nil {
			return nil, err
		}
	}
	w := &keyWrites{a: a, dev: dev, id: id, binding: req.Binding, dir: dir, pins: state, grants: grants, chain: chain, row: req.Calendar, name: req.Name}
	// Older keys go only to people whose identity the user confirmed, and only from keys whose
	// signers it confirmed too.
	confirmed := clientcore.ConfirmContacts(dir, state, a.Account, "") == nil
	if w.opened, err = a.OpenToChange(req.Calendar, dir, grants, chain); err != nil {
		w.opened = nil
	} else {
		defer w.opened.Wipe()
		if confirmed {
			w.keys = w.opened.Keys()
		}
	}
	if err := w.rotate(req.Rotate); err != nil {
		return nil, err
	}
	if w.keys != nil {
		// Somebody who replaced their key got the newest one above, and needs the others again.
		for _, target := range grants.GrantTargets("account") {
			if err := w.share(target); err != nil {
				return nil, err
			}
		}
	}
	return map[string]any{"steps": append(steps, w.steps...)}, nil
}

type membersRequest struct {
	Calendar personalSnapshot
	Grants   [][]byte
	Contacts map[string]contactChains
}

// calendarMembers lists whom the owner's signed grants let into one of the account's own
// calendars, by the address the user accepted for them. It opens no key, so it also answers for a
// calendar a member's key change keeps closed.
func calendarMembers(in [][]byte) (any, error) {
	a := &activeAccount
	var req membersRequest
	if a.Account == "" || json.Unmarshal(in[0], &req) != nil || req.Calendar.ID == "" {
		return nil, errInput
	}
	dir, _ := a.Contacts(req.Contacts)
	recs, err := clientcore.DecodeOptional(req.Grants, contentkey.TypeGrant)
	if err != nil {
		return nil, err
	}
	grants := contentkey.VerifyGrants(a.Org, contentkey.Grants{Calendar: req.Calendar.ID, Owner: a.Account, Dir: dir}, recs)
	if len(grants.Refused) != 0 {
		return nil, errInput
	}
	chain, err := a.VerifyCalendarChain(a.Account, req.Calendar, dir, grants)
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, id := range grants.GrantTargets("account") {
		// Waiting: this member can't read all of it until the owner's next key write.
		waiting := dir[id] == nil || clientcore.LacksKeys(chain, dir, id)
		out = append(out, map[string]any{"account": id, "email": clientcore.PinnedAddress(a.Pins, id), "role": grants.GrantRole("account", id), "waiting": waiting})
	}
	return out, nil
}
