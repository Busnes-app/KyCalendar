package api_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/calpart"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/kypost"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// E2EE P5 server half (EE8, EE10, EE15, EE23; KyPost's docs/calendar-sealed-send-v2.md).

const p5Marker = "MARKER-5b71 Quarterly layoffs"

// sealedKyPost is a KyPost that records what KyCalendar hands it and answers as told.
type sealedKyPost struct {
	mu       sync.Mutex
	sealed   []kypost.SealedRequest
	ids      []string
	enrolled []kypost.EnrolledRequest
	sent     []kypost.SendRequest
	status   int // the sealed route's answer; 0 is 202
	code     string
	outcome  string // with status 0; "" is sent
	asked    []kypost.StatesRequest
	states   map[string]kypost.State
	missed   int
	class    map[string]string // by address; "" is outside
}

func (f *sealedKyPost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	h := syncauth.FromRequest(r)
	if _, err := syncauth.Verify(kypostSecret, h, body, syncauth.Options{}); err != nil {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch h.EventType {
	case kypost.EventSealed:
		var req kypost.SealedRequest
		_ = json.Unmarshal(body, &req)
		f.sealed, f.ids = append(f.sealed, req), append(f.ids, h.EventID)
		st := f.status
		if st == 0 {
			st = http.StatusAccepted
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		if f.status == 0 {
			_, _ = fmt.Fprintf(w, `{"outcome":%q}`, cmp.Or(f.outcome, kypost.OutcomeSent))
			return
		}
		_, _ = fmt.Fprintf(w, `{"code":%q}`, f.code)
	case kypost.EventRecipients, kypost.EventStates:
		if f.status != 0 {
			w.WriteHeader(f.status)
			_, _ = fmt.Fprintf(w, `{"code":%q}`, f.code)
			return
		}
		if h.EventType == kypost.EventRecipients {
			var req kypost.RecipientsRequest
			_ = json.Unmarshal(body, &req)
			out := kypost.Recipients{Left: 18}
			for _, a := range req.Recipients {
				out.Recipients = append(out.Recipients, kypost.Recipient{Address: a, Class: cmp.Or(f.class[a], "outside")})
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		var req kypost.StatesRequest
		_ = json.Unmarshal(body, &req)
		f.asked = append(f.asked, req)
		out := kypost.States{Missed: f.missed}
		for _, id := range req.MessageIDs {
			st, ok := f.states[id]
			if !ok {
				st.State = "unknown"
			}
			st.MessageID = id
			out.States = append(out.States, st)
		}
		_ = json.NewEncoder(w).Encode(out)
	case kypost.EventEnrolled:
		var req kypost.EnrolledRequest
		_ = json.Unmarshal(body, &req)
		f.enrolled = append(f.enrolled, req)
		w.WriteHeader(http.StatusAccepted)
	case kypost.EventSend:
		var req kypost.SendRequest
		_ = json.Unmarshal(body, &req)
		f.sent = append(f.sent, req)
		w.WriteHeader(http.StatusAccepted)
	default:
		http.Error(w, "unknown event", http.StatusBadRequest)
	}
}

func (f *sealedKyPost) answer(status int, code string) {
	f.mu.Lock()
	f.status, f.code = status, code
	f.mu.Unlock()
}

type p5World struct {
	t     *testing.T
	ctx   context.Context
	srv   *api.Server
	st    store.Store
	env   *p4Env
	kp    *sealedKyPost
	alice *p4Client
	bob   *p4Client
	carol *store.User // an account that has never enrolled
	// organizer, when set, is the ORGANIZER envelope writes instead of the sender's address.
	organizer string
}

const p5Org = store.OrgID("org-a")

// p5User is an everyday account in org-a bound to KyIdentity, as KyPost names it.
func p5User(t *testing.T, st store.Store, name string) *store.User {
	t.Helper()
	ctx := context.Background()
	u := &store.User{ID: "usr_" + name, Username: name, Email: name + "@example.com", Role: "user", Status: "active",
		SSOProvider: "kysignon", SSOSubject: "sub-" + name, SSOIssuer: "kyidentity https://id.example", OrgID: p5Org}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	return u
}

func newP5World(t *testing.T, opts ...func(*config.Config)) *p5World {
	t.Helper()
	srv, st, cfg := newHostedTestServer(t, append([]func(*config.Config){func(c *config.Config) {
		c.Calendar.KyPostURL = "https://kypost.example"
		c.Calendar.KyPostSecret = kypostSecret
		c.Tenancy.Invitations = config.InvitationsPlan
	}}, opts...)...)
	kp := &sealedKyPost{}
	ts := httptest.NewTLSServer(kp)
	t.Cleanup(ts.Close)
	api.SetKyPostClientForTest(srv, &kypost.Client{BaseURL: ts.URL, Secret: kypostSecret, HTTP: ts.Client()})
	t.Cleanup(api.SetKyPostPeerForTest(srv, ts.URL, kypostSecret, ts.Client()))
	w := &p5World{t: t, ctx: context.Background(), srv: srv, st: st, kp: kp,
		env: &p4Env{t: t, srv: srv, st: st, cfg: cfg, org: p5Org}}
	w.alice = w.env.enrollUser(p5User(t, st, "alice"))
	w.bob = w.env.enrollUser(p5User(t, st, "bob"))
	w.carol = p5User(t, st, "carol")
	return w
}

func p5MessageID(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// p5Skeleton is an invitation's readable skeleton from alice: times, people, no title.
func p5Skeleton(method, uid string, seq int, stamp string, attendees ...string) string {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//KyCalendar//E2EE//EN\r\nMETHOD:" + method + "\r\nBEGIN:VEVENT\r\n")
	b.WriteString(fmt.Sprintf("UID:%s\r\nSEQUENCE:%d\r\nDTSTAMP:%s\r\nDTSTART:20261214T090000Z\r\nDTEND:20261214T100000Z\r\n", uid, seq, stamp))
	b.WriteString("ORGANIZER:mailto:alice@example.com\r\nEXDATE:20261221T090000Z\r\nX-KY-ROOM:room-1\r\n")
	for _, a := range attendees {
		b.WriteString("ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:" + a + "\r\n")
	}
	b.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")
	return b.String()
}

// envelope is alice's client's outbox submission to addr: sealed to to's inbox key, or
// skeleton-only when to is nil (an account that hasn't enrolled), signed by her device.
func (w *p5World) envelope(from *p4Client, addr string, to *p4Client, method, uid string, seq int, msgID string, mutate func(*contentkey.Envelope)) map[string]any {
	w.t.Helper()
	sk := p5Skeleton(method, uid, seq, "20261209T09000"+fmt.Sprint(seq%10)+"Z", "bob@example.com", "carol@example.com")
	org := from.user.Email
	if w.organizer != "" {
		org = w.organizer
	}
	sk = strings.Replace(sk, "ORGANIZER:mailto:alice@example.com", "ORGANIZER:mailto:"+org, 1)
	env := contentkey.Envelope{Org: string(p5Org), SenderAccount: from.user.ID, Method: method, UID: uid,
		Sequence: uint64(seq), DTStamp: "20261209T090000Z", Provenance: "client", SkeletonHash: contentkey.SkeletonHash([]byte(sk)), MessageID: msgID}
	var rec contentkey.Record
	var ct []byte
	var err error
	if to != nil {
		env.RecipientAccount = to.user.ID
		if mutate != nil {
			mutate(&env)
		}
		rec, ct, err = contentkey.SealEnvelope(env, to.dev.InboxVer, to.dev.InboxKey.PublicKey(), []byte("SUMMARY:"+p5Marker))
	} else {
		env.RecipientAccount = "mailto:" + addr
		if mutate != nil {
			mutate(&env)
		}
		rec, err = env.Record(nil)
	}
	if err != nil {
		w.t.Fatal(err)
	}
	if err := rec.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: from.user.ID, Version: from.dev.DeviceID}, from.dev.DeviceSign); err != nil {
		w.t.Fatal(err)
	}
	body := map[string]any{"recipient": "mailto:" + addr, "method": method, "uid": uid, "message_id": msgID,
		"skeleton": sk, "envelope_record": rec.Encode()}
	if ct != nil {
		body["sealed"] = ct
	}
	return body
}

func (w *p5World) submit(c *p4Client, body map[string]any) *httptest.ResponseRecorder {
	w.t.Helper()
	return e2eeReq(w.t, w.srv, c.sess, "POST", "/api/e2ee/v1/outbox", body, c.proof("POST", "/api/e2ee/v1/outbox"))
}

// queue submits an organizer's message by itself, for tests of the record checks and of delivery. On
// a hosted server only the guests route takes one, together with its event (TestGuests…), and runs
// these same checks, so this asks as a self-hosted server does, where the session alone will do.
func (w *p5World) queue(c *p4Client, body map[string]any) *httptest.ResponseRecorder {
	w.t.Helper()
	w.env.cfg.Tenancy.Multi = false
	defer func() { w.env.cfg.Tenancy.Multi = true }()
	return e2eeReq(w.t, w.srv, c.sess, "POST", "/api/e2ee/v1/outbox", body, nil)
}

// mailFields is what KyPost binds to a calendar mail from from that it hands over for c.
func (w *p5World) mailFields(c *p4Client, from, method, eventID string) contentkey.KyPostInbound {
	return contentkey.KyPostInbound{Cell: "us-east-1", Org: string(p5Org), Account: c.user.ID, From: from, Method: method, EventID: eventID,
		InboxKeyVersion: c.dev.InboxVer, InboxKeyHash: contentkey.KyPostKeyHash(c.dev.InboxKey.PublicKey()), Proof: contentkey.ProofSender}
}

// mailBody is KyPost's hand-over of it (4b).
func mailBody(name string, f contentkey.KyPostInbound, skeleton string, sealed []byte) map[string]any {
	return map[string]any{"version": 2, "sub": "sub-" + name, "issuer": "https://id.example", "org_id": f.Org, "from": f.From, "method": f.Method,
		"proof": f.Proof, "skeleton": skeleton, "inbox_key_version": f.InboxKeyVersion, "inbox_key_hash": f.InboxKeyHash, "sealed": sealed}
}

func cutSkeleton(t *testing.T, object, method string) string {
	t.Helper()
	o, code := calpart.Parse(t.Context(), []byte(object), method)
	if code != calpart.None {
		t.Fatal(code)
	}
	sk, code := o.Skeleton(t.Context())
	if code != calpart.None {
		t.Fatal(code)
	}
	return string(sk)
}

func (w *p5World) deliver() {
	w.t.Helper()
	for i := 0; i < 10 && w.srv.DeliverScheduled(w.ctx); i++ {
	}
}

func (w *p5World) inbox(u *store.User) []store.SchedulingInboxItem {
	w.t.Helper()
	items, err := w.st.E2EE().ListSchedulingInbox(w.ctx, p5Org, u.ID, nil, 100)
	if err != nil {
		w.t.Fatal(err)
	}
	return items
}

// due is every pending outbox row now, with its payload.
func (w *p5World) due() []*store.OutboxMessage {
	w.t.Helper()
	rows, err := w.st.Calendars().DueOutbox(w.ctx, time.Now().Add(5*time.Minute), 100)
	if err != nil {
		w.t.Fatal(err)
	}
	return rows
}

// pending is every unexpired pending outbox row: a retry backoff is at most an hour.
func (w *p5World) pending() []*store.OutboxMessage {
	w.t.Helper()
	rows, err := w.st.Calendars().DueOutbox(w.ctx, time.Now().Add(2*time.Hour), 100)
	if err != nil {
		w.t.Fatal(err)
	}
	return rows
}

func noMarkerIn(t *testing.T, where string, bs ...[]byte) {
	t.Helper()
	for _, b := range bs {
		if bytes.Contains(b, []byte("MARKER-5b71")) || bytes.Contains(b, []byte("layoffs")) {
			t.Fatalf("%s holds the marker title", where)
		}
	}
}

// P5: an invitation's free/busy shows on the recipient's side before any recipient device is
// online; a skeleton-only envelope for an unenrolled account is held in its scheduling inbox and
// counts for free/busy; the outbox, at every state, holds no marker title.
func TestE2EEScheduleDeliversToInboxesAndFreeBusy(t *testing.T) {
	w := newP5World(t)
	toBob := w.envelope(w.alice, "bob@example.com", w.bob, "REQUEST", "uid-1", 0, p5MessageID(t), nil)
	toCarol := w.envelope(w.alice, "carol@example.com", nil, "REQUEST", "uid-1", 0, p5MessageID(t), nil)
	for _, b := range []map[string]any{toBob, toCarol} {
		if r := w.queue(w.alice, b); r.Code != http.StatusAccepted {
			t.Fatalf("submit: %d %s", r.Code, r.Body.String())
		}
	}
	pending := w.due()
	if len(pending) != 2 {
		t.Fatalf("pending rows: %d", len(pending))
	}
	for _, m := range pending {
		if m.Kind != store.OutboxEnvelope || m.ExpiresAt == nil || time.Until(*m.ExpiresAt) > 24*time.Hour {
			t.Fatalf("row %+v", m)
		}
		noMarkerIn(t, "a pending outbox row", m.Body, m.Sealed, m.EnvelopeRecord)
	}
	w.deliver()
	if len(w.due()) != 0 {
		t.Fatal("rows still pending after delivery")
	}
	bobIn, carolIn := w.inbox(w.bob.user), w.inbox(w.carol)
	if len(bobIn) != 1 || len(bobIn[0].Sealed) == 0 || bobIn[0].SenderID != w.alice.user.ID || bobIn[0].Provenance != "client" ||
		bobIn[0].MessageID != toBob["message_id"] || bobIn[0].UID != "uid-1" {
		t.Fatalf("bob's inbox: %+v", bobIn)
	}
	if len(carolIn) != 1 || len(carolIn[0].Sealed) != 0 {
		t.Fatalf("carol's inbox: %+v", carolIn)
	}
	for _, it := range append(bobIn, carolIn...) {
		noMarkerIn(t, "a scheduling inbox row", it.Skeleton, it.EnvelopeRecord, it.Sealed)
	}
	// Bob's device opens what the server can't.
	rec, _ := contentkey.DecodeRecord(bobIn[0].EnvelopeRecord)
	if pt, err := contentkey.OpenEnvelope(w.bob.dev.InboxKey, rec, bobIn[0].Sealed); err != nil || !strings.Contains(string(pt), p5Marker) {
		t.Fatalf("bob opens his envelope: %v", err)
	}
	// Free/busy shows the meeting for both, before either has a device online for it.
	start, end := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for _, u := range []*store.User{w.bob.user, w.carol} {
		busy, err := scheduling.PersonalBusy(w.ctx, w.st, u, true, start, end, scheduling.NewFreeBusyBudget(1))
		if err != nil || len(busy) != 1 || !busy[0].Start.Equal(time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)) {
			t.Fatalf("%s's free/busy: %+v, %v", u.Username, busy, err)
		}
	}
	// A later CANCEL in the inbox frees the time again.
	cancel := w.envelope(w.alice, "carol@example.com", nil, "CANCEL", "uid-1", 1, p5MessageID(t), nil)
	if r := w.queue(w.alice, cancel); r.Code != http.StatusAccepted {
		t.Fatalf("cancel: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	if busy, err := scheduling.PersonalBusy(w.ctx, w.st, w.carol, true, start, end, scheduling.NewFreeBusyBudget(1)); err != nil || len(busy) != 0 {
		t.Fatalf("carol's free/busy after the CANCEL: %+v, %v", busy, err)
	}
}

// P5: the server stores only what the client's signed record binds: this org, this sender, the
// recipient's account (an address only while skeleton-only), method, UID, message ID, skeleton
// hash and ciphertext hash. Message IDs are the client's random IDs and the dedupe key, per sender.
func TestE2EEOutboxBindsTheRecord(t *testing.T) {
	w := newP5World(t)
	refuse := func(name string, body map[string]any, code string) {
		t.Helper()
		r := w.queue(w.alice, body)
		if r.Code == http.StatusAccepted || !strings.Contains(r.Body.String(), code) {
			t.Errorf("%s: %d %s, want %s", name, r.Code, r.Body.String(), code)
		}
	}
	id := p5MessageID(t)
	base := func() map[string]any {
		return w.envelope(w.alice, "bob@example.com", w.bob, "REQUEST", "uid-2", 0, id, nil)
	}
	for name, bad := range map[string]string{"short": "msg-1", "padded": id + "==", "long": strings.Repeat("A", 65), "none": ""} {
		b := base()
		b["message_id"] = bad
		refuse("message ID "+name, b, "bad_message_id")
	}
	b := base()
	b["dedupe_key"] = p5MessageID(t)
	refuse("a dedupe key that isn't the message ID", b, "bad_message_id")
	b = base()
	b["message_id"] = p5MessageID(t)
	refuse("a record for another message ID", b, "bad_record")
	b = base()
	b["uid"] = "uid-other"
	refuse("another UID", b, "bad_record")
	b = base()
	b["sealed"] = []byte("other ciphertext")
	refuse("another ciphertext", b, "bad_record")
	b = base()
	b["skeleton"] = strings.Replace(b["skeleton"].(string), "DTSTART:20261214T090000Z", "DTSTART:20261214T080000Z", 1)
	refuse("another skeleton", b, "bad_record")
	b = base()
	b["recipient"] = "mailto:carol@example.com"
	refuse("another recipient", b, "bad_record")
	refuse("bob's envelope, submitted by alice", w.envelope(w.bob, "bob@example.com", w.bob, "REQUEST", "uid-2", 0, id, nil), "bad_record")
	w.organizer = "alice@example.com" // bob's own signed envelope naming alice as ORGANIZER
	refuse("bob's envelope for alice's meeting, submitted by alice", w.envelope(w.bob, "bob@example.com", w.bob, "REQUEST", "uid-2", 0, id, nil), "bad_record")
	w.organizer = ""
	refuse("another org's envelope", w.envelope(w.alice, "bob@example.com", w.bob, "REQUEST", "uid-2", 0, id,
		func(e *contentkey.Envelope) { e.Org = "org-other" }), "bad_record")
	refuse("a sealed envelope to an address", w.envelope(w.alice, "bob@example.com", w.bob, "REQUEST", "uid-2", 0, id,
		func(e *contentkey.Envelope) { e.RecipientAccount = "mailto:bob@example.com" }), "bad_record")
	refuse("an address outside the org", w.envelope(w.alice, "pat@partner.example", nil, "REQUEST", "uid-2", 0, id, nil), "unknown_recipient")
	b = base()
	delete(b, "envelope_record")
	refuse("no record", b, "plaintext_refused")

	// The same message twice is one message; another sender's same ID is theirs.
	if r := w.queue(w.alice, base()); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	if r := w.queue(w.alice, base()); r.Code != http.StatusAccepted {
		t.Fatalf("resubmit: %d %s", r.Code, r.Body.String())
	}
	if got := len(w.due()); got != 1 {
		t.Fatalf("pending after a duplicate: %d", got)
	}
	if r := w.queue(w.bob, w.envelope(w.bob, "alice@example.com", w.alice, "REQUEST", "uid-3", 0, id, nil)); r.Code != http.StatusAccepted {
		t.Fatalf("bob's message with alice's ID: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	if n := len(w.inbox(w.bob.user)); n != 1 {
		t.Fatalf("bob's inbox after a duplicate: %d", n)
	}
	if n := len(w.inbox(w.alice.user)); n != 1 {
		t.Fatalf("alice's inbox: another sender's same message ID was dropped: %d", n)
	}

	// A reply binds its attendee (the caller) and its organizer (the recipient).
	reply := func(attendee, organizer string) map[string]any {
		t.Helper()
		sk := strings.Replace(p5Skeleton("REPLY", "uid-r", 0, "20261209T090000Z", "bob@example.com"), "PARTSTAT=NEEDS-ACTION", "PARTSTAT=ACCEPTED", 1)
		rec, err := contentkey.NewRecord(contentkey.TypeReply, string(p5Org), []byte(attendee), nil, []byte(organizer), nil,
			[]byte("uid-r"), nil, []byte("0"), []byte("20261209T090000Z"), []byte("ACCEPTED"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if attendee == w.bob.user.ID { // a record naming another attendee can't carry bob's signature
			if err := rec.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: w.bob.user.ID, Version: w.bob.dev.DeviceID}, w.bob.dev.DeviceSign); err != nil {
				t.Fatal(err)
			}
		}
		return map[string]any{"recipient": "mailto:alice@example.com", "method": "REPLY", "uid": "uid-r", "message_id": p5MessageID(t),
			"skeleton": sk, "envelope_record": rec.Encode()}
	}
	rejectAs := func(name string, body map[string]any, code string) {
		t.Helper()
		if r := w.submit(w.bob, body); r.Code == http.StatusAccepted || !strings.Contains(r.Body.String(), code) {
			t.Errorf("%s: %d %s, want %s", name, r.Code, r.Body.String(), code)
		}
	}
	rejectAs("a reply for another attendee", reply(w.carol.ID, w.alice.user.ID), "bad_record")
	rejectAs("a reply to another organizer", reply(w.bob.user.ID, w.carol.ID), "bad_record")
	if r := w.submit(w.bob, reply(w.bob.user.ID, w.alice.user.ID)); r.Code != http.StatusAccepted {
		t.Fatalf("bob's reply: %d %s", r.Code, r.Body.String())
	}
}

// kypostBody is alice's client's external mail for addr, her answer to somebody outside: bytes sealed to KyPost (the server can't
// tell), the pinned key version and the bound expiry.
func kypostBody(addr, msgID string, expires time.Time) map[string]any {
	return map[string]any{"recipient": "mailto:" + addr, "method": "REPLY", "uid": "uid-x", "message_id": msgID,
		"sealed": []byte("sealed to KyPost"), "kypost": map[string]any{"cell": "us-east-1", "key_version": 7, "class": "outside", "expires": expires.Unix()}}
}

// EE10: external mail reaches KyPost exactly as the client sealed it, with the fields the client
// bound; nothing readable is accepted; an org address is never external; KyPost's answers decide
// delete or retry, and nothing is re-sealed.
func TestE2EEKyPostSealedHandoff(t *testing.T) {
	w := newP5World(t)
	exp := time.Now().Add(23 * time.Hour).Truncate(time.Second)
	refuse := func(name string, body map[string]any, code string) {
		t.Helper()
		r := w.submit(w.alice, body)
		if r.Code == http.StatusAccepted || !strings.Contains(r.Body.String(), code) {
			t.Errorf("%s: %d %s, want %s", name, r.Code, r.Body.String(), code)
		}
	}
	b := kypostBody("pat@partner.example", p5MessageID(t), exp)
	b["skeleton"] = p5Skeleton("REPLY", "uid-x", 0, "20261209T090000Z", "pat@partner.example")
	refuse("a readable skeleton", b, "plaintext_refused")
	refuse("an org address", kypostBody("bob@example.com", p5MessageID(t), exp), "internal_recipient")
	refuse("an expiry past 24 hours", kypostBody("pat@partner.example", p5MessageID(t), time.Now().Add(25*time.Hour)), "bad_kypost")
	refuse("an expiry passed", kypostBody("pat@partner.example", p5MessageID(t), time.Now().Add(-time.Minute)), "bad_kypost")
	b = kypostBody("pat@partner.example", p5MessageID(t), exp)
	b["method"] = "COUNTER"
	refuse("another method", b, "guests_route")

	id := p5MessageID(t)
	if r := w.submit(w.alice, kypostBody("pat@partner.example", id, exp)); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	// KyPost is busy: the payload stays, unchanged, for a retry.
	w.kp.answer(http.StatusTooManyRequests, "rate_limited")
	w.deliver()
	rows := w.due()
	if len(rows) != 1 || string(rows[0].Sealed) != "sealed to KyPost" {
		t.Fatalf("after a 429: %+v", rows)
	}
	w.kp.answer(0, "")
	if err := w.st.Calendars().FinishOutbox(w.ctx, rows[0].ID, "pending", time.Now().Add(-time.Second), "retry"); err != nil {
		t.Fatal(err)
	}
	w.deliver()
	if len(w.due()) != 0 {
		t.Fatal("still pending after KyPost took it")
	}
	w.kp.mu.Lock()
	sent, ids := w.kp.sealed, w.kp.ids
	w.kp.mu.Unlock()
	if len(sent) != 2 || ids[0] != kypost.SealedEventPrefix+id || ids[1] != ids[0] {
		t.Fatalf("event IDs %v", ids)
	}
	want := kypost.SealedRequest{User: kypost.User{Sub: "sub-alice", Issuer: "https://id.example", OrgID: string(p5Org)},
		Cell: "us-east-1", SenderAccount: w.alice.user.ID, From: "alice@example.com", Recipient: "pat@partner.example",
		Version: 2, Class: "outside", Method: "REPLY", MessageID: id, KeyVersion: 7, Expires: exp.Unix(), Sealed: []byte("sealed to KyPost")}
	for _, got := range sent {
		if got.User != want.User || got.Version != want.Version || got.Class != want.Class || got.Cell != want.Cell || got.SenderAccount != want.SenderAccount || got.From != want.From ||
			got.Recipient != want.Recipient || got.Method != want.Method || got.MessageID != want.MessageID ||
			got.KeyVersion != want.KeyVersion || got.Expires != want.Expires || !bytes.Equal(got.Sealed, want.Sealed) {
			t.Fatalf("handed KyPost %+v, want %+v", got, want)
		}
	}
	// An account paused for review is retried like a 429; a blocked one is final.
	w.kp.answer(http.StatusForbidden, "send_paused")
	if r := w.submit(w.alice, kypostBody("pat@partner.example", p5MessageID(t), exp)); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	if rows = w.due(); len(rows) != 1 {
		t.Fatalf("after send_paused: %d pending", len(rows))
	}
	// A sync lag at KyPost and a code it has not told us about are retried too (contract §3).
	for _, a := range []struct {
		status int
		code   string
	}{{http.StatusNotFound, "no_user"}, {http.StatusUnprocessableEntity, "something_new"}} {
		w.kp.answer(a.status, a.code)
		if err := w.st.Calendars().FinishOutbox(w.ctx, rows[0].ID, "pending", time.Now().Add(-time.Second), "retry"); err != nil {
			t.Fatal(err)
		}
		w.deliver()
		if rows = w.pending(); len(rows) != 1 {
			t.Fatalf("after %d %s: %d pending", a.status, a.code, len(rows))
		}
	}
	w.kp.answer(http.StatusForbidden, "external_send_blocked")
	if err := w.st.Calendars().FinishOutbox(w.ctx, rows[0].ID, "pending", time.Now().Add(-time.Second), "retry"); err != nil {
		t.Fatal(err)
	}
	w.deliver()
	if len(w.pending()) != 0 {
		t.Fatal("a blocked sender's payload is still pending")
	}
	// A refusal deletes the payload; nothing is retried.
	w.kp.answer(http.StatusConflict, "now_outside")
	if r := w.submit(w.alice, kypostBody("pat@partner.example", p5MessageID(t), exp)); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	if len(w.pending()) != 0 {
		t.Fatal("a refused payload is still pending")
	}
}

// P5: a pending payload is gone at 24 hours, also for a suspended org whose delivery is paused.
func TestE2EEOutboxExpiresForASuspendedOrg(t *testing.T) {
	w := newP5World(t)
	id := p5MessageID(t)
	if r := w.submit(w.alice, kypostBody("pat@partner.example", id, time.Now().Add(23*time.Hour+50*time.Minute))); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	if r := w.queue(w.alice, w.envelope(w.alice, "carol@example.com", nil, "REQUEST", "uid-4", 0, p5MessageID(t), nil)); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	if err := w.st.ApplyOrgs(w.ctx, "org-staff", []store.MirroredOrg{
		{ID: "org-a", Status: "suspended", Revision: 2, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
	}, 2); err != nil {
		t.Fatal(err)
	}
	w.deliver()
	if n, err := w.st.Calendars().ExpireOutbox(w.ctx, time.Now().Add(23*time.Hour+time.Minute)); err != nil || n != 0 {
		t.Fatalf("expired early: %d, %v", n, err)
	}
	n, err := w.st.Calendars().ExpireOutbox(w.ctx, time.Now().Add(24*time.Hour+time.Second))
	if err != nil || n != 2 {
		t.Fatalf("expired at 24 hours: %d, %v", n, err)
	}
	if rows := w.due(); len(rows) != 0 {
		t.Fatalf("still pending: %+v", rows)
	}
}

// 4a and 4b: KyPost learns the inbox key from the account's verified bundle chain, and a mailed
// invitation it sealed at its edge is filed as untrusted mail that only the account's clients
// open; one sealed to an old key is refused.
func TestE2EEKyPostInboxKeyAndSealedInbound(t *testing.T) {
	w := newP5World(t)
	n := 0
	post := func(path, event string, v any) *httptest.ResponseRecorder {
		n++
		return signedPost(t, w.srv, path, event, fmt.Sprintf("kypost-inbound-%d", n), v)
	}
	var got struct {
		Enrolled        bool   `json:"enrolled"`
		Cell            string `json:"cell"`
		OrgID           string `json:"org_id"`
		Account         string `json:"account"`
		InboxKeyVersion uint64 `json:"inbox_key_version"`
		InboxKey        []byte `json:"inbox_key"`
		InboxKeyHash    string `json:"inbox_key_hash"`
	}
	r := post("/api/kypost/inbox-key", kypost.EventInboxKey, map[string]any{"sub": "sub-bob", "issuer": "https://id.example", "org_id": "org-a"})
	if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &got) != nil || !got.Enrolled || got.Cell != "us-east-1" ||
		got.OrgID != "org-a" || got.Account != w.bob.user.ID || got.InboxKeyVersion != w.bob.dev.InboxVer ||
		!bytes.Equal(got.InboxKey, w.bob.dev.InboxKey.PublicKey()) || got.InboxKeyHash != contentkey.KyPostKeyHash(got.InboxKey) {
		t.Fatalf("bob's inbox key: %d %s", r.Code, r.Body.String())
	}
	if r := post("/api/kypost/inbox-key", kypost.EventInboxKey, map[string]any{"sub": "sub-carol", "issuer": "https://id.example", "org_id": "org-a"}); r.Code != http.StatusOK ||
		strings.TrimSpace(r.Body.String()) != `{"enrolled":false}` {
		t.Fatalf("carol, not enrolled: %d %s", r.Code, r.Body.String())
	}
	if r := post("/api/kypost/inbox-key", kypost.EventInboxKey, map[string]any{"sub": "sub-nobody", "issuer": "https://id.example", "org_id": "org-a"}); r.Code != http.StatusNotFound ||
		!strings.Contains(r.Body.String(), "no_user") {
		t.Fatalf("an unknown account: %d %s", r.Code, r.Body.String())
	}

	object := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:pat-1\r\nDTSTAMP:20261209T090000Z\r\n" +
		"DTSTART:20261215T090000Z\r\nDTEND:20261215T100000Z\r\nSUMMARY:" + p5Marker + "\r\nORGANIZER:mailto:pat@partner.example\r\n" +
		"ATTENDEE:mailto:bob@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	skel := cutSkeleton(t, object, "REQUEST")
	var signed map[string]any
	inbound := func(eventID string, version uint64) (*httptest.ResponseRecorder, contentkey.KyPostInbound, []byte) {
		f := w.mailFields(w.bob, "pat@partner.example", "REQUEST", eventID)
		f.InboxKeyVersion = version
		ct, err := contentkey.SealKyPostInbound(w.bob.dev.InboxKey.PublicKey(), f, []byte(object))
		if err != nil {
			t.Fatal(err)
		}
		body := mailBody("bob", f, skel, ct)
		if signed != nil {
			body["signed"] = signed
		}
		return signedPost(t, w.srv, "/api/itip/inbound", kypost.EventInbound, eventID, body), f, ct
	}
	// A signature that says nothing in particular: the server judges only its form. The
	// mailbox is an address nothing else in the message has.
	signed = map[string]any{"key_version": 7, "mailbox": "bobs-mailbox@example.com", "arrived_at": 1798280105, "signature": []byte("short")}
	if r, _, _ := inbound("kypost-inbound-form", w.bob.dev.InboxVer); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "bad_body") {
		t.Fatalf("half a signature: %d %s", r.Code, r.Body.String())
	}
	signature := bytes.Repeat([]byte("s"), hybridsig.SignatureBytes)
	signed["signature"] = signature
	if r, _, _ := inbound("kypost-inbound-old", w.bob.dev.InboxVer+1); r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "stale_key") {
		t.Fatalf("an old key: %d %s", r.Code, r.Body.String())
	}
	r, fields, ct := inbound("kypost-inbound-ok", w.bob.dev.InboxVer)
	if r.Code != http.StatusOK {
		t.Fatalf("sealed inbound: %d %s", r.Code, r.Body.String())
	}
	items := w.inbox(w.bob.user)
	if len(items) != 1 || items[0].Provenance != "mail" || items[0].MailFrom != "pat@partner.example" ||
		items[0].InboxKeyVersion != w.bob.dev.InboxVer || items[0].MessageID != "kypost-inbound-ok" || len(items[0].EnvelopeRecord) != 0 ||
		!bytes.Equal(items[0].Sealed, ct) {
		t.Fatalf("bob's inbox: %+v", items)
	}
	noMarkerIn(t, "the filed mail", items[0].Skeleton)
	// Of the signature, only what bob's browser needs is kept and handed on: the mailbox is in neither.
	if want := `{"key_version":7,"arrived_at":1798280105,"signature":"` + base64.StdEncoding.EncodeToString(signature) + `"}`; items[0].Signed != want {
		t.Fatalf("the signature: %s", items[0].Signed)
	}
	if row := fmt.Sprintf("%+v", items[0]); strings.Contains(row, "bobs-mailbox") {
		t.Fatalf("the row names the mailbox: %s", row)
	}
	if r := e2eeReq(t, w.srv, w.bob.sess, "GET", "/api/e2ee/v1/accounts/me/inbox", nil, nil); !strings.Contains(r.Body.String(), `"signed":`+items[0].Signed) ||
		strings.Contains(r.Body.String(), "bobs-mailbox") {
		t.Fatalf("the inbox bob's browser reads: %s", r.Body.String())
	}
	// What the server filed is all bob's client needs to open it, and only bob's key opens it.
	f := contentkey.KyPostInbound{Cell: fields.Cell, Org: string(p5Org), Account: items[0].UserID, From: items[0].MailFrom, Method: items[0].Method,
		EventID: items[0].MessageID, InboxKeyVersion: items[0].InboxKeyVersion, InboxKeyHash: items[0].InboxKeyHash, Proof: items[0].Proof}
	if pt, err := contentkey.OpenKyPostInbound(w.bob.dev.InboxKey, f, items[0].Sealed); err != nil || string(pt) != object {
		t.Fatalf("bob opens the mail: %v", err)
	}
	if _, err := contentkey.OpenKyPostInbound(w.alice.dev.InboxKey, f, items[0].Sealed); err == nil {
		t.Fatal("alice opens bob's mail")
	}
	// Nothing larger than an object it would be filed as is stored.
	{
		f := w.mailFields(w.bob, "pat@partner.example", "REQUEST", "kypost-inbound-big")
		ct, err := contentkey.SealKyPostInbound(w.bob.dev.InboxKey.PublicKey(), f, bytes.Repeat([]byte("x"), calendar.MaxObjectSize))
		if err != nil {
			t.Fatal(err)
		}
		body := mailBody("bob", f, skel, ct)
		// Refused before or at the store (which refuses any item larger than an object).
		if r := signedPost(t, w.srv, "/api/itip/inbound", kypost.EventInbound, "kypost-inbound-big", body); r.Code < 400 || len(w.inbox(w.bob.user)) != 1 {
			t.Fatalf("an oversized sealed inbound: %d %s", r.Code, r.Body.String())
		}
	}
	// Plaintext is still refused.
	plain := map[string]any{"sub": "sub-bob", "issuer": "https://id.example", "org_id": "org-a", "from": "pat@partner.example",
		"dkim_aligned": true, "ics": object}
	if r := post("/api/itip/inbound", kypost.EventInbound, plain); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "bad_body") {
		t.Fatalf("plaintext inbound: %d %s", r.Code, r.Body.String())
	}
}

// 4d: an account's first inbox key tells KyPost to deliver what it held; the call carries no key.
func TestE2EEEnrollmentTellsKyPost(t *testing.T) {
	w := newP5World(t)
	w.env.enrollUser(w.carol)
	// alice's and bob's hand-offs from setup may still arrive; carol's is counted by subject.
	deadline := time.Now().Add(10 * time.Second)
	for {
		w.kp.mu.Lock()
		var got []kypost.EnrolledRequest
		for _, e := range w.kp.enrolled {
			if e.User.Sub == "sub-carol" {
				got = append(got, e)
			}
		}
		w.kp.mu.Unlock()
		if len(got) == 1 {
			if got[0].User != (kypost.User{Sub: "sub-carol", Issuer: "https://id.example", OrgID: "org-a"}) {
				t.Fatalf("enrolled %+v", got[0])
			}
			// One hand-off per enrollment: nothing more for carol arrives.
			time.Sleep(200 * time.Millisecond)
			w.kp.mu.Lock()
			n := 0
			for _, e := range w.kp.enrolled {
				if e.User.Sub == "sub-carol" {
					n++
				}
			}
			w.kp.mu.Unlock()
			if n != 1 {
				t.Fatalf("carol's enrollment hand-offs: %d", n)
			}
			return
		}
		if len(got) > 1 || time.Now().After(deadline) {
			t.Fatalf("carol's enrollment hand-offs: %+v", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// An identity reset makes a new inbox key: KyPost is told, or it would go on sealing to the old one.
func TestE2EEResetTellsKyPost(t *testing.T) {
	srv, st, cfg := setupTestServerWith(t, func(c *config.Config) {
		c.Calendar.Scheduling = config.SchedulingOn
		c.Calendar.KyPostURL = "https://kypost.example"
		c.Calendar.KyPostSecret = kypostSecret
	})
	st.RequireSealed(true)
	kp := &sealedKyPost{}
	ts := httptest.NewTLSServer(kp)
	t.Cleanup(ts.Close)
	t.Cleanup(api.SetKyPostPeerForTest(srv, ts.URL, kypostSecret, ts.Client()))
	env := &p4Env{t: t, srv: srv, st: st, cfg: cfg, org: store.DefaultOrg}
	u := &store.User{ID: "usr_alice", Username: "alice", Email: "alice@example.com", Role: "user", Status: "active",
		SSOProvider: "kysignon", SSOSubject: "sub-alice", SSOIssuer: "kyidentity https://id.example", OrgID: store.DefaultOrg}
	if err := st.Users().CreateUser(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	alice := env.enrollUser(u)
	told := func(want int) {
		t.Helper()
		var n int
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			kp.mu.Lock()
			n = len(kp.enrolled)
			kp.mu.Unlock()
			if n >= want {
				break
			}
		}
		if n != want {
			t.Fatalf("KyPost told %d times, want %d", n, want)
		}
	}
	told(1)
	alice.resetIdentity(alice.fetchDir(alice), nil)
	told(2)
}

// P5: in hosted mode an RSVP card answer, an out-of-office auto-tentative and an out-of-office
// event store no text beyond the skeleton.
func TestE2EEHostedAnswersStoreNoText(t *testing.T) {
	w := newP5World(t)
	// Bob answers alice's invitation from KyPost's card, with a comment KyPost might have sent.
	// In hosted mode KyPost's card carries the skeleton; a full invitation is refused unread.
	invite := p5Skeleton("REQUEST", "uid-5", 0, "20261209T090000Z", "bob@example.com")
	full := strings.Replace(invite, "ORGANIZER:mailto:alice@example.com", "SUMMARY:"+p5Marker+"\r\nORGANIZER;CN=Alice:mailto:alice@example.com", 1)
	if r := signedPost(t, w.srv, "/api/itip/respond", kypost.EventRespond, "kypost-respond-full", map[string]any{
		"sub": "sub-bob", "issuer": "https://id.example", "org_id": "org-a", "uid": "uid-5", "partstat": "ACCEPTED", "ics": full}); r.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(r.Body.String(), "plaintext_refused") || len(w.inbox(w.alice.user)) != 0 {
		t.Fatalf("RSVP card with a full invitation: %d %s", r.Code, r.Body.String())
	}
	r := signedPost(t, w.srv, "/api/itip/respond", kypost.EventRespond, "kypost-respond-1", map[string]any{
		"sub": "sub-bob", "issuer": "https://id.example", "org_id": "org-a", "uid": "uid-5", "partstat": "ACCEPTED", "ics": invite,
		"comment": p5Marker})
	if r.Code != http.StatusOK {
		t.Fatalf("RSVP card: %d %s", r.Code, r.Body.String())
	}
	items := w.inbox(w.alice.user)
	if len(items) != 1 || items[0].Method != "REPLY" || items[0].Provenance != "mail" || items[0].SenderID != w.bob.user.ID ||
		len(items[0].Sealed) != 0 || !strings.Contains(string(items[0].Skeleton), "PARTSTAT=ACCEPTED:mailto:bob@example.com") ||
		strings.Contains(string(items[0].Skeleton), "COMMENT") || strings.Contains(string(items[0].Skeleton), "carol") {
		t.Fatalf("alice's inbox: %+v", items)
	}
	noMarkerIn(t, "the RSVP answer", items[0].Skeleton)
	// An outside organizer gets the skeleton-only REPLY through KyPost.
	outside := strings.Replace(invite, "ORGANIZER:mailto:alice@example.com", "ORGANIZER:mailto:pat@partner.example", 1)
	if r := signedPost(t, w.srv, "/api/itip/respond", kypost.EventRespond, "kypost-respond-2", map[string]any{
		"sub": "sub-bob", "issuer": "https://id.example", "org_id": "org-a", "uid": "uid-5", "partstat": "DECLINED", "ics": outside}); r.Code != http.StatusOK {
		t.Fatalf("RSVP card, outside organizer: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	w.kp.mu.Lock()
	sent := w.kp.sent
	w.kp.mu.Unlock()
	if len(sent) != 1 || sent[0].Method != "REPLY" || !strings.Contains(sent[0].ICS, "PARTSTAT=DECLINED") || strings.Contains(sent[0].ICS, "SUMMARY") {
		t.Fatalf("to KyPost: %+v", sent)
	}

	// Bob's out-of-office: a skeleton-only event, then alice's next invitation is answered
	// TENTATIVE with a skeleton-only REPLY and no comment.
	now := time.Now().UTC()
	if r := signedPost(t, w.srv, "/api/kypost/out-of-office", kypost.EventOOO, "kypost-ooo-1", map[string]any{
		"sub": "sub-bob", "issuer": "https://id.example", "org_id": "org-a", "revision": 1, "away": true, "tentative": true,
		"start": now.Add(-time.Hour).Format(time.RFC3339), "end": now.Add(72 * time.Hour).Format(time.RFC3339),
		"comment_local": p5Marker, "comment_remote": p5Marker}); r.Code != http.StatusOK {
		t.Fatalf("out-of-office: %d %s", r.Code, r.Body.String())
	}
	if o, err := w.st.Users().OutOfOffice(w.ctx, w.bob.user.ID); err != nil || o.CommentLocal != "" || o.CommentRemote != "" {
		t.Fatalf("hosted mode kept the out-of-office comments: %+v %v", o, err)
	}
	cals, err := w.st.Calendars().ListCalendarsByOwner(w.ctx, "user", w.bob.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	var ooo *store.CalendarObject
	for _, c := range cals {
		if o, err := w.st.Calendars().GetObjectByUID(w.ctx, c.ID, scheduling.OutOfOfficeUID(w.bob.user.ID)); err == nil {
			ooo = o
		}
	}
	if ooo == nil || len(ooo.Sealed) != 0 || strings.Contains(string(ooo.Data), "SUMMARY") || !strings.Contains(string(ooo.Data), "X-KYCALENDAR-OUT-OF-OFFICE") ||
		!strings.Contains(string(ooo.Data), "TRANSP:OPAQUE") {
		t.Fatalf("out-of-office event: %+v", ooo)
	}
	if r := w.queue(w.alice, w.envelope(w.alice, "bob@example.com", w.bob, "REQUEST", "uid-6", 0, p5MessageID(t), nil)); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	var tentative *store.SchedulingInboxItem
	for _, it := range w.inbox(w.alice.user) {
		if it.UID == "uid-6" {
			tentative = &it
		}
	}
	if tentative == nil || tentative.Method != "REPLY" || !strings.Contains(string(tentative.Skeleton), "PARTSTAT=TENTATIVE:mailto:bob@example.com") ||
		strings.Contains(string(tentative.Skeleton), "COMMENT") ||
		// the answer is charged to bob, so it repeats nothing the inviter can pad
		strings.Contains(string(tentative.Skeleton), "EXDATE") || strings.Contains(string(tentative.Skeleton), "X-KY-ROOM") ||
		!strings.Contains(string(tentative.Skeleton), "DTSTART:20261214T090000Z") {
		t.Fatalf("auto-tentative: %+v", tentative)
	}
	noMarkerIn(t, "the auto-tentative", tentative.Skeleton)
}

// P5: folding an unanswered invitation leaves the sender charged and the recipient's usage
// unchanged, including when the recipient's quota is full; only the recipient's own fold files
// it, only into a calendar they own, with the item's UID; the charge moves only with the
// recipient's own answer.
func TestE2EEFoldKeepsTheSenderCharged(t *testing.T) {
	w := newP5World(t, func(c *config.Config) { c.Calendar.MaxBytesPerUser = 8000 })
	if r := w.queue(w.alice, w.envelope(w.alice, "bob@example.com", w.bob, "REQUEST", "uid-7", 0, p5MessageID(t), nil)); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	if r := w.queue(w.bob, w.envelope(w.bob, "alice@example.com", w.alice, "REQUEST", "uid-7", 0, p5MessageID(t), nil)); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	item, aliceItem := w.inbox(w.bob.user)[0], w.inbox(w.alice.user)[0]
	bobCal := api.CalendarIDForTest("cal-bob-p5")
	dir := w.bob.fetchDir(w.alice, w.bob)
	w.bob.pinContacts(dir, w.alice)
	w.bob.createPersonalCalendar(bobCal, dir)
	put := func(name, skel, fold, etag string, notTold ...map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		part := contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client",
			Sealed: bytes.Repeat([]byte{0x5a}, 200)}
		path := "/api/e2ee/v1/calendars/" + bobCal + "/objects/" + name
		body := map[string]any{"skeleton": skel, "sealed": e2eeMustKCP2(t, part)}
		if !strings.Contains(skel, "ATTENDEE") {
			return e2eeReq(t, w.srv, w.bob.sess, "PUT", path, body, w.bob.proof("PUT", path))
		}
		body["fold_inbox_id"], body["not_told"] = fold, notTold
		return w.bob.putGuests(path, etag, body)
	}
	folded := strings.Replace(p5Skeleton("REQUEST", "uid-7", 0, "20261209T090000Z", "bob@example.com", "carol@example.com"), "METHOD:REQUEST\r\n", "", 1)
	if r := put("uid-8.ics", strings.Replace(folded, "UID:uid-7", "UID:uid-8", 1), item.ID, ""); r.Code != http.StatusPreconditionFailed {
		t.Fatalf("a fold into another UID: %d %s", r.Code, r.Body.String())
	}
	if r := put("uid-7.ics", folded, aliceItem.ID, ""); r.Code != http.StatusPreconditionFailed {
		t.Fatalf("bob filed alice's inbox item: %d %s", r.Code, r.Body.String())
	}
	// Bob's own events fill his quota.
	quota := 0
	for i := 0; i < 200 && quota == 0; i++ {
		if r := put(fmt.Sprintf("filler-%d.ics", i), e2eeV2Skel(fmt.Sprintf("filler-%d", i)), "", ""); r.Code != http.StatusCreated {
			quota = r.Code
		}
	}
	if quota != http.StatusInsufficientStorage {
		t.Fatalf("filling bob's quota: %d", quota)
	}
	if r := put("uid-7.ics", folded, item.ID, ""); r.Code != http.StatusCreated {
		t.Fatalf("bob folds with his quota full: %d %s", r.Code, r.Body.String())
	}
	o, err := w.st.Calendars().GetObject(w.ctx, bobCal, "uid-7.ics")
	if err != nil || o.InvitationSender != w.alice.user.ID || o.InvitationRecipient != w.bob.user.ID {
		t.Fatalf("folded copy: %+v, %v", o, err)
	}
	if n := len(w.inbox(w.bob.user)); n != 0 {
		t.Fatalf("inbox after the fold: %d", n)
	}
	// Bob's own answer moves the copy to him: with his quota full, it is refused.
	answered := strings.Replace(folded, "PARTSTAT=NEEDS-ACTION:mailto:bob@example.com", "PARTSTAT=ACCEPTED:mailto:bob@example.com", 1)
	if r := put("uid-7.ics", answered, "", o.ETag, map[string]any{"recipient": "mailto:alice@example.com", "message_id": p5MessageID(t)}); r.Code != http.StatusInsufficientStorage {
		t.Fatalf("bob's answer over quota: %d %s", r.Code, r.Body.String())
	}
}

// KyPost's 4a: a KyCalendar without hosted E2EE answers 404 e2ee_off, the one answer that lets
// KyPost forward the mail in plaintext as before (a bare 404 stops counting once 4a answered 200).
func TestKyPostInboxKeyWithE2EEOff(t *testing.T) {
	srv, _, _ := kypostCardWorld(t)
	r := signedPost(t, srv, "/api/kypost/inbox-key", kypost.EventInboxKey, "inbox-key-off",
		map[string]any{"sub": "sub-bob", "issuer": "https://id.example"})
	if r.Code != http.StatusNotFound || !strings.Contains(r.Body.String(), `"code":"e2ee_off"`) {
		t.Fatalf("inbox key with E2EE off: %d %s", r.Code, r.Body.String())
	}
}

// EE8, free/busy: a copy is bound to its organizer. Once bob has filed alice's invitation, a
// newer CANCEL or REQUEST for the same UID from anyone else (another member, or mail from
// outside) leaves his busy time as alice set it; alice's own CANCEL frees it.
func TestE2EEFreeBusyKeepsACopysOrganizer(t *testing.T) {
	w := newP5World(t)
	if r := w.queue(w.alice, w.envelope(w.alice, "bob@example.com", w.bob, "REQUEST", "uid-fb", 0, p5MessageID(t), nil)); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	item := w.inbox(w.bob.user)[0]
	bobCal := api.CalendarIDForTest("cal-bob-fb")
	dir := w.bob.fetchDir(w.alice, w.bob)
	w.bob.pinContacts(dir, w.alice)
	w.bob.createPersonalCalendar(bobCal, dir)
	part := contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("ct")}
	folded := strings.Replace(p5Skeleton("REQUEST", "uid-fb", 0, "20261209T090000Z", "bob@example.com"), "METHOD:REQUEST\r\n", "", 1)
	path := "/api/e2ee/v1/calendars/" + bobCal + "/objects/uid-fb.ics"
	if r := w.bob.putGuests(path, "", map[string]any{"skeleton": folded, "sealed": e2eeMustKCP2(t, part), "fold_inbox_id": item.ID}); r.Code != http.StatusCreated {
		t.Fatalf("fold: %d %s", r.Code, r.Body.String())
	}
	start, end := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	busyAt := func(want ...int) {
		t.Helper()
		busy, err := scheduling.PersonalBusy(w.ctx, w.st, w.bob.user, true, start, end, scheduling.NewFreeBusyBudget(1))
		if err != nil || len(busy) != len(want) {
			t.Fatalf("bob's free/busy: %+v, %v, want hours %v", busy, err, want)
		}
		for i, h := range want {
			if !busy[i].Start.Equal(time.Date(2026, 12, 14, h, 0, 0, 0, time.UTC)) {
				t.Fatalf("bob's free/busy: %+v, want hours %v", busy, want)
			}
		}
	}
	busyAt(9)
	// Mail from outside: a newer CANCEL, and a newer REQUEST at other times, both for uid-fb.
	forged := func(method string, seq int, start string) {
		t.Helper()
		sk := strings.Replace(p5Skeleton(method, "uid-fb", seq, "20261209T100000Z", "bob@example.com"),
			"ORGANIZER:mailto:alice@example.com", "ORGANIZER:mailto:mallory@outside.example", 1)
		sk = strings.Replace(sk, "DTSTART:20261214T090000Z\r\nDTEND:20261214T100000Z", "DTSTART:"+start+"\r\nDTEND:20261214T230000Z", 1)
		it := &store.SchedulingInboxItem{ID: "inb-" + method, UserID: w.bob.user.ID, Method: method, UID: "uid-fb",
			MessageID: "kycal-mail-" + method, Skeleton: []byte(sk), Provenance: "mail", MailFrom: "mallory@outside.example",
			InboxKeyVersion: w.bob.dev.InboxVer, InboxKeyHash: "h", Proof: "sender", Sealed: []byte("sealed")}
		if err := w.st.E2EE().PutSchedulingInbox(w.ctx, p5Org, it); err != nil {
			t.Fatal(err)
		}
	}
	forged("CANCEL", 5, "20261214T090000Z")
	busyAt(9)
	forged("REQUEST", 6, "20261214T200000Z")
	busyAt(9)
	// A colleague's envelope naming another organizer for the same UID counts for nothing either.
	other := strings.Replace(p5Skeleton("REQUEST", "uid-fb", 8, "20261209T120000Z", "bob@example.com"),
		"ORGANIZER:mailto:alice@example.com", "ORGANIZER:mailto:carol@example.com", 1)
	other = strings.Replace(other, "DTSTART:20261214T090000Z\r\nDTEND:20261214T100000Z", "DTSTART:20261214T200000Z\r\nDTEND:20261214T230000Z", 1)
	if err := w.st.E2EE().PutSchedulingInbox(w.ctx, p5Org, &store.SchedulingInboxItem{ID: "inb-other", UserID: w.bob.user.ID,
		SenderID: w.alice.user.ID, Method: "REQUEST", UID: "uid-fb", MessageID: "kycal-other", Skeleton: []byte(other),
		EnvelopeRecord: item.EnvelopeRecord, Provenance: "client"}); err != nil {
		t.Fatal(err)
	}
	busyAt(9)
	// Mail from outside that names alice as ORGANIZER: refused at the door, and a stored row
	// whose sender isn't its ORGANIZER counts for nothing.
	aliceCancel := p5Skeleton("CANCEL", "uid-fb", 7, "20261209T110000Z", "bob@example.com")
	f := w.mailFields(w.bob, "mallory@outside.example", "CANCEL", "kypost-inbound-spoof")
	ct, err := contentkey.SealKyPostInbound(w.bob.dev.InboxKey.PublicKey(), f, []byte(aliceCancel))
	if err != nil {
		t.Fatal(err)
	}
	spoof := mailBody("bob", f, cutSkeleton(t, aliceCancel, "CANCEL"), ct)
	if r := signedPost(t, w.srv, "/api/itip/inbound", kypost.EventInbound, "kypost-inbound-spoof", spoof); r.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(r.Body.String(), "bad_itip") {
		t.Fatalf("mail naming another organizer: %d %s", r.Code, r.Body.String())
	}
	if err := w.st.E2EE().PutSchedulingInbox(w.ctx, p5Org, &store.SchedulingInboxItem{ID: "inb-spoof", UserID: w.bob.user.ID,
		Method: "CANCEL", UID: "uid-fb", MessageID: "kycal-mail-spoof", Skeleton: []byte(aliceCancel), Provenance: "mail",
		MailFrom: "mallory@outside.example", InboxKeyVersion: w.bob.dev.InboxVer, InboxKeyHash: "h", Proof: "sender", Sealed: []byte("sealed")}); err != nil {
		t.Fatal(err)
	}
	busyAt(9)
	// alice's own CANCEL frees the time.
	if r := w.queue(w.alice, w.envelope(w.alice, "bob@example.com", w.bob, "CANCEL", "uid-fb", 1, p5MessageID(t), nil)); r.Code != http.StatusAccepted {
		t.Fatalf("cancel: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	busyAt()
	// At submit, an organizer's message must name the caller as ORGANIZER.
	w.organizer = "carol@example.com"
	b := w.envelope(w.bob, "alice@example.com", w.alice, "CANCEL", "uid-x", 3, p5MessageID(t), nil)
	w.organizer = ""
	if r := w.queue(w.bob, b); r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body.String(), "bad_record") {
		t.Fatalf("a CANCEL naming another organizer: %d %s", r.Code, r.Body.String())
	}
}

// P5: a colleague's envelope that meets a full inbox waits and is retried until its expiry,
// never dropped: mail filling the inbox can't make a colleague's invitation disappear.
func TestE2EEFullInboxRetriesEnvelopes(t *testing.T) {
	w := newP5World(t)
	body := w.envelope(w.alice, "bob@example.com", w.bob, "REQUEST", "uid-full", 0, p5MessageID(t), nil)
	if r := w.queue(w.alice, body); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	rec := body["envelope_record"].([]byte)
	fill := func(id string) error {
		return w.st.E2EE().PutSchedulingInbox(w.ctx, p5Org, &store.SchedulingInboxItem{ID: id, UserID: w.bob.user.ID, SenderID: w.alice.user.ID,
			MessageID: id, Method: "REQUEST", UID: "uid-f", Skeleton: []byte(body["skeleton"].(string)), EnvelopeRecord: rec, Provenance: "client"})
	}
	if err := fill("first"); err != nil {
		t.Fatal(err)
	}
	// Copies of it up to one below the limit, in one statement: storing 2000 one by one takes
	// most of a minute under -race, and the store's own test does that.
	if _, err := w.env.db().Exec(fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
INSERT INTO scheduling_inbox (id, user_id, sender_id, method, uid, recurrence_id, message_id, skeleton, envelope_record, sealed, provenance, created_at, mail_from, inbox_key_version)
SELECT 'fill-' || i, user_id, sender_id, method, uid, recurrence_id, 'fill-' || i, skeleton, envelope_record, sealed, provenance, created_at, mail_from, inbox_key_version
FROM scheduling_inbox, n WHERE id = 'first'`, store.MaxSchedulingInbox-2)); err != nil {
		t.Fatal(err)
	}
	if err := fill("last"); err != nil {
		t.Fatalf("one below the limit: %v", err)
	}
	if err := fill("over"); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("the inbox is not full: %v", err)
	}
	w.deliver()
	if rows := w.due(); len(rows) != 1 || rows[0].MessageID != body["message_id"] {
		t.Fatalf("an envelope to a full inbox: %d pending", len(rows))
	}
}

// Free/busy: mail counts for nothing until the account's browser files it. An outside sender's REQUEST marks
// no time, and neither does the organizer's own mail move or free a meeting bob holds.
func TestE2EEFreeBusyCountsNoMail(t *testing.T) {
	w := newP5World(t, inviting)
	start, end := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	busyAt := func(want ...int) {
		t.Helper()
		busy, err := scheduling.PersonalBusy(w.ctx, w.st, w.bob.user, true, start, end, scheduling.NewFreeBusyBudget(1))
		if err != nil || len(busy) != len(want) {
			t.Fatalf("bob's free/busy: %+v, %v, want hours %v", busy, err, want)
		}
		for i, h := range want {
			if !busy[i].Start.Equal(time.Date(2026, 12, 14, h, 0, 0, 0, time.UTC)) {
				t.Fatalf("bob's free/busy: %+v, want hours %v", busy, want)
			}
		}
	}
	fromPat := func(method string, seq int, stamp, at string) string {
		sk := strings.Replace(p5Skeleton(method, "uid-pat", seq, stamp, "bob@example.com"),
			"ORGANIZER:mailto:alice@example.com", "ORGANIZER:mailto:pat@partner.example", 1)
		return strings.Replace(sk, "DTSTART:20261214T090000Z\r\nDTEND:20261214T100000Z", "DTSTART:"+at+"\r\nDTEND:20261214T230000Z", 1)
	}
	mail := func(id, method string, seq int, stamp, at string) {
		t.Helper()
		if err := w.st.E2EE().PutSchedulingInbox(w.ctx, p5Org, &store.SchedulingInboxItem{ID: id, UserID: w.bob.user.ID, Method: method,
			UID: "uid-pat", MessageID: "kycal-mail-" + id, Skeleton: []byte(fromPat(method, seq, stamp, at)), Provenance: "mail",
			MailFrom: "pat@partner.example", InboxKeyVersion: w.bob.dev.InboxVer, InboxKeyHash: "h", Proof: "sender", Sealed: []byte("sealed")}); err != nil {
			t.Fatal(err)
		}
	}
	mail("inb-new", "REQUEST", 0, "20261209T100000Z", "20261214T090000Z")
	busyAt() // nobody outside can mark bob busy by mailing him
	// bob files pat's invitation: his copy counts, and pat's later mail waits for bob's browser.
	bobCal := api.CalendarIDForTest("cal-bob-pat")
	dir := w.bob.fetchDir(w.alice, w.bob)
	w.bob.createPersonalCalendar(bobCal, dir)
	part := contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("ct")}
	held := strings.Replace(fromPat("REQUEST", 0, "20261209T090000Z", "20261214T080000Z"), "METHOD:REQUEST\r\n", "", 1)
	path := "/api/e2ee/v1/calendars/" + bobCal + "/objects/uid-pat.ics"
	if r := w.bob.putGuests(path, "", map[string]any{"skeleton": held, "sealed": e2eeMustKCP2(t, part)}); r.Code != http.StatusCreated {
		t.Fatalf("file: %d %s", r.Code, r.Body.String())
	}
	busyAt(8)
	mail("inb-move", "REQUEST", 1, "20261209T110000Z", "20261214T200000Z")
	busyAt(8)
	mail("inb-end", "CANCEL", 2, "20261209T120000Z", "20261214T080000Z")
	busyAt(8)
}

// Free/busy binds a copy to its organizer whatever the copy's time (EE8): bob holds alice's meeting
// on 20 December, outside the queried day. alice's message moving it into the day counts; one that names
// another organizer for that UID doesn't.
func TestE2EEFreeBusyBindsCopiesOutsideTheRange(t *testing.T) {
	w := newP5World(t, inviting)
	start, end := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	busyAt := func(want ...int) {
		t.Helper()
		busy, err := scheduling.PersonalBusy(w.ctx, w.st, w.bob.user, true, start, end, scheduling.NewFreeBusyBudget(1))
		if err != nil || len(busy) != len(want) {
			t.Fatalf("bob's free/busy: %+v, %v, want hours %v", busy, err, want)
		}
		for i, h := range want {
			if !busy[i].Start.Equal(time.Date(2026, 12, 14, h, 0, 0, 0, time.UTC)) {
				t.Fatalf("bob's free/busy: %+v, want hours %v", busy, want)
			}
		}
	}
	skel := func(method, organizer string, seq int, stamp, at string) string {
		sk := strings.Replace(p5Skeleton(method, "uid-far", seq, stamp, "bob@example.com"),
			"ORGANIZER:mailto:alice@example.com", "ORGANIZER:mailto:"+organizer, 1)
		return strings.Replace(sk, "DTSTART:20261214T090000Z\r\nDTEND:20261214T100000Z", "DTSTART:"+at+"\r\nDTEND:"+at[:9]+"230000Z", 1)
	}
	bobCal := api.CalendarIDForTest("cal-bob-far")
	dir := w.bob.fetchDir(w.alice, w.bob)
	w.bob.createPersonalCalendar(bobCal, dir)
	part := contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("ct")}
	held := strings.Replace(skel("REQUEST", "alice@example.com", 0, "20261209T090000Z", "20261220T080000Z"), "METHOD:REQUEST\r\n", "", 1)
	path := "/api/e2ee/v1/calendars/" + bobCal + "/objects/uid-far.ics"
	if r := w.bob.putGuests(path, "", map[string]any{"skeleton": held, "sealed": e2eeMustKCP2(t, part)}); r.Code != http.StatusCreated {
		t.Fatalf("file: %d %s", r.Code, r.Body.String())
	}
	busyAt()
	// A colleague's envelope naming another organizer for bob's UID counts for nothing.
	if r := w.queue(w.alice, w.envelope(w.alice, "bob@example.com", w.bob, "CANCEL", "uid-rec", 1, p5MessageID(t), nil)); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	item := w.inbox(w.bob.user)[0] // a real record; a CANCEL for an unknown UID adds nothing
	if err := w.st.E2EE().PutSchedulingInbox(w.ctx, p5Org, &store.SchedulingInboxItem{ID: "inb-far-other", UserID: w.bob.user.ID,
		SenderID: w.alice.user.ID, Method: "REQUEST", UID: "uid-far", MessageID: "kycal-far-other",
		Skeleton:       []byte(skel("REQUEST", "carol@example.com", 3, "20261209T100000Z", "20261214T100000Z")),
		EnvelopeRecord: item.EnvelopeRecord, Provenance: "client"}); err != nil {
		t.Fatal(err)
	}
	busyAt()
	// alice's message moves the meeting into the day.
	if err := w.st.E2EE().PutSchedulingInbox(w.ctx, p5Org, &store.SchedulingInboxItem{ID: "inb-far-move", UserID: w.bob.user.ID,
		Method: "REQUEST", UID: "uid-far", MessageID: "kycal-far-move", Provenance: "client", SenderID: w.alice.user.ID,
		Skeleton:       []byte(skel("REQUEST", "alice@example.com", 1, "20261209T110000Z", "20261214T200000Z")),
		EnvelopeRecord: item.EnvelopeRecord}); err != nil {
		t.Fatal(err)
	}
	busyAt(20)
	// A message older than the copy bob holds is already in it: her stale message for another
	// meeting, now on 20 December, counts for nothing.
	held2 := strings.ReplaceAll(strings.Replace(skel("REQUEST", "alice@example.com", 2, "20261209T120000Z", "20261220T080000Z"),
		"METHOD:REQUEST\r\n", "", 1), "uid-far", "uid-far2")
	path2 := "/api/e2ee/v1/calendars/" + bobCal + "/objects/uid-far2.ics"
	if r := w.bob.putGuests(path2, "", map[string]any{"skeleton": held2, "sealed": e2eeMustKCP2(t, part)}); r.Code != http.StatusCreated {
		t.Fatalf("file: %d %s", r.Code, r.Body.String())
	}
	if err := w.st.E2EE().PutSchedulingInbox(w.ctx, p5Org, &store.SchedulingInboxItem{ID: "inb-far2-stale", UserID: w.bob.user.ID,
		Method: "REQUEST", UID: "uid-far2", MessageID: "kycal-far2-stale", Provenance: "client", SenderID: w.alice.user.ID,
		Skeleton:       []byte(strings.ReplaceAll(skel("REQUEST", "alice@example.com", 1, "20261209T110000Z", "20261214T200000Z"), "uid-far", "uid-far2")),
		EnvelopeRecord: item.EnvelopeRecord}); err != nil {
		t.Fatal(err)
	}
	busyAt(20)
}
