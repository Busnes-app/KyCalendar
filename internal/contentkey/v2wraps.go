package contentkey

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// Signed wraps, account wraps and previous keys (EE4(2), EE9(1), Signed records).

// ErrWrap is a wrap, account wrap or previous-key row its signed record doesn't vouch for.
var ErrWrap = errors.New("contentkey: wrap isn't vouched for by its signed record")

// VerifyWrap checks a calendar or group key wrap against its signed wrap record. The record
// names the wrap's ciphertext hash, the version, the target and the key chain, and an entry of an
// accepted chain record of that chain binds the hash to that same version and target: a wrap is
// valid only while such a record is, and an entry binds only a wrap of its own record's version.
// Its signer is the account that signed the binding record (the wrapper), with a device key that
// account's chain added, or for a web enrollment's self-wrap its identity key; it stays valid
// after the wrapper's revocation, so a new device that first receives it then still opens it
// (EE9(1)). It reports whether the wrap's version is Untrusted: a Rule 2 record binds only wraps
// of its own version, which is then untrusted, so the key such a wrap opens stays readable and is
// never one to write under.
func VerifyWrap(w Record, ciphertext []byte, kc *KeyChain, dir Directory) (untrusted bool, err error) {
	if w.Type != TypeWrap || kc == nil || !bytes.Equal(w.Field("wrap hash"), sum(ciphertext)) ||
		string(w.Field("scope")) != kc.Scope || string(w.Field("scope ID")) != kc.ID {
		return false, ErrWrap
	}
	version := w.FieldInt("version")
	if len(w.Sigs) != 1 {
		return false, ErrSignature
	}
	ref := w.Sigs[0].Signer
	want := WrapBinding{Wrapper: ref.ID, Version: version,
		TargetKind: string(w.Field("target kind")), TargetID: string(w.Field("target ID"))}
	if !slices.Contains(kc.Wraps[[32]byte(w.Field("wrap hash"))], want) {
		return false, fmt.Errorf("%w: no accepted chain record binds it to this version, target and wrapper", ErrWrap)
	}
	a := dir[ref.ID]
	if a == nil {
		return false, ErrSigner
	}
	var key *hybridsig.PublicKey
	ended := false
	switch ref.Kind {
	case SignerIdentity:
		// Only a self-wrap at a web enrollment.
		if want.TargetKind != "account" || want.TargetID != ref.ID || a.Bundles == nil {
			return false, ErrSigner
		}
		key, ended = identityKeyOffChain(a.Bundles.Identities, ref.Version)
	case SignerDevice:
		if a.Devices != nil {
			key, _ = a.Devices.DeviceKey(ref.Version)
		}
	}
	if key == nil {
		return false, ErrSigner
	}
	if err := w.Verify(func(SignerRef) (*hybridsig.PublicKey, error) { return key, nil }); err != nil {
		return false, err
	}
	return kc.Untrusted[version] || ended, nil
}

// bundleBelongsTo reports whether bc holds at least one accepted bundle and all belong to account.
func bundleBelongsTo(bc *BundleChain, account string) bool {
	if bc == nil || account == "" || len(bc.Accepted) == 0 {
		return false
	}
	for _, b := range bc.Accepted {
		if string(b.Field("account ID")) != account {
			return false
		}
	}
	return true
}

// bundleHasEnrollmentIdentity reports whether bc holds an accepted bundle for account whose
// version-1 account key was signed by identity version idVer.
func bundleHasEnrollmentIdentity(bc *BundleChain, account, idVer string) bool {
	if bc == nil || account == "" || idVer == "" {
		return false
	}
	for _, b := range bc.Accepted {
		if string(b.Field("account ID")) == account && b.FieldInt("account key version") == 1 &&
			fmt.Sprint(b.FieldInt("identity key version")) == idVer {
			return true
		}
	}
	return false
}

// bundleAccountKey is the account public key the account's verified bundle chain names for
// version v, or nil when no accepted bundle names it.
func bundleAccountKey(bc *BundleChain, v uint64) []byte {
	if bc == nil {
		return nil
	}
	for _, b := range bc.Accepted {
		if b.FieldInt("account key version") == v {
			return b.Field("account public key")
		}
	}
	return nil
}

// VerifyAccountWrap checks a key_slots.account_wrap against its account-wrap record. A device
// slot's wrap, and any wrap on a slot whose descriptor is signed, must be signed by a device
// key the account's chain added; a signed one stays valid after its signer's later revocation.
// Only a passkey or recovery slot an unverified web session wrote may be unsigned. Whatever its
// signature, the account key it opens must be the one the account's verified bundle chain names
// for that version: pass it as opened once the wrap is opened (nil to check the record alone).
func VerifyAccountWrap(aw Record, wrap []byte, slotKind string, descriptorSigned bool, acct *Account, opened *KeyPair) error {
	if aw.Type != TypeAccountWrap || acct == nil || !bytes.Equal(aw.Field("wrap hash"), sum(wrap)) {
		return ErrWrap
	}
	switch {
	case len(aw.Sigs) == 0:
		if slotKind == "device" || slotKind == string(SlotKeyring) || descriptorSigned {
			return fmt.Errorf("%w: an unsigned account wrap on a device or signed slot", ErrSignature)
		}
	default:
		ref := aw.Sigs[0].Signer
		var key *hybridsig.PublicKey
		switch ref.Kind {
		case SignerDevice:
			if acct.Devices == nil || ref.ID != acct.Devices.Account {
				return ErrSigner
			}
			k, ok := acct.Devices.RecordSigningKey(ref.Version, aw)
			if !ok {
				return ErrSigner
			}
			key = k
		case SignerIdentity:
			// Only the enrollment identity key on account key version 1 (Signed records `account-wrap`).
			if aw.FieldInt("account key version") != 1 || ref.ID != string(aw.Field("account ID")) || !bundleHasEnrollmentIdentity(acct.Bundles, ref.ID, ref.Version) {
				return ErrSigner
			}
			k, _ := identityKeyOffChain(acct.Bundles.Identities, ref.Version)
			if k == nil {
				return ErrSigner
			}
			key = k
		default:
			return ErrSigner
		}
		if err := aw.Verify(func(SignerRef) (*hybridsig.PublicKey, error) { return key, nil }); err != nil {
			return err
		}
	}
	if opened != nil {
		want := bundleAccountKey(acct.Bundles, aw.FieldInt("account key version"))
		if want == nil || !bytes.Equal(opened.PublicKey(), want) {
			return fmt.Errorf("%w: the opened account key isn't the signed bundle's", ErrWrap)
		}
	}
	return nil
}

// VerifyPreviousKey checks an account_previous_keys row against its previous-key record: it
// is always signed, by a device key the account's chain added (only verified clients make
// account key versions, EE18), and it stays valid after that device's later revocation. Once
// the row is opened, pass the older key as opened: it must be the record's older public key
// and, where the account's bundle chain names that version, that bundle's key.
func VerifyPreviousKey(pk Record, ciphertext []byte, acct *Account, opened *KeyPair) error {
	if pk.Type != TypePreviousKey || acct == nil || acct.Devices == nil || !bytes.Equal(pk.Field("ciphertext hash"), sum(ciphertext)) {
		return ErrWrap
	}
	if len(pk.Sigs) != 1 {
		return ErrSignature
	}
	key, ok := acct.Devices.RecordSigningKey(pk.Sigs[0].Signer.Version, pk)
	if !ok {
		return ErrSigner
	}
	if err := pk.Verify(func(SignerRef) (*hybridsig.PublicKey, error) { return key, nil }); err != nil {
		return err
	}
	if opened != nil {
		return pk.CheckPreviousKey(opened, bundleAccountKey(acct.Bundles, pk.FieldInt("older version")))
	}
	return nil
}
