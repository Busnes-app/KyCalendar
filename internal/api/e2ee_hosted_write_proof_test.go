package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// On a hosted server a session alone changes nothing: every sealed route with an unsafe method asks for the
// proof, but for the four that say why not (hostedProofless). A new route is covered without being named.
func TestEveryHostedWriteNeedsADeviceProof(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("every-write")
	w.createFeedCalendar(w.alice, calID, "Mine", "")
	proofless := map[string]bool{"POST /api/e2ee/v1/accounts/me/enroll": true, "POST /api/e2ee/v1/accounts/me/phone-writer": true,
		"POST /api/e2ee/v1/outbox/states": true, "POST /api/e2ee/v1/mail/recipients": true}
	fill := strings.NewReplacer("{slotId}", "slot-x", "{version}", "1", "{name}", "e1.ics", "{id}", calID)
	writes := 0
	for _, pattern := range api.RoutesForTest(w.srv) {
		method, path, _ := strings.Cut(pattern, " ")
		if !strings.HasPrefix(path, "/api/e2ee/v1/") || method == "GET" {
			continue
		}
		path = fill.Replace(strings.ReplaceAll(path, "{kind}", "pins"))
		rec := e2eeReq(t, w.srv, w.alice.sess, method, path, "{}", nil)
		if refused := rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), "verified_device_required"); refused == proofless[pattern] {
			t.Errorf("%s without a proof: %d %s", pattern, rec.Code, rec.Body.String())
		}
		delete(proofless, pattern)
		writes++
	}
	if len(proofless) != 0 || writes < 18 {
		t.Errorf("%d writes were tried, not there: %v", writes, proofless)
	}
}

// A message leaves the inbox only for the account's own device.
func TestInboxDeleteNeedsADeviceProof(t *testing.T) {
	w := newP5World(t)
	if r := w.queue(w.alice, w.envelope(w.alice, "bob@example.com", w.bob, "REQUEST", "uid-kept", 0, p5MessageID(t), nil)); r.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", r.Code, r.Body.String())
	}
	w.deliver()
	items := w.inbox(w.bob.user)
	if len(items) != 1 {
		t.Fatalf("bob has %d messages", len(items))
	}
	path := "/api/e2ee/v1/accounts/me/inbox/" + items[0].ID
	former := sentRequest{method: "DELETE", path: path}
	wantCode(t, "without a proof", e2eeReq(t, w.srv, w.bob.sess, "DELETE", path, nil, nil), http.StatusForbidden, "verified_device_required")
	wantCode(t, "the former proof", former.send(w.bob, former.former(w.bob)), http.StatusUnauthorized, "reload_required")
	wantCode(t, "a proof for another message", e2eeReq(t, w.srv, w.bob.sess, "DELETE", path, nil, w.bob.proof("DELETE", path+"x")), http.StatusUnauthorized, "bad_device_proof")
	if n := len(w.inbox(w.bob.user)); n != 1 {
		t.Fatalf("bob has %d messages, want the one", n)
	}
	wantCode(t, "with the proof", e2eeReq(t, w.srv, w.bob.sess, "DELETE", path, nil, w.bob.proof("DELETE", path)), http.StatusNoContent, "")
	if n := len(w.inbox(w.bob.user)); n != 0 {
		t.Errorf("bob still has %d messages", n)
	}
}

// Hosted object and metadata writes are signed by a verified device; the session alone writes
// nothing.
func TestE2EEHostedWritesNeedADeviceProof(t *testing.T) {
	w := newP6World(t)
	const uid = "proof-1@example.test"
	calID := api.CalendarIDForTest("cal_proof")
	ck := w.createFeedCalendar(w.alice, calID, "Work", "")
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261201T000000Z\r\n" +
		"DTSTART:20301215T090000Z\r\nDTEND:20301215T100000Z\r\nSUMMARY:x\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	skel, base, err := skeleton.SplitV2([]byte(raw), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := skeleton.EncodeBase(base, 0)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ck.SealV2(string(w.env.org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, uid, plain)
	if err != nil {
		t.Fatal(err)
	}
	sealed, _ := contentkey.EncodePartsV2([]contentkey.PartV2{p})
	meta, err := ck.SealCalendarMeta(string(w.env.org), "Renamed", "")
	if err != nil {
		t.Fatal(err)
	}
	obj := "/api/e2ee/v1/calendars/" + calID + "/objects/proof-1.ics"
	metaPath := "/api/e2ee/v1/calendars/" + calID + "/metadata"
	object := map[string]any{"skeleton": string(skel), "sealed": sealed}

	refused := func(name string, method, path string, body any, h map[string]string) {
		t.Helper()
		rec := e2eeReq(t, w.srv, w.alice.sess, method, path, body, h)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "verified_device_required") {
			t.Errorf("%s without a proof: %d %s, want 403 verified_device_required", name, rec.Code, rec.Body.String())
		}
	}
	refused("create", "PUT", obj, object, map[string]string{"If-None-Match": "*"})
	refused("rename", "PUT", metaPath, map[string]any{"sealed_metadata": meta}, nil)

	put := e2eeReq(t, w.srv, w.alice.sess, "PUT", obj, object, withHeader(w.alice.proof("PUT", obj), "If-None-Match", "*"))
	if put.Code != http.StatusCreated {
		t.Fatalf("signed create: %d %s", put.Code, put.Body.String())
	}
	etag := put.Header().Get("ETag")
	refused("delete", "DELETE", obj, nil, map[string]string{"If-Match": etag})
	refused("replace", "PUT", obj, object, map[string]string{"If-Match": etag})
	// A proof for another path or method signs nothing here.
	if rec := e2eeReq(t, w.srv, w.alice.sess, "DELETE", obj, nil, withHeader(w.alice.proof("PUT", obj), "If-Match", etag)); rec.Code/100 == 2 {
		t.Errorf("a PUT proof deleted: %d", rec.Code)
	}
	if rec := e2eeReq(t, w.srv, w.alice.sess, "PUT", metaPath, map[string]any{"sealed_metadata": meta}, w.alice.proof("PUT", obj)); rec.Code/100 == 2 {
		t.Errorf("an object proof renamed: %d", rec.Code)
	}
	if rec := e2eeReq(t, w.srv, w.alice.sess, "PUT", metaPath, map[string]any{"sealed_metadata": meta}, w.alice.proof("PUT", metaPath)); rec.Code != http.StatusOK {
		t.Errorf("signed rename: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e2eeReq(t, w.srv, w.alice.sess, "DELETE", obj, nil, withHeader(w.alice.proof("DELETE", obj), "If-Match", etag)); rec.Code/100 != 2 {
		t.Errorf("signed delete: %d %s", rec.Code, rec.Body.String())
	}
}
