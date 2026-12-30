package api_test

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/kypost"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// inviting opens invitations inside an organization (KYCALENDAR_INVITATIONS=plan).
func inviting(c *config.Config) { c.Tenancy.Invitations = config.InvitationsPlan }

// putGuests saves the event at path through the guests route: over version etag, or as a new event.
func (c *p4Client) putGuests(path, etag string, body map[string]any) *httptest.ResponseRecorder {
	c.env.t.Helper()
	path += "/guests"
	h := c.proof("PUT", path)
	if etag == "" {
		h["If-None-Match"] = "*"
	} else {
		h["If-Match"] = etag
	}
	return e2eeReq(c.env.t, c.env.srv, c.sess, "PUT", path, body, h)
}

// guestWorld is alice, who invites, with a calendar of her own, and bob and dave, colleagues.
type guestWorld struct {
	*p5World
	dave     *p4Client
	cal, uid string
	n        int
	text     []byte // what message seals; a title when nil
}

func newGuestWorld(t *testing.T, opts ...func(*config.Config)) *guestWorld {
	t.Helper()
	w := &guestWorld{p5World: newP5World(t, append([]func(*config.Config){inviting}, opts...)...), cal: api.CalendarIDForTest("cal-alice-guests"), uid: "uid-lunch"}
	w.dave = w.env.enrollUser(p5User(t, w.st, "dave"))
	w.alice.createPersonalCalendar(w.cal, w.alice.fetchDir(w.alice))
	return w
}

func (w *guestWorld) path() string {
	return "/api/e2ee/v1/calendars/" + w.cal + "/objects/" + w.uid + ".ics"
}

// event is the readable half of alice's event; edits come last, as "OLD=>NEW".
func (w *guestWorld) event(seq int, guests []string, edits ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//KyCalendar//E2EE//EN\r\nBEGIN:VEVENT\r\nUID:%s\r\nSEQUENCE:%d\r\nDTSTAMP:20261209T090000Z\r\n", w.uid, seq)
	b.WriteString("DTSTART:20261214T090000Z\r\nDTEND:20261214T100000Z\r\nORGANIZER:mailto:alice@example.com\r\n")
	for _, g := range guests {
		b.WriteString("ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:" + g + "\r\n")
	}
	b.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")
	s := b.String()
	for _, e := range edits {
		from, to, _ := strings.Cut(e, "=>")
		if !strings.Contains(s, from) {
			w.t.Fatalf("no %q in %s", from, s)
		}
		s = strings.Replace(s, from, to, 1)
	}
	return s
}

// message is a signed envelope from c about event to addr (to its inbox, or skeleton-only for nil).
func (w *guestWorld) message(c *p4Client, addr string, to *p4Client, method, event string, seq int) map[string]any {
	w.t.Helper()
	sk := strings.Replace(event, "BEGIN:VEVENT", "METHOD:"+method+"\r\nBEGIN:VEVENT", 1)
	if method == "CANCEL" && !strings.Contains(sk, "STATUS:CANCELLED") {
		sk = strings.Replace(sk, "ORGANIZER:", "STATUS:CANCELLED\r\nORGANIZER:", 1)
	}
	id := p5MessageID(w.t)
	env := contentkey.Envelope{Org: string(p5Org), SenderAccount: c.user.ID, RecipientAccount: "mailto:" + addr, Method: method, UID: w.uid,
		Sequence: uint64(seq), DTStamp: "20261209T090000Z", Provenance: "client", SkeletonHash: contentkey.SkeletonHash([]byte(sk)), MessageID: id}
	var rec contentkey.Record
	var ct []byte
	var err error
	if to != nil {
		env.RecipientAccount = to.user.ID
		rec, ct, err = contentkey.SealEnvelope(env, to.dev.InboxVer, to.dev.InboxKey.PublicKey(), []byte(cmp.Or(string(w.text), "SUMMARY:"+p5Marker)))
	} else {
		rec, err = env.Record(nil)
	}
	if err != nil {
		w.t.Fatal(err)
	}
	w.sign(c, &rec)
	body := map[string]any{"recipient": "mailto:" + addr, "method": method, "uid": w.uid, "message_id": id, "skeleton": sk, "envelope_record": rec.Encode()}
	if ct != nil {
		body["sealed"] = ct
	}
	return body
}

func (w *guestWorld) sign(c *p4Client, rec *contentkey.Record) {
	w.t.Helper()
	if err := rec.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: c.user.ID, Version: c.dev.DeviceID}, c.dev.DeviceSign); err != nil {
		w.t.Fatal(err)
	}
}

// reply is c's signed answer to alice, for one date if rid says which (a UTC date-time).
func (w *guestWorld) reply(c *p4Client, partstat string, seq int, rid ...string) map[string]any {
	w.t.Helper()
	edits, date := []string{"NEEDS-ACTION=>" + partstat}, strings.Join(rid, "")
	if date != "" {
		edits = append(edits, "DTSTART:20261214T090000Z\r\nDTEND:20261214T100000Z=>RECURRENCE-ID:"+date+"\r\nDTSTART:"+date)
	}
	sk := strings.Replace(w.event(seq, []string{c.user.Email}, edits...), "BEGIN:VEVENT", "METHOD:REPLY\r\nBEGIN:VEVENT", 1)
	rec, err := contentkey.NewRecord(contentkey.TypeReply, string(p5Org), []byte(c.user.ID), nil, []byte(w.alice.user.ID), nil,
		[]byte(w.uid), []byte(date), fmt.Append(nil, seq), []byte("20261209T090000Z"), []byte(partstat), nil)
	if err != nil {
		w.t.Fatal(err)
	}
	w.sign(c, &rec)
	return map[string]any{"recipient": "mailto:alice@example.com", "method": "REPLY", "uid": w.uid, "recurrence_id": date, "message_id": p5MessageID(w.t),
		"skeleton": sk, "envelope_record": rec.Encode()}
}

func (w *guestWorld) notTold(addr string) map[string]any {
	return map[string]any{"recipient": "mailto:" + addr, "message_id": p5MessageID(w.t)}
}

// save is one change's body; each has other sealed bytes, as a client's sealing does.
func (w *guestWorld) save(event string, messages []map[string]any, notTold ...map[string]any) map[string]any {
	w.t.Helper()
	w.n++
	part := contentkey.PartV2{Kind: contentkey.PartBase, Seq: uint64(w.n), Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: fmt.Append(nil, "ct-", w.n)}
	return map[string]any{"skeleton": event, "sealed": e2eeMustKCP2(w.t, part), "messages": messages, "not_told": notTold}
}

// unchanged is save for a change that is nothing new to the guests.
func (w *guestWorld) unchanged(event string, messages []map[string]any) map[string]any {
	body := w.save(event, messages)
	body["guests_unchanged"] = true
	return body
}

// ok is r's ETag, for a change that must have been stored.
func (w *guestWorld) ok(r *httptest.ResponseRecorder) string {
	w.t.Helper()
	if r.Code != http.StatusOK && r.Code != http.StatusCreated {
		w.t.Fatalf("save: %d %s", r.Code, r.Body.String())
	}
	return r.Header().Get("ETag")
}

func (w *guestWorld) db() *sql.DB { return w.env.db() }

// db is the server's database, for what the API can't set.
func (e *p4Env) db() *sql.DB {
	e.t.Helper()
	driver := "sqlite"
	if e.cfg.Database.Driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, e.cfg.Database.DSN)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { db.Close() })
	return db
}

// invite stores a new event with bob and dave, both told, and returns its ETag.
func (w *guestWorld) invite() string {
	w.t.Helper()
	ev := w.event(0, []string{"bob@example.com", "dave@example.com"})
	return w.ok(w.alice.putGuests(w.path(), "", w.save(ev, []map[string]any{
		w.message(w.alice, "bob@example.com", w.bob, "REQUEST", ev, 0), w.message(w.alice, "dave@example.com", w.dave, "REQUEST", ev, 0)})))
}

// stored is the event's row, nil for none.
func (w *guestWorld) stored() *store.CalendarObject {
	w.t.Helper()
	o, err := w.st.E2EE().GetSealedObject(w.ctx, p5Org, w.cal, w.uid+".ics")
	if err != nil {
		return nil
	}
	return o
}

func (w *guestWorld) states(c *p4Client, ids ...any) map[string]string {
	w.t.Helper()
	r := e2eeReq(w.t, w.srv, c.sess, "POST", "/api/e2ee/v1/outbox/states", map[string]any{"message_ids": ids}, nil)
	var out struct {
		States []struct {
			MessageID string `json:"message_id"`
			State     string
			Reason    string
		}
	}
	if err := json.Unmarshal(r.Body.Bytes(), &out); r.Code != http.StatusOK || err != nil {
		w.t.Fatalf("states: %d %s", r.Code, r.Body.String())
	}
	got := map[string]string{}
	for _, s := range out.States {
		got[s.MessageID] = strings.TrimSuffix(s.State+" "+s.Reason, " ")
	}
	return got
}

// The organizer's change and what tells the guests are stored together, or not at all.
func TestGuestsEventAndMessagesAreOneWrite(t *testing.T) {
	w := newGuestWorld(t)
	guests := []string{"bob@example.com", "dave@example.com"}
	ev := w.event(0, guests)
	toBob, toDave := w.message(w.alice, guests[0], w.bob, "REQUEST", ev, 0), w.message(w.alice, guests[1], w.dave, "REQUEST", ev, 0)
	body := w.save(ev, []map[string]any{toBob, toDave})
	r := w.alice.putGuests(w.path(), "", body)
	if etag := w.ok(r); r.Code != http.StatusCreated || w.stored() == nil || w.stored().ETag != etag || len(w.due()) != 2 {
		t.Fatalf("created: %d, %d messages", r.Code, len(w.due()))
	}
	if got := w.states(w.alice, toBob["message_id"], toDave["message_id"]); got[toBob["message_id"].(string)] != "pending" || len(got) != 2 {
		t.Fatalf("states before delivery: %v", got)
	}

	// The answer got lost: the same request again changes nothing and sends nothing twice.
	seq := w.stored().PartsVersion
	again := w.alice.putGuests(w.path(), "", body)
	if again.Code != http.StatusOK || again.Header().Get("ETag") != r.Header().Get("ETag") || len(w.due()) != 2 || w.stored().PartsVersion != seq {
		t.Fatalf("the same request again: %d %s, %d messages", again.Code, again.Body.String(), len(w.due()))
	}
	// Two of the same request at once: the second one reaches the write after the first one's.
	twin := *w.stored()
	if created, err := w.st.E2EE().PutGuestObject(w.ctx, p5Org, &twin, "", nil, w.due(), store.OwnerLimits{}); created || err != nil || twin.ETag != r.Header().Get("ETag") || len(w.due()) != 2 {
		t.Fatalf("the same write at once: %v, %v, %d messages", created, err, len(w.due()))
	}
	// The same event again, but one message says something else under its old ID: that one was never
	// queued, so it is no success. Also when both arrive at once.
	for what, edit := range map[string]func(map[string]any){
		"other text":     func(m map[string]any) { m["sealed"] = []byte("other") },
		"other times":    func(m map[string]any) { m["skeleton"] = strings.Replace(ev, "SEQUENCE:0", "SEQUENCE:1", 1) },
		"other record":   func(m map[string]any) { m["envelope_record"] = []byte("other") },
		"another method": func(m map[string]any) { m["method"] = "CANCEL" },
		"another guest":  func(m map[string]any) { m["recipient"] = "mailto:carol@example.com" },
	} {
		other := maps.Clone(toBob)
		edit(other)
		req := maps.Clone(body)
		req["messages"] = []map[string]any{other, toDave}
		if r := w.alice.putGuests(w.path(), "", req); r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "message_id_used") || len(w.due()) != 2 {
			t.Fatalf("the same ID, %s: %d %s", what, r.Code, r.Body.String())
		}
	}
	req := maps.Clone(body)
	req["messages"], req["not_told"] = []map[string]any{toDave}, []map[string]any{{"recipient": toBob["recipient"], "message_id": toBob["message_id"]}}
	if r := w.alice.putGuests(w.path(), "", req); r.Code != http.StatusConflict {
		t.Fatalf("the same ID, not told now: %d %s", r.Code, r.Body.String())
	}
	changed := w.due()
	changed[0].Sealed = []byte("other")
	if _, err := w.st.E2EE().PutGuestObject(w.ctx, p5Org, &twin, "", nil, changed, store.OwnerLimits{}); !errors.Is(err, store.ErrMessageIDUsed) {
		t.Fatalf("another message at once: %v", err)
	}
	w.deliver()
	if again := w.alice.putGuests(w.path(), "", body); again.Code != http.StatusOK || len(w.due()) != 0 || len(w.inbox(w.bob.user)) != 1 {
		t.Fatalf("again after delivery: %d %s", again.Code, again.Body.String())
	}
	if got := w.states(w.alice, toBob["message_id"], toDave["message_id"]); got[toBob["message_id"].(string)] != "delivered" {
		t.Fatalf("states after delivery: %v", got)
	}
	// Nobody but the sender learns of a message.
	if got := w.states(w.bob, toBob["message_id"], toDave["message_id"]); len(got) != 0 {
		t.Fatalf("bob reads alice's delivery states: %v", got)
	}

	// Two browsers change the same event: the second one's change and messages are both refused.
	etag := r.Header().Get("ETag")
	move := func(hour string) map[string]any {
		ev := w.event(1, guests, "T090000Z\r\nDTEND=>T"+hour+"0000Z\r\nDTEND")
		return w.save(ev, []map[string]any{w.message(w.alice, guests[0], w.bob, "REQUEST", ev, 1), w.message(w.alice, guests[1], w.dave, "REQUEST", ev, 1)})
	}
	w.ok(w.alice.putGuests(w.path(), etag, move("07")))
	if r := w.alice.putGuests(w.path(), etag, move("08")); r.Code != http.StatusPreconditionFailed || len(w.due()) != 2 || !strings.Contains(string(w.stored().Data), "T070000Z") {
		t.Fatalf("the second browser: %d %s, %d messages", r.Code, r.Body.String(), len(w.due()))
	}

	// A message ID used before would be taken for the old message and never sent.
	before := w.stored().ETag
	ev = w.event(1, guests, "T090000Z\r\nDTEND=>T070000Z\r\nDTEND")
	m := w.message(w.alice, guests[0], w.bob, "REQUEST", ev, 1)
	before = w.ok(w.alice.putGuests(w.path(), before, w.unchanged(ev, []map[string]any{m})))
	if r := w.alice.putGuests(w.path(), before, w.unchanged(ev, []map[string]any{m})); r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "message_id_used") || w.stored().ETag != before {
		t.Fatalf("a message ID used before: %d %s", r.Code, r.Body.String())
	}

	if r := e2eeReq(t, w.srv, w.alice.sess, "PUT", w.path()+"/guests", w.save(ev, nil), w.alice.proof("PUT", w.path()+"/guests")); r.Code != http.StatusPreconditionRequired {
		t.Fatalf("without a version: %d %s", r.Code, r.Body.String())
	}
	if r := e2eeReq(t, w.srv, w.alice.sess, "PUT", w.path()+"/guests", w.save(ev, nil), map[string]string{"If-Match": before}); r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "verified_device_required") {
		t.Fatalf("without a device proof: %d %s", r.Code, r.Body.String())
	}
}

// Every guest is accounted for once, and what a message says fits the event it is stored with.
func TestGuestsEveryoneIsAccountedFor(t *testing.T) {
	w := newGuestWorld(t)
	const bob, dave = "bob@example.com", "dave@example.com"
	etag := w.invite()
	old := w.stored()
	req := func(ev string, seq int, addr string, to *p4Client) map[string]any {
		return w.message(w.alice, addr, to, "REQUEST", ev, seq)
	}
	refused := func(name string, body map[string]any, status int, code string, about ...string) {
		t.Helper()
		n := len(w.due())
		r := w.alice.putGuests(w.path(), etag, body)
		var got struct {
			Code   string
			Guests []string
		}
		_ = json.Unmarshal(r.Body.Bytes(), &got)
		if r.Code != status || got.Code != code || !slices.Equal(got.Guests, append([]string{}, about...)) {
			t.Errorf("%s: %d %s, want %s about %v", name, r.Code, r.Body.String(), code, about)
		}
		if w.stored().ETag != etag || len(w.due()) != n {
			t.Errorf("%s: something was stored", name)
		}
	}
	moved := w.event(1, []string{bob, dave}, "DTSTART:20261214T09=>DTSTART:20261214T08")
	refused("a guest forgotten", w.save(moved, []map[string]any{req(moved, 1, bob, w.bob)}), 422, "guest_missing", dave)
	refused("nobody told", w.save(moved, nil), 422, "guest_missing", bob, dave)
	renamed := w.event(1, []string{bob, dave})
	refused("a new title told to nobody", w.save(renamed, nil), 422, "guest_missing", bob, dave)
	refused("a guest twice", w.save(moved, []map[string]any{req(moved, 1, bob, w.bob), req(moved, 1, bob, w.bob), req(moved, 1, dave, w.dave)}), 422, "guest_twice", bob)
	refused("told and not told", w.save(moved, []map[string]any{req(moved, 1, bob, w.bob), req(moved, 1, dave, w.dave)}, w.notTold(bob)), 422, "guest_twice", bob)
	alone := w.event(1, []string{bob})
	refused("a removed guest forgotten", w.save(alone, []map[string]any{req(alone, 1, bob, w.bob)}), 422, "guest_missing", dave)
	refused("a removed guest invited", w.save(alone, []map[string]any{req(alone, 1, bob, w.bob), req(alone, 1, dave, w.dave)}), 422, "bad_message", dave)
	refused("a guest who stays told it is off", w.save(moved, []map[string]any{req(moved, 1, bob, w.bob), w.message(w.alice, dave, w.dave, "CANCEL", moved, 1)}), 422, "bad_message", dave)
	refused("somebody else not told", w.save(moved, []map[string]any{req(moved, 1, bob, w.bob), req(moved, 1, dave, w.dave)}, w.notTold("carol@example.com")), 422, "bad_guest", "carol@example.com")
	refused("another time in the invitation", w.save(moved, []map[string]any{req(w.event(1, []string{bob, dave}), 1, bob, w.bob), req(moved, 1, dave, w.dave)}), 422, "bad_message", bob)
	refused("another version in the invitation", w.save(moved, []map[string]any{req(strings.Replace(moved, "SEQUENCE:1", "SEQUENCE:9", 1), 9, bob, w.bob), req(moved, 1, dave, w.dave)}), 422, "bad_message", bob)
	twice := w.event(1, []string{bob, dave, bob})
	refused("a guest listed twice", w.save(twice, []map[string]any{req(twice, 1, bob, w.bob), req(twice, 1, dave, w.dave)}), 422, "bad_guest")
	refused("another organizer", w.save(strings.Replace(moved, "ORGANIZER:mailto:alice", "ORGANIZER:mailto:bob", 1), nil), 403, "not_organizer")
	other := strings.Replace(moved, "UID:"+w.uid, "UID:uid-other", 1)
	refused("another UID", w.save(other, nil), 422, "bad_event")
	for name, line := range map[string]string{"RRULE": "RRULE:FREQ=HOURLY", "RDATE": "RDATE:20261221T090000Z"} {
		ev := w.event(1, []string{bob, dave}, "ORGANIZER:=>"+line+"\r\nORGANIZER:")
		refused(name, w.save(ev, []map[string]any{req(ev, 1, bob, w.bob), req(ev, 1, dave, w.dave)}), 422, "event_repeats")
		refused(name+" in a message", w.save(moved, []map[string]any{req(ev, 1, bob, w.bob), req(moved, 1, dave, w.dave)}), 422, "event_repeats")
	}
	oneDate := w.event(1, []string{bob, dave}, "ORGANIZER:=>RECURRENCE-ID:20261214T090000Z\r\nORGANIZER:")
	refused("one date without its series", w.save(oneDate, nil), 422, "bad_event")
	about := req(moved, 1, bob, w.bob)
	about["recurrence_id"] = "20261214T090000Z"
	refused("an invitation to one date", w.save(moved, []map[string]any{about, req(moved, 1, dave, w.dave)}), 422, "bad_message")
	outside := w.event(1, []string{bob, dave, "eve@other.example"})
	refused("somebody outside", w.save(outside, []map[string]any{req(outside, 1, bob, w.bob), req(outside, 1, dave, w.dave), req(outside, 1, "eve@other.example", nil)}), 422, "guest_outside", "eve@other.example")
	refused("somebody outside, not told", w.save(outside, []map[string]any{req(outside, 1, bob, w.bob), req(outside, 1, dave, w.dave)}, w.notTold("eve@other.example")), 422, "guest_outside", "eve@other.example")
	// Members, somebody at another domain and an address of ours nobody has: refused as a whole, and named.
	mixed := w.event(1, []string{bob, dave, "eve@other.example", "nobody@example.com"})
	refused("mixed guests", w.save(mixed, []map[string]any{req(mixed, 1, bob, w.bob), req(mixed, 1, dave, w.dave), req(mixed, 1, "eve@other.example", nil), req(mixed, 1, "nobody@example.com", nil)}),
		422, "guest_outside", "eve@other.example", "nobody@example.com")
	forged := req(moved, 1, dave, w.dave)
	forged["recipient"] = "mailto:" + bob
	refused("a message sealed for somebody else", w.save(moved, []map[string]any{forged, req(moved, 1, dave, w.dave)}), 422, "bad_record")
	long := req(moved, 1, bob, w.bob)
	long["sealed"] = bytes.Repeat([]byte{1}, 45<<10)
	refused("too much text", w.save(moved, []map[string]any{long, req(moved, 1, dave, w.dave)}), 422, "text_too_long")
	many := make([]string, 26)
	entries := make([]map[string]any, len(many))
	for i := range many {
		many[i] = fmt.Sprintf("g%02d@example.com", i)
		entries[i] = w.notTold(many[i])
	}
	refused("26 guests", w.save(w.event(1, many), nil, append(entries, w.notTold(bob), w.notTold(dave))...), 422, "too_many_guests")
	if !bytes.Equal(w.stored().Sealed, old.Sealed) {
		t.Fatal("the stored event changed")
	}

	// A guest left out by choice is stored as such, and stays visible to the organizer alone.
	skip := w.notTold(dave)
	etag = w.ok(w.alice.putGuests(w.path(), etag, w.save(moved, []map[string]any{req(moved, 1, bob, w.bob)}, skip)))
	w.deliver()
	if got := w.states(w.alice, skip["message_id"]); got[skip["message_id"].(string)] != "not_told" {
		t.Fatalf("dave isn't told: %v", got)
	}
	if n := len(w.inbox(w.dave.user)); n != 1 {
		t.Fatalf("dave has %d messages, want only the first", n)
	}
	// An answer filed, or a message sent again, tells only whom it names. The organizer's side says so:
	// a new title or text looks just the same to the server. It can't be said of a change the server sees.
	refused("other text, and no word about the guests", w.save(moved, nil), 422, "guest_missing", bob, dave)
	again := w.event(2, []string{bob, dave}, "DTSTART:20261214T09=>DTSTART:20261214T08")
	for name, ev := range map[string]string{"a new version": again, "another time": w.event(1, []string{bob, dave}), "a guest removed": alone, "called off": strings.Replace(moved, "ORGANIZER:", "STATUS:CANCELLED\r\nORGANIZER:", 1)} {
		about := []string{bob, dave}
		refused(name+", said to be unchanged", w.unchanged(ev, nil), 422, "guest_missing", about...)
	}
	answered := strings.Replace(moved, "NEEDS-ACTION:mailto:bob", "ACCEPTED:mailto:bob", 1)
	etag = w.ok(w.alice.putGuests(w.path(), etag, w.unchanged(answered, nil)))
	etag = w.ok(w.alice.putGuests(w.path(), etag, w.unchanged(answered, []map[string]any{req(answered, 1, dave, w.dave)})))
	w.deliver()
	if n := len(w.inbox(w.dave.user)); n != 2 {
		t.Fatalf("dave has %d messages after sending again", n)
	}
	// Removing dave cancels for him; the cancellation can be sent again though he is no guest now.
	alone = w.event(2, []string{bob}, "DTSTART:20261214T09=>DTSTART:20261214T08")
	etag = w.ok(w.alice.putGuests(w.path(), etag, w.save(alone, []map[string]any{req(alone, 2, bob, w.bob), w.message(w.alice, dave, w.dave, "CANCEL", alone, 2)})))
	etag = w.ok(w.alice.putGuests(w.path(), etag, w.unchanged(alone, []map[string]any{w.message(w.alice, dave, w.dave, "CANCEL", alone, 2)})))
	// Calling it off: everyone gets a cancellation, and the event stays. Then only its mark is left.
	off := strings.Replace(w.event(3, []string{bob}, "DTSTART:20261214T09=>DTSTART:20261214T08"), "ORGANIZER:", "STATUS:CANCELLED\r\nORGANIZER:", 1)
	refused("an invitation to a cancelled event", w.save(off, []map[string]any{req(off, 3, bob, w.bob)}), 422, "bad_message", bob)
	etag = w.ok(w.alice.putGuests(w.path(), etag, w.save(off, []map[string]any{w.message(w.alice, bob, w.bob, "CANCEL", off, 3)})))
	mark := strings.Replace(w.event(3, nil, "DTSTART:20261214T09=>DTSTART:20261214T08"), "ORGANIZER:", "STATUS:CANCELLED\r\nORGANIZER:", 1)
	refused("a guest dropped with the mark", w.save(mark, nil), 422, "guest_missing", bob)
	etag = w.ok(w.alice.putGuests(w.path(), etag, w.save(mark, []map[string]any{w.message(w.alice, bob, w.bob, "CANCEL", off, 3)})))
	plain := e2eeV2Skel(w.uid)
	r := w.alice.putGuests("/api/e2ee/v1/calendars/"+w.cal+"/objects/plain.ics", "", w.save(plain, nil))
	if r.Code != 422 || !strings.Contains(r.Body.String(), "no_guests") {
		t.Fatalf("an event without guests: %d %s", r.Code, r.Body.String())
	}
}

// The ordinary routes never change an event with guests, whether or not invitations are open; a
// client that doesn't know the guests route can't leave anybody uninformed.
func TestGuestsOldRoutesRefuse(t *testing.T) {
	w := newGuestWorld(t)
	put := func(etag, ev string) *httptest.ResponseRecorder {
		t.Helper()
		h := w.alice.proof("PUT", w.path())
		if etag != "" {
			h["If-Match"] = etag
		}
		body := w.save(ev, nil)
		delete(body, "messages")
		delete(body, "not_told")
		return e2eeReq(t, w.srv, w.alice.sess, "PUT", w.path(), body, h)
	}
	remove := func(etag string) *httptest.ResponseRecorder {
		h := w.alice.proof("DELETE", w.path())
		h["If-Match"] = etag
		return e2eeReq(t, w.srv, w.alice.sess, "DELETE", w.path(), nil, h)
	}
	refused := func(name string, r *httptest.ResponseRecorder, etag string) {
		t.Helper()
		if r.Code != 422 || !strings.Contains(r.Body.String(), `"event_has_guests"`) {
			t.Errorf("%s: %d %s", name, r.Code, r.Body.String())
		}
		if o := w.stored(); (o == nil) != (etag == "") || (o != nil && o.ETag != etag) {
			t.Errorf("%s: the event changed", name)
		}
	}
	guests := []string{"bob@example.com", "dave@example.com"}
	refused("a new event with guests", put("", w.event(0, guests)), "")
	mine := strings.Replace(w.event(0, nil), "ORGANIZER:mailto:alice@example.com\r\n", "", 1)
	etag := w.ok(put("", mine))
	refused("guests added", put(etag, w.event(1, guests)), etag)
	if r := remove(etag); r.Code != http.StatusNoContent {
		t.Fatalf("an event without guests is deleted as before: %d %s", r.Code, r.Body.String())
	}
	etag = w.invite()
	refused("guests emptied", put(etag, mine), etag)
	refused("guests changed", put(etag, w.event(1, guests[:1])), etag)
	refused("only the text changed", put(etag, w.event(0, guests)), etag)
	refused("deleted", remove(etag), etag)
	refused("deleted, any version", remove("*"), etag)
	off := strings.Replace(w.event(1, nil), "ORGANIZER:", "STATUS:CANCELLED\r\nORGANIZER:", 1)
	etag = w.ok(w.alice.putGuests(w.path(), etag, w.save(off, nil, w.notTold(guests[0]), w.notTold(guests[1]))))
	refused("a mark replaced", put(etag, mine), etag)
	refused("a mark deleted", remove(etag), etag)

	shut := newGuestWorld(t, func(c *config.Config) { c.Tenancy.Invitations = config.InvitationsOff })
	w = shut
	refused("a new event with guests, invitations off", put("", w.event(0, guests)), "")
}

// With invitations off nobody is invited, but what exists can still be called off and answered.
func TestGuestsSwitch(t *testing.T) {
	w := newGuestWorld(t)
	etag := w.invite()
	w.deliver()
	w.env.cfg.Tenancy.Invitations = config.InvitationsOff
	const bob, dave = "bob@example.com", "dave@example.com"
	three := w.event(1, []string{bob, dave, "carol@example.com"})
	r := w.alice.putGuests(w.path(), etag, w.save(three, []map[string]any{w.message(w.alice, bob, w.bob, "REQUEST", three, 1),
		w.message(w.alice, dave, w.dave, "REQUEST", three, 1), w.message(w.alice, "carol@example.com", nil, "REQUEST", three, 1)}))
	if r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "invitations_unavailable") {
		t.Fatalf("a third guest: %d %s", r.Code, r.Body.String())
	}
	fresh := *w
	fresh.uid = "uid-new"
	for name, ev := range map[string]string{"a new event": fresh.event(0, []string{bob}), "somebody's event from a file": strings.Replace(fresh.event(0, []string{"alice@example.com"}), "ORGANIZER:mailto:alice", "ORGANIZER:mailto:bob", 1)} {
		if r := w.alice.putGuests(fresh.path(), "", fresh.save(ev, nil, func() []map[string]any {
			if strings.Contains(ev, "ORGANIZER:mailto:alice") {
				return []map[string]any{w.notTold(bob)}
			}
			return nil
		}()...)); r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "invitations_unavailable") {
			t.Fatalf("%s: %d %s", name, r.Code, r.Body.String())
		}
	}
	// Nor in place of an ordinary event.
	theirs := strings.Replace(fresh.event(0, []string{"alice@example.com"}), "ORGANIZER:mailto:alice", "ORGANIZER:mailto:bob", 1)
	plain := strings.Replace(fresh.event(0, nil), "ORGANIZER:mailto:alice@example.com\r\n", "", 1)
	h := w.alice.proof("PUT", fresh.path())
	h["If-None-Match"] = "*"
	was := w.ok(e2eeReq(t, w.srv, w.alice.sess, "PUT", fresh.path(), map[string]any{"skeleton": plain, "sealed": w.save(plain, nil)["sealed"]}, h))
	r = w.alice.putGuests(fresh.path(), was, w.save(theirs, nil))
	if r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "invitations_unavailable") {
		t.Fatalf("in place of an ordinary event: %d %s", r.Code, r.Body.String())
	}
	if now, err := w.st.E2EE().GetSealedObject(t.Context(), p5Org, w.cal, fresh.uid+".ics"); err != nil || now.ETag != was {
		t.Fatalf("the ordinary event changed: %v %v", now, err)
	}
	// The mark of an ended event moves with its calendar, and is no way to the event.
	fresh.uid = "uid-mark"
	theirs = strings.Replace(theirs, "uid-new", fresh.uid, 1)
	marked := w.ok(w.alice.putGuests(fresh.path(), "", fresh.save(strings.Replace(strings.Replace(fresh.event(1, nil), "ORGANIZER:", "STATUS:CANCELLED\r\nORGANIZER:", 1), "mailto:alice", "mailto:bob", 1), nil)))
	r = w.alice.putGuests(fresh.path(), marked, w.save(theirs, nil))
	if r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "invitations_unavailable") {
		t.Fatalf("in place of a mark: %d %s", r.Code, r.Body.String())
	}
	// bob files and accepts what alice sent before.
	b := w.bobFiles("ACCEPTED", w.reply(w.bob, "ACCEPTED", 0))
	w.ok(b)
	// His answer files into alice's event, and makes no new copy of anything.
	w.deliver()
	answer := w.inbox(w.alice.user)
	if len(answer) != 1 || answer[0].Method != "REPLY" {
		t.Fatalf("alice's inbox: %+v", answer)
	}
	body := w.save(strings.Replace(theirs, "uid-mark", "uid-other", 1), nil)
	body["fold_inbox_id"] = answer[0].ID
	fresh.uid = "uid-other"
	r = w.alice.putGuests(fresh.path(), "", body)
	if r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "invitations_unavailable") {
		t.Fatalf("a new copy that files an answer: %d %s", r.Code, r.Body.String())
	}
	off := strings.Replace(w.event(1, []string{bob, dave}), "ORGANIZER:", "STATUS:CANCELLED\r\nORGANIZER:", 1)
	w.ok(w.alice.putGuests(w.path(), etag, w.save(off, []map[string]any{w.message(w.alice, bob, w.bob, "CANCEL", off, 1), w.message(w.alice, dave, w.dave, "CANCEL", off, 1)})))
	// Dave, who never filed the event, files that it is off, and not the event itself.
	w.deliver()
	daveCal := api.CalendarIDForTest("cal-dave-guests")
	w.dave.createPersonalCalendar(daveCal, w.dave.fetchDir(w.alice, w.dave))
	items := w.inbox(w.dave.user)
	i := slices.IndexFunc(items, func(it store.SchedulingInboxItem) bool { return it.Method == "CANCEL" })
	if i < 0 {
		t.Fatalf("dave's inbox: %+v", items)
	}
	for _, c := range []struct {
		event string
		code  int
	}{{w.event(1, []string{bob, dave}), http.StatusForbidden}, {off, http.StatusCreated}} {
		body := w.save(c.event, nil)
		body["fold_inbox_id"] = items[i].ID
		if r := w.dave.putGuests("/api/e2ee/v1/calendars/"+daveCal+"/objects/"+w.uid+".ics", "", body); r.Code != c.code {
			t.Fatalf("a cancellation filed: %d %s, want %d", r.Code, r.Body.String(), c.code)
		}
	}
}

// With invitations off a changed time goes to nobody, a guest of before or whoever has their address
// now. The organizer can still save it and say that the guests aren't told.
func TestGuestsNoRequestWhileOff(t *testing.T) {
	w := newGuestWorld(t)
	etag := w.invite()
	w.deliver()
	w.env.cfg.Tenancy.Invitations = config.InvitationsOff
	const bob, dave = "bob@example.com", "dave@example.com"
	later := w.event(1, []string{bob, dave}, "20261214T090000Z=>20261214T093000Z")
	refused := func(name string, to *p4Client) {
		t.Helper()
		r := w.alice.putGuests(w.path(), etag, w.save(later, []map[string]any{w.message(w.alice, bob, to, "REQUEST", later, 1)}, w.notTold(dave)))
		if r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "invitations_unavailable") {
			t.Errorf("%s: %d %s", name, r.Code, r.Body.String())
		}
		if o := w.stored(); o == nil || o.ETag != etag {
			t.Errorf("%s: the event changed", name)
		}
	}
	refused("a guest of before", w.bob)
	for _, m := range []struct{ id, email string }{{w.bob.user.ID, "earlier-" + bob}, {w.carol.ID, bob}} {
		u, err := w.st.Users().GetUserByID(w.ctx, m.id)
		if err == nil {
			u.Email = m.email
			err = w.st.Users().UpdateUser(w.ctx, u)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	refused("the address's next owner", nil)
	w.deliver()
	if b, c := len(w.inbox(w.bob.user)), len(w.inbox(w.carol)); b != 1 || c != 0 {
		t.Errorf("bob has %d messages, carol %d, want the first invitation and none", b, c)
	}
	w.ok(w.alice.putGuests(w.path(), etag, w.save(later, nil, w.notTold(bob), w.notTold(dave))))
	w.deliver()
	if n := len(w.inbox(w.carol)); n != 0 {
		t.Errorf("carol got %d messages", n)
	}
}

// A hosted server's outbox takes nothing an organizer says to guests, to a colleague or by mail, in any
// spelling and whether or not invitations are on: that goes only with the event, where every guest is
// accounted for. An answer goes out.
func TestOutboxTakesNoOrganizersMessage(t *testing.T) {
	w := newGuestWorld(t)
	const bob = "bob@example.com"
	ev := w.event(0, []string{bob})
	spelled := w.message(w.alice, bob, w.bob, "REQUEST", ev, 0)
	spelled["method"] = " request"
	mail := func(method string) map[string]any {
		b := kypostBody("pat@partner.example", p5MessageID(t), time.Now().Add(time.Hour))
		b["method"] = method
		return b
	}
	as := func(method string) map[string]any { return w.message(w.alice, bob, w.bob, method, ev, 0) }
	for _, plan := range []string{config.InvitationsPlan, config.InvitationsOff} {
		w.env.cfg.Tenancy.Invitations = plan
		for name, body := range map[string]map[string]any{
			"a colleague":              w.message(w.alice, bob, w.bob, "REQUEST", ev, 0),
			"another spelling":         spelled,
			"a colleague without keys": w.message(w.alice, "carol@example.com", nil, "REQUEST", ev, 0),
			"called off":               w.message(w.alice, bob, w.bob, "CANCEL", ev, 1),
			"by mail":                  mail("REQUEST"),
			"called off by mail":       mail("CANCEL"),
			"one more date":            as("ADD"),
			"for everybody":            as("PUBLISH"),
			"another proposal":         as("COUNTER"),
		} {
			if r := w.submit(w.alice, body); r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body.String(), `"guests_route"`) {
				t.Errorf("invitations %q, %s: %d %s", plan, name, r.Code, r.Body.String())
			}
		}
		w.deliver()
		if n := len(w.inbox(w.bob.user)) + len(w.due()); n != 0 {
			t.Fatalf("%d messages went out", n)
		}
		if r := w.submit(w.bob, w.reply(w.bob, "ACCEPTED", 0)); r.Code != http.StatusAccepted {
			t.Errorf("an answer: %d %s", r.Code, r.Body.String())
		}
		// Its reader looks up whom an answer names, so it names nobody but its sender.
		for _, named := range []string{"mailto:dave@example.com", "mailto:alice@example.com", "mailto:" + bob + "\r\nATTENDEE:mailto:dave@example.com"} {
			forged := w.reply(w.bob, "ACCEPTED", 0)
			forged["skeleton"] = strings.Replace(forged["skeleton"].(string), "mailto:"+bob, named, 1)
			if r := w.submit(w.bob, forged); r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body.String(), `"bad_record"`) {
				t.Errorf("an answer that names %q: %d %s", named, r.Code, r.Body.String())
			}
		}
	}
	w.deliver()
	if a := w.inbox(w.alice.user); len(a) != 2 || a[0].Method != "REPLY" {
		t.Errorf("alice has %d messages, want bob's answers", len(a))
	}
}

var bobCal = api.CalendarIDForTest("cal-bob-guests")

func (w *guestWorld) bobPath() string {
	return "/api/e2ee/v1/calendars/" + bobCal + "/objects/" + w.uid + ".ics"
}

// bobFiles files alice's first message from bob's inbox into his calendar with his answer.
func (w *guestWorld) bobFiles(answer string, messages ...map[string]any) *httptest.ResponseRecorder {
	w.t.Helper()
	w.bob.createPersonalCalendar(bobCal, w.bob.fetchDir(w.alice, w.bob))
	body := w.save(w.event(0, []string{"bob@example.com", "dave@example.com"}, "NEEDS-ACTION:mailto:bob=>"+answer+":mailto:bob"), messages)
	body["fold_inbox_id"] = w.inbox(w.bob.user)[0].ID
	return w.bob.putGuests(w.bobPath(), "", body)
}

// A guest changes only their own copy: their answer goes to the organizer, and nothing else goes out.
func TestGuestsAnswerFromTheirOwnCopy(t *testing.T) {
	w := newGuestWorld(t)
	w.invite()
	w.deliver()
	guests := []string{"bob@example.com", "dave@example.com"}
	filed := w.inbox(w.bob.user)[0]
	if r := w.bobFiles("ACCEPTED"); r.Code != 422 || !strings.Contains(r.Body.String(), "guest_missing") || !strings.Contains(r.Body.String(), "alice@example.com") {
		t.Fatalf("an answer alice isn't told: %d %s", r.Code, r.Body.String())
	}
	copyOf := func(answer string, edits ...string) string {
		return w.event(0, guests, append([]string{"NEEDS-ACTION:mailto:bob=>" + answer + ":mailto:bob"}, edits...)...)
	}
	// Alice's invitation is filed as hers, or not at all.
	body := w.save(copyOf("NEEDS-ACTION", "ORGANIZER:mailto:alice=>ORGANIZER:mailto:dave"), nil)
	body["fold_inbox_id"] = w.inbox(w.bob.user)[0].ID
	if r := w.bob.putGuests(w.bobPath(), "", body); r.Code != http.StatusPreconditionFailed || len(w.inbox(w.bob.user)) != 1 {
		t.Fatalf("alice's invitation as dave's event: %d %s", r.Code, r.Body.String())
	}
	body = w.save(copyOf("NEEDS-ACTION"), nil)
	body["fold_inbox_id"] = w.inbox(w.bob.user)[0].ID
	etag := w.ok(w.bob.putGuests(w.bobPath(), "", body))
	if again := w.bob.putGuests(w.bobPath(), "", body); again.Code != http.StatusOK {
		t.Fatalf("filed twice: %d %s", again.Code, again.Body.String())
	}
	// The same event naming another message that still waits: that one was never filed.
	waiting := filed
	waiting.ID, waiting.MessageID = "inb-second", "second"
	if err := w.st.E2EE().PutSchedulingInbox(w.ctx, p5Org, &waiting); err != nil {
		t.Fatal(err)
	}
	body["fold_inbox_id"] = waiting.ID
	if r := w.bob.putGuests(w.bobPath(), "", body); r.Code != http.StatusPreconditionFailed || len(w.inbox(w.bob.user)) != 1 {
		t.Fatalf("a message never filed: %d %s", r.Code, r.Body.String())
	}
	if err := w.st.E2EE().DeleteSchedulingInbox(w.ctx, p5Org, w.bob.user.ID, waiting.ID); err != nil {
		t.Fatal(err)
	}
	refused := func(name string, body map[string]any, status int, code string) {
		t.Helper()
		if r := w.bob.putGuests(w.bobPath(), etag, body); r.Code != status || !strings.Contains(r.Body.String(), `"`+code+`"`) {
			t.Errorf("%s: %d %s", name, r.Code, r.Body.String())
		}
	}
	yes := copyOf("ACCEPTED")
	refused("an unsaid answer", w.save(yes, nil), 422, "guest_missing")
	refused("another answer sent than saved", w.save(yes, []map[string]any{w.reply(w.bob, "DECLINED", 0)}), 422, "bad_message")
	refused("an answer for dave", w.save(yes, []map[string]any{w.reply(w.dave, "ACCEPTED", 0)}), 422, "bad_message")
	refused("an invitation from a guest", w.save(yes, []map[string]any{w.message(w.bob, "dave@example.com", w.dave, "REQUEST", yes, 0)}), 403, "not_organizer")
	refused("bob takes the event over", w.save(copyOf("ACCEPTED", "ORGANIZER:mailto:alice=>ORGANIZER:mailto:bob"), nil), 403, "not_organizer")
	refused("bob makes it his own", w.save(copyOf("ACCEPTED", "ORGANIZER:mailto:alice@example.com\r\n=>"), nil), 403, "not_organizer")
	etag = w.ok(w.bob.putGuests(w.bobPath(), etag, w.save(yes, []map[string]any{w.reply(w.bob, "ACCEPTED", 0)})))
	w.deliver()
	if in := w.inbox(w.alice.user); len(in) != 1 || in[0].Method != "REPLY" || in[0].SenderID != w.bob.user.ID {
		t.Fatalf("alice's inbox: %+v", in)
	}
	// Removing the event says no; only a mark stays.
	mark := strings.Replace(w.event(0, nil), "ORGANIZER:", "STATUS:CANCELLED\r\nORGANIZER:", 1)
	refused("removed without a word", w.save(mark, nil), 422, "guest_missing")
	w.ok(w.bob.putGuests(w.bobPath(), etag, w.save(mark, []map[string]any{w.reply(w.bob, "DECLINED", 0)})))
}

// Somebody whose address changed after their calendar was set up signs with the old one: nothing about guests
// is saved until that is put right, whichever of the two their event names. Their other events stay theirs.
func TestGuestsWaitWhenTheAddressChanged(t *testing.T) {
	w := newGuestWorld(t)
	etag := w.invite()
	if _, err := w.db().ExecContext(w.ctx, "UPDATE users SET email = 'alicia@example.com' WHERE id = '"+w.alice.user.ID+"'"); err != nil {
		t.Fatal(err)
	}
	before := w.stored().ETag
	for name, edits := range map[string][]string{"as before": nil, "in the new name": {"ORGANIZER:mailto:alice=>ORGANIZER:mailto:alicia"}} {
		ev := w.event(1, []string{"bob@example.com"}, edits...)
		r := w.alice.putGuests(w.path(), etag, w.save(ev, []map[string]any{w.message(w.alice, "bob@example.com", w.bob, "REQUEST", ev, 1)}))
		if r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), `"address_changed"`) {
			t.Errorf("%s: %d %s", name, r.Code, r.Body.String())
		}
	}
	if w.stored().ETag != before {
		t.Error("the event changed")
	}
	if _, err := w.db().ExecContext(w.ctx, "UPDATE users SET email = 'Alice@example.com' WHERE id = '"+w.alice.user.ID+"'"); err != nil {
		t.Fatal(err)
	}
	ev := w.event(1, []string{"bob@example.com", "dave@example.com"})
	w.ok(w.alice.putGuests(w.path(), etag, w.save(ev, []map[string]any{
		w.message(w.alice, "bob@example.com", w.bob, "REQUEST", ev, 1), w.message(w.alice, "dave@example.com", w.dave, "REQUEST", ev, 1)})))
}

// A member's next key bundle names the address they have now, on both routes that take one. One that still names
// the former address is refused and changes nothing: neither the chain, nor whom KyPost seals to.
func TestNewKeysNameTheAddressOfNow(t *testing.T) {
	for path, field := range map[string]string{"/api/e2ee/v1/accounts/me/chains/bundle": "record", "/api/e2ee/v1/accounts/me/reset": "bundle_record"} {
		w := newP5World(t, inviting)
		erin := makeE2EESession(t, w.st, w.env.cfg, p5User(t, w.st, "erin"))
		device := seedProofDevice(t, w.st, erin, "phone", "bridge")
		if err := w.st.E2EE().CreateAccountKeySlot(w.ctx, p5Org, store.E2EEKeySlot{UserID: erin.user.ID, SlotID: "keyring", Kind: "keyring", Wrapped: []byte("sealed")}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.env.db().ExecContext(w.ctx, "UPDATE users SET email = 'erina@example.com' WHERE id = '"+erin.user.ID+"'"); err != nil {
			t.Fatal(err)
		}
		_, head, err := w.st.E2EE().ChainHead(w.ctx, p5Org, "bundle", erin.user.ID)
		if err != nil {
			t.Fatal(err)
		}
		key := e2eeHybridKey(t)
		send := func(email string) *httptest.ResponseRecorder {
			_, rec := e2eeSignRec(t, contentkey.TypeBundle, string(p5Org), contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: erin.user.ID, Version: "2"}, key,
				[]byte(erin.user.ID), []byte(email), []byte("2"), e2eeBindList(head), []byte("2"), key.Public().Bytes(),
				[]byte("2"), e2eeKemPub(t, 43), []byte("2"), e2eeKemPub(t, 44), nil, nil, e2eeEmptyList(t))
			return e2eeReq(t, w.srv, erin, "POST", path, map[string]any{field: rec},
				map[string]string{api.HeaderDeviceProof: makeDeviceProofHeader(t, erin, "phone", device, "POST", path)})
		}
		bundles := func(want int) {
			t.Helper()
			recs, err := w.st.E2EE().ListChainRecords(w.ctx, p5Org, "bundle", erin.user.ID, 0, 10)
			if err != nil || len(recs) != want {
				t.Errorf("%s: %d bundles (%v), want %d", path, len(recs), err, want)
			}
		}
		if r := send("erin@example.com"); r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), `"address_changed"`) {
			t.Errorf("%s, the former address: %d %s", path, r.Code, r.Body.String())
		}
		bundles(1)
		if r := send("erina@example.com"); r.Code != http.StatusCreated {
			t.Errorf("%s, the address of now: %d %s", path, r.Code, r.Body.String())
		}
		bundles(2)
	}
}

// The same holds for answers, for what still waits to be delivered, and for the answers this server writes itself.
func TestNothingGoesOutUnderAnAddressThatChanged(t *testing.T) {
	w := newGuestWorld(t)
	address := func(c *p4Client, email string) {
		t.Helper()
		if _, err := w.db().ExecContext(w.ctx, "UPDATE users SET email = '"+email+"' WHERE id = '"+c.user.ID+"'"); err != nil {
			t.Fatal(err)
		}
	}
	ev := w.event(0, []string{"bob@example.com", "dave@example.com"})
	toBob, toDave := w.message(w.alice, "bob@example.com", w.bob, "REQUEST", ev, 0), w.message(w.alice, "dave@example.com", w.dave, "REQUEST", ev, 0)
	etag := w.ok(w.alice.putGuests(w.path(), "", w.save(ev, []map[string]any{toBob, toDave})))
	address(w.alice, "alicia@example.com")
	w.deliver()
	waits := func(want string, delivered, pending int) {
		t.Helper()
		if n := len(w.inbox(w.bob.user)) + len(w.inbox(w.dave.user)); n != delivered || len(w.pending()) != pending {
			t.Errorf("%d delivered, %d wait, want %d and %d", n, len(w.pending()), delivered, pending)
		}
		for id, state := range w.states(w.alice, toBob["message_id"], toDave["message_id"]) {
			if state != want {
				t.Errorf("%s: %q, want %q", id, state, want)
			}
		}
	}
	due := func(set string) {
		t.Helper()
		if _, err := w.db().ExecContext(w.ctx, "UPDATE scheduling_outbox SET next_attempt_at = created_at"+set); err != nil {
			t.Fatal(err)
		}
	}
	waits("pending address_changed", 0, 2)
	due("")
	w.deliver()
	waits("pending address_changed", 0, 2)
	address(w.alice, "alice@example.com")
	due("")
	w.deliver()
	waits("delivered", 2, 0)

	next := w.event(1, []string{"bob@example.com", "dave@example.com"})
	toBob, toDave = w.message(w.alice, "bob@example.com", w.bob, "REQUEST", next, 1), w.message(w.alice, "dave@example.com", w.dave, "REQUEST", next, 1)
	w.ok(w.alice.putGuests(w.path(), etag, w.save(next, []map[string]any{toBob, toDave})))
	address(w.alice, "alicia@example.com")
	w.deliver()
	waits("pending address_changed", 2, 2)
	due(", expires_at = created_at")
	w.deliver()
	if _, err := w.st.Calendars().ExpireOutbox(w.ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	waits("expired address_changed", 2, 0)

	address(w.alice, "alice@example.com")
	address(w.bob, "bobby@example.com")
	refused := func(what string, r *httptest.ResponseRecorder) {
		t.Helper()
		if r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), `"address_changed"`) {
			t.Errorf("%s: %d %s", what, r.Code, r.Body.String())
		}
	}
	card := func(id, addr string) *httptest.ResponseRecorder {
		return signedPost(t, w.srv, "/api/itip/respond", kypost.EventRespond, id, map[string]any{"sub": "sub-bob", "issuer": "https://id.example", "org_id": "org-a",
			"uid": "uid-5", "partstat": "ACCEPTED", "ics": p5Skeleton("REQUEST", "uid-5", 0, "20261209T090000Z", addr)})
	}
	refused("an answer", w.submit(w.bob, w.reply(w.bob, "ACCEPTED", 0)))
	refused("an answer from Mail's card", card("card-1", "bob@example.com"))
	refused("the same, in the new name", card("card-2", "bobby@example.com"))
	now := time.Now().UTC()
	if r := signedPost(t, w.srv, "/api/kypost/out-of-office", kypost.EventOOO, "ooo-1", map[string]any{"sub": "sub-bob", "issuer": "https://id.example", "org_id": "org-a",
		"revision": 1, "away": true, "tentative": true, "start": now.Add(-time.Hour).Format(time.RFC3339), "end": now.Add(72 * time.Hour).Format(time.RFC3339)}); r.Code != http.StatusOK {
		t.Fatalf("out-of-office: %d %s", r.Code, r.Body.String())
	}
	if r := w.queue(w.alice, w.envelope(w.alice, "bobby@example.com", w.bob, "REQUEST", "uid-6", 0, p5MessageID(t), nil)); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	if len(w.inbox(w.bob.user)) != 2 || len(w.inbox(w.alice.user)) != 0 {
		t.Errorf("bob got %d, alice %+v", len(w.inbox(w.bob.user)), w.inbox(w.alice.user))
	}

	address(w.bob, "bob@example.com")
	if r := w.submit(w.bob, w.reply(w.bob, "ACCEPTED", 0)); r.Code != http.StatusAccepted {
		t.Errorf("an answer once the address is right: %d %s", r.Code, r.Body.String())
	}
	if r := card("card-3", "bob@example.com"); r.Code != http.StatusOK {
		t.Errorf("a card once the address is right: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	if n := len(w.inbox(w.alice.user)); n != 2 {
		t.Errorf("alice got %d answers, want 2", n)
	}
}

// An invitation filed as removed, or as called off, is an answer that the organizer gets or that its
// writer says they don't get. Filing the organizer's own cancellation needs none.
func TestGuestsFilingAnInvitationAsRemoved(t *testing.T) {
	w := newGuestWorld(t)
	etag := w.invite()
	w.deliver()
	w.bob.createPersonalCalendar(bobCal, w.bob.fetchDir(w.alice, w.bob))
	guests := []string{"bob@example.com", "dave@example.com"}
	const off = "ORGANIZER:=>STATUS:CANCELLED\r\nORGANIZER:"
	mark, item := w.event(0, nil, off), w.inbox(w.bob.user)[0].ID
	file := func(event, item string, messages []map[string]any, notTold ...map[string]any) *httptest.ResponseRecorder {
		body := w.save(event, messages, notTold...)
		body["fold_inbox_id"] = item
		return w.bob.putGuests(w.bobPath(), "", body)
	}
	for name, event := range map[string]string{"as removed": mark, "as called off": w.event(0, guests, off)} {
		if r := file(event, item, nil); r.Code != 422 || !strings.Contains(r.Body.String(), "guest_missing") || len(w.inbox(w.bob.user)) != 1 {
			t.Fatalf("filed %s, without a word: %d %s", name, r.Code, r.Body.String())
		}
	}
	if r := file(mark, "inb-none", nil); r.Code != http.StatusPreconditionFailed {
		t.Fatalf("no such message: %d %s", r.Code, r.Body.String())
	}
	if r := file(mark, w.inbox(w.dave.user)[0].ID, nil); r.Code != http.StatusPreconditionFailed {
		t.Fatalf("dave's message: %d %s", r.Code, r.Body.String())
	}
	called := w.event(1, nil, off)
	w.ok(w.alice.putGuests(w.path(), etag, w.save(called, []map[string]any{w.message(w.alice, guests[0], w.bob, "CANCEL", called, 1), w.message(w.alice, guests[1], w.dave, "CANCEL", called, 1)})))
	w.deliver()
	in := w.inbox(w.bob.user)
	if len(in) != 2 || in[1].Method != "CANCEL" {
		t.Fatalf("bob's inbox: %+v", in)
	}
	w.ok(file(called, in[1].ID, nil))
	if n := len(w.inbox(w.bob.user)); n != 1 {
		t.Fatalf("%d messages left after filing the cancellation", n)
	}

	w = newGuestWorld(t)
	w.invite()
	w.deliver()
	w.bob.createPersonalCalendar(bobCal, w.bob.fetchDir(w.alice, w.bob))
	w.ok(file(mark, w.inbox(w.bob.user)[0].ID, []map[string]any{w.reply(w.bob, "DECLINED", 0)}))
	w.deliver()
	if in := w.inbox(w.alice.user); len(in) != 1 || in[0].Method != "REPLY" {
		t.Fatalf("alice's inbox: %+v", in)
	}
	w = newGuestWorld(t)
	w.invite()
	w.deliver()
	w.bob.createPersonalCalendar(bobCal, w.bob.fetchDir(w.alice, w.bob))
	w.ok(file(mark, w.inbox(w.bob.user)[0].ID, nil, w.notTold("alice@example.com")))
}

// Sharing a calendar shares no right to speak for its owner: an editor changes no event with guests.
func TestGuestsOnlyInTheOwnCalendar(t *testing.T) {
	w := newGuestWorld(t, func(c *config.Config) { c.Tenancy.Sharing = true })
	etag := w.invite()
	dir := w.alice.fetchDir(w.alice, w.bob)
	grant, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: w.alice.dev, CalendarID: w.cal, Owner: w.alice.user.ID,
		Grants: w.alice.fetchGrants(w.cal, w.alice.user.ID, nil, nil, dir), TargetKind: "account", TargetID: w.bob.user.ID, Role: "editor"})
	if err != nil {
		t.Fatal(err)
	}
	grants := "/api/e2ee/v1/calendars/" + w.cal + "/chains/grant"
	if r := e2eeReq(t, w.srv, w.alice.sess, "POST", grants, map[string]any{"record": grant.Encode()}, w.alice.proof("POST", grants)); r.Code != http.StatusCreated {
		t.Fatalf("share: %d %s", r.Code, r.Body.String())
	}
	ev := w.event(1, []string{"dave@example.com"})
	r := w.bob.putGuests(w.path(), etag, w.save(ev, []map[string]any{w.message(w.bob, "dave@example.com", w.dave, "REQUEST", ev, 1)}))
	if r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "not_organizer") {
		t.Fatalf("an editor: %d %s", r.Code, r.Body.String())
	}
	// Nor silently, nor with an event of their own in it.
	own := strings.Replace(ev, "ORGANIZER:mailto:alice", "ORGANIZER:mailto:bob", 1)
	own = strings.Replace(own, "UID:"+w.uid, "UID:uid-editor", 1)
	for name, r := range map[string]*httptest.ResponseRecorder{
		"without a message": w.bob.putGuests(w.path(), etag, w.save(ev, nil)),
		"an event of theirs": w.bob.putGuests("/api/e2ee/v1/calendars/"+w.cal+"/objects/uid-editor.ics", "",
			w.save(own, nil, w.notTold("dave@example.com"))),
	} {
		if r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "not_organizer") || w.stored().ETag != etag {
			t.Fatalf("an editor, %s: %d %s", name, r.Code, r.Body.String())
		}
	}
	h := w.bob.proof("DELETE", w.path())
	h["If-Match"] = etag
	if r := e2eeReq(t, w.srv, w.bob.sess, "DELETE", w.path(), nil, h); r.Code != 422 || !strings.Contains(r.Body.String(), "event_has_guests") {
		t.Fatalf("an editor deletes: %d %s", r.Code, r.Body.String())
	}
	if r := w.dave.putGuests(w.path(), etag, w.save(ev, nil)); r.Code != http.StatusNotFound {
		t.Fatalf("a stranger: %d %s", r.Code, r.Body.String())
	}
}

// What waits for delivery follows its sender's account: paused it waits, disabled or gone it ends.
func TestGuestsSenderStopsWithMessagesWaiting(t *testing.T) {
	for _, c := range []struct{ status, want string }{{store.AccountPaused, "pending"}, {"suspended", "failed sender_inactive"}, {"erased", "failed sender_inactive"}} {
		t.Run(c.status, func(t *testing.T) {
			w := newGuestWorld(t)
			w.invite()
			rows := w.due()
			u, err := w.st.Users().GetUserByID(w.ctx, w.alice.user.ID)
			if err != nil {
				t.Fatal(err)
			}
			if u.Status = c.status; c.status == "erased" {
				err = w.st.Users().DeleteUser(w.ctx, u.ID)
			} else {
				err = w.st.Users().UpdateUser(w.ctx, u)
			}
			if err != nil {
				t.Fatal(err)
			}
			w.deliver()
			states, err := w.st.E2EE().OutboxStates(w.ctx, u.ID, []string{rows[0].MessageID, rows[1].MessageID})
			if err != nil || len(states) != 2 || strings.TrimSpace(states[0].Status+" "+states[0].Reason) != c.want {
				t.Fatalf("states %+v, %v", states, err)
			}
			if n := len(w.inbox(w.bob.user)); n != 0 {
				t.Fatalf("bob got %d messages", n)
			}
			if c.status == "erased" {
				return
			}
			u.Status = "active"
			if err := w.st.Users().UpdateUser(w.ctx, u); err != nil {
				t.Fatal(err)
			}
			w.deliver()
			if n := len(w.inbox(w.bob.user)); (n == 1) != (c.status == store.AccountPaused) {
				t.Fatalf("bob got %d messages after the account came back", n)
			}
		})
	}
}

// A message is for the account it was checked for, not for whoever has its address by the time it is
// delivered, and an account that is no longer active gets nothing.
func TestGuestsMessageNeverReachesTheNextOwnerOfAnAddress(t *testing.T) {
	account := func(w *guestWorld, id string, edit func(*store.User)) {
		t.Helper()
		u, err := w.st.Users().GetUserByID(w.ctx, id)
		if err == nil {
			edit(u)
			err = w.st.Users().UpdateUser(w.ctx, u)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	moves := func(w *guestWorld, from, to *store.User) {
		t.Helper()
		addr := from.Email
		account(w, from.ID, func(u *store.User) { u.Email = "earlier-" + addr })
		account(w, to.ID, func(u *store.User) { u.Email = addr })
	}
	final := func(w *guestWorld, sender *p4Client, id any, others ...*store.User) {
		t.Helper()
		w.deliver()
		if got := w.states(sender, id)[id.(string)]; got != "failed unknown_recipient" {
			t.Fatalf("the message: %q", got)
		}
		for _, u := range others {
			if n := len(w.inbox(u)); n != 0 {
				t.Fatalf("%s got %d messages", u.ID, n)
			}
		}
	}
	for name, sealed := range map[string]bool{"with its text": true, "times only": false} {
		t.Run(name, func(t *testing.T) {
			w := newGuestWorld(t)
			to := w.bob
			if !sealed {
				to = nil
			}
			ev := w.event(0, []string{"bob@example.com"})
			m := w.message(w.alice, "bob@example.com", to, "REQUEST", ev, 0)
			w.ok(w.alice.putGuests(w.path(), "", w.save(ev, []map[string]any{m})))
			moves(w, w.bob.user, w.dave.user)
			final(w, w.alice, m["message_id"], w.bob.user, w.dave.user)
		})
	}
	t.Run("an answer", func(t *testing.T) {
		w := newGuestWorld(t)
		w.invite()
		w.deliver()
		answer := w.reply(w.bob, "ACCEPTED", 0)
		w.ok(w.bobFiles("ACCEPTED", answer))
		moves(w, w.alice.user, w.carol)
		final(w, w.bob, answer["message_id"], w.alice.user, w.carol)
	})
	t.Run("a row that names no account", func(t *testing.T) { // from before migration 63
		w := newGuestWorld(t)
		ev := w.event(0, []string{"bob@example.com", "dave@example.com"})
		toBob, toDave := w.message(w.alice, "bob@example.com", nil, "REQUEST", ev, 0), w.message(w.alice, "dave@example.com", w.dave, "REQUEST", ev, 0)
		w.ok(w.alice.putGuests(w.path(), "", w.save(ev, []map[string]any{toBob, toDave})))
		db := w.db()
		if _, err := db.Exec(`UPDATE scheduling_outbox SET recipient_id = ''`); err != nil {
			t.Fatal(err)
		}
		final(w, w.alice, toBob["message_id"], w.bob.user)
		if n := len(w.inbox(w.dave.user)); n != 1 { // the record itself names dave's account
			t.Fatalf("dave got %d messages", n)
		}
	})
	t.Run("disabled between the lookup and the delivery", func(t *testing.T) {
		w := newGuestWorld(t)
		w.invite()
		w.deliver()
		item := w.inbox(w.bob.user)[0]
		item.ID, item.MessageID = "inb-late", "late"
		account(w, w.bob.user.ID, func(u *store.User) { u.Status = "suspended" })
		if err := w.st.E2EE().PutSchedulingInbox(w.ctx, p5Org, &item); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a message for a disabled account: %v", err)
		}
	})
}

// A pause and its end reach each account on their own, so a message can be due while only its
// recipient is paused. It waits for them; an account the pause turns into a disabled one gets nothing.
func TestGuestsMessageWaitsForAPausedRecipient(t *testing.T) {
	for _, next := range []string{"active", "suspended"} {
		t.Run(next, func(t *testing.T) {
			w := newGuestWorld(t)
			w.invite()
			due := w.due()
			id := due[slices.IndexFunc(due, func(m *store.OutboxMessage) bool { return strings.Contains(m.Recipient, "bob@") })].MessageID
			set := func(status string) {
				t.Helper()
				u, err := w.st.Users().GetUserByID(w.ctx, w.bob.user.ID)
				if err == nil {
					u.Status = status
					err = w.st.Users().UpdateUser(w.ctx, u)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			set(store.AccountPaused)
			w.deliver()
			if got := w.states(w.alice, id)[id]; !strings.HasPrefix(got, "pending") {
				t.Fatalf("the message to a paused account: %q", got)
			}
			due, err := w.st.Calendars().DueOutbox(w.ctx, time.Now().Add(time.Hour), 10)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(due, func(m *store.OutboxMessage) bool { return m.MessageID == id })
			if i < 0 || due[i].LastError != "recipient_paused" || len(due[i].Sealed) == 0 {
				t.Fatalf("what waits: %+v", due)
			}
			set(next)
			if err := w.st.Calendars().FinishOutbox(w.ctx, due[i].ID, "pending", time.Now().Add(-time.Second), ""); err != nil {
				t.Fatal(err)
			}
			w.deliver()
			got, n := w.states(w.alice, id)[id], len(w.inbox(w.bob.user))
			if next == "active" && (got != "delivered" || n != 1) || next != "active" && (got != "failed unknown_recipient" || n != 0) {
				t.Fatalf("after the pause: %q, %d messages", got, n)
			}
		})
	}
}

// lateStore gives an account a new status once a delivery has looked it up.
type lateStore struct {
	store.Store
	status string
}

type lateUsers struct {
	store.UserStore
	status string
}

func (s lateStore) Users() store.UserStore { return lateUsers{s.Store.Users(), s.status} }

func (u lateUsers) CalendarUser(ctx context.Context, org store.OrgID, email string) (*store.User, error) {
	found, err := u.UserStore.CalendarUser(ctx, org, email)
	if err != nil {
		return nil, err
	}
	now := *found
	now.Status = u.status
	return found, u.UserStore.UpdateUser(ctx, &now)
}

// The same, when the recipient stops between the lookup and the insert.
func TestGuestsMessageToARecipientWhoStopsDuringDelivery(t *testing.T) {
	for status, want := range map[string]string{store.AccountPaused: "pending recipient_paused", "suspended": "failed unknown_recipient"} {
		t.Run(status, func(t *testing.T) {
			w := newGuestWorld(t)
			w.invite()
			ids := []any{w.due()[0].MessageID, w.due()[1].MessageID}
			if _, err := (&scheduling.Scheduler{Store: lateStore{w.st, status}, Hosted: true}).DeliverDue(w.ctx); err != nil {
				t.Fatal(err)
			}
			for id, got := range w.states(w.alice, ids...) {
				if got != want {
					t.Errorf("%s: %q, want %q", id, got, want)
				}
			}
			if n := len(w.inbox(w.bob.user)) + len(w.inbox(w.dave.user)); n != 0 {
				t.Errorf("%d messages arrived", n)
			}
		})
	}
}

// A guest whose account is gone: a message to them is refused with their address, for a change and for a
// cancellation, and the organizer can still save by leaving them out.
func TestGuestsMessageToSomebodyWhoLeft(t *testing.T) {
	const bob, dave = "bob@example.com", "dave@example.com"
	for _, method := range []string{"REQUEST", "CANCEL"} {
		t.Run(method, func(t *testing.T) {
			w := newGuestWorld(t)
			w.invite()
			etag, n := w.stored().ETag, len(w.due())
			u, err := w.st.Users().GetUserByID(w.ctx, w.bob.user.ID)
			if err != nil {
				t.Fatal(err)
			}
			u.Status = "suspended"
			if err := w.st.Users().UpdateUser(w.ctx, u); err != nil {
				t.Fatal(err)
			}
			ev := w.event(1, []string{bob, dave}, "DTSTART:20261214T09=>DTSTART:20261214T08")
			if method == "CANCEL" {
				ev = w.event(1, []string{bob, dave}, "SEQUENCE:=>STATUS:CANCELLED\r\nSEQUENCE:")
			}
			toBob, toDave := w.message(w.alice, bob, w.bob, method, ev, 1), w.message(w.alice, dave, w.dave, method, ev, 1)
			r := w.alice.putGuests(w.path(), etag, w.save(ev, []map[string]any{toBob, toDave}))
			if r.Code != 422 || !strings.Contains(r.Body.String(), `"code":"unknown_recipient"`) || !strings.Contains(r.Body.String(), `"guests":["`+bob+`"]`) {
				t.Fatalf("a message to somebody who left: %d %s", r.Code, r.Body.String())
			}
			if w.stored().ETag != etag || len(w.due()) != n {
				t.Fatal("something was stored")
			}
			if r := w.alice.putGuests(w.path(), etag, w.save(ev, []map[string]any{toDave}, w.notTold(bob))); r.Code != 200 {
				t.Fatalf("leaving them out: %d %s", r.Code, r.Body.String())
			}
		})
	}
}

// A refused change leaves nothing: no event, no message, nothing spent of the hour's budget.
func TestGuestsLimits(t *testing.T) {
	w := newGuestWorld(t)
	db := w.db()
	const bob, dave = "bob@example.com", "dave@example.com"
	ev := w.event(0, []string{bob, dave})
	body := w.save(ev, []map[string]any{w.message(w.alice, bob, w.bob, "REQUEST", ev, 0), w.message(w.alice, dave, w.dave, "REQUEST", ev, 0)})
	refused := func(what string, status int, code string) {
		t.Helper()
		r := w.alice.putGuests(w.path(), "", body)
		if r.Code != status || !strings.Contains(r.Body.String(), `"`+code+`"`) || w.stored() != nil || len(w.due()) != 0 {
			t.Fatalf("%s: %d %s", what, r.Code, r.Body.String())
		}
	}
	w.env.cfg.Calendar.MaxBytesPerUser = 2000 // the event fits, its messages don't
	refused("no space for the messages", http.StatusInsufficientStorage, "quota")
	w.env.cfg.Calendar.MaxBytesPerUser = 0
	if _, err := db.Exec(fmt.Sprintf(`INSERT INTO invitation_byte_budget(sender_id,window_start,bytes,org_id) VALUES ('usr_alice',%d,%d,'org-a')`, time.Now().Unix(), store.InviteBytesLimit)); err != nil {
		t.Fatal(err)
	}
	refused("the hour's bytes are spent", http.StatusTooManyRequests, "invite_limit")
	if _, err := db.Exec(`DELETE FROM invitation_byte_budget`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(fmt.Sprintf(`INSERT INTO security_windows(key,hits,expires_at) VALUES ('invites:usr_alice',%d,%d)`, store.InviteLimit-1, time.Now().Add(time.Hour).UnixMilli())); err != nil {
		t.Fatal(err)
	}
	refused("two more people than the hour allows", http.StatusTooManyRequests, "invite_limit")
	if _, err := db.Exec(`UPDATE security_windows SET hits = hits - 1`); err != nil {
		t.Fatal(err)
	}
	// The same request passes once there is room, and a change for people already invited counts
	// nobody again.
	etag := w.ok(w.alice.putGuests(w.path(), "", body))
	moved := w.event(1, []string{bob, dave}, "DTSTART:20261214T09=>DTSTART:20261214T08")
	etag = w.ok(w.alice.putGuests(w.path(), etag, w.save(moved, []map[string]any{w.message(w.alice, bob, w.bob, "REQUEST", moved, 1), w.message(w.alice, dave, w.dave, "REQUEST", moved, 1)})))

	// Leaving people out has a day's limit too, also when nothing about the event has changed.
	if _, err := db.Exec(fmt.Sprintf(`INSERT INTO security_windows(key,hits,expires_at) VALUES ('not-told:usr_alice',%d,%d)`, store.NotToldLimit-3, time.Now().Add(time.Hour).UnixMilli())); err != nil {
		t.Fatal(err)
	}
	etag = w.ok(w.alice.putGuests(w.path(), etag, w.save(moved, nil, w.notTold(bob), w.notTold(dave))))
	r := w.alice.putGuests(w.path(), etag, w.save(moved, nil, w.notTold(bob), w.notTold(dave)))
	if r.Code != http.StatusTooManyRequests || !strings.Contains(r.Body.String(), "not_told_limit") || w.stored().ETag != etag {
		t.Fatalf("one more person left out than the day allows: %d %s", r.Code, r.Body.String())
	}
	w.ok(w.alice.putGuests(w.path(), etag, w.save(moved, []map[string]any{w.message(w.alice, dave, w.dave, "REQUEST", moved, 1)}, w.notTold(bob))))
}

// A full guest list with 40 KB of text for each guest fits one request.
func TestGuestsFullListFitsOneRequest(t *testing.T) {
	w := newGuestWorld(t)
	guests := make([]string, itip.MaxGuests)
	for i := range guests {
		guests[i] = fmt.Sprintf("guest-%02d@example.com", i)
		p5User(t, w.st, fmt.Sprintf("guest-%02d", i))
	}
	ev := w.event(0, guests)
	msgs := make([]map[string]any, len(guests))
	text := bytes.Repeat([]byte("x"), 40<<10)
	for i, g := range guests {
		u, err := w.st.Users().CalendarUser(w.ctx, p5Org, g)
		if err != nil {
			t.Fatal(err)
		}
		// Sealed to bob's key: the server can't tell, and enrolling 25 people takes long.
		to := *w.bob
		to.user = u
		w.text = text
		msgs[i] = w.message(w.alice, g, &to, "REQUEST", ev, 0)
	}
	if r := w.alice.putGuests(w.path(), "", w.save(ev, msgs)); r.Code != http.StatusCreated || len(w.due()) != len(guests) {
		t.Fatalf("%d %s, %d messages", r.Code, r.Body.String(), len(w.due()))
	}
}

// Free/busy follows the guest's own answer, and a removed meeting never blocks time again by itself.
func TestGuestsFreeBusyFollowsTheAnswer(t *testing.T) {
	w := newGuestWorld(t)
	w.invite()
	w.deliver()
	start, end := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	is := func(when string, u *store.User, want ...scheduling.FreeBusyType) {
		t.Helper()
		busy, err := scheduling.PersonalBusy(context.Background(), w.st, u, true, start, end, scheduling.NewFreeBusyBudget(1))
		got := []scheduling.FreeBusyType{}
		for _, b := range busy {
			got = append(got, b.Type)
		}
		if err != nil || !slices.Equal(got, append([]scheduling.FreeBusyType{}, want...)) {
			t.Errorf("%s: %v, %v, want %v", when, got, err, want)
		}
	}
	is("the organizer", w.alice.user, scheduling.FreeBusy)
	is("waiting in the inbox", w.bob.user, scheduling.FreeBusyTentative)
	etag := w.ok(w.bobFiles("NEEDS-ACTION"))
	is("filed, no answer", w.bob.user, scheduling.FreeBusyTentative)
	guests := []string{"bob@example.com", "dave@example.com"}
	for _, c := range []struct {
		answer string
		want   []scheduling.FreeBusyType
	}{{"ACCEPTED", []scheduling.FreeBusyType{scheduling.FreeBusy}}, {"TENTATIVE", []scheduling.FreeBusyType{scheduling.FreeBusyTentative}}, {"DECLINED", nil}} {
		etag = w.ok(w.bob.putGuests(w.bobPath(), etag, w.save(w.event(0, guests, "NEEDS-ACTION:mailto:bob=>"+c.answer+":mailto:bob"), []map[string]any{w.reply(w.bob, c.answer, 0)})))
		is(c.answer, w.bob.user, c.want...)
	}
	// alice moves it: bob's no was to the old time, so the new one is open again.
	moved := w.event(1, guests, "DTSTART:20261214T09=>DTSTART:20261214T08")
	aliceETag := w.stored().ETag
	aliceETag = w.ok(w.alice.putGuests(w.path(), aliceETag, w.save(moved, []map[string]any{w.message(w.alice, guests[0], w.bob, "REQUEST", moved, 1), w.message(w.alice, guests[1], w.dave, "REQUEST", moved, 1)})))
	w.deliver()
	is("moved", w.bob.user, scheduling.FreeBusyTentative)
	mark := strings.Replace(w.event(1, nil), "ORGANIZER:", "STATUS:CANCELLED\r\nORGANIZER:", 1)
	w.ok(w.bob.putGuests(w.bobPath(), etag, w.save(mark, nil)))
	is("removed", w.bob.user)
	later := strings.Replace(moved, "SEQUENCE:1", "SEQUENCE:2", 1)
	w.ok(w.alice.putGuests(w.path(), aliceETag, w.save(later, []map[string]any{w.message(w.alice, guests[0], w.bob, "REQUEST", later, 2), w.message(w.alice, guests[1], w.dave, "REQUEST", later, 2)})))
	w.deliver()
	is("invited again after removing it", w.bob.user)
	is("dave, never answered", w.dave.user, scheduling.FreeBusyTentative)
}

// A series goes out whole, and the guest's one answer counts for all its dates. One that repeats more often
// than anybody can be invited to blocks no time, however it got into the inbox.
func TestGuestsSeries(t *testing.T) {
	w := newGuestWorld(t)
	guests := []string{"bob@example.com", "dave@example.com"}
	const rule = "ORGANIZER:=>RRULE:FREQ=DAILY;COUNT=5\r\nEXDATE:20261216T090000Z\r\nORGANIZER:"
	busy := func(when string, u *store.User, want int, typ scheduling.FreeBusyType) {
		t.Helper()
		got, err := scheduling.PersonalBusy(w.ctx, w.st, u, true, time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC), scheduling.NewFreeBusyBudget(1))
		if err != nil || len(got) != want || slices.ContainsFunc(got, func(p scheduling.FreeBusyPeriod) bool { return p.Type != typ }) {
			t.Errorf("%s: %+v, %v, want %d %s", when, got, err, want, typ)
		}
	}
	tell := func(method, ev string, seq int) []map[string]any {
		return []map[string]any{w.message(w.alice, guests[0], w.bob, method, ev, seq), w.message(w.alice, guests[1], w.dave, method, ev, seq)}
	}
	ev := w.event(0, guests, rule)
	aliceETag := w.ok(w.alice.putGuests(w.path(), "", w.save(ev, tell("REQUEST", ev, 0))))
	w.deliver()
	busy("the organizer", w.alice.user, 4, scheduling.FreeBusy)
	busy("waiting in the inbox", w.bob.user, 4, scheduling.FreeBusyTentative)
	etag := ""
	w.bob.createPersonalCalendar(bobCal, w.bob.fetchDir(w.alice, w.bob))
	for _, c := range []struct {
		answer string
		want   int
		typ    scheduling.FreeBusyType
	}{{"NEEDS-ACTION", 4, scheduling.FreeBusyTentative}, {"ACCEPTED", 4, scheduling.FreeBusy}, {"TENTATIVE", 4, scheduling.FreeBusyTentative}, {"DECLINED", 0, ""}, {"ACCEPTED", 4, scheduling.FreeBusy}} {
		copied := w.event(0, guests, rule, "NEEDS-ACTION:mailto:bob=>"+c.answer+":mailto:bob")
		body := w.save(copied, nil)
		if c.answer == "NEEDS-ACTION" {
			body["fold_inbox_id"] = w.inbox(w.bob.user)[0].ID
		} else {
			body = w.save(copied, []map[string]any{w.reply(w.bob, c.answer, 0)})
		}
		etag = w.ok(w.bob.putGuests(w.bobPath(), etag, body))
		busy(c.answer, w.bob.user, c.want, c.typ)
	}
	// Bob takes his yes back for one date: the answer names that date, and the date alone is free.
	const rid = "20261215T090000Z"
	one := func(attendees, start, end string) string {
		return "END:VCALENDAR=>BEGIN:VEVENT\r\nUID:" + w.uid + "\r\nRECURRENCE-ID:" + rid + "\r\nSEQUENCE:0\r\nDTSTAMP:20261209T090000Z\r\nDTSTART:" + start +
			"\r\nDTEND:" + end + "\r\nORGANIZER:mailto:alice@example.com\r\n" + attendees + "END:VEVENT\r\nEND:VCALENDAR"
	}
	but := w.event(0, guests, rule, "NEEDS-ACTION:mailto:bob=>ACCEPTED:mailto:bob",
		one("ATTENDEE;PARTSTAT=DECLINED:mailto:bob@example.com\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:dave@example.com\r\n", rid, "20261215T100000Z"))
	if r := w.bob.putGuests(w.bobPath(), etag, w.save(but, []map[string]any{w.reply(w.bob, "DECLINED", 0)})); r.Code != 422 || !strings.Contains(r.Body.String(), "bad_message") {
		t.Fatalf("one date changed, the whole series answered: %d %s", r.Code, r.Body.String())
	}
	toOne := w.reply(w.bob, "DECLINED", 0, rid)
	toOne["recurrence_id"] = "20261217T090000Z"
	if r := w.bob.putGuests(w.bobPath(), etag, w.save(but, []map[string]any{toOne})); r.Code != 422 || !strings.Contains(r.Body.String(), "bad_message") {
		t.Fatalf("an answer that names two dates: %d %s", r.Code, r.Body.String())
	}
	etag = w.ok(w.bob.putGuests(w.bobPath(), etag, w.save(but, []map[string]any{w.reply(w.bob, "DECLINED", 0, rid)})))
	busy("one date declined", w.bob.user, 3, scheduling.FreeBusy)
	w.deliver()
	if in := w.inbox(w.alice.user); len(in) == 0 || in[len(in)-1].RecurrenceID != rid {
		t.Fatalf("the answer to one date arrives as %+v", in)
	}
	// Alice moves that date: the whole series goes out, and a guest who hasn't answered is held at the new time.
	moved := w.event(1, guests, rule, one("ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:bob@example.com\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:dave@example.com\r\n", "20261215T140000Z", "20261215T150000Z"),
		"SEQUENCE:0=>SEQUENCE:1")
	aliceETag = w.ok(w.alice.putGuests(w.path(), aliceETag, w.save(moved, tell("REQUEST", moved, 1))))
	w.deliver()
	busy("one date moved", w.dave.user, 4, scheduling.FreeBusyTentative)
	got, err := scheduling.PersonalBusy(w.ctx, w.st, w.dave.user, true, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC), scheduling.NewFreeBusyBudget(1))
	if err != nil || len(got) != 1 || got[0].Start.Hour() != 14 {
		t.Errorf("the moved date: %+v, %v", got, err)
	}
	// Another rule is for everybody to hear, and an invitation says the rule that is saved.
	fewer := w.event(2, guests, rule, "COUNT=5=>COUNT=4")
	if r := w.alice.putGuests(w.path(), aliceETag, w.save(fewer, tell("REQUEST", fewer, 2)[:1])); r.Code != 422 || !strings.Contains(r.Body.String(), "guest_missing") {
		t.Fatalf("a new rule told to one of two: %d %s", r.Code, r.Body.String())
	}
	if r := w.alice.putGuests(w.path(), aliceETag, w.save(fewer, tell("REQUEST", w.event(2, guests, rule), 2))); r.Code != 422 || !strings.Contains(r.Body.String(), "bad_message") {
		t.Fatalf("the old rule in the invitation: %d %s", r.Code, r.Body.String())
	}
	aliceETag = w.ok(w.alice.putGuests(w.path(), aliceETag, w.save(fewer, tell("REQUEST", fewer, 2))))
	w.deliver()
	busy("fewer dates", w.bob.user, 3, scheduling.FreeBusyTentative)
	off := w.event(3, guests, rule, "COUNT=5=>COUNT=4", "ORGANIZER:=>STATUS:CANCELLED\r\nORGANIZER:")
	w.ok(w.alice.putGuests(w.path(), aliceETag, w.save(off, tell("CANCEL", off, 3))))
	w.deliver()
	busy("cancelled, organizer", w.alice.user, 0, "")
	busy("cancelled, bob", w.bob.user, 0, "")
	busy("cancelled, dave", w.dave.user, 0, "")

	hourly := newGuestWorld(t)
	for _, often := range []string{"RRULE:FREQ=HOURLY", "RRULE:FREQ=MINUTELY"} {
		ev := hourly.event(0, guests[:1], "ORGANIZER:=>"+often+"\r\nORGANIZER:")
		if r := hourly.queue(hourly.alice, hourly.message(hourly.alice, guests[0], hourly.bob, "REQUEST", ev, 0)); r.Code != http.StatusAccepted {
			t.Fatalf("%s: %d %s", often, r.Code, r.Body.String())
		}
		hourly.deliver()
		got, err := scheduling.PersonalBusy(hourly.ctx, hourly.st, hourly.bob.user, true, time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 14, 0, 0, 0, 0, time.UTC), scheduling.NewFreeBusyBudget(1))
		if err != nil || len(got) != 0 {
			t.Errorf("%s: %d periods, %v", often, len(got), err)
		}
	}
}

// What waits in the inbox never takes the free/busy answer away, and never hides a meeting the guest holds: a
// message that can't be counted is left out and changes nothing, and however full the inbox is, the stored
// meetings count.
func TestFreeBusyKeepsHeldMeetingsWhateverWaits(t *testing.T) {
	w := newGuestWorld(t)
	guests := []string{"bob@example.com", "dave@example.com"}
	start, end := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 14, 0, 0, 0, 0, time.UTC)
	busy := func(when string, hosted bool, budget *scheduling.FreeBusyBudget, held int) []scheduling.FreeBusyPeriod {
		t.Helper()
		got, err := scheduling.PersonalBusy(w.ctx, w.st, w.bob.user, hosted, start, end, budget)
		n := 0
		for _, p := range got {
			if p.Type == scheduling.FreeBusy && p.Start.Equal(time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)) {
				n++
			}
		}
		if err != nil || n != held {
			t.Errorf("%s, hosted %v: %d of %d periods are the held meeting, %v, want %d", when, hosted, n, len(got), err, held)
		}
		return got
	}
	w.invite()
	w.deliver()
	first := w.inbox(w.bob.user)[0]
	n := 0
	waits := func(method, uid string, seq int, edits ...string) {
		t.Helper()
		n++
		it := first
		it.ID, it.MessageID, it.Method, it.UID, it.CreatedAt = fmt.Sprintf("inb-%d", n), fmt.Sprintf("msg-%d", n), method, uid, first.CreatedAt.Add(time.Duration(n)*time.Second)
		it.Skeleton = []byte(strings.Replace(strings.Replace(w.event(seq, guests, edits...), "BEGIN:VEVENT", "METHOD:"+method+"\r\nBEGIN:VEVENT", 1), "UID:"+w.uid, "UID:"+uid, 1))
		if err := w.st.E2EE().PutSchedulingInbox(w.ctx, p5Org, &it); err != nil {
			t.Fatal(err)
		}
	}
	w.ok(w.bobFiles("ACCEPTED", w.reply(w.bob, "ACCEPTED", 0)))
	busy("accepted", true, scheduling.NewFreeBusyBudget(1), 1)

	const noStart = "DTSTART:20261214T090000Z\r\nDTEND:20261214T100000Z\r\n=>"
	waits("REQUEST", "uid-no-start", 0, noStart)
	waits("REQUEST", w.uid, 1, noStart)
	waits("REQUEST", w.uid, 2, "ORGANIZER:=>RRULE:FREQ=MINUTELY\r\nORGANIZER:")
	for _, hosted := range []bool{true, false} {
		busy("newer messages that can't be counted", hosted, scheduling.NewFreeBusyBudget(1), 1)
	}

	for i := range 1990 {
		waits("REQUEST", fmt.Sprintf("uid-%d", i), 0, "ORGANIZER:=>RRULE:FREQ=DAILY\r\nORGANIZER:", "20261214T090000Z=>20261214T110000Z", "20261214T100000Z=>20261214T120000Z")
	}
	if got := busy("a full inbox", true, scheduling.NewFreeBusyBudget(1), 1); len(got) < 32 {
		t.Errorf("a full inbox: %d periods, want some of what waits as well", len(got))
	}
	everybody := scheduling.NewFreeBusyBudget(scheduling.MaxFreeBusyPeople)
	for range scheduling.MaxFreeBusyPeople {
		busy("fifty people with full inboxes", true, everybody, 1)
	}

	// The newest message that can be counted decides.
	waits("REQUEST", w.uid, 3, "20261214T090000Z=>20261215T090000Z", "20261214T100000Z=>20261215T100000Z")
	busy("moved", true, scheduling.NewFreeBusyBudget(1), 0)
}

// An invitation still in the inbox is unanswered, whatever answer its sender wrote into it for the
// guest, and also if it doesn't name the guest at all or calls itself cancelled. One to an event that takes no time takes
// none only after an answer.
func TestAnUnansweredInvitationIsTentative(t *testing.T) {
	start, end := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for _, edit := range []string{"NEEDS-ACTION=>DECLINED", "NEEDS-ACTION=>ACCEPTED", "NEEDS-ACTION=>TENTATIVE", "mailto:bob@=>mailto:rob@", "ORGANIZER:=>TRANSP:TRANSPARENT\r\nORGANIZER:", "ORGANIZER:=>STATUS:CANCELLED\r\nORGANIZER:"} {
		w := newGuestWorld(t)
		ev := w.event(0, []string{"bob@example.com"}, edit)
		if r := w.queue(w.alice, w.message(w.alice, "bob@example.com", w.bob, "REQUEST", ev, 0)); r.Code != http.StatusAccepted {
			t.Fatalf("%s: %d %s", edit, r.Code, r.Body.String())
		}
		w.deliver()
		busy, err := scheduling.PersonalBusy(w.ctx, w.st, w.bob.user, true, start, end, scheduling.NewFreeBusyBudget(1))
		if err != nil || len(busy) != 1 || busy[0].Type != scheduling.FreeBusyTentative {
			t.Errorf("%s: %+v, %v, want one tentative period", edit, busy, err)
		}
		if !strings.Contains(edit, "TRANSPARENT") {
			continue
		}
		w.bob.createPersonalCalendar(bobCal, w.bob.fetchDir(w.alice, w.bob))
		etag := ""
		for i, answer := range []string{"NEEDS-ACTION", "ACCEPTED", "TENTATIVE", "DECLINED"} {
			periods := max(1-i, 0) // only the first is no answer
			copied := w.event(0, []string{"bob@example.com"}, edit, "NEEDS-ACTION=>"+answer)
			body := w.save(copied, nil)
			if answer != "NEEDS-ACTION" {
				body = w.save(copied, []map[string]any{w.reply(w.bob, answer, 0)})
			} else {
				body["fold_inbox_id"] = w.inbox(w.bob.user)[0].ID
			}
			etag = w.ok(w.bob.putGuests(w.bobPath(), etag, body))
			busy, err := scheduling.PersonalBusy(w.ctx, w.st, w.bob.user, true, start, end, scheduling.NewFreeBusyBudget(1))
			if err != nil || len(busy) != periods {
				t.Errorf("a free event, %s: %+v, %v, want %d", answer, busy, err, periods)
			}
		}
	}
}

// The inbox answer carries what a client needs to open mail and to say whose it is.
func TestInboxNamesTheMailSenderAndKey(t *testing.T) {
	w := newP5World(t)
	if err := w.st.E2EE().PutSchedulingInbox(w.ctx, p5Org, &store.SchedulingInboxItem{ID: "inb-pat", UserID: w.bob.user.ID, Method: "REQUEST",
		UID: "uid-pat", MessageID: "kycal-mail-pat", Skeleton: []byte(p5Skeleton("REQUEST", "uid-pat", 0, "20261209T090000Z", "bob@example.com")),
		Provenance: "mail", MailFrom: "pat@partner.example", InboxKeyVersion: w.bob.dev.InboxVer, InboxKeyHash: "h", Proof: "sender", Sealed: []byte("sealed")}); err != nil {
		t.Fatal(err)
	}
	r := e2eeReq(t, w.srv, w.bob.sess, "GET", "/api/e2ee/v1/accounts/me/inbox", nil, nil)
	var got struct {
		Items []struct {
			MailFrom string `json:"mail_from"`
			Key      uint64 `json:"inbox_key_version"`
		}
	}
	if err := json.Unmarshal(r.Body.Bytes(), &got); err != nil || len(got.Items) != 1 || got.Items[0].MailFrom != "pat@partner.example" || got.Items[0].Key != w.bob.dev.InboxVer {
		t.Fatalf("inbox: %d %s", r.Code, r.Body.String())
	}
}

// However much mail waits in front of it, a colleague's message is on one of the pages.
func TestInboxPages(t *testing.T) {
	w := newP5World(t)
	at := time.Now().UTC().Truncate(time.Second)
	for i := range 7 {
		it := &store.SchedulingInboxItem{ID: fmt.Sprintf("inb-%d", i), UserID: w.bob.user.ID, Method: "CANCEL", UID: "u",
			MessageID: fmt.Sprintf("m-%d", i), Skeleton: []byte(p5Skeleton("CANCEL", "u", 0, "20261209T090000Z", "bob@example.com")), Provenance: "mail",
			MailFrom: "pat@partner.example", InboxKeyVersion: 1, InboxKeyHash: "h", Proof: "sender", Sealed: []byte("ct"), CreatedAt: at.Add(time.Duration(i/3) * time.Millisecond)}
		if err := w.st.E2EE().PutSchedulingInbox(w.ctx, p5Org, it); err != nil {
			t.Fatal(err)
		}
	}
	if r := w.queue(w.alice, w.envelope(w.alice, "bob@example.com", w.bob, "CANCEL", "u2", 0, p5MessageID(t), nil)); r.Code >= 300 {
		t.Fatalf("a colleague's message: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	var got []string
	for after, pages := "", 0; pages == 0 || after != ""; pages++ {
		r := e2eeReq(t, w.srv, w.bob.sess, "GET", "/api/e2ee/v1/accounts/me/inbox?limit=2&after="+after, nil, nil)
		var page struct {
			Items []struct{ ID, UID string }
			Next  string
		}
		if err := json.Unmarshal(r.Body.Bytes(), &page); r.Code != http.StatusOK || err != nil || pages > 8 {
			t.Fatalf("page %d: %d %s", pages, r.Code, r.Body.String())
		}
		for _, it := range page.Items {
			got = append(got, cmp.Or(strings.TrimPrefix(it.UID, "u"), it.ID))
			if err := w.st.E2EE().DeleteSchedulingInbox(w.ctx, p5Org, w.bob.user.ID, it.ID); err != nil {
				t.Fatal(err)
			}
		}
		after = page.Next
	}
	if strings.Join(got, " ") != "inb-0 inb-1 inb-2 inb-3 inb-4 inb-5 inb-6 2" {
		t.Fatalf("pages gave %v", got)
	}
	if r := e2eeReq(t, w.srv, w.bob.sess, "GET", "/api/e2ee/v1/accounts/me/inbox?after=nonsense", nil, nil); r.Code != http.StatusBadRequest {
		t.Fatalf("a made-up cursor: %d", r.Code)
	}
}

// The requests are the browser module's own (cmd/calendarwasm TestGuestsFixture -update-fixture): alice
// invites bob, bob accepts, alice files that and calls the event off.
func TestGuestsRequestsOfTheBrowser(t *testing.T) {
	raw, err := os.ReadFile("testdata/web-guests.json")
	if err != nil {
		t.Fatal(err)
	}
	var bodies []map[string]any
	if err := json.Unmarshal(raw, &bodies); err != nil || len(bodies) != 6 {
		t.Fatalf("%d requests, %v", len(bodies), err)
	}
	w := newP5World(t, inviting)
	people := map[string]*p4Client{}
	etags := map[string]string{}
	for _, name := range []string{"alice", "bob", "dave"} {
		u := &store.User{ID: name, Username: name + "-web", Email: name + "@example.test", Role: "user", Status: "active",
			SSOProvider: "kysignon", SSOSubject: "web-" + name, SSOIssuer: "kyidentity https://id.example", OrgID: p5Org}
		if err := w.st.Users().CreateUser(w.ctx, u); err != nil {
			t.Fatal(err)
		}
		if name == "dave" {
			continue // not told, so no key of theirs is needed
		}
		people[name] = w.env.enrollUser(u)
		people[name].createPersonalCalendar(api.CalendarIDForTest("cal-web-"+name), people[name].fetchDir(people[name]))
	}
	for i, name := range []string{"alice", "bob", "alice", "alice", "alice", "alice"} {
		c := people[name]
		if bodies[i]["fold_inbox_id"] != nil {
			bodies[i]["fold_inbox_id"] = w.inbox(c.user)[0].ID
		}
		r := c.putGuests("/api/e2ee/v1/calendars/"+api.CalendarIDForTest("cal-web-"+name)+"/objects/lunch.ics", etags[name], bodies[i])
		if r.Code != http.StatusOK && r.Code != http.StatusCreated {
			t.Fatalf("request %d, %s: %d %s", i, name, r.Code, r.Body.String())
		}
		etags[name] = r.Header().Get("ETag")
		w.deliver()
	}
	// Nobody is invited any more, bob is invited again, and it is called off.
	in := w.inbox(people["bob"].user)
	var methods []string
	for _, m := range in {
		methods = append(methods, m.Method)
	}
	slices.Sort(methods)
	if !slices.Equal(methods, []string{"CANCEL", "CANCEL", "REQUEST"}) || len(in[0].Sealed) == 0 || len(w.inbox(people["alice"].user)) != 0 {
		t.Fatalf("bob's inbox: %+v", in)
	}
}

// The page offers guests only where they can be invited, and a sign-in page learns nothing of it.
func TestSettingsSayWhetherInvitationsAreOpen(t *testing.T) {
	w := newGuestWorld(t)
	says := func(sess e2eeSession) bool {
		t.Helper()
		r := e2eeReq(t, w.env.srv, sess, "GET", "/api/settings", nil, nil)
		var out map[string]any
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil || r.Code != http.StatusOK {
			t.Fatalf("settings: %d %v", r.Code, err)
		}
		open, there := out["invitations"]
		if there && open != true {
			t.Fatalf("invitations is %v", open)
		}
		return there
	}
	if !says(w.alice.sess) || says(e2eeSession{}) {
		t.Error("a member isn't told, or a visitor is")
	}
	w.env.cfg.Tenancy.Invitations = config.InvitationsOff
	if says(w.alice.sess) {
		t.Error("told while it is off")
	}
	inviting(w.env.cfg)
	w.env.cfg.Tenancy.Multi = false // which the configuration refuses with invitations; the page is told nothing either way
	if says(w.alice.sess) {
		t.Error("told on a self-hosted server")
	}
}

// The page offers to share a calendar only where the server takes new shares.
func TestSettingsSayWhetherSharingIsOpen(t *testing.T) {
	w := newGuestWorld(t)
	for _, c := range []struct {
		multi, sharing bool
		sess           e2eeSession
		want           any
	}{{true, true, w.alice.sess, true}, {true, false, w.alice.sess, nil}, {false, true, w.alice.sess, nil}, {true, true, e2eeSession{}, nil}} {
		w.env.cfg.Tenancy.Multi, w.env.cfg.Tenancy.Sharing = c.multi, c.sharing
		r := e2eeReq(t, w.env.srv, c.sess, "GET", "/api/settings", nil, nil)
		var out map[string]any
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil || r.Code != http.StatusOK {
			t.Fatalf("settings: %d %v", r.Code, err)
		}
		if out["sharing"] != c.want {
			t.Errorf("hosted %v, sharing %v: %v", c.multi, c.sharing, out["sharing"])
		}
	}
}
