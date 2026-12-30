package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/booking"
	"github.com/Busnes-app/kycalendar/internal/clientbooking"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/kypost"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// p6Booking is a hosted world with booking pages on: KyPost paired (sends recorded), alice's
// sealed calendar behind a booking type, and every request a visitor makes recorded.
type p6Booking struct {
	*p6World
	fake    *fakeKyPost
	kypost  *contentkey.KeyPair
	calID   string
	ck1     *contentkey.CalendarKey
	slug    string
	mu      sync.Mutex
	traffic [][]byte // every request a visitor sent KyCalendar: method, URL, headers and body
}

const (
	p6Name = "MARKER-NAME-CAROL"
	p6Note = "MARKER-NOTE-about the order"
)

func newP6Booking(t *testing.T) *p6Booking {
	t.Helper()
	w := newP6WorldWith(t, func(c *config.Config) {
		c.Calendar.KyPostURL = "https://kypost.example"
		c.Calendar.KyPostSecret = kypostSecret
	})
	fake := &fakeKyPost{}
	kp := httptest.NewTLSServer(fake)
	t.Cleanup(kp.Close)
	api.SetKyPostClientForTest(w.srv, &kypost.Client{BaseURL: kp.URL, Secret: kypostSecret, HTTP: kp.Client()})
	// KyPost mails for an account that signs in through KyIdentity.
	q := `UPDATE users SET sso_provider = 'kysignon', sso_subject = 'alice-sub', sso_issuer = 'kysignon https://id.example' WHERE id = '` + w.alice.user.ID + `'`
	if _, err := w.raw().ExecContext(w.ctx, q); err != nil {
		t.Fatal(err)
	}
	if err := w.st.Settings().SetSetting(w.ctx, "booking_pages_allowed", "true"); err != nil {
		t.Fatal(err)
	}
	key, err := contentkey.NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	b := &p6Booking{p6World: w, fake: fake, kypost: key, calID: api.CalendarIDForTest("cal_p6_book")}
	b.ck1 = w.createFeedCalendar(w.alice, b.calID, "Bookings", "")
	create := sentRequest{method: "POST", path: "/api/booking-types", body: jsonOf(t, map[string]any{
		"enabled": true, "title": "Intro call", "duration_min": 60, "zone": "UTC", "notice_min": 60, "horizon_days": 3,
		"windows": []map[string]any{
			{"day": 0, "start": "00:00", "end": "24:00"}, {"day": 1, "start": "00:00", "end": "24:00"}, {"day": 2, "start": "00:00", "end": "24:00"},
			{"day": 3, "start": "00:00", "end": "24:00"}, {"day": 4, "start": "00:00", "end": "24:00"}, {"day": 5, "start": "00:00", "end": "24:00"},
			{"day": 6, "start": "00:00", "end": "24:00"}},
		"calendar_id": b.calID,
	})}
	rec := create.send(w.alice, deviceProofHeader(t, w.alice.dev.DeviceSign, create.signed(w.alice)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("booking type: %d %s", rec.Code, rec.Body.String())
	}
	var v struct{ Slug string }
	_ = json.Unmarshal(rec.Body.Bytes(), &v)
	b.slug = v.Slug
	return b
}

// visit is a visitor's request, recorded whole before the server sees it.
func (b *p6Booking) visit(v *visitor, method, path string, body any) *httptest.ResponseRecorder {
	b.t.Helper()
	raw := ""
	if body != nil {
		j, err := json.Marshal(body)
		if err != nil {
			b.t.Fatal(err)
		}
		raw = string(j)
	}
	rec := &recorder{b: b, h: b.srv}
	return v.do(b.t, rec, method, path, raw)
}

type recorder struct {
	b *p6Booking
	h http.Handler
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	var all bytes.Buffer
	fmt.Fprintf(&all, "%s %s\n", req.Method, req.URL.String())
	_ = req.Header.Write(&all)
	all.Write(body)
	r.b.mu.Lock()
	r.b.traffic = append(r.b.traffic, all.Bytes())
	r.b.mu.Unlock()
	req.Body = io.NopCloser(bytes.NewReader(body))
	r.h.ServeHTTP(w, req)
}

type p6Page struct {
	Slots []struct{ Start, End string }
	Seal  booking.Seal
}

func (b *p6Booking) page(v *visitor) p6Page {
	b.t.Helper()
	rec := b.visit(v, "GET", "/api/book/"+b.slug, nil)
	if rec.Code != http.StatusOK {
		b.t.Fatalf("page: %d %s", rec.Code, rec.Body.String())
	}
	var p p6Page
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		b.t.Fatal(err)
	}
	return p
}

func (b *p6Booking) mailKey() contentkey.KyPostKey {
	return contentkey.KyPostKey{Version: 3, PublicKey: b.kypost.PublicKey()}
}

var p6ConfirmLink = regexp.MustCompile(`/book/c#([0-9a-f]{32})\.([0-9a-f]{64})`)

// hold seals a booking of start in the visitor's browser and holds it; it returns what the
// browser keeps and the confirmation link mailed to the visitor.
func (b *p6Booking) hold(v *visitor, p p6Page, start string) (booking.SealedHold, clientbooking.Secrets, string, string) {
	b.t.Helper()
	at, err := time.Parse(time.RFC3339, start)
	if err != nil {
		b.t.Fatal(err)
	}
	h, sec, err := clientbooking.Prepare(p.Seal, b.mailKey(), at, time.Hour, "Carol@Example.net", p6Name, p6Note, time.Now())
	if err != nil {
		b.t.Fatal(err)
	}
	if rec := b.visit(v, "POST", "/api/book/"+b.slug+"/hold", h); rec.Code != http.StatusAccepted {
		b.t.Fatalf("hold: %d %s", rec.Code, rec.Body.String())
	}
	sent := b.fake.take()
	if len(sent) != 1 {
		b.t.Fatalf("hold mailed %d messages", len(sent))
	}
	if strings.Contains(sent[0].ICS, p6Name) || strings.Contains(sent[0].ICS, "MARKER-NOTE") {
		b.t.Error("the server's confirmation mail carries the visitor's name or note")
	}
	m := p6ConfirmLink.FindStringSubmatch(unfold(sent[0].ICS))
	if m == nil || m[1] != sec.UID {
		b.t.Fatalf("no confirm link for %s in\n%s", sec.UID, sent[0].ICS)
	}
	return h, sec, m[1], m[2]
}

func (b *p6Booking) booking(id string) *store.Booking {
	b.t.Helper()
	bk, err := b.st.Bookings().Get(b.ctx, id)
	if err != nil {
		b.t.Fatal(err)
	}
	return bk
}

// bookingMail is the newest pending booking mail row for uid's recipient, read from the outbox.
func (b *p6Booking) bookingMail(method string) (sealed []byte, recipient string, kv uint64) {
	b.t.Helper()
	row := b.raw().QueryRowContext(b.ctx, `SELECT sealed, recipient, key_version FROM scheduling_outbox WHERE kind = 'booking' AND method = $1 AND status = 'pending' ORDER BY created_at DESC LIMIT 1`, method)
	if b.db.Driver == "sqlite" {
		row = b.raw().QueryRowContext(b.ctx, `SELECT sealed, recipient, key_version FROM scheduling_outbox WHERE kind = 'booking' AND method = ? AND status = 'pending' ORDER BY created_at DESC LIMIT 1`, method)
	}
	var v int64
	if err := row.Scan(&sealed, &recipient, &v); err != nil {
		b.t.Fatalf("booking mail %s: %v", method, err)
	}
	return sealed, recipient, uint64(v)
}

// noSecretsSent fails if any request a visitor sent carried the copy key or the manage link.
func (b *p6Booking) noSecretsSent(sec clientbooking.Secrets) {
	b.t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.traffic) == 0 {
		b.t.Fatal("no traffic recorded")
	}
	for i, req := range b.traffic {
		for _, secret := range []string{sec.CopyKey, sec.Link, sec.UID + "." + sec.Token + "." + sec.CopyKey} {
			if bytes.Contains(req, []byte(secret)) {
				b.t.Errorf("request %d to KyCalendar carries a booking secret %q:\n%s", i, secret, req)
			}
		}
	}
}

// The host takes a stored booking out of the calendar like any event of their own, also once nothing
// but the event is left of it. Its visitor finds it cancelled.
func TestE2EEHostRemovesABooking(t *testing.T) {
	b := newP6Booking(t)
	for i, forgotten := range []bool{false, true} {
		v := newVisitor()
		p := b.page(v)
		_, sec, id, confirm := b.hold(v, p, lasting(t, p.Slots)[i].Start)
		if rec := b.visit(v, "POST", "/api/book/confirm", map[string]string{"id": id, "token": confirm}); rec.Code != http.StatusOK {
			t.Fatalf("confirm: %d %s", rec.Code, rec.Body.String())
		}
		o := b.objects(b.calID)[sec.UID+".ics"]
		if o == nil {
			t.Fatal("no event after confirm")
		}
		if forgotten {
			if err := b.st.Bookings().Forget(b.ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		path := "/api/e2ee/v1/calendars/" + b.calID + "/objects/" + o.Name
		h := b.alice.proof("DELETE", path)
		h["If-Match"] = o.ETag
		if rec := e2eeReq(t, b.srv, b.alice.sess, "DELETE", path, nil, h); rec.Code != http.StatusNoContent {
			t.Fatalf("forgotten %v: delete: %d %s", forgotten, rec.Code, rec.Body.String())
		}
		if b.objects(b.calID)[o.Name] != nil {
			t.Fatal("the booking is still there")
		}
		if !forgotten {
			rec := b.visit(v, "POST", "/api/book/manage", map[string]string{"id": sec.UID, "token": sec.Token})
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"cancelled"`) {
				t.Fatalf("manage: %d %s", rec.Code, rec.Body.String())
			}
		}
	}
}

func TestE2EEP6BookingSealedInBrowser(t *testing.T) {
	b := newP6Booking(t)
	v := newVisitor()
	p := b.page(v)
	if p.Seal.CalendarID != b.calID || p.Seal.KeyVersion != 1 || len(p.Seal.PublicKey) == 0 || p.Seal.ManagePrefix != "https://cal.example/book/m#" || len(p.Slots) < 3 {
		t.Fatalf("page seal %+v, %d slots", p.Seal, len(p.Slots))
	}

	// A plaintext hold is refused in hosted mode, before anything is stored.
	if rec := b.visit(v, "POST", "/api/book/"+b.slug+"/hold", map[string]string{"start": lasting(t, p.Slots)[0].Start, "name": p6Name,
		"email": "carol@example.net", "note": p6Note}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("plaintext hold: %d %s", rec.Code, rec.Body.String())
	}

	h, sec, id, confirm := b.hold(v, p, lasting(t, p.Slots)[0].Start)
	held := b.booking(id)
	if held.UID != sec.UID || held.Name != "" || held.Note != "" || held.KeyVersion != 1 || held.ManageHash != clientbooking.AccessHash(sec.Token) {
		t.Fatalf("hold row %+v", held)
	}
	b.noMarker(p6Name, "MARKER-NOTE", sec.CopyKey, sec.Link)

	if rec := b.visit(v, "POST", "/api/book/confirm", map[string]string{"id": id, "token": confirm}); rec.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rec.Code, rec.Body.String())
	}
	o := b.objects(b.calID)[sec.UID+".ics"]
	if o == nil || o.UID != sec.UID || !bytes.Equal(o.Sealed, h.Parts) {
		t.Fatalf("event after confirm: %+v", o)
	}
	ics, err := b.openAs(b.alice, b.calID, o.Name, b.ck1, "booking")
	if err != nil || !strings.Contains(ics, p6Name) || !strings.Contains(unfold(ics), "MARKER-NOTE") {
		t.Fatalf("alice opening the booking: %v\n%s", err, ics)
	}
	confirmed := b.booking(id)
	if confirmed.Email != "" || len(confirmed.SealedHold) != 0 || len(confirmed.SealedMail) != 0 || len(confirmed.SealedCopy) == 0 {
		t.Fatalf("confirmed row keeps %+v", confirmed)
	}
	sealed, to, kv := b.bookingMail("REQUEST")
	if to != "mailto:carol@example.net" || kv != 3 || !bytes.Equal(sealed, h.Mail) {
		t.Fatalf("booking mail to %s v%d", to, kv)
	}
	// KyPost's side: the payload opens only for this booking and carries the link.
	if name, note, link, err := contentkey.OpenBookingMail(b.kypost, string(b.env.org), sec.UID, sealed); err != nil || name != p6Name || note != p6Note || link != sec.Link {
		t.Fatalf("KyPost opening the payload: %q %q %q %v", name, note, link, err)
	}
	if _, _, _, err := contentkey.OpenBookingMail(b.kypost, string(b.env.org), strings.Repeat("0", 32), sealed); err == nil {
		t.Fatal("the payload opened for another booking's UID")
	}
	b.noMarker(p6Name, "MARKER-NOTE", sec.CopyKey, sec.Link)

	// The manage page opens the booker copy with the fragment's copy key, then reschedules.
	rec := b.visit(v, "POST", "/api/book/manage", map[string]string{"id": sec.UID, "token": sec.Token})
	if rec.Code != http.StatusOK {
		t.Fatalf("manage: %d %s", rec.Code, rec.Body.String())
	}
	var mv struct {
		Cell  string `json:"cell"`
		OrgID string `json:"org_id"`
		Copy  []byte `json:"copy"`
		Slots []struct{ Start string }
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &mv)
	if mv.Cell == "" || mv.Cell != p.Seal.Cell {
		t.Fatalf("manage names cell %q, the page sealed for %q", mv.Cell, p.Seal.Cell)
	}
	if name, note, err := contentkey.OpenBookingCopy(mv.OrgID, sec.UID, sec.CopyKey, mv.Copy); err != nil || name != p6Name || note != p6Note {
		t.Fatalf("booker copy: %q %q %v", name, note, err)
	}
	mail, err := clientbooking.Remail(mv.OrgID, sec.Link, mv.Copy, b.mailKey())
	if err != nil {
		t.Fatal(err)
	}
	to2 := lasting(t, p.Slots)[1].Start
	if rec := b.visit(v, "POST", "/api/book/manage/reschedule", map[string]any{"id": sec.UID, "token": sec.Token, "start": to2}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("reschedule without a sealed payload: %d %s", rec.Code, rec.Body.String())
	}
	if rec := b.visit(v, "POST", "/api/book/manage/reschedule", map[string]any{"id": sec.UID, "token": sec.Token, "start": to2,
		"mail": mail, "mail_key_version": 3}); rec.Code != http.StatusOK {
		t.Fatalf("reschedule: %d %s", rec.Code, rec.Body.String())
	}
	moved := b.objects(b.calID)[sec.UID+".ics"]
	at, _ := time.Parse(time.RFC3339, to2)
	if !bytes.Equal(moved.Sealed, h.Parts) || !strings.Contains(string(moved.Data), at.UTC().Format("20060102T150405")) {
		t.Fatalf("rescheduled event: parts kept %t\n%s", bytes.Equal(moved.Sealed, h.Parts), moved.Data)
	}
	if sealed, to, _ := b.bookingMail("REQUEST"); to != "mailto:carol@example.net" || !bytes.Equal(sealed, mail) {
		t.Fatalf("reschedule mail to %s", to)
	}
	b.noMarker(p6Name, "MARKER-NOTE", sec.CopyKey, sec.Link)

	cancel, err := clientbooking.Remail(mv.OrgID, sec.Link, mv.Copy, b.mailKey())
	if err != nil {
		t.Fatal(err)
	}
	if rec := b.visit(v, "POST", "/api/book/manage/cancel", map[string]any{"id": sec.UID, "token": sec.Token,
		"mail": cancel, "mail_key_version": 3}); rec.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body.String())
	}
	if _, ok := b.objects(b.calID)[sec.UID+".ics"]; ok {
		t.Fatal("cancelled booking's event remains")
	}
	if sealed, _, _ := b.bookingMail("CANCEL"); !bytes.Equal(sealed, cancel) {
		t.Fatal("cancel payload not queued as sealed")
	}
	var n int
	if err := b.raw().QueryRowContext(b.ctx, `SELECT COUNT(*) FROM worker_keys WHERE id = '`+h.WorkerID+`'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("worker key after cancel: %d %v", n, err)
	}
	b.noMarker(p6Name, "MARKER-NOTE", sec.CopyKey, sec.Link)
	b.noSecretsSent(sec)
}

func TestE2EEP6BookingConfirmAfterRotationKeepsHoldVersion(t *testing.T) {
	b := newP6Booking(t)
	gen, err := contentkey.PlanOrgRootGenesis(b.adm.dev, b.dir[b.adm.user.ID].Bundles, "confirm", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res := b.adm.postOrgRoot(gen); res.StatusCode != http.StatusCreated {
		t.Fatalf("org root: %d", res.StatusCode)
	}
	v := newVisitor()
	p := b.page(v)
	h, sec, id, confirm := b.hold(v, p, lasting(t, p.Slots)[0].Start)

	root := b.alice.fetchOrgRoot(b.dir)
	gc := b.alice.fetchGrants(b.calID, b.alice.user.ID, root, nil, b.dir)
	kc := b.alice.fetchCalChain(b.calID, b.alice.user.ID, gc, nil, b.dir)
	rot, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{Dev: b.alice.dev, CalendarID: b.calID, Owner: b.alice.user.ID,
		Chain: kc, Grants: gc, Dir: b.dir, Pins: b.alice.pins})
	if err != nil {
		t.Fatal(err)
	}
	if res := b.alice.postCalPlan(b.calID, rot); res.StatusCode != http.StatusCreated {
		t.Fatalf("rotate: %d", res.StatusCode)
	}

	// A hold sealed to the old version after the rotation is refused: the page must reload.
	late, _, err := clientbooking.Prepare(p.Seal, b.mailKey(), mustTime(t, lasting(t, p.Slots)[1].Start), time.Hour, "dan@example.net", "Dan", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if rec := b.visit(v, "POST", "/api/book/"+b.slug+"/hold", late); rec.Code != http.StatusConflict {
		t.Fatalf("hold sealed to a rotated version: %d %s", rec.Code, rec.Body.String())
	}
	if np := b.page(v); np.Seal.KeyVersion != 2 {
		t.Fatalf("page after rotation offers v%d", np.Seal.KeyVersion)
	}

	if rec := b.visit(v, "POST", "/api/book/confirm", map[string]string{"id": id, "token": confirm}); rec.Code != http.StatusOK {
		t.Fatalf("confirm after rotation: %d %s", rec.Code, rec.Body.String())
	}
	o := b.objects(b.calID)[sec.UID+".ics"]
	if o == nil || o.UID != sec.UID {
		t.Fatalf("event UID: %+v, want the hold's %s", o, sec.UID)
	}
	parts, err := contentkey.DecodePartsV2(o.Sealed)
	if err != nil || len(parts) != 1 || parts[0].KeyVersion != 1 || parts[0].Provenance != "booking" || !bytes.Equal(o.Sealed, h.Parts) {
		t.Fatalf("parts after rotation: %+v %v", parts, err)
	}
	// A holder of the hold's version opens it; the new version's key doesn't.
	if ics, err := b.openAs(b.alice, b.calID, o.Name, b.ck1, "booking"); err != nil || !strings.Contains(ics, p6Name) {
		t.Fatalf("holder of v1 opening the booking: %v", err)
	}
	if _, err := b.openAs(b.alice, b.calID, o.Name, rot.CalendarKey, "booking"); err == nil {
		t.Fatal("v2 key opened a v1 part")
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// While booking pages are off on a hosted server, no route of theirs stores anything: a page's
// title, zone and hours are readable to the server, turned on or not. Only deleting works. A
// member's own routes do nothing at all without the device's proof. The routes come from the hosted
// list, so a new one has to be named here.
func TestHostedBookingRoutesStoreNothingWhileOff(t *testing.T) {
	b := newP6Booking(t)
	var id string
	if err := b.raw().QueryRowContext(b.ctx, `SELECT id FROM booking_types`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := b.st.Settings().SetSetting(b.ctx, "booking_pages_allowed", "false"); err != nil {
		t.Fatal(err)
	}
	stored := func() string {
		t.Helper()
		var out string
		var types, bookings int
		if err := b.raw().QueryRowContext(b.ctx, `SELECT slug || '|' || title || '|' || zone || '|' || windows FROM booking_types WHERE id = '`+id+`'`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		if err := b.raw().QueryRowContext(b.ctx, `SELECT (SELECT COUNT(*) FROM booking_types), (SELECT COUNT(*) FROM bookings)`).Scan(&types, &bookings); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(out, types, bookings)
	}
	before := stored()
	page := map[string]any{"enabled": false, "title": "MARKER-TITLE", "duration_min": 30, "zone": "Europe/Oslo", "notice_min": 60, "horizon_days": 3,
		"windows": []map[string]any{{"day": 1, "start": "09:00", "end": "17:00"}}, "calendar_id": b.calID}
	link := map[string]any{"id": "x", "token": "y"}
	bodies := map[string]any{
		"POST /api/booking-types": page, "PUT /api/booking-types/{id}": page, "POST /api/booking-types/{id}/rotate": nil,
		"POST /api/book/{slug}/hold":  map[string]any{"start": "2030-01-01T10:00:00Z", "name": "Carol", "email": "carol@example.net"},
		"POST /api/book/confirm/view": link, "POST /api/book/confirm": link, "POST /api/book/manage": link,
		"POST /api/book/manage/cancel": link, "POST /api/book/manage/reschedule": link,
	}
	// own sends a member's request without the proof, which stores nothing, and then with it.
	own := func(r sentRequest) *httptest.ResponseRecorder {
		t.Helper()
		wantCode(t, r.method+" "+r.path+" without a proof", r.send(b.alice, ""), http.StatusForbidden, "verified_device_required")
		if now := stored(); now != before {
			t.Fatalf("%s %s without a proof: %s, was %s", r.method, r.path, now, before)
		}
		return r.send(b.alice, deviceProofHeader(t, b.alice.dev.DeviceSign, r.signed(b.alice)))
	}
	seen := 0
	for route := range api.HostedRouteAllowlistForTest() {
		method, path, _ := strings.Cut(route, " ")
		if !strings.HasPrefix(path, "/api/book") || method == "GET" || method == "DELETE" {
			continue
		}
		body, ok := bodies[route]
		if !ok {
			t.Errorf("%s is on the hosted list and not in this test", route)
			continue
		}
		seen++
		path = strings.NewReplacer("{id}", id, "{slug}", b.slug).Replace(path)
		var rec *httptest.ResponseRecorder
		if strings.HasPrefix(path, "/api/booking-types") {
			if rec = own(sentRequest{method: method, path: path, body: jsonOf(t, body)}); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"off"`) {
				t.Errorf("%s: %d %s, want 409 off", route, rec.Code, rec.Body)
			}
		} else if rec = b.visit(newVisitor(), method, path, body); rec.Code < 400 || rec.Code >= 500 {
			t.Errorf("%s: %d %s, want a refusal", route, rec.Code, rec.Body)
		}
		if now := stored(); now != before {
			t.Fatalf("%s stored something: %s, was %s", route, now, before)
		}
	}
	if seen != len(bodies) {
		t.Errorf("%d of %d routes are on the hosted list", seen, len(bodies))
	}
	if rec := own(sentRequest{method: "DELETE", path: "/api/booking-types/" + id}); rec.Code != http.StatusNoContent {
		t.Fatalf("delete while off: %d %s", rec.Code, rec.Body)
	}
}
