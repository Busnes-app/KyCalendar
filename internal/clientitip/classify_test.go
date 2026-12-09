package clientitip

import (
	"errors"
	"slices"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// P5 (bold): an address in the org's signed domain list, or in a signed roster, is never sent as
// external mail, whatever the server reports.
func TestOrgAddressNeverExternal(t *testing.T) {
	alice := enroll(t, "alice", "alice@acme.example", tOrg, false)
	// The server serves a bundle naming another org for an org-domain address, and lists a
	// roster member on gmail.com.
	evil := enroll(t, "carol", "carol@acme.example", "org_evil", false)
	dave := enroll(t, "dave", "dave@gmail.com", tOrg, false)
	o := newOrg(t, alice, evil, dave)
	o.setDomains(t, "acme.example")
	sn, err := contentkey.IdentitySafetyNumber(tOrg, "dave", dave.dev.IdentityVer, dave.dev.IdentitySign.Public().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	db, _ := dave.acct.Bundles.Head()
	r1, err := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: o.admin.dev, GroupID: "G", Root: o.root, Dir: o.dir,
		MemberAccount: "dave", MemberBundle: db, Compared: true, ComparedSafetyNumber: &sn})
	if err != nil {
		t.Fatal(err)
	}
	roster := contentkey.VerifyRoster(tOrg, "G", o.dir, o.root, []contentkey.Record{r1})
	e := o.env(alice, pins(t, alice, nil))
	e.KyPost = newTestKyPost(t, tCell, tNow).pins
	e.Rosters = map[string]*contentkey.AuthChain{"G": roster}

	for addr, want := range map[string]Class{
		"carol@acme.example":  Unenrolled, // org domain, server-made bundle for another org: skeleton-only
		"nobody@acme.example": Unenrolled, // org domain, no bundle at all
		"NoBody@ACME.example": Unenrolled,
		"dave@gmail.com":      Internal, // signed roster member
		"stranger@gmail.com":  External,
		"x@acme.example.evil": External,
		"y@sub.acme.example":  External, // only listed domains are the org's
	} {
		if got := e.Classify("mailto:" + addr).Class; got != want {
			t.Errorf("%s: class %d, want %d", addr, got, want)
		}
	}
	// Planning an invitation: no org-domain or roster address becomes KyPost mail.
	obj := event("alice@acme.example", "uid-1", 0, "agenda", "carol@acme.example", "dave@gmail.com", "stranger@gmail.com")
	p := mustPlan(t, e, Edit{New: obj})
	if m := only(t, p, "carol@acme.example"); m.Kind != KindSkeletonOnly || m.Sealed != nil {
		t.Fatalf("org-domain address: kind %d", m.Kind)
	}
	if m := only(t, p, "dave@gmail.com"); m.Kind != KindEnvelope {
		t.Fatalf("roster member: kind %d", m.Kind)
	}
	if m := only(t, p, "stranger@gmail.com"); m.Kind != KindKyPost || m.Notice != "Details go to gmail.com by ordinary email." {
		t.Fatalf("outside address: kind %d, notice %q", m.Kind, m.Notice)
	}
	noMarker(t, p.Messages...)
	if !slices.Equal(p.NotSetUp, []string{"mailto:carol@acme.example"}) {
		t.Fatalf("not set up: %v", p.NotSetUp)
	}

	// dave signs a later bundle naming an outside address: the roster admitted his earlier
	// bundle, so the membership doesn't carry to pat's address, which stays outside mail.
	orig := dave.res.Bundle
	fs := slices.Clone(orig.Fields)
	fs[1], fs[2] = []byte("pat@partner.example"), []byte(itoa(orig.FieldInt("bundle version")+1))
	if fs[3], err = contentkey.EncodeHashes(orig.Hash()); err != nil {
		t.Fatal(err)
	}
	later, err := contentkey.NewRecord(contentkey.TypeBundle, tOrg, fs...)
	if err != nil {
		t.Fatal(err)
	}
	if err := later.Sign(contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: "dave", Version: itoa(dave.dev.IdentityVer)}, dave.dev.IdentitySign); err != nil {
		t.Fatal(err)
	}
	savedDave := *dave.acct
	o.dir["dave"] = &contentkey.Account{Bundles: contentkey.VerifyBundles(tOrg, "dave", []contentkey.Record{orig, later}),
		Devices: dave.acct.Devices}
	if h, _ := o.dir["dave"].Bundles.Head(); string(h.Field("email")) != "pat@partner.example" {
		t.Fatalf("dave's later bundle not accepted: %v", o.dir["dave"].Bundles.Refused)
	}
	if c := e.Classify("mailto:pat@partner.example").Class; c != External {
		t.Fatalf("an address a roster member's later bundle names: class %d", c)
	}
	p = mustPlan(t, e, Edit{New: event("alice@acme.example", "uid-3", 0, "agenda", "pat@partner.example")})
	if m := only(t, p, "pat@partner.example"); m.Kind != KindKyPost {
		t.Fatalf("pat: kind %d", m.Kind)
	}
	o.dir["dave"] = &savedDave

	// The server serves a second bundle claiming the roster member's address: the client can't
	// tell which is meant, and sends nothing, never mail. An outside address two bundles claim,
	// neither the org's, is still outside mail.
	o.dir["dave2"] = enroll(t, "dave2", "dave@gmail.com", "org_evil", false).acct
	o.dir["s1"] = enroll(t, "s1", "stranger@gmail.com", "org_x", false).acct
	o.dir["s2"] = enroll(t, "s2", "stranger@gmail.com", "org_y", false).acct
	if c := e.Classify("mailto:dave@gmail.com").Class; c != Refused {
		t.Fatalf("roster member's address claimed twice: class %d", c)
	}
	o.dir["carol2"] = enroll(t, "carol2", "carol@acme.example", "org_evil", false).acct
	if c := e.Classify("mailto:carol@acme.example").Class; c != Refused {
		t.Fatalf("org-domain address claimed twice: class %d", c)
	}
	if c := e.Classify("mailto:stranger@gmail.com").Class; c != External {
		t.Fatalf("outside address claimed twice: class %d", c)
	}
	p = mustPlan(t, e, Edit{New: event("alice@acme.example", "uid-2", 0, "agenda", "dave@gmail.com")})
	if len(p.Messages) != 0 || !slices.Equal(p.Refused, []string{"mailto:dave@gmail.com"}) {
		t.Fatalf("roster member claimed twice: %d messages, refused %v", len(p.Messages), p.Refused)
	}
}

// P5 (bold): an @krotrimail.com address whose pinned bundle names this org is internal; before
// any `domains` record, an address on the sender's own non-shared domain gets the skeleton-only
// path; a `domains` record that drops a domain alerts every member. And (bold): an
// outside-domain address whose bundle names this org is external once the org has a `domains`
// record, and a platform-domain one stays internal.
func TestPlatformAndOutsideDomains(t *testing.T) {
	alice := enroll(t, "alice", "alice@acme.example", tOrg, false)
	kim := enroll(t, "kim", "kim@krotrimail.com", tOrg, false)
	other := enroll(t, "lee", "lee@krotrimail.com", "org_other", false)
	x := enroll(t, "x", "x@gmail.com", tOrg, false) // a bundle for an outside address naming this org
	o := newOrg(t, alice, kim, other, x)
	e := o.env(alice, pins(t, alice, []*person{kim, x}))
	e.KyPost = newTestKyPost(t, tCell, tNow).pins

	// No domains record yet.
	for addr, want := range map[string]Class{
		"kim@krotrimail.com": Internal,   // platform domain, bundle names this org
		"lee@krotrimail.com": External,   // another org's account
		"ann@krotrimail.com": External,   // never classified by domain
		"bob@acme.example":   Unenrolled, // the sender's own domain, before any domains record
		"x@gmail.com":        Internal,   // its bundle names this org, and there is no domains record
	} {
		if got := e.Classify("mailto:" + addr).Class; got != want {
			t.Errorf("before domains, %s: class %d, want %d", addr, got, want)
		}
	}
	// The server leaves a pinned colleague's bundle out, or serves a lone bundle naming another
	// org for the address: the pin store still knows the address, so it is never mail.
	for _, p := range []*person{kim, x} {
		saved := o.dir[p.id]
		for name, swap := range map[string]func(){
			"left out":                func() { delete(o.dir, p.id) },
			"replaced":                func() { delete(o.dir, p.id); o.dir["sub"] = enroll(t, "sub", p.email, "org_evil", false).acct },
			"an impostor in this org": func() { delete(o.dir, p.id); o.dir["sub"] = enroll(t, "sub", p.email, tOrg, false).acct },
			"contradicted":            func() { o.dir[p.id] = enroll(t, p.id, p.email, "org_evil", false).acct },
		} {
			swap()
			if c := e.Classify("mailto:" + p.email).Class; c != Refused {
				t.Errorf("%s, bundle %s: class %d", p.email, name, c)
			}
			pl := mustPlan(t, e, Edit{New: event("alice@acme.example", "uid-p", 0, "agenda", p.email)})
			if len(pl.Messages) != 0 {
				t.Errorf("%s, bundle %s: %d messages", p.email, name, len(pl.Messages))
			}
			delete(o.dir, "sub")
			o.dir[p.id] = saved
		}
	}
	o.setDomains(t, "acme.example", "acme-labs.example")
	e.Root = o.root
	for addr, want := range map[string]Class{
		"kim@krotrimail.com":  Internal, // platform domain stays internal
		"x@gmail.com":         External, // an outside domain once the org lists its domains
		"bob@acme.example":    Unenrolled,
		"z@acme-labs.example": Unenrolled,
	} {
		if got := e.Classify("mailto:" + addr).Class; got != want {
			t.Errorf("after domains, %s: class %d, want %d", addr, got, want)
		}
	}
	// A second bundle claiming a platform-domain colleague's or a pinned contact's address: never
	// mail, whatever else the server serves.
	o.dir["kim2"] = enroll(t, "kim2", "kim@krotrimail.com", "org_evil", false).acct
	o.dir["x2"] = enroll(t, "x2", "x@gmail.com", "org_evil", false).acct
	for _, addr := range []string{"kim@krotrimail.com", "x@gmail.com"} {
		if c := e.Classify("mailto:" + addr).Class; c != Refused {
			t.Errorf("%s claimed twice: class %d", addr, c)
		}
		p := mustPlan(t, e, Edit{New: event("alice@acme.example", "uid-k", 0, "agenda", addr)})
		if len(p.Messages) != 0 {
			t.Errorf("%s claimed twice: %d messages", addr, len(p.Messages))
		}
	}
	delete(o.dir, "kim2")
	delete(o.dir, "x2")
	before := e.Domains()
	o.setDomains(t, "acme.example")
	if got := DroppedDomains(before, o.root.Domains()); !slices.Equal(got, []string{"acme-labs.example"}) {
		t.Fatalf("dropped domains alert: %v", got)
	}
	if got := DroppedDomains([]string{"ACME.example."}, []string{"acme.example"}); got != nil {
		t.Fatalf("a case difference raised a dropped-domain alert: %v", got)
	}
	if got := DroppedDomains([]string{"acme.example"}, []string{"ACME.example."}); got != nil {
		t.Fatalf("a case difference raised a dropped-domain alert: %v", got)
	}

	// Letter case never turns a colleague into outside mail: the list is signed lower case, and
	// addresses and platform domains are compared in the same form.
	o.setDomains(t, "ACME.example.")
	e.Root = o.root
	e.PlatformDomains = []string{"KrotriMail.com"}
	if got := o.root.Domains(); !slices.Equal(got, []string{"acme.example"}) {
		t.Fatalf("signed domains %v", got)
	}
	for addr, want := range map[string]Class{"bob@acme.example": Unenrolled, "Bob@ACME.Example": Unenrolled, "bob@acme.example.": Unenrolled,
		"kim@krotrimail.com": Internal} {
		if got := e.Classify("mailto:" + addr).Class; got != want {
			t.Errorf("mixed case, %s: class %d, want %d", addr, got, want)
		}
	}
	if _, err := contentkey.PlanOrgRootDomains(o.admin.dev, o.root, []string{"a.example", "A.example"}); err == nil {
		t.Fatal("one domain in two cases was signed twice")
	}
}

// A key-change block refuses: the recipient gets no content and no mail (EE23, Launch trust).
func TestBlockedRecipientGetsNothing(t *testing.T) {
	alice := enroll(t, "alice", "alice@acme.example", tOrg, false)
	bob := enroll(t, "bob", "bob@acme.example", tOrg, false)
	o := newOrg(t, alice, bob)
	o.setDomains(t, "acme.example")
	// Alice pinned another identity key for bob: the served bundle is a key change.
	impostor := enroll(t, "bob", "bob@acme.example", tOrg, false)
	ps := pins(t, alice, []*person{impostor})
	e := o.env(alice, ps)
	if c := e.Classify("mailto:bob@acme.example"); c.Class != Refused {
		t.Fatalf("blocked contact: class %d", c.Class)
	}
	p := mustPlan(t, e, Edit{New: event("alice@acme.example", "uid-1", 0, "x", "bob@acme.example")})
	if len(p.Messages) != 0 || !slices.Equal(p.Refused, []string{"mailto:bob@acme.example"}) {
		t.Fatalf("blocked contact got %d messages, refused %v", len(p.Messages), p.Refused)
	}
}

// EE22: only an admin's verified client signs the org's domain list.
func TestDomainsSignedOnlyByAnAdmin(t *testing.T) {
	alice := enroll(t, "alice", "alice@acme.example", tOrg, false)
	o := newOrg(t, alice)
	if _, err := contentkey.PlanOrgRootDomains(alice.dev, o.root, []string{"acme.example"}); !errors.Is(err, contentkey.ErrSigner) {
		t.Fatalf("a member signed the domain list: %v", err)
	}
	if _, err := contentkey.PlanOrgRootDomains(o.admin.dev, o.root, []string{"a.example", "a.example"}); err == nil {
		t.Fatal("a repeated domain was signed")
	}
	o.setDomains(t, "b.example", "a.example")
	if got := o.root.Domains(); !slices.Equal(got, []string{"a.example", "b.example"}) {
		t.Fatalf("domains %v", got)
	}
}
