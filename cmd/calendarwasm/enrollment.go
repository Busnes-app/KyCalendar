//go:build js && wasm

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strings"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

const webDeviceID = "web-keyring"

type enrollmentContext struct {
	Org, Account, Email, Subject, Code, PK string
	CalendarID, TaskListID                 string
}

// The keyring/1 plaintext is version 2, four independent 32-byte seeds (slot X-Wing, device
// X-Wing, device ML-DSA, device Ed25519) and the 32-byte fingerprint of the enrollment identity.
// The suite keyring authenticates all of it, so the server can't swap the account's identity:
// unlock opens nothing unless the verified bundle head has this identity.
const payloadLen = 1 + 4*32 + 32

func browserKeys(payload []byte) (*contentkey.KeyPair, *contentkey.KeyPair, *hybridsig.PrivateKey, error) {
	if len(payload) != payloadLen || payload[0] != 2 {
		return nil, nil, nil, errInput
	}
	slot, err := contentkey.KeyPairFromSeed(payload[1:33])
	if err != nil {
		return nil, nil, nil, err
	}
	dev, err := contentkey.KeyPairFromSeed(payload[33:65])
	if err != nil {
		return nil, nil, nil, err
	}
	signer, err := hybridsig.FromSeeds(payload[65:97], payload[97:129])
	return slot, dev, signer, err
}

func pinnedIdentity(payload []byte) []byte { return payload[129:payloadLen] }

// identityFingerprint binds an identity key to its version.
func identityFingerprint(version uint64, public []byte) []byte {
	h := sha256.Sum256(contentkey.IdentityTuple(version, public))
	return h[:]
}

// enrollmentIdentity is the fingerprint of the enrollment identity (always version 1), which the
// page puts into the keyring payload before sealing it.
func enrollmentIdentity(in [][]byte) (any, error) {
	if len(in[0]) != 64 {
		return nil, errInput
	}
	identity, err := hybridsig.FromSeeds(in[0][:32], in[0][32:])
	if err != nil {
		return nil, err
	}
	return copyOut(identityFingerprint(1, identity.Public().Bytes())), nil
}

func enrollmentRequest(in [][]byte) (any, error) {
	var ctx enrollmentContext
	if json.Unmarshal(in[0], &ctx) != nil || len(in[2]) != 64 {
		return nil, errInput
	}
	slot, device, signer, err := browserKeys(in[1])
	if err != nil {
		return nil, err
	}
	identity, err := hybridsig.FromSeeds(in[2][:32], in[2][32:])
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(pinnedIdentity(in[1]), identityFingerprint(1, identity.Public().Bytes())) {
		return nil, errInput
	}
	batch, err := contentkey.BuildWebEnrollment(contentkey.WebEnrollmentInput{
		Org: ctx.Org, Account: ctx.Account, Email: ctx.Email, CalendarID: ctx.CalendarID, TaskListID: ctx.TaskListID,
		Device:     contentkey.Device{ID: webDeviceID, Kind: contentkey.ClientWebKeyring, XWing: device.PublicKey(), Signing: signer.Public().Bytes()},
		SlotPublic: slot.PublicKey(), Wrapped: in[3],
	}, identity)
	if err != nil {
		return nil, err
	}
	proof, err := batch.SignCommitment(identity, in[4], ctx.Org, ctx.Subject, ctx.Code, ctx.PK)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(struct {
		Batch *contentkey.WebEnrollment `json:"batch"`
		contentkey.EnrollmentCommitment
	}{batch, proof})
	if err != nil {
		return nil, err
	}
	return copyOut(body), nil
}

type accountSnapshot struct {
	Org, Account                              string
	Bundles, Devices, Slots                   [][]byte
	Pins                                      []pinSnapshot
	AccountWrapRecord, AccountWrap, InboxWrap []byte
}

type pinSnapshot struct {
	Record, Sealed    []byte
	AccountKeyVersion uint64 `json:"account_key_version"`
}

// Resolve the personal default only from the signed and decrypted account pin chain.
// External contact and org evidence needs its own verified directory before use.
func pinnedDefault(org, account string, owner *contentkey.Account, key *contentkey.KeyPair, version uint64, rows []pinSnapshot) (string, error) {
	if len(rows) == 0 {
		return "", errInput
	}
	records := make([]contentkey.Record, 0, len(rows))
	sealed := make(map[[32]byte][]byte, len(rows))
	parents := make(map[[32]byte]bool)
	for _, row := range rows {
		r, err := contentkey.DecodeRecord(row.Record)
		if err != nil || r.Type != contentkey.TypePins || row.AccountKeyVersion != version {
			return "", errInput
		}
		h := r.Hash()
		if _, exists := sealed[h]; exists {
			return "", errInput
		}
		records = append(records, r)
		sealed[h] = row.Sealed
		for _, previous := range r.PreviousHashes() {
			parents[previous] = true
		}
	}
	states, refused := contentkey.VerifyPinChain(org, account, owner, records, func(r contentkey.Record) (*contentkey.PinPayload, error) {
		return contentkey.OpenPins(r, key, version, sealed[r.Hash()])
	}, nil)
	if len(refused) != 0 || len(states) != len(records) {
		return "", errInput
	}
	var heads []*contentkey.PinState
	for hash, state := range states {
		if !parents[hash] {
			heads = append(heads, state)
		}
	}
	if len(heads) == 0 {
		return "", errInput
	}
	id, _ := contentkey.JoinPins(nil, heads...).DefaultCalendar(account)
	return id, nil
}

// Only the seeds needed after unlock survive the Wasm call. Wiping the session
// clears these buffers synchronously. Expanded keys are local to an operation.
type unlockedAccount struct {
	directory                           contentkey.Directory
	accountVersion                      uint64
	org, account                        string
	accountSeed, inboxSeed, signerSeeds []byte
	// collectionKeys caches a verified collection key by the hash of the exact snapshot it was
	// verified from, so a page of items checks the sharing chains once. Unlock and wipe reset it.
	collectionKeys map[[32]byte]*contentkey.CalendarKey
	// pins is the account's folded pin store: the identities it confirmed for its contacts.
	// A served contact chain counts only if it matches (confirmContacts).
	pins *contentkey.PinState
	// seenPins are the pin records verified this session. A later history must contain them all:
	// the server can't roll the store back to before a member was confirmed.
	seenPins map[[32]byte]bool
	// pendingPins are pin records this session signed for a share. Their trust holds at once; a
	// history the server serves without them gets them folded back in, and a share re-sends them.
	pendingPins map[[32]byte]pinSnapshot
}

var activeAccount unlockedAccount

func wipeAccount() {
	clear(activeAccount.accountSeed)
	clear(activeAccount.inboxSeed)
	clear(activeAccount.signerSeeds)
	activeAccount = unlockedAccount{}
	clear(importChecked)
}

func decodeChain(rows [][]byte, kind string) ([]contentkey.Record, error) {
	if len(rows) == 0 {
		return nil, errInput
	}
	records := make([]contentkey.Record, len(rows))
	for i, raw := range rows {
		record, err := contentkey.DecodeRecord(raw)
		if err != nil || record.Type != kind {
			return nil, errInput
		}
		records[i] = record
	}
	return records, nil
}

func unlockAccount(in [][]byte) (any, error) {
	wipeAccount()
	var snapshot accountSnapshot
	if err := json.Unmarshal(in[0], &snapshot); err != nil {
		return nil, err
	}
	slot, device, signer, err := browserKeys(in[1])
	if err != nil {
		return nil, err
	}
	b, err := decodeChain(snapshot.Bundles, contentkey.TypeBundle)
	if err != nil {
		return nil, err
	}
	d, err := decodeChain(snapshot.Devices, contentkey.TypeDevice)
	if err != nil {
		return nil, err
	}
	s, err := decodeChain(snapshot.Slots, contentkey.TypeSlot)
	if err != nil {
		return nil, err
	}
	org, account := snapshot.Org, snapshot.Account
	bundles := contentkey.VerifyBundles(org, account, b)
	devices := contentkey.VerifyDeviceChain(org, account, bundles.Identities, d)
	slots := contentkey.VerifySlotChain(org, account, bundles.Identities, devices, s)
	if bundles.KeyChange || len(bundles.Heads) != 1 || len(devices.Heads) != 1 || len(slots.Heads) != 1 ||
		len(bundles.Refused)+len(devices.Refused)+len(slots.Refused) != 0 {
		return nil, errInput
	}
	bundle := bundles.Accepted[bundles.Heads[0]]
	dh, sh := devices.Heads[0], slots.Heads[0]
	descriptor := slots.Slots["keyring"]
	web := devices.Devices[webDeviceID]
	if descriptor.Kind != "keyring" || !bytes.Equal(descriptor.PublicKey, slot.PublicKey()) ||
		web.Kind != contentkey.ClientWebKeyring || !bytes.Equal(web.XWing, device.PublicKey()) || !bytes.Equal(web.Signing, signer.Public().Bytes()) ||
		!bytes.Equal(dh[:], bundle.Field("device chain head hash")) || !bytes.Equal(sh[:], bundle.Field("slot chain head hash")) ||
		!bytes.Equal(pinnedIdentity(in[1]), identityFingerprint(bundle.FieldInt("identity key version"), bundle.Field("identity public key"))) {
		return nil, errInput
	}
	aw, err := contentkey.DecodeRecord(snapshot.AccountWrapRecord)
	if err != nil {
		return nil, err
	}
	ac := &contentkey.Account{Bundles: bundles, Devices: devices}
	opened, err := contentkey.OpenAccountFromSlotV2(org, account, slot, contentkey.SlotKeyring, "keyring", aw, snapshot.AccountWrap, true, ac)
	if err != nil {
		return nil, err
	}
	inbox, err := contentkey.OpenInboxKeyV2(org, account, bundle.FieldInt("inbox key version"), bundle.FieldInt("account key version"), opened, snapshot.InboxWrap, ac)
	if err != nil {
		return nil, err
	}
	number, err := contentkey.IdentitySafetyNumber(org, account, bundle.FieldInt("identity key version"), bundle.Field("identity public key"))
	if err != nil {
		return nil, err
	}
	defaultID, err := pinnedDefault(org, account, ac, opened, bundle.FieldInt("account key version"), snapshot.Pins)
	if err != nil {
		return nil, err
	}
	groups := number.Groups()
	activeAccount = unlockedAccount{org: org, account: account, accountSeed: opened.Seed(), inboxSeed: inbox.Seed(),
		signerSeeds: bytes.Clone(in[1][65:129]), directory: contentkey.Directory{account: ac}, accountVersion: bundle.FieldInt("account key version")}
	if err := activeAccount.loadPins(snapshot.Pins); err != nil {
		wipeAccount()
		return nil, err
	}
	return map[string]any{"safetyNumber": strings.Join(groups[:], " "), "defaultCalendarID": defaultID}, nil
}

type personalSnapshot struct {
	ID                                string
	Chain                             [][]byte
	WrapRecord, WrappedSeed, Metadata []byte
	// Grants and Contacts are present once the calendar is shared: the chain's holders and
	// signers are verified against them.
	Grants   [][]byte
	Contacts map[string]contactChains
}

func (row personalSnapshot) key() (*contentkey.CalendarKey, error) {
	a := &activeAccount
	if a.account == "" {
		return nil, errInput
	}
	dir, _ := a.contacts(row.Contacts)
	if err := confirmContacts(dir, a.pins, a.account, ""); err != nil {
		return nil, err
	}
	recs, err := decodeOptional(row.Grants, contentkey.TypeGrant)
	if err != nil {
		return nil, err
	}
	var grants *contentkey.AuthChain
	if len(recs) > 0 {
		if grants = contentkey.VerifyGrants(a.org, contentkey.Grants{Calendar: row.ID, Owner: a.account, Dir: dir}, recs); len(grants.Refused) != 0 {
			return nil, errInput
		}
	}
	key, _, err := row.open(a, dir, grants)
	return key, err
}

// open verifies the owner's calendar chain and opens its newest key from the account wrap.
func (row personalSnapshot) open(a *unlockedAccount, dir contentkey.Directory, grants *contentkey.AuthChain) (*contentkey.CalendarKey, *contentkey.KeyChain, error) {
	if a.account == "" || row.ID == "" {
		return nil, nil, errInput
	}
	records, err := decodeChain(row.Chain, contentkey.TypeChain)
	if err != nil {
		return nil, nil, err
	}
	owner, org := a.account, a.org
	chain := contentkey.VerifyKeyChain(org, contentkey.KeyChainIn{Scope: "calendar", ID: row.ID, Owner: owner, Dir: dir, Authority: grants}, records)
	if len(chain.Heads) != 1 || len(chain.Refused) != 0 {
		return nil, nil, errInput
	}
	wrap, err := contentkey.DecodeRecord(row.WrapRecord)
	if err != nil || wrap.Type != contentkey.TypeWrap || string(wrap.Field("target ID")) != owner {
		return nil, nil, errInput
	}
	account, err := contentkey.KeyPairFromSeed(a.accountSeed)
	if err != nil {
		return nil, nil, err
	}
	calendar, untrusted, err := contentkey.OpenCalendarKeyDirectV2(org, row.ID, chain, dir, map[uint64]*contentkey.KeyPair{a.accountVersion: account}, wrap, row.WrappedSeed)
	if err != nil || untrusted || chain.Due || chain.Accepted[chain.Heads[0]].FieldInt("version") != uint64(calendar.Version()) {
		return nil, nil, errInput
	}
	return calendar, chain, nil
}

func personalMetadata(in [][]byte) (any, error) {
	var row personalSnapshot
	if json.Unmarshal(in[0], &row) != nil {
		return nil, errInput
	}
	key, err := row.key()
	if err != nil {
		return nil, err
	}
	name, _, err := key.OpenCalendarMeta(activeAccount.org, row.Metadata)
	return name, err
}
