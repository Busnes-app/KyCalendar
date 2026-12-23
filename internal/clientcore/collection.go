package clientcore

import "github.com/Busnes-app/kycalendar/internal/contentkey"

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
	Org      string
	Key      *contentkey.CalendarKey
	metadata []byte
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

// OpenCollection verifies a served calendar against the unlocked account and its confirmed
// contacts, and opens its current key.
func (a *UnlockedAccount) OpenCollection(row CollectionSnapshot) (*Collection, error) {
	if a.Account == "" {
		return nil, errInput
	}
	dir, _ := a.Contacts(row.Contacts)
	if err := ConfirmContacts(dir, a.Pins, a.Account, ""); err != nil {
		return nil, err
	}
	recs, err := DecodeOptional(row.Grants, contentkey.TypeGrant)
	if err != nil {
		return nil, err
	}
	var grants *contentkey.AuthChain
	if len(recs) > 0 {
		if grants = contentkey.VerifyGrants(a.Org, contentkey.Grants{Calendar: row.ID, Owner: a.Account, Dir: dir}, recs); len(grants.Refused) != 0 {
			return nil, errInput
		}
	}
	key, _, err := a.OpenCalendarChain(row, dir, grants)
	if err != nil {
		return nil, err
	}
	return &Collection{Org: a.Org, Key: key, metadata: row.Metadata}, nil
}

// OpenCalendarChain verifies the owner's calendar chain and opens its newest key from the account wrap.
func (a *UnlockedAccount) OpenCalendarChain(row CollectionSnapshot, dir contentkey.Directory, grants *contentkey.AuthChain) (*contentkey.CalendarKey, *contentkey.KeyChain, error) {
	if a.Account == "" || row.ID == "" {
		return nil, nil, errInput
	}
	records, err := DecodeChain(row.Chain, contentkey.TypeChain)
	if err != nil {
		return nil, nil, err
	}
	owner, org := a.Account, a.Org
	chain := contentkey.VerifyKeyChain(org, contentkey.KeyChainIn{Scope: "calendar", ID: row.ID, Owner: owner, Dir: dir, Authority: grants}, records)
	if len(chain.Heads) != 1 || len(chain.Refused) != 0 {
		return nil, nil, errInput
	}
	wrap, err := contentkey.DecodeRecord(row.WrapRecord)
	if err != nil || wrap.Type != contentkey.TypeWrap || string(wrap.Field("target ID")) != owner {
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
