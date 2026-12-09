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
