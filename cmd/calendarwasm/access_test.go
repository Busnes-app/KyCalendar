//go:build js && wasm

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"syscall/js"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

type wrapRow struct {
	Version     uint64 `json:"version"`
	UserID      string `json:"user_id"`
	WrappedSeed []byte `json:"wrapped_seed"`
	WrapRecord  []byte `json:"wrap_record"`
}

// served is alice's calendar as the server keeps it: her signed writes, applied one by one.
type served struct {
	*owner
	wraps map[string][]wrapRow
	pins  map[string][]pinSnapshot // each member's own
	who   map[string]*member

	confirm string // the name the page sends with a change
}

const cal = "personal-alice"

func newServed(t *testing.T) *served {
	o := newOwner(t)
	c := o.m.batch.Calendar
	o.cals[cal].snap.Metadata = c.Metadata
	return &served{owner: o, pins: map[string][]pinSnapshot{}, who: map[string]*member{"alice": o.m},
		wraps: map[string][]wrapRow{"alice": {{Version: 1, UserID: "alice", WrappedSeed: c.WrappedSeed, WrapRecord: c.WrapRecord}}}}
}

func (s *served) commit(all []wireStep) {
	for _, st := range all {
		var body struct {
			Record, Sealed []byte
			Name           []byte    `json:"sealed_metadata"`
			Wraps          []wrapRow `json:"calendar_wraps"`
			Key            *struct {
				Version uint64 `json:"version"`
				Public  []byte `json:"public_key"`
			} `json:"calendar_key"`
		}
		if err := json.Unmarshal([]byte(st.Body), &body); err != nil {
			s.t.Fatal(err)
		}
		c := s.cals[cal]
		switch {
		case strings.HasSuffix(st.Path, "/pins"):
			s.owner.pins = append(s.owner.pins, pinSnapshot{Record: body.Record, Sealed: body.Sealed, AccountKeyVersion: 1})
		case strings.HasSuffix(st.Path, "/grant"):
			c.grants = append(c.grants, body.Record)
		default:
			r, err := contentkey.DecodeRecord(body.Record)
			if err != nil {
				s.t.Fatal(err)
			}
			// The server stores a version's public key only when the upload names it.
			if rotated := string(r.Field("reason")) == "rotate"; rotated != (body.Key != nil) ||
				rotated && (body.Key.Version != r.FieldInt("version") || !slices.Equal(body.Key.Public, r.Field("public key"))) {
				s.t.Fatalf("calendar_key does not match the %s record", r.Field("reason"))
			}
			c.snap.Chain = append(c.snap.Chain, body.Record)
			if len(body.Name) > 0 {
				if v, ok := contentkey.CalendarMetaVersion(body.Name); !ok || body.Key == nil || v != body.Key.Version {
					s.t.Fatalf("a name under key %d with a %s record", v, r.Field("reason"))
				}
				c.snap.Metadata = body.Name
			}
			for _, w := range body.Wraps {
				s.wraps[w.UserID] = append(s.wraps[w.UserID], w)
			}
		}
	}
}

func (s *served) shareTo(id, role string) []wireStep {
	s.t.Helper()
	if s.who[id] == nil {
		s.who[id] = enrollMember(s.t, id)
		s.contacts[id] = s.who[id].chains()
		s.pins[id] = []pinSnapshot{{Record: s.who[id].batch.Pins, Sealed: s.who[id].batch.PinsSealed, AccountKeyVersion: 1}}
	}
	snap := s.snapshot("alice")
	grants, contacts := snap.Grants, snap.Contacts
	contacts[id], snap.Grants, snap.Contacts = s.contacts[id], nil, nil
	out := invokeAccount(s.t, shareCalendar, mustJSON(s.t, shareRequest{Binding: strings.Repeat("d", 64), Calendar: snap, Grants: grants,
		Pins: s.owner.pins, Contacts: contacts, Target: id, Role: role, Email: id + "@example.test"}))
	if out["error"] != nil {
		s.t.Fatalf("share to %s: %v", id, out)
	}
	all := steps(s.t, out)
	s.commit(all)
	return all
}

// targets are the members whose chains the page fetches.
func (s *served) targets() []string {
	s.t.Helper()
	c := s.cals[cal]
	ids, err := grantTargets([][]byte{mustJSON(s.t, c.grants), mustJSON(s.t, c.snap.Chain)})
	if err != nil {
		s.t.Fatal(err)
	}
	return strings.Fields(ids.(string))
}

func (s *served) contactsOf(ids []string) map[string]contactChains {
	out := map[string]contactChains{}
	for _, id := range ids {
		if c, ok := s.contacts[id]; ok {
			out[id] = c
		}
	}
	return out
}

// snapshot is what the page passes for one account: its newest wrap, the older ones and, for the
// owner, the members' chains.
func (s *served) snapshot(id string) personalSnapshot {
	c := s.cals[cal]
	rows := slices.Clone(s.wraps[id])
	slices.SortStableFunc(rows, func(a, b wrapRow) int { return int(b.Version) - int(a.Version) })
	snap := personalSnapshot{ID: cal, Chain: slices.Clone(c.snap.Chain), Metadata: c.snap.Metadata, Grants: slices.Clone(c.grants)}
	for i, w := range rows {
		if i == 0 {
			snap.WrapRecord, snap.WrappedSeed = w.WrapRecord, w.WrappedSeed
		} else {
			snap.Older = append(snap.Older, clientcore.WrapSnapshot{WrapRecord: w.WrapRecord, WrappedSeed: w.WrappedSeed})
		}
	}
	snap.Contacts = map[string]contactChains{"alice": s.m.chains()}
	if id == "alice" {
		snap.Contacts = s.contactsOf(s.targets())
	}
	return snap
}

func (s *served) change(target, role string, rotate bool) map[string]any {
	s.t.Helper()
	c := s.cals[cal]
	snap := s.snapshot("alice")
	contacts := snap.Contacts
	snap.Contacts, snap.Grants = nil, nil
	return invokeAccount(s.t, changeAccess, mustJSON(s.t, accessRequest{Binding: strings.Repeat("d", 64), Calendar: snap, Grants: c.grants,
		Pins: s.owner.pins, Contacts: contacts, Target: target, Role: role, Rotate: rotate, Name: s.confirm}))
}

func (s *served) changed(target, role string) []wireStep {
	s.t.Helper()
	out := s.change(target, role, false)
	if out["error"] != nil {
		s.t.Fatalf("change %q to %q: %v", target, role, out)
	}
	return steps(s.t, out)
}

// as opens an account the way its own browser would. A member has accepted alice.
func (s *served) as(id string) {
	s.t.Helper()
	if id == "alice" {
		if !s.unlocks() {
			s.t.Fatal("alice does not unlock")
		}
		return
	}
	s.who[id].unlock(s.t)
	r := &received{who: s.who[id], pins: s.pins[id], snap: s.snapshot(id), from: "alice"}
	if out := r.accept(s.t, len(s.pins[id]) == 1); out["error"] != nil {
		s.t.Fatalf("%s accepts alice: %v", id, out)
	}
	s.pins[id] = r.pins
}

func (s *served) mine() (map[string]any, error) {
	s.t.Helper()
	out, err := personalMetadata([][]byte{mustJSON(s.t, s.snapshot("alice"))})
	if err != nil {
		return nil, err
	}
	return out.(map[string]any), nil
}

func ends(all []wireStep) string {
	var p []string
	for _, st := range all {
		p = append(p, st.Path[strings.LastIndex(st.Path, "/")+1:])
	}
	return strings.Join(p, " ")
}

func versionOf(t *testing.T, item personalItem) uint64 {
	t.Helper()
	parts, err := contentkey.DecodePartsV2(item.Sealed)
	if err != nil || len(parts) != 1 {
		t.Fatal(err)
	}
	return parts[0].KeyVersion
}

var draft = itemDraft{Title: "Planning", Start: "2026-12-20T12:00:00Z", End: "2026-12-20T13:00:00Z"}

func (s *served) write(id, uid string) personalItem {
	s.t.Helper()
	item, err := writeItem(s.t, mustJSON(s.t, s.snapshot(id)), personalItem{UID: uid, Component: "VEVENT"}, draft)
	if err != nil {
		s.t.Fatalf("%s writes: %v", id, err)
	}
	return item
}

func (s *served) reads(id string, item personalItem) bool {
	s.t.Helper()
	v, err := readItem(s.t, mustJSON(s.t, s.snapshot(id)), item)
	return err == nil && v["title"] == "Planning"
}

// The owner stops sharing with one member: their access ends with the first signed write, the
// others get a new key, and what was written before stays readable to those who stay.
func TestStopSharing(t *testing.T) {
	defer wipeAccount()
	s := newServed(t)
	s.shareTo("bob", "editor")
	s.shareTo("carol", "editor")
	before := s.write("alice", "before")
	s.as("bob")
	if !s.reads("bob", before) {
		t.Fatal("a member can't read what the owner wrote")
	}
	s.as("alice")

	all := s.changed("bob", "")
	if ends(all) != "grant calendar" {
		t.Fatalf("steps: %s", ends(all))
	}
	revoke, _ := contentkey.DecodeRecord(stepRecord(t, all[0]))
	if string(revoke.Field("action")) != "revoke" || string(revoke.Field("target ID")) != "bob" {
		t.Fatalf("first record: %s %s", revoke.Field("action"), revoke.Field("target ID"))
	}

	// Interrupted after the first write: everybody who stays reads, nobody writes.
	s.commit(all[:1])
	if m, err := s.mine(); err != nil || m["due"] != true || m["unfinished"] != true || m["name"] == "" {
		t.Fatalf("the owner between the two writes: %v %v", m, err)
	}
	if !s.reads("alice", before) {
		t.Fatal("the owner can't read between the two writes")
	}
	if _, err := writeItem(t, mustJSON(t, s.snapshot("alice")), personalItem{UID: "x", Component: "VEVENT"}, draft); err == nil {
		t.Fatal("the owner wrote under a key the removed member holds")
	}
	s.as("carol")
	if m, err := sharedMetadata([][]byte{mustJSON(t, s.snapshot("carol"))}); err != nil || m.(map[string]any)["writable"] != false || !s.reads("carol", before) {
		t.Fatalf("a member who stays, between the two writes: %v %v", m, err)
	}

	// The next load finishes it: only the key change is left.
	s.as("alice")
	rest := s.changed("", "")
	if ends(rest) != "calendar" {
		t.Fatalf("finishing: %s", ends(rest))
	}
	s.commit(rest)
	if got := s.wraps["bob"]; len(got) != 1 || got[0].Version != 1 {
		t.Fatalf("bob's keys: %d", len(got))
	}
	if m, err := s.mine(); err != nil || m["due"] != false || m["unfinished"] != false {
		t.Fatalf("the owner afterwards: %v %v", m, err)
	}
	after := s.write("alice", "after")
	if versionOf(t, before) != 1 || versionOf(t, after) != 2 {
		t.Fatalf("versions: %d %d", versionOf(t, before), versionOf(t, after))
	}
	if !s.reads("alice", before) || !s.reads("alice", after) {
		t.Fatal("the owner can't read both")
	}
	// The name is under the key bob had: it doesn't count, and the calendar still opens and takes a new one.
	if v, _ := contentkey.CalendarMetaVersion(s.snapshot("alice").Metadata); v != 1 {
		t.Fatalf("the name is under key version %d", v)
	}
	if m, err := s.mine(); err != nil || m["name"] != "" {
		t.Fatalf("a name under the replaced key: %v %v", m, err)
	}
	name, err := sealPersonalMetadata([][]byte{mustJSON(t, s.snapshot("alice")), []byte("Garden")})
	if err != nil {
		t.Fatal(err)
	}
	renamed := s.snapshot("alice")
	renamed.Metadata = wasmBytes(t, name.(js.Value))
	if v, _ := contentkey.CalendarMetaVersion(renamed.Metadata); v != 2 {
		t.Fatalf("the new name is under key version %d", v)
	}
	if m, err := personalMetadata([][]byte{mustJSON(t, renamed)}); err != nil || m.(map[string]any)["name"] != "Garden" {
		t.Fatalf("the new name: %v %v", m, err)
	}
	if again := s.changed("bob", ""); len(again) != 0 {
		t.Fatalf("a repeat wrote %s", ends(again))
	}
	if again := s.changed("", ""); len(again) != 0 {
		t.Fatalf("nothing to finish, yet it wrote %s", ends(again))
	}

	s.as("carol")
	if !s.reads("carol", before) || !s.reads("carol", after) {
		t.Fatal("a member who stays can't read both")
	}
	if item := s.write("carol", "hers"); versionOf(t, item) != 2 {
		t.Fatal("a member who stays writes under the old key")
	}
	s.as("bob")
	snap := s.snapshot("bob")
	if _, err := sharedMetadata([][]byte{mustJSON(t, snap)}); err == nil {
		t.Fatal("the removed member still opens the calendar")
	}
	// Even with the grants from before, the new key isn't among theirs.
	snap.Grants = snap.Grants[:2]
	if _, err := sharedMetadata([][]byte{mustJSON(t, snap)}); err == nil {
		t.Fatal("the removed member opens the calendar with older grants")
	}

	// Shared again, the member gets every key, so nothing of the calendar is missing for them.
	s.as("alice")
	if again := s.shareTo("bob", "reader"); ends(again) != "grant calendar" {
		t.Fatalf("sharing again: %s", ends(again))
	}
	s.as("bob")
	if !s.reads("bob", before) || !s.reads("bob", after) {
		t.Fatal("shared again, the member can't read everything")
	}
	// So does somebody new.
	s.as("alice")
	s.shareTo("dave", "reader")
	s.as("dave")
	if !s.reads("dave", before) || !s.reads("dave", after) {
		t.Fatal("a new member can't read what is under the older key")
	}
}

func stepRecord(t *testing.T, st wireStep) []byte {
	t.Helper()
	var body struct{ Record []byte }
	if err := json.Unmarshal([]byte(st.Body), &body); err != nil {
		t.Fatal(err)
	}
	return body.Record
}

// Going from edit to view needs no new key: a viewer holds it too.
func TestLowerAccess(t *testing.T) {
	defer wipeAccount()
	s := newServed(t)
	s.shareTo("bob", "editor")
	all := s.changed("bob", "reader")
	if ends(all) != "grant" {
		t.Fatalf("steps: %s", ends(all))
	}
	s.commit(all)
	if m, err := s.mine(); err != nil || m["due"] != false {
		t.Fatalf("the owner afterwards: %v %v", m, err)
	}
	if again := s.changed("bob", "reader"); len(again) != 0 {
		t.Fatalf("a repeat wrote %s", ends(again))
	}
	s.as("bob")
	if m, err := sharedMetadata([][]byte{mustJSON(t, s.snapshot("bob"))}); err != nil || m.(map[string]any)["writable"] != false {
		t.Fatalf("the lowered member: %v %v", m, err)
	}
	s.as("alice")
	if up := s.shareTo("bob", "editor"); ends(up) != "grant" {
		t.Fatalf("raising again: %s", ends(up))
	}

	// A share that broke off before the keys went out: lowered, the member gets them as a reader.
	s.shareTo("carol", "editor")
	c := s.cals[cal]
	c.snap.Chain, s.wraps["carol"] = c.snap.Chain[:len(c.snap.Chain)-1], nil
	all = s.changed("carol", "reader")
	if ends(all) != "grant calendar" {
		t.Fatalf("lowering a waiting member: %s", ends(all))
	}
	s.commit(all)
	for _, m := range s.members() {
		if m["account"] == "carol" && (m["role"] != "reader" || m["waiting"] != false) {
			t.Fatalf("lowered while waiting: %v", m)
		}
	}
	s.as("carol")
	if m, err := sharedMetadata([][]byte{mustJSON(t, s.snapshot("carol"))}); err != nil || m.(map[string]any)["writable"] != false {
		t.Fatalf("carol afterwards: %v %v", m, err)
	}
}

// A member's changed key closes the calendar until the owner confirms it. The owner can stop
// sharing with that member instead, or with another one; the unconfirmed one gets no new key.
func TestStopSharingWhileAKeyChangeIsUnconfirmed(t *testing.T) {
	defer wipeAccount()
	s := newServed(t)
	s.shareTo("bob", "editor")
	s.shareTo("carol", "reader")
	before := s.write("alice", "before")
	replace := func(id string) {
		s.who[id] = enrollMember(t, id)
		s.contacts[id] = s.who[id].chains()
		s.pins[id] = []pinSnapshot{{Record: s.who[id].batch.Pins, Sealed: s.who[id].batch.PinsSealed, AccountKeyVersion: 1}}
	}
	replace("carol")
	if _, err := s.mine(); err == nil {
		t.Fatal("open with an unconfirmed member")
	}
	all := s.changed("bob", "")
	if ends(all) != "grant calendar" {
		t.Fatalf("steps: %s", ends(all))
	}
	s.commit(all)
	if got := s.wraps["carol"]; len(got) != 1 {
		t.Fatalf("the unconfirmed member got a key: %d", len(got))
	}
	members := s.members()
	if len(members) != 1 || members[0]["account"] != "carol" || members[0]["waiting"] != true || members[0]["email"] != "carol@example.test" || members[0]["role"] != "reader" {
		t.Fatalf("members: %v", members)
	}

	// Confirmed, the member gets every key again on the next load.
	r := &received{who: s.m, pins: s.owner.pins}
	out := invokeAccount(t, confirmContact, mustJSON(t, confirmRequest{Binding: strings.Repeat("e", 64), Pins: r.pins, Account: "carol",
		Contact: s.contacts["carol"], Head: servedHead(t, s.contacts["carol"])}))
	if out["error"] != nil {
		t.Fatalf("confirm: %v", out)
	}
	s.commit(steps(t, out))
	if m, err := s.mine(); err != nil || m["due"] != false || m["unfinished"] != true {
		t.Fatalf("after the confirmation: %v %v", m, err)
	}
	s.commit(s.changed("", ""))
	if m, err := s.mine(); err != nil || m["unfinished"] != false {
		t.Fatalf("after finishing: %v %v", m, err)
	}
	if members := s.members(); members[0]["waiting"] != false {
		t.Fatalf("still waiting: %v", members)
	}
	s.as("carol")
	if !s.reads("carol", before) {
		t.Fatal("the confirmed member can't read what was there")
	}

	// A confirmed change alone, with nobody removed, also replaces the key their old device had.
	s.as("alice")
	replace("carol")
	out = invokeAccount(t, confirmContact, mustJSON(t, confirmRequest{Binding: strings.Repeat("e", 64), Pins: s.owner.pins, Account: "carol",
		Contact: s.contacts["carol"], Head: servedHead(t, s.contacts["carol"])}))
	s.commit(steps(t, out))
	if m, err := s.mine(); err != nil || m["due"] != true {
		t.Fatalf("a replaced key: %v %v", m, err)
	}
	all = s.changed("", "")
	if ends(all) != "calendar calendar" {
		t.Fatalf("replacing the key: %s", ends(all))
	}
	s.commit(all)
	s.as("carol")
	if !s.reads("carol", before) {
		t.Fatal("the member with a replaced key can't read what was there")
	}

	// Stopping with the changed member themselves opens the calendar again without a confirmation.
	s.as("alice")
	replace("carol")
	if _, err := s.mine(); err == nil {
		t.Fatal("open with an unconfirmed member")
	}
	s.commit(s.changed("carol", ""))
	if m, err := s.mine(); err != nil || m["due"] != false || len(s.targets()) != 0 {
		t.Fatalf("after stopping with the changed member: %v %v %v", m, err, s.targets())
	}
	if !s.reads("alice", before) {
		t.Fatal("the owner can't read what was there")
	}

	// While one member is unconfirmed, a new key is made, and older ones go to nobody.
	s.shareTo("dave", "reader")
	s.shareTo("erin", "reader")
	replace("dave")
	s.commit(steps(t, invokeAccount(t, confirmContact, mustJSON(t, confirmRequest{Binding: strings.Repeat("e", 64), Pins: s.owner.pins, Account: "dave",
		Contact: s.contacts["dave"], Head: servedHead(t, s.contacts["dave"])}))))
	replace("erin")
	if all := s.changed("", ""); ends(all) != "calendar" {
		t.Fatalf("with an unconfirmed member: %s", ends(all))
	}
}

func (s *served) members() []map[string]any {
	s.t.Helper()
	snap := s.snapshot("alice")
	out, err := calendarMembers([][]byte{mustJSON(s.t, membersRequest{Calendar: snap, Grants: snap.Grants, Contacts: snap.Contacts})})
	if err != nil {
		s.t.Fatal(err)
	}
	var got []map[string]any
	for _, m := range out.([]any) {
		got = append(got, m.(map[string]any))
	}
	return got
}

// A member whose account is gone has no chains any more: they are left without a key, once.
func TestKeyChangeWithoutAGoneMember(t *testing.T) {
	defer wipeAccount()
	s := newServed(t)
	s.shareTo("bob", "reader")
	delete(s.contacts, "bob")
	if m, err := s.mine(); err != nil || m["due"] != true {
		t.Fatalf("a gone member: %v %v", m, err)
	}
	s.commit(s.changed("", ""))
	if m, err := s.mine(); err != nil || m["unfinished"] != false {
		t.Fatalf("after the key change: %v %v", m, err)
	}
	if got := s.members(); len(got) != 1 || got[0]["waiting"] != true {
		t.Fatalf("members: %v", got)
	}
	s.commit(s.changed("bob", ""))
	if got := s.members(); len(got) != 0 {
		t.Fatalf("members: %v", got)
	}
}

// namedBy has a member seal a name under the key they hold and the server store it, which it refuses
// from a member but could do all the same.
func (s *served) namedBy(id, name string) {
	s.t.Helper()
	s.as(id)
	c, err := activeAccount.OpenCollection(s.snapshot(id))
	if err != nil {
		s.t.Fatal(err)
	}
	if s.cals[cal].snap.Metadata, err = c.Key.SealCalendarMeta("org-a", name, ""); err != nil {
		s.t.Fatal(err)
	}
	s.as("alice")
}

// Which name goes with a new key: by itself only one nobody else could have sealed, otherwise the one the
// owner confirmed. A name never keeps the key from being replaced.
func TestNameWithANewKey(t *testing.T) {
	defer wipeAccount()
	damaged := func(s *served) {
		name := slices.Clone(s.cals[cal].snap.Metadata)
		name[len(name)-1] ^= 1
		s.cals[cal].snap.Metadata = name
	}
	theirs := func(s *served) { s.namedBy("bob", "Theirs") }
	for _, c := range []struct {
		name    string
		served  func(*served)
		confirm string
		want    string
	}{
		{"nobody asked the owner", func(*served) {}, "", ""},
		{"a member's name", theirs, "", ""},
		{"confirmed", func(*served) {}, "Work", "Work"},
		{"confirmed over a member's name", theirs, "Work", "Work"},
		{"confirmed over a damaged name", damaged, "Work", "Work"},
		{"confirmed while a member's key change is unconfirmed", func(s *served) { s.contacts["carol"] = enrollMember(t, "carol").chains() }, "Work", "Work"},
		{"confirmed while the newest key doesn't open here", func(s *served) {
			w := &s.wraps["alice"][0]
			w.WrappedSeed = slices.Clone(w.WrappedSeed)
			w.WrappedSeed[9] ^= 1
		}, "Work", "Work"},
		{"a blank name", func(*served) {}, " ", ""},
		{"two lines", func(*served) {}, "a\nb", ""},
		{"too long", func(*served) {}, strings.Repeat("a", 256), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newServed(t)
			s.shareTo("bob", "editor")
			s.shareTo("carol", "reader")
			carol := s.contacts["carol"]
			c.served(s)
			s.confirm = c.confirm
			all := s.changed("bob", "")
			if ends(all) != "grant calendar" {
				t.Fatalf("steps: %s", ends(all))
			}
			s.commit(all)
			s.contacts["carol"] = carol
			if m, err := s.mine(); err != nil || m["name"] != c.want || m["due"] != false {
				t.Fatalf("afterwards: %v %v, want the name %q", m, err, c.want)
			}
		})
	}

	// Never shared: nobody else could have named it.
	s := newServed(t)
	for _, want := range []string{"Calendar", ""} {
		if want == "" {
			damaged(s)
		}
		out := s.change("", "", true)
		if out["error"] != nil {
			t.Fatal(out)
		}
		s.commit(steps(t, out))
		if m, err := s.mine(); err != nil || m["name"] != want {
			t.Fatalf("an unshared calendar: %v %v, want %q", m, err, want)
		}
	}
}

func TestChangeAccessRefuses(t *testing.T) {
	defer wipeAccount()
	s := newServed(t)
	s.shareTo("bob", "reader")
	for name, out := range map[string]map[string]any{
		"the owner":      s.change("alice", "", false),
		"a higher role":  s.change("bob", "editor", false),
		"a role for all": s.change("", "reader", false),
	} {
		if out["error"] == nil {
			t.Errorf("%s: %v", name, out)
		}
	}
	// Somebody who has no access: nothing to end, and never a new grant.
	for _, role := range []string{"", "reader"} {
		if got := s.changed("mallory", role); len(got) != 0 {
			t.Errorf("a stranger, role %q: %s", role, ends(got))
		}
	}
	// The server may ask for a key change the records don't call for.
	out := s.change("", "", true)
	if out["error"] != nil || ends(steps(t, out)) != "calendar" {
		t.Fatalf("asked for: %v", out)
	}
	// A damaged older key closes what is under it, never the calendar.
	before := s.write("alice", "before")
	s.commit(steps(t, out))
	after := s.write("alice", "after")
	snap := s.snapshot("alice")
	snap.Older[0].WrappedSeed = slices.Clone(snap.Older[0].WrappedSeed)
	snap.Older[0].WrappedSeed[9] ^= 1
	if _, err := readItem(t, mustJSON(t, snap), after); err != nil {
		t.Fatalf("the newest key: %v", err)
	}
	if _, err := readItem(t, mustJSON(t, snap), before); err == nil {
		t.Fatal("opened with a damaged key")
	}
	// The newest key must be the chain's: an older one alone opens nothing.
	snap = s.snapshot("alice")
	snap.WrapRecord, snap.WrappedSeed, snap.Older = snap.Older[0].WrapRecord, snap.Older[0].WrappedSeed, nil
	if _, err := personalMetadata([][]byte{mustJSON(t, snap)}); err == nil {
		t.Fatal("opened with an older key as the newest")
	}
	// Whoever signed a key record is needed to verify it, also without access; nobody else is.
	ids, err := grantTargets([][]byte{[]byte("[]"), mustJSON(t, [][]byte{s.m.batch.Calendar.Create, s.who["bob"].batch.Calendar.Create})})
	if err != nil || ids != "bob" {
		t.Fatalf("a record's signer: %v %v", ids, err)
	}
	// A calendar a group has too: this browser can't give the group a new key, so it changes nothing.
	c := s.cals[cal]
	last, err := contentkey.DecodeRecord(c.grants[len(c.grants)-1])
	if err != nil {
		t.Fatal(err)
	}
	prev, err := contentkey.EncodeHashes(last.Hash())
	if err != nil {
		t.Fatal(err)
	}
	group, err := contentkey.NewRecord(contentkey.TypeGrant, "org-a", []byte(cal), []byte(strconv.FormatUint(last.FieldInt("grant sequence")+1, 10)), prev,
		[]byte("grant"), []byte("group"), []byte("team"), []byte("reader"), make([]byte, 32), last.Field("cutoffs"), last.Field("cutoffs"))
	if err != nil {
		t.Fatal(err)
	}
	dev, err := activeAccount.device()
	if err != nil {
		t.Fatal(err)
	}
	if err := group.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: "alice", Version: dev.DeviceID}, dev.DeviceSign); err != nil {
		t.Fatal(err)
	}
	kept := c.grants
	c.grants = append(slices.Clone(kept), group.Encode())
	for _, target := range []string{"bob", ""} { // the second has nothing to write, and still says so
		if out := s.change(target, "", false); out["error"] == nil {
			t.Fatalf("a calendar a group has, target %q: %v", target, out)
		}
	}
	c.grants = kept
	// Bob can't change access to alice's calendar.
	s.as("bob")
	snap = s.snapshot("bob")
	if out := invokeAccount(t, changeAccess, mustJSON(t, accessRequest{Binding: strings.Repeat("d", 64), Calendar: snap, Grants: snap.Grants,
		Pins: s.pins["bob"], Contacts: snap.Contacts, Target: "carol"})); out["error"] == nil {
		t.Fatalf("a member changed access: %v", out)
	}
}

// A share after a stop that broke off makes the new key first: nobody new gets the one the removed
// member holds as the newest.
func TestShareFinishesAnInterruptedStop(t *testing.T) {
	defer wipeAccount()
	s := newServed(t)
	s.shareTo("bob", "editor")
	s.commit(s.changed("bob", "")[:1])
	if all := s.shareTo("carol", "editor"); ends(all) != "pins grant calendar calendar" {
		t.Fatalf("steps: %s", ends(all))
	}
	if m, err := s.mine(); err != nil || m["due"] != false || m["unfinished"] != false {
		t.Fatalf("after the share: %v %v", m, err)
	}
	if len(s.wraps["bob"]) != 1 || len(s.wraps["carol"]) != 2 {
		t.Fatalf("keys: bob %d, carol %d", len(s.wraps["bob"]), len(s.wraps["carol"]))
	}
}

// A server that serves the records as they were before somebody's access ended is refused by a browser
// that saw the end: every signature in them holds, so only what the browser remembers tells.
func TestOlderGrantsAreRefused(t *testing.T) {
	defer wipeAccount()
	s := newServed(t)
	if out, err := s.mine(); err != nil || out["grant"] != nil {
		t.Fatalf("a calendar never shared: %v %v", out, err)
	}
	unshared := s.snapshot("alice")
	seen := func(all []wireStep) []byte {
		t.Helper()
		var mark *wireMark
		for _, st := range all {
			if strings.HasSuffix(st.Path, "/grant") != (st.Grant != nil) {
				t.Fatalf("%s names the record %v", st.Path, st.Grant)
			}
			if st.Grant != nil {
				mark = st.Grant
			}
		}
		grants := s.cals[cal].grants
		r, _ := contentkey.DecodeRecord(grants[len(grants)-1])
		if h := r.Hash(); mark == nil || mark.Calendar != cal || mark.Sequence != uint64(len(grants)) || !slices.Equal(mark.Hash, h[:]) {
			t.Fatalf("marked %+v of %d grants", mark, len(grants))
		}
		return mark.Hash
	}
	s.shareTo("bob", "editor")
	shared := seen(s.shareTo("carol", "editor"))
	before := *s.cals[cal]
	was := map[string]personalSnapshot{"alice": s.snapshot("alice"), "carol": s.snapshot("carol")}
	stop := s.changed("bob", "")
	s.commit(stop)
	stopped := seen(stop)

	open := func(id string, snap personalSnapshot, mark []byte) (map[string]any, error) {
		t.Helper()
		snap.SeenGrant = mark
		fn := sharedMetadata
		if id == "alice" {
			fn = personalMetadata
		}
		out, err := fn([][]byte{mustJSON(t, snap)})
		if err != nil {
			return nil, err
		}
		return out.(map[string]any), nil
	}
	for _, id := range []string{"alice", "carol"} {
		s.as(id)
		now := s.snapshot(id)
		for name, mark := range map[string][]byte{"none": nil, "an older record": shared, "the newest": stopped} {
			out, err := open(id, now, mark)
			if err != nil {
				t.Fatalf("%s, who saw %s: %v", id, name, err)
			}
			if got := out["grant"].(map[string]any); got["sequence"] != float64(3) || got["hash"] != base64.StdEncoding.EncodeToString(stopped) {
				t.Errorf("%s is told of %v", id, got)
			}
		}
		if _, err := open(id, was[id], shared); err != nil {
			t.Errorf("%s, before the stop: %v", id, err)
		}
		none := now
		none.Grants = nil
		for name, c := range map[string]struct {
			snap personalSnapshot
			mark []byte
		}{"the records from before": {was[id], stopped}, "no grants": {none, stopped}, "half a mark": {now, stopped[:16]}} {
			if _, err := open(id, c.snap, c.mark); err == nil {
				t.Errorf("%s: %s opened", id, name)
			}
		}
	}

	// The calendar as it was before anybody had access is older too.
	s.as("alice")
	if _, err := open("alice", unshared, nil); err != nil {
		t.Errorf("never shared, as far as this browser knows: %v", err)
	}
	if _, err := open("alice", unshared, stopped); err == nil {
		t.Error("the calendar from before its first share opened")
	}

	// Nothing is signed or listed on older records either.
	*s.cals[cal] = before
	mark := func(on bool) personalSnapshot {
		snap := was["alice"]
		snap.Grants, snap.Contacts = nil, nil
		if on {
			snap.SeenGrant = stopped
		}
		return snap
	}
	contacts := s.contactsOf([]string{"bob", "carol"})
	for name, ask := range map[string]func(personalSnapshot) map[string]any{
		"a share": func(c personalSnapshot) map[string]any {
			return invokeAccount(t, shareCalendar, mustJSON(t, shareRequest{Binding: strings.Repeat("d", 64), Calendar: c, Grants: before.grants,
				Pins: s.owner.pins, Contacts: contacts, Target: "carol", Role: "editor", Email: "carol@example.test"}))
		},
		"a change": func(c personalSnapshot) map[string]any {
			return invokeAccount(t, changeAccess, mustJSON(t, accessRequest{Binding: strings.Repeat("d", 64), Calendar: c, Grants: before.grants,
				Pins: s.owner.pins, Contacts: contacts, Target: "carol", Role: "reader"}))
		},
	} {
		if out := ask(mark(false)); out["error"] != nil {
			t.Fatalf("%s without a mark: %v", name, out)
		}
		if out := ask(mark(true)); out["error"] == nil {
			t.Errorf("%s went through on older records", name)
		}
	}
	list := func(c personalSnapshot) error {
		_, err := calendarMembers([][]byte{mustJSON(t, membersRequest{Calendar: c, Grants: before.grants, Contacts: contacts})})
		return err
	}
	if err := list(mark(false)); err != nil {
		t.Fatal(err)
	}
	if list(mark(true)) == nil {
		t.Error("members listed from older records")
	}
}

// A calendar that doesn't open still tells which verified grant record is its newest, so the one that ended
// somebody's access isn't forgotten because it did.
func TestGrantHeadOfAClosedCalendar(t *testing.T) {
	defer wipeAccount()
	s := newServed(t)
	ask := func(snap personalSnapshot) any {
		t.Helper()
		switch out := invokeAccount(t, grantHead, mustJSON(t, snap)); {
		case out == nil:
			return nil
		case out["error"] != nil:
			return "refused"
		default:
			return fmt.Sprint(out["sequence"], " ", out["hash"])
		}
	}
	head := func(records [][]byte) string {
		r, err := contentkey.DecodeRecord(records[len(records)-1])
		if err != nil {
			t.Fatal(err)
		}
		h := r.Hash()
		return fmt.Sprint(len(records), " ", base64.StdEncoding.EncodeToString(h[:]))
	}
	if got := ask(s.snapshot("alice")); got != nil {
		t.Fatalf("a calendar never shared: %v", got)
	}
	s.shareTo("bob", "editor")
	s.shareTo("carol", "editor")
	older := s.snapshot("bob")
	s.as("bob") // accepts alice while she shares with him
	s.as("alice")
	stopped, other := s.changed("bob", ""), s.changed("carol", "")
	fork := append(slices.Clone(s.cals[cal].grants), grantIn(t, stopped), grantIn(t, other))
	s.commit(stopped)
	want := head(s.cals[cal].grants)

	// Bob's access ended: the calendar stays closed to him, and he learns by which record.
	s.who["bob"].unlock(t)
	if _, err := loadPins([][]byte{mustJSON(t, s.pins["bob"])}); err != nil {
		t.Fatal(err)
	}
	closed := s.snapshot("bob")
	if _, err := sharedMetadata([][]byte{mustJSON(t, closed)}); err == nil {
		t.Fatal("a calendar opened to somebody whose access ended")
	}
	if got := ask(closed); got != want {
		t.Errorf("somebody removed is told of %v, want %s", got, want)
	}
	r, _ := contentkey.DecodeRecord(s.cals[cal].grants[2])
	h := r.Hash()
	older.SeenGrant = h[:]
	if got := ask(older); got != "refused" {
		t.Errorf("older records than were seen: %v", got)
	}

	for _, id := range []string{"carol", "alice"} {
		s.as(id)
		bare := s.snapshot(id)
		bare.WrapRecord, bare.WrappedSeed, bare.Older, bare.Metadata = nil, nil, nil, nil
		if got := ask(bare); got != want {
			t.Errorf("%s, without a key or a name, is told of %v, want %s", id, got, want)
		}
		// A record that doesn't verify hides none that does, and never counts.
		damaged := bytes.Clone(s.cals[cal].grants[2])
		damaged[len(damaged)-1] ^= 1
		more := bare
		more.Grants = append(slices.Clone(bare.Grants), damaged)
		if got := ask(more); got != want {
			t.Errorf("%s, with a damaged record, is told of %v, want %s", id, got, want)
		}
		more.Grants = fork
		if got := ask(more); got != nil {
			t.Errorf("%s, with two newest records, is told of %v", id, got)
		}
		more.Grants = nil
		if got := ask(more); got != nil {
			t.Errorf("%s, without records, is told of %v", id, got)
		}
	}

	// Only an owner this account confirmed counts, under the identity it confirmed.
	s.as("carol")
	swapped := s.snapshot("carol")
	swapped.Contacts = map[string]contactChains{"alice": enrollMember(t, "alice").chains()}
	if got := ask(swapped); got != nil {
		t.Errorf("an owner with another identity: %v", got)
	}
	s.who["bob"].unlock(t)
	if got := ask(s.snapshot("bob")); got != nil {
		t.Errorf("an owner never accepted: %v", got)
	}
}

// grantIn is the grant record among signed steps.
func grantIn(t *testing.T, all []wireStep) []byte {
	t.Helper()
	for _, st := range all {
		if strings.HasSuffix(st.Path, "/grant") {
			var body struct{ Record []byte }
			if err := json.Unmarshal([]byte(st.Body), &body); err != nil {
				t.Fatal(err)
			}
			return body.Record
		}
	}
	t.Fatal("no grant record")
	return nil
}
