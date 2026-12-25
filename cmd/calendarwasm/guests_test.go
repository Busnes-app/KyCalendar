//go:build js && wasm

package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"syscall/js"
	"testing"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/clientitip"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// guest is one person's browser, and what the server keeps for them: their pins, their copy of the one
// event these tests are about and the inbox. Whoever acts is unlocked first, as after a reload.
type guest struct {
	t      *testing.T
	town   *town
	m      *member
	pins   []pinSnapshot
	stored personalItem
	inbox  []inboxItem
	n      int
}

// town is who the server serves to everybody. Only people in it have keys.
type town struct {
	people map[string]*guest
	served map[string]contactChains
	// named is whom the directory names for an address, where it isn't the account of that ID.
	named map[string]string
}

const lunch = "lunch"

func newTown(t *testing.T, ids ...string) *town {
	t.Helper()
	w := &town{people: map[string]*guest{}, served: map[string]contactChains{}, named: map[string]string{}}
	for _, id := range ids {
		w.join(t, enrollMember(t, id))
	}
	return w
}

func (w *town) join(t *testing.T, m *member) *guest {
	g := &guest{t: t, town: w, m: m, pins: []pinSnapshot{{Record: m.batch.Pins, Sealed: m.batch.PinsSealed, AccountKeyVersion: 1}},
		stored: personalItem{UID: lunch, Component: ical.CompEvent}}
	w.people[m.id], w.served[m.id] = g, m.chains()
	return g
}

func (g *guest) signIn() {
	g.t.Helper()
	if activeAccount.Account == g.m.id && activeAccount.SafetyNumber != "" {
		return
	}
	wipeAccount()
	if out := invokeAccount(g.t, unlockAccount, mustJSON(g.t, g.m.snapshot(g.pins)), g.m.payload); out["error"] != nil {
		g.t.Fatalf("%s: unlock: %v", g.m.id, out["error"])
	}
}

// try runs op on the stored event as g, and stores nothing.
func (g *guest) try(op func([][]byte) (any, error), r guestRequest) map[string]any {
	g.t.Helper()
	g.signIn()
	r.Binding, r.Pins = strings.Repeat("a", 64), g.pins
	if r.Contacts == nil {
		r.Contacts = map[string]contactChains{}
		for id, c := range g.town.served {
			if id != g.m.id {
				r.Contacts[id] = c
			}
		}
	}
	if r.Named == nil {
		r.Named = map[string]string{}
		for id := range r.Contacts {
			r.Named[id+"@example.test"] = id
		}
		maps.Copy(r.Named, g.town.named)
	}
	return invokeAccount(g.t, op, mustJSON(g.t, ownSnapshot(g.m)), mustJSON(g.t, g.stored), mustJSON(g.t, r))
}

// do is try, and then what the server does with the answer: it takes the pins, the event and the
// messages. pins is how many pin writes there must be.
func (g *guest) do(op func([][]byte) (any, error), r guestRequest, pins int) guestBody {
	g.t.Helper()
	out := g.try(op, r)
	raw, ok := out["body"].(string)
	if !ok {
		g.t.Fatalf("%s: %v", g.m.id, out)
	}
	s := steps(g.t, out)
	if len(s) != pins {
		g.t.Fatalf("%s: %d pin writes, want %d", g.m.id, len(s), pins)
	}
	for _, st := range s {
		var b struct{ Record, Sealed []byte }
		if err := json.Unmarshal([]byte(st.Body), &b); err != nil || st.Path != pinsPath || st.Proof == "" {
			g.t.Fatalf("pin write %+v", st)
		}
		g.pins = append(g.pins, pinSnapshot{Record: b.Record, Sealed: b.Sealed, AccountKeyVersion: 1})
	}
	var body guestBody
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		g.t.Fatal(err)
	}
	if err := skeleton.ValidateV2([]byte(body.Skeleton)); err != nil || strings.Contains(raw, "SECRET") || strings.Contains(body.Skeleton, "X-KY") {
		g.t.Fatalf("%s: the request says too much: %v\n%s", g.m.id, err, body.Skeleton)
	}
	g.stored.Skeleton, g.stored.Sealed = body.Skeleton, body.Sealed
	if body.FoldInboxID != "" {
		g.drop(body.FoldInboxID)
	}
	for _, m := range body.Messages {
		id, _, _ := strings.Cut(strings.TrimPrefix(m.Recipient, "mailto:"), "@")
		if to := g.town.people[id]; to != nil {
			to.n++
			to.inbox = append(to.inbox, inboxItem{ID: fmt.Sprintf("%s-%d", id, to.n), Method: m.Method, Skeleton: m.Skeleton, Record: m.EnvelopeRecord, Sealed: m.Sealed})
		}
	}
	return body
}

func (g *guest) drop(id string) {
	g.inbox = slices.DeleteFunc(g.inbox, func(i inboxItem) bool { return i.ID == id })
}

// newest is a request about g's newest message.
func (g *guest) newest(r guestRequest) guestRequest {
	g.t.Helper()
	if len(g.inbox) == 0 {
		g.t.Fatalf("%s has no message", g.m.id)
	}
	r.Inbox = g.inbox[len(g.inbox)-1]
	return r
}

// file files g's newest message by itself, as an open calendar does.
func (g *guest) file() {
	g.t.Helper()
	g.do(fileInboxItem, g.newest(guestRequest{Auto: true}), 0)
}

func (g *guest) view() map[string]any {
	g.t.Helper()
	g.signIn()
	out := invokeAccount(g.t, readPersonalItem, mustJSON(g.t, ownSnapshot(g.m)), mustJSON(g.t, g.stored))
	if out["error"] != nil {
		g.t.Fatalf("%s: read: %v", g.m.id, out["error"])
	}
	return out
}

func (g *guest) meeting() map[string]any {
	g.t.Helper()
	m, ok := g.view()["meeting"].(map[string]any)
	if !ok {
		g.t.Fatalf("%s: no meeting", g.m.id)
	}
	return m
}

// guestOf is the organizer's line about one guest.
func (g *guest) guestOf(id string) map[string]any {
	g.t.Helper()
	for _, v := range g.meeting()["guests"].([]any) {
		if m := v.(map[string]any); m["address"] == id+"@example.test" {
			return m
		}
	}
	g.t.Fatalf("%s isn't a guest of %s", id, g.m.id)
	return nil
}

func is(t *testing.T, what string, m map[string]any, want map[string]any) {
	t.Helper()
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s: %s is %v, want %v", what, k, m[k], v)
		}
	}
}

// In UTC: a call through syscall/js can't read the time zone files.
func lunchAt(hour int, title string) json.RawMessage {
	return fmt.Appendf(nil, `{"title":%q,"location":"SECRET room","description":"","start":"2026-12-14T%02d:00:00Z","end":"2026-12-14T%02d:30:00Z","all_day":false,"zone":"UTC","repeat":{"freq":""}}`, title, hour, hour)
}

func edited(fields json.RawMessage) json.RawMessage {
	return fmt.Appendf(nil, `{"scope":"all","fields":%s}`, fields)
}

func at(ids ...string) []string {
	for i, id := range ids {
		ids[i] = id + "@example.test"
	}
	return ids
}

// Two browsers and what lies between them: an invitation, an answer, a new time, a late answer to the
// old one, a removal of the event by its guest, and the end.
func TestGuestsRoundTrip(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice, bob := w.people["alice"], w.people["bob"]
	body := alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob", "dave"), NotTold: at("dave")}, 1)
	if len(body.Messages) != 1 || len(body.NotTold) != 1 || body.NotTold[0].Recipient != "mailto:dave@example.test" || body.GuestsUnchanged {
		t.Fatalf("invitation: %d messages, not told %v", len(body.Messages), body.NotTold)
	}
	is(t, "the organizer", alice.meeting(), map[string]any{"mine": true, "ended": false, "organizer": "alice@example.test"})
	is(t, "bob, invited", alice.guestOf("bob"), map[string]any{"answer": "", "delivered": false, "behind": ""})
	is(t, "dave, left out", alice.guestOf("dave"), map[string]any{"behind": clientitip.BehindNever})

	// The first word from alice: bob sees who she is and what she writes, and decides.
	got := bob.try(openInboxItem, bob.newest(guestRequest{}))
	is(t, "the invitation", got, map[string]any{"kind": "invitation", "trust": clientcore.TrustNew, "outcome": clientitip.InvitationNew, "organizer": "alice@example.test", "timesOnly": false})
	is(t, "its event", got["event"].(map[string]any), map[string]any{"title": "SECRET lunch", "location": "SECRET room", "series_start": "2026-12-14T09:00:00Z"})
	bob.signIn()
	if head := got["from"].(map[string]any); head["account"] != "alice" || head["email"] != "alice@example.test" || len(head["safetyNumber"].(string)) < 20 {
		t.Fatalf("from: %v", head)
	}
	if out := bob.try(fileInboxItem, bob.newest(guestRequest{Auto: true})); out["ask"] != true || out["body"] != nil {
		t.Fatalf("filed a stranger's invitation by itself: %v", out)
	}
	body = bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), 1)
	if len(body.Messages) != 1 || body.Messages[0].Method != "REPLY" || body.FoldInboxID == "" || len(bob.inbox) != 0 {
		t.Fatalf("answer: %+v", body)
	}
	is(t, "bob's copy", bob.meeting(), map[string]any{"mine": false, "answer": "ACCEPTED", "signed_by": "alice"})
	is(t, "bob's text", bob.view(), map[string]any{"title": "SECRET lunch", "editable": false})

	is(t, "the answer", alice.try(openInboxItem, alice.newest(guestRequest{})), map[string]any{"kind": "answer", "trust": clientcore.TrustKnown, "guest": "bob@example.test", "answer": "ACCEPTED", "old": false})
	body = alice.do(fileInboxItem, alice.newest(guestRequest{Auto: true, Delivered: []string{body.Messages[0].MessageID}}), 0)
	if !body.GuestsUnchanged || len(body.Messages)+len(body.NotTold) != 0 {
		t.Fatalf("filing an answer tells somebody: %+v", body)
	}
	is(t, "bob, coming", alice.guestOf("bob"), map[string]any{"answer": "ACCEPTED", "answer_is_old": false})

	// Another text keeps the answer; another time asks again.
	alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(9, "SECRET soup")), Guests: at("bob", "dave"), NotTold: at("dave")}, 0)
	is(t, "bob after a new text", alice.guestOf("bob"), map[string]any{"answer": "ACCEPTED", "answer_is_old": false})
	bob.file()
	is(t, "bob's new text", bob.view(), map[string]any{"title": "SECRET soup"})
	is(t, "bob's answer stays", bob.meeting(), map[string]any{"answer": "ACCEPTED"})
	bob.do(answerGuests, guestRequest{Answer: "TENTATIVE"}, 0)
	late := alice.newest(guestRequest{Auto: true})
	alice.drop(late.Inbox.ID)
	alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(11, "SECRET soup")), Guests: at("bob", "dave"), NotTold: at("dave")}, 0)
	alice.do(fileInboxItem, late, 0)
	is(t, "bob, late", alice.guestOf("bob"), map[string]any{"answer": "TENTATIVE", "answer_is_old": true})
	bob.file()
	is(t, "bob's new time", bob.view(), map[string]any{"series_start": "2026-12-14T11:00:00Z"})
	is(t, "bob is asked again", bob.meeting(), map[string]any{"answer": "NEEDS-ACTION"})

	// bob takes it off his calendar, which is a no.
	bob.do(answerGuests, guestRequest{Remove: true}, 0)
	is(t, "bob's mark", bob.meeting(), map[string]any{"mark": true, "ended": true})
	if v := bob.view(); v["title"] != "" || v["location"] != "" {
		t.Fatalf("the mark keeps text: %v", v)
	}
	alice.file()
	is(t, "bob, not coming", alice.guestOf("bob"), map[string]any{"answer": "DECLINED", "answer_is_old": false})

	// alice's next change doesn't bring it back; bob can.
	alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(12, "SECRET soup")), Guests: at("bob", "dave"), NotTold: at("dave")}, 0)
	if out := bob.try(fileInboxItem, bob.newest(guestRequest{Auto: true})); out["ask"] != true {
		t.Fatalf("a removed event came back: %v", out)
	}
	is(t, "again", bob.try(openInboxItem, bob.newest(guestRequest{})), map[string]any{"outcome": clientitip.InvitationAgain})
	bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED", Quiet: true}), 0)
	is(t, "bob again", bob.meeting(), map[string]any{"answer": "ACCEPTED", "ended": false})

	// Called off: bob's copy keeps its text, alice's event takes no more changes, and leaves a mark.
	body = alice.do(saveGuests, guestRequest{Cancel: true}, 0)
	if len(body.Messages) != 1 || body.Messages[0].Method != "CANCEL" || strings.Contains(body.Messages[0].Skeleton, "dave") {
		t.Fatalf("called off: %+v", body.Messages)
	}
	bob.file()
	is(t, "bob, called off", bob.meeting(), map[string]any{"ended": true, "mark": false})
	is(t, "bob's text stays", bob.view(), map[string]any{"title": "SECRET soup"})
	if out := alice.try(saveGuests, guestRequest{Edit: edited(lunchAt(13, "x")), Guests: at("bob")}); out["problem"] != "event_ended" {
		t.Fatalf("changed what was called off: %v", out)
	}
	alice.do(discardGuests, guestRequest{}, 0)
	is(t, "alice's mark", alice.meeting(), map[string]any{"mark": true, "mine": true})
}

// repeating is fields with a rule of the editor's.
func repeating(fields json.RawMessage, repeat string) json.RawMessage {
	return json.RawMessage(strings.Replace(string(fields), `{"freq":""}`, repeat, 1))
}

// A repeating event is one event with one answer: saved, answered, changed and called off whole.
func TestGuestsSeries(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice, bob := w.people["alice"], w.people["bob"]
	weekly := repeating(lunchAt(9, "SECRET lunch"), `{"freq":"weekly","weekdays":["MO","WE"]}`)
	alice.do(saveGuests, guestRequest{Fields: weekly, Guests: at("bob")}, 1)
	got := bob.try(openInboxItem, bob.newest(guestRequest{}))["event"].(map[string]any)
	if r := got["repeat"].(map[string]any); r["freq"] != "weekly" || len(r["weekdays"].([]any)) != 2 || got["rule"] != "FREQ=WEEKLY;BYDAY=MO,WE" || got["last_end"] != nil {
		t.Fatalf("what bob is asked: %v", got)
	}
	bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), 1)
	alice.file()
	is(t, "bob, coming to all", alice.guestOf("bob"), map[string]any{"answer": "ACCEPTED", "answer_is_old": false})

	// Another text keeps the answer, another day asks again.
	alice.do(saveGuests, guestRequest{Edit: edited(repeating(lunchAt(9, "SECRET soup"), `{"freq":"weekly","weekdays":["MO","WE"]}`)), Guests: at("bob")}, 0)
	bob.file()
	is(t, "a new text", bob.meeting(), map[string]any{"answer": "ACCEPTED"})
	// The form sends a rule it can't show as "custom", which changes nothing.
	alice.do(saveGuests, guestRequest{Edit: edited(repeating(lunchAt(9, "SECRET stew"), `{"freq":"custom"}`)), Guests: at("bob")}, 0)
	bob.file()
	is(t, "the rule kept", bob.meeting(), map[string]any{"answer": "ACCEPTED"})
	is(t, "the rule kept", bob.view(), map[string]any{"title": "SECRET stew", "rule": "FREQ=WEEKLY;BYDAY=MO,WE"})
	alice.do(saveGuests, guestRequest{Edit: edited(repeating(lunchAt(9, "SECRET stew"), `{"freq":"weekly","weekdays":["MO"]}`)), Guests: at("bob")}, 0)
	bob.file()
	is(t, "another rule", bob.meeting(), map[string]any{"answer": "NEEDS-ACTION"})
	is(t, "another rule", bob.view(), map[string]any{"rule": "FREQ=WEEKLY;BYDAY=MO"})
	bob.do(answerGuests, guestRequest{Answer: "DECLINED"}, 0)
	alice.file()

	body := alice.do(saveGuests, guestRequest{Cancel: true}, 0)
	if len(body.Messages) != 1 || body.Messages[0].Method != "CANCEL" {
		t.Fatalf("called off: %+v", body.Messages)
	}
	bob.file()
	is(t, "called off", bob.meeting(), map[string]any{"ended": true})
	bob.do(answerGuests, guestRequest{Remove: true}, 0)
	is(t, "bob's mark", bob.meeting(), map[string]any{"mark": true})
	if v := bob.view(); v["rule"] != nil || v["title"] != "" {
		t.Fatalf("the mark says how it repeated: %v", v)
	}
}

func only(date string, fields json.RawMessage) json.RawMessage {
	return fmt.Appendf(nil, `{"scope":"this","recurrence_id":%q,"fields":%s}`, date, fields)
}

func on(day, hour int, title string) json.RawMessage {
	return json.RawMessage(strings.ReplaceAll(string(lunchAt(hour, title)), "2026-12-14", fmt.Sprintf("2026-12-%02d", day)))
}

// answersOn are the answers to single dates in m, a guest's line or a guest's own copy.
func answersOn(m map[string]any) string {
	var out []string
	dates, _ := m["dates"].([]any)
	for _, v := range dates {
		d := v.(map[string]any)
		s := fmt.Sprint(d["date"], " ", d["answer"])
		if d["answer_is_old"] == true {
			s += " old"
		}
		if e, _ := d["earlier"].(string); e != "" {
			s += " earlier " + e
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

// Single dates of a repeating event: answered, moved and called off by themselves, and the others stay as they are.
func TestGuestsSingleDates(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice, bob := w.people["alice"], w.people["bob"]
	weekly := repeating(lunchAt(9, "SECRET lunch"), `{"freq":"weekly","weekdays":["MO"]}`)
	alice.do(saveGuests, guestRequest{Fields: weekly, Guests: at("bob")}, 1)
	bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), 1)
	alice.file()
	dates := func(what, his, hers string) {
		t.Helper()
		if got := answersOn(bob.meeting()); got != his {
			t.Errorf("%s: bob's copy says %q, want %q", what, got, his)
		}
		if got := answersOn(alice.guestOf("bob")); got != hers {
			t.Errorf("%s: alice reads %q, want %q", what, got, hers)
		}
		is(t, what, alice.guestOf("bob"), map[string]any{"answer": "ACCEPTED", "answer_is_old": false})
		is(t, what, bob.meeting(), map[string]any{"answer": "ACCEPTED"})
	}

	const second, third = "20261221T090000Z", "20261228T090000Z"
	body := bob.do(answerGuests, guestRequest{Answer: "DECLINED", Date: second}, 0)
	if len(body.Messages) != 1 || body.Messages[0].RecurrenceID != second || body.Messages[0].Method != "REPLY" {
		t.Fatalf("the answer for one date: %+v", body.Messages)
	}
	is(t, "one date", alice.try(openInboxItem, alice.newest(guestRequest{})), map[string]any{"kind": "answer", "answer": "DECLINED", "date": second, "old": false})
	alice.file()
	dates("one date answered", second+" DECLINED", second+" DECLINED")

	// Another date moves: only it asks again.
	body = alice.do(saveGuests, guestRequest{Edit: only(third, on(28, 11, "SECRET late lunch")), Guests: at("bob")}, 0)
	if len(body.Messages) != 1 || body.Messages[0].RecurrenceID != "" {
		t.Fatalf("the change of one date: %+v", body.Messages)
	}
	bob.file()
	dates("one date moved", second+" DECLINED, "+third+" NEEDS-ACTION", second+" DECLINED, "+third+" ")
	if o := bob.view()["overrides"].(map[string]any)[third].(map[string]any); o["title"] != "SECRET late lunch" {
		t.Fatalf("the moved date: %v", o)
	}
	bob.do(answerGuests, guestRequest{Answer: "TENTATIVE", Date: third}, 0)
	alice.file()
	dates("the moved date answered", second+" DECLINED, "+third+" TENTATIVE", second+" DECLINED, "+third+" TENTATIVE")

	// The date bob declined is called off: nobody is asked about it.
	alice.do(saveGuests, guestRequest{Cancel: true, Date: second, Guests: at("bob")}, 0)
	bob.file()
	dates("one date called off", third+" TENTATIVE", third+" TENTATIVE")

	for what, out := range map[string]map[string]any{
		"answering a date that is gone": bob.try(answerGuests, guestRequest{Answer: "ACCEPTED", Date: second}),
		"changing a date that is gone":  alice.try(saveGuests, guestRequest{Edit: only(second, on(21, 11, "x")), Guests: at("bob")}),
	} {
		if out["problem"] != "no_date" || out["body"] != nil {
			t.Errorf("%s: %v", what, out)
		}
	}
	for what, out := range map[string]map[string]any{
		"removing one date":          bob.try(answerGuests, guestRequest{Remove: true, Date: third}),
		"a date and no cancellation": alice.try(saveGuests, guestRequest{Date: third, Guests: at("bob")}),
	} {
		if out["error"] == nil {
			t.Errorf("%s: %v", what, out)
		}
	}
}

func TestGuestsFirstDate(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice := w.people["alice"]
	alice.do(saveGuests, guestRequest{Fields: repeating(lunchAt(9, "SECRET lunch"), `{"freq":"weekly","weekdays":["MO"]}`), Guests: at("bob")}, 1)
	cut := func(date string) map[string]any {
		return alice.try(saveGuests, guestRequest{Cancel: true, Date: date, Guests: at("bob")})
	}
	if out := cut("20261214T090000Z"); out["body"] == nil {
		t.Fatalf("the first of many: %v", out)
	}
	if out := cut("20261215T090000Z"); out["problem"] != "no_date" {
		t.Fatalf("a day it isn't on: %v", out)
	}
}

// What the browser asks for is what the server takes: internal/api replays these requests
// (TestGuestsRequestsOfTheBrowser).
func TestGuestsFixture(t *testing.T) {
	if !*updateFixture {
		t.Skip("writes the fixture with -update-fixture")
	}
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice, bob := w.people["alice"], w.people["bob"]
	var out []guestBody
	out = append(out, alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob", "dave"), NotTold: at("dave")}, 1))
	out = append(out, bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), 1))
	out = append(out, alice.do(fileInboxItem, alice.newest(guestRequest{Auto: true}), 0))
	out = append(out, alice.do(saveGuests, guestRequest{NotTold: at("dave")}, 0)) // nobody is invited any more
	out = append(out, alice.do(saveGuests, guestRequest{Guests: at("bob")}, 0))
	out = append(out, alice.do(saveGuests, guestRequest{Cancel: true}, 0))
	raw, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("../../internal/api/testdata/web-guests.json", append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The reminder sends the event as it is now once more, also to somebody who has keys only since then.
func TestRemindGuests(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice := w.people["alice"]
	out := alice.try(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob", "carol")})
	if got, _ := json.Marshal(out["notSetUp"]); string(got) != `["carol@example.test"]` {
		t.Fatalf("not set up: %s", got)
	}
	// What was planned isn't stored: planning the same again signs the pin again.
	body := alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob", "carol")}, 1)
	if i := slices.IndexFunc(body.Messages, func(m wireMessage) bool { return m.Recipient == "mailto:carol@example.test" }); i < 0 || body.Messages[i].Sealed != nil {
		t.Fatal("carol, who has no keys, gets sealed text or nothing")
	}
	is(t, "carol", alice.guestOf("carol"), map[string]any{"times_only": true})
	alice.signIn()
	carol := w.join(t, enrollMember(t, "carol"))
	before := alice.view()
	// The server lost the pin of bob: it goes along again, with carol's.
	alice.pins = alice.pins[:1]
	body = alice.do(remindGuests, guestRequest{To: at("carol"), Delivered: []string{alice.guestOf("bob")["message_id"].(string)}}, 2)
	is(t, "bob, delivered", alice.guestOf("bob"), map[string]any{"delivered": true})
	if len(body.Messages) != 1 || body.Messages[0].Sealed == nil || !body.GuestsUnchanged {
		t.Fatalf("reminder: %+v", body)
	}
	is(t, "carol now", alice.guestOf("carol"), map[string]any{"times_only": false})
	is(t, "the event", alice.view(), map[string]any{"title": before["title"], "series_start": before["series_start"]})
	is(t, "carol's invitation", carol.try(openInboxItem, carol.newest(guestRequest{}))["event"].(map[string]any), map[string]any{"title": "SECRET lunch"})
	if out := alice.try(remindGuests, guestRequest{To: at("nobody")}); out["error"] == nil {
		t.Fatalf("reminded somebody who isn't invited: %v", out)
	}
	carol.do(fileInboxItem, carol.newest(guestRequest{}), 1) // remembers whose event it files, also without an answer
	// Somebody left out isn't remembered. A message that failed was never sent.
	alice.signIn()
	w.join(t, enrollMember(t, "dave"))
	alice.do(saveGuests, guestRequest{Guests: at("bob", "carol", "dave"), NotTold: at("bob", "carol", "dave")}, 0)
	alice.do(remindGuests, guestRequest{To: at("dave")}, 1)
	alice.do(saveGuests, guestRequest{Guests: at("bob", "carol", "dave"), NotTold: at("bob", "carol", "dave"),
		Failed: []string{alice.guestOf("dave")["message_id"].(string)}}, 0)
	is(t, "dave, failed", alice.guestOf("dave"), map[string]any{"behind": clientitip.BehindNever})
}

// Who is told that it is off, and has keys only since the invitation, is remembered then.
// Somebody outside gets nothing before the organizer has seen it, and nobody who is here is ever outside.
func TestGuestOutsideInTheModule(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice := w.people["alice"]
	r := guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: append(at("bob"), "pat@partner.example"), Outside: append(at("bob"), "pat@partner.example")}
	out := alice.try(saveGuests, r)
	var seen struct{ Mail []clientitip.MailPreview }
	if err := json.Unmarshal(mustJSON(t, out), &seen); err != nil || len(seen.Mail) != 1 || out["body"] != nil || out["steps"] != nil ||
		seen.Mail[0].Address != "pat@partner.example" || !strings.Contains(seen.Mail[0].Text, "SECRET room") {
		t.Fatalf("the mail to look at: %v", out)
	}
	if r.Approved = seen.Mail; alice.try(saveGuests, r)["problem"] != "mail_off" { // the committed release pins no key
		t.Fatal("a build without KyPost's key sends")
	}
	got := string(mustJSON(t, onWire(clientitip.Message{To: clientitip.Recipient{Address: "mailto:pat@partner.example"}, Method: "REQUEST", UID: "u", MessageID: "m", Sealed: []byte("x"),
		KyPost: &contentkey.KyPostMail{Cell: "c1", KeyVersion: 7, Class: "outside", Expires: 9, Recipient: "pat@partner.example"}})))
	if want := `{"recipient":"mailto:pat@partner.example","method":"REQUEST","uid":"u","message_id":"m","sealed":"eA==","kypost":{"cell":"c1","key_version":7,"class":"outside","expires":9}}`; got != want {
		t.Fatalf("on the wire: %s", got)
	}
}

func TestCancelForANewKey(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice")
	alice := w.people["alice"]
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 0)
	w.join(t, enrollMember(t, "bob"))
	body := alice.do(saveGuests, guestRequest{Cancel: true}, 1)
	if len(body.Messages) != 1 || body.Messages[0].Sealed == nil {
		t.Fatalf("called off: %+v", body.Messages)
	}
}

// Guests belong to an event in the account's own calendar.
func TestGuestsInASharedCalendar(t *testing.T) {
	defer wipeAccount()
	r := shareWith(t, newOwner(t), "bob", "editor")
	r.who.unlock(t)
	if out := r.accept(t, true); out["error"] != nil {
		t.Fatalf("accept: %v", out)
	}
	req := guestRequest{Binding: strings.Repeat("a", 64), Pins: r.pins, Contacts: map[string]contactChains{}, Fields: lunchAt(9, "x"), Guests: at("carol")}
	item := mustJSON(t, personalItem{UID: lunch, Component: ical.CompEvent})
	if out := invokeAccount(t, saveGuests, mustJSON(t, r.snap), item, mustJSON(t, req)); out["error"] == nil {
		t.Fatalf("invited somebody to an event in another person's calendar: %v", out)
	}
	if out := invokeAccount(t, saveGuests, mustJSON(t, ownSnapshot(r.who)), item, mustJSON(t, req)); out["body"] == nil {
		t.Fatalf("in bob's own: %v", out)
	}
}

// Whoever signs with another key than the one remembered is stopped in both directions, whatever the
// person or the calendar asks for, until the new number is compared.
func TestGuestsWithAChangedKey(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice, bob := w.people["alice"], w.people["bob"]
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 1)
	bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), 1)

	// alice signs with a new identity now.
	alice = w.join(t, enrollMember(t, "alice"))
	alice.do(saveGuests, guestRequest{Fields: lunchAt(15, "SECRET other"), Guests: at("bob")}, 1)
	alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(16, "SECRET other")), Guests: at("bob")}, 0) // newer than bob's copy
	got := bob.try(openInboxItem, bob.newest(guestRequest{}))
	is(t, "from a new key", got, map[string]any{"trust": clientcore.TrustChanged, "outcome": clientitip.InvitationBeside})
	number := got["from"].(map[string]any)["safetyNumber"]
	for name, r := range map[string]guestRequest{"by itself": {Auto: true}, "asked": {Answer: "ACCEPTED"}, "unconfirmed": {Unconfirmed: true, Answer: "ACCEPTED"}} {
		if out := bob.try(fileInboxItem, bob.newest(r)); out["body"] != nil || out["beside"] == nil && out["refused"] == nil {
			t.Errorf("%s: filed what a changed key signed: %v", name, out)
		}
	}
	// Nothing goes to her either: the answer names her and the new number.
	out := bob.try(answerGuests, guestRequest{Answer: "DECLINED"})
	who, _ := out["refused"].([]any)
	if len(who) != 1 || out["body"] != nil || who[0].(map[string]any)["account"] != "alice" || who[0].(map[string]any)["safetyNumber"] != number || who[0].(map[string]any)["trust"] != clientcore.TrustChanged {
		t.Fatalf("answered a changed key: %v", out)
	}
	bob.do(answerGuests, guestRequest{Answer: "DECLINED", Quiet: true}, 0) // only in bob's own calendar

	// bob compares the number: from now on she is who she says, and marked as compared.
	bob.signIn()
	out = invokeAccount(t, confirmContact, mustJSON(t, confirmRequest{Binding: strings.Repeat("e", 64), Pins: bob.pins, Account: "alice",
		Contact: w.served["alice"], Head: servedHead(t, w.served["alice"]), Compared: true}))
	for _, st := range steps(t, out) {
		var b struct{ Record, Sealed []byte }
		json.Unmarshal([]byte(st.Body), &b)
		bob.pins = append(bob.pins, pinSnapshot{Record: b.Record, Sealed: b.Sealed, AccountKeyVersion: 1})
	}
	is(t, "compared", bob.try(openInboxItem, bob.newest(guestRequest{})), map[string]any{"trust": clientcore.TrustVerified})
	bob.do(fileInboxItem, bob.newest(guestRequest{Auto: true}), 0)
	is(t, "her new time", bob.view(), map[string]any{"title": "SECRET other"})
	wipeAccount() // a new session reads the same from the saved pins
	bob.do(answerGuests, guestRequest{Answer: "ACCEPTED"}, 0)

	// The other direction: an answer signed with bob's new key.
	w.join(t, enrollMember(t, "bob"))
	out = alice.try(saveGuests, guestRequest{Edit: edited(lunchAt(16, "SECRET lunch")), Guests: at("bob")})
	if who, _ := out["refused"].([]any); len(who) != 1 || out["body"] != nil {
		t.Fatalf("invited a changed key: %v", out)
	}
	alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(16, "SECRET lunch")), Guests: at("bob"), NotTold: at("bob")}, 0)
}

// What nobody can be shown to have signed is filed only when the person says so, and then under no name.
func TestGuestsUnconfirmed(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice, bob := w.people["alice"], w.people["bob"]
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 1)
	nobody := map[string]contactChains{}
	got := bob.try(openInboxItem, bob.newest(guestRequest{Contacts: nobody}))
	is(t, "unsigned", got, map[string]any{"trust": "unconfirmed", "from": nil, "organizer": "alice@example.test"})
	for _, r := range []guestRequest{{}, {Auto: true}, {Answer: "ACCEPTED"}} {
		r.Contacts = nobody
		if out := bob.try(fileInboxItem, bob.newest(r)); out["ask"] != true || out["body"] != nil {
			t.Fatalf("filed without asking: %v", out)
		}
	}
	// A calendar that is only open answers nobody and decides nothing.
	for name, r := range map[string]guestRequest{"answers": {Auto: true, Answer: "ACCEPTED"}, "removes": {Auto: true, Remove: true}, "accepts the unconfirmed": {Auto: true, Unconfirmed: true}} {
		if out := bob.try(fileInboxItem, bob.newest(r)); out["error"] == nil {
			t.Errorf("by itself it %s: %v", name, out)
		}
	}
	first := bob.newest(guestRequest{Contacts: nobody, Unconfirmed: true})
	bob.do(fileInboxItem, first, 0)
	is(t, "filed under no name", bob.meeting(), map[string]any{"signed_by": nil, "mine": false})
	// The same message once more is old.
	if out := bob.try(fileInboxItem, first); out["drop"] != true {
		t.Fatalf("filed twice: %v", out)
	}
	bob.do(answerGuests, guestRequest{Answer: "TENTATIVE"}, 1) // to alice, whom he remembers now
	alice.drop(alice.newest(guestRequest{}).Inbox.ID)
	// What alice signs takes over; from then on nothing unsigned does.
	alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(10, "SECRET lunch")), Guests: at("bob")}, 0)
	bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), 0)
	is(t, "signed now", bob.meeting(), map[string]any{"signed_by": "alice"})
	alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(11, "SECRET lunch")), Guests: at("bob")}, 0)
	if out := bob.try(fileInboxItem, bob.newest(guestRequest{Contacts: nobody, Unconfirmed: true})); out["beside"] != true || out["body"] != nil {
		t.Fatalf("an unsigned change of a signed event: %v", out)
	}
	// An answer nobody signed is noted, and doesn't count.
	r := alice.newest(guestRequest{Contacts: nobody})
	if out := alice.try(fileInboxItem, r); out["ask"] != true {
		t.Fatalf("an unsigned answer: %v", out)
	}
	r.Unconfirmed = true
	alice.do(fileInboxItem, r, 0)
	is(t, "bob", alice.guestOf("bob"), map[string]any{"answer": "", "earlier": "ACCEPTED", "earlier_by": skeleton.AnswerUnconfirmed})
	// A colleague's message isn't opened as mail from outside.
	r = bob.newest(guestRequest{})
	r.Inbox.MailFrom = "pat@partner.example"
	if out := bob.try(openInboxItem, r); out["problem"] != "not_yours" || out["event"] != nil {
		t.Fatalf("opened a colleague's message as mail: %v", out)
	}
}

// A signature never covers text that came unsigned before it: not when the organizer calls the event off or
// changes only its times, also when the calendar files that by itself. Text the organizer signs is theirs.
func TestSignedChangeOverUnconfirmedText(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice, bob := w.people["alice"], w.people["bob"]
	nobody, unmet := map[string]contactChains{}, alice.pins
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET unsigned"), Guests: at("bob")}, 1)
	bob.do(fileInboxItem, bob.newest(guestRequest{Contacts: nobody, Unconfirmed: true}), 0)
	bob.do(answerGuests, guestRequest{Answer: "TENTATIVE"}, 1) // he remembers alice, so nothing asks from here on
	aliceThen, bobThen := alice.stored, bob.stored

	// onlyTimes is alice's change from a browser that never saw a key of bob's.
	onlyTimes := func(hour int) {
		alice.pins = unmet
		if body := alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(hour, "SECRET other")), Guests: at("bob"), Contacts: nobody}, 0); len(body.Messages) != 1 || body.Messages[0].Sealed != nil {
			t.Fatalf("more than the times: %+v", body.Messages)
		}
		bob.file()
	}
	onlyTimes(10)
	if v := bob.view(); v["title"] != "SECRET unsigned" || !strings.Contains(fmt.Sprint(v["date"]), "T10:") {
		t.Fatalf("the times change and the text stays: %v", v)
	}
	is(t, "new times over unsigned text", bob.meeting(), map[string]any{"signed_by": nil, "mine": false, "ended": false})
	alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(11, "SECRET signed")), Guests: at("bob")}, 1)
	bob.file()
	if v := bob.view(); v["title"] != "SECRET signed" {
		t.Fatalf("alice's own text: %v", v)
	}
	is(t, "alice's own text", bob.meeting(), map[string]any{"signed_by": "alice"})
	onlyTimes(12)
	if v := bob.view(); v["title"] != "SECRET signed" {
		t.Fatalf("alice's text stays: %v", v)
	}
	is(t, "new times over alice's text", bob.meeting(), map[string]any{"signed_by": "alice"})

	alice.stored, bob.stored = aliceThen, bobThen
	alice.do(saveGuests, guestRequest{Cancel: true}, 1)
	bob.file()
	if v := bob.view(); v["title"] != "SECRET unsigned" {
		t.Fatalf("called off, and the text stays: %v", v)
	}
	is(t, "called off over unsigned text", bob.meeting(), map[string]any{"signed_by": nil, "mine": false, "ended": true})
}

// Text that isn't the holder's stays where its origin is told: no answer seals it again under the
// calendar's newest key, and no message about the event takes it along. Removing it is always possible.
func TestAnswerSealsNoForeignText(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice, bob := w.people["alice"], w.people["bob"]
	unmet := alice.pins
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET late"), Guests: at("bob")}, 1)
	bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), 1)
	bob.stored.Late = []int{0} // as after the calendar's key was replaced
	aliceThen, bobThen := alice.stored, bob.stored
	if from, _ := bob.view()["origin"].(map[string]any); from["ended"] != true {
		t.Fatalf("origin %v", from)
	}
	if out := bob.try(answerGuests, guestRequest{Answer: "DECLINED"}); out["problem"] != "not_holders" || out["body"] != nil {
		t.Fatalf("answered: %v", out)
	}
	if out := bob.try(answerGuests, guestRequest{Remove: true}); out["body"] == nil {
		t.Fatalf("not removed: %v", out)
	}
	// Only the times of a change, from a browser that knows no key of bob's.
	alice.pins = unmet
	alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(10, "SECRET other")), Guests: at("bob"), Contacts: map[string]contactChains{}}, 0)
	bob.file()
	bob.stored.Late = nil // what was just sealed
	if v := bob.view(); v["title"] != "" || !strings.Contains(fmt.Sprint(v["date"]), "T10:") {
		t.Errorf("new times took the text along: %v", v)
	}
	alice.stored, bob.stored = aliceThen, bobThen
	alice.do(saveGuests, guestRequest{Cancel: true}, 1)
	bob.file()
	bob.stored.Late = nil
	if v := bob.view(); v["title"] != "" {
		t.Errorf("a cancellation took the text along: %v", v)
	}
	is(t, "called off", bob.meeting(), map[string]any{"mark": true})
}

// Another account that claims the address of somebody remembered is no first contact.
func TestGuestsAddressOfSomebodyElse(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	bob := w.people["bob"]
	w.people["alice"].do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 1)
	bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), 1)
	delete(w.served, "alice")
	w.named["alice@example.test"] = "mallory"
	mallory := w.join(t, enrollMemberAs(t, "mallory", "alice@example.test"))
	mallory.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET trap"), Guests: at("bob")}, 1)
	mallory.do(saveGuests, guestRequest{Edit: edited(lunchAt(15, "SECRET trap")), Guests: at("bob")}, 0)
	bob.stored = personalItem{UID: lunch, Component: ical.CompEvent}
	// carol knows neither: with two accounts at one address she can't say who is meant.
	carol := w.join(t, enrollMember(t, "carol"))
	both := map[string]contactChains{"alice": w.people["alice"].m.chains(), "mallory": w.served["mallory"]}
	if out := carol.try(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("alice"), Contacts: both}); out["body"] != nil {
		t.Fatalf("invited one of two at the same address: %v", out)
	}
	delete(w.served, "carol")
	is(t, "mallory", bob.try(openInboxItem, bob.newest(guestRequest{})), map[string]any{"trust": clientcore.TrustChanged})
	for _, r := range []guestRequest{{Auto: true}, {Answer: "ACCEPTED"}, {Unconfirmed: true}} {
		if out := bob.try(fileInboxItem, bob.newest(r)); out["refused"] == nil || out["body"] != nil {
			t.Errorf("filed what somebody else signed as alice: %v", out)
		}
	}
	out := bob.try(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("alice")})
	if who, _ := out["refused"].([]any); len(who) != 1 || out["body"] != nil || who[0].(map[string]any)["taken"] != true {
		t.Fatalf("invited somebody else as alice, or offered to compare: %v", out)
	}
}

// An answer that comes after its guest was removed changes nothing and is named for what it is.
func TestGuestsLateAnswer(t *testing.T) {
	for _, stay := range [][]string{nil, {"carol"}} {
		t.Run(fmt.Sprint(len(stay), " stay"), func(t *testing.T) {
			defer wipeAccount()
			w := newTown(t, "alice", "bob", "carol")
			alice, bob := w.people["alice"], w.people["bob"]
			alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at(append([]string{"bob"}, stay...)...)}, 1)
			bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), 1)
			alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(9, "SECRET lunch")), Guests: at(slices.Clone(stay)...)}, 0)
			late := map[string]any{"problem": "not_attendee", "body": nil}
			is(t, "by itself", alice.try(fileInboxItem, alice.newest(guestRequest{Auto: true})), late)
			is(t, "asked", alice.try(fileInboxItem, alice.newest(guestRequest{})), late)
			is(t, "opened", alice.try(openInboxItem, alice.newest(guestRequest{})), late)
		})
	}
}

// An address that is mike's only once it is tidied up is still read as his by the scheduling rules, so
// it is never a first contact: not beside what bob remembers of him, and not to carol, who knows nobody.
func TestGuestsAddressAlmostSomebodyElses(t *testing.T) {
	for what, email := range map[string]string{"a space after it": "mike@example.test ", "a letter that lower case turns into theirs": "m\u0130ke@example.test",
		"one that also counts as the same letter in another case": "mi\u212Ae@example.test"} {
		t.Run(what, func(t *testing.T) {
			defer wipeAccount()
			w := newTown(t, "mike", "bob")
			bob := w.people["bob"]
			w.people["mike"].do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 1)
			bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), 1)
			delete(w.served, "mike")
			w.named["mike@example.test"] = "mallory"
			mallory := w.join(t, enrollMemberAs(t, "mallory", email))
			mallory.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET trap"), Guests: at("bob")}, 1)
			mallory.do(saveGuests, guestRequest{Edit: edited(lunchAt(15, "SECRET trap")), Guests: at("bob")}, 0)
			carol := w.join(t, enrollMember(t, "carol"))
			delete(w.served, "carol")
			for _, g := range []*guest{bob, carol} {
				g.stored = personalItem{UID: lunch, Component: ical.CompEvent}
				if out := g.try(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("mike")}); out["refused"] == nil || out["body"] != nil || out["steps"] != nil {
					t.Errorf("%s invited somebody else as mike: %v", g.m.id, out)
				}
			}
			is(t, "mallory", bob.try(openInboxItem, bob.newest(guestRequest{})), map[string]any{"trust": clientcore.TrustChanged})
			for _, r := range []guestRequest{{Auto: true}, {Answer: "ACCEPTED"}, {Quiet: true, Answer: "ACCEPTED"}, {Unconfirmed: true}} {
				if out := bob.try(fileInboxItem, bob.newest(r)); out["refused"] == nil || out["body"] != nil {
					t.Errorf("filed what somebody else signed as mike: %v", out)
				}
			}
		})
	}
}

// Somebody else with alice's address, served beside her: what they sign is theirs and refused, what she signs
// is still hers, in both directions. Only sending to the address stops, since it isn't clear whose it is.
func TestGuestsTwoAccountsAtOneAddress(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice, bob := w.people["alice"], w.people["bob"]
	refusedAll := func(what string, r guestRequest) {
		t.Helper()
		for how, r := range map[string]guestRequest{"by itself": {Auto: true, Inbox: r.Inbox}, "asked": {Inbox: r.Inbox}, "answered": {Answer: "ACCEPTED", Inbox: r.Inbox}, "unconfirmed": {Unconfirmed: true, Inbox: r.Inbox}} {
			out := bob.try(fileInboxItem, r)
			if who, _ := out["refused"].([]any); len(who) != 1 || out["body"] != nil || who[0].(map[string]any)["account"] != "mallory" {
				t.Errorf("%s, %s: %v", what, how, out)
			}
		}
	}
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 1)
	bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), 1)
	mallory := w.join(t, enrollMemberAs(t, "mallory", "alice@example.test"))
	mallory.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET trap"), Guests: at("bob")}, 1)
	mallory.do(saveGuests, guestRequest{Edit: edited(lunchAt(15, "SECRET trap")), Guests: at("bob")}, 0)
	is(t, "mallory's event", bob.try(openInboxItem, bob.newest(guestRequest{})), map[string]any{"trust": clientcore.TrustChanged, "organizer": "alice@example.test"})
	refusedAll("mallory's event", bob.newest(guestRequest{}))
	bob.inbox = nil

	alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(10, "SECRET lunch")), Guests: at("bob")}, 0)
	is(t, "alice's update", bob.try(openInboxItem, bob.newest(guestRequest{})), map[string]any{"trust": clientcore.TrustKnown})
	if out := bob.try(fileInboxItem, bob.newest(guestRequest{Answer: "DECLINED"})); out["refused"] == nil || out["body"] != nil {
		t.Fatalf("answered one of two at the same address: %v", out)
	}
	bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "TENTATIVE", Quiet: true}), 0)
	is(t, "answered only here", bob.meeting(), map[string]any{"answer": "TENTATIVE"})
	alice.do(saveGuests, guestRequest{Cancel: true}, 0)
	bob.file()
	is(t, "called off", bob.meeting(), map[string]any{"ended": true})

	// The answers to bob's own event.
	delete(w.served, "mallory")
	alice.stored, bob.stored = personalItem{UID: lunch, Component: ical.CompEvent}, personalItem{UID: lunch, Component: ical.CompEvent}
	alice.inbox, bob.inbox = nil, nil
	known := slices.Clone(bob.pins)
	bob.do(saveGuests, guestRequest{Fields: lunchAt(12, "SECRET bob's"), Guests: at("alice")}, 0)
	stored := bob.stored
	alice.do(fileInboxItem, alice.newest(guestRequest{Answer: "ACCEPTED"}), 0)
	hers := bob.newest(guestRequest{})
	// A browser of bob's that remembers nobody, and is served only mallory, asks her.
	wipeAccount()
	bob.pins = known[:1:1]
	only := map[string]contactChains{"mallory": mallory.m.chains()}
	bob.do(remindGuests, guestRequest{To: at("alice"), Contacts: only, Named: map[string]string{"alice@example.test": "mallory"}}, 1)
	w.served["mallory"] = mallory.m.chains()
	mallory.stored = personalItem{UID: lunch, Component: ical.CompEvent}
	mallory.do(fileInboxItem, alice.newest(guestRequest{Answer: "DECLINED"}), 0)
	wipeAccount()
	bob.pins, bob.stored = known, stored
	is(t, "mallory's answer", bob.try(openInboxItem, bob.newest(guestRequest{})), map[string]any{"trust": clientcore.TrustChanged, "answer": "DECLINED"})
	refusedAll("mallory's answer", bob.newest(guestRequest{}))
	is(t, "alice's answer", bob.try(openInboxItem, hers), map[string]any{"trust": clientcore.TrustKnown, "answer": "ACCEPTED"})
	hers.Auto = true
	bob.do(fileInboxItem, hers, 0)
	is(t, "alice", bob.guestOf("alice"), map[string]any{"answer": "ACCEPTED"})
}

// The address in a bundle is its owner's own word. Somebody invited beside bob claims his: nothing is sealed
// and nobody is remembered, whether or not bob has an identity yet, and also when the directory knows no bob.
func TestGuestsOnlyWhoTheDirectoryNames(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob", "dora")
	w.join(t, enrollMemberAs(t, "carol", "bob@example.test"))
	alice, served := w.people["alice"], w.served
	for what, c := range map[string]struct{ bob, account string }{"set up": {"bob", "bob"}, "not set up": {"", "bob"}, "unknown": {"", ""}} {
		r := guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob", "carol", "dora"), Contacts: map[string]contactChains{"carol": served["carol"], "dora": served["dora"]},
			Named: map[string]string{"carol@example.test": "carol", "dora@example.test": "dora"}}
		if c.bob != "" {
			r.Contacts["bob"] = served["bob"]
		}
		if c.account != "" {
			r.Named["bob@example.test"] = c.account
		}
		out := alice.try(saveGuests, r)
		if who, _ := out["refused"].([]any); len(who) != 1 || who[0].(map[string]any)["email"] != "bob@example.test" || out["steps"] != nil || out["body"] != nil {
			t.Errorf("%s: %v", what, out)
		}
		if len(activeAccount.PendingPins) != 0 || len(activeAccount.Pins.ContactBundles()) != 0 {
			t.Fatalf("%s: remembered somebody", what)
		}
	}
	// Whom two answers name for one address is nobody.
	r := guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob"), Contacts: map[string]contactChains{"bob": served["bob"]}, Named: map[string]string{"bob@example.test": "bob", "Bob@example.test": "carol"}}
	if out := alice.try(saveGuests, r); out["refused"] == nil || out["steps"] != nil {
		t.Errorf("two answers: %v", out)
	}
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob", "dora"), Contacts: map[string]contactChains{"bob": served["bob"], "dora": served["dora"]}}, 1)
}

// Comparing the safety number makes a first contact, which a key change never is.
func TestGuestsComparedNumber(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	bob := w.people["bob"]
	w.people["alice"].do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 1)
	req := confirmRequest{Binding: strings.Repeat("e", 64), Pins: bob.pins, Account: "alice", Contact: w.served["alice"], Head: servedHead(t, w.served["alice"])}
	bob.signIn()
	if out := invokeAccount(t, confirmContact, mustJSON(t, req)); out["error"] == nil {
		t.Fatalf("a first contact without comparing: %v", out)
	}
	req.Compared = true
	limit := accountInput
	accountInput = len(mustJSON(t, req)) + 4096
	if out := invokeAccount(t, confirmContact, mustJSON(t, req)); out["full"] != true || out["steps"] != nil {
		t.Fatalf("over budget: %v", out)
	}
	accountInput = limit
	out := invokeAccount(t, confirmContact, mustJSON(t, req))
	for _, st := range steps(t, out) {
		var b struct{ Record, Sealed []byte }
		json.Unmarshal([]byte(st.Body), &b)
		bob.pins = append(bob.pins, pinSnapshot{Record: b.Record, Sealed: b.Sealed, AccountKeyVersion: 1})
	}
	wipeAccount()
	is(t, "alice", bob.try(openInboxItem, bob.newest(guestRequest{})), map[string]any{"trust": clientcore.TrustVerified})
	bob.do(fileInboxItem, bob.newest(guestRequest{Auto: true}), 0)
	is(t, "filed without an answer", bob.meeting(), map[string]any{"answer": "NEEDS-ACTION"})
	req.Pins = bob.pins
	if out := invokeAccount(t, confirmContact, mustJSON(t, req)); out["error"] != nil || len(steps(t, out)) != 0 {
		t.Fatalf("comparing again: %v", out)
	}
}

// Somebody remembered signs another address with the same key: what bob accepted, or even compared, was the old
// address, so nothing is taken from the new one or sent there until he compares the number again.
func TestGuestsKnownPersonsNewAddress(t *testing.T) {
	for _, before := range []string{clientcore.TrustKnown, clientcore.TrustVerified} {
		t.Run(before, func(t *testing.T) {
			defer wipeAccount()
			w := newTown(t, "alice", "bob")
			alice, bob := w.people["alice"], w.people["bob"]
			compare := func() {
				t.Helper()
				bob.signIn()
				out := invokeAccount(t, confirmContact, mustJSON(t, confirmRequest{Binding: strings.Repeat("e", 64), Pins: bob.pins, Account: "alice",
					Contact: w.served["alice"], Head: servedHead(t, w.served["alice"]), Compared: true}))
				for _, st := range steps(t, out) {
					var b struct{ Record, Sealed []byte }
					json.Unmarshal([]byte(st.Body), &b)
					bob.pins = append(bob.pins, pinSnapshot{Record: b.Record, Sealed: b.Sealed, AccountKeyVersion: 1})
				}
				wipeAccount()
			}
			if before == clientcore.TrustVerified {
				compare()
			}
			alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 1)
			bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), map[string]int{clientcore.TrustKnown: 1}[before])
			alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(15, "SECRET lunch")), Guests: at("bob")}, 0)
			is(t, "before", bob.try(openInboxItem, bob.newest(guestRequest{})), map[string]any{"trust": before})

			alice.m.rename(t, "boss@example.test")
			w.served["alice"] = alice.m.chains()
			w.named["boss@example.test"] = "alice"
			wipeAccount()
			alice.stored, bob.stored = personalItem{UID: lunch, Component: ical.CompEvent}, personalItem{UID: lunch, Component: ical.CompEvent}
			alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET trap"), Guests: at("bob")}, 0)
			r := bob.newest(guestRequest{})
			out := bob.try(openInboxItem, r)
			is(t, "after", out, map[string]any{"trust": clientcore.TrustChanged})
			is(t, "who", out["from"].(map[string]any), map[string]any{"email": "boss@example.test", "knownEmail": "alice@example.test"})
			invite := guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("boss")}
			for what, out := range map[string]map[string]any{"filed": bob.try(fileInboxItem, guestRequest{Auto: true, Inbox: r.Inbox}), "answered": bob.try(fileInboxItem, guestRequest{Answer: "ACCEPTED", Inbox: r.Inbox}), "invited": bob.try(saveGuests, invite)} {
				if who, _ := out["refused"].([]any); len(who) != 1 || out["body"] != nil || out["steps"] != nil {
					t.Errorf("%s under the new address: %v", what, out)
				}
			}
			compare()
			is(t, "compared", bob.try(openInboxItem, r), map[string]any{"trust": clientcore.TrustVerified})
			bob.do(saveGuests, invite, 0)
		})
	}
}

// What can't be saved says why, and signs nothing.
func TestGuestsProblems(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice, bob := w.people["alice"], w.people["bob"]
	crowd := make([]string, 26)
	for i := range crowd {
		crowd[i] = fmt.Sprintf("g%02d", i)
	}
	long := strings.Replace(string(lunchAt(9, "x")), `"description":""`, `"description":"`+strings.Repeat("0123456789", 4200)+`"`, 1)
	for want, r := range map[string]guestRequest{
		"too_many_guests": {Fields: lunchAt(9, "x"), Guests: at(crowd...)},
		"text_too_long":   {Fields: json.RawMessage(long), Guests: at("bob")},
	} {
		if out := alice.try(saveGuests, r); out["problem"] != want || out["steps"] != nil {
			t.Errorf("%s: %v", want, out)
		}
	}
	limit := accountInput
	accountInput = 40 << 10
	if out := alice.try(saveGuests, guestRequest{Fields: lunchAt(9, "x"), Guests: at("bob")}); out["full"] != true || out["body"] != nil {
		t.Errorf("no room for another contact: %v", out)
	}
	accountInput = limit
	if len(activeAccount.PendingPins) != 0 || len(activeAccount.Pins.ContactBundles()) != 0 {
		t.Fatal("a refused save remembered somebody")
	}
	for name, r := range map[string]guestRequest{
		"an edit of nothing": {Edit: edited(lunchAt(9, "x")), Guests: at("bob")}, "calling off nothing": {Cancel: true},
		"no fields": {Guests: at("bob")}, "a bad address": {Fields: lunchAt(9, "x"), Guests: []string{"bob\r\nX:y"}},
	} {
		if out := alice.try(saveGuests, r); out["error"] == nil {
			t.Errorf("%s: %v", name, out)
		}
	}
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 1)
	bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), 1)
	// Each side can do only its own part.
	for name, out := range map[string]map[string]any{
		"new over the stored one":          alice.try(saveGuests, guestRequest{Fields: lunchAt(9, "x"), Guests: at("bob")}),
		"the organizer answers":            alice.try(answerGuests, guestRequest{Answer: "ACCEPTED"}),
		"discarded before it's called off": alice.try(discardGuests, guestRequest{}),
		"the guest changes it":             bob.try(saveGuests, guestRequest{Edit: edited(lunchAt(10, "x")), Guests: at("alice")}),
		"the guest calls it off":           bob.try(saveGuests, guestRequest{Cancel: true}),
		"the guest reminds":                bob.try(remindGuests, guestRequest{To: at("alice")}),
		"the guest discards":               bob.try(discardGuests, guestRequest{}),
		"no answer":                        bob.try(answerGuests, guestRequest{}),
	} {
		if out["error"] == nil {
			t.Errorf("%s: %v", name, out)
		}
	}
}

// A message is filed on the event it is about: not on nothing, and not on another event of the same people.
func TestGuestsMessageAboutAnotherEvent(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice, bob := w.people["alice"], w.people["bob"]
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 1)
	invited := bob.newest(guestRequest{Answer: "TENTATIVE"})
	bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), 1)
	yes, itsOwn := alice.newest(guestRequest{Auto: true}), alice.stored
	alice.stored = personalItem{UID: lunch, Component: ical.CompEvent}
	if out := alice.try(fileInboxItem, yes); out["problem"] != "not_attendee" {
		t.Errorf("filed an answer on nothing: %v", out)
	}
	dinner := personalItem{UID: "dinner", Component: ical.CompEvent}
	alice.stored, bob.stored = dinner, dinner
	if out := bob.try(fileInboxItem, invited); out["error"] == nil {
		t.Errorf("filed an invitation under another event's name: %v", out)
	}
	alice.do(saveGuests, guestRequest{Fields: lunchAt(19, "SECRET dinner"), Guests: at("bob")}, 0)
	bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "TENTATIVE"}), 0)
	if out := alice.try(fileInboxItem, yes); out["error"] == nil {
		t.Errorf("filed the answer to lunch on dinner: %v", out)
	}
	if out := bob.try(fileInboxItem, invited); out["error"] == nil {
		t.Errorf("filed the invitation to lunch on dinner: %v", out)
	}
	alice.stored = itsOwn
	alice.do(fileInboxItem, yes, 0)
	is(t, "the answer on its own event", alice.guestOf("bob"), map[string]any{"answer": "ACCEPTED"})
	// Nor on an event that isn't alice's own work from end to end, which no other change of hers may touch.
	alice.stored = itsOwn
	alice.signIn()
	col, item, err := personalInputs([][]byte{mustJSON(t, ownSnapshot(alice.m)), mustJSON(t, itsOwn)})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := col.OpenItem(item)
	if err != nil {
		t.Fatal(err)
	}
	cp, err := opened.Copy()
	if err != nil {
		t.Fatal(err)
	}
	mixed, err := sealGuests(col, lunch, nil, &clientitip.GuestPlan{Object: cp.Base, State: cp.State}, "mail")
	if err != nil {
		t.Fatal(err)
	}
	alice.stored.Skeleton, alice.stored.Sealed = mixed.Skeleton, mixed.Sealed
	if out := alice.try(fileInboxItem, yes); out["error"] == nil {
		t.Errorf("filed an answer as alice's own work: %v", out)
	}
}

// reset is m after they lost their keys: a new identity that the old one didn't sign.
// rename signs a bundle that names another address, with the same key.
func (m *member) rename(t *testing.T, email string) {
	t.Helper()
	next, err := contentkey.DecodeRecord(m.batch.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := contentkey.EncodeHashes(next.Hash())
	if err != nil {
		t.Fatal(err)
	}
	next.Fields = slices.Clone(next.Fields)
	next.Fields[1], next.Fields[2], next.Fields[3], next.Sigs = []byte(email), []byte("2"), parent, nil
	if err := next.Sign(contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: m.id, Version: "1"}, m.identity); err != nil {
		t.Fatal(err)
	}
	m.later = [][]byte{next.Encode()}
}

func (m *member) reset(t *testing.T, email string) contactChains {
	t.Helper()
	one := func(raw []byte) []contentkey.Record {
		r, err := contentkey.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		return []contentkey.Record{r}
	}
	bundles := contentkey.VerifyBundles("org-a", m.id, one(m.batch.Bundle))
	devices := contentkey.VerifyDeviceChain("org-a", m.id, bundles.Identities, one(m.batch.Device))
	slots := contentkey.VerifySlotChain("org-a", m.id, bundles.Identities, devices, one(m.batch.Descriptor))
	res, err := contentkey.ResetIdentity(contentkey.ResetIdentityIn{Org: "org-a", Account: m.id, Email: email, NewDeviceID: "d2",
		NewClientKind: "android", NewDeviceSlotID: "s2", NewRecoverySlotID: "r2", Bundles: bundles, Devices: devices, Slots: slots,
		DeviceRevokeCutoffs: map[string][]contentkey.Cutoff{clientcore.WebDeviceID: {{ChainID: contentkey.ChainID("device", m.id), Head: devices.Heads[0], Current: true}}}})
	if err != nil {
		t.Fatal(err)
	}
	c := m.chains()
	c.Bundles = append(c.Bundles, res.Bundle.Encode())
	for _, r := range res.DeviceRecords {
		c.Devices = append(c.Devices, r.Encode())
	}
	return c
}

// Whoever isn't clearly the person remembered stops the whole save, before anything is sealed or remembered:
// nobody gets the times instead, and nobody else gets anything.
func TestGuestsWithUnclearKeys(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob", "carol")
	alice, bob := w.people["alice"], w.people["bob"]
	unmet := alice.pins
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 1)
	before, known := alice.stored, alice.pins
	forked := bob.m.chains()
	forked.Bundles = append(forked.Bundles, enrollMemberAs(t, "bob", "new@example.test").batch.Bundle)
	for name, c := range map[string]struct {
		pins   []pinSnapshot
		chains contactChains
		guest  string
	}{
		"remembered, another key and address": {known, enrollMemberAs(t, "bob", "new@example.test").chains(), "new"},
		"remembered, keys reset":              {known, bob.m.reset(t, "bob@example.test"), "bob"},
		"remembered, reset and renamed":       {known, bob.m.reset(t, "new@example.test"), "new"},
		"never seen, keys reset":              {unmet, bob.m.reset(t, "bob@example.test"), "bob"},
		"remembered, two chains":              {known, forked, "new"},
		"never seen, two chains":              {unmet, forked, "bob"},
	} {
		wipeAccount()
		alice.pins, w.served["bob"] = c.pins, c.chains
		for what, r := range map[string]guestRequest{
			"new":   {Fields: lunchAt(9, "SECRET lunch"), Guests: at("carol", c.guest)},
			"added": {Guests: at("bob", "carol", c.guest), NotTold: at("bob")},
		} {
			if r.Fields != nil {
				alice.stored = personalItem{UID: lunch, Component: ical.CompEvent}
			} else if alice.stored = before; c.guest == "bob" {
				r.Guests, r.NotTold = at("bob", "carol"), nil
			}
			out := alice.try(saveGuests, r)
			who, _ := out["refused"].([]any)
			if len(who) != 1 || out["body"] != nil || out["steps"] != nil || who[0].(map[string]any)["email"] != c.guest+"@example.test" {
				t.Errorf("%s, %s: %v", name, what, out)
			}
			if len(activeAccount.PendingPins) != 0 {
				t.Errorf("%s, %s: remembered somebody", name, what)
			}
		}
	}
	// Comparing the number settles it, also for somebody never seen before.
	wipeAccount()
	alice.pins, alice.stored = unmet, personalItem{UID: lunch, Component: ical.CompEvent}
	w.served["bob"] = bob.m.reset(t, "bob@example.test")
	who := alice.try(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")})["refused"].([]any)[0].(map[string]any)
	is(t, "keys reset", who, map[string]any{"account": "bob", "trust": clientcore.TrustChanged})
	out := invokeAccount(t, confirmContact, mustJSON(t, confirmRequest{Binding: strings.Repeat("e", 64), Pins: alice.pins, Account: "bob",
		Contact: w.served["bob"], Head: who["head"].(string), Compared: true}))
	for _, st := range steps(t, out) {
		var b struct{ Record, Sealed []byte }
		json.Unmarshal([]byte(st.Body), &b)
		alice.pins = append(alice.pins, pinSnapshot{Record: b.Record, Sealed: b.Sealed, AccountKeyVersion: 1})
	}
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 0)
	// An answer goes to the organizer under the same rule.
	alice.pins, alice.stored = known, before
	delete(w.served, "alice")
	mallory := w.join(t, enrollMemberAs(t, "mallory", "alice@example.test"))
	w.served["alice"] = alice.m.chains()
	bob.inbox = bob.inbox[:1]
	bob.do(fileInboxItem, bob.newest(guestRequest{Unconfirmed: true, Contacts: map[string]contactChains{}}), 0)
	for name, c := range map[string]map[string]contactChains{"two at the address": {"alice": w.served["alice"], "mallory": mallory.m.chains()},
		"keys reset": {"alice": alice.m.reset(t, "alice@example.test")}} {
		if out := bob.try(answerGuests, guestRequest{Answer: "ACCEPTED", Contacts: c}); out["refused"] == nil || out["body"] != nil {
			t.Errorf("answered, %s: %v", name, out)
		}
	}
}

// Nobody is remembered who isn't told anything: not when the event is called off, nor when they are removed.
func TestGuestsNeverToldArentRemembered(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob", "carol")
	alice := w.people["alice"]
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob", "carol"), NotTold: at("bob", "carol")}, 0)
	was := alice.stored
	alice.do(saveGuests, guestRequest{Guests: at("carol"), NotTold: at("carol")}, 0)
	alice.stored = was
	alice.do(saveGuests, guestRequest{Cancel: true}, 0)
	// Left out is left out, however it is written.
	alice.stored = personalItem{UID: lunch, Component: ical.CompEvent}
	body := alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob", "carol"), NotTold: []string{" bob@example.test"}}, 1)
	if len(body.Messages) != 1 || body.Messages[0].Recipient != "mailto:carol@example.test" || len(body.NotTold) != 1 {
		t.Fatalf("bob was left out: %+v", body)
	}
	if out := alice.try(saveGuests, guestRequest{Guests: at("bob", "carol"), NotTold: at("bobby")}); out["error"] == nil {
		t.Fatalf("left out somebody who isn't a guest: %v", out)
	}
}

// What somebody signs after their key changed waits for the person, in both directions. It isn't dropped as
// old because an unsigned message came first.
func TestGuestsChangedKeyIsNotLost(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice, bob := w.people["alice"], w.people["bob"]
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 1)
	alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(10, "SECRET lunch")), Guests: at("bob")}, 0)
	bob.do(fileInboxItem, bob.newest(guestRequest{Unconfirmed: true, Contacts: map[string]contactChains{}}), 0)
	bob.do(answerGuests, guestRequest{Answer: "ACCEPTED"}, 1)

	again := w.join(t, enrollMember(t, "alice"))
	again.do(saveGuests, guestRequest{Fields: lunchAt(15, "SECRET other"), Guests: at("bob")}, 1) // an earlier version than the unsigned one
	r := bob.newest(guestRequest{Auto: true})
	if out := bob.try(fileInboxItem, r); out["refused"] == nil || out["drop"] != nil {
		t.Fatalf("a message under a changed key: %v", out)
	}
	got := bob.try(openInboxItem, r)
	is(t, "shown", got, map[string]any{"trust": clientcore.TrustChanged, "outcome": clientitip.InvitationBeside})
	is(t, "its event", got["event"].(map[string]any), map[string]any{"title": "SECRET other"})
}

// An answer signed with another key than the one remembered isn't filed, neither as theirs nor as nobody's,
// until the person has compared the number.
func TestGuestsAnswerUnderAChangedKey(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice, unmet := w.people["alice"], w.people["alice"].pins
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 1)
	stored, known := alice.stored, alice.pins
	// Another bob, whom a browser of alice's that remembers nobody invites to the same event.
	bob := w.join(t, enrollMember(t, "bob"))
	wipeAccount()
	alice.pins = unmet
	alice.do(remindGuests, guestRequest{To: at("bob")}, 1)
	bob.do(fileInboxItem, bob.newest(guestRequest{Answer: "ACCEPTED"}), 1)
	wipeAccount()
	alice.pins, alice.stored = known, stored
	is(t, "the answer", alice.try(openInboxItem, alice.newest(guestRequest{})), map[string]any{"kind": "answer", "trust": clientcore.TrustChanged, "answer": "ACCEPTED", "old": false})
	for name, r := range map[string]guestRequest{"by itself": {Auto: true}, "asked": {}, "unconfirmed": {Unconfirmed: true}} {
		out := alice.try(fileInboxItem, alice.newest(r))
		if who, _ := out["refused"].([]any); len(who) != 1 || out["body"] != nil || who[0].(map[string]any)["account"] != "bob" {
			t.Errorf("%s: %v", name, out)
		}
	}
	// It is shown as he signed it, whatever the server says beside it, and with a comment that doesn't open it
	// isn't shown as nobody's.
	tampered := alice.newest(guestRequest{})
	tampered.Inbox.Skeleton = strings.Replace(tampered.Inbox.Skeleton, "PARTSTAT=ACCEPTED", "PARTSTAT=DECLINED", 1)
	if tampered.Inbox.Skeleton == alice.newest(guestRequest{}).Inbox.Skeleton {
		t.Fatal("nothing was changed")
	}
	is(t, "another answer beside it", alice.try(openInboxItem, tampered), map[string]any{"trust": clientcore.TrustChanged, "answer": "ACCEPTED"})
	tampered.Inbox.Sealed = []byte("no comment")
	if out := alice.try(openInboxItem, tampered); out["error"] == nil {
		t.Errorf("a comment that doesn't open: %v", out)
	}
	// One that is filed already is dropped as ever, also when the key it was signed with changed since.
	r := alice.newest(guestRequest{Auto: true})
	alice.pins = unmet
	wipeAccount()
	alice.do(fileInboxItem, alice.newest(guestRequest{}), 1)
	alice.pins = known
	wipeAccount()
	if out := alice.try(fileInboxItem, r); out["drop"] != true {
		t.Errorf("an answer filed before: %v", out)
	}
}

// A mark goes along when the calendar it is in is deleted, so that an old message doesn't bring its
// event back.
func TestMoveMark(t *testing.T) {
	defer wipeAccount()
	w := newTown(t, "alice", "bob")
	alice, bob := w.people["alice"], w.people["bob"]
	alice.do(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at("bob")}, 1)
	alice.do(saveGuests, guestRequest{Edit: edited(lunchAt(10, "SECRET lunch")), Guests: at("bob")}, 0)
	late := bob.inbox[0]
	bob.do(fileInboxItem, bob.newest(guestRequest{Remove: true}), 1)
	c := bob.m.batch.Tasks
	alice.signIn()
	at := alice.m.batch.Tasks
	if out := invokeAccount(t, moveMark, mustJSON(t, ownSnapshot(alice.m)), mustJSON(t, alice.stored),
		mustJSON(t, personalSnapshot{ID: "tasks-alice", Chain: [][]byte{at.Create}, WrapRecord: at.WrapRecord, WrappedSeed: at.WrappedSeed, Metadata: at.Metadata})); out["error"] == nil {
		t.Fatalf("moved an event as a mark: %v", out)
	}
	other := personalSnapshot{ID: "tasks-bob", Chain: [][]byte{c.Create}, WrapRecord: c.WrapRecord, WrappedSeed: c.WrappedSeed, Metadata: c.Metadata}
	bob.signIn()
	out := invokeAccount(t, moveMark, mustJSON(t, ownSnapshot(bob.m)), mustJSON(t, bob.stored), mustJSON(t, other))
	var body guestBody
	if raw, _ := out["body"].(string); json.Unmarshal([]byte(raw), &body) != nil || len(body.Messages)+len(body.NotTold) != 0 || body.FoldInboxID != "" {
		t.Fatalf("move: %v", out)
	}
	moved := personalItem{UID: lunch, Component: ical.CompEvent, Skeleton: body.Skeleton, Sealed: body.Sealed}
	view := invokeAccount(t, readPersonalItem, mustJSON(t, other), mustJSON(t, moved))
	is(t, "the mark there", view["meeting"].(map[string]any), map[string]any{"mark": true, "organizer": "alice@example.test", "signed_by": bob.meeting()["signed_by"]})
	defer func() { exporting = nil }()
	exportBegin(nil)
	file, err := exportItem([][]byte{mustJSON(t, other), mustJSON(t, moved)})
	if err != nil || file.(map[string]any)["merged"] != true || len(wasmBytes(t, file.(map[string]any)["ics"].(js.Value))) != 0 {
		t.Fatalf("a mark in the exported file: %v, %v", file, err)
	}
	r := guestRequest{Binding: strings.Repeat("a", 64), Pins: bob.pins, Contacts: map[string]contactChains{"alice": w.served["alice"]}, Named: map[string]string{"alice@example.test": "alice"}, Inbox: late, Auto: true}
	if out := invokeAccount(t, fileInboxItem, mustJSON(t, other), mustJSON(t, moved), mustJSON(t, r)); out["drop"] != true {
		t.Fatalf("an old message after the move: %v", out)
	}
}

// Everybody whose keys were served is named with their number and what this account remembers of them.
func TestGuestPeople(t *testing.T) {
	w := newTown(t, "ann", "bob", "cleo")
	ann := w.people["ann"]
	ann.do(saveGuests, guestRequest{Fields: lunchAt(12, "SECRET"), Guests: at("bob")}, 1)
	people := func() map[string]map[string]any {
		t.Helper()
		out := map[string]map[string]any{}
		for _, v := range ann.try(guestPeople, guestRequest{})["people"].([]any) {
			p := v.(map[string]any)
			out[p["account"].(string)] = p
		}
		return out
	}
	got := people()
	if len(got) != 2 {
		t.Fatalf("people: %v", got)
	}
	is(t, "somebody told", got["bob"], map[string]any{"email": "bob@example.test", "trust": "known"})
	is(t, "somebody never met", got["cleo"], map[string]any{"email": "cleo@example.test", "trust": "new"})
	if n, _ := got["bob"]["safetyNumber"].(string); len(n) != 35 || n == got["cleo"]["safetyNumber"] {
		t.Errorf("safety numbers: %v and %v", n, got["cleo"]["safetyNumber"])
	}
	w.served["bob"] = w.people["bob"].m.reset(t, "bob@example.test")
	is(t, "another key", people()["bob"], map[string]any{"trust": "changed"})
}
