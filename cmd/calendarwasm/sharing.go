//go:build js && wasm

package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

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

func (a *unlockedAccount) device() (*contentkey.VerifiedDevice, error) {
	account, err := contentkey.KeyPairFromSeed(a.AccountSeed)
	if err != nil {
		return nil, err
	}
	signer, err := hybridsig.FromSeeds(a.signerSeeds[:32], a.signerSeeds[32:])
	if err != nil {
		return nil, err
	}
	return &contentkey.VerifiedDevice{Org: a.Org, Account: a.Account, AccountVer: a.AccountVersion, AccountKey: account,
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
	sig, err := dev.DeviceSign.Sign(contentkey.DeviceProofLabel, contentkey.DeviceProofMessage(a.Org, a.Account, webDeviceID, method, path, binding, ts, nonce))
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
	if a.Account == "" || json.Unmarshal(in[0], &req) != nil || req.Target == "" || req.Target == a.Account ||
		(req.Role != "reader" && req.Role != "editor") || req.Calendar.ID == "" {
		return nil, errInput
	}
	if b, err := hex.DecodeString(req.Binding); err != nil || len(b) != 32 {
		return nil, errInput
	}
	dir, chains := a.Contacts(req.Contacts)
	target := dir[req.Target]
	if target == nil {
		return nil, errInput
	}
	head, _ := target.Bundles.Head()
	if email, theirs := strings.TrimSpace(req.Email), string(head.Field("email")); email == "" || !clientcore.PlainAddress(theirs) || !strings.EqualFold(theirs, email) {
		return map[string]any{"mismatch": true}, nil
	}
	number, err := contentkey.IdentitySafetyNumber(a.Org, req.Target, head.FieldInt("identity key version"), head.Field("identity public key"))
	if err != nil {
		return nil, err
	}
	groups := number.Groups()
	safety := strings.Join(groups[:], " ")
	dev, err := a.device()
	if err != nil {
		return nil, err
	}
	pins, err := a.NewPinStore(req.Pins)
	if err != nil {
		return nil, err
	}
	state, parents, seq, err := a.FoldPins(pins, chains)
	if err != nil {
		return nil, err
	}
	a.Remember(pins)
	// Every other served member must be the identity this account confirmed for it, and the
	// typed address must not already belong to another pinned member.
	if err := clientcore.ConfirmContacts(dir, state, a.Account, req.Target); err != nil {
		return nil, err
	}
	if clientcore.AddressTaken(state, req.Target, strings.TrimSpace(req.Email)) {
		return map[string]any{"mismatch": true}, nil
	}
	steps := []any{}
	for _, row := range pins.Resend {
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
			"record": pinned.Record.Encode(), "sealed": pinned.Sealed, "account_key_version": a.AccountVersion})
		if err != nil {
			return nil, err
		}
		steps = append(steps, s)
		pins.Records = append(pins.Records, pinned.Record)
		pins.Sealed[pinned.Record.Hash()] = pinned.Sealed
		if state, _, _, err = a.FoldPins(pins, chains); err != nil {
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
	grantRecs, err := clientcore.DecodeOptional(req.Grants, contentkey.TypeGrant)
	if err != nil {
		return nil, err
	}
	grants := contentkey.VerifyGrants(a.Org, contentkey.Grants{Calendar: id, Owner: a.Account, Dir: dir}, grantRecs)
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
		g, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: dev, CalendarID: id, Owner: a.Account, Grants: grants, Pins: state,
			TargetKind: "account", TargetID: req.Target, Role: req.Role})
		if err != nil {
			return nil, err
		}
		s, err := a.step(dev, base+"grant", req.Binding, map[string]any{"record": g.Encode()})
		if err != nil {
			return nil, err
		}
		steps = append(steps, s)
		grants = contentkey.VerifyGrants(a.Org, contentkey.Grants{Calendar: id, Owner: a.Account, Dir: dir}, append(grantRecs, g))
		if len(grants.Refused) != 0 {
			return nil, errInput
		}
	}
	chain, err := a.VerifyCalendarChain(a.Account, req.Calendar, dir, grants)
	if err != nil {
		return nil, err
	}
	keys, _, err := a.OpenCalendarKeys(req.Calendar, dir, chain)
	if err != nil {
		return nil, err
	}
	defer keys.Wipe()
	key := keys[clientcore.HeadVersion(chain)]
	// Nobody gets a key that must be replaced first.
	if a.Due(chain, dir, state, grants) {
		return nil, errInput
	}
	shared, err := contentkey.CalendarSharedWith(a.Account, grants, chain, nil, nil, state, a.Account)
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
			if a.PendingPins == nil {
				a.PendingPins = map[[32]byte]pinSnapshot{}
			}
			a.PendingPins[h] = pinSnapshot{Record: pinned.Record.Encode(), Sealed: pinned.Sealed, AccountKeyVersion: a.AccountVersion}
			a.SeenPins[h] = true
			a.SetPins(state)
		}
		return map[string]any{"steps": steps, "safetyNumber": safety}, nil
	}
	if slices.ContainsFunc(shared, func(e contentkey.SharedWithEntry) bool {
		return e.Kind == "account" && e.ID == req.Target && !e.Pending
	}) {
		return done()
	}
	version := uint64(key.Version())
	plan, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{Dev: dev, CalendarID: id, Owner: a.Account, Chain: chain, Grants: grants,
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

func loadPins(in [][]byte) (any, error) {
	var rows []pinSnapshot
	if activeAccount.Account == "" || json.Unmarshal(in[0], &rows) != nil {
		return nil, errInput
	}
	return true, activeAccount.LoadPins(rows)
}

// chainOwner names the account a served calendar chain starts with, unverified: it only chooses
// whose public chains to fetch.
func chainOwner(in [][]byte) (any, error) {
	var rows [][]byte
	if json.Unmarshal(in[0], &rows) != nil {
		return nil, errInput
	}
	return clientcore.ChainOwner(rows)
}

// grantTargets lists the accounts a calendar's grant records name. The IDs are unverified:
// they only choose which public chains to fetch, and shareCalendar verifies everything.
func grantTargets(in [][]byte) (any, error) {
	var rows [][]byte
	if json.Unmarshal(in[0], &rows) != nil {
		return nil, errInput
	}
	recs, err := clientcore.DecodeOptional(rows, contentkey.TypeGrant)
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
