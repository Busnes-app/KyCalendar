package clientcore

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"maps"
	"math"
	"slices"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// Refusal is a fixed word for why an account or a calendar doesn't open from kept keys, or an entry
// isn't sealed (seal.go). It carries nothing of the input, so it may cross to the app, which picks its message by it.
type Refusal string

const (
	RefusedAccount Refusal = "account" // the account isn't the kept one, or its records are older
	RefusedNewKey  Refusal = "new-key" // no kept key for the calendar, or for its newest version
	RefusedShared  Refusal = "shared"  // somebody else holds, held or was granted the calendar
	RefusedOlder   Refusal = "older"   // the calendar's records are older than those seen before
	RefusedFailed  Refusal = "failed"  // anything else
)

func (r Refusal) Error() string { return string(r) }

// The two records Keep makes. The app seals and stores them, and never reads them. Each is a list
// of length-prefixed fields after its own first field; entries are in ascending order.
const (
	keysFormat  = "kycalendar kept keys v1"
	floorFormat = "kycalendar kept floor v1"
)

// keptFloor is what the app last verified: records that no longer contain it are refused.
type keptFloor struct {
	org, account         string
	identity             []byte // IdentityFingerprint
	bundle, device, slot [32]byte
	calendars            map[string][32]byte // the head of each calendar's key chain
}

type keptKey struct {
	seed    []byte
	doubted bool
}

type keptKeys map[string]map[uint64]keptKey

func appendField(b, f []byte) []byte {
	return append(binary.BigEndian.AppendUint32(b, uint32(len(f))), f...)
}

func appendNumber(b []byte, n uint64) []byte {
	return appendField(b, binary.BigEndian.AppendUint64(nil, n))
}

// fieldReader reads a record's fields. The first short, long or missing one sets bad.
type fieldReader struct {
	rest []byte
	bad  bool
}

// field returns the next field, which shares the record's memory.
func (r *fieldReader) field() []byte {
	if r.bad || len(r.rest) < 4 || uint64(binary.BigEndian.Uint32(r.rest)) > uint64(len(r.rest)-4) {
		r.bad = true
		return nil
	}
	n := binary.BigEndian.Uint32(r.rest)
	f := r.rest[4 : 4+n]
	r.rest = r.rest[4+n:]
	return f
}

func (r *fieldReader) sized(n int) []byte {
	f := r.field()
	if len(f) != n {
		r.bad = true
		return make([]byte, n)
	}
	return f
}

func (r *fieldReader) number() uint64 { return binary.BigEndian.Uint64(r.sized(8)) }

func (f *keptFloor) encode() ([]byte, error) {
	b := appendField(nil, []byte(floorFormat))
	b = appendField(b, []byte(f.org))
	b = appendField(b, []byte(f.account))
	for _, v := range [][]byte{f.identity, f.bundle[:], f.device[:], f.slot[:]} {
		b = appendField(b, v)
	}
	for _, id := range slices.Sorted(maps.Keys(f.calendars)) {
		h := f.calendars[id]
		b = appendField(appendField(b, []byte(id)), h[:])
	}
	// A record too long to read again must not be written: dropping a head instead would let that
	// calendar's older records back in.
	if len(b) > MaxAccountInput {
		return nil, errInput
	}
	return b, nil
}

func decodeFloor(b []byte) (*keptFloor, error) {
	r := fieldReader{rest: b}
	if string(r.field()) != floorFormat {
		return nil, errInput
	}
	f := &keptFloor{org: string(r.field()), account: string(r.field()), identity: bytes.Clone(r.sized(32)),
		bundle: [32]byte(r.sized(32)), device: [32]byte(r.sized(32)), slot: [32]byte(r.sized(32)), calendars: map[string][32]byte{}}
	last := ""
	for !r.bad && len(r.rest) > 0 {
		id := string(r.field())
		if id <= last {
			return nil, errInput
		}
		f.calendars[id], last = [32]byte(r.sized(32)), id
	}
	if r.bad || f.org == "" || f.account == "" {
		return nil, errInput
	}
	return f, nil
}

// encode sizes the record first, so growing it leaves no half-written copy of a seed behind.
func (k keptKeys) encode() ([]byte, error) {
	size := 4 + len(keysFormat)
	for id, versions := range k {
		size += 4 + len(id) + 12 + len(versions)*(12+4+contentkey.SeedBytes+12)
	}
	if size > MaxAccountInput {
		return nil, errInput
	}
	b := appendField(make([]byte, 0, size), []byte(keysFormat))
	for _, id := range slices.Sorted(maps.Keys(k)) {
		b = appendNumber(appendField(b, []byte(id)), uint64(len(k[id])))
		for _, v := range slices.Sorted(maps.Keys(k[id])) {
			doubted := uint64(0)
			if k[id][v].doubted {
				doubted = 1
			}
			b = appendNumber(appendField(appendNumber(b, v), k[id][v].seed), doubted)
		}
	}
	return b, nil
}

// decodeKeys reads a keys record. The seeds share its memory, so clearing b clears them.
func decodeKeys(b []byte) (keptKeys, error) {
	r := fieldReader{rest: b}
	if string(r.field()) != keysFormat {
		return nil, errInput
	}
	keys, last := keptKeys{}, ""
	for !r.bad && len(r.rest) > 0 {
		id := string(r.field())
		n := r.number()
		if id <= last || n == 0 {
			return nil, errInput
		}
		versions, before := map[uint64]keptKey{}, uint64(0)
		for ; n > 0 && !r.bad; n-- {
			v, seed, doubted := r.number(), r.sized(contentkey.SeedBytes), r.number()
			if v <= before || v > math.MaxUint32 || doubted > 1 {
				return nil, errInput
			}
			versions[v], before = keptKey{seed, doubted == 1}, v
		}
		keys[id], last = versions, id
	}
	if r.bad {
		return nil, errInput
	}
	return keys, nil
}

// follows reports whether freshly verified chains are the floor's account and contain its three
// account heads. A calendar's head is checked where the calendar opens, so one that is behind
// doesn't stop the account.
func (f *keptFloor) follows(org, account string, c *accountChains) bool {
	_, b := c.bundles.Accepted[f.bundle]
	_, d := c.devices.Accepted[f.device]
	_, s := c.slots.Accepted[f.slot]
	return f.org == org && f.account == account && bytes.Equal(f.identity, c.identity()) && b && d && s
}

// moved is the floor at c's heads, with a copy of f's calendars.
func (f *keptFloor) moved(c *accountChains) *keptFloor {
	n := *f
	n.bundle, n.device, n.slot = c.bundles.Heads[0], c.devices.Heads[0], c.slots.Heads[0]
	n.calendars = maps.Clone(f.calendars)
	return &n
}

// checkFloor decodes a floor and refuses one this account's verified chains don't follow.
func (a *UnlockedAccount) checkFloor(floor []byte) (*keptFloor, error) {
	if a.chains == nil {
		return nil, errInput
	}
	f, err := decodeFloor(floor)
	if err != nil {
		return nil, err
	}
	if !f.follows(a.Org, a.Account, a.chains) {
		return nil, RefusedAccount
	}
	return f, nil
}

// Follows checks a floor from an earlier sign-in against the account as Unlock verified it now:
// the same organisation, account and identity, and records no older than the floor's.
func (a *UnlockedAccount) Follows(floor []byte) error {
	_, err := a.checkFloor(floor)
	return err
}

// Kept is what Keep makes: the two records, and why each calendar without a key was left out.
type Kept struct {
	Keys, Floor []byte
	LeftOut     map[string]Refusal
}

// Keep makes the records OpenKept reads the given open calendars from after a restart, without a
// new sign-in. floor is the one kept so far, empty only when there is none: Keep runs the check of
// Follows on it, so it never lowers a head.
//
// Only a calendar that is this account's alone is kept. One that is shared, or whose records are
// older than the floor, is left out by name; the others are kept. The new floor holds the head of
// every calendar the old one did, and the newest one seen of each of the account's own, kept or
// not, opened or not: a calendar that comes back can't come back older, nor as it was before it was
// shared.
func (a *UnlockedAccount) Keep(calendars []*Collection, floor []byte) (*Kept, error) {
	if a.chains == nil || !a.ForKeeping {
		return nil, errInput
	}
	f := &keptFloor{org: a.Org, account: a.Account, identity: a.chains.identity(), calendars: map[string][32]byte{}}
	if len(floor) > 0 {
		var err error
		if f, err = a.checkFloor(floor); err != nil {
			return nil, err
		}
	}
	f = f.moved(a.chains)
	for id, chain := range a.seen {
		f.advance(id, chain)
	}
	keys, left := keptKeys{}, map[string]Refusal{}
	defer keys.wipe()
	seen := map[string]bool{}
	for _, c := range calendars {
		id := c.Chain.ID
		if seen[id] { // Two openings may differ in age, and only one can be kept.
			return nil, errInput
		}
		seen[id] = true
		mine := c.Owner == a.Account
		follows := mine && f.advance(id, hashesOf(c.Chain))
		if !mine || c.granted || !c.Chain.OnlyEver(a.Account) {
			left[id] = RefusedShared
			continue
		}
		if !follows {
			left[id] = RefusedOlder
			continue
		}
		keys[id] = map[uint64]keptKey{}
		for v, k := range c.keys {
			keys[id][v] = keptKey{k.Seed(), c.doubted[v]}
		}
	}
	out := &Kept{LeftOut: left}
	var err error
	if out.Floor, err = f.encode(); err != nil {
		return nil, err
	}
	if out.Keys, err = keys.encode(); err != nil {
		return nil, err
	}
	return out, nil
}

func (k keptKeys) wipe() {
	for _, versions := range k {
		for _, key := range versions {
			clear(key.seed)
		}
	}
}

// advance moves a calendar's head to its verified chain's. It reports false, and moves nothing,
// when the chain doesn't contain the head the floor has.
func (f *keptFloor) advance(id string, chain chainHashes) bool {
	if head, ok := f.calendars[id]; ok && !slices.Contains(chain.records, head) {
		return false
	}
	f.calendars[id] = chain.head
	return true
}

// chainHashes is what the floor needs of a verified chain: its head and every record it contains.
type chainHashes struct {
	head    [32]byte
	records [][32]byte
}

func hashesOf(chain *contentkey.KeyChain) chainHashes {
	return chainHashes{chain.Heads[0], slices.Collect(maps.Keys(chain.Accepted))}
}

// KeptAccount opens calendars from kept keys. It holds no account key, so it opens no calendar,
// version or invitation that wasn't kept at sign-in. It isn't safe for concurrent use.
type KeptAccount struct {
	account *UnlockedAccount // public parts only: no seed, no pins
	floor   *keptFloor
	keys    keptKeys
	raw     []byte // the memory every kept seed is in
}

// OpenKept verifies the served account records (JSON AccountSnapshot; its wraps and pins aren't
// needed) against a floor and opens the kept keys. It copies keys: the caller clears its own.
func OpenKept(served, floor, keys []byte) (*KeptAccount, error) {
	var snapshot AccountSnapshot
	if err := json.Unmarshal(served, &snapshot); err != nil {
		return nil, err
	}
	f, err := decodeFloor(floor)
	if err != nil {
		return nil, err
	}
	chains, err := verifyAccountChains(snapshot)
	if err != nil || !f.follows(snapshot.Org, snapshot.Account, chains) {
		return nil, RefusedAccount
	}
	raw := bytes.Clone(keys)
	kept, err := decodeKeys(raw)
	if err != nil {
		clear(raw)
		return nil, err
	}
	a := &UnlockedAccount{Org: snapshot.Org, Account: snapshot.Account, Directory: contentkey.Directory{snapshot.Account: chains.account()}}
	return &KeptAccount{account: a, floor: f.moved(chains), keys: kept, raw: raw}, nil
}

// Floor is the record to store before anything opened here is shown: the account's heads as
// verified now, and the newest head of each calendar whose records verified since, opened or not.
// Every other calendar's head stays.
func (k *KeptAccount) Floor() ([]byte, error) {
	if k.floor == nil {
		return nil, errInput
	}
	return k.floor.encode()
}

// Wipe clears every kept key. Calendars already opened hold their own.
func (k *KeptAccount) Wipe() {
	clear(k.raw)
	*k = KeptAccount{}
}

// OpenCollection verifies a served calendar and opens it with its kept keys. Every kept key must
// be the one the verified chain names for its version.
func (k *KeptAccount) OpenCollection(row CollectionSnapshot) (*Collection, error) {
	if k.floor == nil {
		return nil, errInput
	}
	stored := k.keys[row.ID]
	if _, ok := k.floor.calendars[row.ID]; stored != nil && !ok { // The records don't belong together.
		return nil, RefusedNewKey
	}
	a := k.account
	// The head moves with every chain that verifies, so what is refused below can't be followed by
	// the records from before it. A record that shares the calendar verifies only with its grants.
	var chain *contentkey.KeyChain
	grants, _, err := a.grants(a.Account, row, a.Directory)
	if err == nil {
		chain, err = a.VerifyCalendarChain(a.Account, row, a.Directory, grants)
	}
	follows := err == nil && k.floor.advance(row.ID, hashesOf(chain))
	if stored == nil {
		return nil, RefusedNewKey
	}
	if len(row.Grants) > 0 {
		return nil, RefusedShared
	}
	if err != nil {
		return nil, err
	}
	if !chain.OnlyEver(a.Account) {
		return nil, RefusedShared
	}
	if !follows {
		return nil, RefusedOlder
	}
	newest := HeadVersion(chain)
	if _, ok := stored[newest]; !ok {
		return nil, RefusedNewKey
	}
	trusted := a.trustedWraps(row, chain)
	keys, doubted := CalendarKeys{}, map[uint64]bool{}
	maps.Copy(doubted, chain.Untrusted)
	for v, s := range stored {
		key, err := contentkey.CalendarKeyFromSeed(row.ID, uint32(v), s.seed)
		if err != nil || !key.Matches(chain.Versions[v]) {
			keys.Wipe()
			if key != nil {
				key.Wipe()
			}
			return nil, errInput
		}
		// Trust needs all three every time: the sign-in's word, the chain's, and a served wrap that
		// verifies now. A wrap that isn't served costs the trust for this opening only.
		keys[v], doubted[v] = key, doubted[v] || s.doubted || !trusted[v]
	}
	// Pins are about others, and nobody else ever held this calendar, so without them Due answers what
	// it does at a sign-in. A newest version in doubt is not written under either: the entry would not
	// read as its holder's.
	return &Collection{Org: a.Org, Key: keys[newest], keys: keys, doubted: doubted, Due: doubted[newest] || a.Due(chain, a.Directory, nil, nil),
		Owner: a.Account, Role: "owner", Chain: chain, metadata: row.Metadata, self: a.Address()}, nil
}

// trustedWraps names the versions whose served wrap to this account somebody with the authority
// signed. It opens nothing, so it needs no key.
func (a *UnlockedAccount) trustedWraps(row CollectionSnapshot, chain *contentkey.KeyChain) map[uint64]bool {
	trusted := map[uint64]bool{}
	for _, w := range append([]WrapSnapshot{{row.WrapRecord, row.WrappedSeed}}, row.Older...) {
		wrap, err := contentkey.DecodeRecord(w.WrapRecord)
		if err != nil || wrap.Type != contentkey.TypeWrap || string(wrap.Field("target kind")) != "account" || string(wrap.Field("target ID")) != a.Account {
			continue
		}
		doubted, err := contentkey.VerifyWrap(wrap, w.WrappedSeed, chain, a.Directory)
		if err != nil {
			continue
		}
		v := wrap.FieldInt("version")
		before, seen := trusted[v]
		trusted[v] = !doubted && (before || !seen)
	}
	return trusted
}
