//go:build js && wasm

package main

import (
	"encoding/json"
	"slices"
	"strings"
	"syscall/js"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// received is a calendar as its owner's committed share leaves it for one member.
type received struct {
	snap personalSnapshot
	pins []pinSnapshot // the member's own
	who  *member
	from string // the owner's account
}

// shareWith makes the owner share their calendar with a freshly enrolled member, and returns what
// the server then serves that member.
func shareWith(t *testing.T, o *owner, id, role string) *received {
	t.Helper()
	return shareTo(t, o, enrollMember(t, id), role)
}

func shareTo(t *testing.T, o *owner, who *member, role string) *received {
	t.Helper()
	id, cal := who.id, "personal-"+o.m.id
	o.contacts[id] = who.chains()
	_, all := o.share(cal, id, role, -1)
	var body struct {
		Wraps []struct {
			UserID      string `json:"user_id"`
			WrappedSeed []byte `json:"wrapped_seed"`
			WrapRecord  []byte `json:"wrap_record"`
		} `json:"calendar_wraps"`
	}
	json.Unmarshal([]byte(all[len(all)-1].Body), &body)
	if len(body.Wraps) != 1 || body.Wraps[0].UserID != id {
		t.Fatalf("wraps: %+v", body.Wraps)
	}
	c := o.cals[cal]
	return &received{who: who, from: o.m.id, pins: []pinSnapshot{{Record: who.batch.Pins, Sealed: who.batch.PinsSealed, AccountKeyVersion: 1}},
		snap: personalSnapshot{ID: cal, Chain: c.snap.Chain, WrapRecord: body.Wraps[0].WrapRecord, WrappedSeed: body.Wraps[0].WrappedSeed,
			Metadata: o.m.batch.Calendar.Metadata, Grants: slices.Clone(c.grants), Contacts: map[string]contactChains{o.m.id: o.m.chains()}}}
}

func changedMembers(t *testing.T, contacts map[string]contactChains) []any {
	t.Helper()
	out, err := contactStatus([][]byte{mustJSON(t, contacts)})
	if err != nil {
		t.Fatal(err)
	}
	return out.([]any)
}

// asks is the new owner the page would name for the served calendar, nil without one.
func asks(t *testing.T, s personalSnapshot) map[string]any {
	t.Helper()
	out, err := newSharedOwner([][]byte{mustJSON(t, s)})
	if err != nil || out == nil {
		return nil
	}
	return out.(map[string]any)
}

// accept confirms the served owner the way the page does after showing the safety number.
func (r *received) accept(t *testing.T, isNew bool) map[string]any {
	t.Helper()
	req := confirmRequest{Binding: strings.Repeat("e", 64), Pins: r.pins, Account: r.from,
		Contact: r.snap.Contacts[r.from], Head: servedHead(t, r.snap.Contacts[r.from])}
	if isNew {
		s := r.snap
		s.Contacts = nil
		req.Shared = mustJSON(t, s)
	}
	out := invokeAccount(t, confirmContact, mustJSON(t, req))
	if out["steps"] != nil {
		for _, s := range steps(t, out) {
			var body struct{ Record, Sealed []byte }
			json.Unmarshal([]byte(s.Body), &body)
			r.pins = append(r.pins, pinSnapshot{Record: body.Record, Sealed: body.Sealed, AccountKeyVersion: 1})
		}
	}
	return out
}

func sealed(t *testing.T, v any) []byte {
	return wasmBytes(t, v.(map[string]any)["sealed"].(js.Value))
}

// A member opens a calendar shared with them once they accepted the owner's identity, reads what
// the owner wrote and, as an editor, writes what the owner reads. A reader writes nothing.
func TestSharedCalendarOpensForItsMember(t *testing.T) {
	defer wipeAccount()
	for _, role := range []string{"reader", "editor"} {
		t.Run(role, func(t *testing.T) {
			o := newOwner(t)
			r := shareWith(t, o, "bob", role)
			own := o.cals["personal-alice"].snap
			own.Grants, own.Contacts = r.snap.Grants, map[string]contactChains{"bob": o.contacts["bob"]}
			draft := mustJSON(t, itemDraft{Title: "Planning", Start: "2026-12-20T12:00:00Z", End: "2026-12-20T13:00:00Z"})
			item := personalItem{UID: "u1", Component: "VEVENT"}
			out, err := writePersonalItem([][]byte{mustJSON(t, own), mustJSON(t, item), draft})
			if err != nil {
				t.Fatal(err)
			}
			item.Skeleton, item.Sealed = out.(map[string]any)["skeleton"].(string), sealed(t, out)

			r.who.unlock(t)
			snap := mustJSON(t, r.snap)
			if owner, err := chainOwner([][]byte{mustJSON(t, r.snap.Chain)}); err != nil || owner != "alice" {
				t.Fatalf("chain owner: %v %v", owner, err)
			}
			if _, err := sharedMetadata([][]byte{snap}); err == nil {
				t.Fatal("opened before the owner's identity was accepted")
			}
			news := asks(t, r.snap)
			head, _ := contentkey.DecodeRecord(o.m.batch.Bundle)
			number, _ := safetyNumberOf("org-a", "alice", head)
			if news["account"] != "alice" || news["email"] != "alice@example.test" || news["safetyNumber"] != number {
				t.Fatalf("new owners: %v", news)
			}
			if got := changedMembers(t, r.snap.Contacts); len(got) != 0 {
				t.Fatalf("a first contact shown as a key change: %v", got)
			}
			if out := r.accept(t, false); out["error"] == nil {
				t.Fatal("a first contact went through as a key change")
			}
			if out := r.accept(t, true); out["error"] != nil || len(steps(t, out)) != 1 {
				t.Fatalf("accept: %v", out)
			}
			if out := r.accept(t, true); out["error"] != nil || len(steps(t, out)) != 0 {
				t.Fatalf("a repeat: %v", out)
			}
			if got := asks(t, r.snap); got != nil {
				t.Fatalf("still new: %v", got)
			}
			meta, err := sharedMetadata([][]byte{snap})
			if err != nil {
				t.Fatal(err)
			}
			if m := meta.(map[string]any); m["owner"] != "alice@example.test" || m["writable"] != (role == "editor") || m["name"] == "" {
				t.Fatalf("metadata: %v", m)
			}
			if _, err := sharedMetadata([][]byte{mustJSON(t, ownSnapshot(r.who))}); err == nil {
				t.Fatal("the member's own calendar opened as somebody else's")
			}
			if _, err := personalMetadata([][]byte{snap}); err == nil {
				t.Fatal("somebody else's calendar opened as the member's own")
			}
			view, err := readPersonalItem([][]byte{snap, mustJSON(t, item)})
			if err != nil || view.(map[string]any)["title"] != "Planning" {
				t.Fatalf("read: %v %v", view, err)
			}

			edited, editErr := writePersonalItem([][]byte{snap, mustJSON(t, item), mustJSON(t, itemDraft{Title: "Moved"})})
			fields := []byte(`{"title":"New","start":"2026-12-21T12:00:00Z","end":"2026-12-21T13:00:00Z","all_day":false,"zone":"UTC","repeat":{"freq":""}}`)
			_, newErr := newPersonalEvent([][]byte{snap, mustJSON(t, personalItem{UID: "u2", Component: "VEVENT"}), fields})
			if _, err := sealPersonalMetadata([][]byte{snap, []byte("Renamed")}); err == nil {
				t.Fatal("a member renamed the owner's calendar")
			}
			if role == "reader" {
				if editErr == nil || newErr == nil {
					t.Fatalf("a reader wrote: edit %v, new %v", editErr, newErr)
				}
				return
			}
			if editErr != nil || newErr != nil {
				t.Fatalf("an editor can't write: edit %v, new %v", editErr, newErr)
			}
			item.Skeleton, item.Sealed = edited.(map[string]any)["skeleton"].(string), sealed(t, edited)
			if !o.unlocks() {
				t.Fatal("unlock")
			}
			if view, err := readPersonalItem([][]byte{mustJSON(t, own), mustJSON(t, item)}); err != nil || view.(map[string]any)["title"] != "Moved" {
				t.Fatalf("the owner reads the editor's write: %v %v", view, err)
			}
		})
	}
}

// Whatever the server serves in place of a real share stays closed.
func TestSharedCalendarRefusesTampering(t *testing.T) {
	defer wipeAccount()
	o := newOwner(t)
	r := shareWith(t, o, "bob", "editor")
	carol := shareWith(t, o, "carol", "reader")
	mallory := enrollMember(t, "mallory")
	r.who.unlock(t)
	if out := r.accept(t, true); out["error"] != nil {
		t.Fatalf("accept: %v", out)
	}
	open := func(s personalSnapshot) error {
		_, err := sharedMetadata([][]byte{mustJSON(t, s)})
		return err
	}
	if err := open(r.snap); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*personalSnapshot){
		"no grants":             func(s *personalSnapshot) { s.Grants = nil },
		"a changed grant":       func(s *personalSnapshot) { s.Grants[0][len(s.Grants[0])-1] ^= 1 },
		"another member's wrap": func(s *personalSnapshot) { s.WrapRecord, s.WrappedSeed = carol.snap.WrapRecord, carol.snap.WrappedSeed },
		"the owner's wrap": func(s *personalSnapshot) {
			s.WrapRecord, s.WrappedSeed = o.m.batch.Calendar.WrapRecord, o.m.batch.Calendar.WrappedSeed
		},
		"no owner":               func(s *personalSnapshot) { s.Contacts = nil },
		"another owner":          func(s *personalSnapshot) { s.Contacts = map[string]contactChains{"mallory": mallory.chains()} },
		"a stranger besides":     func(s *personalSnapshot) { s.Contacts["mallory"] = mallory.chains() },
		"a swapped owner's key":  func(s *personalSnapshot) { s.Contacts["alice"] = enrollMember(t, "alice").chains() },
		"another owner's chain":  func(s *personalSnapshot) { s.Chain = [][]byte{mallory.batch.Calendar.Create} },
		"a cut chain":            func(s *personalSnapshot) { s.Chain = s.Chain[:1] },
		"another calendar's ID":  func(s *personalSnapshot) { s.ID = "tasks-alice" },
		"another name's sealing": func(s *personalSnapshot) { s.Metadata = o.m.batch.Tasks.Metadata },
	} {
		s := r.snap
		s.Grants = nil
		for _, g := range r.snap.Grants {
			s.Grants = append(s.Grants, slices.Clone(g))
		}
		s.Contacts = map[string]contactChains{"alice": r.snap.Contacts["alice"]}
		change(&s)
		if open(s) == nil {
			t.Errorf("%s: opened", name)
		}
	}
	// A calendar shared with others but not with bob has no grant for him.
	other := carol.snap
	other.Grants = [][]byte{}
	for _, g := range carol.snap.Grants {
		if rec, _ := contentkey.DecodeRecord(g); string(rec.Field("target ID")) != "bob" {
			other.Grants = append(other.Grants, g)
		}
	}
	if open(other) == nil {
		t.Error("opened without a grant for this account")
	}
}

func ownSnapshot(m *member) personalSnapshot {
	c := m.batch.Calendar
	return personalSnapshot{ID: "personal-" + m.id, Chain: [][]byte{c.Create}, WrapRecord: c.WrapRecord, WrappedSeed: c.WrappedSeed, Metadata: c.Metadata}
}

// Accepting an owner grows the pin history, so it stays inside the budget sharing keeps to.
func TestAcceptedOwnerStaysInBudget(t *testing.T) {
	defer wipeAccount()
	defer func(n int) { accountInput = n }(accountInput)
	r := shareWith(t, newOwner(t), "bob", "reader")
	r.who.unlock(t)
	all := accountInput
	accountInput = 72 << 10
	if out := r.accept(t, true); out["full"] != true || out["steps"] != nil {
		t.Fatalf("over budget: %v", out)
	}
	accountInput = all
	if asks(t, r.snap) == nil {
		t.Fatal("a refused acceptance was kept")
	}
	if out := r.accept(t, true); out["error"] != nil || len(steps(t, out)) != 1 {
		t.Fatalf("accept: %v", out)
	}
}

// A person signs their own address, so an accepted owner who signs another keeps the accepted one here.
func TestSharedCalendarKeepsTheAcceptedAddress(t *testing.T) {
	defer wipeAccount()
	o := newOwner(t)
	r := shareWith(t, o, "bob", "reader")
	r.who.unlock(t)
	r.accept(t, true)
	next, err := contentkey.DecodeRecord(o.m.batch.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := contentkey.EncodeHashes(next.Hash())
	if err != nil {
		t.Fatal(err)
	}
	next.Fields = slices.Clone(next.Fields)
	next.Fields[1], next.Fields[2], next.Fields[3], next.Sigs = []byte("boss@example.test"), []byte("2"), parent, nil
	if err := next.Sign(contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: "alice", Version: "1"}, o.m.identity); err != nil {
		t.Fatal(err)
	}
	chains := r.snap.Contacts["alice"]
	chains.Bundles = append(slices.Clone(chains.Bundles), next.Encode())
	r.snap.Contacts = map[string]contactChains{"alice": chains}
	if head, _ := verifiedHead(t, chains); string(head.Field("email")) != "boss@example.test" {
		t.Fatal("the renamed bundle is not the head")
	}
	meta, err := sharedMetadata([][]byte{mustJSON(t, r.snap)})
	if err != nil || meta.(map[string]any)["owner"] != "alice@example.test" {
		t.Fatalf("owner after a rename: %v %v", meta, err)
	}
}

func verifiedHead(t *testing.T, c contactChains) (contentkey.Record, bool) {
	t.Helper()
	dir, _ := activeAccount.Contacts(map[string]contactChains{"alice": c})
	return dir["alice"].Bundles.Head()
}

// The owner's key change closes the calendar and is never taken for a first contact.
func TestSharedCalendarOwnerKeyChange(t *testing.T) {
	defer wipeAccount()
	o := newOwner(t)
	r := shareWith(t, o, "bob", "reader")
	r.who.unlock(t)
	r.accept(t, true)
	r.snap.Contacts = map[string]contactChains{"alice": enrollMember(t, "alice").chains()}
	if got := asks(t, r.snap); got != nil {
		t.Fatalf("a changed key shown as new: %v", got)
	}
	if got := changedMembers(t, r.snap.Contacts); len(got) != 1 || got[0].(map[string]any)["newEmail"] != nil {
		t.Fatalf("contactStatus: %v", got)
	}
	if out := r.accept(t, true); out["error"] == nil {
		t.Fatal("a changed key was accepted as a first contact")
	}
	if out := r.accept(t, false); out["error"] != nil || len(steps(t, out)) != 2 {
		t.Fatalf("confirming the change: %v", out)
	}
	// An address one pinned member has can't be claimed by another account.
	twin := shareTo(t, ownerOf(t, enrollMemberAs(t, "twin", "Alice@example.test")), r.who, "reader")
	carol := shareTo(t, ownerOf(t, enrollMember(t, "carol")), r.who, "reader")
	twin.pins = r.pins
	r.who.unlock(t)
	if out := twin.accept(t, true); out["mismatch"] != true || out["steps"] != nil {
		t.Fatalf("an address taken twice: %v", out)
	}
	// Nor by a member this account knows who changes key and address: the page is told the new one.
	carol.pins = r.pins
	if out := carol.accept(t, true); out["error"] != nil {
		t.Fatalf("accept carol: %v", out)
	}
	carol.snap.Contacts = map[string]contactChains{"carol": enrollMemberAs(t, "carol", "ALICE@example.test").chains()}
	got := changedMembers(t, carol.snap.Contacts)
	if len(got) != 1 || got[0].(map[string]any)["email"] != "carol@example.test" || got[0].(map[string]any)["newEmail"] != "ALICE@example.test" {
		t.Fatalf("a changed address: %v", got)
	}
	if out := carol.accept(t, false); out["mismatch"] != true || out["steps"] != nil {
		t.Fatalf("a changed key took another member's address: %v", out)
	}
}

// Nobody is named as sharing, and nobody is accepted, without their signed grant for this account.
func TestNewOwnerNeedsTheirGrant(t *testing.T) {
	defer wipeAccount()
	o := newOwner(t)
	r := shareWith(t, o, "bob", "reader")
	carol := shareWith(t, o, "carol", "reader")
	mallory := shareTo(t, ownerOf(t, enrollMember(t, "mallory")), r.who, "reader")
	r.who.unlock(t)
	served := r.snap
	if asks(t, served) == nil {
		t.Fatal("a real share names nobody")
	}
	for name, change := range map[string]func(*personalSnapshot){
		"no grants":                func(s *personalSnapshot) { s.Grants = nil },
		"somebody else's grant":    func(s *personalSnapshot) { s.Grants = carol.snap.Grants[len(carol.snap.Grants)-1:] },
		"another owner's grant":    func(s *personalSnapshot) { s.Grants = mallory.snap.Grants },
		"another calendar's grant": func(s *personalSnapshot) { s.ID = "tasks-alice" },
		"this account's own calendar": func(s *personalSnapshot) {
			*s = ownSnapshot(r.who)
			s.Contacts = served.Contacts
		},
		"another owner's chain": func(s *personalSnapshot) { s.Chain = mallory.snap.Chain },
	} {
		r.snap = served
		change(&r.snap)
		if got := asks(t, r.snap); got != nil {
			t.Errorf("%s: named %v", name, got)
		}
		if out := r.accept(t, true); out["error"] == nil {
			t.Errorf("%s: accepted: %v", name, out)
		}
	}
	r.snap = served
	if out := r.accept(t, true); out["error"] != nil {
		t.Fatalf("a real share: %v", out)
	}
}

// Once somebody's access ended and the key they hold is still the newest, the calendar opens for
// reading and takes nothing new: no event, no name, and no further member gets that key.
func TestCalendarWithADueKeyIsReadOnly(t *testing.T) {
	defer wipeAccount()
	o := newOwner(t)
	const cal = "personal-alice"
	bob := shareWith(t, o, "bob", "editor")
	o.share(cal, "carol", "reader", -1)
	o.contacts["dave"] = enrollMember(t, "dave").chains()
	c := o.cals[cal]
	snap := func() personalSnapshot {
		s := c.snap
		s.Metadata, s.Grants = o.m.batch.Calendar.Metadata, slices.Clone(c.grants)
		s.Contacts = map[string]contactChains{"bob": o.contacts["bob"], "carol": o.contacts["carol"]}
		return s
	}
	event := personalItem{UID: "u1", Component: "VEVENT"}
	draft := mustJSON(t, itemDraft{Title: "Planning", Start: "2026-12-20T12:00:00Z", End: "2026-12-20T13:00:00Z"})
	out, err := writePersonalItem([][]byte{mustJSON(t, snap()), mustJSON(t, event), draft})
	if err != nil {
		t.Fatal(err)
	}
	event.Skeleton, event.Sealed = out.(map[string]any)["skeleton"].(string), sealed(t, out)

	a := &activeAccount
	dev, err := a.device()
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := a.Contacts(snap().Contacts)
	records, err := clientcore.DecodeChain(c.grants, contentkey.TypeGrant)
	if err != nil {
		t.Fatal(err)
	}
	last, err := contentkey.DecodeRecord(c.snap.Chain[len(c.snap.Chain)-1])
	if err != nil {
		t.Fatal(err)
	}
	end, err := contentkey.PlanGrantRevoke(contentkey.GrantRevokeIn{Dev: dev, CalendarID: cal, Owner: "alice", Pins: a.Pins,
		Grants:     contentkey.VerifyGrants("org-a", contentkey.Grants{Calendar: cal, Owner: "alice", Dir: dir}, records),
		TargetKind: "account", TargetID: "carol", Cutoffs: []contentkey.Cutoff{{ChainID: contentkey.ChainID("calendar", cal), Head: last.Hash()}}})
	if err != nil {
		t.Fatal(err)
	}
	c.grants = append(c.grants, end.Encode())

	own := mustJSON(t, snap())
	meta, err := personalMetadata([][]byte{own})
	if err != nil || meta.(map[string]any)["due"] != true || meta.(map[string]any)["version"] != 1.0 {
		t.Fatalf("metadata: %v %v", meta, err)
	}
	if view, err := readPersonalItem([][]byte{own, mustJSON(t, event)}); err != nil || view.(map[string]any)["title"] != "Planning" {
		t.Fatalf("the owner reads: %v %v", view, err)
	}
	if _, err := writePersonalItem([][]byte{own, mustJSON(t, event), mustJSON(t, itemDraft{Title: "Moved"})}); err == nil {
		t.Fatal("wrote under a key somebody without access holds")
	}
	if _, err := sealPersonalMetadata([][]byte{own, []byte("Renamed")}); err == nil {
		t.Fatal("sealed a name under a key somebody without access holds")
	}
	// Somebody new gets no due key: sharing replaces it before it wraps anything for them.
	out2 := invokeAccount(t, shareCalendar, o.request(cal, "dave", "reader"))
	if out2["error"] != nil {
		t.Fatalf("sharing with a due key: %v", out2)
	}
	var reasons []string
	for _, st := range steps(t, out2) {
		var body struct{ Record []byte }
		if err := json.Unmarshal([]byte(st.Body), &body); err != nil {
			t.Fatal(err)
		}
		if r, err := contentkey.DecodeRecord(body.Record); err == nil && r.Type == contentkey.TypeChain {
			reasons = append(reasons, string(r.Field("reason")))
		}
	}
	if len(reasons) < 2 || reasons[0] != "rotate" {
		t.Fatalf("key records of a share with a due key: %v", reasons)
	}

	bob.who.unlock(t)
	if out := bob.accept(t, true); out["error"] != nil {
		t.Fatalf("accept: %v", out)
	}
	bob.snap.Chain, bob.snap.Grants = c.snap.Chain, c.grants
	theirs := mustJSON(t, bob.snap)
	meta, err = sharedMetadata([][]byte{theirs})
	if err != nil || meta.(map[string]any)["writable"] != false || meta.(map[string]any)["version"] != 1.0 {
		t.Fatalf("an editor's view: %v %v", meta, err)
	}
	if view, err := readPersonalItem([][]byte{theirs, mustJSON(t, event)}); err != nil || view.(map[string]any)["title"] != "Planning" {
		t.Fatalf("an editor reads: %v %v", view, err)
	}
}
