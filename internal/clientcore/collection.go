package clientcore

import (
	"bytes"
	"errors"
	"maps"
	"slices"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
)

// CollectionSnapshot is one calendar's signed records, wrap and sealed metadata as the server
// serves them (JSON). OpenCollection verifies it.
type CollectionSnapshot struct {
	ID                                string
	Chain                             [][]byte
	WrapRecord, WrappedSeed, Metadata []byte
	// Older holds the served wraps of the versions before the newest: content written before the
	// key changed stays under them.
	Older []WrapSnapshot
	// Grants and Contacts are present once the calendar is shared: the chain's holders and
	// signers are verified against them.
	Grants   [][]byte
	Contacts map[string]ContactChains
	// SeenGrant is the hash of the newest grant record this browser saw of the calendar, empty if it
	// saw none: grants without it are older ones, and refused (ServedGrants).
	SeenGrant []byte `json:",omitempty"`
}

// WrapSnapshot is one served wrap of a calendar key to this account.
type WrapSnapshot struct{ WrapRecord, WrappedSeed []byte }

// CalendarKeys are a calendar's opened keys by version.
type CalendarKeys map[uint64]*contentkey.CalendarKey

// Wipe clears every key.
func (k CalendarKeys) Wipe() {
	for _, key := range k {
		key.Wipe()
	}
}

// Lacking lists, oldest first, the versions among k that no record of the verified chain wraps to
// member's current key.
func (k CalendarKeys) Lacking(chain *contentkey.KeyChain, member string, dir contentkey.Directory) []uint64 {
	return slices.DeleteFunc(chain.UnwrappedVersions(member, dir[member].Bundles), func(v uint64) bool { return k[v] == nil })
}

// Collection is one verified calendar: its opened keys and sealed metadata.
type Collection struct {
	Org string
	// Key is the newest version, the only one content is sealed under. keys holds it and the
	// older versions this account opened.
	Key  *contentkey.CalendarKey
	keys CalendarKeys
	// doubted are the versions somebody without the authority may have made (contentkey's Rule 2):
	// what is under them reads, and never counts as a holder's.
	doubted map[uint64]bool
	// Due reports that the newest version must be replaced before anything is written: somebody
	// who holds it may no longer read here. What is there stays readable.
	Due bool
	// Waiting reports, to the owner, that a member the grants name lacks a key the owner was given.
	Waiting bool
	// Owner is the account whose signature starts the calendar's chain. Role is what the owner's
	// signed grants give this account: owner, manager, editor or reader. Neither is the server's word.
	Owner, Role string
	// Chain is the calendar's verified key chain: it says whether an invitation may be filed here
	// (clientitip.FoldTarget).
	Chain *contentkey.KeyChain
	// Granted is the newest grant record, nil for a calendar never shared.
	Granted  *GrantMark
	metadata []byte
	granted  bool         // grant records were served: it is, or was, shared
	self     itip.Address // the account that opened it
}

// ErrDoubted: the name is sealed under a key that was replaced since, which people who may no longer
// read here can hold, or under one nobody with the authority vouches for. So it is not the holder's
// word. The calendar still opens, without a name.
var ErrDoubted = errors.New("the calendar's name is not its holder's")

// Metadata opens the collection's sealed name and description, or answers ErrDoubted. Whoever changes
// the key seals them again under the new one (Under).
func (c *Collection) Metadata() (name, description string, err error) {
	v, _ := contentkey.CalendarMetaVersion(c.metadata)
	newest := uint64(c.Key.Version())
	if v != 0 && v < newest || c.doubted[v] {
		return "", "", ErrDoubted
	}
	if v != newest {
		return "", "", contentkey.ErrOpen
	}
	return c.Key.OpenCalendarMeta(c.Org, c.metadata)
}

// Name is the collection's sealed name, "" when that is not its holder's word (ErrDoubted).
func (c *Collection) Name() (string, error) {
	name, _, err := c.Metadata()
	if errors.Is(err, ErrDoubted) {
		return "", nil
	}
	return name, err
}

// Feed reports whether the collection's sealed metadata carries FeedMarker, as its owner's word:
// whoever else ever held one of its keys could have sealed that, so then it doesn't count.
func (c *Collection) Feed() bool {
	_, description, err := c.Metadata()
	return err == nil && description == FeedMarker && c.Chain.OnlyEver(c.Owner)
}

// Rename seals name under the newest key. The description stays as it was, unless it is not the
// owner's word: a doubted one, or a FeedMarker that doesn't count.
func (c *Collection) Rename(name string) ([]byte, error) {
	_, description, err := c.Metadata()
	if err != nil && !errors.Is(err, ErrDoubted) {
		return nil, err
	}
	return c.seal(c.Key, name, description)
}

// Under seals the name and description again under next, the key that replaces the collection's. It is
// nil once anybody else was ever given a key: they could have sealed another name, and under next it
// would pass for the owner's. Then the owner names the calendar. It is nil, too, when the name doesn't
// count or open: that must not keep a key from being replaced.
func (c *Collection) Under(next *contentkey.CalendarKey) ([]byte, error) {
	name, description, err := c.Metadata()
	if err != nil || !c.Chain.OnlyEver(c.Owner) {
		return nil, nil
	}
	return c.seal(next, name, description)
}

func (c *Collection) seal(key *contentkey.CalendarKey, name, description string) ([]byte, error) {
	if description == FeedMarker && !c.Feed() {
		description = ""
	}
	return key.SealCalendarMeta(c.Org, name, description)
}

// Wipe clears the collection's keys. The collection must not be used afterwards.
func (c *Collection) Wipe() { c.keys.Wipe() }

// Writable reports whether the account may write items here.
func (c *Collection) Writable() bool { return c.Role != "reader" && !c.Due }

// ChainOwner names the account that signed a served calendar chain's first record. It is
// unverified: it only says whose public chains to fetch. OpenCollection verifies the signature.
func ChainOwner(rows [][]byte) (string, error) {
	records, err := DecodeChain(rows, contentkey.TypeChain)
	if err != nil {
		return "", err
	}
	owner := ""
	for _, r := range records {
		if string(r.Field("reason")) != "create" {
			continue
		}
		if owner != "" || len(r.Sigs) != 1 || r.Sigs[0].Signer.ID == "" {
			return "", errInput
		}
		owner = r.Sigs[0].Signer.ID
	}
	if owner == "" {
		return "", errInput
	}
	return owner, nil
}

// ForName is the snapshot without its older wraps: a listing or a rename needs the newest key alone.
func (row CollectionSnapshot) ForName() CollectionSnapshot {
	row.Older = nil
	return row
}

// OpenCollection verifies a served calendar against the unlocked account and its confirmed
// contacts, and opens its keys. A calendar somebody else owns opens only with that owner's
// confirmed identity, a grant they signed for this account and a wrap addressed to it. Its other
// members are not contacts of this account: Contacts holds the owner alone.
func (a *UnlockedAccount) OpenCollection(row CollectionSnapshot) (*Collection, error) {
	if a.Account == "" {
		return nil, errInput
	}
	owner, err := ChainOwner(row.Chain)
	if err != nil {
		return nil, err
	}
	dir, _ := a.Contacts(row.Contacts)
	if owner != a.Account && (len(dir) != 2 || dir[owner] == nil) {
		return nil, errInput
	}
	if err := ConfirmContacts(dir, a.Pins, a.Account, ""); err != nil {
		return nil, err
	}
	grants, role, err := a.grants(owner, row, dir)
	if err != nil {
		return nil, err
	}
	chain, err := a.VerifyCalendarChain(owner, row, dir, grants)
	if err != nil {
		return nil, err
	}
	a.saw(chain)
	c, err := a.open(row, owner, role, dir, grants, chain)
	if err != nil {
		return nil, err
	}
	c.Due = a.Due(chain, dir, a.Pins, grants)
	if owner == a.Account {
		c.Waiting = slices.ContainsFunc(grants.GrantTargets("account"), func(id string) bool { return dir[id] != nil && LacksKeys(chain, dir, id) })
	}
	return c, nil
}

func (a *UnlockedAccount) open(row CollectionSnapshot, owner, role string, dir contentkey.Directory, grants *contentkey.AuthChain, chain *contentkey.KeyChain) (*Collection, error) {
	keys, doubted, err := a.OpenCalendarKeys(row, dir, chain)
	if err != nil {
		return nil, err
	}
	return &Collection{Org: a.Org, Key: keys[HeadVersion(chain)], keys: keys, doubted: doubted,
		Owner: owner, Role: role, Chain: chain, Granted: NewestGrant(grants), metadata: row.Metadata, granted: len(row.Grants) > 0, self: a.Address()}, nil
}

// OpenToChange opens one of the account's own calendars from records it verified, to change who may
// open it. It also answers while ConfirmContacts refuses one of dir: then its keys are for nobody else.
func (a *UnlockedAccount) OpenToChange(row CollectionSnapshot, dir contentkey.Directory, grants *contentkey.AuthChain, chain *contentkey.KeyChain) (*Collection, error) {
	return a.open(row, a.Account, "owner", dir, grants, chain)
}

// LacksKeys reports whether member's current key opens less of the calendar than its owner's does.
func LacksKeys(chain *contentkey.KeyChain, dir contentkey.Directory, member string) bool {
	mine := chain.UnwrappedVersions(chain.Owner, dir[chain.Owner].Bundles)
	return slices.ContainsFunc(chain.UnwrappedVersions(member, dir[member].Bundles), func(v uint64) bool { return !slices.Contains(mine, v) })
}

// Keys are the collection's opened keys, which it clears with Wipe.
func (c *Collection) Keys() CalendarKeys { return c.keys }

// saw remembers a verified chain of the account's own, unless it doesn't contain the one seen before.
func (a *UnlockedAccount) saw(chain *contentkey.KeyChain) {
	if !a.ForKeeping || chain.Owner != a.Account {
		return
	}
	now := hashesOf(chain)
	if before, ok := a.seen[chain.ID]; ok && !slices.Contains(now.records, before.head) {
		return
	}
	if a.seen == nil {
		a.seen = map[string]chainHashes{}
	}
	a.seen[chain.ID] = now
}

// Due reports whether chain's newest version must be replaced before a write (EE9(2)), as every
// version made by an ended key must. The owner
// knows every member, so a member's replaced key counts too; anyone else sees the grants and
// whether the owner's own key was replaced.
func (a *UnlockedAccount) Due(chain *contentkey.KeyChain, dir contentkey.Directory, pins *contentkey.PinState, grants *contentkey.AuthChain) bool {
	if chain.Owner != a.Account {
		return chain.Due || contentkey.OwnerKeyReplaced(chain, dir)
	}
	return contentkey.ChainDueV2(contentkey.ChainDueIn{Chain: chain, Dir: dir, Pins: pins, SelfAccount: a.Account, Owner: a.Account, Authority: grants})
}

// HeadVersion is the newest key version of a chain VerifyCalendarChain accepted.
func HeadVersion(chain *contentkey.KeyChain) uint64 {
	return chain.Accepted[chain.Heads[0]].FieldInt("version")
}

// GrantMark names one grant record of a calendar: its place in the chain and its hash.
type GrantMark struct {
	Sequence uint64
	Hash     [32]byte
}

// NewestGrant marks the head of a verified grant chain. It is nil without one head: a fork has no newest
// record.
func NewestGrant(grants *contentkey.AuthChain) *GrantMark {
	if grants == nil || len(grants.Heads) != 1 {
		return nil
	}
	return &GrantMark{Sequence: grants.Accepted[grants.Heads[0]].FieldInt("grant sequence"), Hash: grants.Heads[0]}
}

// ServedGrants decodes a calendar's served grant records, and refuses them when seen, the hash of the
// newest record this browser saw, is not among them: a server could serve the chain as it was before
// somebody's access ended, and every signature in it would hold.
func ServedGrants(rows [][]byte, seen []byte) ([]contentkey.Record, error) {
	recs, err := DecodeOptional(rows, contentkey.TypeGrant)
	if err != nil {
		return nil, err
	}
	if len(seen) == 0 {
		return recs, nil
	}
	if !slices.ContainsFunc(recs, func(r contentkey.Record) bool { h := r.Hash(); return bytes.Equal(h[:], seen) }) {
		return nil, errInput
	}
	return recs, nil
}

// grants verifies the calendar's grant records as owner's and returns the role they give this
// account; a calendar without one is refused.
func (a *UnlockedAccount) grants(owner string, row CollectionSnapshot, dir contentkey.Directory) (*contentkey.AuthChain, string, error) {
	recs, err := ServedGrants(row.Grants, row.SeenGrant)
	if err != nil {
		return nil, "", err
	}
	var grants *contentkey.AuthChain
	if len(recs) > 0 {
		if grants = contentkey.VerifyGrants(a.Org, contentkey.Grants{Calendar: row.ID, Owner: owner, Dir: dir}, recs); len(grants.Refused) != 0 {
			return nil, "", errInput
		}
	}
	if owner == a.Account {
		return grants, "owner", nil
	}
	role := grants.GrantRole("account", a.Account)
	if role == "" {
		return nil, "", errInput
	}
	return grants, role, nil
}

// ServedHead marks the newest served grant record that was verified, also of a calendar that doesn't open:
// the record that ends this account's own access, or one served without its key. It is nil when none was.
// Only people whose identity this account confirmed count as signers, so nobody else can move the mark.
func (a *UnlockedAccount) ServedHead(row CollectionSnapshot) (*GrantMark, error) {
	owner, err := ChainOwner(row.Chain)
	if err != nil {
		return nil, err
	}
	recs, err := ServedGrants(row.Grants, row.SeenGrant)
	if err != nil || a.Account == "" || row.ID == "" {
		return nil, errInput
	}
	dir, _ := a.Contacts(row.Contacts)
	for id, ac := range dir {
		if id != a.Account && ConfirmContacts(contentkey.Directory{id: ac}, a.Pins, a.Account, "") != nil {
			delete(dir, id)
		}
	}
	if dir[owner] == nil || len(recs) == 0 {
		return nil, nil
	}
	return NewestGrant(contentkey.VerifyGrants(a.Org, contentkey.Grants{Calendar: row.ID, Owner: owner, Dir: dir}, recs)), nil
}

// SharedBy names the account that shares a served calendar with this one: its owner, once grants
// signed with the keys the owner is served with give this account a role. The owner may be someone
// this account never accepted, so it says who asks, never that the calendar may open.
func (a *UnlockedAccount) SharedBy(row CollectionSnapshot) (string, error) {
	owner, err := ChainOwner(row.Chain)
	if err != nil {
		return "", err
	}
	dir, _ := a.Contacts(row.Contacts)
	if a.Account == "" || owner == a.Account || len(dir) != 2 || dir[owner] == nil {
		return "", errInput
	}
	_, _, err = a.grants(owner, row, dir)
	return owner, err
}

// VerifyCalendarChain verifies owner's served calendar chain: one head, every record accepted.
func (a *UnlockedAccount) VerifyCalendarChain(owner string, row CollectionSnapshot, dir contentkey.Directory, grants *contentkey.AuthChain) (*contentkey.KeyChain, error) {
	if a.Account == "" || owner == "" || row.ID == "" {
		return nil, errInput
	}
	records, err := DecodeChain(row.Chain, contentkey.TypeChain)
	if err != nil {
		return nil, err
	}
	chain := contentkey.VerifyKeyChain(a.Org, contentkey.KeyChainIn{Scope: "calendar", ID: row.ID, Owner: owner, Dir: dir, Authority: grants}, records)
	if len(chain.Heads) != 1 || len(chain.Refused) != 0 {
		return nil, errInput
	}
	return chain, nil
}

// OpenCalendarKeys opens the keys served to this account under a verified chain, and names the
// versions (doubted) nobody with the authority vouches for, those without a key here included. The
// newest version must open. An older one that doesn't is left out: only what is under it stays closed.
func (a *UnlockedAccount) OpenCalendarKeys(row CollectionSnapshot, dir contentkey.Directory, chain *contentkey.KeyChain) (CalendarKeys, map[uint64]bool, error) {
	account, err := contentkey.KeyPairFromSeed(a.AccountSeed)
	if err != nil {
		return nil, nil, err
	}
	defer wipeKeyPair(account)
	keys, doubted := CalendarKeys{}, map[uint64]bool{}
	maps.Copy(doubted, chain.Untrusted)
	open := func(w WrapSnapshot) (uint64, error) {
		wrap, err := contentkey.DecodeRecord(w.WrapRecord)
		if err != nil || wrap.Type != contentkey.TypeWrap || string(wrap.Field("target ID")) != a.Account {
			return 0, errInput
		}
		key, untrusted, err := contentkey.OpenCalendarKeyDirectV2(a.Org, row.ID, chain, dir, map[uint64]*contentkey.KeyPair{a.AccountVersion: account}, wrap, w.WrappedSeed)
		if err != nil {
			return 0, errInput
		}
		v := uint64(key.Version())
		if keys[v] != nil {
			key.Wipe()
			return v, nil
		}
		keys[v], doubted[v] = key, doubted[v] || untrusted
		return v, nil
	}
	if v, err := open(WrapSnapshot{row.WrapRecord, row.WrappedSeed}); err != nil || v != HeadVersion(chain) {
		keys.Wipe()
		return nil, nil, errInput
	}
	for _, w := range row.Older {
		_, _ = open(w)
	}
	return keys, doubted, nil
}

// FeedMarker is the sealed description of a collection its holder made for a subscription. Feed
// parts open only there: the server's subscribed flag alone does not let them in.
const FeedMarker = "kycalendar:outside-calendar"
