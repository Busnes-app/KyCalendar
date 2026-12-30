package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// A client's write takes a part under a worker or inbox key only if the entry holds it already, byte
// for byte: the server alone makes such parts. The guests route has the same rule.
func TestClientBringsNoWorkerOrInboxParts(t *testing.T) {
	w := newP6World(t)
	org := string(w.env.org)
	calID, uid := api.CalendarIDForTest("cal_parts"), "parts-1"
	key := w.createFeedCalendar(w.alice, calID, "Work", "")
	w.put(w.alice, calID, uid, key, "Planning")
	own := w.item(w.alice, calID, uid+".ics")

	encode := func(parts ...contentkey.PartV2) []byte {
		t.Helper()
		b, err := contentkey.EncodePartsV2(parts)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	parts, err := contentkey.DecodePartsV2(own.Sealed)
	if err != nil || len(parts) != 1 {
		t.Fatalf("the event's parts: %d %v", len(parts), err)
	}
	base := parts[0]
	sealTo := func(wk *contentkey.WorkerKey, text string) contentkey.PartV2 {
		t.Helper()
		change := title(text)
		plain := change.Sealed
		change.Seq, change.Provenance, change.Sealed = 2, "meeting", nil
		p, err := wk.SealV2(org, change, calID, 1, uid, plain)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	wk, err := contentkey.NewWorkerKey()
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := contentkey.NewWorkerKey()
	if err != nil {
		t.Fatal(err)
	}

	// The server puts a worker part and an inbox part beside alice's own.
	worker := sealTo(wk, "From the server")
	inbox := contentkey.PartV2{Kind: contentkey.PartPatch, Seq: 3, Ref: contentkey.RefInbox, KeyVersion: 1, Provenance: "mail", Label: "set SUMMARY VEVENT", Sealed: []byte("inbox")}
	kept := encode(base, worker, inbox)
	if _, err := w.raw().ExecContext(w.ctx, `UPDATE calendar_objects SET sealed = $1 WHERE calendar_id = $2 AND name = $3`, kept, calID, uid+".ics"); err != nil {
		t.Fatal(err)
	}

	put := func(sealed []byte) *httptest.ResponseRecorder {
		return w.write(w.alice, calID, uid, own.Skeleton, sealed, "If-Match", "*")
	}
	changed, moved, changedInbox := sealTo(wk, "Changed"), worker, inbox
	moved.Seq = 4
	changedInbox.Sealed = []byte("other")
	newInbox := inbox
	newInbox.Seq = 4
	for name, sealed := range map[string][]byte{
		"a worker part under a new key":      encode(base, sealTo(fresh, "Mine"), inbox),
		"a changed part under the same key":  encode(base, changed, inbox),
		"the stored worker part, moved":      encode(base, inbox, moved),
		"a changed inbox part":               encode(base, worker, changedInbox),
		"a second inbox part":                encode(base, worker, inbox, newInbox),
		"a new part beside the stored parts": encode(base, worker, inbox, func() contentkey.PartV2 { p := sealTo(fresh, "Mine"); p.Seq = 4; return p }()),
	} {
		if rec := put(sealed); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_parts") {
			t.Errorf("%s: %d %s, want 400 invalid_parts", name, rec.Code, rec.Body)
		}
	}
	skel, _ := splitEvent(t, "parts-2", "New")
	if rec := w.write(w.alice, calID, "parts-2", skel, encode(sealTo(fresh, "Mine")), "If-None-Match", "*"); rec.Code != http.StatusBadRequest {
		t.Errorf("a new event of a worker part alone: %d %s", rec.Code, rec.Body)
	}
	if got := w.objects(calID)[uid+".ics"]; string(got.Sealed) != string(kept) {
		t.Fatal("a refused write changed the entry")
	}

	// Unchanged they stay, beside a change of alice's own; and she may drop them.
	change := title("Planned")
	plain := change.Sealed
	change.Seq, change.Provenance, change.Sealed = 4, "client", nil
	mine, err := key.SealV2(org, change, uid, plain)
	if err != nil {
		t.Fatal(err)
	}
	if rec := put(encode(base, worker, inbox, mine)); rec.Code >= 300 {
		t.Fatalf("stored parts beside a change: %d %s", rec.Code, rec.Body)
	}
	if rec := put(encode(base)); rec.Code >= 300 {
		t.Fatalf("stored parts dropped: %d %s", rec.Code, rec.Body)
	}
	if rec := put(encode(base, worker)); rec.Code != http.StatusBadRequest {
		t.Fatalf("a dropped part came back: %d %s", rec.Code, rec.Body)
	}

	// The guests route stores through the same check.
	o := &store.CalendarObject{CalendarID: calID, Name: "parts-3.ics", Component: "VEVENT", UID: "parts-3", WriterID: w.alice.user.ID, FirstStart: time.Now().Unix()}
	skel, _ = splitEvent(t, "parts-3", "Guests")
	o.Data, o.Sealed = []byte(skel), encode(sealTo(fresh, "Mine"))
	if _, err := w.st.E2EE().PutGuestObject(w.ctx, w.env.org, o, "", nil, nil, store.OwnerLimits{}); err != store.ErrInvalidParts {
		t.Fatalf("a worker part with guests: %v, want ErrInvalidParts", err)
	}
}
