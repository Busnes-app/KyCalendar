package contentkey

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/xwing"
)

// SlotKind names what unlocks a v2 slot (EE2). Only client-held kinds are accepted.
type SlotKind string

const (
	SlotKeyring  SlotKind = "keyring" // hosted suite-keyring envelope
	SlotDevice   SlotKind = "device"
	SlotPasskey  SlotKind = "passkey" // WebAuthn PRF output
	SlotRecovery SlotKind = "recovery"
)

// SecretKEK derives the slot seed wrapping key from a high-entropy secret (a passkey PRF output
// or a 128-bit recovery code). Only passkey and recovery slots use SecretKEK (EE2).
func SecretKEK(kind SlotKind, userID, slotID string, secret []byte) ([SeedBytes]byte, error) {
	if !webUnlockSlotKind(kind) {
		return [SeedBytes]byte{}, fmt.Errorf("contentkey: unsupported slot kind %q", kind)
	}
	if len(secret) < 16 {
		return [SeedBytes]byte{}, fmt.Errorf("contentkey: a %s secret needs at least 128 bits", kind)
	}
	return derive(secret, bind(userID, slotID), "kycalendar content v1 slot "+string(kind))
}

var codeEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewRecoveryCode is a fresh 128-bit recovery code, shown as 26 base32 symbols in groups of
// four or five, and the 16-byte secret SecretKEK takes.
func NewRecoveryCode() (shown string, secret []byte, err error) {
	secret = make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		return "", nil, err
	}
	s := codeEncoding.EncodeToString(secret) // 26 symbols
	return strings.Join([]string{s[0:4], s[4:8], s[8:12], s[12:16], s[16:21], s[21:26]}, "-"), secret, nil
}

// ParseRecoveryCode decodes a typed recovery code. Case, spaces and dashes are ignored.
func ParseRecoveryCode(typed string) ([]byte, error) {
	s := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(typed))
	secret, err := codeEncoding.DecodeString(s)
	if err != nil || len(secret) != 16 {
		return nil, fmt.Errorf("contentkey: not a recovery code")
	}
	return secret, nil
}

// Device lifecycle planners and verification helpers (E2EE spec EE2, EE9(1)(2), EE11, EE18,
// EE19, EE22, Key flows): enrollment (verified and unverified web), SAS-gated device add,
// device revocation with cutoffs and slot retirement, compromise recovery and its pending
// state, atomic identity reset / device-less recovery, pin-chain standing, and traffic alerts.

// ErrLifecycle is a refused device-lifecycle operation: an invalid client kind or hosted slot
// kind, a missing or mismatched SAS, a self-revocation, a forked chain, or an unauthorised
// signer.
var ErrLifecycle = errors.New("contentkey: v2 device lifecycle refused")

// ErrTrafficAlert flags an unexpected bundle, device or inbox key observed in normal traffic
// (spec P2 "checks in normal traffic", EE18, EE19).
var ErrTrafficAlert = errors.New("contentkey: unexpected bundle, device or inbox key in traffic")

const (
	infoV2AccountWrap  = "kycalendar/e2ee/v2/account-wrap"
	infoV2PreviousKey  = "kycalendar/e2ee/v2/previous-key"
	infoV2InboxKey     = "kycalendar/e2ee/v2/inbox-key"
	infoV2IdentityKey  = "kycalendar/e2ee/v2/identity-key"
	infoV2SeedWrap     = "kycalendar/e2ee/v2/seed-wrap"
	infoV2LinkTransfer = "kycalendar/e2ee/v2/link-transfer"
	aadV2Slot          = "kycalendar/e2ee/v2/slot"
)

// hostedSlotKind reports whether k is one of the v2 account-wrap slot kinds (EE2, Signed
// records `slot`). Passphrase, password and server-opened slots are never allowed in hosted
// mode.
func hostedSlotKind(k SlotKind) bool {
	return k == SlotDevice || k == SlotPasskey || k == SlotRecovery || k == SlotKeyring
}

func webUnlockSlotKind(k SlotKind) bool {
	return k == SlotPasskey || k == SlotRecovery
}

func verifiedClientKind(kind string) bool {
	return kind != ClientWebKeyring && slices.Contains(enumClientKind, kind)
}

// ---- org-bound v2 slot, key and seed sealing (EE2, EE4(1), EE8, EE18) ----

// SealSlotV2 creates a passkey or recovery slot key pair and wraps its private seed under a
// high-entropy secret (SecretKEK), binding org_id, kind, account and slotID. Hosted mode has
// no passphrase slot (EE2).
func SealSlotV2(org, account, slotID string, kind SlotKind, secret []byte) (slot *KeyPair, wrapped []byte, err error) {
	if org == "" || account == "" || slotID == "" || !webUnlockSlotKind(kind) {
		return nil, nil, ErrLifecycle
	}
	kek, err := SecretKEK(kind, account, slotID, secret)
	if err != nil {
		return nil, nil, err
	}
	slot, err = NewKeyPair()
	if err != nil {
		return nil, nil, err
	}
	wrapped, err = sealAES(kek, bindB(s2b(aadV2Slot), s2b(org), s2b(string(kind)), s2b(account), s2b(slotID)), slot.Seed())
	return slot, wrapped, err
}

// OpenSlotV2 opens a passkey or recovery slot created by SealSlotV2.
func OpenSlotV2(org, account, slotID string, kind SlotKind, secret, wrapped []byte) (*KeyPair, error) {
	if org == "" || account == "" || slotID == "" || !webUnlockSlotKind(kind) {
		return nil, ErrLifecycle
	}
	kek, err := SecretKEK(kind, account, slotID, secret)
	if err != nil {
		return nil, err
	}
	seed, err := openAES(kek, bindB(s2b(aadV2Slot), s2b(org), s2b(string(kind)), s2b(account), s2b(slotID)), wrapped)
	if err != nil {
		return nil, ErrOpen
	}
	return KeyPairFromSeed(seed)
}

func accountWrapAADV2(org string, kind SlotKind, account, slotID string, acctVer uint64) []byte {
	return bindB(s2b(org), s2b(string(kind)), s2b(account), s2b(slotID), encInt(acctVer))
}

// SealAccountToSlotV2 seals acctVer of account's key to a hosted slot's public key, binding
// org_id. Refuses passphrase and other non-hosted slot kinds.
func SealAccountToSlotV2(org, account, slotID string, kind SlotKind, slotPub []byte, acctVer uint64, accountKey *KeyPair) ([]byte, error) {
	if org == "" || account == "" || slotID == "" || acctVer == 0 || !hostedSlotKind(kind) || accountKey == nil {
		return nil, ErrLifecycle
	}
	pub, err := parsePublicKey(slotPub)
	if err != nil {
		return nil, err
	}
	return xwing.Seal(pub, s2b(infoV2AccountWrap), accountWrapAADV2(org, kind, account, slotID, acctVer), accountKey.Seed())
}

// OpenAccountFromSlotV2 opens a hosted slot's account wrap and checks it against the account's
// verified bundle chain (EE2, EE19): a slot whose opened account public key differs from the
// signed bundle's is always refused.
func OpenAccountFromSlotV2(org, account string, slot *KeyPair, kind SlotKind, slotID string, aw Record, accountWrap []byte, descriptorSigned bool, acct *Account) (*KeyPair, error) {
	if org == "" || account == "" || slotID == "" || slot == nil || !hostedSlotKind(kind) {
		return nil, ErrLifecycle
	}
	if aw.Type != TypeAccountWrap || aw.Scope != org || string(aw.Field("account ID")) != account ||
		string(aw.Field("slot ID")) != slotID || !bytes.Equal(aw.Field("slot public key"), slot.PublicKey()) {
		return nil, ErrWrap
	}
	if err := VerifyAccountWrap(aw, accountWrap, string(kind), descriptorSigned, acct, nil); err != nil {
		return nil, err
	}
	ver := aw.FieldInt("account key version")
	seed, err := xwing.Open(slot.priv, s2b(infoV2AccountWrap), accountWrapAADV2(org, kind, account, slotID, ver), accountWrap)
	if err != nil {
		return nil, ErrOpen
	}
	opened, err := KeyPairFromSeed(seed)
	if err != nil {
		return nil, ErrOpen
	}
	if err := VerifyAccountWrap(aw, accountWrap, string(kind), descriptorSigned, acct, opened); err != nil {
		return nil, err
	}
	return opened, nil
}

func previousKeyAADV2(org, account string, olderVer, newerVer uint64) []byte {
	return bindB(s2b(org), s2b(account), encInt(olderVer), encInt(newerVer))
}

// SealPreviousAccountV2 seals an older account key to a newer account key, binding org_id.
func SealPreviousAccountV2(org, account string, olderVer, newerVer uint64, newerPub []byte, older *KeyPair) ([]byte, error) {
	if org == "" || account == "" || olderVer == 0 || newerVer <= olderVer || older == nil {
		return nil, ErrLifecycle
	}
	pub, err := parsePublicKey(newerPub)
	if err != nil {
		return nil, err
	}
	return xwing.Seal(pub, s2b(infoV2PreviousKey), previousKeyAADV2(org, account, olderVer, newerVer), older.Seed())
}

// OpenPreviousAccountV2 opens an account_previous_keys row and checks its signed previous-key
// record and opened key against the account's verified bundle chain (EE9(1)): stays valid after
// its signer's revocation, and refuses a key that doesn't match the record or bundle chain.
func OpenPreviousAccountV2(org, account string, newer *KeyPair, pk Record, ciphertext []byte, acct *Account) (*KeyPair, error) {
	if org == "" || account == "" || newer == nil {
		return nil, ErrLifecycle
	}
	if pk.Type != TypePreviousKey || pk.Scope != org || string(pk.Field("account ID")) != account {
		return nil, ErrWrap
	}
	if err := VerifyPreviousKey(pk, ciphertext, acct, nil); err != nil {
		return nil, err
	}
	olderVer, newerVer := pk.FieldInt("older version"), pk.FieldInt("newer version")
	if olderVer == 0 || newerVer <= olderVer {
		return nil, ErrWrap
	}
	seed, err := xwing.Open(newer.priv, s2b(infoV2PreviousKey), previousKeyAADV2(org, account, olderVer, newerVer), ciphertext)
	if err != nil {
		return nil, ErrOpen
	}
	opened, err := KeyPairFromSeed(seed)
	if err != nil {
		return nil, ErrOpen
	}
	if err := VerifyPreviousKey(pk, ciphertext, acct, opened); err != nil {
		return nil, err
	}
	return opened, nil
}

func inboxKeyAADV2(org, account string, inboxVer, acctVer uint64) []byte {
	return bindB(s2b(org), s2b(account), encInt(inboxVer), encInt(acctVer))
}

// SealInboxKeyV2 seals an account's scheduling inbox private key to its account key (EE8).
func SealInboxKeyV2(org, account string, inboxVer, acctVer uint64, accountPub []byte, inbox *KeyPair) ([]byte, error) {
	if org == "" || account == "" || inboxVer == 0 || acctVer == 0 || inbox == nil {
		return nil, ErrLifecycle
	}
	pub, err := parsePublicKey(accountPub)
	if err != nil {
		return nil, err
	}
	return xwing.Seal(pub, s2b(infoV2InboxKey), inboxKeyAADV2(org, account, inboxVer, acctVer), inbox.Seed())
}

// OpenInboxKeyV2 opens an inbox private key sealed under accountKey and checks it against the
// account's verified bundle chain when acct is supplied.
func OpenInboxKeyV2(org, account string, inboxVer, acctVer uint64, accountKey *KeyPair, wrapped []byte, acct *Account) (*KeyPair, error) {
	if org == "" || account == "" || inboxVer == 0 || acctVer == 0 || accountKey == nil {
		return nil, ErrLifecycle
	}
	seed, err := xwing.Open(accountKey.priv, s2b(infoV2InboxKey), inboxKeyAADV2(org, account, inboxVer, acctVer), wrapped)
	if err != nil {
		return nil, ErrOpen
	}
	inbox, err := KeyPairFromSeed(seed)
	if err != nil {
		return nil, ErrOpen
	}
	if acct != nil {
		want := bundleInboxKey(acct.Bundles, inboxVer)
		if want == nil || !bytes.Equal(inbox.PublicKey(), want) {
			return nil, ErrWrap
		}
	}
	return inbox, nil
}

func bundleInboxKey(bc *BundleChain, v uint64) []byte {
	if bc == nil {
		return nil
	}
	for _, b := range bc.Accepted {
		if b.FieldInt("inbox key version") == v {
			return b.Field("inbox public key")
		}
	}
	return nil
}

func identityKeyAADV2(org, account string, idVer uint64, deviceID, clientKind string) []byte {
	return bindB(s2b(org), s2b(account), encInt(idVer), s2b(deviceID), s2b(clientKind))
}

// SealIdentityKeyV2 seals the account identity private key to a verified device's X-Wing key
// only (EE2, EE18). It refuses any non-verified client kind, so the identity key is never
// sealed to a passkey or recovery slot.
func SealIdentityKeyV2(org, account, deviceID, clientKind string, deviceXWingPub []byte, idVer uint64, idKey *hybridsig.PrivateKey) ([]byte, error) {
	if org == "" || account == "" || deviceID == "" || idVer == 0 || !verifiedClientKind(clientKind) || idKey == nil {
		return nil, ErrLifecycle
	}
	pub, err := parsePublicKey(deviceXWingPub)
	if err != nil {
		return nil, err
	}
	ms, es := idKey.Seeds()
	return xwing.Seal(pub, s2b(infoV2IdentityKey), identityKeyAADV2(org, account, idVer, deviceID, clientKind), bindB(ms, es))
}

// OpenIdentityKeyV2 opens an identity private key sealed to this verified device.
func OpenIdentityKeyV2(org, account, deviceID, clientKind string, deviceXWing *KeyPair, idVer uint64, wrapped []byte) (*hybridsig.PrivateKey, error) {
	if org == "" || account == "" || deviceID == "" || idVer == 0 || !verifiedClientKind(clientKind) || deviceXWing == nil {
		return nil, ErrLifecycle
	}
	plain, err := xwing.Open(deviceXWing.priv, s2b(infoV2IdentityKey), identityKeyAADV2(org, account, idVer, deviceID, clientKind), wrapped)
	if err != nil {
		return nil, ErrOpen
	}
	f, err := unbind(plain, 2)
	if err != nil {
		return nil, ErrOpen
	}
	k, err := hybridsig.FromSeeds(f[0], f[1])
	if err != nil {
		return nil, ErrOpen
	}
	return k, nil
}

func seedWrapAADV2(org, scope, scopeID string, version uint64, targetKind, targetID string, targetKeyVersion uint64) []byte {
	return bindB(s2b(org), s2b(scope), s2b(scopeID), encInt(version), s2b(targetKind), s2b(targetID), encInt(targetKeyVersion))
}

// SealSeedV2 wraps a 32-byte calendar or group seed to a target X-Wing public key, binding
// org_id (EE4(1)).
func SealSeedV2(org, scope, scopeID string, version uint64, targetKind, targetID string, targetKeyVersion uint64, targetPub, seed []byte) ([]byte, error) {
	if org == "" || !slices.Contains(enumScope, scope) || scopeID == "" || version == 0 ||
		!slices.Contains(enumTargetKind, targetKind) || targetID == "" || targetKeyVersion == 0 || len(seed) != SeedBytes {
		return nil, ErrLifecycle
	}
	pub, err := parsePublicKey(targetPub)
	if err != nil {
		return nil, err
	}
	return xwing.Seal(pub, s2b(infoV2SeedWrap), seedWrapAADV2(org, scope, scopeID, version, targetKind, targetID, targetKeyVersion), seed)
}

// OpenSeedV2 opens a wrap made by SealSeedV2.
func OpenSeedV2(org, scope, scopeID string, version uint64, targetKind, targetID string, targetKeyVersion uint64, targetKey *KeyPair, wrapped []byte) ([]byte, error) {
	if targetKey == nil {
		return nil, ErrOpen
	}
	seed, err := xwing.Open(targetKey.priv, s2b(infoV2SeedWrap), seedWrapAADV2(org, scope, scopeID, version, targetKind, targetID, targetKeyVersion), wrapped)
	if err != nil || len(seed) != SeedBytes {
		return nil, ErrOpen
	}
	return seed, nil
}

// ---- client handles: verified device vs unverified web session (EE11, EE18) ----

// VerifiedDevice is an enrolled verified client's live key material. Only a verified client
// holds a device signing key and the account identity private key.
type VerifiedDevice struct {
	Org, Account, Email string
	DeviceID            string
	ClientKind          string
	DeviceXWing         *KeyPair
	DeviceSign          *hybridsig.PrivateKey
	IdentityVer         uint64
	IdentitySign        *hybridsig.PrivateKey
	AccountVer          uint64
	AccountKey          *KeyPair
	InboxVer            uint64
	InboxKey            *KeyPair
}

func (d *VerifiedDevice) devRef() SignerRef {
	return SignerRef{Kind: SignerDevice, ID: d.Account, Version: d.DeviceID}
}

func (d *VerifiedDevice) idRef() SignerRef {
	return SignerRef{Kind: SignerIdentity, ID: d.Account, Version: fmt.Sprint(d.IdentityVer)}
}

func signRec(r Record, ref SignerRef, key *hybridsig.PrivateKey) (Record, error) {
	err := r.Sign(ref, key)
	return r, err
}

func (d *VerifiedDevice) signDevice(r Record) (Record, error) {
	return signRec(r, d.devRef(), d.DeviceSign)
}

func (d *VerifiedDevice) signIdentity(r Record) (Record, error) {
	return signRec(r, d.idRef(), d.IdentitySign)
}

func (d *VerifiedDevice) valid() bool {
	return d != nil && d.Org != "" && d.Account != "" && d.Email != "" && d.DeviceID != "" &&
		verifiedClientKind(d.ClientKind) && d.DeviceXWing != nil && d.DeviceSign != nil &&
		d.IdentityVer > 0 && d.IdentitySign != nil && d.AccountVer > 0 && d.AccountKey != nil &&
		d.InboxVer > 0 && d.InboxKey != nil
}

// canSignSharedRecords permits the hosted signer to operate on calendar and
// group content without giving it any verified-device lifecycle authority.
func (d *VerifiedDevice) canSignSharedRecords() bool {
	if d != nil && d.ClientKind == ClientWebKeyring {
		return d.Org != "" && d.Account != "" && d.DeviceID != "" && d.DeviceSign != nil && d.IdentitySign == nil && d.AccountKey != nil && d.AccountVer > 0
	}
	return d.valid()
}

// LinkParty returns this verified device's LinkParty for starting a SAS device link as existing.
func (d *VerifiedDevice) LinkParty() (LinkParty, error) {
	if !d.valid() {
		return LinkParty{}, ErrLifecycle
	}
	return LinkParty{
		Role:       LinkExisting,
		DeviceID:   d.DeviceID,
		XWingKey:   d.DeviceXWing.PublicKey(),
		SigningKey: d.DeviceSign.Public().Bytes(),
		ClientKind: d.ClientKind,
	}, nil
}

// WebSession is an unverified web session's key material (EE11, EE18). It holds only the
// account and inbox keys—never a device signing key and never the identity private key—so it
// can read and write content under existing key versions and can sign nothing.
type WebSession struct {
	Org, Account, Email string
	AccountVer          uint64
	AccountKey          *KeyPair
	InboxVer            uint64
	InboxKey            *KeyPair
}

// OpenWebSession unlocks an account in an unverified web session using a passkey PRF or
// recovery-code slot (EE11, EE18). The opened account and inbox keys must match the account's
// verified bundle chain. No identity private key or device signing key is opened or held.
func OpenWebSession(org, account, email string, kind SlotKind, slotID string, secret, slotWrapped []byte, aw Record, accountWrap []byte, descriptorSigned bool, inboxVer uint64, inboxWrapped []byte, acct *Account) (*WebSession, error) {
	if !webUnlockSlotKind(kind) || email == "" {
		return nil, ErrLifecycle
	}
	slot, err := OpenSlotV2(org, account, slotID, kind, secret, slotWrapped)
	if err != nil {
		return nil, err
	}
	acctKey, err := OpenAccountFromSlotV2(org, account, slot, kind, slotID, aw, accountWrap, descriptorSigned, acct)
	if err != nil {
		return nil, err
	}
	acctVer := aw.FieldInt("account key version")
	inboxKey, err := OpenInboxKeyV2(org, account, inboxVer, acctVer, acctKey, inboxWrapped, acct)
	if err != nil {
		return nil, err
	}
	return &WebSession{
		Org: org, Account: account, Email: email,
		AccountVer: acctVer, AccountKey: acctKey,
		InboxVer: inboxVer, InboxKey: inboxKey,
	}, nil
}

// ---- pin-chain standing (Chain core item 4, Signed records `pins`) ----

// VerifyPinChain verifies an account's pins chain records against its verified bundle and
// device chains, assigns each record's PinMode by its signer's standing at that chain position
// (PinFull, PinNarrow, or PinRefused), opens payloads via open, and folds them with FoldPins.
// Post-cutoff deltas only narrow; post-cutoff or void-authority checkpoints are refused.
func VerifyPinChain(org, account string, acct *Account, recs []Record, open func(Record) (*PinPayload, error), chains PinChains) (map[[32]byte]*PinState, map[[32]byte]error) {
	g, refused := newGraph(recs, TypePins, func(r Record) bool {
		return r.Scope == org && string(r.Field("account ID")) == account
	})
	chainID := ChainID("pins", account)
	roots := map[[32]byte]bool{}
	var acc map[[32]byte]bool
	var eff map[[32]byte][][32]byte
	var modes map[[32]byte]PinMode
	for pass := 0; pass < 2; pass++ {
		acc, eff, modes = map[[32]byte]bool{}, map[[32]byte][][32]byte{}, map[[32]byte]PinMode{}
		gap := map[[32]byte]bool{}
		for _, n := range g.order {
			delete(refused, n.h)
			ps, ok := g.effParents(n, acc, eff, gap)
			eff[n.h] = ps
			if ok && len(ps) == 0 && len(n.parents) > 0 {
				ok = false
			}
			switch {
			case roots[n.h]:
				gap[n.h], refused[n.h] = true, ErrRoots
				continue
			case !ok:
				gap[n.h], refused[n.h] = true, ErrGap
				continue
			}
			mode, err := pinRecordMode(g, n, ps, chainID, account, acct)
			if err != nil {
				refused[n.h] = err
				continue
			}
			acc[n.h], modes[n.h] = true, mode
		}
		rs := acceptedRoots(g, acc, eff)
		if len(rs) < 2 {
			break
		}
		for _, h := range rs {
			roots[h] = true
		}
	}
	var ordered []PinRecord
	for _, n := range g.order {
		if !acc[n.h] {
			continue
		}
		var payload *PinPayload
		if open != nil {
			p, err := open(n.r)
			if err != nil {
				refused[n.h] = err
				continue
			}
			payload = p
		}
		ordered = append(ordered, PinRecord{Record: n.r, Payload: payload, Mode: modes[n.h]})
	}
	states, foldRef := FoldPins(org, account, ordered, chains)
	maps.Copy(refused, foldRef)
	return states, refused
}

func pinRecordMode(g *graph, n *cnode, ps [][32]byte, chainID []byte, account string, acct *Account) (PinMode, error) {
	if acct == nil || len(n.r.Sigs) != 1 {
		return PinRefused, ErrSigner
	}
	ref := n.r.Sigs[0].Signer
	if ref.ID != account {
		return PinRefused, ErrSigner
	}
	switch ref.Kind {
	case SignerDevice:
		if acct.Devices == nil || acct.Devices.Account != account {
			return PinRefused, ErrSigner
		}
		key, ok := acct.Devices.DeviceKey(ref.Version)
		if !ok {
			return PinRefused, ErrSigner
		}
		if err := g.verify(n.r, func(SignerRef) (*hybridsig.PublicKey, error) { return key, nil }); err != nil {
			return PinRefused, err
		}
		if ends, ended := acct.Devices.Endings[ref.Version]; ended {
			switch g.standingUnder(ends, chainID, n, ps, false) {
			case full:
				return PinFull, nil
			case narrow:
				return PinNarrow, nil
			default:
				return PinRefused, ErrEnded
			}
		}
		return PinFull, nil
	case SignerIdentity:
		// Only the first pin store record at enrollment (Signed records `pins`).
		if len(ps) != 0 || len(n.parents) != 0 || acct.Bundles == nil || !bundleBelongsTo(acct.Bundles, account) {
			return PinRefused, ErrSigner
		}
		for _, e := range acct.Bundles.Identities {
			if e.Version != ref.Version {
				continue
			}
			if e.Conflict || e.Key == nil {
				return PinRefused, ErrSigner
			}
			if err := g.verify(n.r, func(SignerRef) (*hybridsig.PublicKey, error) { return e.Key, nil }); err != nil {
				return PinRefused, err
			}
			if !e.Ended {
				return PinFull, nil
			}
			if len(e.PinsEndHeads) > 0 {
				kept := true
				for _, h := range e.PinsEndHeads {
					kept = kept && g.isAnc(n.h, h)
				}
				if kept {
					return PinFull, nil
				}
			}
			return PinNarrow, nil
		}
		return PinRefused, ErrSigner
	default:
		return PinRefused, ErrSigner
	}
}

// ---- enrollment (EE2, EE11, EE18, EE19, EE22, Key flows) ----

// EnrollSlot is one slot produced at enrollment or during a lifecycle change.
type EnrollSlot struct {
	Slot             Slot
	Wrapped          []byte // AES-GCM wrapped slot private seed (empty for device slots)
	Descriptor       Record // signed `slot` `add` record
	AccountWrap      Record // signed `account-wrap` record
	AccountWrapBytes []byte // HPKE ciphertext of the account key sealed to Slot.PublicKey
}

// EnrollCalendar is a personal calendar or default task list initialized at enrollment.
type EnrollCalendar struct {
	CalendarID     string
	Key            *CalendarKey
	CreateRecord   Record // signed `chain` `create` record
	SelfWrapRecord Record // signed `wrap` record
	SelfWrapBytes  []byte // HPKE ciphertext of the calendar seed wrapped to the account key
}

// EnrollResult is the complete set of records and sealed material an enrollment uploads.
type EnrollResult struct {
	Bundle           Record
	DeviceRecord     *Record // nil for unverified web enrollment
	Slots            []EnrollSlot
	RecoveryCode     string
	RecoverySecret   []byte
	IdentityWrap     []byte // nil for unverified web enrollment; sealed only to device X-Wing key
	InboxWrap        []byte // sealed to the account key
	PersonalCalendar *EnrollCalendar
	DefaultTaskList  *EnrollCalendar
	PinsRecord       Record
	PinsSealed       []byte
	OrgRootGenesis   *Record // non-nil only for the first org admin on a verified client
}

// VerifiedEnrollIn configures first sign-in on a verified client (Key flows "First sign-in").
type VerifiedEnrollIn struct {
	Org, Account, Email string
	DeviceID            string
	ClientKind          string // bridge, android, ios or verify-extension
	DeviceSlotID        string
	RecoverySlotID      string
	PasskeySlotID       string // optional; set with PasskeyPRF
	PasskeyPRF          []byte // optional; >= 16 bytes
	IsOrgAdmin          bool   // org admins hold no calendars (EE22)
	FirstOrgAdmin       bool   // signs the org-root genesis (requires IsOrgAdmin)
	OrgRootPolicy       string // admin-signed or confirm (when FirstOrgAdmin)
	OrgRootCutoffs      []Cutoff
	ExistingOrgRoot     *Record // pinned org-root genesis when joining an org with one
	PersonalCalendarID  string  // required unless IsOrgAdmin
	DefaultTaskListID   string  // required unless IsOrgAdmin
}

// EnrollVerified enrolls a new account on a verified client: generates device, account,
// identity and inbox keys, seals the identity key only to the device key (never to passkey or
// recovery slots), creates no passphrase slot, signs the first device, slot, bundle, personal
// calendar/task-list and pins records, and optionally signs the org-root genesis.
func EnrollVerified(in VerifiedEnrollIn) (*VerifiedDevice, *EnrollResult, error) {
	if in.Org == "" || in.Account == "" || in.Email == "" || in.DeviceID == "" ||
		!verifiedClientKind(in.ClientKind) || in.DeviceSlotID == "" || in.RecoverySlotID == "" ||
		in.DeviceSlotID == in.RecoverySlotID {
		return nil, nil, ErrLifecycle
	}
	if in.PasskeySlotID != "" && (in.PasskeySlotID == in.DeviceSlotID || in.PasskeySlotID == in.RecoverySlotID || len(in.PasskeyPRF) < 16) {
		return nil, nil, ErrLifecycle
	}
	if in.FirstOrgAdmin {
		if !in.IsOrgAdmin || !slices.Contains(enumPolicy, in.OrgRootPolicy) {
			return nil, nil, ErrLifecycle
		}
	}
	if !in.IsOrgAdmin && (in.PersonalCalendarID == "" || in.DefaultTaskListID == "" || in.PersonalCalendarID == in.DefaultTaskListID) {
		return nil, nil, ErrLifecycle
	}
	devXWing, err := NewKeyPair()
	if err != nil {
		return nil, nil, err
	}
	devSign, err := hybridsig.Generate()
	if err != nil {
		return nil, nil, err
	}
	idSign, err := hybridsig.Generate()
	if err != nil {
		return nil, nil, err
	}
	acctKey, err := NewKeyPair()
	if err != nil {
		return nil, nil, err
	}
	inboxKey, err := NewKeyPair()
	if err != nil {
		return nil, nil, err
	}
	dev := &VerifiedDevice{
		Org: in.Org, Account: in.Account, Email: in.Email,
		DeviceID: in.DeviceID, ClientKind: in.ClientKind,
		DeviceXWing: devXWing, DeviceSign: devSign,
		IdentityVer: 1, IdentitySign: idSign,
		AccountVer: 1, AccountKey: acctKey,
		InboxVer: 1, InboxKey: inboxKey,
	}
	// Device chain record #1, signed by identity key v1.
	devRec, err := makeDeviceAdd(in.Org, in.Account, 1, nil, Device{
		ID: in.DeviceID, Kind: in.ClientKind, XWing: devXWing.PublicKey(), Signing: devSign.Public().Bytes(),
	}, dev.idRef(), idSign)
	if err != nil {
		return nil, nil, err
	}
	devHead := devRec.Hash()

	// Identity key sealed ONLY to the verified device's X-Wing key; inbox key sealed to account key.
	idWrap, err := SealIdentityKeyV2(in.Org, in.Account, in.DeviceID, in.ClientKind, devXWing.PublicKey(), 1, idSign)
	if err != nil {
		return nil, nil, err
	}
	inboxWrap, err := SealInboxKeyV2(in.Org, in.Account, 1, 1, acctKey.PublicKey(), inboxKey)
	if err != nil {
		return nil, nil, err
	}

	// Slots: device, recovery, optional passkey (never passphrase). Descriptors signed by identity key v1;
	// account-wraps signed by device key.
	recCode, recSecret, err := NewRecoveryCode()
	if err != nil {
		return nil, nil, err
	}
	recSlot, recWrapped, err := SealSlotV2(in.Org, in.Account, in.RecoverySlotID, SlotRecovery, recSecret)
	if err != nil {
		return nil, nil, err
	}
	var slots []EnrollSlot
	var prevSlot [][32]byte
	slotSeq := uint64(1)
	addSlot := func(id string, kind SlotKind, pub, wrapped []byte) error {
		desc, err := makeSlotAdd(in.Org, in.Account, slotSeq, prevSlot, Slot{ID: id, Kind: string(kind), PublicKey: pub}, dev.idRef(), idSign)
		if err != nil {
			return err
		}
		h := desc.Hash()
		prevSlot, slotSeq = [][32]byte{h}, slotSeq+1
		awBytes, err := SealAccountToSlotV2(in.Org, in.Account, id, kind, pub, 1, acctKey)
		if err != nil {
			return err
		}
		awRec, err := makeAccountWrapRec(in.Org, in.Account, id, pub, 1, awBytes, dev.devRef(), devSign)
		if err != nil {
			return err
		}
		slots = append(slots, EnrollSlot{
			Slot: Slot{ID: id, Kind: string(kind), PublicKey: pub}, Wrapped: wrapped,
			Descriptor: desc, AccountWrap: awRec, AccountWrapBytes: awBytes,
		})
		return nil
	}
	if err := addSlot(in.DeviceSlotID, SlotDevice, devXWing.PublicKey(), nil); err != nil {
		return nil, nil, err
	}
	if err := addSlot(in.RecoverySlotID, SlotRecovery, recSlot.PublicKey(), recWrapped); err != nil {
		return nil, nil, err
	}
	if in.PasskeySlotID != "" {
		pkSlot, pkWrapped, err := SealSlotV2(in.Org, in.Account, in.PasskeySlotID, SlotPasskey, in.PasskeyPRF)
		if err != nil {
			return nil, nil, err
		}
		if err := addSlot(in.PasskeySlotID, SlotPasskey, pkSlot.PublicKey(), pkWrapped); err != nil {
			return nil, nil, err
		}
	}
	slotHead := prevSlot[0]

	bundle, err := buildBundle(in.Org, in.Account, in.Email, 1, nil,
		1, idSign.Public().Bytes(), 1, acctKey.PublicKey(), 1, inboxKey.PublicKey(),
		devHead[:], slotHead[:], nil, dev.idRef(), idSign, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	bh := bundle.Hash()

	res := &EnrollResult{
		Bundle: bundle, DeviceRecord: &devRec, Slots: slots,
		RecoveryCode: recCode, RecoverySecret: recSecret,
		IdentityWrap: idWrap, InboxWrap: inboxWrap,
	}
	if !in.IsOrgAdmin {
		if res.PersonalCalendar, err = makeEnrollCalendar(in.Org, in.Account, in.PersonalCalendarID, 1, acctKey.PublicKey(), bh, dev.devRef(), devSign); err != nil {
			return nil, nil, err
		}
		if res.DefaultTaskList, err = makeEnrollCalendar(in.Org, in.Account, in.DefaultTaskListID, 1, acctKey.PublicKey(), bh, dev.devRef(), devSign); err != nil {
			return nil, nil, err
		}
	}
	rootRec := in.ExistingOrgRoot
	if in.FirstOrgAdmin {
		g, err := makeOrgRootGenesis(in.Org, in.Account, bh, in.OrgRootPolicy, in.OrgRootCutoffs, dev.devRef(), devSign)
		if err != nil {
			return nil, nil, err
		}
		res.OrgRootGenesis = &g
		rootRec = &g
	}
	defCal := ""
	if !in.IsOrgAdmin {
		defCal = in.PersonalCalendarID
	}
	res.PinsRecord, res.PinsSealed, err = makeInitialPins(in.Org, in.Account, 1, acctKey, rootRec, defCal, dev.devRef(), devSign)
	if err != nil {
		return nil, nil, err
	}
	return dev, res, nil
}

// WebEnrollIn configures first sign-in from an unverified web session (no verified client yet,
// EE18). An unverified web session cannot sign an org-root genesis and creates no device key.
type WebEnrollIn struct {
	Org, Account, Email string
	RecoverySlotID      string
	PasskeySlotID       string // optional; set with PasskeyPRF
	PasskeyPRF          []byte // optional; >= 16 bytes
	IsOrgAdmin          bool
	ExistingOrgRoot     *Record
	PersonalCalendarID  string
	DefaultTaskListID   string
}

// EnrollWeb enrolls an account from an unverified web session (EE18). It generates an ephemeral
// identity key to sign bundle #1 (with empty device chain head), slot descriptors, personal
// calendar/task-list creates and self-wraps, and pins #1, then drops the identity key unsealed.
// The returned WebSession holds no signing key and no identity key.
func EnrollWeb(in WebEnrollIn) (*WebSession, *EnrollResult, error) {
	if in.Org == "" || in.Account == "" || in.Email == "" || in.RecoverySlotID == "" {
		return nil, nil, ErrLifecycle
	}
	if in.PasskeySlotID != "" && (in.PasskeySlotID == in.RecoverySlotID || len(in.PasskeyPRF) < 16) {
		return nil, nil, ErrLifecycle
	}
	if !in.IsOrgAdmin && (in.PersonalCalendarID == "" || in.DefaultTaskListID == "" || in.PersonalCalendarID == in.DefaultTaskListID) {
		return nil, nil, ErrLifecycle
	}
	// Ephemeral identity key: never sealed, never returned, discarded when EnrollWeb returns.
	idSign, err := hybridsig.Generate()
	if err != nil {
		return nil, nil, err
	}
	idRef := SignerRef{Kind: SignerIdentity, ID: in.Account, Version: "1"}
	acctKey, err := NewKeyPair()
	if err != nil {
		return nil, nil, err
	}
	inboxKey, err := NewKeyPair()
	if err != nil {
		return nil, nil, err
	}
	inboxWrap, err := SealInboxKeyV2(in.Org, in.Account, 1, 1, acctKey.PublicKey(), inboxKey)
	if err != nil {
		return nil, nil, err
	}
	recCode, recSecret, err := NewRecoveryCode()
	if err != nil {
		return nil, nil, err
	}
	recSlot, recWrapped, err := SealSlotV2(in.Org, in.Account, in.RecoverySlotID, SlotRecovery, recSecret)
	if err != nil {
		return nil, nil, err
	}
	var slots []EnrollSlot
	var prevSlot [][32]byte
	slotSeq := uint64(1)
	addSlot := func(id string, kind SlotKind, pub, wrapped []byte) error {
		desc, err := makeSlotAdd(in.Org, in.Account, slotSeq, prevSlot, Slot{ID: id, Kind: string(kind), PublicKey: pub}, idRef, idSign)
		if err != nil {
			return err
		}
		h := desc.Hash()
		prevSlot, slotSeq = [][32]byte{h}, slotSeq+1
		awBytes, err := SealAccountToSlotV2(in.Org, in.Account, id, kind, pub, 1, acctKey)
		if err != nil {
			return err
		}
		awRec, err := makeAccountWrapRec(in.Org, in.Account, id, pub, 1, awBytes, idRef, idSign)
		if err != nil {
			return err
		}
		slots = append(slots, EnrollSlot{
			Slot: Slot{ID: id, Kind: string(kind), PublicKey: pub}, Wrapped: wrapped,
			Descriptor: desc, AccountWrap: awRec, AccountWrapBytes: awBytes,
		})
		return nil
	}
	if err := addSlot(in.RecoverySlotID, SlotRecovery, recSlot.PublicKey(), recWrapped); err != nil {
		return nil, nil, err
	}
	if in.PasskeySlotID != "" {
		pkSlot, pkWrapped, err := SealSlotV2(in.Org, in.Account, in.PasskeySlotID, SlotPasskey, in.PasskeyPRF)
		if err != nil {
			return nil, nil, err
		}
		if err := addSlot(in.PasskeySlotID, SlotPasskey, pkSlot.PublicKey(), pkWrapped); err != nil {
			return nil, nil, err
		}
	}
	slotHead := prevSlot[0]

	// Empty device chain head hash (EE18: an unverified web session has no device key).
	bundle, err := buildBundle(in.Org, in.Account, in.Email, 1, nil,
		1, idSign.Public().Bytes(), 1, acctKey.PublicKey(), 1, inboxKey.PublicKey(),
		nil, slotHead[:], nil, idRef, idSign, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	bh := bundle.Hash()

	res := &EnrollResult{
		Bundle: bundle, Slots: slots,
		RecoveryCode: recCode, RecoverySecret: recSecret,
		InboxWrap: inboxWrap,
	}
	if !in.IsOrgAdmin {
		if res.PersonalCalendar, err = makeEnrollCalendar(in.Org, in.Account, in.PersonalCalendarID, 1, acctKey.PublicKey(), bh, idRef, idSign); err != nil {
			return nil, nil, err
		}
		if res.DefaultTaskList, err = makeEnrollCalendar(in.Org, in.Account, in.DefaultTaskListID, 1, acctKey.PublicKey(), bh, idRef, idSign); err != nil {
			return nil, nil, err
		}
	}
	defCal := ""
	if !in.IsOrgAdmin {
		defCal = in.PersonalCalendarID
	}
	res.PinsRecord, res.PinsSealed, err = makeInitialPins(in.Org, in.Account, 1, acctKey, in.ExistingOrgRoot, defCal, idRef, idSign)
	if err != nil {
		return nil, nil, err
	}
	ws := &WebSession{
		Org: in.Org, Account: in.Account, Email: in.Email,
		AccountVer: 1, AccountKey: acctKey, InboxVer: 1, InboxKey: inboxKey,
	}
	return ws, res, nil
}

// ---- SAS-gated device add (EE18, Key flows "Adding a device") ----

// AddDeviceIn configures adding a new verified device from an existing verified device after
// both sides have revealed commitments and the user has confirmed the SAS.
type AddDeviceIn struct {
	Existing      *VerifiedDevice
	Link          *Link
	Peer          LinkParty // new device's reveal
	ConfirmedSAS  SAS       // SAS the user confirmed matched on both devices
	NewSlotID     string
	Bundles       *BundleChain
	Devices       *DeviceChain
	Slots         *SlotChain
	PinCheckpoint *PinPayload // optional authenticated checkpoint transferred inside the SAS seal
}

// AddDeviceResult is the SAS-sealed transfer and the signed records extending the account's
// device, slot and bundle chains.
type AddDeviceResult struct {
	TransferSealed   []byte
	DeviceRecord     Record
	SlotRecord       Record
	AccountWrap      Record
	AccountWrapBytes []byte
	Bundle           Record
	SAS              SAS
}

func linkTransferAAD(org, account string, sas SAS, existingID, newID string) []byte {
	return bindB(s2b(org), s2b(account), sas[:], s2b(existingID), s2b(newID))
}

// AddDevice checks the peer's reveal against its commitment and ConfirmedSAS, seals the account
// key, identity key, inbox key and optional pin checkpoint to the new verified device's X-Wing
// key under a SAS-bound AAD, and signs the device add, slot add, account-wrap and new bundle.
func AddDevice(in AddDeviceIn) (*AddDeviceResult, error) {
	if !in.Existing.valid() || in.Link == nil || in.NewSlotID == "" ||
		in.Bundles == nil || in.Devices == nil || in.Slots == nil {
		return nil, ErrLifecycle
	}
	if in.Link.self.Role != LinkExisting || in.Link.self.DeviceID != in.Existing.DeviceID ||
		in.Link.self.ClientKind != in.Existing.ClientKind ||
		!bytes.Equal(in.Link.self.XWingKey, in.Existing.DeviceXWing.PublicKey()) ||
		!bytes.Equal(in.Link.self.SigningKey, in.Existing.DeviceSign.Public().Bytes()) {
		return nil, ErrLifecycle
	}
	sas, err := in.Link.PeerRevealed(in.Existing.Org, in.Existing.Account, in.Peer)
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare(sas[:], in.ConfirmedSAS[:]) != 1 {
		return nil, ErrTrust
	}
	if in.Peer.Role != LinkNew || !verifiedClientKind(in.Peer.ClientKind) {
		return nil, ErrLifecycle
	}
	bh, bRec, devHead, slotHead, err := singleAccountHeads(in.Bundles, in.Devices, in.Slots, in.Existing)
	if err != nil {
		return nil, err
	}
	if _, exists := in.Devices.Known[in.Peer.DeviceID]; exists {
		return nil, ErrLifecycle
	}
	if _, exists := in.Slots.Slots[in.NewSlotID]; exists {
		return nil, ErrLifecycle
	}
	var cpBytes []byte
	if in.PinCheckpoint != nil {
		if !in.PinCheckpoint.Checkpoint {
			return nil, ErrPins
		}
		if cpBytes, err = in.PinCheckpoint.Encode(); err != nil {
			return nil, err
		}
	}
	ms, es := in.Existing.IdentitySign.Seeds()
	transferPlain := bindB(
		encInt(in.Existing.AccountVer), in.Existing.AccountKey.Seed(),
		encInt(in.Existing.IdentityVer), ms, es,
		encInt(in.Existing.InboxVer), in.Existing.InboxKey.Seed(),
		cpBytes,
	)
	pub, err := parsePublicKey(in.Peer.XWingKey)
	if err != nil {
		return nil, err
	}
	sealed, err := xwing.Seal(pub, s2b(infoV2LinkTransfer), linkTransferAAD(in.Existing.Org, in.Existing.Account, sas, in.Existing.DeviceID, in.Peer.DeviceID), transferPlain)
	if err != nil {
		return nil, err
	}

	devSeq := in.Devices.Accepted[devHead].FieldInt("device sequence") + 1
	devRec, err := makeDeviceAdd(in.Existing.Org, in.Existing.Account, devSeq, [][32]byte{devHead}, Device{
		ID: in.Peer.DeviceID, Kind: in.Peer.ClientKind, XWing: in.Peer.XWingKey, Signing: in.Peer.SigningKey,
	}, in.Existing.devRef(), in.Existing.DeviceSign)
	if err != nil {
		return nil, err
	}
	newDevHead := devRec.Hash()

	slotSeq := in.Slots.Accepted[slotHead].FieldInt("descriptor sequence") + 1
	slotRec, err := makeSlotAdd(in.Existing.Org, in.Existing.Account, slotSeq, [][32]byte{slotHead}, Slot{
		ID: in.NewSlotID, Kind: string(SlotDevice), PublicKey: in.Peer.XWingKey,
	}, in.Existing.devRef(), in.Existing.DeviceSign)
	if err != nil {
		return nil, err
	}
	newSlotHead := slotRec.Hash()

	awBytes, err := SealAccountToSlotV2(in.Existing.Org, in.Existing.Account, in.NewSlotID, SlotDevice, in.Peer.XWingKey, in.Existing.AccountVer, in.Existing.AccountKey)
	if err != nil {
		return nil, err
	}
	awRec, err := makeAccountWrapRec(in.Existing.Org, in.Existing.Account, in.NewSlotID, in.Peer.XWingKey, in.Existing.AccountVer, awBytes, in.Existing.devRef(), in.Existing.DeviceSign)
	if err != nil {
		return nil, err
	}

	bVer := bRec.FieldInt("bundle version") + 1
	bundle, err := buildBundle(in.Existing.Org, in.Existing.Account, in.Existing.Email, bVer, [][32]byte{bh},
		in.Existing.IdentityVer, in.Existing.IdentitySign.Public().Bytes(),
		in.Existing.AccountVer, in.Existing.AccountKey.PublicKey(),
		in.Existing.InboxVer, in.Existing.InboxKey.PublicKey(),
		newDevHead[:], newSlotHead[:], nil, in.Existing.idRef(), in.Existing.IdentitySign, nil, nil)
	if err != nil {
		return nil, err
	}
	return &AddDeviceResult{
		TransferSealed: sealed, DeviceRecord: devRec, SlotRecord: slotRec,
		AccountWrap: awRec, AccountWrapBytes: awBytes, Bundle: bundle, SAS: sas,
	}, nil
}

// AcceptDeviceAdd runs on the new verified device: verifies the existing device's reveal and
// ConfirmedSAS, opens the SAS-bound transfer, checks every transferred key against the verified
// bundle head, and restores any transferred pin checkpoint.
func AcceptDeviceAdd(org, account, email, deviceID, clientKind string, devXWing *KeyPair, devSign *hybridsig.PrivateKey, link *Link, peer LinkParty, confirmedSAS SAS, transferSealed []byte, bundles *BundleChain) (*VerifiedDevice, *PinState, error) {
	if org == "" || account == "" || email == "" || deviceID == "" || !verifiedClientKind(clientKind) ||
		devXWing == nil || devSign == nil || link == nil || bundles == nil {
		return nil, nil, ErrLifecycle
	}
	if link.self.Role != LinkNew || link.self.DeviceID != deviceID || link.self.ClientKind != clientKind ||
		!bytes.Equal(link.self.XWingKey, devXWing.PublicKey()) ||
		!bytes.Equal(link.self.SigningKey, devSign.Public().Bytes()) {
		return nil, nil, ErrLifecycle
	}
	sas, err := link.PeerRevealed(org, account, peer)
	if err != nil {
		return nil, nil, err
	}
	if subtle.ConstantTimeCompare(sas[:], confirmedSAS[:]) != 1 {
		return nil, nil, ErrTrust
	}
	bHead, ok := bundles.Head()
	if !ok || bHead.Scope != org || string(bHead.Field("account ID")) != account {
		return nil, nil, ErrLifecycle
	}
	plain, err := xwing.Open(devXWing.priv, s2b(infoV2LinkTransfer), linkTransferAAD(org, account, sas, peer.DeviceID, deviceID), transferSealed)
	if err != nil {
		return nil, nil, ErrOpen
	}
	f, err := unbind(plain, 8)
	if err != nil {
		return nil, nil, ErrOpen
	}
	acctVer, e1 := decInt(f[0])
	idVer, e2 := decInt(f[2])
	inboxVer, e3 := decInt(f[5])
	if e1 != nil || e2 != nil || e3 != nil {
		return nil, nil, ErrOpen
	}
	acctKey, err := KeyPairFromSeed(f[1])
	if err != nil {
		return nil, nil, ErrOpen
	}
	idSign, err := hybridsig.FromSeeds(f[3], f[4])
	if err != nil {
		return nil, nil, ErrOpen
	}
	inboxKey, err := KeyPairFromSeed(f[6])
	if err != nil {
		return nil, nil, ErrOpen
	}
	// Every transferred key must match the signed bundle head.
	if bHead.FieldInt("account key version") != acctVer || !bytes.Equal(bHead.Field("account public key"), acctKey.PublicKey()) ||
		bHead.FieldInt("identity key version") != idVer || !bytes.Equal(bHead.Field("identity public key"), idSign.Public().Bytes()) ||
		bHead.FieldInt("inbox key version") != inboxVer || !bytes.Equal(bHead.Field("inbox public key"), inboxKey.PublicKey()) {
		return nil, nil, ErrWrap
	}
	var pinState *PinState
	if len(f[7]) > 0 {
		cp, err := DecodePins(f[7])
		if err != nil || !cp.Checkpoint {
			return nil, nil, ErrPins
		}
		if pinState, err = StateFromCheckpoint(account, cp); err != nil {
			return nil, nil, err
		}
	}
	return &VerifiedDevice{
		Org: org, Account: account, Email: email,
		DeviceID: deviceID, ClientKind: clientKind,
		DeviceXWing: devXWing, DeviceSign: devSign,
		IdentityVer: idVer, IdentitySign: idSign,
		AccountVer: acctVer, AccountKey: acctKey,
		InboxVer: inboxVer, InboxKey: inboxKey,
	}, pinState, nil
}

// ---- rotate-at-once plan (EE9(1), EE18) ----

// AccountMemberships describes an account's groups and calendars for planning immediate
// rotations after a device revocation, compromise recovery or device-less recovery.
type AccountMemberships struct {
	Groups    []string          // group IDs where the account is a member
	Calendars map[string]string // calendar ID -> role ("owner", "manager", "editor", "reader")
}

// RotationPlan is the set of chains to rotate immediately and those to mark rotate_required
// (EE9(1), EE18).
type RotationPlan struct {
	RotateNowGroups    []string // every group the account is a member of
	RotateNowCalendars []string // every calendar where the account is owner, manager or editor
	MarkRotateRequired []string // reader calendars (rotated by another holder's client)
}

func planImmediateRotations(m AccountMemberships) RotationPlan {
	var p RotationPlan
	p.RotateNowGroups = slices.Clone(m.Groups)
	slices.Sort(p.RotateNowGroups)
	for id, role := range m.Calendars {
		switch role {
		case "owner", "manager", "editor":
			p.RotateNowCalendars = append(p.RotateNowCalendars, id)
		case "reader":
			p.MarkRotateRequired = append(p.MarkRotateRequired, id)
		}
	}
	slices.Sort(p.RotateNowCalendars)
	slices.Sort(p.MarkRotateRequired)
	return p
}

// ---- device revocation (EE9(1), EE18) ----

// SlotAccountWrap is a new account key wrap created for one surviving signed slot.
type SlotAccountWrap struct {
	SlotID     string
	SlotKind   string
	Record     Record
	Ciphertext []byte
}

// RevokeDeviceIn configures revoking another verified device of the account.
type RevokeDeviceIn struct {
	Revoker         *VerifiedDevice
	TargetDeviceID  string
	TargetSlotID    string
	Cutoffs         []Cutoff // sorted cutoffs for TargetDeviceID across affected chains
	Bundles         *BundleChain
	Devices         *DeviceChain
	Slots           *SlotChain
	StoredSlots     []Slot          // server's stored slots; filtered via WrapSlots after removal
	ExcludeSlots    map[string]bool // extra locally revoked/uncommitted slot IDs to never wrap to
	ExcludeDevices  map[string]bool // extra locally revoked/uncommitted device IDs to never wrap account or identity keys to
	RotateIdentity  bool            // optional identity rotation when lost device was not wiped (EE9(1))
	IdentityCutoffs []Cutoff        // additional cutoffs for the replaced identity key
	Memberships     AccountMemberships
}

// RevokeDeviceResult is the signed revocation, slot retirement, rotated account/inbox keys,
// previous-key row, new bundle and rotate-at-once plan.
type RevokeDeviceResult struct {
	UpdatedDevice    *VerifiedDevice
	DeviceRevoke     Record
	SlotRemove       Record
	PreviousKey      Record
	PreviousKeyBytes []byte
	AccountWraps     []SlotAccountWrap
	InboxWrap        []byte
	IdentityWraps    map[string][]byte // deviceID -> sealed new identity key (when RotateIdentity)
	Bundle           Record
	Rotations        RotationPlan
}

// RevokeDevice revokes TargetDeviceID from Revoker (EE9(1)): refuses self-revocation, retires
// the target's device slot, rotates account and inbox keys (wrapping the new account key only
// to remaining slots with matching signed descriptors and never to excluded/uncommitted slots),
// seals the old account key in a signed previous-key row, and returns the rotate-at-once set.
func RevokeDevice(in RevokeDeviceIn) (*RevokeDeviceResult, error) {
	if !in.Revoker.valid() || in.TargetDeviceID == "" || in.TargetSlotID == "" ||
		in.Revoker.DeviceID == in.TargetDeviceID || len(in.Cutoffs) == 0 ||
		in.Bundles == nil || in.Devices == nil || in.Slots == nil {
		return nil, ErrLifecycle
	}
	bh, bRec, devHead, slotHead, err := singleAccountHeads(in.Bundles, in.Devices, in.Slots, in.Revoker)
	if err != nil {
		return nil, err
	}
	targetDev, ok := in.Devices.Devices[in.TargetDeviceID]
	if !ok {
		return nil, ErrLifecycle
	}
	targetSlot, ok := in.Slots.Slots[in.TargetSlotID]
	if !ok || targetSlot.Kind != string(SlotDevice) || !bytes.Equal(targetSlot.PublicKey, targetDev.XWing) {
		return nil, ErrLifecycle
	}

	devSeq := in.Devices.Accepted[devHead].FieldInt("device sequence") + 1
	devRevoke, err := makeDeviceRevoke(in.Revoker.Org, in.Revoker.Account, devSeq, [][32]byte{devHead}, in.TargetDeviceID, in.Cutoffs, in.Revoker.devRef(), in.Revoker.DeviceSign)
	if err != nil {
		return nil, err
	}
	newDevHead := devRevoke.Hash()

	slotSeq := in.Slots.Accepted[slotHead].FieldInt("descriptor sequence") + 1
	slotRemove, err := makeSlotRemove(in.Revoker.Org, in.Revoker.Account, slotSeq, [][32]byte{slotHead}, in.TargetSlotID, in.Revoker.devRef(), in.Revoker.DeviceSign)
	if err != nil {
		return nil, err
	}
	newSlotHead := slotRemove.Hash()

	newAcctVer := in.Revoker.AccountVer + 1
	newAcctKey, err := NewKeyPair()
	if err != nil {
		return nil, err
	}
	prevBytes, err := SealPreviousAccountV2(in.Revoker.Org, in.Revoker.Account, in.Revoker.AccountVer, newAcctVer, newAcctKey.PublicKey(), in.Revoker.AccountKey)
	if err != nil {
		return nil, err
	}
	prevRec, err := makePreviousKeyRec(in.Revoker.Org, in.Revoker.Account, in.Revoker.AccountVer, in.Revoker.AccountKey.PublicKey(), newAcctVer, prevBytes, in.Revoker.devRef(), in.Revoker.DeviceSign)
	if err != nil {
		return nil, err
	}
	newInboxVer := in.Revoker.InboxVer + 1
	newInboxKey, err := NewKeyPair()
	if err != nil {
		return nil, err
	}
	inboxWrap, err := SealInboxKeyV2(in.Revoker.Org, in.Revoker.Account, newInboxVer, newAcctVer, newAcctKey.PublicKey(), newInboxKey)
	if err != nil {
		return nil, err
	}

	newIDVer, newIDSign := in.Revoker.IdentityVer, in.Revoker.IdentitySign
	var bundleCutoffs []Cutoff
	var prevSignerRef *SignerRef
	var prevSignerKey *hybridsig.PrivateKey
	if in.RotateIdentity {
		newIDVer = in.Revoker.IdentityVer + 1
		if newIDSign, err = hybridsig.Generate(); err != nil {
			return nil, err
		}
		bundleCutoffs = append(slices.Clone(in.IdentityCutoffs),
			Cutoff{ChainID: ChainID("device", in.Revoker.Account), Head: newDevHead, Current: true},
			Cutoff{ChainID: ChainID("slot", in.Revoker.Account), Head: newSlotHead, Current: true},
		)
		oldRef := in.Revoker.idRef()
		prevSignerRef, prevSignerKey = &oldRef, in.Revoker.IdentitySign
	}

	// Cross-resolve excluded slots and excluded devices so an uncommitted revocation never
	// receives either a new account wrap or a rotated identity key.
	excludedSlots := map[string]bool{in.TargetSlotID: true}
	for id, excl := range in.ExcludeSlots {
		if excl {
			excludedSlots[id] = true
		}
	}
	excludedDevices := map[string]bool{in.TargetDeviceID: true}
	for id, excl := range in.ExcludeDevices {
		if excl {
			excludedDevices[id] = true
		}
	}
	for slotID, excl := range excludedSlots {
		if !excl {
			continue
		}
		if sl, ok := in.Slots.Slots[slotID]; ok && sl.Kind == string(SlotDevice) {
			for devID, d := range in.Devices.Devices {
				if bytes.Equal(d.XWing, sl.PublicKey) {
					excludedDevices[devID] = true
				}
			}
		}
	}
	for devID, excl := range excludedDevices {
		if !excl {
			continue
		}
		if d, ok := in.Devices.Devices[devID]; ok {
			for slotID, sl := range in.Slots.Slots {
				if sl.Kind == string(SlotDevice) && bytes.Equal(sl.PublicKey, d.XWing) {
					excludedSlots[slotID] = true
				}
			}
		}
	}
	if excludedDevices[in.Revoker.DeviceID] {
		return nil, ErrLifecycle
	}

	// Build the post-removal bundle and verify surviving slots through WrapSlots.
	bVer := bRec.FieldInt("bundle version") + 1
	newIDRef := SignerRef{Kind: SignerIdentity, ID: in.Revoker.Account, Version: fmt.Sprint(newIDVer)}
	bundle, err := buildBundle(in.Revoker.Org, in.Revoker.Account, in.Revoker.Email, bVer, [][32]byte{bh},
		newIDVer, newIDSign.Public().Bytes(), newAcctVer, newAcctKey.PublicKey(),
		newInboxVer, newInboxKey.PublicKey(), newDevHead[:], newSlotHead[:], bundleCutoffs,
		newIDRef, newIDSign, prevSignerRef, prevSignerKey)
	if err != nil {
		return nil, err
	}

	// Verify the updated bundle/slot chains so WrapSlots authorizes the exact surviving slots.
	allBundles := append(slices.Collect(maps.Values(in.Bundles.Accepted)), bundle)
	nextBC := VerifyBundles(in.Revoker.Org, in.Revoker.Account, allBundles)
	allDevices := append(slices.Collect(maps.Values(in.Devices.Accepted)), devRevoke)
	nextDC := VerifyDeviceChain(in.Revoker.Org, in.Revoker.Account, nextBC.Identities, allDevices)
	allSlots := append(slices.Collect(maps.Values(in.Slots.Accepted)), slotRemove)
	nextSC := VerifySlotChain(in.Revoker.Org, in.Revoker.Account, nextBC.Identities, nextDC, allSlots)
	allowed, err := nextSC.WrapSlots(nextBC, fmt.Sprint(newIDVer), newIDSign.Public().Bytes(), in.StoredSlots)
	if err != nil {
		return nil, err
	}
	var wraps []SlotAccountWrap
	var wrappedDeviceKeys [][]byte
	for _, s := range allowed {
		if excludedSlots[s.ID] {
			continue
		}
		if s.Kind == string(SlotDevice) && deviceKeyExcluded(s.PublicKey, in.Devices.Devices, excludedDevices) {
			continue
		}
		ct, err := SealAccountToSlotV2(in.Revoker.Org, in.Revoker.Account, s.ID, SlotKind(s.Kind), s.PublicKey, newAcctVer, newAcctKey)
		if err != nil {
			return nil, err
		}
		aw, err := makeAccountWrapRec(in.Revoker.Org, in.Revoker.Account, s.ID, s.PublicKey, newAcctVer, ct, in.Revoker.devRef(), in.Revoker.DeviceSign)
		if err != nil {
			return nil, err
		}
		wraps = append(wraps, SlotAccountWrap{SlotID: s.ID, SlotKind: s.Kind, Record: aw, Ciphertext: ct})
		if s.Kind == string(SlotDevice) {
			wrappedDeviceKeys = append(wrappedDeviceKeys, s.PublicKey)
		}
	}

	// Seal a rotated identity key only to surviving verified devices that also received a new
	// account wrap (never to TargetDeviceID, ExcludeDevices, ExcludeSlots, or devices whose
	// device slot is not in the post-removal allowed set).
	var idWraps map[string][]byte
	if in.RotateIdentity {
		idWraps = map[string][]byte{}
		for id, d := range in.Devices.Devices {
			if excludedDevices[id] || !hasPublicKey(wrappedDeviceKeys, d.XWing) {
				continue
			}
			w, err := SealIdentityKeyV2(in.Revoker.Org, in.Revoker.Account, id, d.Kind, d.XWing, newIDVer, newIDSign)
			if err != nil {
				return nil, err
			}
			idWraps[id] = w
		}
	}
	updated := *in.Revoker
	updated.IdentityVer, updated.IdentitySign = newIDVer, newIDSign
	updated.AccountVer, updated.AccountKey = newAcctVer, newAcctKey
	updated.InboxVer, updated.InboxKey = newInboxVer, newInboxKey
	return &RevokeDeviceResult{
		UpdatedDevice: &updated, DeviceRevoke: devRevoke, SlotRemove: slotRemove,
		PreviousKey: prevRec, PreviousKeyBytes: prevBytes, AccountWraps: wraps,
		InboxWrap: inboxWrap, IdentityWraps: idWraps, Bundle: bundle,
		Rotations: planImmediateRotations(in.Memberships),
	}, nil
}

// WrapNewAccountKeyToAllowed filters stored slots through WrapSlots and ExcludeSlots
// (uncommitted revocations, EE9(1)): a revoking client wraps nothing new to a device whose
// revoke the server never committed, and raises an alert when any excluded slot is still
// served.
func WrapNewAccountKeyToAllowed(org, account string, dev *VerifiedDevice, bundles *BundleChain, slots *SlotChain, stored []Slot, excludeSlots map[string]bool, acctVer uint64, acctKey *KeyPair) (wraps []SlotAccountWrap, alerts []TrafficAlert, err error) {
	if !dev.valid() || dev.Org != org || dev.Account != account || bundles == nil || slots == nil || acctKey == nil || acctVer == 0 {
		return nil, nil, ErrLifecycle
	}
	allowed, err := slots.WrapSlots(bundles, fmt.Sprint(dev.IdentityVer), dev.IdentitySign.Public().Bytes(), stored)
	if err != nil {
		return nil, nil, err
	}
	for _, s := range allowed {
		if excludeSlots[s.ID] {
			alerts = append(alerts, TrafficAlert{Kind: "uncommitted-revoke", Detail: "excluded slot still served: " + s.ID})
			continue
		}
		ct, err := SealAccountToSlotV2(org, account, s.ID, SlotKind(s.Kind), s.PublicKey, acctVer, acctKey)
		if err != nil {
			return nil, nil, err
		}
		aw, err := makeAccountWrapRec(org, account, s.ID, s.PublicKey, acctVer, ct, dev.devRef(), dev.DeviceSign)
		if err != nil {
			return nil, nil, err
		}
		wraps = append(wraps, SlotAccountWrap{SlotID: s.ID, SlotKind: s.Kind, Record: aw, Ciphertext: ct})
	}
	return wraps, alerts, nil
}

func deviceKeyExcluded(pub []byte, devices map[string]Device, excluded map[string]bool) bool {
	for id, excl := range excluded {
		if !excl {
			continue
		}
		if d, ok := devices[id]; ok && bytes.Equal(d.XWing, pub) {
			return true
		}
	}
	return false
}

func hasPublicKey(keys [][]byte, pub []byte) bool {
	for _, k := range keys {
		if bytes.Equal(k, pub) {
			return true
		}
	}
	return false
}

// ---- compromise recovery & pending state (EE18) ----

// CompromiseRecoveryIn configures compromise recovery from a verified client.
type CompromiseRecoveryIn struct {
	Actor             *VerifiedDevice
	Bundles           *BundleChain
	Devices           *DeviceChain
	Slots             *SlotChain
	StoredSlots       []Slot
	NewRecoverySlotID string // optional; if set, creates a fresh recovery code and slot (distinct from all retired IDs)
	Memberships       AccountMemberships
}

// CompromiseRecoveryResult is the retired web-unlock slots, rotated account/inbox keys, new
// bundle, optional new recovery slot and rotate-at-once plan.
type CompromiseRecoveryResult struct {
	UpdatedDevice    *VerifiedDevice
	SlotRecords      []Record // slot removes for every passkey/recovery slot, then optional new recovery slot add
	NewRecoveryCode  string
	NewRecoverySec   []byte
	NewRecoveryWrap  []byte // wrapped slot private seed for NewRecoverySlotID
	PreviousKey      Record
	PreviousKeyBytes []byte
	AccountWraps     []SlotAccountWrap // only surviving verified device slots (+ new recovery slot if created)
	InboxWrap        []byte
	Bundle           Record
	Rotations        RotationPlan
}

// CompromiseRecovery retires every passkey and recovery slot descriptor, creates new account
// and inbox key versions wrapped only to surviving verified device slots (and an optional
// brand-new recovery slot), signs a new bundle naming the updated slot chain head, and returns
// the rotate-at-once plan (EE18).
func CompromiseRecovery(in CompromiseRecoveryIn) (*CompromiseRecoveryResult, error) {
	if !in.Actor.valid() || in.Bundles == nil || in.Devices == nil || in.Slots == nil {
		return nil, ErrLifecycle
	}
	bh, bRec, devHead, slotHead, err := singleAccountHeads(in.Bundles, in.Devices, in.Slots, in.Actor)
	if err != nil {
		return nil, err
	}
	// Retire EVERY passkey and recovery slot in deterministic order.
	var retireIDs []string
	for id, s := range in.Slots.Slots {
		if webUnlockSlotKind(SlotKind(s.Kind)) {
			retireIDs = append(retireIDs, id)
		}
	}
	slices.Sort(retireIDs)
	if in.NewRecoverySlotID != "" {
		if _, exists := in.Slots.Slots[in.NewRecoverySlotID]; exists {
			return nil, ErrLifecycle // never reuse a retired or existing slot ID
		}
	}
	slotSeq := in.Slots.Accepted[slotHead].FieldInt("descriptor sequence") + 1
	curSlotHead := slotHead
	var slotRecs []Record
	for _, id := range retireIDs {
		r, err := makeSlotRemove(in.Actor.Org, in.Actor.Account, slotSeq, [][32]byte{curSlotHead}, id, in.Actor.devRef(), in.Actor.DeviceSign)
		if err != nil {
			return nil, err
		}
		slotRecs = append(slotRecs, r)
		curSlotHead, slotSeq = r.Hash(), slotSeq+1
	}

	var newRecCode string
	var newRecSec, newRecWrapped []byte
	stored := slices.Clone(in.StoredSlots)
	if in.NewRecoverySlotID != "" {
		newRecCode, newRecSec, err = NewRecoveryCode()
		if err != nil {
			return nil, err
		}
		recSlot, wrapped, err := SealSlotV2(in.Actor.Org, in.Actor.Account, in.NewRecoverySlotID, SlotRecovery, newRecSec)
		if err != nil {
			return nil, err
		}
		newRecWrapped = wrapped
		s := Slot{ID: in.NewRecoverySlotID, Kind: string(SlotRecovery), PublicKey: recSlot.PublicKey()}
		r, err := makeSlotAdd(in.Actor.Org, in.Actor.Account, slotSeq, [][32]byte{curSlotHead}, s, in.Actor.devRef(), in.Actor.DeviceSign)
		if err != nil {
			return nil, err
		}
		slotRecs = append(slotRecs, r)
		curSlotHead = r.Hash()
		stored = append(stored, s)
	}

	newAcctVer := in.Actor.AccountVer + 1
	newAcctKey, err := NewKeyPair()
	if err != nil {
		return nil, err
	}
	prevBytes, err := SealPreviousAccountV2(in.Actor.Org, in.Actor.Account, in.Actor.AccountVer, newAcctVer, newAcctKey.PublicKey(), in.Actor.AccountKey)
	if err != nil {
		return nil, err
	}
	prevRec, err := makePreviousKeyRec(in.Actor.Org, in.Actor.Account, in.Actor.AccountVer, in.Actor.AccountKey.PublicKey(), newAcctVer, prevBytes, in.Actor.devRef(), in.Actor.DeviceSign)
	if err != nil {
		return nil, err
	}
	newInboxVer := in.Actor.InboxVer + 1
	newInboxKey, err := NewKeyPair()
	if err != nil {
		return nil, err
	}
	inboxWrap, err := SealInboxKeyV2(in.Actor.Org, in.Actor.Account, newInboxVer, newAcctVer, newAcctKey.PublicKey(), newInboxKey)
	if err != nil {
		return nil, err
	}

	bVer := bRec.FieldInt("bundle version") + 1
	bundle, err := buildBundle(in.Actor.Org, in.Actor.Account, in.Actor.Email, bVer, [][32]byte{bh},
		in.Actor.IdentityVer, in.Actor.IdentitySign.Public().Bytes(), newAcctVer, newAcctKey.PublicKey(),
		newInboxVer, newInboxKey.PublicKey(), devHead[:], curSlotHead[:], nil,
		in.Actor.idRef(), in.Actor.IdentitySign, nil, nil)
	if err != nil {
		return nil, err
	}

	allBundles := append(slices.Collect(maps.Values(in.Bundles.Accepted)), bundle)
	nextBC := VerifyBundles(in.Actor.Org, in.Actor.Account, allBundles)
	allSlots := append(slices.Collect(maps.Values(in.Slots.Accepted)), slotRecs...)
	nextSC := VerifySlotChain(in.Actor.Org, in.Actor.Account, nextBC.Identities, in.Devices, allSlots)
	allowed, err := nextSC.WrapSlots(nextBC, fmt.Sprint(in.Actor.IdentityVer), in.Actor.IdentitySign.Public().Bytes(), stored)
	if err != nil {
		return nil, err
	}
	retired := map[string]bool{}
	for _, id := range retireIDs {
		retired[id] = true
	}
	var wraps []SlotAccountWrap
	for _, s := range allowed {
		if retired[s.ID] {
			continue
		}
		ct, err := SealAccountToSlotV2(in.Actor.Org, in.Actor.Account, s.ID, SlotKind(s.Kind), s.PublicKey, newAcctVer, newAcctKey)
		if err != nil {
			return nil, err
		}
		aw, err := makeAccountWrapRec(in.Actor.Org, in.Actor.Account, s.ID, s.PublicKey, newAcctVer, ct, in.Actor.devRef(), in.Actor.DeviceSign)
		if err != nil {
			return nil, err
		}
		wraps = append(wraps, SlotAccountWrap{SlotID: s.ID, SlotKind: s.Kind, Record: aw, Ciphertext: ct})
	}
	updated := *in.Actor
	updated.AccountVer, updated.AccountKey = newAcctVer, newAcctKey
	updated.InboxVer, updated.InboxKey = newInboxVer, newInboxKey
	return &CompromiseRecoveryResult{
		UpdatedDevice: &updated, SlotRecords: slotRecs,
		NewRecoveryCode: newRecCode, NewRecoverySec: newRecSec, NewRecoveryWrap: newRecWrapped,
		PreviousKey: prevRec, PreviousKeyBytes: prevBytes, AccountWraps: wraps,
		InboxWrap: inboxWrap, Bundle: bundle, Rotations: planImmediateRotations(in.Memberships),
	}, nil
}

// RecoveryPending reports which groups and calendars have not yet rotated to a version that
// reaches account's replacement account key version targetAcctVer (directly, or through a
// granted group's new version, EE18). Recovery stays pending while either slice is non-empty.
// A share of a pre-recovery version (any accepted record of that version naming an account key
// older than targetAcctVer, or a handover) never clears pending.
func RecoveryPending(account string, targetAcctVer uint64, bundles *BundleChain, groups map[string]*KeyChain, calendars map[string]*KeyChain) (pendingGroups, pendingCalendars []string) {
	versionClean := func(kc *KeyChain, ver uint64) bool {
		if kc.Untrusted[ver] {
			return false
		}
		for _, r := range kc.Accepted {
			if r.FieldInt("version") != ver {
				continue
			}
			if string(r.Field("reason")) == "handover" {
				return false
			}
			for _, h := range holderEntries(r) {
				if h.kind == "account" && h.id == account && !h.pending {
					if len(h.head) != 32 {
						return false
					}
					b, ok := bundles.Accepted[[32]byte(h.head)]
					if !ok || b.FieldInt("account key version") < targetAcctVer {
						return false
					}
				}
			}
		}
		return true
	}
	groupReached := func(g *KeyChain) bool {
		if g == nil || len(g.Heads) != 1 || g.Due || bundles == nil {
			return false
		}
		rec := g.Accepted[g.Heads[0]]
		ver := rec.FieldInt("version")
		return versionClean(g, ver) && recordReachesAccount(rec, account, targetAcctVer, bundles)
	}
	for id, g := range groups {
		if !groupReached(g) {
			pendingGroups = append(pendingGroups, id)
		}
	}
	for id, cal := range calendars {
		if cal == nil || len(cal.Heads) != 1 || cal.Due || bundles == nil {
			pendingCalendars = append(pendingCalendars, id)
			continue
		}
		rec := cal.Accepted[cal.Heads[0]]
		ver := rec.FieldInt("version")
		if !versionClean(cal, ver) {
			pendingCalendars = append(pendingCalendars, id)
			continue
		}
		reached := recordReachesAccount(rec, account, targetAcctVer, bundles)
		if !reached {
			for _, h := range holderEntries(rec) {
				if h.kind != "group" || h.pending || len(h.head) != 32 {
					continue
				}
				g := groups[h.id]
				if g == nil || len(g.Heads) != 1 {
					continue
				}
				gh := [32]byte(h.head)
				gRec, ok := g.Accepted[gh]
				if ok && versionClean(g, gRec.FieldInt("version")) && recordReachesAccount(gRec, account, targetAcctVer, bundles) {
					reached = true
					break
				}
			}
		}
		if !reached {
			pendingCalendars = append(pendingCalendars, id)
		}
	}
	slices.Sort(pendingGroups)
	slices.Sort(pendingCalendars)
	return pendingGroups, pendingCalendars
}

type holderEntry struct {
	kind, id string
	head     []byte
	pending  bool
}

func holderEntries(r Record) []holderEntry {
	el, _ := decList(r.Field("holder list"))
	out := make([]holderEntry, 0, len(el))
	for _, e := range el {
		t, err := unbind(e, 4)
		if err != nil {
			continue
		}
		out = append(out, holderEntry{kind: string(t[0]), id: string(t[1]), head: t[2], pending: string(t[3]) == "yes"})
	}
	return out
}

func recordReachesAccount(r Record, account string, targetAcctVer uint64, bundles *BundleChain) bool {
	if bundles == nil {
		return false
	}
	for _, h := range holderEntries(r) {
		if h.kind == "account" && h.id == account && !h.pending && len(h.head) == 32 {
			if b, ok := bundles.Accepted[[32]byte(h.head)]; ok && b.FieldInt("account key version") >= targetAcctVer {
				return true
			}
		}
	}
	return false
}

// ---- atomic identity reset & device-less recovery (EE9(3), EE18) ----

// ResetIdentityIn configures replacing the account's identity key without holding the previous
// identity private key: first verified client after web enrollment, device-less recovery with
// the recovery code, or full encryption reset (EE18). Commits as one atomic batch.
type ResetIdentityIn struct {
	Org, Account, Email  string
	NewDeviceID          string
	NewClientKind        string
	NewDeviceSlotID      string
	NewRecoverySlotID    string // optional if keeping an existing recovery slot; required on full reset
	KeepSlots            []Slot // non-device slots from pre-reset Slots to keep and re-sign
	OldAccountVer        uint64
	OldAccountKey        *KeyPair // nil on full encryption reset; non-nil for web upgrade or device-less recovery
	Bundles              *BundleChain
	Devices              *DeviceChain // may be empty after web enrollment; must not be forked
	Slots                *SlotChain   // must not be forked
	ExtraIdentityCutoffs []Cutoff     // e.g. personal calendar/task chains and pins head after web enrollment
	DeviceRevokeCutoffs  map[string][]Cutoff
	PinState             *PinState  // when non-nil (device-less recovery), emits RecoveryDeltas
	PinParents           [][32]byte // parent heads of the recovery pins deltas
	NextPinSeq           uint64     // sequence of the first recovery pins delta
	Memberships          AccountMemberships
}

// ResetIdentityResult is the atomic reset batch (bundle with pre-reset cutoffs, device revokes
// and add, slot removes and adds, optional previous-key row, account-wraps, recovery pin deltas,
// and rotate-at-once plan).
type ResetIdentityResult struct {
	Device           *VerifiedDevice
	Bundle           Record
	DeviceRecords    []Record // revokes for every earlier device, then add for the new device
	SlotRecords      []Record // removes for retired slots (including all old device slots), then adds
	PreviousKey      *Record  // nil on full reset
	PreviousKeyBytes []byte
	AccountWraps     []SlotAccountWrap
	IdentityWrap     []byte // sealed only to the new verified device
	InboxWrap        []byte
	NewRecoveryCode  string
	NewRecoverySec   []byte
	NewRecoveryWrap  []byte
	PinRecords       []Record // recovery deltas clearing choices/calendars and blocking contacts
	PinSealed        [][]byte
	Rotations        RotationPlan
}

// ResetIdentity builds the single compare-and-set batch that replaces an account's identity key
// without holding the previous one (EE18): continues the device and slot chains under the new
// identity key, revokes every earlier device, retires every old device slot, rotates account
// and inbox keys, seals RecoveryDeltas when recovering with no surviving device, and names the
// pre-reset device and slot heads in the new bundle's cutoffs.
func ResetIdentity(in ResetIdentityIn) (*ResetIdentityResult, error) {
	if in.Org == "" || in.Account == "" || in.Email == "" || in.NewDeviceID == "" ||
		!verifiedClientKind(in.NewClientKind) || in.NewDeviceSlotID == "" || in.Bundles == nil {
		return nil, ErrLifecycle
	}
	prevBundle, ok := in.Bundles.Head()
	if !ok || prevBundle.Scope != in.Org || string(prevBundle.Field("account ID")) != in.Account {
		return nil, ErrLifecycle
	}
	prevBundleHash := prevBundle.Hash()
	if in.Devices != nil && len(in.Devices.Heads) > 1 {
		return nil, ErrLifecycle
	}
	if in.Slots != nil && len(in.Slots.Heads) > 1 {
		return nil, ErrLifecycle
	}
	// Refuse a truncated device or slot chain: heads must match the previous bundle's (EE19).
	if wantDev := prevBundle.Field("device chain head hash"); len(wantDev) == 32 {
		if in.Devices == nil || len(in.Devices.Heads) != 1 || !bytes.Equal(wantDev, in.Devices.Heads[0][:]) {
			return nil, ErrLifecycle
		}
	} else if in.Devices != nil && len(in.Devices.Heads) != 0 {
		return nil, ErrLifecycle
	}
	if wantSlot := prevBundle.Field("slot chain head hash"); len(wantSlot) == 32 {
		if in.Slots == nil || len(in.Slots.Heads) != 1 || !bytes.Equal(wantSlot, in.Slots.Heads[0][:]) {
			return nil, ErrLifecycle
		}
	} else if in.Slots != nil && len(in.Slots.Heads) != 0 {
		return nil, ErrLifecycle
	}
	if in.Devices != nil {
		if _, exists := in.Devices.Known[in.NewDeviceID]; exists {
			return nil, ErrLifecycle
		}
	}
	keepMap := map[string]Slot{}
	for _, s := range in.KeepSlots {
		// Never keep a revoked device's slot or a passphrase slot.
		if !webUnlockSlotKind(SlotKind(s.Kind)) || s.ID == in.NewDeviceSlotID || s.ID == in.NewRecoverySlotID {
			return nil, ErrLifecycle
		}
		if in.Slots == nil {
			return nil, ErrLifecycle
		}
		cur, exists := in.Slots.Slots[s.ID]
		if !exists || cur.Kind != s.Kind || !bytes.Equal(cur.PublicKey, s.PublicKey) {
			return nil, ErrLifecycle
		}
		keepMap[s.ID] = s
	}
	if in.OldAccountKey == nil && in.NewRecoverySlotID == "" {
		return nil, ErrLifecycle // full reset must establish a new recovery slot
	}
	if in.NewRecoverySlotID != "" && in.NewRecoverySlotID == in.NewDeviceSlotID {
		return nil, ErrLifecycle
	}
	if in.Slots != nil {
		if _, exists := in.Slots.Slots[in.NewDeviceSlotID]; exists {
			return nil, ErrLifecycle
		}
		if in.NewRecoverySlotID != "" {
			if _, exists := in.Slots.Slots[in.NewRecoverySlotID]; exists {
				return nil, ErrLifecycle
			}
		}
	}
	if in.OldAccountKey != nil && (in.OldAccountVer == 0 || in.OldAccountVer != prevBundle.FieldInt("account key version") ||
		!bytes.Equal(in.OldAccountKey.PublicKey(), prevBundle.Field("account public key"))) {
		return nil, ErrWrap
	}

	newDevXWing, err := NewKeyPair()
	if err != nil {
		return nil, err
	}
	newDevSign, err := hybridsig.Generate()
	if err != nil {
		return nil, err
	}
	newIDSign, err := hybridsig.Generate()
	if err != nil {
		return nil, err
	}
	newAcctKey, err := NewKeyPair()
	if err != nil {
		return nil, err
	}
	newInboxKey, err := NewKeyPair()
	if err != nil {
		return nil, err
	}

	newIDVer := prevBundle.FieldInt("identity key version") + 1
	newAcctVer := prevBundle.FieldInt("account key version") + 1
	newInboxVer := prevBundle.FieldInt("inbox key version") + 1
	dev := &VerifiedDevice{
		Org: in.Org, Account: in.Account, Email: in.Email,
		DeviceID: in.NewDeviceID, ClientKind: in.NewClientKind,
		DeviceXWing: newDevXWing, DeviceSign: newDevSign,
		IdentityVer: newIDVer, IdentitySign: newIDSign,
		AccountVer: newAcctVer, AccountKey: newAcctKey,
		InboxVer: newInboxVer, InboxKey: newInboxKey,
	}

	// Pre-reset bundle cutoffs name pre-reset device and slot heads when non-empty (EE18).
	bundleCutoffs := slices.Clone(in.ExtraIdentityCutoffs)
	var curDevPrev [][32]byte
	devSeq := uint64(1)
	if in.Devices != nil && len(in.Devices.Heads) == 1 {
		dh := in.Devices.Heads[0]
		curDevPrev = [][32]byte{dh}
		devSeq = in.Devices.Accepted[dh].FieldInt("device sequence") + 1
		bundleCutoffs = append(bundleCutoffs, Cutoff{ChainID: ChainID("device", in.Account), Head: dh, Current: true})
	}
	var curSlotPrev [][32]byte
	slotSeq := uint64(1)
	if in.Slots != nil && len(in.Slots.Heads) == 1 {
		sh := in.Slots.Heads[0]
		curSlotPrev = [][32]byte{sh}
		slotSeq = in.Slots.Accepted[sh].FieldInt("descriptor sequence") + 1
		bundleCutoffs = append(bundleCutoffs, Cutoff{ChainID: ChainID("slot", in.Account), Head: sh, Current: true})
	}
	if len(bundleCutoffs) == 0 {
		return nil, ErrLifecycle // an identity change must name at least one pre-reset cutoff
	}

	// Continue the device chain under the new identity key: revoke every earlier device, then add new.
	var devRecs []Record
	if in.Devices != nil {
		oldDevIDs := slices.Sorted(maps.Keys(in.Devices.Devices))
		for _, id := range oldDevIDs {
			cs := in.DeviceRevokeCutoffs[id]
			if len(cs) == 0 {
				return nil, ErrLifecycle // every revoked device needs its cutoffs
			}
			r, err := makeDeviceRevoke(in.Org, in.Account, devSeq, curDevPrev, id, cs, dev.idRef(), newIDSign)
			if err != nil {
				return nil, err
			}
			devRecs = append(devRecs, r)
			curDevPrev, devSeq = [][32]byte{r.Hash()}, devSeq+1
		}
	}
	devAdd, err := makeDeviceAdd(in.Org, in.Account, devSeq, curDevPrev, Device{
		ID: in.NewDeviceID, Kind: in.NewClientKind, XWing: newDevXWing.PublicKey(), Signing: newDevSign.Public().Bytes(),
	}, dev.idRef(), newIDSign)
	if err != nil {
		return nil, err
	}
	devRecs = append(devRecs, devAdd)
	postDevHead := devAdd.Hash()

	// Continue the slot chain under the new identity key: remove every non-kept slot (always all
	// old device slots), re-sign kept slots, add new device slot and optional new recovery slot.
	var slotRecs []Record
	var liveSlots []Slot
	if in.NewRecoverySlotID != "" && in.NewRecoverySlotID == in.NewDeviceSlotID {
		return nil, ErrLifecycle
	}
	if in.Slots != nil {
		for _, id := range slices.Sorted(maps.Keys(in.Slots.Slots)) {
			if _, keep := keepMap[id]; keep {
				continue
			}
			r, err := makeSlotRemove(in.Org, in.Account, slotSeq, curSlotPrev, id, dev.idRef(), newIDSign)
			if err != nil {
				return nil, err
			}
			slotRecs = append(slotRecs, r)
			curSlotPrev, slotSeq = [][32]byte{r.Hash()}, slotSeq+1
		}
		for _, id := range slices.Sorted(maps.Keys(keepMap)) {
			s := keepMap[id]
			r, err := makeSlotAdd(in.Org, in.Account, slotSeq, curSlotPrev, s, dev.idRef(), newIDSign)
			if err != nil {
				return nil, err
			}
			slotRecs = append(slotRecs, r)
			curSlotPrev, slotSeq = [][32]byte{r.Hash()}, slotSeq+1
			liveSlots = append(liveSlots, s)
		}
	}
	newDevSlot := Slot{ID: in.NewDeviceSlotID, Kind: string(SlotDevice), PublicKey: newDevXWing.PublicKey()}
	rDevSlot, err := makeSlotAdd(in.Org, in.Account, slotSeq, curSlotPrev, newDevSlot, dev.idRef(), newIDSign)
	if err != nil {
		return nil, err
	}
	slotRecs = append(slotRecs, rDevSlot)
	curSlotPrev, slotSeq = [][32]byte{rDevSlot.Hash()}, slotSeq+1
	liveSlots = append(liveSlots, newDevSlot)

	var newRecCode string
	var newRecSec, newRecWrap []byte
	if in.NewRecoverySlotID != "" {
		newRecCode, newRecSec, err = NewRecoveryCode()
		if err != nil {
			return nil, err
		}
		recSlot, wrapped, err := SealSlotV2(in.Org, in.Account, in.NewRecoverySlotID, SlotRecovery, newRecSec)
		if err != nil {
			return nil, err
		}
		newRecWrap = wrapped
		s := Slot{ID: in.NewRecoverySlotID, Kind: string(SlotRecovery), PublicKey: recSlot.PublicKey()}
		rRec, err := makeSlotAdd(in.Org, in.Account, slotSeq, curSlotPrev, s, dev.idRef(), newIDSign)
		if err != nil {
			return nil, err
		}
		slotRecs = append(slotRecs, rRec)
		curSlotPrev = [][32]byte{rRec.Hash()}
		liveSlots = append(liveSlots, s)
	}
	postSlotHead := curSlotPrev[0]

	// New bundle: 1 signature (new identity key only -> KeyChange = true), naming post-reset heads
	// and pre-reset cutoffs.
	bVer := prevBundle.FieldInt("bundle version") + 1
	bundle, err := buildBundle(in.Org, in.Account, in.Email, bVer, [][32]byte{prevBundleHash},
		newIDVer, newIDSign.Public().Bytes(), newAcctVer, newAcctKey.PublicKey(),
		newInboxVer, newInboxKey.PublicKey(), postDevHead[:], postSlotHead[:], bundleCutoffs,
		dev.idRef(), newIDSign, nil, nil)
	if err != nil {
		return nil, err
	}

	idWrap, err := SealIdentityKeyV2(in.Org, in.Account, in.NewDeviceID, in.NewClientKind, newDevXWing.PublicKey(), newIDVer, newIDSign)
	if err != nil {
		return nil, err
	}
	inboxWrap, err := SealInboxKeyV2(in.Org, in.Account, newInboxVer, newAcctVer, newAcctKey.PublicKey(), newInboxKey)
	if err != nil {
		return nil, err
	}

	var prevKeyRec *Record
	var prevKeyBytes []byte
	if in.OldAccountKey != nil {
		prevKeyBytes, err = SealPreviousAccountV2(in.Org, in.Account, in.OldAccountVer, newAcctVer, newAcctKey.PublicKey(), in.OldAccountKey)
		if err != nil {
			return nil, err
		}
		pk, err := makePreviousKeyRec(in.Org, in.Account, in.OldAccountVer, in.OldAccountKey.PublicKey(), newAcctVer, prevKeyBytes, dev.devRef(), newDevSign)
		if err != nil {
			return nil, err
		}
		prevKeyRec = &pk
	}

	// Wrap new account key ONLY to post-reset live slots (never to any lost device's slot).
	var wraps []SlotAccountWrap
	for _, s := range liveSlots {
		ct, err := SealAccountToSlotV2(in.Org, in.Account, s.ID, SlotKind(s.Kind), s.PublicKey, newAcctVer, newAcctKey)
		if err != nil {
			return nil, err
		}
		aw, err := makeAccountWrapRec(in.Org, in.Account, s.ID, s.PublicKey, newAcctVer, ct, dev.devRef(), newDevSign)
		if err != nil {
			return nil, err
		}
		wraps = append(wraps, SlotAccountWrap{SlotID: s.ID, SlotKind: s.Kind, Record: aw, Ciphertext: ct})
	}

	// Device-less recovery pin deltas (block all contacts, clear live choices and default/event calendars).
	var pinRecs []Record
	var pinSealed [][]byte
	if in.PinState != nil {
		deltas, err := in.PinState.RecoveryDeltas()
		if err != nil {
			return nil, err
		}
		seq := in.NextPinSeq
		if seq == 0 {
			seq = 1
		}
		parents := in.PinParents
		for _, d := range deltas {
			plain, err := d.Encode()
			if err != nil {
				return nil, err
			}
			sealed, h, err := SealPins(newAcctKey.PublicKey(), in.Org, in.Account, newAcctVer, seq, plain)
			if err != nil {
				return nil, err
			}
			ph, err := EncodeHashes(parents...)
			if err != nil {
				return nil, err
			}
			pr, err := NewRecord(TypePins, in.Org, s2b(in.Account), encInt(seq), ph, h[:])
			if err != nil {
				return nil, err
			}
			pr, err = dev.signDevice(pr)
			if err != nil {
				return nil, err
			}
			pinRecs = append(pinRecs, pr)
			pinSealed = append(pinSealed, sealed)
			parents, seq = [][32]byte{pr.Hash()}, seq+1
		}
	}

	return &ResetIdentityResult{
		Device: dev, Bundle: bundle, DeviceRecords: devRecs, SlotRecords: slotRecs,
		PreviousKey: prevKeyRec, PreviousKeyBytes: prevKeyBytes, AccountWraps: wraps,
		IdentityWrap: idWrap, InboxWrap: inboxWrap,
		NewRecoveryCode: newRecCode, NewRecoverySec: newRecSec, NewRecoveryWrap: newRecWrap,
		PinRecords: pinRecs, PinSealed: pinSealed,
		Rotations: planImmediateRotations(in.Memberships),
	}, nil
}

// ---- EE9(2) full rotation due check and pending-holder planning ----

// ChainDueIn supplies the verified state needed for EE9(2)'s full rotation due check,
// independent of the server's rotate_required flag.
type ChainDueIn struct {
	Chain       *KeyChain
	Dir         Directory
	Pins        *PinState            // nil when no contact pins apply
	GroupChains map[string]*KeyChain // for calendar chains granted to groups
	SelfAccount string               // caller's own account ID (never blocked by Pins.Contact)
	// Optional calendar authority context for personal-calendar reopened-group checks (round 17 Opus M-3).
	Owner     string
	Authority *AuthChain
	Rosters   map[string]*AuthChain
}

// ChainDueV2 reports whether a calendar or group key-version chain is due for rotation under
// EE9(2) without relying on the server's rotate_required flag: untrusted or authority-mismatched
// head, handover head, any non-pending account holder whose latest bundle has a newer account
// key version or is under a key-change block, or any non-pending granted group whose chain has
// a newer version or is itself due.
func ChainDueV2(in ChainDueIn) bool {
	if in.Chain == nil || len(in.Chain.Heads) != 1 {
		return false
	}
	if in.Chain.Due {
		return true
	}
	if in.Authority != nil {
		if len(in.Authority.Heads) > 1 {
			return true
		}
		if len(in.Authority.Heads) == 0 && (in.Chain.Scope != "calendar" || in.Owner == "") {
			return true
		}
	}
	head := in.Chain.Accepted[in.Chain.Heads[0]]
	headVer := head.FieldInt("version")
	if in.Chain.Untrusted[headVer] {
		return true
	}
	// Check every accepted record carrying the head's version (due-ness belongs to the version,
	// not just its latest carrier, EE9(2)).
	for _, r := range in.Chain.Accepted {
		if r.FieldInt("version") != headVer {
			continue
		}
		if string(r.Field("reason")) == "handover" {
			return true
		}
		for _, h := range holderEntries(r) {
			if h.pending {
				continue // pending holders don't trigger repeated rotations (EE9(2))
			}
			switch h.kind {
			case "account":
				if in.Pins != nil && h.id != in.SelfAccount {
					if _, ok := in.Pins.Contact(h.id).SealTo(); !ok {
						return true
					}
				}
				if in.Dir.wrapOutdated(h) {
					return true
				}
			case "group":
				if in.Authority != nil && in.Rosters != nil {
					if st, ok := in.Authority.State(); ok {
						v, ok := st[grantKey("group", h.id)]
						if !ok {
							return true
						}
						_, rh := splitGrantVal(v)
						if len(rh) != 32 || GroupGrantPendingForCalendar(in.Owner, [32]byte([]byte(rh)), in.Rosters[h.id]) {
							return true
						}
					}
				}
				g := in.GroupChains[h.id]
				if g == nil || len(g.Heads) != 1 || len(h.head) != 32 {
					return true
				}
				gHead := g.Accepted[g.Heads[0]]
				wrappedG, ok := g.Accepted[[32]byte(h.head)]
				if !ok || wrappedG.FieldInt("version") != gHead.FieldInt("version") {
					return true
				}
				if ChainDueV2(ChainDueIn{Chain: g, Dir: in.Dir, Pins: in.Pins, SelfAccount: in.SelfAccount}) {
					return true
				}
			}
		}
	}
	return false
}

// wrapOutdated reports whether account holder h was given its version under keys the account has
// replaced since, or under ones its bundle chain doesn't show.
func (dir Directory) wrapOutdated(h holderEntry) bool {
	a := dir[h.id]
	if a == nil || a.Bundles == nil || len(h.head) != 32 {
		return true
	}
	head, ok := a.Bundles.Head()
	if !ok {
		return true
	}
	wrapped, ok := a.Bundles.Accepted[[32]byte(h.head)]
	return !ok || wrapped.FieldInt("account key version") != head.FieldInt("account key version") ||
		!bytes.Equal(wrapped.Field("account public key"), head.Field("account public key")) ||
		wrapped.FieldInt("identity key version") != head.FieldInt("identity key version") ||
		!bytes.Equal(wrapped.Field("identity public key"), head.Field("identity public key"))
}

// OwnerKeyReplaced reports whether the owner of chain replaced their account or identity key since
// they were given its newest version. It is the part of ChainDueV2 a member can check: they know
// the owner's bundles and no other member's.
func OwnerKeyReplaced(chain *KeyChain, dir Directory) bool {
	if len(chain.Heads) != 1 {
		return false
	}
	version := chain.Accepted[chain.Heads[0]].FieldInt("version")
	for _, r := range chain.Accepted {
		if r.FieldInt("version") != version {
			continue
		}
		for _, h := range holderEntries(r) {
			if h.kind == "account" && h.id == chain.Owner && !h.pending && dir.wrapOutdated(h) {
				return true
			}
		}
	}
	return false
}

// WrapTarget is one resolved target for a rotation or share, using the bundle-successor rule
// (EE19).
type WrapTarget struct {
	Kind       string // "account" or "group"
	ID         string
	KeyVersion uint64
	PublicKey  []byte
	HeadHash   [32]byte // bundle hash for account; group chain head hash for group
}

// PendingTarget is a covered holder that cannot be wrapped to right now (key-change block,
// unreconfirmed after recovery, forked bundle or due group chain, EE9(2)).
type PendingTarget struct {
	Kind, ID string
}

// PlanRotationTargets resolves each covered account and group into either WrapTo (using the
// latest successor bundle under the pinned identity, EE19) or Pending (blocked, unconfirmed,
// forked or due group chain, EE9(2)) so a blocked holder never stalls a rotation and never
// receives a new key wrap to a retired key.
func PlanRotationTargets(selfAccount string, accounts, groups []string, dir Directory, pins *PinState, groupChains map[string]*KeyChain) (wrapTo []WrapTarget, pending []PendingTarget) {
	for _, id := range accounts {
		a := dir[id]
		if a == nil || a.Bundles == nil {
			pending = append(pending, PendingTarget{"account", id})
			continue
		}
		var b Record
		var err error
		if id == selfAccount {
			var ok bool
			if b, ok = a.Bundles.Head(); !ok {
				err = ErrSealTarget
			}
		} else {
			if pins == nil {
				pending = append(pending, PendingTarget{"account", id})
				continue
			}
			cand, ok := pins.Contact(id).SealTo()
			if !ok {
				pending = append(pending, PendingTarget{"account", id})
				continue
			}
			b, err = a.Bundles.SealTarget(fmt.Sprint(cand.Version), cand.Key)
		}
		if err != nil {
			pending = append(pending, PendingTarget{"account", id})
			continue
		}
		wrapTo = append(wrapTo, WrapTarget{
			Kind: "account", ID: id,
			KeyVersion: b.FieldInt("account key version"),
			PublicKey:  b.Field("account public key"),
			HeadHash:   b.Hash(),
		})
	}
	for _, gid := range groups {
		g := groupChains[gid]
		if g == nil || len(g.Heads) != 1 || ChainDueV2(ChainDueIn{Chain: g, Dir: dir, Pins: pins, SelfAccount: selfAccount}) {
			pending = append(pending, PendingTarget{"group", gid})
			continue
		}
		gh := g.Heads[0]
		gRec := g.Accepted[gh]
		wrapTo = append(wrapTo, WrapTarget{
			Kind: "group", ID: gid,
			KeyVersion: gRec.FieldInt("version"),
			PublicKey:  gRec.Field("public key"),
			HeadHash:   gh,
		})
	}
	return wrapTo, pending
}

// ---- checks in normal traffic (EE18, EE19, P2 "checks in normal traffic") ----

// TrafficAlert is an anomaly detected during ordinary sync or message receipt.
type TrafficAlert struct {
	Kind       string // "unexpected-bundle", "device-added", "bundle-fork", "device-fork", "key-change", "uncommitted-revoke"
	Detail     string
	RecordHash [32]byte
	DeviceID   string
}

// CheckOwnSync inspects an account's synced bundle and device chains against the records this
// device previously knew or created, raising alerts on unexpected bundles, newly added devices,
// forks or identity key changes (EE18, P2 "checks in normal traffic").
func CheckOwnSync(knownBundles, knownDevices map[[32]byte]bool, bc *BundleChain, dc *DeviceChain) []TrafficAlert {
	var out []TrafficAlert
	if bc != nil {
		if len(bc.Heads) > 1 {
			out = append(out, TrafficAlert{Kind: "bundle-fork", Detail: "account bundle chain is forked"})
		}
		if bc.KeyChange {
			out = append(out, TrafficAlert{Kind: "key-change", Detail: "account identity key changed"})
		}
		for _, h := range sortedHashes(bc.Accepted) {
			if !knownBundles[h] {
				out = append(out, TrafficAlert{Kind: "unexpected-bundle", Detail: "bundle not created by this device", RecordHash: h})
			}
		}
	}
	if dc != nil {
		if len(dc.Heads) > 1 {
			out = append(out, TrafficAlert{Kind: "device-fork", Detail: "account device chain is forked"})
		}
		for _, h := range sortedHashes(dc.Accepted) {
			if knownDevices[h] {
				continue
			}
			r := dc.Accepted[h]
			if string(r.Field("action")) == "add" {
				out = append(out, TrafficAlert{
					Kind: "device-added", Detail: "a new device was added",
					RecordHash: h, DeviceID: string(r.Field("device ID")),
				})
			} else {
				out = append(out, TrafficAlert{
					Kind: "unexpected-device-record", Detail: "device record not created by this device",
					RecordHash: h, DeviceID: string(r.Field("device ID")),
				})
			}
		}
	}
	return out
}

// CheckIncomingWrap raises ErrTrafficAlert if a wrap addressed to ownAccount names a bundle
// hash or account key version that isn't in ownAccount's own verified bundle chain (EE19).
func CheckIncomingWrap(w Record, ownAccount string, ownBundles *BundleChain) error {
	if w.Type != TypeWrap || ownBundles == nil || string(w.Field("target kind")) != "account" || string(w.Field("target ID")) != ownAccount {
		return ErrTrafficAlert
	}
	bh := w.Field("target bundle hash")
	if len(bh) != 32 {
		return ErrTrafficAlert
	}
	b, ok := ownBundles.Accepted[[32]byte(bh)]
	if !ok || string(b.Field("account ID")) != ownAccount || b.FieldInt("account key version") != w.FieldInt("target key version") {
		return ErrTrafficAlert
	}
	return nil
}

// CheckIncomingEnvelope raises ErrTrafficAlert if an envelope addressed to ownAccount names an
// inbox key version or fingerprint that isn't in ownAccount's own verified bundle chain (EE19).
func CheckIncomingEnvelope(env Record, ownAccount string, ownBundles *BundleChain) error {
	if env.Type != TypeEnvelope || ownBundles == nil || string(env.Field("recipient account")) != ownAccount {
		return ErrTrafficAlert
	}
	ver := env.FieldInt("recipient inbox key version")
	fp := env.Field("recipient inbox key fingerprint")
	if ver == 0 && len(fp) == 0 {
		return nil // skeleton-only envelope (EE23)
	}
	want := bundleInboxKey(ownBundles, ver)
	if want == nil || !bytes.Equal(InboxKeyFingerprint(want), fp) {
		return ErrTrafficAlert
	}
	return nil
}

// ---- internal record builders ----

func singleAccountHeads(bc *BundleChain, dc *DeviceChain, sc *SlotChain, dev *VerifiedDevice) (bh [32]byte, bRec Record, devHead, slotHead [32]byte, err error) {
	b, ok := bc.Head()
	if !ok || len(dc.Heads) != 1 || len(sc.Heads) != 1 {
		return [32]byte{}, Record{}, [32]byte{}, [32]byte{}, ErrLifecycle
	}
	if b.Scope != dev.Org || string(b.Field("account ID")) != dev.Account {
		return [32]byte{}, Record{}, [32]byte{}, [32]byte{}, ErrLifecycle
	}
	if b.FieldInt("identity key version") != dev.IdentityVer || !bytes.Equal(b.Field("identity public key"), dev.IdentitySign.Public().Bytes()) ||
		b.FieldInt("account key version") != dev.AccountVer || !bytes.Equal(b.Field("account public key"), dev.AccountKey.PublicKey()) ||
		b.FieldInt("inbox key version") != dev.InboxVer || !bytes.Equal(b.Field("inbox public key"), dev.InboxKey.PublicKey()) {
		return [32]byte{}, Record{}, [32]byte{}, [32]byte{}, ErrLifecycle
	}
	if _, live := dc.Devices[dev.DeviceID]; !live {
		return [32]byte{}, Record{}, [32]byte{}, [32]byte{}, ErrSigner
	}
	if !bytes.Equal(b.Field("device chain head hash"), dc.Heads[0][:]) ||
		!bytes.Equal(b.Field("slot chain head hash"), sc.Heads[0][:]) {
		return [32]byte{}, Record{}, [32]byte{}, [32]byte{}, ErrLifecycle
	}
	return b.Hash(), b, dc.Heads[0], sc.Heads[0], nil
}

func buildBundle(org, account, email string, ver uint64, prev [][32]byte,
	idVer uint64, idPub []byte, acctVer uint64, acctPub []byte, inboxVer uint64, inboxPub []byte,
	devHead, slotHead []byte, cutoffs []Cutoff,
	signer SignerRef, key *hybridsig.PrivateKey, prevRef *SignerRef, prevKey *hybridsig.PrivateKey) (Record, error) {
	ph, err := EncodeHashes(prev...)
	if err != nil {
		return Record{}, err
	}
	cs, err := EncodeCutoffs(cutoffs...)
	if err != nil {
		return Record{}, err
	}
	r, err := NewRecord(TypeBundle, org,
		s2b(account), s2b(email), encInt(ver), ph,
		encInt(idVer), idPub, encInt(acctVer), acctPub, encInt(inboxVer), inboxPub,
		devHead, slotHead, cs)
	if err != nil {
		return Record{}, err
	}
	if err := r.Sign(signer, key); err != nil {
		return Record{}, err
	}
	if prevRef != nil && prevKey != nil {
		if err := r.Sign(*prevRef, prevKey); err != nil {
			return Record{}, err
		}
	}
	return r, nil
}

func makeDeviceAdd(org, account string, seq uint64, prev [][32]byte, d Device, signer SignerRef, key *hybridsig.PrivateKey) (Record, error) {
	ph, err := EncodeHashes(prev...)
	if err != nil {
		return Record{}, err
	}
	r, err := NewRecord(TypeDevice, org, s2b(account), encInt(seq), ph, s2b("add"),
		s2b(d.ID), d.XWing, d.Signing, s2b(d.Kind), emptyList, emptyList)
	if err != nil {
		return Record{}, err
	}
	return signRec(r, signer, key)
}

func makeDeviceRevoke(org, account string, seq uint64, prev [][32]byte, devID string, cutoffs []Cutoff, signer SignerRef, key *hybridsig.PrivateKey) (Record, error) {
	ph, err := EncodeHashes(prev...)
	if err != nil {
		return Record{}, err
	}
	cs, err := EncodeCutoffs(cutoffs...)
	if err != nil {
		return Record{}, err
	}
	r, err := NewRecord(TypeDevice, org, s2b(account), encInt(seq), ph, s2b("revoke"),
		s2b(devID), nil, nil, nil, cs, emptyList)
	if err != nil {
		return Record{}, err
	}
	return signRec(r, signer, key)
}

func makeSlotAdd(org, account string, seq uint64, prev [][32]byte, sl Slot, signer SignerRef, key *hybridsig.PrivateKey) (Record, error) {
	ph, err := EncodeHashes(prev...)
	if err != nil {
		return Record{}, err
	}
	r, err := NewRecord(TypeSlot, org, s2b(account), s2b(sl.ID), s2b(sl.Kind), sl.PublicKey,
		encInt(seq), ph, s2b("add"), emptyList)
	if err != nil {
		return Record{}, err
	}
	return signRec(r, signer, key)
}

func makeSlotRemove(org, account string, seq uint64, prev [][32]byte, slotID string, signer SignerRef, key *hybridsig.PrivateKey) (Record, error) {
	ph, err := EncodeHashes(prev...)
	if err != nil {
		return Record{}, err
	}
	r, err := NewRecord(TypeSlot, org, s2b(account), s2b(slotID), nil, nil,
		encInt(seq), ph, s2b("remove"), emptyList)
	if err != nil {
		return Record{}, err
	}
	return signRec(r, signer, key)
}

func makeAccountWrapRec(org, account, slotID string, slotPub []byte, acctVer uint64, wrap []byte, signer SignerRef, key *hybridsig.PrivateKey) (Record, error) {
	r, err := NewRecord(TypeAccountWrap, org, s2b(account), s2b(slotID), slotPub, encInt(acctVer), sum(wrap))
	if err != nil {
		return Record{}, err
	}
	return signRec(r, signer, key)
}

func makePreviousKeyRec(org, account string, olderVer uint64, olderPub []byte, newerVer uint64, ct []byte, signer SignerRef, key *hybridsig.PrivateKey) (Record, error) {
	r, err := NewRecord(TypePreviousKey, org, s2b(account), encInt(olderVer), olderPub, encInt(newerVer), sum(ct))
	if err != nil {
		return Record{}, err
	}
	return signRec(r, signer, key)
}

func makeEnrollCalendar(org, account, calID string, acctVer uint64, acctPub []byte, bh [32]byte, signer SignerRef, key *hybridsig.PrivateKey) (*EnrollCalendar, error) {
	ck, err := NewCalendarKey(calID, 1)
	if err != nil {
		return nil, err
	}
	wrapBytes, err := SealSeedV2(org, "calendar", calID, 1, "account", account, acctVer, acctPub, ck.seed[:])
	if err != nil {
		return nil, err
	}
	holders := mustList(bindB(s2b("account"), s2b(account), bh[:], s2b("no")))
	wraps := mustList(bindB(encInt(1), s2b("account"), s2b(account), sum(wrapBytes)))
	cRec, err := NewRecord(TypeChain, org, s2b("calendar"), s2b(calID), encInt(1), encInt(1),
		emptyList, s2b("create"), ck.PublicKey(), holders, wraps, nil, nil)
	if err != nil {
		return nil, err
	}
	if err := cRec.Sign(signer, key); err != nil {
		return nil, err
	}
	wRec, err := NewRecord(TypeWrap, org, s2b("calendar"), s2b(calID), encInt(1),
		s2b("account"), s2b(account), encInt(acctVer), bh[:], sum(wrapBytes))
	if err != nil {
		return nil, err
	}
	if err := wRec.Sign(signer, key); err != nil {
		return nil, err
	}
	return &EnrollCalendar{CalendarID: calID, Key: ck, CreateRecord: cRec, SelfWrapRecord: wRec, SelfWrapBytes: wrapBytes}, nil
}

func makeOrgRootGenesis(org, adminAccount string, adminBundleHash [32]byte, policy string, cutoffs []Cutoff, signer SignerRef, key *hybridsig.PrivateKey) (Record, error) {
	cs, err := EncodeCutoffs(cutoffs...)
	if err != nil {
		return Record{}, err
	}
	r, err := NewRecord(TypeOrgRoot, org, encInt(1), emptyList, s2b("genesis"),
		s2b(adminAccount), adminBundleHash[:], emptyList, s2b(policy), cs, emptyList)
	if err != nil {
		return Record{}, err
	}
	return signRec(r, signer, key)
}

func makeInitialPins(org, account string, acctVer uint64, acctKey *KeyPair, orgRoot *Record, defaultCal string, signer SignerRef, key *hybridsig.PrivateKey) (Record, []byte, error) {
	var p PinPayload
	if orgRoot != nil {
		if orgRoot.Type != TypeOrgRoot || orgRoot.Scope != org || len(orgRoot.PreviousHashes()) != 0 {
			return Record{}, nil, ErrLifecycle
		}
		rootChain := ChainID("org-root", org)
		gh := orgRoot.Hash()
		ev := HeadEvidence(rootChain, *orgRoot)
		evH := ev.Hash()
		p.Evidence = []PinEvidence{ev}
		p.Changes = append(p.Changes,
			PinChange{Key: PinKey(PinOrgRoot, s2b(org), rootChain, gh[:]), Op: "set", Evidence: [][32]byte{evH}},
			PinChange{Key: PinKey(PinOrgPolicy, s2b(org)), Op: "set", Value: orgRoot.Field("share policy"), Evidence: [][32]byte{evH}},
		)
	} else {
		p.Changes = append(p.Changes, PinChange{Key: PinKey(PinOrgRoot, s2b(org), nil, nil), Op: "set"})
	}
	if defaultCal != "" {
		p.Changes = append(p.Changes, PinChange{Key: PinKey(PinDefaultCalendar, s2b(account)), Op: "set", Value: s2b(defaultCal)})
	}
	plain, err := p.Encode()
	if err != nil {
		return Record{}, nil, err
	}
	sealed, h, err := SealPins(acctKey.PublicKey(), org, account, acctVer, 1, plain)
	if err != nil {
		return Record{}, nil, err
	}
	r, err := NewRecord(TypePins, org, s2b(account), encInt(1), emptyList, h[:])
	if err != nil {
		return Record{}, nil, err
	}
	err = r.Sign(signer, key)
	return r, sealed, err
}

func sortedHashes(m map[[32]byte]Record) [][32]byte {
	hs := slices.Collect(maps.Keys(m))
	slices.SortFunc(hs, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
	return hs
}
