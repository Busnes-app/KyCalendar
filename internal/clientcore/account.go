package clientcore

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

var errInput = errors.New("clientcore: invalid account input")

// MaxAccountInput bounds arguments that carry the account's pin history and its contacts' public
// chains, which grow with every member shared to.
const MaxAccountInput = 32 << 20

// WebDeviceID is the device a hosted account's keyring payload holds the keys of.
const WebDeviceID = "web-keyring"

// The keyring/1 plaintext is version 2, four independent 32-byte seeds (slot X-Wing, device
// X-Wing, device ML-DSA, device Ed25519) and the 32-byte fingerprint of the enrollment identity.
// The suite keyring authenticates all of it, so the server can't swap the account's identity:
// unlock opens nothing unless the verified bundle head has this identity.
const PayloadLen = 1 + 4*32 + 32

// BrowserKeys derives the slot, device and signing keys from a keyring payload.
func BrowserKeys(payload []byte) (*contentkey.KeyPair, *contentkey.KeyPair, *hybridsig.PrivateKey, error) {
	if len(payload) != PayloadLen || payload[0] != 2 {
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

// PinnedIdentity is the enrollment identity fingerprint a keyring payload carries.
func PinnedIdentity(payload []byte) []byte { return payload[129:PayloadLen] }

// IdentityFingerprint binds an identity key to its version.
func IdentityFingerprint(version uint64, public []byte) []byte {
	h := sha256.Sum256(contentkey.IdentityTuple(version, public))
	return h[:]
}

// AccountSnapshot is the account's signed records and wraps as the server serves them (JSON).
// Nothing in it is trusted until Unlock verifies it.
type AccountSnapshot struct {
	Org, Account                              string
	Bundles, Devices, Slots                   [][]byte
	Pins                                      []PinSnapshot
	AccountWrapRecord, AccountWrap, InboxWrap []byte
}

// Resolve the personal default only from the signed and decrypted account pin chain.
// External contact and org evidence needs its own verified directory before use.
func pinnedDefault(org, account string, owner *contentkey.Account, key *contentkey.KeyPair, version uint64, rows []PinSnapshot) (string, error) {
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

// UnlockedAccount is what stays open after Unlock: the account and inbox seeds, the verified directory and
// pins, and the collection keys opened since. It holds no signing seed. Wipe clears its key
// buffers. Expanded keys are local to an operation. It isn't safe for concurrent use.
type UnlockedAccount struct {
	Directory      contentkey.Directory
	AccountVersion uint64
	Org, Account   string
	AccountSeed    []byte
	// InboxSeed opens what other people seal to this account: invitations and answers.
	InboxSeed    []byte
	InboxVersion uint64
	// SafetyNumber is the six groups for the verified bundle identity. DefaultCalendarID is the
	// personal default from the account's signed pins.
	SafetyNumber, DefaultCalendarID string
	// Collections caches a verified collection by the hash of the exact snapshot it was
	// verified from, so a page of items checks the sharing chains once. A key
	// that leaves the cache is wiped (dropCollections), so hold a Collection from ItemInputs for
	// one operation only.
	Collections map[[32]byte]*Collection
	// Pins is the account's folded pin store: the identities it confirmed for its contacts.
	// A served contact chain counts only if it matches (ConfirmContacts).
	Pins *contentkey.PinState
	// SeenPins are the pin records verified this session. A later history must contain them all:
	// the server can't roll the store back to before a member was confirmed.
	SeenPins map[[32]byte]bool
	// PendingPins are pin records this session signed for a share. Their trust holds at once; a
	// history the server serves without them gets them folded back in, and a share re-sends them.
	PendingPins map[[32]byte]PinSnapshot
	// seen is the newest chain of each of the account's own calendars that verified here, its key
	// opened or not. Keep moves the floor's heads to them. Only hashes, and only with ForKeeping.
	seen map[string]chainHashes
	// ForKeeping is for a client that calls Keep, which fails without it. It is set before the first
	// calendar opens. The web never keeps keys, so it remembers nothing for them.
	ForKeeping bool
	// chains are the account's own chains as this unlock verified them; Keep records their heads.
	chains *accountChains
}

// Wipe clears the account and inbox seeds and every cached collection key, and empties the account: every
// later operation on it fails.
func (a *UnlockedAccount) Wipe() {
	clear(a.AccountSeed)
	clear(a.InboxSeed)
	a.dropCollections()
	*a = UnlockedAccount{}
}

// dropCollections wipes every cached collection key and empties the cache.
func (a *UnlockedAccount) dropCollections() {
	for _, c := range a.Collections {
		c.Wipe()
	}
	a.Collections = nil
}

// wipeKeyPair drops a derived key once it is used: the seed copy is zeroed here, and the
// expanded key inside crypto/hpke is left to the garbage collector.
func wipeKeyPair(k *contentkey.KeyPair) { *k = contentkey.KeyPair{} }

// DecodeChain decodes a served chain of records, all of one kind; an empty chain is an error.
func DecodeChain(rows [][]byte, kind string) ([]contentkey.Record, error) {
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

// accountChains are an account's three verified chains: one head each, nothing refused, and a
// bundle that names the device and slot heads.
type accountChains struct {
	bundles *contentkey.BundleChain
	devices *contentkey.DeviceChain
	slots   *contentkey.SlotChain
}

// verifyAccountChains verifies the public chains of a served account. Which identity they belong
// to is the caller's check: the payload's at sign-in (Unlock), the floor's afterwards (OpenKept).
func verifyAccountChains(s AccountSnapshot) (*accountChains, error) {
	b, err := DecodeChain(s.Bundles, contentkey.TypeBundle)
	if err != nil {
		return nil, err
	}
	d, err := DecodeChain(s.Devices, contentkey.TypeDevice)
	if err != nil {
		return nil, err
	}
	l, err := DecodeChain(s.Slots, contentkey.TypeSlot)
	if err != nil {
		return nil, err
	}
	bundles := contentkey.VerifyBundles(s.Org, s.Account, b)
	devices := contentkey.VerifyDeviceChain(s.Org, s.Account, bundles.Identities, d)
	slots := contentkey.VerifySlotChain(s.Org, s.Account, bundles.Identities, devices, l)
	if bundles.KeyChange || len(bundles.Heads) != 1 || len(devices.Heads) != 1 || len(slots.Heads) != 1 ||
		len(bundles.Refused)+len(devices.Refused)+len(slots.Refused) != 0 {
		return nil, errInput
	}
	c := &accountChains{bundles, devices, slots}
	bundle, dh, sh := c.bundle(), devices.Heads[0], slots.Heads[0]
	if !bytes.Equal(dh[:], bundle.Field("device chain head hash")) || !bytes.Equal(sh[:], bundle.Field("slot chain head hash")) {
		return nil, errInput
	}
	return c, nil
}

func (c *accountChains) bundle() contentkey.Record { return c.bundles.Accepted[c.bundles.Heads[0]] }

func (c *accountChains) account() *contentkey.Account {
	return &contentkey.Account{Bundles: c.bundles, Devices: c.devices}
}

func (c *accountChains) identity() []byte {
	b := c.bundle()
	return IdentityFingerprint(b.FieldInt("identity key version"), b.Field("identity public key"))
}

// Unlock verifies the served account records (JSON AccountSnapshot) against a keyring payload and
// opens the account key. It keeps nothing of the payload: the caller clears it.
func Unlock(served, payload []byte) (*UnlockedAccount, error) {
	var snapshot AccountSnapshot
	if err := json.Unmarshal(served, &snapshot); err != nil {
		return nil, err
	}
	slot, device, signer, err := BrowserKeys(payload)
	if err != nil {
		return nil, err
	}
	defer wipeKeyPair(slot)
	defer wipeKeyPair(device)
	chains, err := verifyAccountChains(snapshot)
	if err != nil {
		return nil, err
	}
	org, account, bundle := snapshot.Org, snapshot.Account, chains.bundle()
	descriptor := chains.slots.Slots["keyring"]
	web := chains.devices.Devices[WebDeviceID]
	if descriptor.Kind != "keyring" || !bytes.Equal(descriptor.PublicKey, slot.PublicKey()) ||
		web.Kind != contentkey.ClientWebKeyring || !bytes.Equal(web.XWing, device.PublicKey()) || !bytes.Equal(web.Signing, signer.Public().Bytes()) ||
		!bytes.Equal(PinnedIdentity(payload), chains.identity()) {
		return nil, errInput
	}
	aw, err := contentkey.DecodeRecord(snapshot.AccountWrapRecord)
	if err != nil {
		return nil, err
	}
	ac := chains.account()
	opened, err := contentkey.OpenAccountFromSlotV2(org, account, slot, contentkey.SlotKeyring, "keyring", aw, snapshot.AccountWrap, true, ac)
	if err != nil {
		return nil, err
	}
	defer wipeKeyPair(opened)
	inbox, err := contentkey.OpenInboxKeyV2(org, account, bundle.FieldInt("inbox key version"), bundle.FieldInt("account key version"), opened, snapshot.InboxWrap, ac)
	if err != nil {
		return nil, err
	}
	defer wipeKeyPair(inbox)
	number, err := contentkey.IdentitySafetyNumber(org, account, bundle.FieldInt("identity key version"), bundle.Field("identity public key"))
	if err != nil {
		return nil, err
	}
	defaultID, err := pinnedDefault(org, account, ac, opened, bundle.FieldInt("account key version"), snapshot.Pins)
	if err != nil {
		return nil, err
	}
	groups := number.Groups()
	a := &UnlockedAccount{Org: org, Account: account, AccountSeed: opened.Seed(), Directory: contentkey.Directory{account: ac},
		AccountVersion: bundle.FieldInt("account key version"), InboxSeed: inbox.Seed(), InboxVersion: bundle.FieldInt("inbox key version"), SafetyNumber: strings.Join(groups[:], " "), DefaultCalendarID: defaultID, chains: chains}
	if err := a.LoadPins(snapshot.Pins); err != nil {
		a.Wipe()
		return nil, err
	}
	return a, nil
}
