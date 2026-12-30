//go:build js && wasm

package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"syscall/js"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// member is one hosted account: what the server stores for it and its account key.
type member struct {
	id      string
	batch   *contentkey.WebEnrollment
	payload []byte
	account *contentkey.KeyPair
	// identity is the enrollment identity, which a browser discards after setup.
	identity *hybridsig.PrivateKey
	later    [][]byte // bundles signed after it
}

func (m *member) bundles() [][]byte { return append([][]byte{m.batch.Bundle}, m.later...) }

func (m *member) chains() contactChains {
	return contactChains{Bundles: m.bundles(), Devices: [][]byte{m.batch.Device}}
}

// enrollMember builds a hosted enrollment through the browser bridge and opens the account key
// the way a reload would.
func enrollMember(t *testing.T, id string) *member {
	t.Helper()
	return enrollMemberAs(t, id, id+"@example.test")
}

func enrollMemberAs(t *testing.T, id, email string) *member {
	t.Helper()
	scope, _ := json.Marshal(map[string]string{"org": "org-a", "account": id, "email": email, "subject": id,
		"code": "spent", "pk": "recipient", "calendarID": "personal-" + id, "taskListID": "tasks-" + id})
	identity, capability := make([]byte, 64), make([]byte, 32)
	rand.Read(identity)
	rand.Read(capability)
	signer, err := hybridsig.FromSeeds(bytes.Clone(identity[:32]), bytes.Clone(identity[32:]))
	if err != nil {
		t.Fatal(err)
	}
	payload := keyringPayload(t, identity)
	result, err := enrollmentRequest([][]byte{scope, payload, identity, append([]byte{1, 0, 0, 0, 1}, bytes.Repeat([]byte{9}, 64)...), capability})
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Batch contentkey.WebEnrollment `json:"batch"`
	}
	if err := json.Unmarshal(wasmBytes(t, result.(js.Value)), &request); err != nil {
		t.Fatal(err)
	}
	b := &request.Batch
	slot, _, _, err := clientcore.BrowserKeys(payload)
	if err != nil {
		t.Fatal(err)
	}
	bundle, _ := contentkey.DecodeRecord(b.Bundle)
	device, _ := contentkey.DecodeRecord(b.Device)
	aw, _ := contentkey.DecodeRecord(b.AccountWrapRecord)
	bc := contentkey.VerifyBundles("org-a", id, []contentkey.Record{bundle})
	ac := &contentkey.Account{Bundles: bc, Devices: contentkey.VerifyDeviceChain("org-a", id, bc.Identities, []contentkey.Record{device})}
	key, err := contentkey.OpenAccountFromSlotV2("org-a", id, slot, contentkey.SlotKeyring, "keyring", aw, b.AccountWrap, true, ac)
	if err != nil {
		t.Fatal(err)
	}
	return &member{id: id, batch: b, payload: payload, account: key, identity: signer}
}

func (m *member) unlock(t *testing.T) {
	t.Helper()
	body, _ := json.Marshal(accountSnapshot{Org: "org-a", Account: m.id, Bundles: [][]byte{m.batch.Bundle}, Devices: [][]byte{m.batch.Device},
		Slots: [][]byte{m.batch.Descriptor}, Pins: []pinSnapshot{{Record: m.batch.Pins, Sealed: m.batch.PinsSealed, AccountKeyVersion: 1}},
		AccountWrap: m.batch.AccountWrap, AccountWrapRecord: m.batch.AccountWrapRecord, InboxWrap: m.batch.InboxWrap})
	if _, err := unlockAccount([][]byte{body, m.payload}); err != nil {
		t.Fatal(err)
	}
}

type wireStep struct {
	Path, Body, Proof string
	Grant             *wireMark
}

// wireMark is what the page keeps of a grant record.
type wireMark struct {
	Calendar string
	Sequence uint64
	Hash     []byte
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// share calls the exported binding, as the page does, so the result must survive syscall/js.
func share(t *testing.T, req shareRequest) map[string]any {
	t.Helper()
	in, _ := json.Marshal(req)
	arg := js.Global().Get("Uint8Array").New(len(in))
	js.CopyBytesToJS(arg, in)
	fn := operation(1, shareCalendar)
	defer fn.Release()
	var out map[string]any
	if err := json.Unmarshal([]byte(js.Global().Get("JSON").Call("stringify", fn.Invoke(arg)).String()), &out); err != nil {
		t.Fatal(err)
	}
	if out["error"] != nil {
		t.Fatalf("share: %v", out["error"])
	}
	return out
}

func steps(t *testing.T, out map[string]any) []wireStep {
	t.Helper()
	raw, _ := json.Marshal(out["steps"])
	var s []wireStep
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// The web-keyring signer shares its personal calendar with a member: it pins the member's key
// on first use, grants the role, and wraps the current calendar key so only that member opens
// it. Each write carries a proof bound to its own path and session. Once committed, a repeat
// writes nothing, and a changed identity key blocks sharing and shows the new safety number.
func TestShareCalendarWithMember(t *testing.T) {
	defer wipeAccount()
	alice, bob := enrollMember(t, "alice"), enrollMember(t, "bob")
	alice.unlock(t)
	cal := personalSnapshot{ID: "personal-alice", Chain: [][]byte{alice.batch.Calendar.Create},
		WrapRecord: alice.batch.Calendar.WrapRecord, WrappedSeed: alice.batch.Calendar.WrappedSeed}
	pins := []pinSnapshot{{Record: alice.batch.Pins, Sealed: alice.batch.PinsSealed, AccountKeyVersion: 1}}
	binding := strings.Repeat("c", 64)
	req := shareRequest{Binding: binding, Calendar: cal, Pins: pins, Contacts: map[string]contactChains{"bob": bob.chains()}, Target: "bob", Role: "editor", Email: "Bob@Example.test"}

	out := share(t, req)
	s := steps(t, out)
	want := []string{"/api/e2ee/v1/accounts/me/chains/pins", "/api/e2ee/v1/calendars/personal-alice/chains/grant", "/api/e2ee/v1/calendars/personal-alice/chains/calendar"}
	if len(s) != len(want) {
		t.Fatalf("steps: %+v", s)
	}
	pub, _ := activeAccount.Directory["alice"].Devices.DeviceKey(webDeviceID)
	var bodies []map[string]json.RawMessage
	for i, step := range s {
		if step.Path != want[i] {
			t.Fatalf("step %d path %s", i, step.Path)
		}
		raw, _ := base64.RawURLEncoding.DecodeString(step.Proof)
		var p struct {
			TS    int64
			Nonce string
			Sig   []byte
		}
		json.Unmarshal(raw, &p)
		signed := contentkey.DeviceRequest{Org: "org-a", Account: "alice", Device: webDeviceID, Binding: binding, Method: "POST", Path: step.Path,
			Body: sha256.Sum256([]byte(step.Body)), TS: p.TS, Nonce: p.Nonce}
		otherPath, otherBody := signed, signed
		otherPath.Path, otherBody.Body = want[(i+1)%3], sha256.Sum256([]byte("{}"))
		if pub.Verify(contentkey.DeviceProofLabel, signed.Message(), p.Sig) != nil || pub.Verify(contentkey.DeviceProofLabel, otherPath.Message(), p.Sig) == nil ||
			pub.Verify(contentkey.DeviceProofLabel, otherBody.Message(), p.Sig) == nil {
			t.Fatalf("step %d proof does not bind its path and body", i)
		}
		var body map[string]json.RawMessage
		json.Unmarshal([]byte(step.Body), &body)
		bodies = append(bodies, body)
	}
	field := func(i int, name string) []byte {
		var b []byte
		if err := json.Unmarshal(bodies[i][name], &b); err != nil {
			t.Fatalf("step %d %s: %v", i, name, err)
		}
		return b
	}
	pinRec, grantRec, shareRec := field(0, "record"), field(1, "record"), field(2, "record")
	var wraps []struct {
		UserID      string `json:"user_id"`
		WrappedSeed []byte `json:"wrapped_seed"`
		WrapRecord  []byte `json:"wrap_record"`
	}
	json.Unmarshal(bodies[2]["calendar_wraps"], &wraps)
	if len(wraps) != 1 || wraps[0].UserID != "bob" {
		t.Fatalf("wraps: %+v", wraps)
	}

	// Bob opens the shared key from the chain and the wrap; the chain verifies with the grant.
	dir, _ := activeAccount.Contacts(map[string]contactChains{"bob": bob.chains()})
	g, _ := contentkey.DecodeRecord(grantRec)
	grants := contentkey.VerifyGrants("org-a", contentkey.Grants{Calendar: cal.ID, Owner: "alice", Dir: dir}, []contentkey.Record{g})
	create, _ := contentkey.DecodeRecord(alice.batch.Calendar.Create)
	sr, _ := contentkey.DecodeRecord(shareRec)
	chain := contentkey.VerifyKeyChain("org-a", contentkey.KeyChainIn{Scope: "calendar", ID: cal.ID, Owner: "alice", Dir: dir, Authority: grants}, []contentkey.Record{create, sr})
	if len(grants.Refused)+len(chain.Refused) != 0 || len(chain.Heads) != 1 || grants.GrantRole("account", "bob") != "editor" {
		t.Fatalf("server-side verification: grants %v chain %v", grants.Refused, chain.Refused)
	}
	w, _ := contentkey.DecodeRecord(wraps[0].WrapRecord)
	if _, untrusted, err := contentkey.OpenCalendarKeyDirectV2("org-a", cal.ID, chain, dir, map[uint64]*contentkey.KeyPair{1: bob.account}, w, wraps[0].WrappedSeed); err != nil || untrusted {
		t.Fatalf("bob cannot open the shared key: %v %v", untrusted, err)
	}
	if _, _, err := contentkey.OpenCalendarKeyDirectV2("org-a", cal.ID, chain, dir, map[uint64]*contentkey.KeyPair{1: alice.account}, w, wraps[0].WrappedSeed); err == nil {
		t.Fatal("the wrap to bob opened with another account key")
	}

	if ids, err := grantTargets([][]byte{mustJSON(t, [][]byte{grantRec}), []byte("[]")}); err != nil || ids != "bob" {
		t.Fatalf("grant targets: %v %v", ids, err)
	}
	// A retry after a partial commit signs only what is missing.
	paths := func(r shareRequest) []string {
		var p []string
		for _, step := range steps(t, share(t, r)) {
			p = append(p, step.Path)
		}
		return p
	}
	pinned := req
	pinned.Pins = append(slices.Clone(pins), pinSnapshot{Record: pinRec, Sealed: field(0, "sealed"), AccountKeyVersion: 1})
	if got := paths(pinned); !slices.Equal(got, want[1:]) {
		t.Fatalf("after the pin committed: %v", got)
	}
	granted := pinned
	granted.Grants = [][]byte{grantRec}
	if got := paths(granted); !slices.Equal(got, want[2:]) {
		t.Fatalf("after the grant committed: %v", got)
	}

	// Committed: the owner still reads it, and a repeat signs nothing.
	committed := req
	committed.Calendar.Chain = append(committed.Calendar.Chain, shareRec)
	committed.Calendar.Grants = [][]byte{grantRec}
	committed.Calendar.Contacts = req.Contacts
	committed.Grants = [][]byte{grantRec}
	committed.Pins = append(pins, pinSnapshot{Record: pinRec, Sealed: field(0, "sealed"), AccountKeyVersion: 1})
	if err := activeAccount.LoadPins(committed.Pins); err != nil {
		t.Fatal(err)
	}
	if _, err := activeAccount.OpenCollection(committed.Calendar); err != nil {
		t.Fatalf("owner cannot open the shared calendar: %v", err)
	}
	if s := steps(t, share(t, committed)); s == nil || len(s) != 0 {
		t.Fatalf("a repeat share wrote %+v", s)
	}

	// Bob's identity is replaced: sharing stops and the new safety number is shown.
	bob2 := enrollMember(t, "bob")
	changed := committed
	changed.Contacts = map[string]contactChains{"bob": bob2.chains()}
	out = share(t, changed)
	if out["blocked"] != true || out["steps"] != nil {
		t.Fatalf("shared to a changed key: %+v", out)
	}
	head, _ := contentkey.DecodeRecord(bob2.batch.Bundle)
	n, _ := contentkey.IdentitySafetyNumber("org-a", "bob", head.FieldInt("identity key version"), head.Field("identity public key"))
	groups := n.Groups()
	if out["safetyNumber"] != strings.Join(groups[:], " ") {
		t.Fatal("blocked share shows another safety number")
	}

	t.Run("refuses self, unknown roles, another member's address and unverified contacts", func(t *testing.T) {
		for name, r := range map[string]shareRequest{
			"self":    {Binding: binding, Calendar: cal, Pins: pins, Contacts: map[string]contactChains{"alice": alice.chains()}, Target: "alice", Role: "editor"},
			"role":    {Binding: binding, Calendar: cal, Pins: pins, Contacts: req.Contacts, Target: "bob", Role: "owner"},
			"missing": {Binding: binding, Calendar: cal, Pins: pins, Target: "bob", Role: "reader"},
			"email":   {Binding: binding, Calendar: cal, Pins: pins, Contacts: req.Contacts, Target: "bob", Role: "reader", Email: "alice@example.test"},
			"forged":  {Binding: binding, Calendar: cal, Pins: pins, Contacts: map[string]contactChains{"bob": {Bundles: [][]byte{alice.batch.Bundle}, Devices: [][]byte{alice.batch.Device}}}, Target: "bob", Role: "reader"},
		} {
			in, _ := json.Marshal(r)
			if out, err := shareCalendar([][]byte{in}); err == nil && out.(map[string]any)["mismatch"] != true {
				t.Errorf("%s: shared", name)
			}
		}
	})
}

func invokeAccount(t *testing.T, fn func([][]byte) (any, error), args ...[]byte) map[string]any {
	t.Helper()
	op := accountOperation(len(args), fn)
	defer op.Release()
	in := make([]any, len(args))
	for i, a := range args {
		v := js.Global().Get("Uint8Array").New(len(a))
		js.CopyBytesToJS(v, a)
		in[i] = v
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(js.Global().Get("JSON").Call("stringify", op.Invoke(in...)).String()), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// owner drives one account's shares through the exported binding and keeps what the server
// would have committed: the account-wide pin history and each calendar's grants and chain.
type owner struct {
	t        *testing.T
	m        *member
	pins     []pinSnapshot
	cals     map[string]*sharedCal
	contacts map[string]contactChains
}

type sharedCal struct {
	snap    personalSnapshot
	grants  [][]byte
	members []string // whom the committed grants name
}

func newOwner(t *testing.T) *owner { return ownerOf(t, enrollMember(t, "alice")) }

func ownerOf(t *testing.T, m *member) *owner {
	m.unlock(t)
	o := &owner{t: t, m: m, pins: []pinSnapshot{{Record: m.batch.Pins, Sealed: m.batch.PinsSealed, AccountKeyVersion: 1}},
		cals: map[string]*sharedCal{}, contacts: map[string]contactChains{}}
	for id, c := range map[string]*contentkey.WebEnrollmentCalendar{"personal-" + m.id: m.batch.Calendar, "tasks-" + m.id: m.batch.Tasks} {
		o.cals[id] = &sharedCal{snap: personalSnapshot{ID: id, Chain: [][]byte{c.Create}, WrapRecord: c.WrapRecord, WrappedSeed: c.WrappedSeed}}
	}
	return o
}

// share signs a share and commits its first `commit` writes (-1: all).
func (o *owner) share(cal, id, role string, commit int) (map[string]any, []wireStep) {
	t := o.t
	t.Helper()
	if _, ok := o.contacts[id]; !ok {
		o.contacts[id] = enrollMember(t, id).chains()
	}
	out := invokeAccount(t, shareCalendar, o.request(cal, id, role))
	if out["error"] != nil {
		t.Fatalf("share %s to %s: %v", cal, id, out["error"])
	}
	c := o.cals[cal]
	all := steps(t, out)
	for i, st := range all {
		if commit >= 0 && i >= commit {
			break
		}
		var body struct{ Record, Sealed []byte }
		json.Unmarshal([]byte(st.Body), &body)
		switch {
		case strings.HasSuffix(st.Path, "/pins"):
			o.pins = append(o.pins, pinSnapshot{Record: body.Record, Sealed: body.Sealed, AccountKeyVersion: 1})
		case strings.HasSuffix(st.Path, "/grant"):
			c.grants = append(c.grants, body.Record)
			if !slices.Contains(c.members, id) {
				c.members = append(c.members, id)
			}
		default:
			c.snap.Chain = append(c.snap.Chain, body.Record)
		}
	}
	return out, all
}

// request carries what the page sends: the calendar's grantees and the target, not every member
// the account knows.
func (o *owner) request(cal, id, role string) []byte {
	c := o.cals[cal]
	contacts := map[string]contactChains{id: o.contacts[id]}
	for _, m := range c.members {
		contacts[m] = o.contacts[m]
	}
	return mustJSON(o.t, shareRequest{Binding: strings.Repeat("d", 64), Calendar: c.snap, Grants: c.grants, Pins: o.pins, Contacts: contacts, Target: id, Role: role, Email: id + "@example.test"})
}

func (o *owner) unlocks() bool {
	wipeAccount()
	body := mustJSON(o.t, accountSnapshot{Org: "org-a", Account: "alice", Bundles: [][]byte{o.m.batch.Bundle}, Devices: [][]byte{o.m.batch.Device},
		Slots: [][]byte{o.m.batch.Descriptor}, Pins: o.pins, AccountWrap: o.m.batch.AccountWrap,
		AccountWrapRecord: o.m.batch.AccountWrapRecord, InboxWrap: o.m.batch.InboxWrap})
	return invokeAccount(o.t, unlockAccount, body, o.m.payload)["error"] == nil
}

// Option A capacity rules (owner, 15 Dec): at most maxContacts pinned members per account,
// shown to the user as full; a share whose pin and grant are saved can always be finished,
// however the account grew since; a promotion counts against the budget; a downgrade is
// refused. The account still unlocks at the cap, past the old 1 MiB bridge input.
func TestSharingCapacity(t *testing.T) {
	defer func(n int) { accountInput = n }(accountInput)
	defer wipeAccount()
	o := newOwner(t)

	// Calendar A: the pin and grant to "first" commit, the wrap response is lost.
	if _, s := o.share("personal-alice", "first", "reader", 2); len(s) != 3 {
		t.Fatalf("first share: %d steps", len(s))
	}
	// Calendar B grows the account to the cap.
	for i := range maxContacts - 1 {
		if out, _ := o.share("tasks-alice", fmt.Sprintf("m%02d", i), "reader", -1); out["full"] != nil {
			t.Fatalf("share %d refused as full", i)
		}
	}
	if n := len(o.request("tasks-alice", "over", "reader")); n <= 1<<20 {
		t.Fatalf("at the cap the share request is only %d bytes; it must exercise inputs past 1 MiB", n)
	}
	if out, s := o.share("tasks-alice", "over", "reader", -1); out["full"] != true || len(s) != 0 {
		t.Fatalf("contact %d: full=%v, %d steps", maxContacts+1, out["full"], len(s))
	}
	// Inviting somebody new does too. Somebody known can still be invited.
	invite := func(id string) map[string]any {
		return invokeAccount(t, saveGuests, mustJSON(t, ownSnapshot(o.m)), mustJSON(t, personalItem{UID: lunch, Component: "VEVENT"}),
			mustJSON(t, guestRequest{Binding: strings.Repeat("d", 64), Pins: o.pins, Contacts: map[string]contactChains{id: o.contacts[id]}, Named: map[string]string{id + "@example.test": id}, Fields: lunchAt(9, "x"), Guests: at(id)}))
	}
	if out := invite("over"); out["full"] != true || out["steps"] != nil {
		t.Fatalf("inviting contact %d: %v", maxContacts+1, out["full"])
	}
	if out := invite("first"); out["body"] == nil || len(steps(t, out)) != 0 {
		t.Fatalf("inviting a contact at the cap: %v %v", out["full"], out["error"])
	}
	// Accepting the owner of a calendar shared with this account pins a contact too.
	late := shareTo(t, ownerOf(t, enrollMember(t, "late")), o.m, "reader")
	if !o.unlocks() {
		t.Fatal("unlock")
	}
	late.pins = o.pins
	if out := late.accept(t, true); out["full"] != true || out["steps"] != nil {
		t.Fatalf("accepting contact %d: %v", maxContacts+1, out)
	}
	// Another tab committed the pin and grant, but this tab read the pins before it did: the
	// grant must not be planned again.
	stale := o.pins
	o.pins = o.pins[:1]
	// This tab never saw the newer pins (TestPinHistoryCannotRollBack covers a tab that did).
	genesis, _ := contentkey.DecodeRecord(o.pins[0].Record)
	seen, pending := activeAccount.SeenPins, activeAccount.PendingPins
	activeAccount.SeenPins = map[[32]byte]bool{genesis.Hash(): true}
	if out := invokeAccount(t, shareCalendar, o.request("personal-alice", "first", "reader")); out["error"] != nil {
		t.Fatalf("mixed snapshot: %v", out["error"])
	} else if s := steps(t, out); len(s) != 2 || !strings.HasSuffix(s[0].Path, "/chains/pins") || !strings.HasSuffix(s[1].Path, "/chains/calendar") {
		t.Fatalf("mixed snapshot: want the pin then the wrap, got %v", s)
	}
	o.pins = stale
	// Back to this tab's own session; the other tab's unsent pin isn't ours.
	activeAccount.SeenPins, activeAccount.PendingPins = seen, pending
	// The server refuses that stale pin append; after a refresh the retry below sends only the
	// wrap.
	// Finishing calendar A's share still works at the cap, even with no budget left: the input
	// fits, but anything that grows the account would be refused.
	accountInput = len(o.request("personal-alice", "first", "editor")) + 4096
	if out, s := o.share("personal-alice", "first", "reader", -1); out["full"] != nil || len(s) != 1 || !strings.HasSuffix(s[0].Path, "/chains/calendar") {
		t.Fatalf("completing a saved share: full=%v steps=%v", out["full"], s)
	}
	// A promotion is a new grant: it counts against the budget.
	accountInput = len(o.request("personal-alice", "first", "editor")) + 4096
	if out, s := o.share("personal-alice", "first", "editor", 0); out["full"] != true || len(s) != 0 {
		t.Fatalf("promotion past the budget: full=%v, %d steps", out["full"], len(s))
	}
	accountInput = 32 << 20
	if out, s := o.share("personal-alice", "first", "editor", -1); out["full"] != nil || len(s) != 1 || !strings.HasSuffix(s[0].Path, "/chains/grant") {
		t.Fatalf("promotion: %v", s)
	}
	// Lowering access is refused rather than failing.
	if out, s := o.share("personal-alice", "first", "reader", 0); out["downgrade"] != true || len(s) != 0 {
		t.Fatalf("downgrade: %v", out)
	}
	if !o.unlocks() {
		t.Fatal("the account no longer unlocks at the contact cap")
	}
}

// An address this account already pinned to one member can't be moved to another account: the
// server's lookup naming someone else is refused with no writes, even when the other account's
// own bundle claims that address.
func TestShareRefusesAnAddressPinnedToAnotherMember(t *testing.T) {
	defer wipeAccount()
	o := newOwner(t)
	if _, s := o.share("personal-alice", "bob", "reader", -1); len(s) != 3 {
		t.Fatalf("first share: %d steps", len(s))
	}
	o.contacts["mallory"] = enrollMemberAs(t, "mallory", "bob@example.test").chains()
	c := o.cals["personal-alice"]
	req := shareRequest{Binding: strings.Repeat("d", 64), Calendar: c.snap, Grants: c.grants, Pins: o.pins, Contacts: o.contacts,
		Target: "mallory", Role: "reader", Email: "bob@example.test"}
	out := invokeAccount(t, shareCalendar, mustJSON(t, req))
	if out["mismatch"] != true || out["steps"] != nil {
		t.Fatalf("moved a pinned address to another account: %v", out)
	}
	// Nor one that only counts as the typed address (a Kelvin sign for the k).
	req.Contacts = map[string]contactChains{"bob": o.contacts["bob"], "mallory": enrollMemberAs(t, "mallory", "mi\u212Ae@example.test").chains()}
	req.Email = "mike@example.test"
	if out := invokeAccount(t, shareCalendar, mustJSON(t, req)); out["mismatch"] != true || out["steps"] != nil {
		t.Fatalf("shared with a lookalike: %v", out)
	}
}

// Opening a shared collection uses only members whose served identity is the one this account
// pinned: an unpinned extra member, or a member swapped for a new identity, is refused before any
// key opens or any item is written.
func TestCollectionRefusesUnconfirmedMembers(t *testing.T) {
	defer wipeAccount()
	o := newOwner(t)
	o.share("personal-alice", "bob", "editor", -1)
	if !o.unlocks() {
		t.Fatal("unlock")
	}
	c := o.cals["personal-alice"]
	snap := c.snap
	snap.Grants, snap.Contacts = c.grants, map[string]contactChains{"bob": o.contacts["bob"]}
	draft, _ := json.Marshal(itemDraft{Title: "t", Start: "2026-12-20T12:00:00Z", End: "2026-12-20T13:00:00Z"})
	item, _ := json.Marshal(personalItem{UID: "u1", Component: "VEVENT"})
	write := func(s personalSnapshot) error {
		_, err := writePersonalItem([][]byte{mustJSON(t, s), item, draft})
		return err
	}
	if err := write(snap); err != nil {
		t.Fatalf("the confirmed member: %v", err)
	}
	extra := snap
	extra.Contacts = map[string]contactChains{"bob": o.contacts["bob"], "carol": enrollMember(t, "carol").chains()}
	if write(extra) == nil {
		t.Fatal("an unpinned member's chains were accepted")
	}
	swapped := snap
	swapped.Contacts = map[string]contactChains{"bob": enrollMember(t, "bob").chains()}
	if write(swapped) == nil {
		t.Fatal("a member swapped for a new identity was accepted")
	}
}

// rolledBack is an owner whose session has seen bob confirmed, and the pin history from before.
func rolledBack(t *testing.T) (*owner, []pinSnapshot) {
	t.Helper()
	o := newOwner(t)
	o.share("personal-alice", "bob", "reader", -1)
	// The pin came from the server, as in a later session or from another tab: this session
	// holds no pending copy of it (TestLostPinWriteIsResent covers that case).
	activeAccount.PendingPins = nil
	if err := activeAccount.LoadPins(o.pins); err != nil {
		t.Fatal(err)
	}
	return o, o.pins[:1]
}

func keepsBob(t *testing.T, retained *contentkey.PinState) {
	t.Helper()
	if activeAccount.Pins != retained {
		t.Fatal("a refused history changed the retained pins")
	}
	if _, ok := activeAccount.Pins.Contact("bob").SealTo(); !ok {
		t.Fatal("lost the confirmed member")
	}
}

// Signatures prove a pin history authentic, not fresh: once this session has seen a member
// confirmed, a share sent with an older history writes nothing and keeps the retained pins.
func TestShareRefusesRolledBackPins(t *testing.T) {
	defer wipeAccount()
	o, old := rolledBack(t)
	retained := activeAccount.Pins
	// On a calendar bob doesn't hold, a share to "bob" with a substituted identity and the old
	// history would pin the impostor on first use.
	impostor := enrollMember(t, "bob").chains()
	c := o.cals["tasks-alice"]
	req := shareRequest{Binding: strings.Repeat("d", 64), Calendar: c.snap, Grants: c.grants, Pins: old,
		Contacts: map[string]contactChains{"bob": impostor}, Target: "bob", Role: "reader", Email: "bob@example.test"}
	if out := invokeAccount(t, shareCalendar, mustJSON(t, req)); out["error"] == nil {
		t.Fatalf("shared to a substituted identity from a rolled-back pin history: %v", out)
	}
	keepsBob(t, retained)
}

// Loading an older pin history is refused the same way; the current one still loads.
func TestLoadPinsRefusesRollBack(t *testing.T) {
	defer wipeAccount()
	o, old := rolledBack(t)
	retained := activeAccount.Pins
	if activeAccount.LoadPins(old) == nil {
		t.Fatal("loaded a rolled-back pin history")
	}
	keepsBob(t, retained)
	if err := activeAccount.LoadPins(o.pins); err != nil {
		t.Fatalf("current history refused: %v", err)
	}
}

// A completed first-use share protects the new contact at once, before any loadPins: a share to
// a substituted identity sent with a history from before the pin writes nothing.
func TestNewContactTrustHoldsBeforeReload(t *testing.T) {
	defer wipeAccount()
	o := newOwner(t)
	before := o.pins[:1]
	if _, s := o.share("personal-alice", "bob", "reader", -1); len(s) != 3 {
		t.Fatalf("first share: %d steps", len(s))
	}
	if _, ok := activeAccount.Pins.Contact("bob").SealTo(); !ok {
		t.Fatal("the new contact isn't in the retained pins")
	}
	c := o.cals["tasks-alice"]
	req := shareRequest{Binding: strings.Repeat("d", 64), Calendar: c.snap, Grants: c.grants, Pins: before,
		Contacts: map[string]contactChains{"bob": enrollMember(t, "bob").chains()}, Target: "bob", Role: "reader", Email: "bob@example.test"}
	out := invokeAccount(t, shareCalendar, mustJSON(t, req))
	if s := steps(t, out); out["error"] == nil && len(s) != 0 {
		t.Fatalf("shared to a substituted identity before the pin was fetched again: %v", out)
	}
}

// A lost pin write doesn't lose the trust: a retry against the old history re-sends the same
// signed pin first, and loading that history keeps the contact.
func TestLostPinWriteIsResent(t *testing.T) {
	defer wipeAccount()
	o := newOwner(t)
	_, first := o.share("personal-alice", "bob", "reader", 0) // nothing reached the server
	if len(first) != 3 || !strings.HasSuffix(first[0].Path, "/chains/pins") {
		t.Fatalf("first share: %v", first)
	}
	_, retry := o.share("personal-alice", "bob", "reader", 0)
	if len(retry) != 3 || !strings.HasSuffix(retry[0].Path, "/chains/pins") {
		t.Fatalf("retry: %v", retry)
	}
	var a, b struct{ Record, Sealed []byte }
	json.Unmarshal([]byte(first[0].Body), &a)
	json.Unmarshal([]byte(retry[0].Body), &b)
	if !bytes.Equal(a.Record, b.Record) || !bytes.Equal(a.Sealed, b.Sealed) {
		t.Fatal("the retry signed a different pin instead of re-sending the first")
	}
	if err := activeAccount.LoadPins(o.pins); err != nil {
		t.Fatalf("history without the pending pin: %v", err)
	}
	if _, ok := activeAccount.Pins.Contact("bob").SealTo(); !ok {
		t.Fatal("loading the old history dropped the pending contact")
	}
}

// Sharing to a new member and confirming a changed key replace the pins: cached calendar keys,
// checked against the old ones, are zeroed and not only dropped.
func TestNewPinsWipeCachedKeys(t *testing.T) {
	defer wipeAccount()
	o := newOwner(t)
	cached := func() *contentkey.CalendarKey {
		t.Helper()
		c, _, err := activeAccount.ItemInputs(mustJSON(t, o.cals["tasks-alice"].snap), []byte(`{"uid":"u","component":"VTODO"}`))
		if err != nil {
			t.Fatal(err)
		}
		return c.Key
	}
	wiped := func(when string, k *contentkey.CalendarKey) {
		t.Helper()
		if *k != (contentkey.CalendarKey{}) || activeAccount.Collections != nil {
			t.Fatalf("%s kept a cached key", when)
		}
		cached() // The next read opens it again.
	}
	key := cached()
	// The request alone, without the reload that o.share does afterwards.
	o.contacts["bob"] = enrollMember(t, "bob").chains()
	if out := invokeAccount(t, shareCalendar, o.request("personal-alice", "bob", "reader")); out["error"] != nil || out["steps"] == nil {
		t.Fatalf("share: %v", out)
	}
	wiped("sharing", key)

	key = cached()
	o.contacts["bob"] = enrollMember(t, "bob").chains()
	if out := invokeAccount(t, confirmContact, mustJSON(t, confirmRequest{Binding: strings.Repeat("e", 64), Pins: o.pins, Account: "bob",
		Contact: o.contacts["bob"], Head: servedHead(t, o.contacts["bob"])})); out["error"] != nil {
		t.Fatalf("confirm: %v", out)
	}
	wiped("confirming", key)
}
