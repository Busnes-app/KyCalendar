package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/kypost"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// lastReport gives org room bytes above its use, granted by the last storage report KyIdentity
// answered, which was sent ago. The org directory stays fresh: only storage reports go unanswered.
func lastReport(t *testing.T, cfg *config.Config, org string, room int64, ago time.Duration) {
	t.Helper()
	sent := time.Now().Add(-ago).Unix()
	orgExec(t, cfg, `UPDATE orgs SET pool_seq=1, pool_applied_seq=1, pool_inflight=FALSE, pool_sent_at=?, pool_expires_at=?,
pool_ceiling=(SELECT SUM(bytes) FROM org_usage_buckets WHERE org_id=orgs.id)+? WHERE id=?`, sent, sent+900, room, org)
}

// Growing writes go on for 24 hours after the last answered storage report. After that they get the
// 503 that keeps the client's change, reading and deleting go on, and KyPost can send the same
// events again once a report is answered. A ceiling that is really full stays 507.
func TestStorageOutageOverHTTP(t *testing.T) {
	t.Parallel()
	c := newCustomerOrg(t)
	if err := c.w.st.Settings().SetSetting(t.Context(), store.TenancySetting, "multi"); err != nil { // one tenant has no shared pool
		t.Fatal(err)
	}
	cals, err := c.w.st.Calendars().ListCalendarsByOwner(t.Context(), "user", "usr_dave")
	if err != nil || len(cals) == 0 {
		t.Fatalf("dave's calendars: %v %v", cals, err)
	}
	dave := c.dave
	dave.OrgID = "org-c"
	events := "/api/calendars/" + cals[0].ID + "/events"
	create := func() *httptest.ResponseRecorder {
		t.Helper()
		return call(t, c.w.srv, "POST", events, `{"title":"Standup","start":"2026-12-01T10:00:00Z","end":"2026-12-01T11:00:00Z","zone":"UTC"}`, c.web)
	}
	respond := func(id string) *httptest.ResponseRecorder {
		t.Helper()
		ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:rsvp-1\r\nDTSTAMP:20261101T000000Z\r\n" +
			"DTSTART:20261112T090000Z\r\nDTEND:20261112T100000Z\r\nSUMMARY:Supplier call\r\nORGANIZER:mailto:frank@example.org\r\n" +
			"ATTENDEE;RSVP=TRUE:mailto:dave@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		return signedPost(t, c.w.srv, "/api/itip/respond", kypost.EventRespond, id,
			kypost.RespondRequest{User: dave, UID: "rsvp-1", Partstat: "ACCEPTED", ICS: ics})
	}
	now := time.Now().UTC()
	away := func(id string) *httptest.ResponseRecorder {
		t.Helper()
		return signedPost(t, c.w.srv, "/api/kypost/out-of-office", kypost.EventOOO, id, map[string]any{
			"sub": dave.Sub, "issuer": dave.Issuer, "org_id": dave.OrgID, "revision": 1, "away": true,
			"start": now.Format(time.RFC3339), "end": now.Add(72 * time.Hour).Format(time.RFC3339)})
	}

	lastReport(t, c.w.cfg, "org-c", 1<<20, 23*time.Hour)
	r := create()
	if r.Code != http.StatusCreated {
		t.Fatalf("a new event 23 hours after the last answer: %d %s", r.Code, r.Body.String())
	}
	uid, etag := jsonField(t, r, "uid"), jsonField(t, r, "etag")

	lastReport(t, c.w.cfg, "org-c", 1<<20, 25*time.Hour)
	waits(t, "a new event after 25 hours", create())
	waits(t, "KyPost's answer to an invitation after 25 hours", respond("outage-respond"))
	waits(t, "KyPost's out-of-office after 25 hours", away("outage-ooo"))
	if r := c.webGet(t, "/api/calendars"); r.Code != http.StatusOK {
		t.Errorf("reading after 25 hours: %d %s", r.Code, r.Body.String())
	}
	req := httptest.NewRequest("DELETE", "/api/events/"+cals[0].ID+"/"+uid+"?scope=all", nil)
	req.Header.Set("If-Match", `"`+etag+`"`)
	req.AddCookie(c.web)
	addCSRF(req, c.web)
	del := httptest.NewRecorder()
	c.w.srv.ServeHTTP(del, req)
	if del.Code != http.StatusNoContent {
		t.Errorf("deleting after 25 hours: %d %s", del.Code, del.Body.String())
	}

	// KyIdentity answers again: the same KyPost events are taken, not refused as replays.
	lastReport(t, c.w.cfg, "org-c", 1<<20, 0)
	if r := respond("outage-respond"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "answered") {
		t.Errorf("KyPost's answer, sent again: %d %s", r.Code, r.Body.String())
	}
	if r := away("outage-ooo"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "applied") {
		t.Errorf("KyPost's out-of-office, sent again: %d %s", r.Code, r.Body.String())
	}

	// No room left within the 24 hours is a full calendar, not an outage.
	lastReport(t, c.w.cfg, "org-c", 1, 23*time.Hour)
	if r := create(); r.Code != http.StatusInsufficientStorage || !strings.Contains(r.Body.String(), `"reason":"org_pool"`) {
		t.Errorf("past the last ceiling: %d %s", r.Code, r.Body.String())
	}
}

// The same limit for a sealed object in hosted mode.
func TestStorageOutageSealedObjects(t *testing.T) {
	w := newP5World(t)
	dir := w.bob.fetchDir(w.alice, w.bob)
	w.bob.pinContacts(dir, w.alice)
	w.bob.createPersonalCalendar(api.CalendarIDForTest("cal-bob-outage"), dir)
	put := func(name string) *httptest.ResponseRecorder {
		t.Helper()
		part := contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client",
			Sealed: bytes.Repeat([]byte{0x5a}, 200)}
		path := "/api/e2ee/v1/calendars/" + api.CalendarIDForTest("cal-bob-outage") + "/objects/" + name + ".ics"
		return e2eeReq(t, w.srv, w.bob.sess, "PUT", path, map[string]any{"skeleton": e2eeV2Skel(name), "sealed": e2eeMustKCP2(t, part)}, w.bob.proof("PUT", path))
	}
	lastReport(t, w.env.cfg, "org-a", 1<<20, 23*time.Hour)
	if r := put("inside"); r.Code != http.StatusCreated {
		t.Fatalf("a sealed event 23 hours after the last answer: %d %s", r.Code, r.Body.String())
	}
	lastReport(t, w.env.cfg, "org-a", 1<<20, 25*time.Hour)
	waits(t, "a sealed event after 25 hours", put("past"))
	lastReport(t, w.env.cfg, "org-a", 1, 23*time.Hour)
	if r := put("full"); r.Code != http.StatusInsufficientStorage || codeOf(t, r.Body.Bytes()) != "quota" {
		t.Errorf("a sealed event past the last ceiling: %d %s", r.Code, r.Body.String())
	}
}

func jsonField(t *testing.T, r *httptest.ResponseRecorder, key string) string {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(r.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	s, _ := v[key].(string)
	return s
}
