package contentkey

import (
	"crypto/sha256"
	"slices"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// Org fixtures: accounts with their own bundle and device chains, so authorization chains can
// be signed by several people's devices.

func nameKey(t testing.TB, name string) *hybridsig.PrivateKey {
	t.Helper()
	a, b := sha256.Sum256([]byte("m"+name)), sha256.Sum256([]byte("e"+name))
	k, err := hybridsig.FromSeeds(a[:], b[:])
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// person is an enrolled account: one bundle, and a device chain adding devs in order, the
// first by the identity key and the rest by the first device.
type person struct {
	acct    string
	bundle  Record
	devRecs []Record
	acc     *Account
}

func (p *person) bh() []byte { h := p.bundle.Hash(); return h[:] }

func newPerson(t testing.TB, acct string, devs ...string) *person {
	t.Helper()
	id := nameKey(t, acct+"/id")
	b := mustRecord(t, TypeBundle, tOrg, s(acct), s(acct+"@example.com"), u(1), prev(), u(1), id.Public().Bytes(),
		u(1), kemPub(t, 0x41), u(1), kemPub(t, 0x51), nil, nil, cutoffs())
	p := &person{acct: acct, bundle: signed(t, b, idRef(acct, 1), id)}
	for i, d := range devs {
		var parents [][32]byte
		if i > 0 {
			parents = [][32]byte{p.devRecs[i-1].Hash()}
		}
		r := mustRecord(t, TypeDevice, tOrg, s(acct), u(uint64(i+1)), prev(parents...), s("add"), s(d), kemPub(t, 0x60),
			nameKey(t, acct+"/"+d).Public().Bytes(), s("android"), cutoffs(), mustList())
		if i == 0 {
			r = signed(t, r, idRef(acct, 1), id)
		} else {
			r = signed(t, r, devRef(acct, devs[0]), nameKey(t, acct+"/"+devs[0]))
		}
		p.devRecs = append(p.devRecs, r)
	}
	p.reverify(t)
	return p
}

func (p *person) heads() [][32]byte { return p.acc.Devices.Heads }

func (p *person) reverify(t testing.TB) {
	t.Helper()
	bc := VerifyBundles(tOrg, p.acct, []Record{p.bundle})
	dc := VerifyDeviceChain(tOrg, p.acct, bc.Identities, p.devRecs)
	if len(dc.Refused) != 0 {
		t.Fatalf("%s's device chain: %v", p.acct, dc.Refused)
	}
	p.acc = &Account{Bundles: bc, Devices: dc}
}

// revoke appends dev's revoke, signed by its first device (or by the identity key when the
// first device is the one revoked), naming cs.
func (p *person) revoke(t testing.TB, dev string, cs ...Cutoff) {
	t.Helper()
	seq := uint64(len(p.devRecs) + 1)
	r := mustRecord(t, TypeDevice, tOrg, s(p.acct), u(seq), prev(p.heads()...), s("revoke"), s(dev), nil, nil, nil,
		cutoffs(cs...), mustList())
	first := string(p.devRecs[0].Field("device ID"))
	signer := first
	if dev == first {
		signer = string(p.devRecs[1].Field("device ID"))
	}
	p.devRecs = append(p.devRecs, signed(t, r, devRef(p.acct, signer), nameKey(t, p.acct+"/"+signer)))
	p.reverify(t)
}

func directory(ps ...*person) Directory {
	d := Directory{}
	for _, p := range ps {
		d[p.acct] = p.acc
	}
	return d
}

// sign signs r with person p's device dev.
func (p *person) sign(t testing.TB, r Record, dev string) Record {
	t.Helper()
	return signed(t, r, devRef(p.acct, dev), nameKey(t, p.acct+"/"+dev))
}

func strList(xs ...string) []byte {
	var el [][]byte
	for _, x := range xs {
		el = append(el, s(x))
	}
	return mustList(el...)
}

// rootSpec is one org-root record.
type rootSpec struct {
	seq     uint64
	parents [][32]byte
	action  string
	admin   *person
	domains []string
	policy  string
	cutoffs []Cutoff
	state   []*person // re-anchor: admins kept
}

func makeRoot(t testing.TB, signer *person, dev string, r rootSpec) Record {
	t.Helper()
	var acct, bh []byte
	if r.admin != nil {
		acct = s(r.admin.acct)
		if r.action != "remove-admin" {
			bh = r.admin.bh()
		}
	}
	var st [][]byte
	for _, a := range r.state {
		st = append(st, bindB(s(a.acct), a.bh()))
	}
	rec := mustRecord(t, TypeOrgRoot, tOrg, u(r.seq), prev(r.parents...), s(r.action), acct, bh, strList(r.domains...),
		s(r.policy), cutoffs(r.cutoffs...), mustList(st...))
	return signer.sign(t, rec, dev)
}

func cutAt(kind, id string, h [32]byte) Cutoff { return Cutoff{ChainID(kind, id), h, true} }

// rosterSpec is one roster record of group "G".
type rosterSpec struct {
	seq      uint64
	parents  [][32]byte
	action   string
	member   *person
	compared string
	cutoffs  []Cutoff
	state    []*person // re-anchor: members kept (compared "no")
}

func makeRoster(t testing.TB, signer *person, dev string, r rosterSpec) Record {
	t.Helper()
	var acct, bh, cmp []byte
	if r.member != nil {
		acct = s(r.member.acct)
		if r.action == "add" {
			bh, cmp = r.member.bh(), s("no")
			if r.compared != "" {
				cmp = s(r.compared)
			}
		}
	}
	var st [][]byte
	for _, m := range r.state {
		st = append(st, bindB(s(m.acct), m.bh(), s("no")))
	}
	rec := mustRecord(t, TypeRoster, tOrg, s("G"), u(r.seq), prev(r.parents...), s(r.action), acct, bh, cmp,
		cutoffs(r.cutoffs...), mustList(st...))
	return signer.sign(t, rec, dev)
}

func members(t *testing.T, c *AuthChain) []string {
	t.Helper()
	st, ok := c.State()
	if !ok {
		t.Fatalf("roster forked: %d heads", len(c.Heads))
	}
	var out []string
	for m := range st {
		out = append(out, m)
	}
	slices.Sort(out)
	return out
}

// grantSpec is one grant record of calendar "C".
type grantSpec struct {
	seq     uint64
	parents [][32]byte
	action  string
	account *person // an account target
	group   string  // or a group target
	role    string
	rh      [32]byte // the group's roster head
	cutoffs []Cutoff
	state   [][]byte // re-anchor: bind(kind, ID, role, roster head)
}

func makeGrant(t testing.TB, signer *person, dev string, gs grantSpec) Record {
	t.Helper()
	var kind, id, role, rh []byte
	switch {
	case gs.account != nil:
		kind, id = s("account"), s(gs.account.acct)
	case gs.group != "":
		kind, id = s("group"), s(gs.group)
		if gs.action == "grant" {
			rh = gs.rh[:]
		}
	}
	if gs.action == "grant" {
		role = s(gs.role)
	}
	rec := mustRecord(t, TypeGrant, tOrg, s("C"), u(gs.seq), prev(gs.parents...), s(gs.action), kind, id, role, rh,
		cutoffs(gs.cutoffs...), mustList(gs.state...))
	return signer.sign(t, rec, dev)
}

func grantTuple(kind, id, role string, rh []byte) []byte { return bindB(s(kind), s(id), s(role), rh) }

// chainSpec is one key-version record of calendar "C" or group "G".
type chainSpec struct {
	scope   string // "calendar" (default) or "group"
	seq     uint64
	version uint64
	parents [][32]byte
	reason  string
	key     byte
	holders []*person
	pending []*person
	wraps   [][32]byte
	wrapAt  uint64    // the version the wrap entries name, when not the record's own
	head    *[32]byte // the grant or roster head named
}

func makeChain(t testing.TB, signer *person, dev string, c chainSpec) Record {
	t.Helper()
	scope, id := "calendar", "C"
	if c.scope == "group" {
		scope, id = "group", "G"
	}
	var hs, ws [][]byte
	for _, h := range c.holders {
		hs = append(hs, bindB(s("account"), s(h.acct), h.bh(), s("no")))
	}
	for _, h := range c.pending {
		hs = append(hs, bindB(s("account"), s(h.acct), nil, s("yes")))
	}
	wv := c.version
	if c.wrapAt != 0 {
		wv = c.wrapAt
	}
	for i, w := range c.wraps {
		ws = append(ws, bindB(u(wv), s("account"), s(c.holders[i%len(c.holders)].acct), w[:]))
	}
	var gh, rh []byte
	if c.head != nil {
		if scope == "group" {
			rh = c.head[:]
		} else {
			gh = c.head[:]
		}
	}
	r := mustRecord(t, TypeChain, tOrg, s(scope), s(id), u(c.seq), u(c.version), prev(c.parents...), s(c.reason),
		kemPub(t, 0x70+c.key), mustList(hs...), mustList(ws...), gh, rh)
	if dev == "" {
		return signed(t, r, idRef(signer.acct, 1), nameKey(t, signer.acct+"/id"))
	}
	return signer.sign(t, r, dev)
}

func hp(r Record) *[32]byte { h := r.Hash(); return &h }
