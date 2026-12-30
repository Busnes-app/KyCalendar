package api_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/kypost"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// Guests outside Krotri, the server's half (KyPost's docs/calendar-sealed-send-v2.md).

func outside(c *config.Config) { c.Tenancy.Invitations = config.InvitationsOutside }

// mail is alice's client's message to somebody outside, sealed to KyPost: the server can't tell to what.
func (w *guestWorld) mail(addr, method string) map[string]any {
	return map[string]any{"recipient": "mailto:" + addr, "method": method, "uid": w.uid, "message_id": p5MessageID(w.t), "sealed": []byte("sealed to KyPost"),
		"kypost": map[string]any{"cell": "us-east-1", "key_version": 7, "class": "outside", "expires": time.Now().Add(23 * time.Hour).Unix()}}
}

func (w *p5World) refused(name string, r *httptest.ResponseRecorder, status int, code, about string) {
	w.t.Helper()
	if r.Code != status || !strings.Contains(r.Body.String(), `"`+code+`"`) || !strings.Contains(r.Body.String(), about) {
		w.t.Errorf("%s: %d %s, want %d %s %s", name, r.Code, r.Body.String(), status, code, about)
	}
}

const pat = "pat@partner.example"

// A guest list may mix colleagues and people outside: each is told on their own way, in one write.
func TestGuestsOutsideByMail(t *testing.T) {
	w := newGuestWorld(t, outside)
	ev := w.event(0, []string{"bob@example.com", pat})
	bob := func() map[string]any { return w.message(w.alice, "bob@example.com", w.bob, "REQUEST", ev, 0) }
	put := func(msgs ...map[string]any) *httptest.ResponseRecorder {
		return w.alice.putGuests(w.path(), "", w.save(ev, msgs))
	}

	w.refused("somebody outside forgotten", put(bob()), 422, "guest_missing", pat)
	w.refused("mail to a colleague", put(w.mail("bob@example.com", "REQUEST"), w.mail(pat, "REQUEST")), 422, "guest_inside", "bob@example.com")
	w.refused("an envelope to somebody outside", put(bob(), w.message(w.alice, pat, nil, "REQUEST", ev, 0)), 422, "unknown_recipient", pat)
	w.refused("a cancellation for somebody invited", put(bob(), w.mail(pat, "CANCEL")), 422, "bad_message", pat)
	for name, change := range map[string]func(m map[string]any){
		"another class":     func(m map[string]any) { m["kypost"].(map[string]any)["class"] = "krotri" },
		"no class":          func(m map[string]any) { delete(m["kypost"].(map[string]any), "class") },
		"an expiry gone by": func(m map[string]any) { m["kypost"].(map[string]any)["expires"] = time.Now().Add(-time.Minute).Unix() },
		"an expiry too far": func(m map[string]any) {
			m["kypost"].(map[string]any)["expires"] = time.Now().Add(25 * time.Hour).Unix()
		},
		"something readable":  func(m map[string]any) { m["skeleton"] = ev },
		"more than one event": func(m map[string]any) { m["recurrence_id"] = "20261214T090000Z" },
		"too much text":       func(m map[string]any) { m["sealed"] = bytes.Repeat([]byte("x"), contentkey.MaxKyPostSealed+1) },
	} {
		m := w.mail(pat, "REQUEST")
		change(m)
		if r := put(bob(), m); r.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s", name, r.Code, r.Body.String())
		}
	}
	if w.stored() != nil || len(w.due()) != 0 {
		t.Fatal("a refused change left something behind")
	}

	toBob, toPat := bob(), w.mail(pat, "REQUEST")
	etag := w.ok(put(toBob, toPat))
	w.deliver()
	if len(w.kp.sealed) != 1 || w.kp.sealed[0].Recipient != pat || w.kp.sealed[0].Class != "outside" || w.kp.sealed[0].Version != 2 || len(w.inbox(w.bob.user)) != 1 {
		t.Fatalf("KyPost got %+v, bob %d", w.kp.sealed, len(w.inbox(w.bob.user)))
	}
	if got := w.states(w.alice, toBob["message_id"], toPat["message_id"]); got[toPat["message_id"].(string)] != "delivered" || got[toBob["message_id"].(string)] != "delivered" {
		t.Fatalf("states %v", got)
	}

	// With invitations only inside again, nobody outside gets one, of before or new; a cancellation goes out.
	w.env.cfg.Tenancy.Invitations = config.InvitationsPlan
	ev = w.event(1, []string{"bob@example.com", pat, "eve@else.example"}, "T090000Z\r\nDTEND=>T093000Z\r\nDTEND")
	w.refused("a new guest outside", w.alice.putGuests(w.path(), etag, w.save(ev, []map[string]any{bob(), w.mail(pat, "REQUEST"), w.mail("eve@else.example", "REQUEST")})), 422, "guest_outside", "eve@else.example")
	ev = w.event(1, []string{"bob@example.com", pat}, "T090000Z\r\nDTEND=>T093000Z\r\nDTEND")
	change := w.message(w.alice, "bob@example.com", w.bob, "REQUEST", ev, 1)
	w.refused("a guest outside of before", w.alice.putGuests(w.path(), etag, w.save(ev, []map[string]any{change, w.mail(pat, "REQUEST")})), 422, "guest_outside", pat)
	w.env.cfg.Tenancy.Invitations = config.InvitationsOff
	ev = w.event(1, []string{"bob@example.com"})
	calledOff := func(more ...map[string]any) *httptest.ResponseRecorder {
		return w.alice.putGuests(w.path(), etag, w.save(ev, append(more, w.mail(pat, "CANCEL")), w.notTold("bob@example.com")))
	}
	for _, setting := range []string{config.InvitationsPlan, config.InvitationsOff} {
		w.env.cfg.Tenancy.Invitations = setting
		w.refused(setting+": a cancellation for a stranger", calledOff(w.mail("eve@else.example", "CANCEL")), 422, "guest_outside", "eve@else.example")
	}
	etag = w.ok(calledOff())
	w.deliver()
	if len(w.kp.sealed) != 2 || w.kp.sealed[1].Method != "CANCEL" {
		t.Fatalf("KyPost got %+v", w.kp.sealed)
	}

	// Once removed, a guest gets the cancellation again only while anybody may get mail.
	again := func() *httptest.ResponseRecorder {
		return w.alice.putGuests(w.path(), etag, w.unchanged(ev, []map[string]any{w.mail(pat, "CANCEL")}))
	}
	w.refused("sent again with invitations off", again(), 422, "guest_outside", pat)
	w.env.cfg.Tenancy.Invitations = config.InvitationsOutside
	w.ok(again())
	w.deliver()
	if len(w.kp.sealed) != 3 {
		t.Fatalf("KyPost got %+v", w.kp.sealed)
	}
}

// The page sends a save whose answer was lost again, as it was. That may be after its mail's time: the
// save is answered as before, and only one that isn't stored is refused for it.
func TestASaveComesAgainAfterItsMailsTime(t *testing.T) {
	w := newGuestWorld(t, outside)
	soon := func() (map[string]any, time.Time) {
		m := w.mail(pat, "REQUEST")
		at := time.Now().Truncate(time.Second).Add(3 * time.Second)
		m["kypost"].(map[string]any)["expires"] = at.Unix()
		return m, at
	}
	m, at := soon()
	queued := func() (n int) {
		t.Helper()
		if err := w.db().QueryRow(`SELECT COUNT(*) FROM scheduling_outbox`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	body := w.save(w.event(0, []string{pat}), []map[string]any{m})
	etag := w.ok(w.alice.putGuests(w.path(), "", body))
	next, _ := soon()
	change := w.save(w.event(1, []string{pat}, "T090000Z\r\nDTEND=>T093000Z\r\nDTEND"), []map[string]any{next})
	time.Sleep(time.Until(at.Add(1100 * time.Millisecond)))
	if again := w.ok(w.alice.putGuests(w.path(), "", body)); again != etag || queued() != 1 {
		t.Fatalf("again: %s with %d messages, want %s and 1", again, queued(), etag)
	}
	w.refused("a change that isn't stored", w.alice.putGuests(w.path(), etag, change), 422, "bad_kypost", "")
	if w.stored().ETag != etag || queued() != 1 {
		t.Fatal("a refused change left something behind")
	}
}

// A new event has nobody to call off, by mail or inside.
func TestNewEventCancelsNobody(t *testing.T) {
	for _, setting := range []string{config.InvitationsOutside, config.InvitationsPlan, config.InvitationsOff} {
		w := newGuestWorld(t, func(c *config.Config) { c.Tenancy.Invitations = setting })
		ev := w.event(0, []string{"bob@example.com"})
		w.refused(setting+": by mail", w.alice.putGuests(w.path(), "", w.save(ev, []map[string]any{w.mail(pat, "CANCEL")}, w.notTold("bob@example.com"))), 422, "bad_message", pat)
		w.refused(setting+": inside", w.alice.putGuests(w.path(), "", w.save(ev, []map[string]any{w.message(w.alice, "dave@example.com", w.dave, "CANCEL", ev, 0)}, w.notTold("bob@example.com"))), 422, "bad_message", "dave@example.com")
		if w.stored() != nil || len(w.pending()) != 0 {
			t.Fatal("a refused event left something behind")
		}
	}
}

// A mailed answer replaces the one about the same event, or the same date of it, that still waits.
func TestNewerMailedAnswerReplacesAWaitingOne(t *testing.T) {
	w := newP5World(t)
	w.kp.answer(http.StatusServiceUnavailable, "unavailable")
	send := func(rid string) string {
		t.Helper()
		b := kypostBody(pat, p5MessageID(t), time.Now().Add(23*time.Hour))
		if rid != "" {
			b["recurrence_id"] = rid
		}
		if r := w.submit(w.alice, b); r.Code != http.StatusAccepted {
			t.Fatalf("submit: %d %s", r.Code, r.Body.String())
		}
		return b["message_id"].(string)
	}
	waiting := func(want ...string) {
		t.Helper()
		var got []string
		for _, m := range w.pending() {
			got = append(got, m.MessageID)
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("waiting %v, want %v", got, want)
		}
	}
	send("")
	date := send("20261214T090000Z")
	series := send("")
	waiting(date, series)
	waiting(series, send("20261214T090000Z"))
	for name, uid := range map[string]string{"no UID": "", "a blank UID": " ", "a line in the UID": "uid\nx", "a UID too long": strings.Repeat("u", 1025)} {
		b := kypostBody(pat, p5MessageID(t), time.Now().Add(time.Hour))
		b["uid"] = uid
		w.refused(name, w.submit(w.alice, b), 422, "bad_kypost", "")
	}
}

// Mail outlives a KyPost link that is gone for a while.
func TestMailWaitsForTheLink(t *testing.T) {
	w := newP5World(t)
	relink := api.UnlinkKyPostForTest(w.srv)
	if r := w.submit(w.alice, kypostBody(pat, p5MessageID(t), time.Now().Add(23*time.Hour))); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	rows := w.pending()
	if len(rows) != 1 || string(rows[0].Sealed) != "sealed to KyPost" {
		t.Fatalf("without a link: %+v", rows)
	}
	relink()
	if err := w.st.Calendars().FinishOutbox(w.ctx, rows[0].ID, "pending", time.Now().Add(-time.Second), ""); err != nil {
		t.Fatal(err)
	}
	w.deliver()
	if len(w.pending()) != 0 || len(w.kp.sealed) != 1 {
		t.Fatalf("linked again: KyPost got %d", len(w.kp.sealed))
	}
}

// KyPost orders mail by when it arrives, so an older one that is still waiting here never goes out after a newer.
func TestNewerMailReplacesAWaitingOne(t *testing.T) {
	w := newGuestWorld(t, outside)
	const eve = "eve@else.example"
	guests := []string{pat, eve}
	w.kp.answer(http.StatusServiceUnavailable, "unavailable")
	first, toEve := w.mail(pat, "REQUEST"), w.mail(eve, "REQUEST")
	etag := w.ok(w.alice.putGuests(w.path(), "", w.save(w.event(0, guests), []map[string]any{first, toEve})))
	w.deliver()
	expires := time.Now().Add(time.Hour)
	id := p5MessageID(t)
	other := &store.OutboxMessage{ID: "other", DedupeKey: store.OutboxKey(w.alice.user.ID, id), SenderID: w.alice.user.ID, Method: "REQUEST", Recipient: "mailto:" + pat, Kind: store.OutboxKyPost,
		MessageID: id, Class: "outside", Cell: "us-east-1", KeyVersion: 7, EventUID: "another-event", Body: []byte{}, Sealed: []byte("ct"), ExpiresAt: &expires}
	if err := w.st.E2EE().SubmitSealedOutbox(w.ctx, p5Org, other, store.OwnerLimits{}); err != nil {
		t.Fatal(err)
	}
	second := w.mail(pat, "REQUEST")
	w.ok(w.alice.putGuests(w.path(), etag, w.save(w.event(1, guests), []map[string]any{second}, w.notTold(eve))))
	got := w.states(w.alice, first["message_id"], toEve["message_id"], second["message_id"], other.MessageID)
	if got[first["message_id"].(string)] != "failed superseded" || !strings.HasPrefix(got[toEve["message_id"].(string)], "pending") ||
		got[second["message_id"].(string)] != "pending" || !strings.HasPrefix(got[other.MessageID], "pending") {
		t.Fatalf("states %v", got)
	}
	w.kp.answer(0, "")
	w.kp.sealed = nil
	if _, err := w.db().Exec(`UPDATE scheduling_outbox SET next_attempt_at = created_at`); err != nil {
		t.Fatal(err)
	}
	w.deliver()
	for _, m := range w.kp.sealed {
		if m.MessageID == first["message_id"] {
			t.Fatal("the older mail went out after the newer")
		}
	}
	if len(w.kp.sealed) != 3 {
		t.Fatalf("KyPost got %d", len(w.kp.sealed))
	}
}

// A member answers an invitation from outside in their own copy, and the answer goes by mail.
func TestGuestsAnswerToAnOrganizerOutside(t *testing.T) {
	w := newGuestWorld(t, outside)
	from := "ORGANIZER:mailto:alice@example.com=>ORGANIZER:mailto:" + pat
	if err := w.st.E2EE().PutSchedulingInbox(w.ctx, p5Org, &store.SchedulingInboxItem{ID: "inb-pat", UserID: w.alice.user.ID, Method: "REQUEST", UID: w.uid,
		MessageID: "kypost-inbound-1", Skeleton: []byte(strings.Replace(w.event(0, []string{"alice@example.com"}, from), "BEGIN:VEVENT", "METHOD:REQUEST\r\nBEGIN:VEVENT", 1)),
		Provenance: "mail", MailFrom: pat, InboxKeyVersion: 1, InboxKeyHash: "h", Proof: "sender", Sealed: []byte("ct")}); err != nil {
		t.Fatal(err)
	}
	ev := w.event(0, []string{"alice@example.com"}, from, "NEEDS-ACTION=>ACCEPTED")
	file := func(msgs ...map[string]any) *httptest.ResponseRecorder {
		body := w.save(ev, msgs)
		body["fold_inbox_id"] = "inb-pat"
		return w.alice.putGuests(w.path(), "", body)
	}
	w.refused("an answer nobody is told", file(), 422, "guest_missing", pat)
	w.refused("an invitation instead", file(w.mail(pat, "REQUEST")), 403, "not_organizer", pat)
	w.refused("an answer to somebody else", file(w.mail("eve@else.example", "REPLY")), 403, "not_organizer", "eve@else.example")
	w.ok(file(w.mail(pat, "REPLY")))
	w.deliver()
	if len(w.kp.sealed) != 1 || w.kp.sealed[0].Method != "REPLY" || len(w.inbox(w.alice.user)) != 0 {
		t.Fatalf("KyPost got %+v", w.kp.sealed)
	}
}

// What KyPost queues is KyPost's: its content is gone here, and its end is asked for and kept.
func TestMailStatesFollowKyPost(t *testing.T) {
	w := newGuestWorld(t, outside)
	var guests []string
	var msgs []map[string]any
	for i := range 6 {
		guests = append(guests, fmt.Sprintf("g%d@partner.example", i))
		msgs = append(msgs, w.mail(guests[i], "REQUEST"))
	}
	w.kp.outcome = kypost.OutcomeQueued
	w.ok(w.alice.putGuests(w.path(), "", w.save(w.event(0, guests), msgs)))
	w.deliver()
	want := map[string]string{}
	var ids []any
	for _, m := range msgs {
		ids = append(ids, m["message_id"])
		want[m["message_id"].(string)] = "with_mail"
	}
	check := func(when string) {
		t.Helper()
		if got := w.states(w.alice, ids...); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("%s: %v, want %v", when, got, want)
		}
	}
	check("queued")
	var kept int
	if err := w.db().QueryRow(`SELECT COUNT(*) FROM scheduling_outbox WHERE sealed IS NOT NULL OR LENGTH(body) > 0`).Scan(&kept); err != nil || kept != 0 {
		t.Fatalf("%d payloads kept, %v", kept, err)
	}
	ask := func(due bool) {
		t.Helper()
		if due {
			rows, err := w.st.Calendars().MailOutbox(w.ctx, time.Now().Add(6*time.Minute), 100)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range rows {
				if err := w.st.Calendars().FinishOutbox(w.ctx, m.ID, store.OutboxWithMail, time.Now().Add(-time.Second), ""); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := w.srv.AskMail(w.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if ask(false); len(w.kp.asked) != 0 {
		t.Fatal("asked before five minutes were over")
	}
	w.kp.answer(http.StatusServiceUnavailable, "unavailable")
	ask(true)
	check("KyPost can't tell")
	w.kp.answer(0, "")
	id := func(i int) string { return ids[i].(string) }
	w.kp.states = map[string]kypost.State{id(0): {State: "waiting"}, id(1): {State: "handed_over"}, id(2): {State: "failed", Code: "suppressed"},
		id(3): {State: "expired"}, id(4): {State: "something_new"}} // 5 is unknown to KyPost
	ask(true)
	want[id(1)], want[id(2)], want[id(3)], want[id(5)] = "delivered", "failed kypost_suppressed", "expired", "failed kypost_uncertain"
	check("the ends")
	if len(w.kp.asked) != 1 || len(w.kp.asked[0].MessageIDs) != 6 || w.kp.asked[0].Sub != "sub-alice" || w.kp.asked[0].OrgID != "org-a" {
		t.Fatalf("asked %+v", w.kp.asked)
	}
	// Only the open ones are asked about again.
	if ask(true); len(w.kp.asked[1].MessageIDs) != 2 {
		t.Fatalf("asked %+v", w.kp.asked[1])
	}
	check("nothing new")
}

// The page asks through this server who is outside, and how many calendar mails KyPost couldn't hand over.
func TestMailQuestionsOfThePage(t *testing.T) {
	w := newP5World(t, outside)
	ask := func(body any) *httptest.ResponseRecorder {
		return e2eeReq(t, w.srv, w.alice.sess, "POST", "/api/e2ee/v1/mail/recipients", body, nil)
	}
	w.kp.class, w.kp.missed = map[string]string{"cleo@other.example": "krotri"}, 3
	r := ask(map[string]any{"recipients": []string{"Pat@Partner.example", "cleo@other.example"}})
	if want := `{"recipients":[{"address":"pat@partner.example","class":"outside"},{"address":"cleo@other.example","class":"krotri"}],"left":18}`; r.Code != http.StatusOK || strings.TrimSpace(r.Body.String()) != want {
		t.Fatalf("recipients: %d %s", r.Code, r.Body.String())
	}
	w.refused("nobody", ask(map[string]any{"recipients": []string{}}), 400, "bad_body", "")
	w.refused("no address", ask(map[string]any{"recipients": []string{"Pat"}}), 400, "bad_body", "")
	many := make([]string, 26)
	for i := range many {
		many[i] = fmt.Sprintf("g%d@x.example", i)
	}
	w.refused("too many", ask(map[string]any{"recipients": many}), 400, "bad_body", "")
	missed := func() *httptest.ResponseRecorder {
		return e2eeReq(t, w.srv, w.alice.sess, "GET", "/api/e2ee/v1/mail/missed", nil, nil)
	}
	if r := missed(); r.Code != http.StatusOK || strings.TrimSpace(r.Body.String()) != `{"missed":3}` {
		t.Fatalf("missed: %d %s", r.Code, r.Body.String())
	}
	one := map[string]any{"recipients": []string{pat}}
	for _, a := range []struct {
		status int
		code   string
		want   int
		as     string
	}{{403, "external_send_blocked", 403, "external_send_blocked"}, {409, "sending_off", 409, "sending_off"}, {404, "kycalendar_off", 404, "mail_off"}, {404, "no_user", 404, "mail_off"},
		{429, "key_lookup_limit", 429, "key_lookup_limit"}, {503, "directory_unavailable", 503, "unavailable"}} {
		w.kp.answer(a.status, a.code)
		w.refused(a.code, ask(one), a.want, a.as, "")
	}
	w.kp.answer(0, "")
	settings := func() string {
		return e2eeReq(t, w.srv, w.alice.sess, "GET", "/api/settings", nil, nil).Body.String()
	}
	if got := settings(); !strings.Contains(got, `"invitations":true`) || !strings.Contains(got, `"invitations_outside":true`) || !strings.Contains(got, `"mail_cell":"us-east-1"`) {
		t.Fatalf("settings: %s", got)
	}
	w.env.cfg.Tenancy.Invitations = config.InvitationsPlan
	if got := settings(); !strings.Contains(got, `"invitations":true`) || strings.Contains(got, "invitations_outside") {
		t.Fatalf("settings: %s", got)
	}
	w.refused("only inside", ask(one), 403, "invitations_unavailable", "")
	w.refused("only inside", missed(), 403, "invitations_unavailable", "")
	w.env.cfg.Tenancy.Invitations = config.InvitationsOutside
	last := ask(one)
	for i := 0; i < 60 && last.Code == http.StatusOK; i++ {
		last = ask(one)
	}
	w.refused("a page in a loop", last, 429, "rate_limited", "")
}

// Mail for an organization that is suspended waits at KyPost, and the same event handed over again is
// filed once, also after the replay guard saw it.
func TestMailInboundWaitsAndIsFiledOnce(t *testing.T) {
	w := newP5World(t)
	object := strings.ReplaceAll(p5Skeleton("REPLY", "uid-lunch", 0, "20261209T090000Z", pat), "\r\nX-KY-ROOM:room-1", "")
	f := w.mailFields(w.alice, pat, "REPLY", "kypost-inbound-000102030405060708090a0b0c0d0e0f")
	ct, err := contentkey.SealKyPostInbound(w.alice.dev.InboxKey.PublicKey(), f, []byte(object))
	if err != nil {
		t.Fatal(err)
	}
	post := func(change func(m map[string]any)) *httptest.ResponseRecorder {
		body := mailBody("alice", f, cutSkeleton(t, object, "REPLY"), ct)
		if change != nil {
			change(body)
		}
		return signedPost(t, w.srv, "/api/itip/inbound", kypost.EventInbound, f.EventID, body)
	}
	status := func(st string, rev int64) {
		t.Helper()
		if err := w.st.ApplyOrgs(w.ctx, "org-staff", []store.MirroredOrg{{ID: "org-a", Status: st, Revision: rev, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"}}, rev); err != nil {
			t.Fatal(err)
		}
	}
	status("suspended", 2)
	w.refused("a suspended organization", post(nil), 403, "org_not_active", "")
	askKey := func() *httptest.ResponseRecorder {
		return signedPost(t, w.srv, "/api/kypost/inbox-key", kypost.EventInboxKey, "kypost-inbox-key-1", map[string]any{"sub": "sub-alice", "issuer": "https://id.example", "org_id": "org-a"})
	}
	w.refused("a suspended organization's inbox key", askKey(), 403, "org_not_active", "")
	status("active", 3)
	if r := askKey(); r.Code != http.StatusOK {
		t.Fatalf("the same question again: %d %s", r.Code, r.Body.String())
	}
	w.refused("another key", post(func(m map[string]any) { m["inbox_key_hash"] = strings.Repeat("0", 64) }), 409, "stale_key", "")
	w.refused("a skeleton that says who answered", post(func(m map[string]any) {
		m["skeleton"] = strings.Replace(m["skeleton"].(string), "BEGIN:VEVENT\r\n", "BEGIN:VEVENT\r\nATTENDEE:mailto:"+pat+"\r\n", 1)
	}), 422, "bad_itip", "")
	w.refused("another organizer's answer", post(func(m map[string]any) {
		m["skeleton"] = strings.Replace(m["skeleton"].(string), "alice@example.com", "bob@example.com", 1)
	}), 422, "bad_itip", "")
	for range 2 {
		if r := post(nil); r.Code != http.StatusOK {
			t.Fatalf("filed: %d %s", r.Code, r.Body.String())
		}
	}
	items := w.inbox(w.alice.user)
	if len(items) != 1 || items[0].Proof != "sender" || items[0].InboxKeyHash != f.InboxKeyHash || items[0].UID != "uid-lunch" || strings.Contains(string(items[0].Skeleton), pat) {
		t.Fatalf("alice's inbox: %+v", items)
	}
	if err := w.st.Calendars().PruneInboxMail(w.ctx, time.Now().Add(time.Hour)); err != nil || len(w.inbox(w.alice.user)) != 0 {
		t.Fatalf("old mail is kept: %v", err)
	}
}
