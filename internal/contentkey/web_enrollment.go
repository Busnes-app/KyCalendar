package contentkey

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"strings"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// WebEnrollment is the hosted v1 batch. Each position has one meaning. In particular,
// there is no array through which a second device or another slot could enter.
type WebEnrollment struct {
	Bundle            []byte                 `json:"bundle"`
	Device            []byte                 `json:"device"`
	Descriptor        []byte                 `json:"descriptor"`
	Wrapped           []byte                 `json:"wrapped"`
	AccountWrapRecord []byte                 `json:"account_wrap_record"`
	AccountWrap       []byte                 `json:"account_wrap"`
	InboxWrap         []byte                 `json:"inbox_wrap"`
	Pins              []byte                 `json:"pins"`
	PinsSealed        []byte                 `json:"pins_sealed"`
	Calendar          *WebEnrollmentCalendar `json:"calendar"`
	Tasks             *WebEnrollmentCalendar `json:"tasks"`
}

type WebEnrollmentCalendar struct {
	Create      []byte `json:"create"`
	WrapRecord  []byte `json:"wrap_record"`
	WrappedSeed []byte `json:"wrapped_seed"`
	Metadata    []byte `json:"metadata"`
}

// IsEnvelope tells whether b has the form of a keyring envelope: 0x01, the key version (4 bytes, from 1),
// a nonce (12) and a ciphertext with its tag (16). Only the keyring key can tell more.
func IsEnvelope(b []byte) bool {
	return len(b) > 33 && b[0] == 1 && binary.BigEndian.Uint32(b[1:5]) > 0
}

type EnrollmentCommitment struct {
	Proof     []byte `json:"enrollment_proof"`
	Signature []byte `json:"enrollment_commit_sig"`
}

const enrollmentCommitLabel = "kycalendar/initial-setup-commit/v1"

// Canonical bytes are compact UTF-8 JSON in the declared order, padded standard
// base64 for every byte string, and explicit null for an absent calendar or task
// list. Both Wasm and the server marshal the typed batch, never the raw request.
func (b *WebEnrollment) commitment(capability []byte, org, subject, code, pk string) ([]byte, []byte, error) {
	if len(capability) != 32 {
		return nil, nil, ErrSignature
	}
	for _, field := range []string{org, subject, code, pk} {
		if field == "" || strings.IndexByte(field, 0) >= 0 {
			return nil, nil, ErrSignature
		}
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return nil, nil, err
	}
	digest := sha256.Sum256(raw)
	transcript := append([]byte(strings.Join([]string{org, subject, code, pk, ""}, "\x00")), digest[:]...)
	mac := hmac.New(sha256.New, capability)
	mac.Write([]byte("kycalendar/initial-setup-proof/v1\x00"))
	mac.Write(transcript)
	proof := mac.Sum(nil)
	return proof, append(append(transcript, 0), proof...), nil
}

func (b *WebEnrollment) SignCommitment(key *hybridsig.PrivateKey, capability []byte, org, subject, code, pk string) (EnrollmentCommitment, error) {
	proof, msg, err := b.commitment(capability, org, subject, code, pk)
	if err != nil {
		return EnrollmentCommitment{}, err
	}
	sig, err := key.Sign(enrollmentCommitLabel, msg)
	return EnrollmentCommitment{Proof: proof, Signature: sig}, err
}

func (b *WebEnrollment) VerifyCommitment(c EnrollmentCommitment, capability []byte, org, subject, code, pk string) bool {
	proof, msg, err := b.commitment(capability, org, subject, code, pk)
	if err != nil || !hmac.Equal(proof, c.Proof) {
		return false
	}
	bundle, err := DecodeRecord(b.Bundle)
	if err != nil || bundle.Type != TypeBundle {
		return false
	}
	key, err := hybridsig.ParsePublicKey(bundle.Field("identity public key"))
	return err == nil && key.Verify(enrollmentCommitLabel, msg, c.Signature) == nil
}

// EnrollmentKeys are the public values derived from verified records for storage.
type EnrollmentKeys struct {
	Account, Slot          []byte
	CalendarID, TaskListID string
}

// Verify checks the entire first set of records against the declared identity key.
// The enclosing transaction must independently check the live setup capability.
func (b *WebEnrollment) Verify(org, account, email string) (EnrollmentKeys, error) {
	var out EnrollmentKeys
	bundle, err := DecodeRecord(b.Bundle)
	if err != nil || bundle.Type != TypeBundle {
		return out, ErrRecord
	}
	identity, err := hybridsig.ParsePublicKey(bundle.Field("identity public key"))
	if err != nil {
		return out, ErrSignature
	}
	ref := SignerRef{Kind: SignerIdentity, ID: account, Version: "1"}
	read := func(raw []byte, kind string) (Record, error) {
		rec, err := DecodeRecord(raw)
		if err != nil || rec.Type != kind || rec.Scope != org || len(rec.Sigs) != 1 || rec.Sigs[0].Signer != ref {
			return Record{}, ErrRecord
		}
		if seq, exists := sequenceField[kind]; exists && (rec.FieldInt(seq) != 1 || len(rec.PreviousHashes()) != 0) {
			return Record{}, ErrRecord
		}
		err = rec.Verify(func(SignerRef) (*hybridsig.PublicKey, error) { return identity, nil })
		return rec, err
	}
	bundle, err = read(b.Bundle, TypeBundle)
	if err != nil || string(bundle.Field("email")) != email || bundle.FieldInt("identity key version") != 1 || bundle.FieldInt("account key version") != 1 || bundle.FieldInt("inbox key version") != 1 || !bytes.Equal(bundle.Field("cutoffs"), emptyList) {
		return out, ErrRecord
	}
	device, err := read(b.Device, TypeDevice)
	if err != nil || string(device.Field("action")) != "add" || string(device.Field("client kind")) != ClientWebKeyring {
		return out, ErrRecord
	}
	slot, err := read(b.Descriptor, TypeSlot)
	if err != nil || string(slot.Field("action")) != "add" || string(slot.Field("kind")) != "keyring" || string(slot.Field("slot ID")) != "keyring" {
		return out, ErrRecord
	}
	dh, sh := device.Hash(), slot.Hash()
	if !bytes.Equal(bundle.Field("device chain head hash"), dh[:]) || !bytes.Equal(bundle.Field("slot chain head hash"), sh[:]) {
		return out, ErrRecord
	}
	slotKey := slot.Field("slot public key")
	if bytes.Equal(slotKey, bundle.Field("account public key")) || bytes.Equal(slotKey, device.Field("X-Wing public key")) || !IsEnvelope(b.Wrapped) || binary.BigEndian.Uint32(b.Wrapped[1:5]) != 1 || len(b.InboxWrap) == 0 || len(b.AccountWrap) == 0 {
		return out, ErrRecord
	}
	aw, err := read(b.AccountWrapRecord, TypeAccountWrap)
	if err != nil || string(aw.Field("slot ID")) != "keyring" || !bytes.Equal(aw.Field("slot public key"), slotKey) || aw.FieldInt("account key version") != 1 || !bytes.Equal(aw.Field("wrap hash"), sum(b.AccountWrap)) {
		return out, ErrRecord
	}
	pins, err := read(b.Pins, TypePins)
	if err != nil || len(b.PinsSealed) == 0 || !bytes.Equal(pins.Field("payload hash"), sum(b.PinsSealed)) {
		return out, ErrRecord
	}
	if b.Calendar == nil || b.Tasks == nil {
		return out, ErrRecord
	}
	bh := bundle.Hash()
	ids := [2]string{}
	for i, cal := range []*WebEnrollmentCalendar{b.Calendar, b.Tasks} {
		create, err := read(cal.Create, TypeChain)
		if err != nil {
			return out, err
		}
		id := string(create.Field("scope ID"))
		wrap, err := read(cal.WrapRecord, TypeWrap)
		if err != nil || id == "" || len(id) > 64 || strings.ContainsAny(id, "/\\\x00") || string(wrap.Field("scope ID")) != id || string(create.Field("reason")) != "create" || string(create.Field("scope")) != "calendar" || string(wrap.Field("scope")) != "calendar" || create.FieldInt("version") != 1 || wrap.FieldInt("version") != 1 || string(wrap.Field("target kind")) != "account" || string(wrap.Field("target ID")) != account || wrap.FieldInt("target key version") != 1 || !bytes.Equal(wrap.Field("target bundle hash"), bh[:]) || len(cal.WrappedSeed) == 0 || !bytes.Equal(wrap.Field("wrap hash"), sum(cal.WrappedSeed)) {
			return out, ErrRecord
		}
		holders := mustList(bindB(s2b("account"), s2b(account), bh[:], s2b("no")))
		wraps := mustList(bindB(encInt(1), s2b("account"), s2b(account), sum(cal.WrappedSeed)))
		if !bytes.Equal(create.Field("holder list"), holders) || !bytes.Equal(create.Field("wrap list"), wraps) {
			return out, ErrRecord
		}
		if version, ok := CalendarMetaVersion(cal.Metadata); !ok || version != 1 {
			return out, ErrRecord
		}
		ids[i] = id
	}
	if ids[0] == ids[1] {
		return out, ErrRecord
	}
	out.CalendarID, out.TaskListID = ids[0], ids[1]
	out.Account, out.Slot = bundle.Field("account public key"), slotKey
	return out, nil
}
