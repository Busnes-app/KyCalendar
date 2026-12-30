package api

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/mobile"
)

// The Android library against this server, from the sign-in on: the phone's key is registered, what the
// phone writes the browser reads, and the other way round, before and after a restart of the app.
func TestAndroidLibraryWrites(t *testing.T) {
	w := newExportWorld(t)
	web, handoff := w.signIn("alice", false)
	payload, u := w.enroll(web, handoff)
	calID, listID := CalendarIDForTest("cal-alice"), CalendarIDForTest("tasks-alice")

	const token = "phone-token"
	hash, now := crypto.SHA256Hex([]byte(token)), time.Now().UTC()
	if err := w.s.store.Sessions().CreateSession(t.Context(), &store.Session{TokenHash: hash, UserID: u.ID, CreatedAt: now,
		ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(store.NativeSessionTTL), Native: true}, u.Credentials()); err != nil {
		t.Fatal(err)
	}
	binding, err := w.s.webProofBinding(hash)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	public, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	// sign is what Android Keystore does with SHA256withECDSA.
	sign := func(s *mobile.ToSign, err error) []byte {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		d := sha256.Sum256(s.Message())
		sig, err := ecdsa.SignASN1(rand.Reader, key, d[:])
		if err != nil {
			t.Fatal(err)
		}
		out, err := s.Signed(sig)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	send := func(method, target string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		w.s.ServeHTTP(rec, r)
		return rec
	}
	partsOf := func(target string) int64 {
		t.Helper()
		var stored struct {
			Parts int64 `json:"parts_version"`
		}
		if err := json.Unmarshal(send("GET", target, nil, nil).Body.Bytes(), &stored); err != nil {
			t.Fatal(err)
		}
		return stored.Parts
	}
	write := func(want int, method, target string, e *mobile.SealedEntry, headers map[string]string) string {
		t.Helper()
		var body []byte
		if e != nil {
			parts := int64(0) // a new entry
			if headers["If-Match"] != "" {
				parts = partsOf(target)
			}
			body = toJSON(t, map[string]any{"skeleton": string(e.Skeleton()), "sealed": e.Sealed(), "expect_parts_version": parts})
		}
		path, query, _ := strings.Cut(target, "?")
		request := toJSON(t, map[string]string{"org": "org-a", "account": u.ID, "binding": binding, "method": method, "path": path, "query": query,
			"if_match": headers["If-Match"], "if_none_match": headers["If-None-Match"]})
		all := map[string]string{HeaderPhoneWriterProof: string(sign(mobile.WriteToSign(request, body, time.Now().UnixMilli())))}
		for k, v := range headers {
			all[k] = v
		}
		rec := send(method, target, body, all)
		if rec.Code != want {
			t.Fatalf("%s %s: %d %s", method, target, rec.Code, rec.Body)
		}
		return rec.Header().Get("ETag")
	}
	sealed := func(e *mobile.SealedEntry, err error) *mobile.SealedEntry {
		t.Helper()
		if err != nil || e == nil {
			t.Fatalf("sealing: %v %v", e, err)
		}
		return e
	}
	object := func(calendar, uid string) string {
		return "/api/e2ee/v1/calendars/" + calendar + "/objects/" + uid + ".ics"
	}
	served := func(target string) []byte {
		t.Helper()
		rec := send("GET", target, nil, nil)
		if rec.Code != 200 {
			t.Fatalf("GET %s: %d %s", target, rec.Code, rec.Body)
		}
		return rec.Body.Bytes()
	}
	// checked is the entry as the app hands it over: with what LateParts says at a first reading.
	checked := func(target string) []byte {
		t.Helper()
		item, err := clientcore.ParseItem(served(target))
		if err != nil {
			t.Fatal(err)
		}
		late, err := mobile.LateParts(toJSON(t, map[string]any{"Sealed": item.Sealed}))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(late, &item.Late); err != nil {
			t.Fatal(err)
		}
		return toJSON(t, item)
	}
	// title is what the browser reads there.
	title := func(calendar, uid string) any {
		t.Helper()
		_, cols := w.open(web, u, payload)
		var item clientcore.PersonalItem
		w.read(web, object(calendar, uid), &item)
		view, err := cols[calendar].ReadItem(item)
		if err != nil || view["editable"] != true {
			t.Fatalf("the browser reads %v: %v", view, err)
		}
		return view["title"]
	}

	snapshot, rows := w.served(web, u)
	account, err := mobile.UnlockAccountForWriting(snapshot, bytes.Clone(payload), binding, public, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	defer account.Close()
	body := sign(account.WriterRegistration())
	for range 2 { // the answer to the first may be lost
		if rec := send("POST", "/api/e2ee/v1/accounts/me/phone-writer", body, map[string]string{"Content-Type": "application/json"}); rec.Code != 200 {
			t.Fatalf("register: %d %s", rec.Code, rec.Body)
		}
	}
	calendars := map[string]*mobile.Calendar{}
	for _, row := range rows {
		if calendars[row.ID], err = account.OpenCalendar(toJSON(t, row)); err != nil {
			t.Fatal(err)
		}
		if why := calendars[row.ID].WriteRefusal(); why != "" {
			t.Fatalf("%s: %s", row.ID, why)
		}
	}
	kept, err := account.Keep(nil)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := kept.TakeKeys()
	if err != nil {
		t.Fatal(err)
	}

	event := func(title string) []byte {
		return []byte(`{"title":"` + title + `","location":"","description":"","start":"2026-12-14T09:00:00Z","end":"2026-12-14T09:15:00Z","all_day":false,"zone":"Europe/London","repeat":{"freq":"daily"}}`)
	}
	uid, at := mobile.NewUID(), time.Now().UnixMilli()
	etag := write(201, "PUT", object(calID, uid), sealed(calendars[calID].SealNewEvent(uid, event("One"), at)), map[string]string{"If-None-Match": "*"})
	if got := title(calID, uid); got != "One" {
		t.Fatalf("title %v", got)
	}

	// After a restart, with the same key.
	account.Close()
	again, err := mobile.OpenKept(snapshot, kept.Floor(), keys)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	for _, row := range rows {
		if calendars[row.ID], err = again.OpenCalendar(toJSON(t, row)); err != nil {
			t.Fatal(err)
		}
	}
	// The browser changes it, and the phone changes that.
	_, cols := w.open(web, u, payload)
	item, err := clientcore.ParseItem(served(object(calID, uid)))
	if err != nil {
		t.Fatal(err)
	}
	edited, err := cols[calID].SealEditEvent(item, []byte(`{"fields":`+string(event("Two"))+`,"scope":"all"}`), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	put := string(toJSON(t, map[string]any{"skeleton": string(edited.Skeleton), "sealed": edited.Sealed}))
	target := object(calID, uid)
	if rec := w.as(web, "PUT", target, put, "If-Match", etag, HeaderDeviceProof, w.proof(u, payload, w.binding(web), "PUT", target, put, etag)); rec.Code != 200 {
		t.Fatalf("the browser's change: %d %s", rec.Code, rec.Body)
	} else {
		item.Late = []int{} // it was checked, and none was late
		stale := sealed(calendars[calID].SealEditEvent(toJSON(t, item), []byte(`{"fields":`+string(event("Lost"))+`,"scope":"all"}`), at))
		write(412, "PUT", target, stale, map[string]string{"If-Match": etag})
		etag = rec.Header().Get("ETag")
	}
	etag = write(200, "PUT", target, sealed(calendars[calID].SealEditEvent(checked(target), []byte(`{"fields":`+string(event("Three"))+`,"scope":"all"}`), at)), map[string]string{"If-Match": etag})
	if got := title(calID, uid); got != "Three" {
		t.Fatalf("title %v", got)
	}
	etag = write(200, "PUT", target, sealed(calendars[calID].SealDeleteOccurrence(checked(target), "20261215T090000Z", at)), map[string]string{"If-Match": etag})
	write(204, "DELETE", fmt.Sprintf("%s?expect_parts_version=%d", target, partsOf(target)), nil, map[string]string{"If-Match": etag})

	task := mobile.NewUID()
	etag = write(201, "PUT", object(listID, task), sealed(calendars[listID].SealNewTask(task, []byte(`{"title":"Pay rent"}`), at)), map[string]string{"If-None-Match": "*"})
	write(200, "PUT", object(listID, task), sealed(calendars[listID].SealEditTask(checked(object(listID, task)), []byte(`{"title":"Pay the rent"}`), "Europe/London", at)), map[string]string{"If-Match": etag})
	if got := title(listID, task); got != "Pay the rent" {
		t.Fatalf("title %v", got)
	}
}

func toJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
