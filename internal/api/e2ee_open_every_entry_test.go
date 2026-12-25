package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/clientbooking"
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/emersion/go-ical"
)

// opens is calID as c's client core opens it from what the server serves c: every wrap still c's
// own, and the public chains of others (nobody else's for a calendar c doesn't own but the owner's).
func (w *p6World) opens(c, owner *p4Client, calID string, others ...*p4Client) *clientcore.Collection {
	w.t.Helper()
	rows := func(path string) (out [][]byte) {
		for _, r := range c.getChain(path) {
			out = append(out, r.Encode())
		}
		return out
	}
	path := "/api/e2ee/v1/calendars/" + calID
	row := clientcore.CollectionSnapshot{ID: calID, Chain: rows(path + "/chains/calendar"), Contacts: map[string]clientcore.ContactChains{}}
	if len(others) > 0 {
		row.Grants = rows(path + "/chains/grant")
	}
	for _, o := range others {
		row.Contacts[o.user.ID] = clientcore.ContactChains{Bundles: rows("/api/e2ee/v1/accounts/" + o.user.ID + "/chains/bundle"),
			Devices: rows("/api/e2ee/v1/accounts/" + o.user.ID + "/chains/device")}
	}
	wraps := slices.DeleteFunc(c.fetchWraps(false).Calendar, func(i wrapItem) bool { return i.CalendarID != calID || i.Former })
	slices.SortFunc(wraps, func(a, b wrapItem) int { return int(b.Version) - int(a.Version) })
	for i, one := range wraps {
		if s := (clientcore.WrapSnapshot{WrapRecord: one.WrapRecord, WrappedSeed: one.WrappedSeed}); i == 0 {
			row.WrapRecord, row.WrappedSeed = s.WrapRecord, s.WrappedSeed
		} else {
			row.Older = append(row.Older, s)
		}
	}
	rec := e2eeReq(w.t, w.srv, c.sess, "GET", "/api/e2ee/v1/calendars", nil, nil)
	var list struct {
		Calendars []struct {
			ID       string `json:"id"`
			Metadata []byte `json:"sealed_metadata"`
		} `json:"calendars"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		w.t.Fatal(err)
	}
	for _, l := range list.Calendars {
		if l.ID == calID {
			row.Metadata = l.Metadata
		}
	}
	a := &clientcore.UnlockedAccount{Org: string(w.env.org), Account: c.user.ID, AccountVersion: c.dev.AccountVer, AccountSeed: c.dev.AccountKey.Seed(),
		Directory: contentkey.Directory{c.user.ID: w.dir[c.user.ID]}, Pins: c.pins}
	col, err := a.OpenCollection(row)
	if err != nil {
		w.t.Fatalf("open %s: %v", calID, err)
	}
	if len(row.Older) > 0 { // an earlier key never takes the newest one's place
		old := row
		old.WrapRecord, old.WrappedSeed = row.Older[0].WrapRecord, row.Older[0].WrappedSeed
		if _, err := a.OpenCollection(old); err == nil {
			w.t.Fatal("opened with an earlier key as the newest")
		}
	}
	if name, _, err := col.Metadata(); err != nil || name == "" || col.Owner != owner.user.ID {
		w.t.Fatalf("name %q of %s's calendar: %v", name, col.Owner, err)
	}
	return col
}

// item is one object as the server serves it to c.
func (w *p6World) item(c *p4Client, calID, name string) clientcore.PersonalItem {
	w.t.Helper()
	rec := e2eeReq(w.t, w.srv, c.sess, "GET", "/api/e2ee/v1/calendars/"+calID+"/objects/"+name, nil, nil)
	var o p6Object
	if err := json.Unmarshal(rec.Body.Bytes(), &o); err != nil || rec.Code != http.StatusOK {
		w.t.Fatalf("GET %s: %d %v", name, rec.Code, err)
	}
	it := clientcore.PersonalItem{UID: o.UID, Component: ical.CompEvent, Skeleton: o.Skeleton, Sealed: o.Sealed}
	for _, k := range o.WorkerKeys {
		it.WorkerKeys = append(it.WorkerKeys, clientcore.WorkerKey{ID: k.ID, KeyVersion: k.KeyVersion, Wrapped: k.Wrapped})
	}
	return it
}

// reads checks an item on the page and in the exported file: its title, a text both hold, and
// whether the page lets the user edit it.
func (w *p6World) reads(col *clientcore.Collection, it clientcore.PersonalItem, title, text string, editable bool) map[string]any {
	w.t.Helper()
	view, err := col.ReadItem(it)
	if err != nil {
		w.t.Fatalf("%s doesn't open: %v", title, err)
	}
	if notes, _ := view["notes"].(string); view["title"] != title || !strings.Contains(notes, text) || view["editable"] != editable {
		w.t.Fatalf("page: %v", view)
	}
	ics, err := col.ExportItem(it)
	if err != nil || !strings.Contains(unfold(string(ics)), "SUMMARY:"+title) || !strings.Contains(unfold(string(ics)), text) {
		w.t.Fatalf("export: %v\n%s", err, ics)
	}
	return view
}

func (w *p6World) put(c *p4Client, calID, uid string, key *contentkey.CalendarKey, title string) {
	w.t.Helper()
	skel, sealed := sealEvent(w.t, string(w.env.org), key, uid, title)
	path := "/api/e2ee/v1/calendars/" + calID + "/objects/" + uid + ".ics"
	if rec := e2eeReq(w.t, w.srv, c.sess, "PUT", path, map[string]any{"skeleton": skel, "sealed": sealed},
		withHeader(c.proof("PUT", path), "If-None-Match", "*")); rec.Code != http.StatusCreated {
		w.t.Fatalf("PUT %s: %d %s", uid, rec.Code, rec.Body)
	}
}

func sealEvent(t *testing.T, org string, key *contentkey.CalendarKey, uid, title string) (string, []byte) {
	t.Helper()
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261201T000000Z\r\n" +
		"DTSTART:20301215T090000Z\r\nDTEND:20301215T100000Z\r\nSUMMARY:" + title + "\r\nDESCRIPTION:bring the form\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	skel, base, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := skeleton.EncodeBase(base, 0)
	if err != nil {
		t.Fatal(err)
	}
	p, err := key.SealV2(org, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, uid, plain)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := contentkey.EncodePartsV2([]contentkey.PartV2{p})
	if err != nil {
		t.Fatal(err)
	}
	return string(skel), sealed
}

// rotate gives calID a new key made by c.
func (w *p6World) rotate(c, owner *p4Client, calID string) *contentkey.CalendarKey {
	w.t.Helper()
	gc := c.fetchGrants(calID, owner.user.ID, nil, nil, w.dir)
	plan, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{Dev: c.dev, CalendarID: calID, Owner: owner.user.ID,
		Chain: c.fetchCalChain(calID, owner.user.ID, gc, nil, w.dir), Grants: gc, Dir: w.dir, Pins: c.pins})
	if err != nil {
		w.t.Fatal(err)
	}
	if res := c.postCalPlan(calID, plan); res.StatusCode != http.StatusCreated {
		w.t.Fatalf("rotate: %d", res.StatusCode)
	}
	return plan.CalendarKey
}

// A booking opens for the host, on the page and in the export, as the page sealed it: after the
// calendar's key changed, and after the booker moved it. It is nothing the host wrote.
func TestBookingOpensForItsHost(t *testing.T) {
	b := newP6Booking(t)
	v := newVisitor()
	p := b.page(v)
	_, sec, id, confirm := b.hold(v, p, p.Slots[0].Start)
	b.rotate(b.alice, b.alice, b.calID)
	if rec := b.visit(v, "POST", "/api/book/confirm", map[string]string{"id": id, "token": confirm}); rec.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rec.Code, rec.Body.String())
	}
	col, name := b.opens(b.alice, b.alice, b.calID), sec.UID+".ics"
	title := "Intro call (" + p6Name + ")"
	view := b.reads(col, b.item(b.alice, b.calID, name), title, "MARKER-NOTE", false)
	if m := view["meeting"].(map[string]any); m["mine"] != false || len(m["guests"].([]any)) != 1 {
		t.Fatalf("guests: %v", m)
	}

	rec := b.visit(v, "POST", "/api/book/manage", map[string]string{"id": sec.UID, "token": sec.Token})
	var mv struct {
		OrgID string `json:"org_id"`
		Copy  []byte `json:"copy"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &mv)
	to := p.Slots[2].Start
	if rec := b.visit(v, "POST", "/api/book/manage/reschedule", map[string]any{"id": sec.UID, "token": sec.Token, "start": to,
		"mail": must2(remail(b, mv.OrgID, sec.Link, mv.Copy)), "mail_key_version": 3}); rec.Code != http.StatusOK {
		t.Fatalf("reschedule: %d %s", rec.Code, rec.Body.String())
	}
	view = b.reads(col, b.item(b.alice, b.calID, name), title, "MARKER-NOTE", false)
	if at, _ := time.Parse(time.RFC3339, to); view["series_start"] != at.UTC().Format(time.RFC3339) {
		t.Fatalf("moved to %s, shown at %v", to, view["series_start"])
	}
}

// An event with a meeting's room opens with its link, on the page and in the export.
func TestEventWithARoomLinkOpens(t *testing.T) {
	w := newP6World(t)
	ts := httptest.NewTLSServer(&p6KyMessages{})
	t.Cleanup(ts.Close)
	api.SetKyMessagesForTest(w.srv, ts.URL, p6MeetSecret, ts.Client())
	const binding = "kyidentity https://id.example"
	api.SetSignInForTest(w.srv, &sso.Provider{Kind: sso.KindKyIdentity, Binding: binding})
	if _, err := w.raw().ExecContext(w.ctx, `UPDATE users SET sso_provider = 'kysignon', sso_subject = 'alice-sub', sso_issuer = '`+binding+`' WHERE id = '`+w.alice.user.ID+`'`); err != nil {
		t.Fatal(err)
	}
	api.AllowSealedMeetingsForTest(w.srv)
	calID := api.CalendarIDForTest("cal_room")
	key := w.createFeedCalendar(w.alice, calID, "Work", "")
	skel, sealed := sealEvent(t, string(w.env.org), key, "room-1", "Planning")
	path := "/api/e2ee/v1/calendars/" + calID + "/objects/room-1.ics"
	if rec := e2eeReq(t, w.srv, w.alice.sess, "PUT", path, map[string]any{"skeleton": skel, "sealed": sealed, "meeting": true},
		withHeader(w.alice.proof("PUT", path), "If-None-Match", "*")); rec.Code != http.StatusCreated {
		t.Fatalf("PUT with a meeting: %d %s", rec.Code, rec.Body)
	}
	col := w.opens(w.alice, w.alice, calID)
	w.reads(col, w.item(w.alice, calID, "room-1.ics"), "Planning", "bring the form", true)
	w.srv.SyncMeetings(w.ctx)
	it := w.item(w.alice, calID, "room-1.ics")
	w.reads(col, it, "Planning", "https://chat.example/#/room/!", false)
	if ics, _ := col.ExportItem(it); !strings.Contains(unfold(string(ics)), "CONFERENCE") || !strings.Contains(unfold(string(ics)), "bring the form") {
		t.Fatalf("export:\n%s", ics)
	}
	// Without the key's wrap the link doesn't open, and the event with it says so.
	it.WorkerKeys = nil
	if _, err := col.ReadItem(it); err == nil {
		t.Fatal("opened a part without its key")
	}
}

// Everything written under a calendar's earlier keys opens, on the page and in the export, for its
// owner and for a member who holds them; while the newest key is due to change, the calendar opens
// for reading. What stands under a key made by somebody whose access had ended opens too, as
// nobody's own.
func TestEntriesUnderEarlierKeysOpen(t *testing.T) {
	w := newP6WorldWith(t, func(c *config.Config) { c.Tenancy.Sharing = true })
	calID := api.CalendarIDForTest("cal_keys")
	v1 := w.createFeedCalendar(w.alice, calID, "Work", "")
	w.put(w.alice, calID, "under-1", v1, "First")
	grant := func() *contentkey.AuthChain { return w.alice.fetchGrants(calID, w.alice.user.ID, nil, nil, w.dir) }
	chain := func() *contentkey.KeyChain { return w.alice.fetchCalChain(calID, w.alice.user.ID, grant(), nil, w.dir) }

	// Bob may edit, and gets the first key.
	g, err := contentkey.PlanGrant(contentkey.GrantIn{Dev: w.alice.dev, CalendarID: calID, Owner: w.alice.user.ID, Pins: w.alice.pins,
		TargetKind: "account", TargetID: w.bob.user.ID, Role: "editor"})
	if err != nil {
		t.Fatal(err)
	}
	if res := w.alice.postGrant(calID, g); res.StatusCode != http.StatusCreated {
		t.Fatalf("grant: %d", res.StatusCode)
	}
	share, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{Dev: w.alice.dev, CalendarID: calID, Owner: w.alice.user.ID, Chain: chain(),
		Grants: grant(), Dir: w.dir, Pins: w.alice.pins, HeldKeys: map[uint64]*contentkey.CalendarKey{1: v1}, AccountTargets: map[string][]uint64{w.bob.user.ID: {1}}})
	if err != nil {
		t.Fatal(err)
	}
	if res := w.alice.postCalPlan(calID, share); res.StatusCode != http.StatusCreated {
		t.Fatalf("share: %d", res.StatusCode)
	}
	shared := chain().Heads[0]

	// A clean change of the key: both read what is under the first.
	v2 := w.rotate(w.alice, w.alice, calID)
	w.put(w.alice, calID, "under-2", v2, "Second")
	first, second := w.item(w.alice, calID, "under-1.ics"), w.item(w.alice, calID, "under-2.ics")
	// The server doesn't look at the key: something written later under the first is nobody's own for
	// whoever knew the change by then, and what was there before stays theirs.
	w.put(w.alice, calID, "too-late", v1, "Too late")
	late := func(sealed, before []byte) []int {
		raw, err := json.Marshal(map[string]any{"Sealed": sealed, "Before": before, "Newest": 2})
		if err != nil {
			t.Fatal(err)
		}
		out, err := clientcore.LateParts(raw)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if places := late(first.Sealed, first.Sealed); len(places) != 0 {
		t.Fatalf("an entry from before counts as late: %v", places)
	}
	tooLate := w.item(w.alice, calID, "too-late.ics")
	tooLate.Late = late(tooLate.Sealed, nil)
	w.reads(w.opens(w.alice, w.alice, calID, w.bob), tooLate, "Too late", "bring the form", false)
	for _, who := range []*p4Client{w.alice, w.bob} {
		other := w.bob
		if who == w.bob {
			other = w.alice
		}
		col := w.opens(who, w.alice, calID, other)
		w.reads(col, first, "First", "bring the form", true)
		w.reads(col, second, "Second", "bring the form", true)
		if col.Due || !col.Writable() || uint64(col.Key.Version()) != 2 {
			t.Fatalf("after a clean change: due %v, key %d", col.Due, col.Key.Version())
		}
	}

	// Bob makes the third key; the end of his access names the chain as it stood before that.
	v3 := w.rotate(w.bob, w.alice, calID)
	w.put(w.bob, calID, "under-3", v3, "Third")
	third := w.item(w.alice, calID, "under-3.ics")
	end, err := contentkey.PlanGrantRevoke(contentkey.GrantRevokeIn{Dev: w.alice.dev, CalendarID: calID, Owner: w.alice.user.ID, Grants: grant(), Pins: w.alice.pins,
		TargetKind: "account", TargetID: w.bob.user.ID, Cutoffs: []contentkey.Cutoff{{ChainID: contentkey.ChainID("calendar", calID), Head: shared}}})
	if err != nil {
		t.Fatal(err)
	}
	if res := w.alice.postGrant(calID, end); res.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("revoke: %d %s", res.StatusCode, b)
	}
	col := w.opens(w.alice, w.alice, calID, w.bob)
	if !col.Due || col.Writable() {
		t.Fatal("a calendar whose key is due to change takes writes")
	}
	w.reads(col, first, "First", "bring the form", true)
	w.reads(col, second, "Second", "bring the form", true)
	w.reads(col, third, "Third", "bring the form", false)

	w.rotate(w.alice, w.alice, calID)
	col = w.opens(w.alice, w.alice, calID, w.bob)
	if col.Due || !col.Writable() {
		t.Fatal("a new key by the owner doesn't open the calendar for writing")
	}
	w.reads(col, first, "First", "bring the form", true)
	w.reads(col, third, "Third", "bring the form", false)
}

func remail(b *p6Booking, org, link string, copied []byte) ([]byte, error) {
	return clientbooking.Remail(org, link, copied, b.mailKey())
}
