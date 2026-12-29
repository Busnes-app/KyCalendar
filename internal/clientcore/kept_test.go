package clientcore

import (
	"bytes"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// person is an account enrolled as the browser enrolls one, beside a phone (dev-1) that was there first, with
// the keys to sign more records of it.
type person struct {
	t        *testing.T
	org      string
	name     string
	identity *hybridsig.PrivateKey
	signer   *hybridsig.PrivateKey
	phone    *hybridsig.PrivateKey
	payload  []byte
	account  AccountSnapshot
	calendar CollectionSnapshot // personal-alice, as newSealed's
	tasks    CollectionSnapshot
}

func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func newPerson(t *testing.T) *person {
	return enroll(t, must(hybridsig.Generate())(t), "org-a", "alice")
}

func enroll(t *testing.T, identity *hybridsig.PrivateKey, org, account string) *person {
	t.Helper()
	f := loadFixture(t)
	slot, device, signer, err := BrowserKeys(f.Payload)
	if err != nil {
		t.Fatal(err)
	}
	b := must(contentkey.BuildWebEnrollment(contentkey.WebEnrollmentInput{Org: org, Account: account, Email: "alice@example.test",
		CalendarID: "personal-alice", TaskListID: "tasks-alice",
		Device:     contentkey.Device{ID: WebDeviceID, Kind: contentkey.ClientWebKeyring, XWing: device.PublicKey(), Signing: signer.Public().Bytes()},
		SlotPublic: slot.PublicKey(), Wrapped: []byte{1}}, identity))(t)
	row := func(id string, c *contentkey.WebEnrollmentCalendar) CollectionSnapshot {
		return CollectionSnapshot{ID: id, Chain: [][]byte{c.Create}, WrapRecord: c.WrapRecord, WrappedSeed: c.WrappedSeed, Metadata: c.Metadata}
	}
	p := &person{t: t, org: org, name: account, phone: must(hybridsig.Generate())(t), identity: identity, signer: signer,
		payload: append(bytes.Clone(f.Payload[:129]), IdentityFingerprint(1, identity.Public().Bytes())...),
		account: AccountSnapshot{Org: org, Account: account, Bundles: [][]byte{b.Bundle}, Devices: [][]byte{b.Device},
			Slots: [][]byte{b.Descriptor}, Pins: []PinSnapshot{{Record: b.Pins, Sealed: b.PinsSealed, AccountKeyVersion: 1}},
			AccountWrap: b.AccountWrap, AccountWrapRecord: b.AccountWrapRecord, InboxWrap: b.InboxWrap},
		calendar: row("personal-alice", b.Calendar), tasks: row("tasks-alice", b.Tasks)}
	web := must(contentkey.DecodeRecord(b.Device))(t)
	p.account.Devices = nil
	first := p.device("add", "dev-1", p.phone, nil)
	p.byIdentity(&first)
	p.account.Devices = [][]byte{first.Encode()}
	next := contentkey.Record{Type: web.Type, Scope: web.Scope, Fields: slices.Clone(web.Fields)}
	next.Fields[1], next.Fields[2] = []byte("2"), must(contentkey.EncodeHashes(first.Hash()))(t)
	p.byPhone(&next)
	p.account.Devices = append(p.account.Devices, next.Encode())
	p.bundle(same)
	return p
}

func (p *person) unlock() *UnlockedAccount {
	p.t.Helper()
	a := must(Unlock(toJSON(p.t, p.account), p.payload))(p.t)
	a.ForKeeping = true
	return a
}

func (p *person) byIdentity(r *contentkey.Record) {
	p.t.Helper()
	if err := r.Sign(contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: p.name, Version: "1"}, p.identity); err != nil {
		p.t.Fatal(err)
	}
}

func (p *person) byPhone(r *contentkey.Record) {
	p.t.Helper()
	if err := r.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: p.name, Version: "dev-1"}, p.phone); err != nil {
		p.t.Fatal(err)
	}
}

// device is the next record of the device chain, not signed yet.
func (p *person) device(action, id string, key *hybridsig.PrivateKey, cutoffs []byte) contentkey.Record {
	p.t.Helper()
	none := must(contentkey.EncodeHashes())(p.t)
	prev, xwing, sign, kind := none, []byte(nil), []byte(nil), []byte(nil)
	if n := len(p.account.Devices); n > 0 {
		prev = must(contentkey.EncodeHashes(lastOf(p.t, p.account.Devices).Hash()))(p.t)
	}
	if action == "add" {
		cutoffs, xwing, sign, kind = none, must(contentkey.NewKeyPair())(p.t).PublicKey(), key.Public().Bytes(), []byte("ios")
	}
	return must(contentkey.NewRecord(contentkey.TypeDevice, p.org, []byte(p.name), []byte(strconv.Itoa(len(p.account.Devices)+1)), prev,
		[]byte(action), []byte(id), xwing, sign, kind, cutoffs, none))(p.t)
}

func lastOf(t *testing.T, chain [][]byte) contentkey.Record {
	t.Helper()
	return must(contentkey.DecodeRecord(chain[len(chain)-1]))(t)
}

// bundle adds a bundle that names the device and slot heads as they are now, with change applied.
func (p *person) bundle(change func(contentkey.Record)) {
	p.t.Helper()
	head := lastOf(p.t, p.account.Bundles)
	next := contentkey.Record{Type: head.Type, Scope: head.Scope, Fields: slices.Clone(head.Fields)}
	prev := head.Hash()
	d, s := lastOf(p.t, p.account.Devices).Hash(), lastOf(p.t, p.account.Slots).Hash()
	copy(next.Fields[2:], [][]byte{[]byte(strconv.FormatUint(head.FieldInt("bundle version")+1, 10)), must(contentkey.EncodeHashes(prev))(p.t)})
	copy(next.Fields[10:], [][]byte{d[:], s[:]})
	change(next)
	p.byIdentity(&next)
	p.account.Bundles = append(slices.Clone(p.account.Bundles), next.Encode())
}

func same(contentkey.Record) {}

// tablet adds dev-3 and returns its signing key.
func (p *person) tablet() *hybridsig.PrivateKey {
	p.t.Helper()
	key := must(hybridsig.Generate())(p.t)
	r := p.device("add", "dev-3", key, nil)
	p.byPhone(&r)
	p.account.Devices = append(slices.Clone(p.account.Devices), r.Encode())
	p.bundle(same)
	return key
}

// loseTablet revokes it: what it signed after the calendar's record kept is no longer the owner's word.
func (p *person) loseTablet(kept [32]byte) {
	p.t.Helper()
	r := p.device("revoke", "dev-3", nil, must(contentkey.EncodeCutoffs(contentkey.Cutoff{
		ChainID: contentkey.ChainID("calendar", "personal-alice"), Head: kept}))(p.t))
	p.byPhone(&r)
	p.account.Devices = append(slices.Clone(p.account.Devices), r.Encode())
	p.bundle(same)
}

// signs is the browser's device, or the tablet when given, as the planner of a record.
func (p *person) signs(a *UnlockedAccount, tablet *hybridsig.PrivateKey) *contentkey.VerifiedDevice {
	p.t.Helper()
	dev := &contentkey.VerifiedDevice{Org: a.Org, Account: a.Account, AccountVer: a.AccountVersion,
		AccountKey: must(contentkey.KeyPairFromSeed(a.AccountSeed))(p.t), ClientKind: contentkey.ClientWebKeyring, DeviceID: WebDeviceID, DeviceSign: p.signer}
	if tablet != nil {
		dev.ClientKind, dev.DeviceID, dev.DeviceSign = "ios", "dev-3", tablet
		dev.Email, dev.DeviceXWing = "alice@example.test", must(contentkey.NewKeyPair())(p.t)
		dev.IdentityVer, dev.IdentitySign = 1, p.identity
		dev.InboxVer, dev.InboxKey = a.InboxVersion, must(contentkey.KeyPairFromSeed(a.InboxSeed))(p.t)
	}
	return dev
}

// rotated is row under a new key, signed by the browser's device, or by the tablet when given.
func (p *person) rotated(row CollectionSnapshot, tablet *hybridsig.PrivateKey) CollectionSnapshot {
	p.t.Helper()
	a := p.unlock()
	c := must(a.OpenCollection(row))(p.t)
	dev := p.signs(a, tablet)
	plan := must(contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{Dev: dev, CalendarID: row.ID, Owner: "alice",
		Chain: c.Chain, Dir: a.Directory, Pins: a.Pins}))(p.t)
	if len(plan.Wraps) != 1 {
		p.t.Fatalf("%d wraps", len(plan.Wraps))
	}
	row.Chain = append(slices.Clone(row.Chain), plan.Record.Encode())
	row.Metadata = must(c.Under(plan.CalendarKey))(p.t)
	row.Older = append(slices.Clone(row.Older), WrapSnapshot{row.WrapRecord, row.WrappedSeed})
	row.WrapRecord, row.WrappedSeed = plan.Wraps[0].Record.Encode(), plan.Wraps[0].Ciphertext
	return row
}

// entry is an entry its holder sealed under row's newest key.
func (p *person) entry(row CollectionSnapshot) PersonalItem {
	p.t.Helper()
	a := p.unlock()
	s := &sealed{t: p.t, a: a, c: must(a.OpenCollection(row))(p.t), wk: must(contentkey.NewWorkerKey())(p.t)}
	skel, b, err := skeleton.SplitV2([]byte(visit), skeleton.Holder)
	if err != nil {
		p.t.Fatal(err)
	}
	s.skel, s.base = string(skel), must(skeleton.EncodeBase(b, 0))(p.t)
	return s.item(s.holder(contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1}, s.base))
}

// shared is row after its owner granted bob the calendar and gave them its key. The key stays the same.
func (p *person) shared(row CollectionSnapshot) CollectionSnapshot {
	p.t.Helper()
	dev := p.signs(p.unlock(), nil)
	grant := must(contentkey.PlanGrant(contentkey.GrantIn{Dev: dev, CalendarID: row.ID, Owner: p.name,
		TargetKind: "account", TargetID: "bob", Role: "editor"}))(p.t)
	last, both := lastOf(p.t, row.Chain), lastOf(p.t, loadFixture(p.t).Calendar.Chain)
	named := grant.Hash()
	none := must(contentkey.EncodeHashes())(p.t)
	r := must(contentkey.NewRecord(contentkey.TypeChain, p.org, []byte("calendar"), []byte(row.ID), []byte(strconv.Itoa(len(row.Chain)+1)),
		last.Field("version"), must(contentkey.EncodeHashes(last.Hash()))(p.t), []byte("share"), last.Field("public key"),
		both.Field("holder list"), none, named[:], nil))(p.t)
	p.byPhone(&r)
	row.Chain, row.Grants = append(slices.Clone(row.Chain), r.Encode()), [][]byte{grant.Encode()}
	return row
}

// keep is a sign-in: it opens the rows and keeps them over floor.
func (p *person) keep(floor []byte, rows ...CollectionSnapshot) *Kept {
	p.t.Helper()
	a := p.unlock()
	var open []*Collection
	for _, row := range rows {
		open = append(open, must(a.OpenCollection(row))(p.t))
	}
	return must(a.Keep(open, floor))(p.t)
}

// restart opens what k kept against the records as they are served now.
func (p *person) restart(k *Kept) *KeptAccount {
	p.t.Helper()
	return must(OpenKept(toJSON(p.t, p.account), k.Floor, k.Keys))(p.t)
}

func (p *person) refused(k *KeptAccount, row CollectionSnapshot, want error) {
	p.t.Helper()
	before, _ := k.Floor()
	c, err := k.OpenCollection(row)
	if err != want || c != nil {
		p.t.Errorf("%s opened: %v, want %v", row.ID, err, want)
	}
	if after, _ := k.Floor(); !bytes.Equal(before, after) {
		p.t.Error("a refused calendar moved the floor")
	}
}

func (p *person) opens(k *KeptAccount, row CollectionSnapshot) *Collection {
	p.t.Helper()
	c, err := k.OpenCollection(row)
	if err != nil {
		p.t.Fatalf("%s: %v", row.ID, err)
	}
	return c
}

func headOf(t *testing.T, floor []byte, id string) [32]byte {
	t.Helper()
	h, ok := must(decodeFloor(floor))(t).calendars[id]
	if !ok {
		t.Fatalf("the floor has no head of %s", id)
	}
	return h
}

// After a restart the kept keys read what the account reads: every version, a booking and a room's
// link under worker keys, and where an entry comes from. Nothing opened so may be written.
func TestKeptKeysReadTheSame(t *testing.T) {
	p := newPerson(t)
	first := p.unlock()
	s := &sealed{t: t, a: first, c: must(first.OpenCollection(p.calendar))(t), wk: must(contentkey.NewWorkerKey())(t)}
	skel, b, err := skeleton.SplitV2([]byte(visit), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	s.skel, s.base = string(skel), must(skeleton.EncodeBase(b, 0))(t)
	label, link := s.patch(skeleton.Op{Op: "conference", URL: "https://meet.example/x"})
	item := func() []PersonalItem {
		own := s.holder(contentkey.PartV2{Kind: base, Seq: 1}, s.base)
		return []PersonalItem{s.item(own),
			s.item(own, s.worker(contentkey.PartV2{Kind: patch, Seq: 2, Provenance: "meeting", Label: label}, link)),
			s.item(s.worker(contentkey.PartV2{Kind: base, Seq: 1, Provenance: "booking"}, s.base))}
	}
	items := item()
	p.calendar = p.rotated(p.calendar, nil)
	a := p.unlock()
	s.a, s.c = a, must(a.OpenCollection(p.calendar))(t)
	items = append(items, item()...)

	k := p.restart(p.keep(nil, p.calendar, p.tasks))
	c := p.opens(k, p.calendar)
	origins := 0
	for i, it := range items {
		want := must(s.c.ReadItem(it))(t)
		if got, err := c.ReadItem(it); err != nil || !reflect.DeepEqual(got, want) || got["title"] != "Visit" {
			t.Errorf("item %d: %v %v, want %v", i, got, err, want)
		}
		if want["origin"] != nil {
			origins++
		}
	}
	if origins != 4 {
		t.Errorf("%d items with an origin", origins)
	}
	if name, err := c.Name(); err != nil || name != "Calendar" {
		t.Errorf("name %q %v", name, err)
	}
	if c.Writable() || c.Owner != "alice" {
		t.Errorf("writable %v, owner %q", c.Writable(), c.Owner)
	}
	if name, err := p.opens(k, p.tasks).Name(); err != nil || name != "Tasks" {
		t.Errorf("name %q %v", name, err)
	}
}

// An account other than the kept one, or with records that no longer contain what was verified
// before, opens nothing and moves nothing: neither after a restart nor at the next sign-in.
func TestKeptFloorHoldsTheAccount(t *testing.T) {
	p := newPerson(t)
	earlier := p.account
	p.tablet()
	k := p.keep(nil, p.calendar)
	p.opens(p.restart(k), p.calendar)

	refuse := func(name string, p *person, floor []byte) {
		t.Helper()
		if a, err := OpenKept(toJSON(t, p.account), floor, k.Keys); err != RefusedAccount || a != nil {
			t.Errorf("%s: opened (%v)", name, err)
		}
		a := p.unlock()
		if err := a.Follows(floor); err != RefusedAccount {
			t.Errorf("%s: follows (%v)", name, err)
		}
		// Keep checks for itself, whether or not Follows was asked.
		if out, err := a.Keep([]*Collection{must(a.OpenCollection(p.calendar))(t)}, floor); err != RefusedAccount || out != nil {
			t.Errorf("%s: kept (%v)", name, err)
		}
	}
	for name, change := range map[string]func(*keptFloor){
		"another organisation": func(f *keptFloor) { f.org = "org-b" },
		"another account":      func(f *keptFloor) { f.account = "bob" },
		"another identity":     func(f *keptFloor) { flipLast(f.identity) },
		"bundle head":          func(f *keptFloor) { flipLast(f.bundle[:]) },
		"device head":          func(f *keptFloor) { flipLast(f.device[:]) },
		"slot head":            func(f *keptFloor) { flipLast(f.slot[:]) },
	} {
		f := must(decodeFloor(k.Floor))(t)
		change(f)
		refuse(name, p, must(f.encode())(t))
	}
	older := *p
	older.account = earlier
	refuse("older records", &older, k.Floor)
	refuse("the same names under another identity", newPerson(t), k.Floor)
	refuse("the same identity in another organisation", enroll(t, p.identity, "org-b", "alice"), k.Floor)

	// Records that don't verify as one unbroken account are refused as well.
	for name, change := range map[string]func(*person){
		"changed bundle": func(p *person) {
			p.account.Bundles = append([][]byte{bytes.Clone(p.account.Bundles[0])}, p.account.Bundles[1:]...)
			flipLast(p.account.Bundles[0])
		},
		"changed device": func(p *person) {
			p.account.Devices = append([][]byte{bytes.Clone(p.account.Devices[0])}, p.account.Devices[1:]...)
			flipLast(p.account.Devices[0])
		},
		"fork": func(p *person) {
			fork := *p
			fork.account.Bundles = p.account.Bundles[:2]
			fork.bundle(func(r contentkey.Record) { r.Fields[1] = []byte("other@example.test") })
			p.account.Bundles = append(slices.Clone(p.account.Bundles), fork.account.Bundles[2])
		},
		"devices the bundle doesn't name": func(p *person) { p.account.Devices = p.account.Devices[:2] },
	} {
		q := *p
		change(&q)
		if _, err := OpenKept(toJSON(t, q.account), k.Floor, k.Keys); err != RefusedAccount {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A new account key alone changes nothing here, and the new floor then refuses the records before it.
	p.bundle(func(r contentkey.Record) {
		r.Fields[6], r.Fields[7] = []byte("2"), must(contentkey.NewKeyPair())(t).PublicKey()
	})
	next := p.restart(k)
	if c := p.opens(next, p.calendar); c.doubted[1] {
		t.Error("a new account key puts the calendar's key in doubt")
	}
	moved := must(next.Floor())(t)
	p.account.Bundles = p.account.Bundles[:3]
	refuse("records before the new account key", p, moved)
	if _, err := OpenKept(toJSON(t, p.account), k.Floor, k.Keys); err != nil {
		t.Error("control:", err)
	}
}

// A name and a subscription's mark count only under the newest key, although the older one still opens;
// the calendar opens without them, and its owner names it again.
func TestNameUnderAReplacedKey(t *testing.T) {
	p := newPerson(t)
	a := p.unlock()
	c := must(a.OpenCollection(p.calendar))(t)
	old := must(c.Key.SealCalendarMeta(p.org, "Old", FeedMarker))(t)
	p.calendar.Metadata = old
	if c = must(a.OpenCollection(p.calendar))(t); must(c.Name())(t) != "Old" || !c.Feed() {
		t.Fatal("the name and mark don't count under the newest key")
	}
	before := p.entry(p.calendar)
	row := p.rotated(p.calendar, nil)
	if c = must(a.OpenCollection(row))(t); must(c.Name())(t) != "Old" || !c.Feed() {
		t.Fatal("a key change lost the name or the mark")
	}
	row.Metadata = old
	c = must(a.OpenCollection(row))(t)
	if _, _, err := c.Metadata(); !errors.Is(err, ErrDoubted) || must(c.Name())(t) != "" || c.Feed() {
		t.Fatalf("under a replaced key: %v, feed %v", err, c.Feed())
	}
	if _, err := c.ReadItem(before); err != nil {
		t.Fatalf("an entry under it: %v", err)
	}
	row.Metadata = must(c.Rename("New"))(t)
	if c = must(a.OpenCollection(row))(t); must(c.Name())(t) != "New" || c.Feed() {
		t.Fatal("the calendar can't be named again")
	}
}

// A kept key opens only the calendar and version it was made for.
func TestKeptKeysMustMatchTheChain(t *testing.T) {
	p := newPerson(t)
	before := p.entry(p.calendar)
	p.calendar = p.rotated(p.calendar, nil)
	k := p.keep(nil, p.calendar, p.tasks)
	for name, change := range map[string]func(keptKeys){
		"newest version":     func(keys keptKeys) { flipLast(keys["personal-alice"][2].seed) },
		"older version":      func(keys keptKeys) { flipLast(keys["personal-alice"][1].seed) },
		"a version too many": func(keys keptKeys) { keys["personal-alice"][3] = keys["personal-alice"][2] },
		"swapped versions": func(keys keptKeys) {
			c := keys["personal-alice"]
			c[1], c[2] = c[2], c[1]
		},
		"swapped calendars": func(keys keptKeys) {
			a, b := keys["personal-alice"], keys["tasks-alice"]
			a[1], b[1] = b[1], a[1]
		},
	} {
		keys := must(decodeKeys(bytes.Clone(k.Keys)))(t)
		change(keys)
		opened := p.restart(&Kept{Keys: must(keys.encode())(t), Floor: k.Floor})
		p.refused(opened, p.calendar, errInput)
		if name == "swapped calendars" {
			p.refused(opened, p.tasks, errInput)
		} else {
			p.opens(opened, p.tasks)
		}
	}
	// Without the older version what is under it stays closed; the rest opens.
	keys := must(decodeKeys(bytes.Clone(k.Keys)))(t)
	delete(keys["personal-alice"], 1)
	c := p.opens(p.restart(&Kept{Keys: must(keys.encode())(t), Floor: k.Floor}), p.calendar)
	if _, err := c.ReadItem(before); !errors.Is(err, contentkey.ErrOpen) {
		t.Errorf("an entry under a key that wasn't kept: %v", err)
	}
	if name, err := c.Name(); err != nil || name != "Calendar" {
		t.Errorf("name %q %v", name, err)
	}
	// Records under the name of another calendar, or changed ones.
	opened := p.restart(k)
	posing := p.tasks
	posing.ID = p.calendar.ID
	p.refused(opened, posing, errInput)
	changed := p.calendar
	changed.Chain = [][]byte{bytes.Clone(changed.Chain[0]), changed.Chain[1]}
	flipLast(changed.Chain[0])
	p.refused(opened, changed, errInput)
	p.opens(opened, p.calendar)
}

// What changed since the sign-in is refused with its own word, and the other calendars open.
func TestKeptCalendarsThatChanged(t *testing.T) {
	p := newPerson(t)
	before := p.calendar
	p.calendar = p.rotated(before, nil)
	k := p.keep(nil, p.calendar)
	opened := p.restart(k)

	if c, err := opened.OpenCollection(p.tasks); c != nil || err != RefusedNewKey {
		t.Errorf("never kept: %v", err)
	}
	p.refused(p.restart(&Kept{Keys: k.Keys, Floor: p.keep(nil, p.tasks).Floor}), p.calendar, RefusedNewKey) // A key without a head.
	p.refused(opened, before, RefusedOlder)
	granted := p.calendar
	granted.Grants = [][]byte{{1}}
	p.refused(opened, granted, RefusedShared)
	granted.Chain = [][]byte{{1}}
	p.refused(opened, granted, RefusedShared)
	p.opens(opened, p.calendar)

	// Records that verify move the head even when the calendar stays closed: as it was before them
	// it doesn't open again, neither now, nor after another restart, nor kept by the next sign-in.
	for name, c := range map[string]struct {
		old, row CollectionSnapshot
		want     Refusal
	}{"new key": {p.calendar, p.rotated(p.calendar, nil), RefusedNewKey}, "shared": {before, p.shared(before), RefusedShared}} {
		k := p.keep(nil, c.old, p.tasks)
		opened := p.restart(k)
		p.opens(opened, c.old)
		if got, err := opened.OpenCollection(c.row); got != nil || err != c.want {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
		floor := must(opened.Floor())(t)
		if headOf(t, floor, "personal-alice") != lastOf(t, c.row.Chain).Hash() {
			t.Errorf("%s: the head didn't move", name)
		}
		p.refused(opened, c.old, RefusedOlder)
		p.refused(p.restart(&Kept{Keys: k.Keys, Floor: floor}), c.old, RefusedOlder)
		if next := p.keep(floor, c.old, p.tasks); !maps.Equal(next.LeftOut, map[string]Refusal{"personal-alice": RefusedOlder}) {
			t.Errorf("%s: left out %v", name, next.LeftOut)
		}
	}
	// Newer records with grants that don't verify prove nothing, so they move nothing.
	granted = p.rotated(p.calendar, nil)
	granted.Grants = [][]byte{{1}}
	p.refused(opened, granted, RefusedShared)
	p.opens(opened, p.calendar)

	// A first record that lists somebody else counts too, with no grant at all.
	r := lastOf(t, before.Chain)
	both := lastOf(t, loadFixture(t).Calendar.Chain)
	r.Fields = slices.Clone(r.Fields)
	for i := range r.Fields {
		if bytes.Equal(r.Fields[i], r.Field("holder list")) {
			r.Fields[i] = both.Field("holder list")
		}
	}
	r.Sigs = nil
	p.byIdentity(&r)
	held := before
	held.Chain = [][]byte{r.Encode()}
	fl := must(decodeFloor(k.Floor))(t)
	fl.calendars["personal-alice"] = r.Hash()
	opened = p.restart(&Kept{Keys: p.keep(nil, before).Keys, Floor: must(fl.encode())(t)})
	p.refused(opened, held, RefusedShared)
}

func TestKeptHeadMovesWhenTheCalendarOpens(t *testing.T) {
	p := newPerson(t)
	old := p.calendar
	was := p.keep(nil, old, p.tasks)
	p.calendar = p.rotated(old, nil)
	now := p.keep(was.Floor, p.calendar, p.tasks)
	// The keys of the new sign-in with the floor from before it.
	opened := p.restart(&Kept{Keys: now.Keys, Floor: was.Floor})
	p.opens(opened, p.calendar)
	floor := must(opened.Floor())(t)
	if headOf(t, floor, "personal-alice") != lastOf(t, p.calendar.Chain).Hash() || headOf(t, floor, "tasks-alice") != headOf(t, was.Floor, "tasks-alice") {
		t.Error("the floor isn't at the heads that were opened")
	}
	p.refused(p.restart(&Kept{Keys: now.Keys, Floor: floor}), old, RefusedOlder)
	p.refused(opened, old, RefusedOlder)
}

// Keep leaves out what it may not keep, names it, and keeps the rest.
func TestKeepLeavesOut(t *testing.T) {
	p := newPerson(t)
	old := p.calendar
	p.calendar = p.rotated(old, nil)
	first := p.keep(nil, p.calendar, p.tasks)
	if len(first.LeftOut) != 0 {
		t.Fatalf("left out %v", first.LeftOut)
	}
	head := headOf(t, first.Floor, "personal-alice")

	check := func(name string, k *Kept, want Refusal) {
		t.Helper()
		if !maps.Equal(k.LeftOut, map[string]Refusal{"personal-alice": want}) {
			t.Errorf("%s: left out %v", name, k.LeftOut)
		}
		if headOf(t, k.Floor, "personal-alice") != head {
			t.Errorf("%s: the head changed", name)
		}
		opened := p.restart(k)
		p.refused(opened, p.calendar, RefusedNewKey)
		p.opens(opened, p.tasks)
	}
	check("older", p.keep(first.Floor, old, p.tasks), RefusedOlder)
	a := p.unlock()
	c, tasks := must(a.OpenCollection(p.calendar))(t), must(a.OpenCollection(p.tasks))(t)
	c.granted = true
	check("granted", must(a.Keep([]*Collection{c, tasks}, first.Floor))(t), RefusedShared)
	c = must(a.OpenCollection(old))(t)
	c.granted = true
	check("granted and older", must(a.Keep([]*Collection{c, tasks}, first.Floor))(t), RefusedShared)

	// Shared and named in the floor or not, by the records alone.
	f := loadFixture(t)
	a = f.unlock(t)
	a.ForKeeping = true
	shared, own := must(a.OpenCollection(f.Calendar))(t), must(a.OpenCollection(f.Tasks))(t)
	for _, granted := range []bool{true, false} {
		shared.granted = granted
		k := must(a.Keep([]*Collection{shared, own}, nil))(t)
		if keys := must(decodeKeys(k.Keys))(t); !maps.Equal(k.LeftOut, map[string]Refusal{"personal-alice": RefusedShared}) || len(keys) != 1 || keys["tasks-alice"] == nil {
			t.Errorf("shared: left out %v, %d kept", k.LeftOut, len(keys))
		}
	}
	shared.granted = false
	shared.Owner = "bob"
	own.Owner = "bob"
	if k := must(a.Keep([]*Collection{own}, nil))(t); k.LeftOut["tasks-alice"] != RefusedShared {
		t.Error("kept somebody else's calendar")
	}
	if k, err := a.Keep([]*Collection{shared, shared}, nil); err == nil || k != nil {
		t.Error("kept the same calendar twice")
	}
}

// A calendar that was shared when it was seen can't be kept later as it was before, known to the
// floor until then or not.
func TestSharedCalendarCantComeBackAsItWas(t *testing.T) {
	p := newPerson(t)
	a := p.unlock()
	own, tasks := must(a.OpenCollection(p.calendar))(t), must(a.OpenCollection(p.tasks))(t)
	shared, row := *own, p.shared(p.calendar)
	grants, _, err := a.grants("alice", row, a.Directory)
	if err != nil {
		t.Fatal(err)
	}
	shared.Chain = must(a.VerifyCalendarChain("alice", row, a.Directory, grants))(t)
	for name, floor := range map[string][]byte{"known": p.keep(nil, p.calendar, p.tasks).Floor, "new": nil} {
		k := must(a.Keep([]*Collection{&shared, tasks}, floor))(t)
		if !maps.Equal(k.LeftOut, map[string]Refusal{"personal-alice": RefusedShared}) || headOf(t, k.Floor, "personal-alice") != shared.Chain.Heads[0] {
			t.Errorf("%s: left out %v, or the head didn't move", name, k.LeftOut)
		}
		opened := p.restart(k)
		p.opens(opened, p.tasks)
		k = p.keep(must(opened.Floor())(t), p.calendar, p.tasks)
		if !maps.Equal(k.LeftOut, map[string]Refusal{"personal-alice": RefusedOlder}) || headOf(t, k.Floor, "personal-alice") != shared.Chain.Heads[0] {
			t.Errorf("%s, then as it was: left out %v", name, k.LeftOut)
		}
		p.refused(p.restart(k), p.calendar, RefusedNewKey)
	}
	// Somebody else's calendar has no place in the floor.
	theirs := *own
	theirs.Owner = "bob"
	if k := must(p.unlock().Keep([]*Collection{&theirs, tasks}, nil))(t); len(must(decodeFloor(k.Floor))(t).calendars) != 1 || k.LeftOut["personal-alice"] != RefusedShared {
		t.Errorf("somebody else's: left out %v", k.LeftOut)
	}
}

// A calendar that wasn't there at one sign-in, or was left out, can't come back older at the next.
func TestLeftOutCalendarCantComeBackOlder(t *testing.T) {
	p := newPerson(t)
	old := p.calendar
	p.calendar = p.rotated(old, nil)
	first := p.keep(nil, p.calendar, p.tasks)
	a := p.unlock()
	granted := must(a.OpenCollection(p.calendar))(t)
	granted.granted = true
	for name, between := range map[string]*Kept{
		"not served": p.keep(first.Floor, p.tasks),
		"shared":     must(a.Keep([]*Collection{granted, must(a.OpenCollection(p.tasks))(t)}, first.Floor))(t),
		"older":      p.keep(first.Floor, old, p.tasks),
	} {
		// The floor also passes through a restart that opens only the other calendar.
		opened := p.restart(between)
		p.opens(opened, p.tasks)
		next := p.keep(must(opened.Floor())(t), old, p.tasks)
		if !maps.Equal(next.LeftOut, map[string]Refusal{"personal-alice": RefusedOlder}) {
			t.Errorf("%s, then older: left out %v", name, next.LeftOut)
		}
		again := p.restart(next)
		p.refused(again, old, RefusedNewKey)
		p.opens(again, p.tasks)
		if back := p.keep(next.Floor, p.calendar, p.tasks); len(back.LeftOut) != 0 {
			t.Errorf("%s: the calendar as it was seen doesn't come back: %v", name, back.LeftOut)
		}
	}
}

// The head also moves with a chain whose key doesn't open, at sign-in and after a restart.
func TestClosedCalendarCantComeBackOlder(t *testing.T) {
	p := newPerson(t)
	first := p.keep(nil, p.calendar, p.tasks)
	noWrap := p.rotated(p.calendar, nil)
	noWrap.WrapRecord, noWrap.WrappedSeed, noWrap.Older = nil, nil, nil
	sharedNoWrap := p.shared(p.calendar)
	sharedNoWrap.WrapRecord, sharedNoWrap.WrappedSeed, sharedNoWrap.Older = nil, nil, nil
	for name, closed := range map[string]CollectionSnapshot{"new key": noWrap, "shared": sharedNoWrap} {
		head := lastOf(t, closed.Chain).Hash()
		for from, floor := range map[string][]byte{"known": first.Floor, "new": nil} {
			a := p.unlock()
			tasks := must(a.OpenCollection(p.tasks))(t)
			if c, err := a.OpenCollection(closed); err == nil || c != nil {
				t.Fatalf("%s: opened without a wrap", name)
			}
			// Seen again as it was, in the same sign-in: open, but not kept.
			old := must(a.OpenCollection(p.calendar))(t)
			for what, k := range map[string]*Kept{
				"closed":         must(a.Keep([]*Collection{tasks}, floor))(t),
				"then as it was": must(a.Keep([]*Collection{old, tasks}, floor))(t),
			} {
				if headOf(t, k.Floor, "personal-alice") != head {
					t.Errorf("%s, %s, %s: the head didn't move", name, from, what)
				}
				if next := p.keep(k.Floor, p.calendar, p.tasks); !maps.Equal(next.LeftOut, map[string]Refusal{"personal-alice": RefusedOlder}) {
					t.Errorf("%s, %s, %s: left out %v at the next sign-in", name, from, what, next.LeftOut)
				}
			}
		}
		// After a restart without a key for it, with a head in the floor or none.
		only := p.keep(nil, p.tasks)
		for from, floor := range map[string][]byte{"known": first.Floor, "new": only.Floor} {
			opened := p.restart(&Kept{Keys: only.Keys, Floor: floor})
			if c, err := opened.OpenCollection(closed); c != nil || err != RefusedNewKey {
				t.Errorf("%s, %s, after a restart: %v", name, from, err)
			}
			p.refused(opened, p.calendar, RefusedNewKey)
			if headOf(t, must(opened.Floor())(t), "personal-alice") != head {
				t.Errorf("%s, %s, after a restart: the head didn't move", name, from)
			}
		}
	}
	// One that doesn't verify moves nothing.
	broken := noWrap
	broken.Chain = broken.Chain[1:]
	a := p.unlock()
	if _, err := a.OpenCollection(broken); err == nil {
		t.Fatal("opened broken records")
	}
	if k := must(a.Keep(nil, first.Floor))(t); headOf(t, k.Floor, "personal-alice") != headOf(t, first.Floor, "personal-alice") {
		t.Error("the head moved with broken records")
	}
	// Somebody else's calendar has no place in the floor.
	theirs := *must(a.OpenCollection(p.tasks))(t).Chain
	theirs.ID, theirs.Owner = "theirs", "bob"
	a.saw(&theirs)
	if calendars := must(decodeFloor(must(a.Keep(nil, nil))(t).Floor))(t).calendars; len(calendars) != 1 {
		t.Errorf("%d heads", len(calendars))
	}
}

// The order of openings in one sign-in doesn't matter, and of two branches the first one seen counts.
func TestSeenHeadsOnlyMoveForward(t *testing.T) {
	p := newPerson(t)
	newer, other := p.rotated(p.calendar, nil), p.rotated(p.calendar, nil)
	closed := newer
	closed.WrapRecord, closed.WrappedSeed, closed.Older = nil, nil, nil
	head := lastOf(t, newer.Chain).Hash()
	if head == lastOf(t, other.Chain).Hash() {
		t.Fatal("the branches are the same")
	}
	for name, then := range map[string]CollectionSnapshot{"older first": closed, "another branch": other} {
		a := p.unlock()
		first := p.calendar
		if name == "another branch" {
			first = newer
		}
		open := must(a.OpenCollection(first))(t)
		if c, err := a.OpenCollection(then); (err == nil) != (name == "another branch") {
			t.Fatalf("%s: %v", name, err)
		} else if err == nil {
			open = c
		}
		var floor []byte
		for range 2 { // Keeping again changes nothing.
			k := must(a.Keep([]*Collection{open}, floor))(t)
			if !maps.Equal(k.LeftOut, map[string]Refusal{"personal-alice": RefusedOlder}) || headOf(t, k.Floor, "personal-alice") != head {
				t.Errorf("%s: left out %v, or the wrong head", name, k.LeftOut)
			}
			if floor != nil && !bytes.Equal(floor, k.Floor) {
				t.Errorf("%s: the floor changed", name)
			}
			floor = k.Floor
		}
	}
}

// A client that doesn't keep keys remembers no heads, so it can't make records that miss some.
func TestKeepNeedsForKeeping(t *testing.T) {
	p := newPerson(t)
	a := p.unlock()
	a.ForKeeping = false
	c := must(a.OpenCollection(p.calendar))(t)
	if len(a.seen) != 0 {
		t.Error("remembered a head")
	}
	if k, err := a.Keep([]*Collection{c}, nil); err == nil || k != nil {
		t.Error("kept keys")
	}
}

// After a restart a calendar somebody else owns doesn't open and has no place in the floor either.
func TestKeptAccountIgnoresOthersCalendars(t *testing.T) {
	p := newPerson(t)
	bob := enroll(t, must(hybridsig.Generate())(t), "org-a", "bob")
	theirs := bob.calendar
	theirs.Contacts = map[string]ContactChains{"bob": {bob.account.Bundles, bob.account.Devices}}
	if must(bob.unlock().OpenCollection(bob.calendar))(t).Owner != "bob" {
		t.Fatal("not bob's calendar")
	}
	k := p.keep(nil, p.tasks)
	opened := p.restart(k)
	for name, row := range map[string]CollectionSnapshot{"served alone": bob.calendar, "with their records": theirs} {
		if c, err := opened.OpenCollection(row); c != nil || err != RefusedNewKey {
			t.Errorf("%s: %v", name, err)
		}
		if !bytes.Equal(must(opened.Floor())(t), k.Floor) {
			t.Errorf("%s: the floor changed", name)
		}
	}
}

// The same for a calendar that its owner really shares with this account, with its grants or without.
func TestKeptAccountIgnoresCalendarsSharedWithIt(t *testing.T) {
	alice := newPerson(t)
	bob := enroll(t, must(hybridsig.Generate())(t), "org-a", "bob")
	shared := alice.shared(alice.calendar)
	shared.Contacts = map[string]ContactChains{"alice": {alice.account.Bundles, alice.account.Devices}}
	// The share is real: its owner's own view verifies it.
	a := alice.unlock()
	grants, _, err := a.grants("alice", shared, a.Directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.VerifyCalendarChain("alice", shared, a.Directory, grants); err != nil {
		t.Fatal(err)
	}
	without := shared
	without.Grants = nil
	k := bob.keep(nil, bob.tasks)
	opened := bob.restart(k)
	for name, row := range map[string]CollectionSnapshot{"with its grants": shared, "without them": without} {
		if c, err := opened.OpenCollection(row); c != nil || err != RefusedNewKey {
			t.Errorf("%s: %v", name, err)
		}
		if !bytes.Equal(must(opened.Floor())(t), k.Floor) {
			t.Errorf("%s: the floor changed", name)
		}
	}
}

// What was doubted at sign-in stays so, and so does what the chains say. A missing wrap counts while it is missing.
func TestKeptDoubt(t *testing.T) {
	p := newPerson(t)
	created := lastOf(t, p.calendar.Chain).Hash()
	tablet := p.tablet()
	before := p.entry(p.calendar)
	p.calendar = p.rotated(p.calendar, tablet)
	k := p.keep(nil, p.calendar)
	doubted := func(k *Kept, row CollectionSnapshot) map[uint64]bool {
		t.Helper()
		d := p.opens(p.restart(k), row).doubted
		return map[uint64]bool{1: d[1], 2: d[2]}
	}
	want := func(name string, got map[uint64]bool, one, two bool) {
		t.Helper()
		if got[1] != one || got[2] != two {
			t.Errorf("%s: doubted %v", name, got)
		}
	}
	want("as signed in", doubted(k, p.calendar), false, false)

	keys := must(decodeKeys(bytes.Clone(k.Keys)))(t)
	keys["personal-alice"][1] = keptKey{keys["personal-alice"][1].seed, true}
	stored := &Kept{Keys: must(keys.encode())(t), Floor: k.Floor}
	want("doubted at sign-in", doubted(stored, p.calendar), true, false)

	// A version nobody's wrap vouches for now, or one with a wrap that doesn't belong to it.
	row := p.calendar
	row.Older = nil
	want("no wrap", doubted(k, row), true, false)
	row.Older = []WrapSnapshot{{p.calendar.Older[0].WrapRecord, p.calendar.WrappedSeed}, {}}
	want("another wrap", doubted(k, row), true, false)

	// One account over several answers: only a wrap that verifies brings the trust back, and never
	// over the sign-in's doubt.
	for _, c := range []struct {
		name   string
		k      *Kept
		stored bool
	}{{"trusted", k, false}, {"doubted", stored, true}} {
		account := p.restart(c.k)
		for i, older := range [][]WrapSnapshot{nil, p.calendar.Older, row.Older, p.calendar.Older} {
			next := p.calendar
			next.Older = older
			if got := p.opens(account, next).doubted[1]; got != (c.stored || i%2 == 0) {
				t.Errorf("%s at sign-in, answer %d: doubted %v", c.name, i, got)
			}
		}
	}

	// A version without a key, whose wrap isn't served either: what is under it stays closed.
	keys = must(decodeKeys(bytes.Clone(k.Keys)))(t)
	delete(keys["personal-alice"], 1)
	row.Older = nil
	if _, err := p.opens(p.restart(&Kept{Keys: must(keys.encode())(t), Floor: k.Floor}), row).ReadItem(before); !errors.Is(err, contentkey.ErrOpen) {
		t.Errorf("an entry without its key: %v", err)
	}

	p.loseTablet(created)
	want("made by a tablet revoked since", doubted(k, p.calendar), false, true)
	at := p.keep(k.Floor, p.calendar)
	if !must(decodeKeys(at.Keys))(t)["personal-alice"][2].doubted {
		t.Error("Keep dropped the doubt")
	}
	// A doubted version is known as one without a key of it, so its entries never read as the owner's.
	p.calendar = p.rotated(p.calendar, nil)
	keys = must(decodeKeys(p.keep(at.Floor, p.calendar).Keys))(t)
	delete(keys["personal-alice"], 2)
	want("doubted without a key", doubted(&Kept{Keys: must(keys.encode())(t), Floor: at.Floor}, p.calendar), false, true)
}

func TestKeptRecordsAreStrict(t *testing.T) {
	p := newPerson(t)
	k := p.keep(nil, p.calendar, p.tasks)
	served := toJSON(t, p.account)
	open := func(served, floor, keys []byte) error {
		a, err := OpenKept(served, floor, keys)
		if (a == nil) != (err != nil) {
			t.Fatal("neither an account nor an error")
		}
		return err
	}
	if err := open(served, k.Floor, k.Keys); err != nil {
		t.Fatal("control:", err)
	}
	for n := range len(k.Floor) {
		// Cut between two calendars it would read as a shorter floor: that is what sealing it is for.
		if f, err := decodeFloor(k.Floor[:n]); err == nil && len(f.calendars) == 2 {
			t.Fatalf("a floor cut at %d reads", n)
		}
	}
	for n := range len(k.Keys) {
		if keys, err := decodeKeys(k.Keys[:n]); err == nil && len(keys) == 2 {
			t.Fatalf("keys cut at %d read", n)
		}
	}
	field := func(parts ...string) (b []byte) {
		for _, s := range parts {
			b = appendField(b, []byte(s))
		}
		return b
	}
	n := func(v uint64) string { return string(appendNumber(nil, v)[4:]) }
	hash, seed := strings.Repeat("h", 32), strings.Repeat("s", 32)
	head := []string{floorFormat, "org-a", "alice", hash, hash, hash, hash}
	for name, b := range map[string][]byte{
		"empty": nil, "keys": k.Keys, "another format": bytes.Replace(k.Floor, []byte("floor v1"), []byte("floor v2"), 1),
		"one byte more":   append(bytes.Clone(k.Floor), 0),
		"no organisation": field(floorFormat, "", "alice", hash, hash, hash, hash),
		"no account":      field(floorFormat, "org-a", "", hash, hash, hash, hash),
		"short hash":      field(floorFormat, "org-a", "alice", hash, hash, hash, hash[1:]),
		"wrong order":     field(append(slices.Clone(head), "b", hash, "a", hash)...),
		"twice":           field(append(slices.Clone(head), "a", hash, "a", hash)...),
		"no calendar ID":  field(append(slices.Clone(head), "", hash)...),
		"a head missing":  field(append(slices.Clone(head), "a")...),
	} {
		if err := open(served, b, k.Keys); err != errInput {
			t.Errorf("floor, %s: %v", name, err)
		}
	}
	for name, b := range map[string][]byte{
		"empty": nil, "floor": k.Floor, "another format": bytes.Replace(k.Keys, []byte("keys v1"), []byte("keys v2"), 1),
		"one byte more":       append(bytes.Clone(k.Keys), 0),
		"no versions":         field(keysFormat, "a", n(0)),
		"too many versions":   field(keysFormat, "a", n(1<<63), n(1), seed, n(0)),
		"version 0":           field(keysFormat, "a", n(1), n(0), seed, n(0)),
		"a version too large": field(keysFormat, "a", n(1), n(1<<32), seed, n(0)),
		"a version twice":     field(keysFormat, "a", n(2), n(1), seed, n(0), n(1), seed, n(0)),
		"short seed":          field(keysFormat, "a", n(1), n(1), seed[1:], n(0)),
		"neither yes nor no":  field(keysFormat, "a", n(1), n(1), seed, n(2)),
		"a calendar twice":    field(keysFormat, "a", n(1), n(1), seed, n(0), "a", n(1), n(1), seed, n(0)),
	} {
		if err := open(served, k.Floor, b); err != errInput {
			t.Errorf("keys, %s: %v", name, err)
		}
	}
	if err := open([]byte("{"), k.Floor, k.Keys); err == nil {
		t.Error("opened without records")
	}
	// A floor too long to read again isn't written.
	tasks := must(decodeFloor(p.keep(nil, p.tasks).Floor))(t)
	size := len(must(tasks.encode())(t))
	tasks.calendars[strings.Repeat("x", MaxAccountInput-size-40)] = [32]byte{}
	full := must(tasks.encode())(t)
	if len(full) != MaxAccountInput {
		t.Fatalf("the floor is %d bytes", len(full))
	}
	a := p.unlock()
	if _, err := a.Keep([]*Collection{must(a.OpenCollection(p.tasks))(t)}, full); err != nil {
		t.Error("a floor at the limit:", err)
	}
	if out, err := a.Keep([]*Collection{must(a.OpenCollection(p.calendar))(t)}, full); err == nil || out != nil {
		t.Error("kept with a floor over the limit")
	}
	huge := keptKeys{strings.Repeat("x", MaxAccountInput): {1: {make([]byte, 32), false}}}
	if out, err := huge.encode(); err == nil || out != nil {
		t.Error("wrote keys over the limit")
	}
}

func TestKeptWipe(t *testing.T) {
	p := newPerson(t)
	k := p.keep(nil, p.calendar)
	keys := bytes.Clone(k.Keys)
	a := must(OpenKept(toJSON(t, p.account), k.Floor, keys))(t)
	if !bytes.Equal(keys, k.Keys) {
		t.Fatal("OpenKept changed its caller's keys")
	}
	raw := a.raw
	c := p.opens(a, p.calendar)
	a.Wipe()
	if !bytes.Equal(raw, make([]byte, len(raw))) {
		t.Error("wipe kept a key")
	}
	if name, err := c.Name(); err != nil || name != "Calendar" {
		t.Errorf("an open calendar lost its key: %q %v", name, err)
	}
	if _, err := a.OpenCollection(p.calendar); err == nil {
		t.Error("opened after a wipe")
	}
	if _, err := a.Floor(); err == nil {
		t.Error("a floor after a wipe")
	}
	a.Wipe()
	u := p.unlock()
	u.Wipe()
	if _, err := u.Keep(nil, nil); err == nil {
		t.Error("a wiped account kept something")
	}
	if u.Follows(k.Floor) == nil {
		t.Error("a wiped account follows")
	}
}
