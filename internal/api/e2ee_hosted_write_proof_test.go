package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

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
