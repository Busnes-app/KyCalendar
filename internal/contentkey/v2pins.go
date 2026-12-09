package contentkey

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"maps"
	"slices"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// The pin store (E2EE spec "Launch trust", Signed records "Sealed state", Chain core item 3
// "Convergent state"): one delta chain per account, each payload sealed under the account key
// and named by a signed `pins` record. Readers fold each record's own changes onto the join of
// its parents' computed states, never onto a writer's claimed snapshot.

// ErrPins is a refused pin-store payload: a malformed or non-canonical encoding, a payload over
// its cap, a checkpoint whose state isn't the reader's computed join, or a payload the record
// doesn't name.
var ErrPins = errors.New("contentkey: invalid pin store payload")

const (
	pinsInfo           = "kycalendar/e2ee/v2/pins"
	maxPinDelta        = 1 << 20 // decrypted delta bytes
	maxPinChanges      = 1024
	maxPinCheckpoint   = 64 << 20
	maxPinStateEntries = 65536
	maxPinEvidence     = 1 << 20 // one evidence item's bytes
)

// Pin entry namespaces and their key field counts after the namespace (Signed records).
const (
	PinEventCalendar   = "event-calendar"
	PinContact         = "contact"
	PinContactChoice   = "contact-choice"
	PinHWM             = "hwm"
	PinVerified        = "verified"
	PinBlock           = "block"
	PinOrgPolicy       = "org-policy"
	PinOrgRoot         = "org-root-pin"
	PinOrgRootChoice   = "org-root-choice"
	PinDefaultCalendar = "default-calendar"
)

var pinArity = map[string]int{
	PinEventCalendar: 2, PinContact: 3, PinContactChoice: 4, PinHWM: 2, PinVerified: 3,
	PinBlock: 2, PinOrgPolicy: 1, PinOrgRoot: 3, PinOrgRootChoice: 4, PinDefaultCalendar: 1,
}

// PinMode is how a reader may use a pins record, decided by its signer's standing at the
// record's chain position (Chain core item 4).
type PinMode int

const (
	PinFull    PinMode = iota // an authorised device at this position
	PinNarrow                 // an ended authority: only monotonic narrowing changes count
	PinRefused                // never folded (a post-cutoff or void-authority checkpoint, a refused record)
)

// PinEvidence is one evidence item: kind `head` (bind(chain ID, encoded head record)) or
// `choice` (bind(entry key, displayed value, observed state root)).
type PinEvidence struct {
	Kind  string
	Bytes []byte
}

// Hash is SHA-256(bind(kind, bytes)).
func (e PinEvidence) Hash() [32]byte { return sha256.Sum256(bindB([]byte(e.Kind), e.Bytes)) }

// PinChange is one change of a delta, or one state entry of a checkpoint (Op empty).
type PinChange struct {
	Key      []byte // bind(namespace, fields...)
	Op       string // "set" or "clear"
	Value    []byte
	Evidence [][32]byte
}

// PinPayload is a decrypted pins payload: a delta, or a checkpoint when Checkpoint is set.
type PinPayload struct {
	Checkpoint bool
	Changes    []PinChange   // a delta's changes, or a checkpoint's state entries
	Evidence   []PinEvidence // the evidence table
	Covered    [][32]byte    // checkpoint only
	Authority  [][]byte      // checkpoint only: bind(chain ID, head hash)
	Root       [32]byte      // checkpoint only
}

// PinKey is an entry key: bind(namespace, fields...).
func PinKey(ns string, fields ...[]byte) []byte {
	return bindB(append([][]byte{[]byte(ns)}, fields...)...)
}

// CandidateRoot is SHA-256(bind("kycalendar/e2ee/v2/candidates", account ID, sorted
// candidate tuples)); for the org root the account ID is the org ID.
func CandidateRoot(account string, tuples [][]byte) [32]byte {
	return sha256.Sum256(bindB([]byte("kycalendar/e2ee/v2/candidates"), []byte(account), mustList(tuples...)))
}

// IdentityTuple is a contact candidate tuple, bind(identity key version, identity public key).
func IdentityTuple(version uint64, key []byte) []byte { return bindB(encInt(version), key) }

// --- encoding ---

func parsePinKey(b []byte) (string, [][]byte, error) {
	first, ok := firstField(b)
	ns := string(first)
	n, known := pinArity[ns]
	if !ok || !known {
		return "", nil, ErrPins
	}
	f, err := unbind(b, n+1)
	if err != nil {
		return "", nil, ErrPins
	}
	f = f[1:]
	okID := func(b []byte) bool { return len(b) > 0 }
	okHash := func(b []byte) bool { return len(b) == 32 }
	okIdentity := func(ver, key []byte) bool {
		_, e1 := decInt(ver)
		_, e2 := hybridsig.ParsePublicKey(key)
		return e1 == nil && e2 == nil
	}
	okRoot := func(chain, genesis []byte) bool { // both empty: "no root"
		if len(chain) == 0 && len(genesis) == 0 {
			return true
		}
		c, err := unbind(chain, 2)
		return err == nil && validChainID(chain) && string(c[0]) == "org-root" && okHash(genesis)
	}
	valid := false
	switch ns {
	case PinEventCalendar:
		valid = okID(f[0]) && okID(f[1])
	case PinContact, PinVerified:
		valid = okID(f[0]) && okIdentity(f[1], f[2])
	case PinContactChoice:
		valid = okID(f[0]) && okHash(f[1]) && okIdentity(f[2], f[3])
	case PinHWM:
		valid = validChainID(f[0]) && okHash(f[1])
	case PinBlock:
		valid = okID(f[0]) && okHash(f[1])
	case PinOrgPolicy, PinDefaultCalendar:
		valid = okID(f[0])
	case PinOrgRoot:
		valid = okID(f[0]) && okRoot(f[1], f[2])
	case PinOrgRootChoice:
		valid = okID(f[0]) && okHash(f[1]) && okRoot(f[2], f[3])
	}
	if !valid {
		return "", nil, ErrPins
	}
	return ns, f, nil
}

// firstField is b's first bound field, read without splitting the rest.
func firstField(b []byte) ([]byte, bool) {
	if len(b) < 4 {
		return nil, false
	}
	l := binary.BigEndian.Uint32(b)
	if uint64(l) > uint64(len(b)-4) {
		return nil, false
	}
	return b[4 : 4+l], true
}

// pinList is decList with its count checked against max before any element is split, so a
// served payload's work is bounded by its caps, not its size.
func pinList(b []byte, max int) ([][]byte, error) {
	c, ok := firstField(b)
	if !ok {
		return nil, ErrPins
	}
	n, err := decInt(c)
	if err != nil || max < 0 || n > maxPinStateEntries || n > uint64(max) {
		return nil, ErrPins
	}
	f, err := unbind(b, int(n)+1)
	if err != nil {
		return nil, ErrPins
	}
	el := f[1:]
	for i := 1; i < len(el); i++ {
		if bytes.Compare(el[i-1], el[i]) >= 0 {
			return nil, ErrPins
		}
	}
	return el, nil
}

// pinHashes is DecodeHashes through pinList.
func pinHashes(b []byte) ([][32]byte, error) {
	el, err := pinList(b, maxPinStateEntries)
	if err != nil {
		return nil, err
	}
	out := make([][32]byte, len(el))
	for i, e := range el {
		if len(e) != 32 {
			return nil, ErrPins
		}
		out[i] = [32]byte(e)
	}
	return out, nil
}

// checkPinValue checks a change's value (state is a checkpoint entry's value) for ns.
func checkPinValue(ns string, f [][]byte, op string, v []byte, state bool) error {
	bad := ErrPins
	if op == "clear" {
		if ns == PinContactChoice || ns == PinOrgRootChoice {
			if l, err := pinHashes(v); err != nil || len(l) == 0 {
				return bad
			}
			return nil
		}
		if len(v) != 0 {
			return bad
		}
		return nil
	}
	switch ns {
	case PinEventCalendar, PinDefaultCalendar:
		if len(v) == 0 {
			return bad
		}
	case PinContact:
		if l, err := pinHashes(v); err != nil || len(l) == 0 {
			return bad
		}
	case PinContactChoice, PinOrgRootChoice:
		if !state {
			if len(v) != 0 {
				return bad
			}
			return nil
		}
		if _, _, err := decodeTags(v); err != nil {
			return bad
		}
	case PinHWM:
		x, err := unbind(v, 1)
		if err != nil {
			return bad
		}
		if _, err := decInt(x[0]); err != nil {
			return bad
		}
	case PinVerified:
		x, err := unbind(v, 1)
		if err != nil || len(x[0]) != 32 {
			return bad
		}
	case PinBlock:
		el, err := pinList(v, maxPinStateEntries)
		if err != nil || len(el) == 0 {
			return bad
		}
		root := CandidateRoot(string(f[0]), el)
		for _, t := range el {
			x, err := unbind(t, 2)
			if err != nil {
				return bad
			}
			if _, err := decInt(x[0]); err != nil {
				return bad
			}
			if _, err := hybridsig.ParsePublicKey(x[1]); err != nil {
				return bad
			}
		}
		if !bytes.Equal(root[:], f[1]) { // a block names its own candidate set
			return bad
		}
	case PinOrgPolicy:
		if !slices.Contains(enumPolicy, string(v)) {
			return bad
		}
	case PinOrgRoot:
		if len(v) != 0 {
			return bad
		}
	}
	return nil
}

func decodeTags(v []byte) (added, removed [][32]byte, err error) {
	x, err := unbind(v, 2)
	if err != nil {
		return nil, nil, ErrPins
	}
	if added, err = pinHashes(x[0]); err != nil {
		return nil, nil, ErrPins
	}
	if removed, err = pinHashes(x[1]); err != nil {
		return nil, nil, ErrPins
	}
	return added, removed, nil
}

func encodeTags(added, removed map[[32]byte]bool) []byte {
	a, _ := EncodeHashes(slices.Collect(maps.Keys(added))...)
	r, _ := EncodeHashes(slices.Collect(maps.Keys(removed))...)
	return bindB(a, r)
}

func (c PinChange) encode(state bool) []byte {
	refs, _ := EncodeHashes(c.Evidence...)
	if state {
		return bindB(c.Key, c.Value, refs)
	}
	return bindB(c.Key, []byte(c.Op), c.Value, refs)
}

func encodeEvidence(ev []PinEvidence) []byte {
	el := make([][]byte, len(ev))
	for i, e := range ev {
		h := e.Hash()
		el[i] = bindB(h[:], []byte(e.Kind), e.Bytes)
	}
	return mustList(el...)
}

func encodeChanges(cs []PinChange, state bool) ([]byte, error) {
	el := make([][]byte, len(cs))
	for i, c := range cs {
		el[i] = c.encode(state)
	}
	return encList(el)
}

// Encode is the payload's canonical plaintext. It refuses what DecodePins would.
func (p PinPayload) Encode() ([]byte, error) {
	changes, err := encodeChanges(p.Changes, p.Checkpoint)
	if err != nil {
		return nil, ErrPins
	}
	var b []byte
	if p.Checkpoint {
		cov, err1 := EncodeHashes(p.Covered...)
		auth, err2 := encList(p.Authority)
		if err1 != nil || err2 != nil {
			return nil, ErrPins
		}
		b = bindB([]byte("checkpoint"), cov, auth, changes, encodeEvidence(p.Evidence), p.Root[:])
	} else {
		b = bindB([]byte("delta"), changes, encodeEvidence(p.Evidence))
	}
	if _, err := DecodePins(b); err != nil {
		return nil, err
	}
	return b, nil
}

// DecodePins reads a decrypted payload strictly: one encoding per meaning, caps checked
// before anything is allocated per element, every evidence reference present in the table and
// every table item referenced.
func DecodePins(b []byte) (*PinPayload, error) {
	if len(b) > maxPinCheckpoint {
		return nil, ErrPins
	}
	kind, _ := firstField(b)
	p := &PinPayload{}
	var changes, evidence []byte
	switch string(kind) {
	case "delta":
		if len(b) > maxPinDelta {
			return nil, ErrPins
		}
		top, err := unbind(b, 3)
		if err != nil {
			return nil, ErrPins
		}
		changes, evidence = top[1], top[2]
	case "checkpoint":
		top, err := unbind(b, 6)
		if err != nil {
			return nil, ErrPins
		}
		p.Checkpoint = true
		if p.Covered, err = pinHashes(top[1]); err != nil {
			return nil, ErrPins
		}
		if p.Authority, err = pinList(top[2], maxPinStateEntries); err != nil {
			return nil, ErrPins
		}
		for _, a := range p.Authority {
			x, err := unbind(a, 2)
			if err != nil || !validChainID(x[0]) || len(x[1]) != 32 {
				return nil, ErrPins
			}
		}
		if len(top[5]) != 32 {
			return nil, ErrPins
		}
		copy(p.Root[:], top[5])
		changes, evidence = top[3], top[4]
	default:
		return nil, ErrPins
	}
	limit := maxPinChanges
	if p.Checkpoint {
		limit = maxPinStateEntries
	}
	cs, err := pinList(changes, limit)
	if err != nil {
		return nil, ErrPins
	}
	evs, err := pinList(evidence, maxPinStateEntries)
	if err != nil {
		return nil, ErrPins
	}
	table := map[[32]byte]bool{}
	for _, e := range evs {
		x, err := unbind(e, 3)
		if err != nil || len(x[0]) != 32 || len(x[2]) > maxPinEvidence {
			return nil, ErrPins
		}
		ev := PinEvidence{Kind: string(x[1]), Bytes: x[2]}
		if h := ev.Hash(); !bytes.Equal(h[:], x[0]) || checkEvidence(ev) != nil {
			return nil, ErrPins
		}
		table[ev.Hash()] = false
		p.Evidence = append(p.Evidence, ev)
	}
	var prevKey []byte
	for _, c := range cs {
		n := 4
		if p.Checkpoint {
			n = 3
		}
		x, err := unbind(c, n)
		if err != nil {
			return nil, ErrPins
		}
		ch := PinChange{Key: x[0], Value: x[n-2]}
		if !p.Checkpoint {
			ch.Op = string(x[1])
			if ch.Op != "set" && ch.Op != "clear" {
				return nil, ErrPins
			}
		}
		// At most one change per key: the list sorts by key first, so equal keys are adjacent.
		if prevKey != nil && bytes.Equal(prevKey, ch.Key) {
			return nil, ErrPins
		}
		prevKey = ch.Key
		ns, f, err := parsePinKey(ch.Key)
		if err != nil {
			return nil, err
		}
		op := ch.Op
		if p.Checkpoint {
			op = "set"
		}
		if err := checkPinValue(ns, f, op, ch.Value, p.Checkpoint); err != nil {
			return nil, err
		}
		if ch.Evidence, err = pinHashes(x[n-1]); err != nil {
			return nil, ErrPins
		}
		for _, h := range ch.Evidence {
			if _, ok := table[h]; !ok {
				return nil, ErrPins
			}
			table[h] = true
		}
		p.Changes = append(p.Changes, ch)
	}
	for _, used := range table {
		if !used {
			return nil, ErrPins
		}
	}
	return p, nil
}

func checkEvidence(e PinEvidence) error {
	switch e.Kind {
	case "head":
		x, err := unbind(e.Bytes, 2)
		if err != nil || !validChainID(x[0]) {
			return ErrPins
		}
		if _, err := DecodeRecord(x[1]); err != nil {
			return ErrPins
		}
	case "choice":
		x, err := unbind(e.Bytes, 3)
		if err != nil || len(x[2]) != 32 {
			return ErrPins
		}
		if _, _, err := parsePinKey(x[0]); err != nil {
			return ErrPins
		}
	default:
		return ErrPins
	}
	return nil
}

// HeadEvidence is a `head` evidence item: the head record only; its ancestry comes from the
// reader's synced chain store.
func HeadEvidence(chainID []byte, head Record) PinEvidence {
	return PinEvidence{Kind: "head", Bytes: bindB(chainID, head.Encode())}
}

// ChoiceEvidence is a `choice` evidence item: its hash is the choice's tag.
func ChoiceEvidence(key, displayed []byte, observedRoot [32]byte) PinEvidence {
	return PinEvidence{Kind: "choice", Bytes: bindB(key, displayed, observedRoot[:])}
}

// --- sealing ---

func pinsAAD(org, account string, keyVersion, seq uint64) []byte {
	return bindB([]byte(org), []byte(account), encInt(keyVersion), encInt(seq))
}

// SealPins seals a payload to the account key; the `pins` record names SHA-256 of the result.
func SealPins(accountPub []byte, org, account string, keyVersion, seq uint64, plaintext []byte) ([]byte, [32]byte, error) {
	pub, err := parsePublicKey(accountPub)
	if err != nil {
		return nil, [32]byte{}, err
	}
	sealed, err := sealTo(pub, pinsInfo, pinsAAD(org, account, keyVersion, seq), plaintext)
	if err != nil {
		return nil, [32]byte{}, err
	}
	return sealed, sha256.Sum256(sealed), nil
}

// OpenPins opens the payload a `pins` record names, under the account key version the stored
// row carries, and decodes it. The record's org, account, sequence and payload hash bind it.
func OpenPins(rec Record, account *KeyPair, keyVersion uint64, sealed []byte) (*PinPayload, error) {
	if rec.Type != TypePins || len(sealed) > maxPinCheckpoint+1<<16 {
		return nil, ErrPins
	}
	if h := sha256.Sum256(sealed); !bytes.Equal(h[:], rec.Field("payload hash")) {
		return nil, ErrPins
	}
	pt, err := openWith(account.priv, pinsInfo, pinsAAD(rec.Scope, string(rec.Field("account ID")), keyVersion, rec.FieldInt("pin sequence")), sealed)
	if err != nil {
		return nil, err
	}
	return DecodePins(pt)
}

// --- state ---

// PinChains is the reader's synced, verified chain store. Pins never trust a head or an
// ancestry the reader hasn't verified itself.
type PinChains interface {
	// Verified reports whether rec is an accepted record of chain chainID in the reader's store.
	Verified(chainID []byte, rec Record) bool
	// IsAncestor reports a verified proof that a is a strict ancestor of b in chainID.
	IsAncestor(chainID []byte, a, b [32]byte) bool
}

type pinEntry struct {
	value []byte
	refs  map[[32]byte]bool
}

// PinState is an account's computed pin state: a join-semilattice (Chain core item 3).
type PinState struct {
	entries  map[string]pinEntry
	evidence map[[32]byte]PinEvidence
}

// NewPinState is the empty state, before record #1.
func NewPinState() *PinState {
	return &PinState{entries: map[string]pinEntry{}, evidence: map[[32]byte]PinEvidence{}}
}

func (s *PinState) clone() *PinState {
	c := NewPinState()
	for k, e := range s.entries {
		c.entries[k] = pinEntry{e.value, maps.Clone(e.refs)}
	}
	maps.Copy(c.evidence, s.evidence)
	return c
}

func strictPolicy(a, b []byte) []byte {
	if string(a) == "admin-signed" || string(b) == "admin-signed" {
		return []byte("admin-signed")
	}
	return a
}

func unionHashes(a, b []byte) []byte {
	x, _ := DecodeHashes(a)
	y, _ := DecodeHashes(b)
	v, _ := EncodeHashes(uniq(append(x, y...))...)
	return v
}

func uniq(hs [][32]byte) [][32]byte {
	m := map[[32]byte]bool{}
	for _, h := range hs {
		m[h] = true
	}
	return slices.Collect(maps.Keys(m))
}

func unionTags(a, b []byte) []byte {
	a1, r1, _ := decodeTags(a)
	a2, r2, _ := decodeTags(b)
	add, rem := map[[32]byte]bool{}, map[[32]byte]bool{}
	for _, h := range append(a1, a2...) {
		add[h] = true
	}
	for _, h := range append(r1, r2...) {
		rem[h] = true
	}
	return encodeTags(add, rem)
}

// JoinPins is the join of parent states: unions, the stricter policy, and single choices
// (default and event calendars) kept only where every parent holds the same value. It is
// associative, commutative and idempotent; chains reduces heads only by verified ancestry.
func JoinPins(chains PinChains, states ...*PinState) *PinState {
	if len(states) == 0 {
		return NewPinState()
	}
	out := states[0].clone()
	for _, s := range states[1:] {
		for k, e := range out.entries {
			if ns, _, _ := parsePinKey([]byte(k)); ns == PinDefaultCalendar || ns == PinEventCalendar {
				if o, ok := s.entries[k]; !ok || !bytes.Equal(o.value, e.value) {
					delete(out.entries, k) // a single choice the parents don't agree on is unset
				}
			}
		}
		for k, e := range s.entries {
			ns, _, _ := parsePinKey([]byte(k))
			cur, ok := out.entries[k]
			if !ok {
				if ns != PinDefaultCalendar && ns != PinEventCalendar {
					out.entries[k] = pinEntry{e.value, maps.Clone(e.refs)}
				}
				continue
			}
			switch ns {
			case PinContact:
				cur.value = unionHashes(cur.value, e.value)
			case PinContactChoice, PinOrgRootChoice:
				cur.value = unionTags(cur.value, e.value)
			case PinOrgPolicy:
				cur.value = strictPolicy(cur.value, e.value)
			case PinHWM:
				if bytes.Compare(e.value, cur.value) > 0 { // one head has one sequence; a fixed tie-break
					cur.value = e.value
				}
			}
			maps.Copy(cur.refs, e.refs)
			out.entries[k] = cur
		}
		maps.Copy(out.evidence, s.evidence)
	}
	out.reduce(chains)
	out.collect()
	return out
}

// reduce drops a head only on a verified proof that it is an ancestor of another head kept
// under the same entry (contact) or chain (hwm).
func (s *PinState) reduce(chains PinChains) {
	if chains == nil {
		return
	}
	hwm := map[string][][32]byte{}
	for k, e := range s.entries {
		ns, f, _ := parsePinKey([]byte(k))
		switch ns {
		case PinContact:
			hs, _ := DecodeHashes(e.value)
			bundle := ChainID("bundle", string(f[0]))
			var keep [][32]byte
			for _, a := range hs {
				if !slices.ContainsFunc(hs, func(b [32]byte) bool { return a != b && chains.IsAncestor(bundle, a, b) }) {
					keep = append(keep, a)
				}
			}
			e.value, _ = EncodeHashes(keep...)
			s.entries[k] = e
		case PinHWM:
			hwm[string(f[0])] = append(hwm[string(f[0])], [32]byte(f[1]))
		}
	}
	for c, hs := range hwm {
		for _, a := range hs {
			if slices.ContainsFunc(hs, func(b [32]byte) bool { return a != b && chains.IsAncestor([]byte(c), a, b) }) {
				delete(s.entries, string(PinKey(PinHWM, []byte(c), a[:])))
			}
		}
	}
}

// collect drops a removed choice tag's evidence (the tag stays as a hash) and keeps only
// evidence some entry references.
func (s *PinState) collect() {
	live := map[[32]byte]bool{}
	for k, e := range s.entries {
		if ns, _, _ := parsePinKey([]byte(k)); ns == PinContactChoice || ns == PinOrgRootChoice {
			_, rem, _ := decodeTags(e.value)
			for _, r := range rem {
				delete(e.refs, r)
			}
		}
		maps.Copy(live, e.refs)
	}
	maps.DeleteFunc(s.evidence, func(h [32]byte, _ PinEvidence) bool { return !live[h] })
}

// Entries is the state's sorted entry list, as a checkpoint carries it.
func (s *PinState) Entries() []PinChange {
	out := make([]PinChange, 0, len(s.entries))
	for k, e := range s.entries {
		out = append(out, PinChange{Key: []byte(k), Value: e.value, Evidence: slices.Collect(maps.Keys(e.refs))})
	}
	return out
}

// Root is SHA-256(bind("kycalendar/e2ee/v2/state", chain ID, covered heads, authority heads,
// state entries, evidence table)).
func (s *PinState) Root(chainID []byte, covered [][32]byte, authority [][]byte) ([32]byte, error) {
	cov, err := EncodeHashes(covered...)
	if err != nil {
		return [32]byte{}, ErrPins
	}
	auth, err := encList(authority)
	if err != nil {
		return [32]byte{}, ErrPins
	}
	ents, _ := encodeChanges(s.Entries(), true)
	return sha256.Sum256(bindB([]byte("kycalendar/e2ee/v2/state"), chainID, cov, auth, ents, encodeEvidence(s.evidenceList()))), nil
}

func (s *PinState) evidenceList() []PinEvidence { return slices.Collect(maps.Values(s.evidence)) }

// observedRoot is the root a choice's evidence names: the computed parent state's, with the
// containing record's parents as its covered heads and no authority heads.
func (s *PinState) observedRoot(account string, parents [][32]byte) [32]byte {
	r, _ := s.Root(ChainID("pins", account), parents, nil)
	return r
}

// Checkpoint is the checkpoint payload for this state: the joined state at every current
// parent head, which a writer appends as the next record of the same chain.
func (s *PinState) Checkpoint(account string, covered [][32]byte, authority [][]byte) (PinPayload, error) {
	root, err := s.Root(ChainID("pins", account), covered, authority)
	if err != nil {
		return PinPayload{}, err
	}
	return PinPayload{Checkpoint: true, Changes: s.Entries(), Evidence: s.evidenceList(), Covered: covered, Authority: authority, Root: root}, nil
}

// StateFromCheckpoint starts a new or restarting device from a checkpoint attested by an
// account device (the caller has verified its record and signer). The root must match its
// own content.
func StateFromCheckpoint(account string, cp *PinPayload) (*PinState, error) {
	if !cp.Checkpoint {
		return nil, ErrPins
	}
	s := NewPinState()
	for _, e := range cp.Evidence {
		s.evidence[e.Hash()] = e
	}
	for _, c := range cp.Changes {
		s.entries[string(c.Key)] = pinEntry{c.Value, setOf(c.Evidence)}
	}
	if r, err := s.Root(ChainID("pins", account), cp.Covered, cp.Authority); err != nil || r != cp.Root {
		return nil, ErrPins
	}
	return s, nil
}

func setOf(hs [][32]byte) map[[32]byte]bool {
	m := map[[32]byte]bool{}
	for _, h := range hs {
		m[h] = true
	}
	return m
}

// PinRecord is one pins chain record for FoldPins, in an order where parents come first.
type PinRecord struct {
	Record  Record
	Payload *PinPayload // opened with OpenPins
	Mode    PinMode
}

// FoldPins computes every record's state: the join of its parents' computed states, then its
// own changes under its mode. A checkpoint changes nothing and must equal the computed join.
// A record whose parent has no computed state (refused, or not served first) is refused, and
// so are its descendants.
func FoldPins(org, account string, recs []PinRecord, chains PinChains) (map[[32]byte]*PinState, map[[32]byte]error) {
	states, refused := map[[32]byte]*PinState{}, map[[32]byte]error{}
	for _, pr := range recs {
		h := pr.Record.Hash()
		if pr.Record.Type != TypePins || pr.Record.Scope != org || string(pr.Record.Field("account ID")) != account || pr.Payload == nil {
			refused[h] = ErrPins
			continue
		}
		parents := pr.Record.PreviousHashes()
		var ps []*PinState
		for _, p := range parents {
			st, ok := states[p]
			if !ok {
				break
			}
			ps = append(ps, st)
		}
		if len(ps) != len(parents) || pr.Mode == PinRefused {
			refused[h] = ErrPins
			continue
		}
		parent := JoinPins(chains, ps...)
		var err error
		if pr.Payload.Checkpoint {
			err = checkCheckpoint(account, parent, parents, pr)
		} else {
			parent, err = applyDelta(org, account, parent, parents, pr.Payload, pr.Mode, chains)
		}
		if err != nil {
			refused[h] = err
			continue
		}
		states[h] = parent
	}
	return states, refused
}

// checkCheckpoint accepts a checkpoint only from a full-standing writer, covering exactly the
// record's parents, whose state and root equal the reader's computed join.
func checkCheckpoint(account string, parent *PinState, parents [][32]byte, pr PinRecord) error {
	cp := pr.Payload
	if pr.Mode != PinFull || len(cp.Covered) != len(parents) {
		return ErrPins
	}
	for i := range parents {
		if cp.Covered[i] != parents[i] {
			return ErrPins
		}
	}
	got, err := StateFromCheckpoint(account, cp)
	if err != nil {
		return err
	}
	want, _ := parent.Root(ChainID("pins", account), cp.Covered, cp.Authority)
	if r, _ := got.Root(ChainID("pins", account), cp.Covered, cp.Authority); r != want {
		return ErrPins
	}
	return nil
}

// applyDelta folds a delta's own changes onto the computed parent state. A change it can't
// prove, or one its writer's mode doesn't allow, is ignored: it never raises trust.
func applyDelta(org, account string, parent *PinState, parents [][32]byte, d *PinPayload, mode PinMode, chains PinChains) (*PinState, error) {
	s := parent.clone()
	ev := map[[32]byte]PinEvidence{}
	for _, e := range d.Evidence {
		ev[e.Hash()] = e
	}
	observed := parent.observedRoot(account, parents)
	for _, c := range d.Changes {
		ns, f, _ := parsePinKey(c.Key)
		if !pinAllowed(ns, c.Op, mode, parent, f, c.Value) {
			continue
		}
		k := string(c.Key)
		cur, had := s.entries[k]
		if !had {
			cur = pinEntry{refs: map[[32]byte]bool{}}
		}
		switch {
		case c.Op == "clear":
			switch ns {
			case PinContactChoice, PinOrgRootChoice:
				add, rem, _ := decodeTags(cur.value)
				tags, _ := DecodeHashes(c.Value)
				if !had || !containsAll(add, tags) { // a clear names tags its parent state holds
					continue
				}
				a, r := setOf(add), setOf(rem)
				for _, t := range tags {
					r[t] = true
				}
				cur.value = encodeTags(a, r)
				s.entries[k] = cur
			case PinVerified, PinDefaultCalendar, PinEventCalendar:
				delete(s.entries, k)
			}
			continue
		case !proven(org, ns, f, c, ev, observed, chains):
			continue
		}
		switch ns {
		case PinContact:
			if had {
				c.Value = unionHashes(cur.value, c.Value)
			}
		case PinContactChoice, PinOrgRootChoice:
			add, rem, _ := decodeTags(cur.value)
			a, r := setOf(add), setOf(rem)
			tag := choiceTag(c, ev)
			a[tag] = true
			c.Value = encodeTags(a, r)
		case PinOrgPolicy:
			if had {
				c.Value = strictPolicy(cur.value, c.Value)
			}
		}
		cur.value = c.Value
		for _, h := range c.Evidence {
			cur.refs[h] = true
			s.evidence[h] = ev[h]
		}
		s.entries[k] = cur
	}
	s.reduce(chains)
	s.collect()
	return s, nil
}

func containsAll(have, want [][32]byte) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

// pinAllowed is the writer-standing rule (Chain core item 4's `pins` row). An ended authority
// adds only key-change blocks, verified heads, candidates beside an existing pin and the
// stricter policy; every clear, choice, mark, calendar and first pin from it is ignored.
func pinAllowed(ns, op string, mode PinMode, parent *PinState, f [][]byte, v []byte) bool {
	if mode == PinFull {
		return true
	}
	if mode != PinNarrow || op != "set" {
		return false
	}
	switch ns {
	case PinBlock, PinHWM:
		return true
	case PinContact:
		return parent.hasPrefix(PinContact, f[0])
	case PinOrgRoot:
		return parent.hasPrefix(PinOrgRoot, f[0])
	case PinOrgPolicy:
		return string(v) == "admin-signed"
	}
	return false
}

// hasPrefix reports whether the state holds an entry of ns whose first key field is id.
func (s *PinState) hasPrefix(ns string, id []byte) bool {
	for k := range s.entries {
		if n, f, _ := parsePinKey([]byte(k)); n == ns && bytes.Equal(f[0], id) {
			return true
		}
	}
	return false
}

// headIn finds a verified `head` evidence of chainID among refs with the given hash.
func headIn(refs [][32]byte, ev map[[32]byte]PinEvidence, chainID []byte, head []byte, chains PinChains) (Record, bool) {
	if chains == nil {
		return Record{}, false
	}
	for _, h := range refs {
		e := ev[h]
		if e.Kind != "head" {
			continue
		}
		x, _ := unbind(e.Bytes, 2)
		if !bytes.Equal(x[0], chainID) {
			continue
		}
		r, err := DecodeRecord(x[1])
		if rh := r.Hash(); err == nil && bytes.Equal(rh[:], head) && chains.Verified(chainID, r) {
			return r, true
		}
	}
	return Record{}, false
}

// choiceTag is the hash of a choice change's single `choice` evidence.
func choiceTag(c PinChange, ev map[[32]byte]PinEvidence) [32]byte {
	for _, h := range c.Evidence {
		if ev[h].Kind == "choice" {
			return h
		}
	}
	return [32]byte{}
}

// proven checks a set's evidence: every head it pins is served and verified by this reader, a
// choice names exactly one observation of this key over the parent state, and a verification
// mark names this exact key's safety number.
func proven(org, ns string, f [][]byte, c PinChange, ev map[[32]byte]PinEvidence, observed [32]byte, chains PinChains) bool {
	switch ns {
	case PinHWM:
		r, ok := headIn(c.Evidence, ev, f[0], f[1], chains)
		x, _ := unbind(c.Value, 1)
		seq, _ := decInt(x[0])
		return ok && sequenceOf(r) == seq
	case PinContact:
		hs, _ := DecodeHashes(c.Value)
		for _, h := range hs {
			r, ok := headIn(c.Evidence, ev, ChainID("bundle", string(f[0])), h[:], chains)
			if !ok || r.Type != TypeBundle || r.Scope != org || !bytes.Equal(r.Field("account ID"), f[0]) ||
				!bytes.Equal(r.Field("identity key version"), f[1]) || !bytes.Equal(r.Field("identity public key"), f[2]) {
				return false
			}
		}
		return true
	case PinContactChoice, PinOrgRootChoice:
		n := 0
		for _, h := range c.Evidence {
			e := ev[h]
			if e.Kind != "choice" {
				continue
			}
			n++
			x, _ := unbind(e.Bytes, 3)
			if !bytes.Equal(x[0], c.Key) || !bytes.Equal(x[2], observed[:]) {
				return false
			}
		}
		return n == 1
	case PinVerified:
		ver, _ := decInt(f[1])
		sn, err := IdentitySafetyNumber(org, string(f[0]), ver, f[2])
		x, _ := unbind(c.Value, 1)
		return err == nil && bytes.Equal(sn[:], x[0])
	case PinOrgPolicy:
		for _, h := range c.Evidence {
			if e := ev[h]; e.Kind == "head" {
				x, _ := unbind(e.Bytes, 2)
				r, err := DecodeRecord(x[1])
				if err == nil && r.Type == TypeOrgRoot && r.Scope == org && bytes.Equal(r.Field("share policy"), c.Value) &&
					chains != nil && chains.Verified(x[0], r) {
					return true
				}
			}
		}
		return false
	case PinOrgRoot:
		if len(f[1]) == 0 {
			return true // "no root": nothing to prove, and it only lowers to confirm while it is the only candidate
		}
		r, ok := headIn(c.Evidence, ev, f[1], f[2], chains)
		return ok && r.Type == TypeOrgRoot && r.Scope == org && len(r.PreviousHashes()) == 0
	case PinDefaultCalendar, PinEventCalendar, PinBlock:
		return true
	}
	return false
}

func sequenceOf(r Record) uint64 {
	if f := sequenceField[r.Type]; f != "" {
		return r.FieldInt(f)
	}
	return 0
}

// --- trust decisions ---

// Candidate is one contact identity candidate with its bundle-head antichain.
type Candidate struct {
	Version uint64
	Key     []byte
	Heads   [][32]byte
}

// ContactTrust is what the pin store allows toward one account.
type ContactTrust struct {
	Candidates []Candidate
	Root       [32]byte
	Active     *Candidate // the only candidate or the singleton choice; nil under a conflict
	Blocked    bool       // key-change block: no sharing, roster signing, inbox sealing or authority signatures
	Fork       bool       // the active candidate holds several bundle heads: no sealing key
	Verified   bool       // the active candidate's exact key carries a verification mark
}

// SealTo is the candidate a client may seal, share or sign rosters to, if any.
func (t ContactTrust) SealTo() (Candidate, bool) {
	if t.Active == nil || t.Fork {
		return Candidate{}, false
	}
	return *t.Active, true
}

// Contact computes account's trust state. Two or more candidates without a singleton live
// choice over the current candidate-set root are a block naming every candidate; so is a
// stored block over the current root that no such choice resolves.
func (s *PinState) Contact(account string) ContactTrust {
	var t ContactTrust
	var tuples [][]byte
	for k, e := range s.entries {
		if ns, f, _ := parsePinKey([]byte(k)); ns == PinContact && string(f[0]) == account {
			v, _ := decInt(f[1])
			hs, _ := DecodeHashes(e.value)
			t.Candidates = append(t.Candidates, Candidate{Version: v, Key: f[2], Heads: hs})
			tuples = append(tuples, IdentityTuple(v, f[2]))
		}
	}
	if len(t.Candidates) == 0 {
		return t
	}
	slices.SortFunc(t.Candidates, func(a, b Candidate) int {
		return bytes.Compare(IdentityTuple(a.Version, a.Key), IdentityTuple(b.Version, b.Key))
	})
	t.Root = CandidateRoot(account, tuples)
	chosen := s.liveChoices(PinContactChoice, account, t.Root, func(f [][]byte) []byte { return IdentityTuple(mustInt(f[2]), f[3]) })
	_, blocked := s.entries[string(PinKey(PinBlock, []byte(account), t.Root[:]))]
	switch {
	case len(chosen) == 1:
		for i, c := range t.Candidates {
			if bytes.Equal(IdentityTuple(c.Version, c.Key), chosen[0]) {
				t.Active = &t.Candidates[i]
			}
		}
	case len(chosen) == 0 && len(t.Candidates) == 1 && !blocked:
		t.Active = &t.Candidates[0]
	}
	if t.Active == nil {
		t.Blocked = true
		return t
	}
	t.Fork = len(t.Active.Heads) > 1
	ver, _ := s.entries[string(PinKey(PinVerified, []byte(account), encInt(t.Active.Version), t.Active.Key))]
	t.Verified = ver.value != nil
	return t
}

func mustInt(b []byte) uint64 { n, _ := decInt(b); return n }

// ContactBundles is, per contact account, every bundle record its contact pins were proven with
// (the "head" evidence each contact entry references): what this client accepted for the
// account, whatever a directory serves now. A client uses it to recognise a pinned contact's
// address when the served directory leaves the bundle out or serves another (EE23).
func (s *PinState) ContactBundles() map[string][]Record {
	out := map[string][]Record{}
	for k, e := range s.entries {
		ns, f, err := parsePinKey([]byte(k))
		if err != nil || ns != PinContact {
			continue
		}
		bundle := ChainID("bundle", string(f[0]))
		for h := range e.refs {
			ev, ok := s.evidence[h]
			if !ok || ev.Kind != "head" {
				continue
			}
			x, err := unbind(ev.Bytes, 2)
			if err != nil || !bytes.Equal(x[0], bundle) {
				continue
			}
			r, err := DecodeRecord(x[1])
			if err != nil || r.Type != TypeBundle || !bytes.Equal(r.Field("account ID"), f[0]) {
				continue
			}
			out[string(f[0])] = append(out[string(f[0])], r)
		}
	}
	return out
}

// liveChoices returns the distinct candidate tuples of ns choices over root with a live tag.
// A choice over an older root isn't counted.
func (s *PinState) liveChoices(ns, id string, root [32]byte, tuple func([][]byte) []byte) [][]byte {
	var out [][]byte
	for k, e := range s.entries {
		n, f, _ := parsePinKey([]byte(k))
		if n != ns || string(f[0]) != id || !bytes.Equal(f[1], root[:]) {
			continue
		}
		add, rem, _ := decodeTags(e.value)
		for _, a := range add {
			if !slices.Contains(rem, a) {
				out = append(out, tuple(f))
				break
			}
		}
	}
	return out
}

// OrgTrust is what the pin store allows under one org's root.
type OrgTrust struct {
	Candidates [][]byte // bind(root chain ID, genesis hash); the empty pair is "no root"
	Active     []byte   // nil when no root is pinned or candidates conflict
	Blocked    bool     // differing candidates: authority from the root is blocked until a choice
	Policy     string   // admin-signed or confirm
}

// Org computes the org root's trust state. With no root pinned, or "no root" as the active
// candidate, the org behaves as confirm (EE22); with a root it takes the pinned policy, and
// admin-signed while candidates conflict or no policy is pinned.
func (s *PinState) Org(org string) OrgTrust {
	var t OrgTrust
	for k := range s.entries {
		if ns, f, _ := parsePinKey([]byte(k)); ns == PinOrgRoot && string(f[0]) == org {
			t.Candidates = append(t.Candidates, bindB(f[1], f[2]))
		}
	}
	slices.SortFunc(t.Candidates, bytes.Compare)
	root := CandidateRoot(org, t.Candidates)
	chosen := s.liveChoices(PinOrgRootChoice, org, root, func(f [][]byte) []byte { return bindB(f[2], f[3]) })
	switch {
	case len(t.Candidates) == 0:
	case len(chosen) == 1 && slices.ContainsFunc(t.Candidates, func(c []byte) bool { return bytes.Equal(c, chosen[0]) }):
		t.Active = chosen[0]
	case len(chosen) == 0 && len(t.Candidates) == 1:
		t.Active = t.Candidates[0]
	default:
		t.Blocked = true
	}
	pol := s.entries[string(PinKey(PinOrgPolicy, []byte(org)))].value
	switch {
	case t.Blocked:
		t.Policy = "admin-signed"
	case len(t.Candidates) == 0 || bytes.Equal(t.Active, bindB(nil, nil)):
		t.Policy = "confirm"
		if string(pol) == "admin-signed" {
			t.Policy = "admin-signed"
		}
	case pol == nil:
		t.Policy = "admin-signed"
	default:
		t.Policy = string(pol)
	}
	return t
}

// DefaultCalendar and EventCalendar are the account's single choices, if set.
func (s *PinState) DefaultCalendar(account string) (string, bool) {
	e, ok := s.entries[string(PinKey(PinDefaultCalendar, []byte(account)))]
	return string(e.value), ok
}

func (s *PinState) EventCalendar(organizer, uid string) (string, bool) {
	e, ok := s.entries[string(PinKey(PinEventCalendar, []byte(organizer), []byte(uid)))]
	return string(e.value), ok
}

// RecoveryDeltas are the deltas a recovery with no surviving verified device writes over its
// restored pin store (Launch trust), in order: a block over every contact's current candidates, a
// clear of every live choice so only a choice made after recovery resolves one, and a clear of
// the default and event calendars. Each fits the delta caps, and a contact's block shares a delta
// with the clears of its choices, so no prefix of them leaves a block a restored choice resolves.
// A group too big for one delta is ErrPins: pause pin writes rather than drop a block. A contact
// first used afterwards must be pinned with a block too.
func (s *PinState) RecoveryDeltas() ([]PinPayload, error) {
	groups := map[string][]PinChange{}
	contacts := map[string]bool{}
	for k, e := range s.entries {
		ns, f, _ := parsePinKey([]byte(k))
		switch ns {
		case PinContact:
			contacts[string(f[0])] = true
		case PinContactChoice, PinOrgRootChoice:
			add, rem, _ := decodeTags(e.value)
			var live [][32]byte
			for _, a := range add {
				if !slices.Contains(rem, a) {
					live = append(live, a)
				}
			}
			if len(live) > 0 {
				v, _ := EncodeHashes(live...)
				g := string(bindB([]byte(ns), f[0]))
				groups[g] = append(groups[g], PinChange{Key: []byte(k), Op: "clear", Value: v})
			}
		case PinDefaultCalendar, PinEventCalendar:
			groups[k] = append(groups[k], PinChange{Key: []byte(k), Op: "clear"})
		}
	}
	for a := range contacts {
		t := s.Contact(a)
		var tuples [][]byte
		for _, c := range t.Candidates {
			tuples = append(tuples, IdentityTuple(c.Version, c.Key))
		}
		g := string(bindB([]byte(PinContactChoice), []byte(a)))
		groups[g] = append(groups[g], PinChange{Key: PinKey(PinBlock, []byte(a), t.Root[:]), Op: "set", Value: mustList(tuples...)})
	}
	const overhead = 64 // the delta's own framing, count and empty evidence table
	var out []PinPayload
	cur, size := PinPayload{}, overhead
	for _, g := range slices.Sorted(maps.Keys(groups)) {
		cs, n := groups[g], 0
		for _, c := range cs {
			n += 4 + len(c.encode(false))
		}
		if len(cs) > maxPinChanges || overhead+n > maxPinDelta {
			return nil, ErrPins
		}
		if len(cur.Changes)+len(cs) > maxPinChanges || size+n > maxPinDelta {
			out = append(out, cur)
			cur, size = PinPayload{}, overhead
		}
		cur.Changes, size = append(cur.Changes, cs...), size+n
	}
	return append(out, cur), nil
}
