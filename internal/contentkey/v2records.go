package contentkey

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/xwing"
)

// Signed records (E2EE spec EE20, section "Signed records"). A record is its type, its body
// bind(org_id, …fields) (bind(cell, …) for kypost-key) and an ordered signature list. Each
// signature is a hybridsig over msg = bind(signer reference, body) under the label
// "kycalendar/e2ee/v2/<type>". This file owns the encoding, the per-type field and action
// rules and the signature check; who may sign at a chain position is v2chains.go's.

// Record types.
const (
	TypeBundle      = "bundle"
	TypeDevice      = "device"
	TypeOrgRoot     = "org-root"
	TypeGrant       = "grant"
	TypeRoster      = "roster"
	TypeChain       = "chain"
	TypeWrap        = "wrap"
	TypeSlot        = "slot"
	TypeAccountWrap = "account-wrap"
	TypePreviousKey = "previous-key"
	TypeEnvelope    = "envelope"
	TypeReply       = "reply"
	TypePins        = "pins"
	TypeKyPostKey   = "kypost-key"
	// TypeKyPostArrivalKey is a type of its own so that neither KyPost key can stand in for the other.
	TypeKyPostArrivalKey = "kypost-arrival-key"
)

// Signer kinds (EE20).
const (
	SignerIdentity      = "identity"
	SignerDevice        = "device"
	SignerKyPostRelease = "kypost-release"
)

// ErrRecord is a record that breaks its type's rules: a missing or extra field, a field its
// action leaves empty, a signer kind the type doesn't allow, or a missing signature.
var ErrRecord = errors.New("contentkey: invalid v2 record")

// ErrSignature is a record whose signature doesn't verify, or whose signer has no key.
var ErrSignature = errors.New("contentkey: v2 record signature does not verify")

type fieldKind uint8

const (
	kID      fieldKind = iota // non-empty bytes
	kOptID                    // bytes, may be empty
	kInt                      // decimal integer
	kOptInt                   // decimal integer or empty
	kHash                     // 32 raw bytes
	kOptHash                  // 32 raw bytes or empty
	kHashes                   // sorted list of raw 32-byte hashes
	kCutoffs                  // sorted list of bind(chain ID, head hash, current)
	kFlag                     // yes or no
	kEnum                     // one of field.enum, or empty when the action leaves it empty
	kSignKey                  // a hybridsig public key, or empty
	kKEMKey                   // an X-Wing public key, or empty
	kList                     // sorted list of bind(tuple...) per field.tuple
	kStrings                  // sorted list of non-empty raw strings
)

type field struct {
	name  string
	kind  fieldKind
	enum  []string
	tuple []field
}

type typeRule struct {
	fields   []field
	actions  map[string]actionRule // keyed by the action (or reason) field's value; nil: no table
	signers  []string              // allowed signer kinds
	maxSigs  int
	unsigned bool   // Chain core item 5: may have an empty signature list
	account  string // field whose value the signer's account must equal ("" for none)
}

// actionRule is one row of Signed records' action-field table: required fields must be
// filled, optional ones may be, and every other action-governed field must be empty.
type actionRule struct{ req, opt []string }

// ClientWebKeyring identifies the hosted keyring-held signer in a device record.
const ClientWebKeyring = "web-keyring"

var (
	enumDeviceAction = []string{"add", "revoke", "re-anchor"}
	enumClientKind   = []string{"bridge", "android", "ios", "verify-extension", ClientWebKeyring}
	enumRootAction   = []string{"genesis", "add-admin", "remove-admin", "re-root", "domains", "policy", "re-anchor"}
	enumPolicy       = []string{"admin-signed", "confirm"}
	enumGrantAction  = []string{"grant", "revoke", "re-anchor"}
	enumTargetKind   = []string{"account", "group"}
	enumRole         = []string{"reader", "editor", "manager"}
	enumRosterAction = []string{"add", "remove", "re-anchor"}
	enumScope        = []string{"calendar", "group"}
	enumReason       = []string{"create", "share", "rotate", "reset", "handover", "resolve"}
	enumSlotKind     = []string{"passkey", "recovery", "device", string(SlotKeyring)}
	enumSlotAction   = []string{"add", "remove", "re-anchor"}
)

func f(name string, k fieldKind) field           { return field{name: name, kind: k} }
func fe(name string, enum []string) field        { return field{name: name, kind: kEnum, enum: enum} }
func fl(name string, tuple ...field) field       { return field{name: name, kind: kList, tuple: tuple} }
func reanchor(opt ...string) actionRule          { return actionRule{opt: append([]string{"state"}, opt...)} }
func act(req []string, opt ...string) actionRule { return actionRule{req: req, opt: opt} }
func names(n ...string) []string                 { return n }

// The field lists follow section "Signed records" in order, after org_id (or the cell).
var recordRules = map[string]typeRule{
	TypeBundle: {
		fields: []field{f("account ID", kID), f("email", kID), f("bundle version", kInt), f("previous hashes", kHashes),
			f("identity key version", kInt), f("identity public key", kSignKey), f("account key version", kInt),
			f("account public key", kKEMKey), f("inbox key version", kInt), f("inbox public key", kKEMKey),
			f("device chain head hash", kOptHash), f("slot chain head hash", kOptHash), f("cutoffs", kCutoffs)},
		signers: names(SignerIdentity), maxSigs: 2, account: "account ID",
	},
	TypeDevice: {
		fields: []field{f("account ID", kID), f("device sequence", kInt), f("previous hashes", kHashes),
			fe("action", enumDeviceAction), f("device ID", kOptID), f("X-Wing public key", kKEMKey),
			f("signing public key", kSignKey), fe("client kind", enumClientKind), f("cutoffs", kCutoffs),
			fl("state", f("device ID", kID), f("X-Wing public key", kKEMKey), f("signing public key", kSignKey), fe("client kind", enumClientKind))},
		actions: map[string]actionRule{
			"add":       act(names("device ID", "X-Wing public key", "signing public key", "client kind")),
			"revoke":    act(names("device ID", "cutoffs")),
			"re-anchor": reanchor("cutoffs"),
		},
		signers: names(SignerDevice, SignerIdentity), maxSigs: 1, account: "account ID",
	},
	TypeOrgRoot: {
		fields: []field{f("root sequence", kInt), f("previous hashes", kHashes), fe("action", enumRootAction),
			f("admin account ID", kOptID), f("admin bundle hash", kOptHash), f("domain list", kStrings),
			fe("share policy", enumPolicy), f("cutoffs", kCutoffs),
			fl("state", f("admin account ID", kID), f("admin bundle hash", kHash))},
		actions: map[string]actionRule{
			"genesis":      act(names("admin account ID", "admin bundle hash", "share policy"), "cutoffs"),
			"add-admin":    act(names("admin account ID", "admin bundle hash"), "cutoffs"),
			"remove-admin": act(names("admin account ID", "cutoffs")),
			"re-root":      act(names("admin account ID", "admin bundle hash", "share policy", "cutoffs"), "domain list"),
			"domains":      act(nil, "domain list"),
			"policy":       act(names("share policy", "cutoffs")),
			"re-anchor":    {req: names("share policy"), opt: names("state", "domain list", "cutoffs")},
		},
		signers: names(SignerDevice), maxSigs: 1,
	},
	TypeGrant: {
		fields: []field{f("calendar ID", kID), f("grant sequence", kInt), f("previous hashes", kHashes),
			fe("action", enumGrantAction), fe("target kind", enumTargetKind), f("target ID", kOptID),
			fe("role", enumRole), f("group roster head hash", kOptHash), f("cutoffs", kCutoffs),
			fl("state", fe("target kind", enumTargetKind), f("target ID", kID), fe("role", enumRole), f("group roster head hash", kOptHash))},
		actions: map[string]actionRule{
			"grant":     act(names("target kind", "target ID", "role"), "group roster head hash", "cutoffs"),
			"revoke":    act(names("target kind", "target ID", "cutoffs")),
			"re-anchor": reanchor("cutoffs"),
		},
		signers: names(SignerDevice), maxSigs: 1,
	},
	TypeRoster: {
		fields: []field{f("group ID", kID), f("roster sequence", kInt), f("previous hashes", kHashes),
			fe("action", enumRosterAction), f("member account ID", kOptID), f("member bundle hash", kOptHash),
			fe("compared", []string{"yes", "no"}), f("cutoffs", kCutoffs),
			fl("state", f("member account ID", kID), f("member bundle hash", kHash), f("compared", kFlag))},
		actions: map[string]actionRule{
			"add":       act(names("member account ID", "member bundle hash", "compared"), "cutoffs"),
			"remove":    act(names("member account ID", "cutoffs")),
			"re-anchor": reanchor("cutoffs"),
		},
		signers: names(SignerDevice), maxSigs: 1,
	},
	TypeChain: {
		fields: []field{fe("scope", enumScope), f("scope ID", kID), f("chain sequence", kInt), f("version", kInt),
			f("previous hashes", kHashes), fe("reason", enumReason), f("public key", kKEMKey),
			fl("holder list", fe("kind", enumTargetKind), f("ID", kID), f("head hash", kOptHash), f("pending", kFlag)),
			fl("wrap list", f("version", kInt), fe("target kind", enumTargetKind), f("target ID", kID), f("wrap hash", kHash)),
			f("grant head hash", kOptHash), f("roster head hash", kOptHash)},
		signers: names(SignerDevice, SignerIdentity), maxSigs: 1,
	},
	TypeWrap: {
		fields: []field{fe("scope", enumScope), f("scope ID", kID), f("version", kInt), fe("target kind", enumTargetKind),
			f("target ID", kID), f("target key version", kInt), f("target bundle hash", kHash), f("wrap hash", kHash)},
		signers: names(SignerDevice, SignerIdentity), maxSigs: 1,
	},
	TypeSlot: {
		fields: []field{f("account ID", kID), f("slot ID", kOptID), fe("kind", enumSlotKind), f("slot public key", kKEMKey),
			f("descriptor sequence", kInt), f("previous hashes", kHashes), fe("action", enumSlotAction),
			fl("state", f("slot ID", kID), fe("kind", enumSlotKind), f("slot public key", kKEMKey))},
		actions: map[string]actionRule{
			"add":       act(names("slot ID", "kind", "slot public key")),
			"remove":    act(names("slot ID")),
			"re-anchor": reanchor(),
		},
		signers: names(SignerDevice, SignerIdentity), maxSigs: 1, account: "account ID",
	},
	TypeAccountWrap: {
		fields: []field{f("account ID", kID), f("slot ID", kID), f("slot public key", kKEMKey),
			f("account key version", kInt), f("wrap hash", kHash)},
		signers: names(SignerDevice, SignerIdentity), maxSigs: 1, unsigned: true, account: "account ID",
	},
	TypePreviousKey: {
		fields: []field{f("account ID", kID), f("older version", kInt), f("older public key", kKEMKey),
			f("newer version", kInt), f("ciphertext hash", kHash)},
		signers: names(SignerDevice), maxSigs: 1, account: "account ID",
	},
	TypeEnvelope: {
		// EE8's envelope AAD after org_id, then the HPKE ciphertext hash. Sender fields and the
		// inbox key are empty for mail and for a skeleton-only envelope respectively.
		fields: []field{f("sender account", kOptID), f("sender bundle hash", kOptHash), f("recipient account", kID),
			f("recipient inbox key version", kOptInt), f("recipient inbox key fingerprint", kOptHash), f("method", kID),
			f("UID", kID), f("RECURRENCE-ID", kOptID), f("SEQUENCE", kInt), f("DTSTAMP", kID), f("provenance", kID),
			f("skeleton hash", kHash), f("message ID", kOptID), f("completes", kOptID), f("ciphertext hash", kOptHash)},
		signers: names(SignerDevice), maxSigs: 1, unsigned: true, account: "sender account",
	},
	TypeReply: {
		fields: []field{f("attendee account", kID), f("attendee bundle hash", kOptHash), f("organizer account", kID),
			f("organizer inbox key version", kOptInt), f("UID", kID), f("RECURRENCE-ID", kOptID), f("SEQUENCE", kInt),
			f("DTSTAMP", kID), f("PARTSTAT", kID), f("comment hash", kOptHash)},
		signers: names(SignerDevice), maxSigs: 1, unsigned: true, account: "attendee account",
	},
	TypePins: {
		fields:  []field{f("account ID", kID), f("pin sequence", kInt), f("previous hashes", kHashes), f("payload hash", kHash)},
		signers: names(SignerDevice, SignerIdentity), maxSigs: 1, account: "account ID",
	},
	TypeKyPostKey: {
		fields:  []field{f("key version", kInt), f("public key", kKEMKey), f("not-before", kInt), f("not-after", kInt)},
		signers: names(SignerKyPostRelease), maxSigs: 1,
	},
	TypeKyPostArrivalKey: {
		fields:  []field{f("key version", kInt), f("public key", kSignKey), f("not-before", kInt), f("not-after", kInt)},
		signers: names(SignerKyPostRelease), maxSigs: 1,
	},
}

// sequenceField names each chain record type's sequence (Chain core item 2).
var sequenceField = map[string]string{
	TypeBundle: "bundle version", TypeDevice: "device sequence", TypeOrgRoot: "root sequence",
	TypeGrant: "grant sequence", TypeRoster: "roster sequence", TypeChain: "chain sequence",
	TypeSlot: "descriptor sequence", TypePins: "pin sequence",
}

// actionField names the field whose value selects a row of the action table.
func actionField(typ string) string {
	if typ == TypeChain {
		return "reason"
	}
	return "action"
}

// SignerRef names a signing key: bind(kind, ID, version), nested and never flattened (EE20).
// identity: (account ID, identity key version); device: (account ID, device ID);
// kypost-release: (release key ID, empty).
type SignerRef struct{ Kind, ID, Version string }

func (s SignerRef) encode() []byte { return bindB([]byte(s.Kind), []byte(s.ID), []byte(s.Version)) }

func decodeSignerRef(b []byte) (SignerRef, error) {
	f, err := unbind(b, 3)
	if err != nil || len(f[1]) == 0 {
		return SignerRef{}, ErrEncoding
	}
	s := SignerRef{string(f[0]), string(f[1]), string(f[2])}
	switch s.Kind {
	case SignerIdentity:
		if _, err := decInt(f[2]); err != nil {
			return SignerRef{}, ErrEncoding
		}
	case SignerDevice:
		if len(f[2]) == 0 {
			return SignerRef{}, ErrEncoding
		}
	case SignerKyPostRelease:
		if len(f[2]) != 0 {
			return SignerRef{}, ErrEncoding
		}
	default:
		return SignerRef{}, ErrEncoding
	}
	return s, nil
}

// Signature is one entry of a record's ordered signature list.
type Signature struct {
	Signer SignerRef
	Sig    []byte
}

// Record is a v2 signed record. Build one with NewRecord, sign it with Sign, and send its
// Encode bytes; a retry resends those exact bytes, because ML-DSA is hedged and a re-signed
// record is a different record (EE20).
type Record struct {
	Type   string
	Scope  string   // org_id, or the cell for kypost-key and kypost-arrival-key
	Fields [][]byte // in the type's order, after Scope
	Sigs   []Signature
}

// Label is the record type's signature label.
func Label(typ string) string { return "kycalendar/e2ee/v2/" + typ }

// Body is bind(org_id, …fields).
func (r Record) Body() []byte {
	return bindB(append([][]byte{[]byte(r.Scope)}, r.Fields...)...)
}

func (r Record) sigList() []byte {
	el := [][]byte{encInt(uint64(len(r.Sigs)))}
	for _, s := range r.Sigs {
		el = append(el, bindB(s.Signer.encode(), s.Sig))
	}
	return bindB(el...)
}

// Hash is SHA-256(bind("kycalendar/e2ee/v2/hash", type, body, signature list)); it covers the
// whole signature list in order.
func (r Record) Hash() [32]byte {
	return sha256.Sum256(bindB([]byte("kycalendar/e2ee/v2/hash"), []byte(r.Type), r.Body(), r.sigList()))
}

// Encode is the record's wire form, bind(type, body, signature list), the bytes a head
// evidence item and a retry carry.
func (r Record) Encode() []byte { return bindB([]byte(r.Type), r.Body(), r.sigList()) }

// Field returns the named field's bytes; it panics on a name the type doesn't have.
func (r Record) Field(name string) []byte {
	for i, fd := range recordRules[r.Type].fields {
		if fd.name == name {
			return r.Fields[i]
		}
	}
	panic("contentkey: record type " + r.Type + " has no field " + name)
}

// FieldInt returns a validated integer field (0 when empty).
func (r Record) FieldInt(name string) uint64 {
	b := r.Field(name)
	if len(b) == 0 {
		return 0
	}
	n, _ := decInt(b)
	return n
}

// PreviousHashes returns a chain record's sorted parents.
func (r Record) PreviousHashes() [][32]byte {
	h, _ := DecodeHashes(r.Field("previous hashes"))
	return h
}

// NewRecord builds and checks an unsigned record of typ.
func NewRecord(typ, scope string, fields ...[]byte) (Record, error) {
	r := Record{Type: typ, Scope: scope, Fields: fields}
	return r, r.checkBody()
}

// Sign appends a signature by key under ref. A bundle's second signature (the previous
// identity key) goes after the first.
func (r *Record) Sign(ref SignerRef, key *hybridsig.PrivateKey) error {
	if err := r.checkSigner(ref, len(r.Sigs)); err != nil {
		return err
	}
	sig, err := key.Sign(Label(r.Type), bindB(ref.encode(), r.Body()))
	if err != nil {
		return err
	}
	r.Sigs = append(r.Sigs, Signature{Signer: ref, Sig: sig})
	return nil
}

// DecodeRecord reads a record's wire form and checks its body and signature list shape. It
// verifies no signature: call Verify with the signers' keys.
func DecodeRecord(b []byte) (Record, error) {
	if len(b) > maxRecordBytes {
		return Record{}, ErrEncoding
	}
	top, err := unbind(b, 3)
	if err != nil {
		return Record{}, err
	}
	rule, ok := recordRules[string(top[0])]
	if !ok {
		return Record{}, ErrRecord
	}
	body, err := unbind(top[1], len(rule.fields)+1)
	if err != nil {
		return Record{}, err
	}
	r := Record{Type: string(top[0]), Scope: string(body[0]), Fields: body[1:]}
	if err := r.checkBody(); err != nil {
		return Record{}, err
	}
	sl, err := unbind(top[2], -1)
	if err != nil || len(sl) == 0 {
		return Record{}, ErrEncoding
	}
	n, err := decInt(sl[0])
	if err != nil || n != uint64(len(sl)-1) || n > uint64(rule.maxSigs) {
		return Record{}, ErrRecord
	}
	for i, e := range sl[1:] {
		p, err := unbind(e, 2)
		if err != nil {
			return Record{}, err
		}
		ref, err := decodeSignerRef(p[0])
		if err != nil {
			return Record{}, err
		}
		if err := r.checkSigner(ref, i); err != nil {
			return Record{}, err
		}
		r.Sigs = append(r.Sigs, Signature{Signer: ref, Sig: p[1]})
	}
	if len(r.Sigs) == 0 && !rule.unsigned {
		return Record{}, ErrRecord
	}
	return r, nil
}

// checkSigner checks that ref may be the record's i-th signer by kind and account.
func (r Record) checkSigner(ref SignerRef, i int) error {
	rule := recordRules[r.Type]
	if i >= rule.maxSigs || !slices.Contains(rule.signers, ref.Kind) {
		return ErrRecord
	}
	if rule.account != "" && ref.ID != string(r.Field(rule.account)) {
		return ErrRecord
	}
	if r.Type == TypeBundle && i == 1 {
		// Only an identity change carries a second signature, by the previous identity key.
		if len(r.Field("cutoffs")) == len(emptyList) || ref.Version == string(r.Field("identity key version")) {
			return ErrRecord
		}
	}
	return nil
}

// Verify checks every signature with the key key returns for its signer. An unsigned record
// of a type Chain core item 5 allows verifies with no signature and authorises nothing.
func (r Record) Verify(key func(SignerRef) (*hybridsig.PublicKey, error)) error {
	body := r.Body()
	for _, s := range r.Sigs {
		pk, err := key(s.Signer)
		if err != nil || pk == nil {
			return ErrSignature
		}
		if pk.Verify(Label(r.Type), bindB(s.Signer.encode(), body), s.Sig) != nil {
			return ErrSignature
		}
	}
	if len(r.Sigs) == 0 && !recordRules[r.Type].unsigned {
		return ErrRecord
	}
	return nil
}

// checkBody checks the type's field count and encodings and its action-field row.
func (r Record) checkBody() error {
	rule, ok := recordRules[r.Type]
	if !ok || len(r.Fields) != len(rule.fields) || r.Scope == "" {
		return ErrRecord
	}
	for i, fd := range rule.fields {
		if err := checkField(fd, r.Fields[i]); err != nil {
			return fmt.Errorf("%w: %s", err, fd.name)
		}
	}
	if err := r.checkActions(rule); err != nil {
		return err
	}
	return r.checkTypeRules()
}

func isEmpty(fd field, b []byte) bool {
	switch fd.kind {
	case kHashes, kCutoffs, kList, kStrings:
		return bytes.Equal(b, emptyList)
	}
	return len(b) == 0
}

func checkField(fd field, b []byte) error {
	switch fd.kind {
	case kID:
		if len(b) == 0 {
			return ErrEncoding
		}
	case kOptID:
	case kInt:
		_, err := decInt(b)
		return err
	case kOptInt:
		if len(b) > 0 {
			_, err := decInt(b)
			return err
		}
	case kHash:
		if len(b) != 32 {
			return ErrEncoding
		}
	case kOptHash:
		if len(b) != 0 && len(b) != 32 {
			return ErrEncoding
		}
	case kHashes:
		_, err := DecodeHashes(b)
		return err
	case kCutoffs:
		_, err := DecodeCutoffs(b)
		return err
	case kFlag:
		if !isFlag(b) {
			return ErrEncoding
		}
	case kEnum:
		if len(b) > 0 && !slices.Contains(fd.enum, string(b)) {
			return ErrEncoding
		}
	case kSignKey:
		if len(b) > 0 {
			if _, err := hybridsig.ParsePublicKey(b); err != nil {
				return ErrEncoding
			}
		}
	case kKEMKey:
		if len(b) > 0 {
			if _, err := xwing.ParsePublicKey(b); err != nil {
				return ErrEncoding
			}
		}
	case kStrings:
		el, err := decList(b)
		if err != nil {
			return err
		}
		for _, e := range el {
			if len(e) == 0 {
				return ErrEncoding
			}
		}
	case kList:
		el, err := decList(b)
		if err != nil {
			return err
		}
		for _, e := range el {
			t, err := unbind(e, len(fd.tuple))
			if err != nil {
				return err
			}
			for j, tf := range fd.tuple {
				if tf.kind == kEnum && len(t[j]) == 0 {
					return ErrEncoding
				}
				if err := checkField(tf, t[j]); err != nil {
					return err
				}
				if (tf.kind == kSignKey || tf.kind == kKEMKey) && len(t[j]) == 0 {
					return ErrEncoding
				}
			}
		}
	}
	return nil
}

// checkActions applies the action-field table: the base fields (IDs, sequence, previous
// hashes, the action itself) are checked by kind; every field the row neither requires nor
// allows must be empty, and every required one filled.
func (r Record) checkActions(rule typeRule) error {
	if rule.actions == nil {
		return nil
	}
	row, ok := rule.actions[string(r.Field(actionField(r.Type)))]
	if !ok {
		return ErrRecord
	}
	for i, fd := range rule.fields {
		switch fd.kind {
		case kID, kInt, kHashes:
			continue // always filled (IDs, sequence) or chain-checked (previous hashes)
		}
		if fd.name == actionField(r.Type) {
			continue
		}
		empty := isEmpty(fd, r.Fields[i])
		switch {
		case slices.Contains(row.req, fd.name):
			if empty {
				return fmt.Errorf("%w: %s must be filled", ErrRecord, fd.name)
			}
		case slices.Contains(row.opt, fd.name):
		default:
			if !empty {
				return fmt.Errorf("%w: %s must be empty", ErrRecord, fd.name)
			}
		}
	}
	return nil
}

// checkTypeRules holds the per-type rules the action table can't say.
func (r Record) checkTypeRules() error {
	bad := func(why string) error { return fmt.Errorf("%w: %s", ErrRecord, why) }
	rule := recordRules[r.Type]
	if rule.actions == nil {
		// With no action table every enum and key field is always filled.
		for i, fd := range rule.fields {
			if (fd.kind == kEnum || fd.kind == kSignKey || fd.kind == kKEMKey) && len(r.Fields[i]) == 0 {
				return bad(fd.name + " must be filled")
			}
		}
	}
	if seqName, ok := sequenceField[r.Type]; ok {
		prev := r.PreviousHashes()
		seq := r.FieldInt(seqName)
		if (seq == 1) != (len(prev) == 0) || seq == 0 {
			return bad("record #1, and only it, has no previous hash")
		}
		if len(prev) > 1 && !r.mayMerge() {
			return bad("only a merge record has several parents")
		}
	}
	switch r.Type {
	case TypeGrant:
		// A group target names its roster head, never empty; an account target names none (EE21).
		if string(r.Field("action")) == "grant" {
			if (string(r.Field("target kind")) == "group") != (len(r.Field("group roster head hash")) == 32) {
				return bad("a group grant, and only it, names a roster head")
			}
		}
	case TypeOrgRoot:
		if string(r.Field("action")) == "re-root" && len(r.PreviousHashes()) < 2 && !isEmpty(field{kind: kStrings}, r.Field("domain list")) {
			return bad("a single-parent re-root lists no domains")
		}
	case TypeChain:
		scope := string(r.Field("scope"))
		if (scope == "group" && len(r.Field("grant head hash")) != 0) || (scope == "calendar" && len(r.Field("roster head hash")) != 0) {
			return bad("a chain record names only its own scope's authority head")
		}
		if isEmpty(field{kind: kList}, r.Field("holder list")) {
			return bad("a chain record names its holders")
		}
		holders, _ := decList(r.Field("holder list"))
		for _, h := range holders {
			t, _ := unbind(h, 4)
			if (string(t[3]) == "yes") != (len(t[2]) == 0) {
				return bad("a pending holder, and only it, has an empty head hash")
			}
		}
	case TypePreviousKey:
		if r.FieldInt("older version") >= r.FieldInt("newer version") {
			return bad("a previous key is older than the version it is sealed to")
		}
	case TypeEnvelope:
		// A skeleton-only envelope has no inbox key and no ciphertext; a sealed one has both.
		sealed := len(r.Field("ciphertext hash")) != 0
		if sealed != (len(r.Field("recipient inbox key version")) != 0) || sealed != (len(r.Field("recipient inbox key fingerprint")) != 0) {
			return bad("an envelope's inbox key and ciphertext go together")
		}
	case TypeKyPostKey, TypeKyPostArrivalKey:
		if r.FieldInt("not-before") >= r.FieldInt("not-after") {
			return bad("a KyPost key's validity is empty")
		}
	}
	return nil
}

// ErrPreviousKey is a previous-key row whose opened key isn't the one its record names.
var ErrPreviousKey = errors.New("contentkey: previous account key doesn't match its signed record")

// CheckPreviousKey checks the older account key an account_previous_keys row opened against
// its verified previous-key record: it must be the record's older public key and, when the
// account's verified bundle chain names that version (bundleKey non-nil), that bundle's key too.
// A migrated account's legacy key is named only by this record (Migration step 2).
func (r Record) CheckPreviousKey(opened *KeyPair, bundleKey []byte) error {
	if r.Type != TypePreviousKey || !bytes.Equal(opened.PublicKey(), r.Field("older public key")) ||
		(bundleKey != nil && !bytes.Equal(opened.PublicKey(), bundleKey)) {
		return ErrPreviousKey
	}
	return nil
}

func (r Record) mayMerge() bool {
	switch r.Type {
	case TypeBundle, TypePins:
		return true
	case TypeChain:
		return string(r.Field("reason")) == "resolve"
	}
	return string(r.Field("action")) == "re-anchor" || (r.Type == TypeOrgRoot && string(r.Field("action")) == "re-root")
}
