//go:build js && wasm

package main

import (
	"crypto/rand"
	"crypto/sha256"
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

// signPost signs the POST of body for the current session binding.
func (a *unlockedAccount) signPost(dev *contentkey.VerifiedDevice, path, binding string, body []byte) (string, error) {
	return a.signRequest(dev, contentkey.DeviceRequest{Method: "POST", Path: path, Binding: binding, Body: sha256.Sum256(body)})
}

// signRequest signs one request (X-Ky-Device-Proof) of this account, now.
func (a *unlockedAccount) signRequest(dev *contentkey.VerifiedDevice, r contentkey.DeviceRequest) (string, error) {
	var n [16]byte
	if _, err := rand.Read(n[:]); err != nil {
		return "", err
	}
	r.Org, r.Account, r.Device = a.Org, a.Account, webDeviceID
	r.Nonce, r.TS = base64.RawURLEncoding.EncodeToString(n[:]), time.Now().Unix()
	sig, err := dev.DeviceSign.Sign(contentkey.DeviceProofLabel, r.Message())
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(map[string]any{"device_id": webDeviceID, "ts": r.TS, "nonce": r.Nonce, "sig": sig})
	return base64.RawURLEncoding.EncodeToString(raw), err
}

// step is one signed write, sent in order: a later step is only valid once the earlier ones
// are committed. It is a plain map so syscall/js can pass it to the page.
func (a *unlockedAccount) step(dev *contentkey.VerifiedDevice, path, binding string, body map[string]any) (any, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	proof, err := a.signPost(dev, path, binding, raw)
	return map[string]any{"path": path, "body": string(raw), "proof": proof}, err
}

// grantStep is the step that stores a new grant record. It names the record, so the page remembers it as
// the newest it saw once the server has it.
func (a *unlockedAccount) grantStep(dev *contentkey.VerifiedDevice, calendar, binding string, g contentkey.Record) (any, error) {
	s, err := a.step(dev, "/api/e2ee/v1/calendars/"+url.PathEscape(calendar)+"/chains/grant", binding, map[string]any{"record": g.Encode()})
	if err != nil {
		return nil, err
	}
	mark := grantMark(&clientcore.GrantMark{Sequence: g.FieldInt("grant sequence"), Hash: g.Hash()})
	mark["calendar"] = calendar
	s.(map[string]any)["grant"] = mark
	return s, nil
}

// grantMark is what the page keeps of a grant record, and gives back as SeenGrant.
func grantMark(m *clientcore.GrantMark) map[string]any {
	return map[string]any{"sequence": float64(m.Sequence), "hash": base64.StdEncoding.EncodeToString(m.Hash[:])}
}

// shareCalendar signs everything that gives Target the calendar's keys at Role: a first-use pin of
// Target's bundle, the grant, the key change the calendar is due, and the wraps. It refuses a contact under a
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
	w := &pinWriter{a: a, dev: dev, binding: req.Binding, chains: chains}
	if err := w.open(req.Pins); err != nil {
		return nil, err
	}
	// Every other served member must be the identity this account confirmed for it, and the
	// typed address must not already belong to another pinned member.
	if err := clientcore.ConfirmContacts(dir, w.state, a.Account, req.Target); err != nil {
		return nil, err
	}
	if clientcore.AddressTaken(w.state, req.Target, strings.TrimSpace(req.Email)) {
		return map[string]any{"mismatch": true}, nil
	}
	before := len(w.signed)
	if err := w.firstUse(head); err != nil {
		return nil, err
	}
	pinned, state, steps := len(w.signed) > before, w.state, w.steps
	if _, ok := state.Contact(req.Target).SealTo(); !ok {
		h := head.Hash()
		return map[string]any{"blocked": true, "safetyNumber": safety, "head": hex.EncodeToString(h[:])}, nil
	}
	if pinned && len(state.ContactBundles()) > maxContacts {
		return map[string]any{"full": true, "safetyNumber": safety}, nil
	}

	id := req.Calendar.ID
	grantRecs, err := clientcore.ServedGrants(req.Grants, req.Calendar.SeenGrant)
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
	completing := !pinned && held == req.Role
	if held != req.Role {
		g, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: dev, CalendarID: id, Owner: a.Account, Grants: grants, Pins: state,
			TargetKind: "account", TargetID: req.Target, Role: req.Role})
		if err != nil {
			return nil, err
		}
		s, err := a.grantStep(dev, id, req.Binding, g)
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
	opened, err := a.OpenToChange(req.Calendar, dir, grants, chain)
	if err != nil {
		return nil, err
	}
	defer opened.Wipe()
	kw := &keyWrites{a: a, dev: dev, id: id, binding: req.Binding, dir: dir, pins: state, grants: grants, chain: chain,
		row: req.Calendar, opened: opened, keys: opened.Keys()}
	// Nobody gets a key that must be replaced first: a stop that broke off is finished here.
	if err := kw.rotate(false); err != nil {
		return nil, err
	}
	if err := kw.share(req.Target); err != nil {
		return nil, err
	}
	steps = append(steps, kw.steps...)
	// Every result that carries writes passes the same budget.
	if !completing && !withinBudget(len(in[0]), steps) {
		return map[string]any{"full": true, "safetyNumber": safety}, nil
	}
	if len(w.signed) > 0 || len(w.gone) > 0 {
		w.keep() // a new contact's trust holds from now on, before the server has the pin
	}
	return map[string]any{"steps": steps, "safetyNumber": safety}, nil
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

// grantTargets lists the accounts whose public chains the owner's calendar needs: those its grant
// records leave with access, and those who signed one of its key records (in[1]). Somebody whose
// access ended and who signed nothing is not needed, so their later key change closes nothing. The
// IDs are unverified: they only choose which chains to fetch, and every use verifies them.
func grantTargets(in [][]byte) (any, error) {
	var rows, chain [][]byte
	if json.Unmarshal(in[0], &rows) != nil || json.Unmarshal(in[1], &chain) != nil {
		return nil, errInput
	}
	recs, err := clientcore.DecodeOptional(rows, contentkey.TypeGrant)
	if err != nil {
		return nil, err
	}
	keys, err := clientcore.DecodeOptional(chain, contentkey.TypeChain)
	if err != nil {
		return nil, err
	}
	need := map[string]bool{}
	for _, r := range recs {
		if id := string(r.Field("target ID")); string(r.Field("target kind")) == "account" && id != "" {
			need[id] = string(r.Field("action")) == "grant"
		}
	}
	for _, r := range keys {
		for _, sig := range r.Sigs {
			need[sig.Signer.ID] = true
		}
	}
	delete(need, activeAccount.Account)
	ids := []string{}
	for id, ok := range need {
		if ok && id != "" {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return strings.Join(ids, "\n"), nil
}
