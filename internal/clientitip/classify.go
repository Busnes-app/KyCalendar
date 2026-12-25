// Package clientitip is the client's half of scheduling under client-side E2EE (E2EE spec EE8,
// EE10, EE23; build plan P5): it classifies recipients, plans and seals the messages an edit
// produces, and checks, orders and files the envelopes that arrive. It reuses only the pure rules
// of internal/itip, never the server's delivery code, and does no I/O. Browsers run it as
// WebAssembly (EE5); server packages never import it.
package clientitip

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// Env is what the client has verified for itself. Nothing in it is a server's claim: chains are
// verified, keys pinned, and the KyPost pins come from the release.
type Env struct {
	Org, Cell string
	Account   string // the client's own account
	Address   string // its calendar user address, normalized (skeleton.NormalizeAddress)
	// Device signs; nil is an unverified web session, which signs nothing (EE11, EE18).
	Device  *contentkey.VerifiedDevice
	Dir     contentkey.Directory             // verified bundle and device chains
	Pins    *contentkey.PinState             // this account's pin store
	Root    *contentkey.OrgRoot              // the pinned org root; nil before genesis
	Rosters map[string]*contentkey.AuthChain // verified group rosters
	// PlatformDomains are the shared platform domains (krotrimail.com), from the build: never
	// classified by domain.
	PlatformDomains []string
	// InboxKeys holds this account's older inbox key versions (the device's current one is
	// Device.InboxKey); a web session puts its opened inbox key here.
	InboxKeys map[uint64]*contentkey.KeyPair
	// KyPost is the release's pin set; nil means contentkey.ReleaseKyPostPins().
	KyPost *contentkey.KyPostPins
	// Meet, if set, hears of everybody a hosted plan is about to write to before anything is sealed: it names
	// those nothing may go to, and remembers the others. What it changes in this Env counts for the plan.
	Meet func(to []string) (refused []string, err error)
	// Colleagues: only people of this org are written to, and the server refuses anyone else. An
	// address nobody here has a key for is then a colleague who hasn't set up encryption.
	Colleagues bool
	// Outside are the addresses that nobody in this org and nobody else on Krotri has, as far as the servers
	// know: they get ordinary mail. Whoever is remembered here or served as a colleague never does.
	Outside []string
	// Approved is the mail to people outside that the user has seen and wants sent.
	Approved []MailPreview
	Now      func() time.Time
}

func (e *Env) now() time.Time {
	if e.Now == nil {
		return time.Now()
	}
	return e.Now()
}

func (e *Env) kypost() *contentkey.KyPostPins {
	if e.KyPost == nil {
		return contentkey.ReleaseKyPostPins()
	}
	return e.KyPost
}

// Class is how a recipient is reached.
type Class int

const (
	// Refused gets nothing: an internal account whose key the client may not seal to (a
	// key-change block or a forked bundle chain). It never falls back to mail (EE23).
	Refused Class = iota
	// Internal gets a signed envelope sealed to its pinned inbox key (EE8).
	Internal
	// Unenrolled is internal with no pinned or authenticated inbox key: a skeleton-only
	// envelope, never external mail (EE23).
	Unenrolled
	// External gets plain iMIP through KyPost, sealed to KyPost's pinned sending key (EE10).
	External
)

// Recipient is a classified address.
type Recipient struct {
	Address string
	Class   Class
	Account string // Internal and, where known, Unenrolled and Refused
	// Internal only: the pinned bundle and the inbox key it names.
	BundleHash   [32]byte
	InboxVersion uint64
	InboxKey     []byte
}

func domainOf(addr string) string {
	at := strings.LastIndexByte(addr, '@')
	if at < 0 {
		return ""
	}
	return contentkey.NormalizeDomain(addr[at+1:])
}

// bundleEmail is the normalized address a verified bundle names.
func bundleEmail(b contentkey.Record) string {
	return MemberAddress(string(b.Field("email")))
}

// MemberAddress is the calendar address of the email a bundle names, as Classify and the signer checks read
// it. Whoever compares a bundle's email with an address compares this, or the two could disagree.
func MemberAddress(email string) string { return skeleton.NormalizeAddress("mailto:" + email) }

// accountsFor lists, sorted, every account whose verified bundle names addr. More than one
// means the client can't tell which is meant (Classify then sends nothing to an org address).
func (e *Env) accountsFor(addr string) []string {
	var ids []string
	for id, a := range e.Dir {
		if a == nil || a.Bundles == nil {
			continue
		}
		if b, ok := a.Bundles.Head(); ok && bundleEmail(b) == addr {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// orgAccount reports whether account id, whose verified bundle names an address on domain dom,
// makes that address internal: it is in a signed roster, or its bundle names this org and the
// domain is a platform one or the org has no `domains` record yet.
func (e *Env) orgAccount(id, addr, dom string, doms []string) bool {
	a := e.Dir[id]
	if a == nil {
		return false
	}
	b, ok := a.Bundles.Head()
	return e.inRoster(id, addr) || (ok && b.Scope == e.Org && (e.platform(dom) || len(doms) == 0))
}

// pinnedOrg lists the contacts whose pinned bundle (the pin store's own evidence, not the
// served directory) names addr and makes it internal: in a signed roster, or naming this org on
// a platform domain or before a `domains` record.
func (e *Env) pinnedOrg(addr, dom string, doms []string) []string {
	if e.Pins == nil {
		return nil
	}
	var out []string
	for id, bs := range e.Pins.ContactBundles() {
		for _, b := range bs {
			if bundleEmail(b) == addr && (e.inRoster(id, addr) || (b.Scope == e.Org && (e.platform(dom) || len(doms) == 0))) {
				out = append(out, id)
				break
			}
		}
	}
	return out
}

// inRoster reports whether account is a member of a verified roster for addr: the bundle the
// roster entry pins (from the account's verified chain or the pin store's evidence) names addr.
// A member's later bundle naming another address doesn't carry the membership to it (EE23).
func (e *Env) inRoster(account, addr string) bool {
	for _, r := range e.Rosters {
		st, ok := r.State()
		if !ok {
			continue
		}
		bh, ok := contentkey.RosterMemberBundle(st, account)
		if !ok {
			continue
		}
		if a := e.Dir[account]; a != nil && a.Bundles != nil {
			if b, ok := a.Bundles.Accepted[bh]; ok && bundleEmail(b) == addr {
				return true
			}
		}
		if e.Pins != nil {
			for _, b := range e.Pins.ContactBundles()[account] {
				if b.Hash() == bh && bundleEmail(b) == addr {
					return true
				}
			}
		}
	}
	return false
}

// Domains is the org's signed domain list under the pinned root, nil with no root or no
// `domains` record.
func (e *Env) Domains() []string {
	if e.Root == nil {
		return nil
	}
	return e.Root.Domains()
}

func (e *Env) platform(domain string) bool {
	return slices.ContainsFunc(e.PlatformDomains, func(d string) bool { return contentkey.NormalizeDomain(d) == domain })
}

// Classify resolves one recipient address (EE23). The client never sends an org-domain
// address as external mail, whatever the server says:
//   - internal if its domain is in the org's signed domain list, if it belongs to a signed
//     roster's member, or if the bundle the client pins for it names this org, for a platform
//     domain or while the org has no `domains` record (a server-made bundle for x@gmail.com
//     can't pull an invitation away from KyPost once the org lists its domains);
//   - before any `domains` record, an address on the sender's own non-platform domain is
//     internal (skeleton-only when it has no key);
//   - everything else is external.
//
// An internal address gets a sealed envelope only to an inbox key in the bundle the pin store
// lets it seal to; with none pinned or authenticated yet it is Unenrolled, and under a
// key-change block it is Refused.
func (e *Env) Classify(address string) Recipient {
	addr := skeleton.NormalizeAddress(address)
	r := Recipient{Address: addr}
	dom := domainOf(addr)
	doms := e.Domains()
	ids := e.accountsFor(addr)
	var acct string
	var a *contentkey.Account
	if len(ids) == 1 {
		acct, a = ids[0], e.Dir[ids[0]]
	}
	var named bool // a verified bundle for addr names this org
	if a != nil {
		if b, ok := a.Bundles.Head(); ok && b.Scope == e.Org {
			named = true
		}
	}
	internal := e.Colleagues && !slices.ContainsFunc(e.Outside, func(o string) bool { return normalize(o) == addr }) || slices.Contains(doms, dom) ||
		(a != nil && e.orgAccount(acct, addr, dom, doms)) ||
		(len(doms) == 0 && dom != "" && !e.platform(dom) && dom == domainOf(e.Address))
	if len(ids) > 1 && (internal || slices.ContainsFunc(ids, func(id string) bool {
		return e.orgAccount(id, addr, dom, doms) || (e.Pins != nil && len(e.Pins.Contact(id).Candidates) > 0)
	})) {
		// Several bundles claim an address the org's by any of them: the client can't tell which
		// is meant, so it sends nothing. A server's extra bundle never turns a colleague external.
		r.Class = Refused
		return r
	}
	if pinned := e.pinnedOrg(addr, dom, doms); len(pinned) > 0 && (len(ids) != 1 || !slices.Contains(pinned, ids[0]) || !internal) {
		// A colleague this client pinned stays one: the directory must resolve the address to
		// that account, still internal. Left out, replaced or contradicted, nothing is sent.
		r.Class = Refused
		return r
	}
	if !internal {
		r.Class = External
		return r
	}
	r.Account = acct
	if a == nil || !named {
		r.Class = Unenrolled
		return r
	}
	if e.Pins == nil {
		r.Class = Unenrolled
		return r
	}
	ct := e.Pins.Contact(acct)
	if len(ct.Candidates) == 0 {
		// First sight: the client pins the bundle it uses now (Launch trust). The caller writes
		// the pin; sealing uses exactly this bundle.
		b, ok := a.Bundles.Head()
		if !ok || len(a.Bundles.Heads) != 1 || a.Bundles.KeyChange {
			r.Class = Refused
			return r
		}
		return e.sealTo(r, b)
	}
	cand, ok := ct.SealTo()
	if ct.Blocked || !ok {
		r.Class = Refused
		return r
	}
	b, err := a.Bundles.SealTarget(strconv.FormatUint(cand.Version, 10), cand.Key)
	if err != nil {
		r.Class = Refused
		return r
	}
	return e.sealTo(r, b)
}

func (e *Env) sealTo(r Recipient, b contentkey.Record) Recipient {
	r.Class = Internal
	r.BundleHash = b.Hash()
	r.InboxVersion = b.FieldInt("inbox key version")
	r.InboxKey = b.Field("inbox public key")
	return r
}

// DroppedDomains is every domain in before's signed list that after's no longer holds: each
// member's client alerts on it (EE22).
func DroppedDomains(before, after []string) []string {
	var out []string
	norm := func(ds []string) []string {
		out := make([]string, len(ds))
		for i, d := range ds {
			out[i] = contentkey.NormalizeDomain(d)
		}
		return out
	}
	after = norm(after)
	for _, d := range norm(before) {
		if !slices.Contains(after, d) && !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}
