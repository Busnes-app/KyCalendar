package clientcore

import (
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
)

// CollectionSnapshot is one calendar's signed records, wrap and sealed metadata as the server
// serves them (JSON). OpenCollection verifies it.
type CollectionSnapshot struct {
	ID                                string
	Chain                             [][]byte
	WrapRecord, WrappedSeed, Metadata []byte
	// Grants and Contacts are present once the calendar is shared: the chain's holders and
	// signers are verified against them.
	Grants   [][]byte
	Contacts map[string]ContactChains
}

// Collection is one verified calendar: its opened key and sealed metadata.
type Collection struct {
	Org string
	Key *contentkey.CalendarKey
	// Owner is the account whose signature starts the calendar's chain. Role is what the owner's
	// signed grants give this account: owner, manager, editor or reader. Neither is the server's word.
	Owner, Role string
	// Chain is the calendar's verified key chain: it says whether an invitation may be filed here
	// (clientitip.FoldTarget).
	Chain    *contentkey.KeyChain
	metadata []byte
	self     itip.Address // the account that opened it
}

// Metadata opens the collection's sealed name and description.
func (c *Collection) Metadata() (name, description string, err error) {
	return c.Key.OpenCalendarMeta(c.Org, c.metadata)
}

// Feed reports whether the collection's sealed metadata carries FeedMarker.
func (c *Collection) Feed() bool {
	_, description, err := c.Metadata()
	return err == nil && description == FeedMarker
}

// Wipe clears the collection's key. The collection must not be used afterwards.
func (c *Collection) Wipe() { c.Key.Wipe() }

// Writable reports whether the account may write items here.
func (c *Collection) Writable() bool { return c.Role != "reader" }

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

// OpenCollection verifies a served calendar against the unlocked account and its confirmed
// contacts, and opens its current key. A calendar somebody else owns opens only with that owner's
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
	key, chain, err := a.OpenCalendarChain(owner, row, dir, grants)
	if err != nil {
		return nil, err
	}
	return &Collection{Org: a.Org, Key: key, Owner: owner, Role: role, Chain: chain, metadata: row.Metadata, self: a.Address()}, nil
}

// grants verifies the calendar's grant records as owner's and returns the role they give this
// account; a calendar without one is refused.
func (a *UnlockedAccount) grants(owner string, row CollectionSnapshot, dir contentkey.Directory) (*contentkey.AuthChain, string, error) {
	recs, err := DecodeOptional(row.Grants, contentkey.TypeGrant)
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

// OpenCalendarChain verifies owner's calendar chain and opens its newest key from the wrap to this account.
func (a *UnlockedAccount) OpenCalendarChain(owner string, row CollectionSnapshot, dir contentkey.Directory, grants *contentkey.AuthChain) (*contentkey.CalendarKey, *contentkey.KeyChain, error) {
	if a.Account == "" || owner == "" || row.ID == "" {
		return nil, nil, errInput
	}
	records, err := DecodeChain(row.Chain, contentkey.TypeChain)
	if err != nil {
		return nil, nil, err
	}
	org := a.Org
	chain := contentkey.VerifyKeyChain(org, contentkey.KeyChainIn{Scope: "calendar", ID: row.ID, Owner: owner, Dir: dir, Authority: grants}, records)
	if len(chain.Heads) != 1 || len(chain.Refused) != 0 {
		return nil, nil, errInput
	}
	wrap, err := contentkey.DecodeRecord(row.WrapRecord)
	if err != nil || wrap.Type != contentkey.TypeWrap || string(wrap.Field("target ID")) != a.Account {
		return nil, nil, errInput
	}
	account, err := contentkey.KeyPairFromSeed(a.AccountSeed)
	if err != nil {
		return nil, nil, err
	}
	defer wipeKeyPair(account)
	calendar, untrusted, err := contentkey.OpenCalendarKeyDirectV2(org, row.ID, chain, dir, map[uint64]*contentkey.KeyPair{a.AccountVersion: account}, wrap, row.WrappedSeed)
	if err != nil || untrusted || chain.Due || chain.Accepted[chain.Heads[0]].FieldInt("version") != uint64(calendar.Version()) {
		return nil, nil, errInput
	}
	return calendar, chain, nil
}

// FeedMarker is the sealed description of a collection its holder made for a subscription. Feed
// parts open only there: the server's subscribed flag alone does not let them in.
const FeedMarker = "kycalendar:outside-calendar"
