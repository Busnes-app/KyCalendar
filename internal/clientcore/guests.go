package clientcore

import (
	"bytes"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/clientitip"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/emersion/go-ical"
)

// Address is the account's own calendar address, from its verified bundle.
func (a *UnlockedAccount) Address() itip.Address {
	ac := a.Directory[a.Account]
	if ac == nil {
		return ""
	}
	head, _ := ac.Bundles.Head()
	addr, _ := itip.ParseAddress("mailto:" + string(head.Field("email")))
	return addr
}

// How far this account knows the identity somebody signs with.
const (
	TrustNew      = "new"      // never seen before: using it remembers it
	TrustKnown    = "known"    // the identity remembered
	TrustVerified = "verified" // the same, and the user compared its safety number
	// TrustChanged is another one than remembered, for this account or its address, the remembered one under
	// another address, or one never seen before that
	// took the place of an older one without its signature. Nothing goes to it until the user accepts it.
	TrustChanged = "changed"
)

// Trust is how far pins know the identity account is served with.
func Trust(pins *contentkey.PinState, account string, served *contentkey.Account) string {
	head, ok := served.Bundles.Head()
	t := pins.Contact(account)
	email := string(head.Field("email"))
	if !ok || !PlainAddress(email) || AddressTaken(pins, account, email) {
		return TrustChanged
	}
	if len(t.Candidates) == 0 {
		if served.Bundles.KeyChange {
			return TrustChanged
		}
		return TrustNew
	}
	c, ok := t.SealTo()
	switch {
	case !ok || c.Version != head.FieldInt("identity key version") || !bytes.Equal(c.Key, head.Field("identity public key")):
		return TrustChanged
	case clientitip.MemberAddress(email) != clientitip.MemberAddress(PinnedAddress(pins, account)):
		return TrustChanged // the same key: its owner says they have another address now
	case t.Verified:
		return TrustVerified
	}
	return TrustKnown
}

// PlainAddress reports whether email is an address as it stands. One that only becomes an address, or another
// one, by being tidied up is nobody's: the case of A to Z is all that may differ. Other letters may not, since
// some, like the Kelvin sign, turn into one of a to z.
func PlainAddress(email string) bool {
	addr, ok := itip.ParseAddress("mailto:" + email)
	return ok && addr.Email() == strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			r += 'a' - 'A'
		}
		return r
	}, email)
}

// PinnedAddress is the address in the newest bundle this account accepted for a member, whatever
// their served bundle says now ("" when none is pinned).
func PinnedAddress(pins *contentkey.PinState, account string) string {
	email, newest := "", uint64(0)
	for _, b := range pins.ContactBundles()[account] {
		if v := b.FieldInt("bundle version"); email == "" || v > newest {
			email, newest = string(b.Field("email")), v
		}
	}
	return email
}

// AddressTaken reports whether another pinned member already has the address.
func AddressTaken(pins *contentkey.PinState, account, email string) bool {
	addr := clientitip.MemberAddress(email)
	for id, bundles := range pins.ContactBundles() {
		if id != account && slices.ContainsFunc(bundles, func(b contentkey.Record) bool {
			return clientitip.MemberAddress(string(b.Field("email"))) == addr
		}) {
			return true
		}
	}
	return false
}

// GuestEnv is the scheduling rules' view of a hosted account and dir, the people it deals with. Whoever's
// identity changed is left out: nothing they sign counts, and nothing is sealed to them. dev signs; nil
// only reads. It holds the inbox key: use it within one operation.
func (a *UnlockedAccount) GuestEnv(dev *contentkey.VerifiedDevice, dir contentkey.Directory, pins *contentkey.PinState, now func() time.Time) (*clientitip.Env, error) {
	inbox, err := contentkey.KeyPairFromSeed(a.InboxSeed)
	if err != nil {
		return nil, err
	}
	known := contentkey.Directory{}
	for id, ac := range dir {
		if id == a.Account || Trust(pins, id, ac) != TrustChanged {
			known[id] = ac
		}
	}
	return &clientitip.Env{Org: a.Org, Account: a.Account, Address: string(a.Address()), Device: dev, Dir: known, Pins: pins,
		InboxKeys: map[uint64]*contentkey.KeyPair{a.InboxVersion: inbox}, Colleagues: true, Now: now}, nil
}

// Copy is the opened item as the scheduling rules read it.
func (o *OpenedItem) Copy() (clientitip.Copy, error) {
	var st skeleton.State
	if len(o.Merged.State) > 0 {
		var err error
		if st, err = skeleton.DecodeState(o.Merged.State); err != nil {
			return clientitip.Copy{}, err
		}
	}
	if err := skeleton.DecodeGuests(o.Merged.Guests, &st); err != nil {
		return clientitip.Copy{}, err
	}
	return clientitip.Copy{Base: bytes.Clone(o.Merged.ICal), State: st, Source: o.Source(), Foreign: o.Origin != (Origin{})}, nil
}

// Source is where the opened item's content came from: the holder, one signer, or, when it isn't all
// the same, nobody who can be named.
func (o *OpenedItem) Source() skeleton.Source {
	var src skeleton.Source
	for _, s := range o.Merged.Trust {
		if src != "" && s != src {
			return "mail"
		}
		src = s
	}
	if src == "" {
		return skeleton.Holder
	}
	return src
}

// meeting is what a client shows of an event with guests, nil for any other event. A booking is none:
// nobody invited its holder, and there is nobody to answer.
func (c *Collection) meeting(o *OpenedItem) (map[string]any, error) {
	if o.Origin.Booked {
		return nil, nil
	}
	cal, err := decodeCalendar(o.Merged.ICal)
	if err != nil {
		return nil, err
	}
	if !itip.Shared(cal) && len(o.Merged.Guests) == 0 {
		return nil, nil
	}
	cp, err := o.Copy()
	if err != nil {
		return nil, err
	}
	org, _ := itip.Organizer(cal)
	m := map[string]any{"organizer": org.Email(), "mine": o.HolderOnly() && (org == c.self || org == "") && c.self != "",
		"ended": itip.Ended(cal), "mark": itip.Mark(cal), "answer": itip.Answer(cal, c.self)}
	if by, ok := strings.CutPrefix(string(o.Source()), "signed:"); ok {
		m["signed_by"] = by
	}
	if mailed, answerable := clientitip.ByMail(cp.State); mailed {
		m["by_mail"], m["answerable"] = true, answerable
	}
	whole, dates := clientitip.Crossed(cal, cp.State)
	if whole {
		m["undo"] = true
	}
	guests := []any{}
	if m["mine"] == true {
		gs, err := clientitip.Guests(cp.Base, cp.State)
		if err != nil {
			return nil, err
		}
		for _, g := range gs {
			guests = append(guests, map[string]any{"address": g.Address, "answer": g.Answer, "answer_by": g.AnswerBy, "answer_is_old": g.AnswerIsOld,
				"earlier": g.Earlier, "earlier_by": g.EarlierBy, "message_id": g.MessageID, "delivered": g.Delivered,
				"times_only": g.TimesOnly, "removed": g.Removed, "behind": g.Behind, "told": g.Told, "dates": datesView(g.Dates)})
		}
	} else if people, err := itip.Guests(cal); err == nil {
		for _, a := range people {
			guests = append(guests, map[string]any{"address": a.Email()})
		}
	}
	m["guests"] = guests
	if own := ownDates(cal, c.self); m["mine"] == false && len(own) > 0 {
		m["dates"] = own
	}
	if len(dates) > 0 {
		undo := make([]any, len(dates))
		for i, d := range dates {
			undo[i] = d
		}
		m["undo_dates"] = undo
	}
	return m, nil
}

func datesView(dates []clientitip.DateAnswer) []any {
	out := []any{}
	for _, d := range dates {
		out = append(out, map[string]any{"date": d.Date, "answer": d.Answer, "answer_by": d.AnswerBy, "answer_is_old": d.AnswerIsOld,
			"earlier": d.Earlier, "earlier_by": d.EarlierBy})
	}
	return out
}

// ownDates are self's answers to single dates of somebody else's series that aren't the one to the series.
func ownDates(cal *ical.Calendar, self itip.Address) []any {
	out := []any{}
	m, err := calendar.Master(cal)
	if err != nil {
		return out
	}
	for _, c := range cal.Children {
		p := c.Props.Get(ical.PropRecurrenceID)
		if c.Name != ical.CompEvent || p == nil {
			continue
		}
		key, ok := calendar.OccurrenceKey(cal, p)
		if a := itip.AnswerOf(c, self); ok && a != itip.AnswerOf(m, self) {
			out = append(out, map[string]any{"date": key, "answer": a})
		}
	}
	slices.SortFunc(out, func(a, b any) int {
		return strings.Compare(a.(map[string]any)["date"].(string), b.(map[string]any)["date"].(string))
	})
	return out
}

// EventView is what a client shows of one event's plaintext, such as an invitation not filed yet,
// to a viewer in zone (PersonalItem.Zone).
func EventView(uid, zone string, object []byte) (map[string]any, error) {
	item := PersonalItem{UID: uid, Component: ical.CompEvent, Zone: zone}
	top, err := master(object, item)
	if err != nil {
		return nil, err
	}
	return itemView(item, top, object, false), nil
}
