//go:build js && wasm

package main

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// contactChains are another member's public bundle and device chains, as the server served
// them. They are verified here before anything uses them.
type contactChains struct{ Bundles, Devices [][]byte }

type shareRequest struct {
	Binding      string
	Calendar     personalSnapshot
	Grants       [][]byte
	Pins         []pinSnapshot
	Contacts     map[string]contactChains
	Target, Role string
	// Email is the address the owner typed. The lookup only names an account; the share goes
	// ahead only if that account's verified bundle signs the same address.
	Email string
}

// bundleChains is the reader's verified store of contact bundle records for pin proofs.
type bundleChains map[string]map[[32]byte]bool

func (b bundleChains) Verified(chainID []byte, r contentkey.Record) bool {
	return b[string(chainID)][r.Hash()]
}
func (bundleChains) IsAncestor([]byte, [32]byte, [32]byte) bool { return false }

// contacts verifies each served contact chain and returns the directory and pin proof store.
// A contact whose chains don't verify to one head is left out, so nothing seals to it.
func (a *unlockedAccount) contacts(served map[string]contactChains) (contentkey.Directory, bundleChains) {
	dir := contentkey.Directory{a.account: a.directory[a.account]}
	chains := bundleChains{}
	for id, c := range served {
		if id == "" || id == a.account {
			continue
		}
		b, err1 := decodeChain(c.Bundles, contentkey.TypeBundle)
		d, err2 := decodeChain(c.Devices, contentkey.TypeDevice)
		if err1 != nil || err2 != nil {
			continue
		}
		bc := contentkey.VerifyBundles(a.org, id, b)
		dc := contentkey.VerifyDeviceChain(a.org, id, bc.Identities, d)
		if len(bc.Heads) != 1 || len(dc.Heads) != 1 {
			continue
		}
		dir[id] = &contentkey.Account{Bundles: bc, Devices: dc}
		cid := string(contentkey.ChainID("bundle", id))
		chains[cid] = map[[32]byte]bool{}
		for h := range bc.Accepted {
			chains[cid][h] = true
		}
	}
	return dir, chains
}

// pinStore folds the account's pin chain with contact proofs and returns the joined state,
// its heads and the next sequence.
type pinStore struct {
	records []contentkey.Record
	sealed  map[[32]byte][]byte
	resend  []pinSnapshot // this session's signed pins the served history lacks, in sequence order
}

func (p *pinStore) fold(a *unlockedAccount, served bundleChains) (*contentkey.PinState, [][32]byte, uint64, error) {
	key, err := contentkey.KeyPairFromSeed(a.accountSeed)
	if err != nil {
		return nil, nil, 0, err
	}
	// The browser keeps no chain store of its own, so the server could drop a contact's old
	// bundle records and make an earlier pin unprovable, turning a key change into a silent
	// first use. A bundle head this signer pinned was checked when it pinned it: count the
	// evidence of its own records (VerifyPinChain still checks each record's signature).
	chains := bundleChains{}
	for id, hs := range served {
		chains[id] = maps.Clone(hs)
	}
	for _, r := range p.records {
		if len(r.Sigs) != 1 || r.Sigs[0].Signer.Kind != contentkey.SignerDevice || r.Sigs[0].Signer.ID != a.account || r.Sigs[0].Signer.Version != webDeviceID {
			continue
		}
		payload, err := contentkey.OpenPins(r, key, a.accountVersion, p.sealed[r.Hash()])
		if err != nil {
			return nil, nil, 0, err
		}
		for _, e := range payload.Evidence {
			if id, head, ok := e.Head(); ok && head.Type == contentkey.TypeBundle {
				if chains[string(id)] == nil {
					chains[string(id)] = map[[32]byte]bool{}
				}
				chains[string(id)][head.Hash()] = true
			}
		}
	}
	states, refused := contentkey.VerifyPinChain(a.org, a.account, a.directory[a.account], p.records, func(r contentkey.Record) (*contentkey.PinPayload, error) {
		return contentkey.OpenPins(r, key, a.accountVersion, p.sealed[r.Hash()])
	}, chains)
	if len(refused) != 0 || len(states) != len(p.records) {
		return nil, nil, 0, errInput
	}
	parents := map[[32]byte]bool{}
	var seq uint64
	for _, r := range p.records {
		for _, h := range r.PreviousHashes() {
			parents[h] = true
		}
		seq = max(seq, r.FieldInt("pin sequence"))
	}
	var heads [][32]byte
	var joined []*contentkey.PinState
	for _, r := range p.records {
		if h := r.Hash(); !parents[h] {
			heads, joined = append(heads, h), append(joined, states[h])
		}
	}
	return contentkey.JoinPins(chains, joined...), heads, seq + 1, nil
}

func newPinStore(a *unlockedAccount, rows []pinSnapshot) (*pinStore, error) {
	p := &pinStore{sealed: map[[32]byte][]byte{}}
	for _, row := range rows {
		r, err := contentkey.DecodeRecord(row.Record)
		if err != nil || r.Type != contentkey.TypePins || row.AccountKeyVersion != a.accountVersion {
			return nil, errInput
		}
		p.records = append(p.records, r)
		p.sealed[r.Hash()] = row.Sealed
	}
	if len(p.records) == 0 {
		return nil, errInput
	}
	for h := range a.seenPins {
		if _, ok := p.sealed[h]; ok {
			continue
		}
		row, ok := a.pendingPins[h]
		if !ok {
			return nil, errInput // an older history than this session has seen
		}
		// Our own signed pin the server doesn't serve (a lost write, or a rollback): keep its
		// trust, and let a share re-send it.
		r, err := contentkey.DecodeRecord(row.Record)
		if err != nil {
			return nil, errInput
		}
		p.records = append(p.records, r)
		p.sealed[h] = row.Sealed
		p.resend = append(p.resend, row)
	}
	slices.SortFunc(p.resend, func(x, y pinSnapshot) int {
		rx, _ := contentkey.DecodeRecord(x.Record)
		ry, _ := contentkey.DecodeRecord(y.Record)
		return cmp.Compare(rx.FieldInt("pin sequence"), ry.FieldInt("pin sequence"))
	})
	return p, nil
}

// remember marks a verified history as seen.
func (p *pinStore) remember(a *unlockedAccount) {
	if a.seenPins == nil {
		a.seenPins = map[[32]byte]bool{}
	}
	for h := range p.sealed {
		a.seenPins[h] = true
	}
}

func (a *unlockedAccount) device() (*contentkey.VerifiedDevice, error) {
	account, err := contentkey.KeyPairFromSeed(a.accountSeed)
	if err != nil {
		return nil, err
	}
	signer, err := hybridsig.FromSeeds(a.signerSeeds[:32], a.signerSeeds[32:])
	if err != nil {
		return nil, err
	}
	return &contentkey.VerifiedDevice{Org: a.org, Account: a.account, AccountVer: a.accountVersion, AccountKey: account,
		ClientKind: contentkey.ClientWebKeyring, DeviceID: webDeviceID, DeviceSign: signer}, nil
}

// proof signs one POST for the current session binding.
func (a *unlockedAccount) proof(dev *contentkey.VerifiedDevice, path, binding string) (string, error) {
	return a.signRequest(dev, "POST", path, binding)
}

// signRequest signs one request (X-Ky-Device-Proof) for the current session binding.
func (a *unlockedAccount) signRequest(dev *contentkey.VerifiedDevice, method, path, binding string) (string, error) {
	var n [16]byte
	if _, err := rand.Read(n[:]); err != nil {
		return "", err
	}
	nonce, ts := base64.RawURLEncoding.EncodeToString(n[:]), time.Now().Unix()
	sig, err := dev.DeviceSign.Sign(contentkey.DeviceProofLabel, contentkey.DeviceProofMessage(a.org, a.account, webDeviceID, method, path, binding, ts, nonce))
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(map[string]any{"device_id": webDeviceID, "ts": ts, "nonce": nonce, "sig": sig})
	return base64.RawURLEncoding.EncodeToString(raw), err
}

// step is one signed write, sent in order: a later step is only valid once the earlier ones
// are committed. It is a plain map so syscall/js can pass it to the page.
func (a *unlockedAccount) step(dev *contentkey.VerifiedDevice, path, binding string, body map[string]any) (any, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	proof, err := a.proof(dev, path, binding)
	return map[string]any{"path": path, "body": string(raw), "proof": proof}, err
}

// shareCalendar signs everything that gives Target the calendar's current key at Role: a
// first-use pin of Target's bundle, the grant, and the wrap. It refuses a contact under a
// key-change block (Launch trust) and returns that contact's safety number instead.
func shareCalendar(in [][]byte) (any, error) {
	a := &activeAccount
	var req shareRequest
	if a.account == "" || json.Unmarshal(in[0], &req) != nil || req.Target == "" || req.Target == a.account ||
		(req.Role != "reader" && req.Role != "editor") || req.Calendar.ID == "" {
		return nil, errInput
	}
	if b, err := hex.DecodeString(req.Binding); err != nil || len(b) != 32 {
		return nil, errInput
	}
	dir, chains := a.contacts(req.Contacts)
	target := dir[req.Target]
	if target == nil {
		return nil, errInput
	}
	head, _ := target.Bundles.Head()
	if email := strings.TrimSpace(req.Email); email == "" || !strings.EqualFold(string(head.Field("email")), email) {
		return map[string]any{"mismatch": true}, nil
	}
	number, err := contentkey.IdentitySafetyNumber(a.org, req.Target, head.FieldInt("identity key version"), head.Field("identity public key"))
	if err != nil {
		return nil, err
	}
	groups := number.Groups()
	safety := strings.Join(groups[:], " ")
	dev, err := a.device()
	if err != nil {
		return nil, err
	}
	pins, err := newPinStore(a, req.Pins)
	if err != nil {
		return nil, err
	}
	state, parents, seq, err := pins.fold(a, chains)
	if err != nil {
		return nil, err
	}
	pins.remember(a)
	// Every other served member must be the identity this account confirmed for it, and the
	// typed address must not already belong to another pinned member.
	if err := confirmContacts(dir, state, a.account, req.Target); err != nil {
		return nil, err
	}
	for id, bundles := range state.ContactBundles() {
		if id != req.Target && slices.ContainsFunc(bundles, func(b contentkey.Record) bool {
			return strings.EqualFold(string(b.Field("email")), strings.TrimSpace(req.Email))
		}) {
			return map[string]any{"mismatch": true}, nil
		}
	}
	steps := []any{}
	for _, row := range pins.resend {
		s, err := a.step(dev, "/api/e2ee/v1/accounts/me/chains/pins", req.Binding, map[string]any{
			"record": row.Record, "sealed": row.Sealed, "account_key_version": row.AccountKeyVersion})
		if err != nil {
			return nil, err
		}
		steps = append(steps, s)
	}
	pinned, err := contentkey.PlanPinContacts(contentkey.PinContactsIn{Dev: dev, State: state, Parents: parents, Seq: seq, Bundles: []contentkey.Record{head}})
	if err != nil {
		return nil, err
	}
	if pinned != nil {
		s, err := a.step(dev, "/api/e2ee/v1/accounts/me/chains/pins", req.Binding, map[string]any{
			"record": pinned.Record.Encode(), "sealed": pinned.Sealed, "account_key_version": a.accountVersion})
		if err != nil {
			return nil, err
		}
		steps = append(steps, s)
		pins.records = append(pins.records, pinned.Record)
		pins.sealed[pinned.Record.Hash()] = pinned.Sealed
		if state, _, _, err = pins.fold(a, chains); err != nil {
			return nil, err
		}
	}
	if _, ok := state.Contact(req.Target).SealTo(); !ok {
		h := head.Hash()
		return map[string]any{"blocked": true, "safetyNumber": safety, "head": hex.EncodeToString(h[:])}, nil
	}
	if pinned != nil && len(state.ContactBundles()) > maxContacts {
		return map[string]any{"full": true, "safetyNumber": safety}, nil
	}

	id := req.Calendar.ID
	base := "/api/e2ee/v1/calendars/" + url.PathEscape(id) + "/chains/"
	grantRecs, err := decodeOptional(req.Grants, contentkey.TypeGrant)
	if err != nil {
		return nil, err
	}
	grants := contentkey.VerifyGrants(a.org, contentkey.Grants{Calendar: id, Owner: a.account, Dir: dir}, grantRecs)
	if len(grants.Refused) != 0 {
		return nil, errInput
	}
	held := grants.GrantRole("account", req.Target)
	if held == "editor" && req.Role == "reader" {
		return map[string]any{"downgrade": true, "safetyNumber": safety}, nil
	}
	// Finishing a share whose pin and grant are already saved is always allowed: only new
	// pins and grants count against the budget.
	completing := pinned == nil && held == req.Role
	if held != req.Role {
		g, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: dev, CalendarID: id, Owner: a.account, Grants: grants, Pins: state,
			TargetKind: "account", TargetID: req.Target, Role: req.Role})
		if err != nil {
			return nil, err
		}
		s, err := a.step(dev, base+"grant", req.Binding, map[string]any{"record": g.Encode()})
		if err != nil {
			return nil, err
		}
		steps = append(steps, s)
		grants = contentkey.VerifyGrants(a.org, contentkey.Grants{Calendar: id, Owner: a.account, Dir: dir}, append(grantRecs, g))
		if len(grants.Refused) != 0 {
			return nil, errInput
		}
	}
	key, chain, err := req.Calendar.open(a, dir, grants)
	if err != nil {
		return nil, err
	}
	shared, err := contentkey.CalendarSharedWith(a.account, grants, chain, nil, nil, state, a.account)
	if err != nil {
		return nil, err
	}
	// Every result that carries writes passes the same budget.
	done := func() (any, error) {
		if !completing && !withinBudget(len(in[0]), steps) {
			return map[string]any{"full": true, "safetyNumber": safety}, nil
		}
		if pinned != nil {
			// The new contact's trust holds from now on, before the server has the pin.
			h := pinned.Record.Hash()
			if a.pendingPins == nil {
				a.pendingPins = map[[32]byte]pinSnapshot{}
			}
			a.pendingPins[h] = pinSnapshot{Record: pinned.Record.Encode(), Sealed: pinned.Sealed, AccountKeyVersion: a.accountVersion}
			a.seenPins[h] = true
			a.pins, a.collectionKeys = state, nil
		}
		return map[string]any{"steps": steps, "safetyNumber": safety}, nil
	}
	if slices.ContainsFunc(shared, func(e contentkey.SharedWithEntry) bool {
		return e.Kind == "account" && e.ID == req.Target && !e.Pending
	}) {
		return done()
	}
	version := uint64(key.Version())
	plan, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{Dev: dev, CalendarID: id, Owner: a.account, Chain: chain, Grants: grants,
		Dir: dir, Pins: state, HeldKeys: map[uint64]*contentkey.CalendarKey{version: key}, AccountTargets: map[string][]uint64{req.Target: {version}}})
	if err != nil {
		return nil, err
	}
	if plan != nil {
		wraps := make([]map[string]any, 0, len(plan.Wraps))
		for _, w := range plan.Wraps {
			if w.TargetKind != "account" || w.TargetID != req.Target {
				return nil, errInput
			}
			wraps = append(wraps, map[string]any{"calendar_id": id, "version": w.Version, "user_id": w.TargetID,
				"wrapped_seed": w.Ciphertext, "wrap_record": w.Record.Encode()})
		}
		s, err := a.step(dev, base+"calendar", req.Binding, map[string]any{"record": plan.Record.Encode(), "calendar_wraps": wraps})
		if err != nil {
			return nil, err
		}
		steps = append(steps, s)
	}
	return done()
}

// maxContacts bounds the members one account pins. Every operation folds the whole pin
// history in the browser, so its cost grows with each contact (checkpoints lift this later).
const maxContacts = 50

// withinBudget keeps a share from growing the next unlock or share past accountInput: the
// committed writes join the pin history and grant chain the browser sends back. Half the
// input is left for the calendars' own chains.
func withinBudget(request int, steps []any) bool {
	if len(steps) == 0 {
		return true // a repeat writes nothing
	}
	grow := 0
	for _, s := range steps {
		grow += len(s.(map[string]any)["body"].(string))
	}
	return request+2*grow <= accountInput/2
}

func decodeOptional(rows [][]byte, kind string) ([]contentkey.Record, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	return decodeChain(rows, kind)
}

// confirmContacts refuses a served contact whose verified bundle head isn't the identity the
// account pinned for it: the server can't swap a member's identity under a collection.
func confirmContacts(dir contentkey.Directory, pins *contentkey.PinState, account, except string) error {
	for id, ac := range dir {
		if id == account || id == except {
			continue
		}
		head, ok := ac.Bundles.Head()
		if !ok || pins == nil {
			return errInput
		}
		c, ok := pins.Contact(id).SealTo()
		if !ok || c.Version != head.FieldInt("identity key version") || !bytes.Equal(c.Key, head.Field("identity public key")) {
			return errInput
		}
	}
	return nil
}

// loadPins folds the account's pin chain and keeps it for collection loads. Cached keys were
// checked against the previous pins, so they go.
func (a *unlockedAccount) loadPins(rows []pinSnapshot) error {
	store, err := newPinStore(a, rows)
	if err != nil {
		return err
	}
	state, _, _, err := store.fold(a, bundleChains{})
	if err != nil {
		return err
	}
	store.remember(a)
	a.pins, a.collectionKeys = state, nil
	return nil
}

func loadPins(in [][]byte) (any, error) {
	var rows []pinSnapshot
	if activeAccount.account == "" || json.Unmarshal(in[0], &rows) != nil {
		return nil, errInput
	}
	return true, activeAccount.loadPins(rows)
}

// grantTargets lists the accounts a calendar's grant records name. The IDs are unverified:
// they only choose which public chains to fetch, and shareCalendar verifies everything.
func grantTargets(in [][]byte) (any, error) {
	var rows [][]byte
	if json.Unmarshal(in[0], &rows) != nil {
		return nil, errInput
	}
	recs, err := decodeOptional(rows, contentkey.TypeGrant)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, r := range recs {
		if id := string(r.Field("target ID")); string(r.Field("target kind")) == "account" && id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return strings.Join(ids, "\n"), nil
}
