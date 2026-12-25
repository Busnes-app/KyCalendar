package api_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/kymessages"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/sso"
)

var p6MeetSecret = []byte("kymessages-pair-secret-0123456789abcdef")

// p6KyMessages records every room KyCalendar asks KyMessages for.
type p6KyMessages struct {
	mu   sync.Mutex
	puts []kymessages.PutRequest
	raw  [][]byte
	// closed makes every PUT answer that KyMessages closed the room.
	closed bool
}

func (f *p6KyMessages) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	if _, err := syncauth.Verify(p6MeetSecret, syncauth.FromRequest(r), b, syncauth.Options{}); err != nil {
		http.Error(w, `{"error":"x","code":"bad_signature"}`, http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.raw = append(f.raw, b)
	if r.Method != http.MethodPut {
		_, _ = io.WriteString(w, `{"outcome":"closed"}`)
		return
	}
	if f.closed {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"x","code":"closed"}`)
		return
	}
	var req kymessages.PutRequest
	_ = json.Unmarshal(b, &req)
	f.puts = append(f.puts, req)
	id := strings.TrimPrefix(r.URL.Path, kymessages.MeetPath)
	_, _ = io.WriteString(w, `{"member_url":"https://chat.example/#/room/!`+id+`:example","skipped_subs":[]}`)
}

// A sealed event's room (EE15): the switch rides the sealed write, KyMessages gets the generic
// title and never the event's, and the room link comes back as a meeting part under a worker key
// with the X-KY-ROOM marker; the event's own parts are untouched.
func TestE2EEP6MeetingRoomIsGenericAndSealed(t *testing.T) {
	w := newP6World(t)
	ctx := w.ctx
	km := &p6KyMessages{}
	ts := httptest.NewTLSServer(km)
	t.Cleanup(ts.Close)
	api.SetKyMessagesForTest(w.srv, ts.URL, p6MeetSecret, ts.Client())
	const binding = "kyidentity https://id.example"
	api.SetSignInForTest(w.srv, &sso.Provider{Kind: sso.KindKyIdentity, Binding: binding})
	q := `UPDATE users SET sso_provider = 'kysignon', sso_subject = 'alice-sub', sso_issuer = '` + binding + `' WHERE id = '` + w.alice.user.ID + `'`
	if _, err := w.raw().ExecContext(ctx, q); err != nil {
		t.Fatal(err)
	}

	const uid = "meet-1@example.com"
	calID := api.CalendarIDForTest("cal_p6_meet")
	ck := w.createFeedCalendar(w.alice, calID, "Work", "")
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261201T000000Z\r\n" +
		"DTSTART:20301215T090000Z\r\nDTEND:20301215T100000Z\r\nSUMMARY:MARKER-MEETING-TITLE\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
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
	own, _ := contentkey.EncodePartsV2([]contentkey.PartV2{p})
	path := "/api/e2ee/v1/calendars/" + calID + "/objects/meet-1.ics"
	if rec := e2eeReq(t, w.srv, w.bob.sess, "PUT", "/api/e2ee/v1/calendars/"+calID+"/objects/x.ics",
		map[string]any{"skeleton": string(skel), "sealed": own, "meeting": true}, withHeader(w.bob.proof("PUT", "/api/e2ee/v1/calendars/"+calID+"/objects/x.ics"), "If-None-Match", "*")); rec.Code == http.StatusCreated {
		t.Fatal("another account switched a meeting on in alice's calendar")
	}
	// No client opens an event with a room link yet, so a hosted server takes none.
	if rec := e2eeReq(t, w.srv, w.alice.sess, "PUT", path, map[string]any{"skeleton": string(skel), "sealed": own, "meeting": true},
		withHeader(w.alice.proof("PUT", path), "If-None-Match", "*")); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "not_available") || len(w.objects(calID)) != 0 {
		t.Fatalf("a hosted event took a meeting: %d %s", rec.Code, rec.Body.String())
	}
	api.AllowSealedMeetingsForTest(w.srv)
	if rec := e2eeReq(t, w.srv, w.alice.sess, "PUT", path, map[string]any{"skeleton": string(skel), "sealed": own, "meeting": true},
		withHeader(w.alice.proof("PUT", path), "If-None-Match", "*")); rec.Code != http.StatusCreated {
		t.Fatalf("sealed PUT with a meeting: %d %s", rec.Code, rec.Body.String())
	}
	// A calendar awaiting rotation refuses the link's write: the meeting stays due and the next
	// pass writes the link without asking KyMessages again.
	exec := func(q string) {
		t.Helper()
		if _, err := w.raw().ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE calendars SET rotate_required = TRUE WHERE id = '` + calID + `'`)
	logs := captureLog(t)
	w.srv.SyncMeetings(ctx)
	if o := w.objects(calID)["meet-1.ics"]; strings.Contains(string(o.Data), "X-KY-ROOM") {
		t.Fatal("a link was written into a calendar awaiting rotation")
	}
	// The failure is diagnosable from the operation alone.
	if strings.Contains(logs.String(), "meet-1.ics") || !strings.Contains(logs.String(), "[KYMESSAGES] sealed meeting link failed at write\n") {
		t.Fatal("expected a stage-only sealed meeting failure log")
	}
	var lastErr string
	var due bool
	if err := w.raw().QueryRowContext(ctx, `SELECT last_error, rev > done_rev FROM video_meetings`).Scan(&lastErr, &due); err != nil || lastErr != "link_unwritten" || !due {
		t.Fatalf("a link the store refused: last_error %q, due %v, %v", lastErr, due, err)
	}
	exec(`UPDATE calendars SET rotate_required = FALSE WHERE id = '` + calID + `'`)
	exec(`UPDATE video_meetings SET next_attempt_at = created_at`)
	w.srv.SyncMeetings(ctx)

	km.mu.Lock()
	puts, raws := km.puts, km.raw
	km.mu.Unlock()
	if len(puts) != 1 || puts[0].Title != "Meeting" {
		t.Fatalf("KyMessages rooms %+v: want one titled Meeting", puts)
	}
	for _, b := range raws {
		if bytes.Contains(b, []byte("MARKER-MEETING")) {
			t.Fatal("the event's title reached KyMessages")
		}
	}

	o := w.objects(calID)["meet-1.ics"]
	if o == nil || !strings.Contains(string(o.Data), "X-KY-ROOM:https://chat.example/#/room/!") {
		t.Fatalf("no room marker on the skeleton:\n%s", o.Data)
	}
	parts, err := contentkey.DecodePartsV2(o.Sealed)
	if err != nil || len(parts) != 2 || !bytes.Equal(must2(contentkey.EncodePartsV2(parts[:1])), own) {
		t.Fatalf("parts after the link: %d %v (the event's own part must stay first and unchanged)", len(parts), err)
	}
	mp := parts[1]
	if mp.Kind != contentkey.PartPatch || mp.Ref != contentkey.RefWorker || mp.Provenance != "meeting" || !mp.Untrusted() || mp.KeyVersion != 1 {
		t.Fatalf("meeting part %+v", mp)
	}
	rec := e2eeReq(t, w.srv, w.alice.sess, "GET", path, nil, nil)
	var view p6Object
	_ = json.Unmarshal(rec.Body.Bytes(), &view)
	pt, err := ck.OpenV2(string(w.env.org), mp, uid, func(id string) ([]byte, error) {
		for _, k := range view.WorkerKeys {
			if k.ID == id {
				return k.Wrapped, nil
			}
		}
		return nil, errors.New("no wrap")
	})
	if err != nil {
		t.Fatalf("opening the meeting part: %v", err)
	}
	ops, err := skeleton.DecodePatchV2(pt)
	if err != nil || len(ops) != 1 || ops[0].Op != "conference" || !strings.HasPrefix(ops[0].URL, "https://chat.example/#/room/!") {
		t.Fatalf("meeting patch %+v %v", ops, err)
	}
	// A second pass with nothing changed writes nothing more.
	etag := o.ETag
	w.srv.SyncMeetings(ctx)
	if again := w.objects(calID)["meet-1.ics"]; again.ETag != etag {
		t.Fatal("an unchanged room rewrote the event")
	}

	// KyMessages closes the room: the link part and the marker go, nothing new is sealed, and the
	// event's own part stays as it was.
	km.mu.Lock()
	km.closed = true
	km.mu.Unlock()
	exec(`UPDATE video_meetings SET rev = rev + 1, attempts = 0, synced = ''`)
	// A removal the store refuses keeps the meeting open and due.
	exec(`UPDATE calendars SET rotate_required = TRUE WHERE id = '` + calID + `'`)
	w.srv.SyncMeetings(ctx)
	if o := w.objects(calID)["meet-1.ics"]; !strings.Contains(string(o.Data), "X-KY-ROOM") {
		t.Fatal("the marker went though the write was refused")
	}
	var state string
	if err := w.raw().QueryRowContext(ctx, `SELECT state, last_error, rev > done_rev FROM video_meetings`).Scan(&state, &lastErr, &due); err != nil ||
		state != "open" || lastErr != "link_unwritten" || !due {
		t.Fatalf("a refused removal: state %q, last_error %q, due %v, %v", state, lastErr, due, err)
	}
	exec(`UPDATE calendars SET rotate_required = FALSE WHERE id = '` + calID + `'`)
	exec(`UPDATE video_meetings SET next_attempt_at = created_at`)
	w.srv.SyncMeetings(ctx)
	if err := w.raw().QueryRowContext(ctx, `SELECT state FROM video_meetings`).Scan(&state); err != nil || state != "closed" {
		t.Fatalf("meeting state %q after the room closed: %v", state, err)
	}
	shut := w.objects(calID)["meet-1.ics"]
	if shut == nil || shut.ETag == etag || strings.Contains(string(shut.Data), "X-KY-ROOM") {
		t.Fatalf("a closed room's marker stayed:\n%s", shut.Data)
	}
	if !bytes.Equal(shut.Sealed, own) {
		t.Fatal("closing the room left anything but the event's own part")
	}
	w.noMarker("MARKER-MEETING")
}

func must2(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

func withHeader(h map[string]string, name, value string) map[string]string {
	h[name] = value
	return h
}
