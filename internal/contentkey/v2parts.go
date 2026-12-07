package contentkey

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/Busnes-app/ky-primitives/xwing"
)

// PartKind is a part's place in a calendar object's sealed column (EE4).
type PartKind byte

const (
	PartBase  PartKind = 1 // a whole body container ("KYB2")
	PartPatch PartKind = 2 // operations on named content properties
)

// maxParts bounds a decoded part list.
const maxParts = 64

func canonicalKeyID(id string) bool {
	b, err := hex.DecodeString(id)
	return err == nil && len(b) == 16 && hex.EncodeToString(b) == id
}

// WorkerKey is the fresh AES key one worker run seals its parts under (EE4). It is wrapped once
// per calendar to that calendar's public key and never stored unwrapped.
type WorkerKey struct {
	ID  string // 16 random bytes, hex
	key [SeedBytes]byte
}

// NewWorkerKey makes a worker run's key.
func NewWorkerKey() (*WorkerKey, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	key, err := random()
	return &WorkerKey{ID: hex.EncodeToString(id), key: key}, err
}

// Format v2's sealed parts and envelopes (E2EE spec EE4(1), (3), (4) and EE8). Every AAD binds
// org_id beside v1's global IDs; a part names its key reference and provenance, both bound;
// trust comes from the key reference, never the label. v2 uses ky-primitives xwing's own
// envelope (version byte included), so no v1 framing adapter applies.

// Key references a v2 part can name (EE4(3)).
const (
	RefCalendar = "calendar" // the calendar key version's AES key
	RefWorker   = "worker"   // a worker key wrapped to a calendar key version
	RefInbox    = "inbox"    // an account's scheduling inbox key version (an envelope's content)
)

// Provenances a v2 part can carry (EE4(4)). A label is a display hint, never trust.
var Provenances = []string{"client", "mail", "booking", "feed", "room", "meeting"}

// Info strings and AAD prefixes of format v2.
const (
	infoV2WorkerKey = "kycalendar/e2ee/v2/worker-key"
	infoV2Envelope  = "kycalendar/e2ee/v2/envelope"
	infoV2Comment   = "kycalendar/e2ee/v2/comment"
	aadV2Part       = "kycalendar/e2ee/v2/part"
)

// PartV2 is one sealed part of a v2 calendar object. Everything but Sealed is readable and
// bound into the AAD with the org, calendar and object.
type PartV2 struct {
	Kind       PartKind
	KeepAlarms bool
	Seq        uint64
	Ref        string // RefCalendar, RefWorker or RefInbox
	KeyVersion uint64 // calendar key version (a worker key's too), or the inbox key version
	WorkerKey  string // hex ID for RefWorker, else ""
	Provenance string
	Label      string // a patch's operation, property and component key; never a value
	Sealed     []byte
}

func (p PartV2) aad(org, calendarID, uid string) []byte {
	keep := "0"
	if p.KeepAlarms {
		keep = "1"
	}
	return bindB(s2b(aadV2Part), s2b(org), s2b(calendarID), s2b(uid), encInt(uint64(p.Kind)), s2b(keep),
		encInt(p.Seq), s2b(p.Ref), encInt(p.KeyVersion), s2b(p.WorkerKey), s2b(p.Provenance), s2b(p.Label))
}

func s2b(v string) []byte { return []byte(v) }

func (p PartV2) check(org string) error {
	switch {
	case org == "":
		return errors.New("contentkey: a v2 part binds its org")
	case p.Kind != PartBase && p.Kind != PartPatch:
		return fmt.Errorf("contentkey: part kind %d", p.Kind)
	case p.Kind == PartBase && p.Label != "":
		return errors.New("contentkey: a base has no label")
	case p.Kind == PartPatch && (p.Label == "" || p.KeepAlarms):
		return errors.New("contentkey: a patch needs a label and keeps no alarms")
	case len(p.Label) > 255:
		return errors.New("contentkey: label too long")
	case p.WorkerKey != "" && !canonicalKeyID(p.WorkerKey):
		return errors.New("contentkey: worker key ID must be 32 lowercase hex characters")
	case !slices.Contains(Provenances, p.Provenance):
		return errors.New("contentkey: unknown provenance")
	case (p.Ref == RefWorker) != (p.WorkerKey != ""):
		return errors.New("contentkey: a worker part, and only it, names its worker key")
	case p.Ref != RefCalendar && p.Ref != RefWorker && p.Ref != RefInbox:
		return errors.New("contentkey: unknown key reference")
	}
	return nil
}

// Untrusted reports a part whose writer the key reference can't name: anyone with a worker or
// inbox public key, the server included, could have sealed it, whatever its label says (EE4(4)).
// A calendar-key part's trust is its base's sealed trust map (EE4(5)).
func (p PartV2) Untrusted() bool { return p.Ref != RefCalendar }

// SealV2 seals plaintext as p of object uid under c's AES key, in org.
func (c *CalendarKey) SealV2(org string, p PartV2, uid string, plaintext []byte) (PartV2, error) {
	p.Ref, p.KeyVersion, p.WorkerKey = RefCalendar, uint64(c.version), ""
	if err := p.check(org); err != nil {
		return PartV2{}, err
	}
	sealed, err := sealAES(c.aes, p.aad(org, c.calendarID, uid), plaintext)
	p.Sealed = sealed
	return p, err
}

// OpenV2 opens a calendar-key or worker-key part of object uid in org. c must be the version
// p names; workerKey returns a worker key's v2 wrap by ID.
func (c *CalendarKey) OpenV2(org string, p PartV2, uid string, workerKey func(id string) ([]byte, error)) ([]byte, error) {
	if p.check(org) != nil || p.KeyVersion != uint64(c.version) || p.Ref == RefInbox {
		return nil, ErrOpen
	}
	key := c.aes
	if p.Ref == RefWorker {
		wrapped, err := workerKey(p.WorkerKey)
		if err != nil {
			return nil, err
		}
		w, err := c.OpenWorkerKeyV2(org, p.WorkerKey, wrapped)
		if err != nil {
			return nil, err
		}
		key = w.key
	}
	return openAES(key, p.aad(org, c.calendarID, uid), p.Sealed)
}

func workerKeyAADV2(org, calendarID string, version uint64, id string) []byte {
	return bindB(s2b(org), s2b(calendarID), encInt(version), s2b(id))
}

// WrapForV2 seals w to version of calendarID's public key in org.
func (w *WorkerKey) WrapForV2(org, calendarID string, version uint32, calendarPublicKey []byte) ([]byte, error) {
	pub, err := parsePublicKey(calendarPublicKey)
	if err != nil {
		return nil, err
	}
	return xwing.Seal(pub, s2b(infoV2WorkerKey), workerKeyAADV2(org, calendarID, uint64(version), w.ID), w.key[:])
}

// OpenWorkerKeyV2 opens worker key id's v2 wrap with c.
func (c *CalendarKey) OpenWorkerKeyV2(org, id string, wrapped []byte) (*WorkerKey, error) {
	key, err := xwing.Open(c.pair.priv, s2b(infoV2WorkerKey), workerKeyAADV2(org, c.calendarID, uint64(c.version), id), wrapped)
	if err != nil || len(key) != SeedBytes {
		return nil, ErrOpen
	}
	w := &WorkerKey{ID: id}
	copy(w.key[:], key)
	return w, nil
}

// SealV2 seals plaintext as p of object uid in calendarID under w, wrapped to version: a
// worker write in org. The part is untrusted whatever its provenance.
func (w *WorkerKey) SealV2(org string, p PartV2, calendarID string, version uint32, uid string, plaintext []byte) (PartV2, error) {
	p.Ref, p.KeyVersion, p.WorkerKey = RefWorker, uint64(version), w.ID
	if err := p.check(org); err != nil {
		return PartV2{}, err
	}
	sealed, err := sealAES(w.key, p.aad(org, calendarID, uid), plaintext)
	p.Sealed = sealed
	return p, err
}

// ---- envelopes (EE8) ----

// Envelope holds EE8's envelope AAD fields after org_id. Inbox fields are empty for a
// skeleton-only envelope, sender fields for mail.
type Envelope struct {
	Org, SenderAccount        string
	SenderBundleHash          []byte
	RecipientAccount          string
	InboxKeyVersion           uint64 // 0: skeleton-only
	InboxKeyFingerprint       []byte
	Method, UID, RecurrenceID string
	Sequence                  uint64
	DTStamp, Provenance       string
	SkeletonHash              []byte
	MessageID, Completes      string
}

func sum(b []byte) []byte { h := sha256.Sum256(b); return h[:] }

// SkeletonHash is the SHA-256 of an envelope's readable skeleton bytes as sent (EE8).
func SkeletonHash(skeleton []byte) []byte { return sum(skeleton) }

// InboxKeyFingerprint is the SHA-256 of an inbox public key's encoding, the envelope field that
// pins which inbox key version the sender sealed to.
func InboxKeyFingerprint(inboxPublicKey []byte) []byte { return sum(inboxPublicKey) }

func optInt(n uint64) []byte {
	if n == 0 {
		return nil
	}
	return encInt(n)
}

func (e Envelope) fields() [][]byte {
	return [][]byte{s2b(e.SenderAccount), e.SenderBundleHash, s2b(e.RecipientAccount), optInt(e.InboxKeyVersion),
		e.InboxKeyFingerprint, s2b(e.Method), s2b(e.UID), s2b(e.RecurrenceID), encInt(e.Sequence), s2b(e.DTStamp),
		s2b(e.Provenance), e.SkeletonHash, s2b(e.MessageID), s2b(e.Completes)}
}

// AAD is the envelope's HPKE AAD, bind(org_id, …): no ciphertext hash, which exists only after
// sealing and is signed instead.
func (e Envelope) AAD() []byte { return bindB(append([][]byte{s2b(e.Org)}, e.fields()...)...) }

// Record returns the unsigned envelope record for ciphertext ct (nil for skeleton-only); sign
// it with the sender's device key, or leave it unsigned for mail (Chain core item 5).
func (e Envelope) Record(ct []byte) (Record, error) {
	var ch []byte
	if ct != nil {
		ch = sum(ct)
	}
	return NewRecord(TypeEnvelope, e.Org, append(e.fields(), ch)...)
}

// envelopeOf rebuilds the AAD fields from a decoded envelope record.
func envelopeOf(r Record) Envelope {
	return Envelope{Org: r.Scope, SenderAccount: string(r.Fields[0]), SenderBundleHash: r.Fields[1],
		RecipientAccount: string(r.Fields[2]), InboxKeyVersion: r.FieldInt("recipient inbox key version"),
		InboxKeyFingerprint: r.Fields[4], Method: string(r.Fields[5]), UID: string(r.Fields[6]),
		RecurrenceID: string(r.Fields[7]), Sequence: r.FieldInt("SEQUENCE"), DTStamp: string(r.Fields[9]),
		Provenance: string(r.Fields[10]), SkeletonHash: r.Fields[11], MessageID: string(r.Fields[12]),
		Completes: string(r.Fields[13])}
}

// SealEnvelope seals content to the recipient's inbox public key under e's AAD, setting e's
// inbox version and fingerprint, and returns the unsigned record and the ciphertext.
func SealEnvelope(e Envelope, inboxVersion uint64, inboxPublicKey, content []byte) (Record, []byte, error) {
	pub, err := parsePublicKey(inboxPublicKey)
	if err != nil {
		return Record{}, nil, err
	}
	e.InboxKeyVersion, e.InboxKeyFingerprint = inboxVersion, InboxKeyFingerprint(inboxPublicKey)
	ct, err := xwing.Seal(pub, s2b(infoV2Envelope), e.AAD(), content)
	if err != nil {
		return Record{}, nil, err
	}
	r, err := e.Record(ct)
	return r, ct, err
}

// OpenEnvelope opens a sealed envelope's ciphertext with the recipient's inbox key: the
// record must name the ciphertext's hash, and the AAD binds the key's fingerprint. The caller verifies the
// record's signature (or treats it as unsigned) first.
func OpenEnvelope(inbox *KeyPair, r Record, ct []byte) ([]byte, error) {
	if r.Type != TypeEnvelope || !bytes.Equal(r.Field("ciphertext hash"), sum(ct)) {
		return nil, ErrOpen
	}
	out, err := xwing.Open(inbox.priv, s2b(infoV2Envelope), envelopeOf(r).AAD(), ct)
	if err != nil {
		return nil, ErrOpen
	}
	return out, nil
}

// InboxPart is the part a delivery stores for an envelope's content: its key reference is the
// inbox key version, so it is untrusted until a client re-seals it as a fold (EE8).
func InboxPart(r Record, ct []byte, seq uint64) PartV2 {
	return PartV2{Kind: PartBase, Seq: seq, Ref: RefInbox, KeyVersion: r.FieldInt("recipient inbox key version"),
		Provenance: "client", Sealed: ct}
}

// ---- replies (EE8) ----

// CommentAAD is a reply COMMENT's HPKE AAD.
func CommentAAD(org, attendee, organizer, uid, recurrenceID string, sequence uint64, dtstamp string) []byte {
	return bindB(s2b(org), s2b(attendee), s2b(organizer), s2b(uid), s2b(recurrenceID), encInt(sequence), s2b(dtstamp))
}

// SealComment seals a reply's COMMENT to the organizer's inbox key and returns the ciphertext
// and its hash, the reply signature's comment hash.
func SealComment(organizerInbox []byte, aad, comment []byte) (ct, hash []byte, err error) {
	pub, err := parsePublicKey(organizerInbox)
	if err != nil {
		return nil, nil, err
	}
	ct, err = xwing.Seal(pub, s2b(infoV2Comment), aad, comment)
	if err != nil {
		return nil, nil, err
	}
	return ct, sum(ct), nil
}

// OpenComment opens a COMMENT whose hash the verified reply record names.
func OpenComment(inbox *KeyPair, reply Record, ct []byte) ([]byte, error) {
	if reply.Type != TypeReply || !bytes.Equal(reply.Field("comment hash"), sum(ct)) {
		return nil, ErrOpen
	}
	aad := CommentAAD(reply.Scope, string(reply.Field("attendee account")), string(reply.Field("organizer account")),
		string(reply.Field("UID")), string(reply.Field("RECURRENCE-ID")), reply.FieldInt("SEQUENCE"), string(reply.Field("DTSTAMP")))
	out, err := xwing.Open(inbox.priv, s2b(infoV2Comment), aad, ct)
	if err != nil {
		return nil, ErrOpen
	}
	return out, nil
}

// ReplyFlagged reports a reply whose signed PARTSTAT differs from the skeleton's, which the
// client flags as tampering (EE8).
func ReplyFlagged(reply Record, skeletonPartstat string) bool {
	return string(reply.Field("PARTSTAT")) != skeletonPartstat
}

// ---- v2 part list encoding ("KCP2", EE4) ----

var partsV2Magic = []byte("KCP2")

// maxPartV2SealedBytes bounds one sealed part's ciphertext in a KCP2 list before copying.
const maxPartV2SealedBytes = 2 << 20

const (
	refCodeCalendar byte = 1
	refCodeWorker   byte = 2
	refCodeInbox    byte = 3
)

// ErrPartsV2 is a malformed format v2 part list.
var ErrPartsV2 = errors.New("contentkey: malformed v2 part list")

// IsPartsV2 reports whether b starts with the format v2 part list magic ("KCP2").
func IsPartsV2(b []byte) bool { return len(b) >= len(partsV2Magic) && bytes.Equal(b[:4], partsV2Magic) }

func encodeRefCode(ref string) (byte, bool) {
	switch ref {
	case RefCalendar:
		return refCodeCalendar, true
	case RefWorker:
		return refCodeWorker, true
	case RefInbox:
		return refCodeInbox, true
	}
	return 0, false
}

func decodeRefCode(c byte) (string, bool) {
	switch c {
	case refCodeCalendar:
		return RefCalendar, true
	case refCodeWorker:
		return RefWorker, true
	case refCodeInbox:
		return RefInbox, true
	}
	return "", false
}

func (p PartV2) checkWire() error {
	if err := p.check("_"); err != nil {
		return err
	}
	if p.KeyVersion == 0 {
		return errors.New("contentkey: v2 part key version must be at least 1")
	}
	if len(p.Sealed) == 0 || len(p.Sealed) > maxPartV2SealedBytes {
		return errors.New("contentkey: v2 part sealed bytes out of range")
	}
	if len(p.Provenance) > 255 || len(p.Label) > 255 {
		return errors.New("contentkey: v2 part header field too long")
	}
	return nil
}

// EncodePartsV2 encodes a format v2 part list ("KCP2"): magic, u16 count, then per part:
// kind(u8), flags(u8), seq(u64), ref(u8), key_version(u64), provenance_len(u8)||provenance,
// label_len(u8)||label, worker_key_id_len(u8)||worker_key_id, sealed_len(u32)||sealed.
func EncodePartsV2(parts []PartV2) ([]byte, error) {
	if len(parts) > maxParts {
		return nil, fmt.Errorf("contentkey: %d v2 parts", len(parts))
	}
	b := append([]byte(nil), partsV2Magic...)
	b = binary.BigEndian.AppendUint16(b, uint16(len(parts)))
	seen := make(map[uint64]bool, len(parts))
	for _, p := range parts {
		if err := p.checkWire(); err != nil {
			return nil, err
		}
		if seen[p.Seq] {
			return nil, fmt.Errorf("contentkey: sequence number %d used twice", p.Seq)
		}
		seen[p.Seq] = true
		rc, ok := encodeRefCode(p.Ref)
		if !ok {
			return nil, ErrPartsV2
		}
		var wid []byte
		if p.WorkerKey != "" {
			var err error
			wid, err = hex.DecodeString(p.WorkerKey)
			if err != nil || len(wid) != 16 || hex.EncodeToString(wid) != p.WorkerKey {
				return nil, errors.New("contentkey: worker key ID")
			}
		}
		flags := byte(0)
		if p.KeepAlarms {
			flags = 1
		}
		b = append(b, byte(p.Kind), flags)
		b = binary.BigEndian.AppendUint64(b, p.Seq)
		b = append(b, rc)
		b = binary.BigEndian.AppendUint64(b, p.KeyVersion)
		b = append(b, byte(len(p.Provenance)))
		b = append(b, p.Provenance...)
		b = append(b, byte(len(p.Label)))
		b = append(b, p.Label...)
		b = append(b, byte(len(wid)))
		b = append(b, wid...)
		b = binary.BigEndian.AppendUint32(b, uint32(len(p.Sealed)))
		b = append(b, p.Sealed...)
	}
	return b, nil
}

// DecodePartsV2 reads EncodePartsV2's bytes. Any unknown magic, malformed header, duplicate seq,
// unknown ref/provenance, out-of-range length or trailing bytes is refused.
func DecodePartsV2(b []byte) ([]PartV2, error) {
	if !IsPartsV2(b) || len(b) < 6 {
		return nil, ErrPartsV2
	}
	n := int(binary.BigEndian.Uint16(b[4:6]))
	if n > maxParts {
		return nil, ErrPartsV2
	}
	b = b[6:]
	take := func(k int) ([]byte, bool) {
		if k < 0 || len(b) < k {
			return nil, false
		}
		out := b[:k]
		b = b[k:]
		return out, true
	}
	parts := make([]PartV2, 0, n)
	seen := make(map[uint64]bool, n)
	for range n {
		head, ok := take(20) // kind(1)+flags(1)+seq(8)+ref(1)+key_version(8)+prov_len(1)
		if !ok {
			return nil, ErrPartsV2
		}
		if head[1] > 1 {
			return nil, ErrPartsV2
		}
		ref, ok := decodeRefCode(head[10])
		if !ok {
			return nil, ErrPartsV2
		}
		p := PartV2{
			Kind:       PartKind(head[0]),
			KeepAlarms: head[1] == 1,
			Seq:        binary.BigEndian.Uint64(head[2:10]),
			Ref:        ref,
			KeyVersion: binary.BigEndian.Uint64(head[11:19]),
		}
		if seen[p.Seq] {
			return nil, ErrPartsV2
		}
		seen[p.Seq] = true
		prov, ok := take(int(head[19]))
		if !ok {
			return nil, ErrPartsV2
		}
		p.Provenance = string(prov)
		labelLen, ok := take(1)
		if !ok {
			return nil, ErrPartsV2
		}
		label, ok := take(int(labelLen[0]))
		if !ok {
			return nil, ErrPartsV2
		}
		p.Label = string(label)
		widLen, ok := take(1)
		if !ok || (widLen[0] != 0 && widLen[0] != 16) {
			return nil, ErrPartsV2
		}
		wid, ok := take(int(widLen[0]))
		if !ok {
			return nil, ErrPartsV2
		}
		if len(wid) == 16 {
			p.WorkerKey = hex.EncodeToString(wid)
		}
		sizeBytes, ok := take(4)
		if !ok {
			return nil, ErrPartsV2
		}
		sz := binary.BigEndian.Uint32(sizeBytes)
		if sz == 0 || sz > maxPartV2SealedBytes {
			return nil, ErrPartsV2
		}
		sealed, ok := take(int(sz))
		if !ok {
			return nil, ErrPartsV2
		}
		p.Sealed = append([]byte(nil), sealed...)
		if p.checkWire() != nil {
			return nil, ErrPartsV2
		}
		parts = append(parts, p)
	}
	if len(b) != 0 {
		return nil, ErrPartsV2
	}
	return parts, nil
}
