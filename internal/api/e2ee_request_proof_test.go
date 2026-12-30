package api_test

import (
	"bytes"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// sentRequest is a write as it goes out.
type sentRequest struct {
	method, path, query, body string
	ifMatch, ifNoneMatch      []string
}

func (r sentRequest) signed(c *p4Client) contentkey.DeviceRequest {
	return contentkey.DeviceRequest{Org: string(c.env.org), Account: c.user.ID, Device: c.dev.DeviceID, Binding: c.sess.tokenHash,
		Method: r.method, Path: r.path, Query: r.query, IfMatch: strings.Join(r.ifMatch, ""), IfNoneMatch: strings.Join(r.ifNoneMatch, ""),
		Body: sha256.Sum256([]byte(r.body)), TS: time.Now().Unix(), Nonce: uuid.NewString()}
}

func (r sentRequest) send(c *p4Client, proof string) *httptest.ResponseRecorder {
	target := r.path
	if r.query != "" {
		target += "?" + r.query
	}
	req := httptest.NewRequest(r.method, target, strings.NewReader(r.body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: c.sess.token})
	req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: c.sess.csrf})
	req.Header.Set(auth.HeaderCSRF, c.sess.csrf)
	req.Header["If-Match"], req.Header["If-None-Match"] = r.ifMatch, r.ifNoneMatch
	req.Header.Set(api.HeaderDeviceProof, proof)
	w := httptest.NewRecorder()
	c.env.srv.ServeHTTP(w, req)
	return w
}

// A proof is good for the one request it was made for: with any part of it changed on the way, nothing is
// stored, and the request itself still passes afterwards.
func TestDeviceProofCoversTheWholeRequest(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("whole-request")
	key := w.createFeedCalendar(w.alice, calID, "Mine", "")
	name := func(text string) string {
		meta, err := key.SealCalendarMeta(string(w.env.org), text, "")
		if err != nil {
			t.Fatal(err)
		}
		return jsonOf(t, map[string]any{"sealed_metadata": meta})
	}
	path, metaPath := objectPath(calID, "e1.ics"), "/api/e2ee/v1/calendars/"+calID+"/metadata"
	proof := func(r sentRequest) string { return deviceProofHeader(t, w.alice.dev.DeviceSign, r.signed(w.alice)) }
	stored := func() (out []byte) {
		t.Helper()
		cal, err := w.st.Calendars().GetCalendarByID(w.ctx, calID)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, cal.SealedMetadata...)
		for _, n := range []string{"e1.ics", "e2.ics"} {
			if o := w.objects(calID)[n]; o != nil {
				out = append(out, n+o.ETag...)
			}
		}
		return out
	}

	create := sentRequest{method: "PUT", path: path, body: w.eventBody(key, "e1", "one", 0), ifNoneMatch: []string{"*"}}
	changes := func(r sentRequest, edits map[string]func(*sentRequest)) {
		t.Helper()
		good, before := proof(r), stored()
		for what, edit := range edits {
			changed := r
			edit(&changed)
			wantCode(t, r.method+" "+r.path+", another "+what, changed.send(w.alice, good), http.StatusUnauthorized, "bad_device_proof")
			if !bytes.Equal(stored(), before) {
				t.Fatalf("%s %s, another %s: something was stored", r.method, r.path, what)
			}
		}
		if rec := r.send(w.alice, good); rec.Code/100 != 2 {
			t.Fatalf("%s %s unchanged: %d %s", r.method, r.path, rec.Code, rec.Body.String())
		}
		if bytes.Equal(stored(), before) {
			t.Fatalf("%s %s unchanged stored nothing", r.method, r.path)
		}
	}
	otherEntry := func(r *sentRequest) { r.path = objectPath(calID, "e2.ics") }
	query := func(q string) func(*sentRequest) { return func(r *sentRequest) { r.query = q } }
	match := func(v ...string) func(*sentRequest) { return func(r *sentRequest) { r.ifMatch = v } }
	noneMatch := func(v ...string) func(*sentRequest) { return func(r *sentRequest) { r.ifNoneMatch = v } }
	body := func(b string) func(*sentRequest) { return func(r *sentRequest) { r.body = b } }

	changes(create, map[string]func(*sentRequest){
		"path": otherEntry, "query": query("x=1"), "body": body(w.eventBody(key, "e1", "two", 0)),
		"If-None-Match (none)": noneMatch(), "If-None-Match (a second)": noneMatch("*", "*"), "If-Match (added)": match("*"),
	})
	etag := w.objects(calID)["e1.ics"].ETag
	replace := sentRequest{method: "PUT", path: path, body: w.eventBody(key, "e1", "two", 1), ifMatch: []string{etag}}
	changes(replace, map[string]func(*sentRequest){
		"method": func(r *sentRequest) { r.method = "DELETE" }, "path": otherEntry, "body": body(w.eventBody(key, "e1", "three", 1)),
		"expect_parts_version": body(strings.Replace(replace.body, `"expect_parts_version":1`, `"expect_parts_version":2`, 1)),
		"If-Match":             match("*"), "If-Match (none)": match(), "If-Match (a second)": match(etag, "*"), "If-None-Match (added)": noneMatch("*"),
	})
	changes(sentRequest{method: "PUT", path: metaPath, body: name("Renamed")}, map[string]func(*sentRequest){
		"path": otherEntry, "body": body(name("Another")), "query": query("x=1"),
	})
	etag = w.objects(calID)["e1.ics"].ETag
	remove := sentRequest{method: "DELETE", path: path, query: "expect_parts_version=2", ifMatch: []string{etag}}
	changes(remove, map[string]func(*sentRequest){
		"method": func(r *sentRequest) { r.method = "PUT" }, "path": otherEntry, "If-Match": match("*"), "body": body("{}"),
		"expect_parts_version": query("expect_parts_version=3"), "expect_parts_version (none)": query(""),
	})
}

// Two values of a precondition are refused even when the first one was signed: a handler reads only that one.
func TestDeviceProofRefusesASecondPrecondition(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("second-precondition")
	key := w.createFeedCalendar(w.alice, calID, "Mine", "")
	r := sentRequest{method: "PUT", path: objectPath(calID, "e1.ics"), body: w.eventBody(key, "e1", "one", 0), ifNoneMatch: []string{"*"}}
	proof := deviceProofHeader(t, w.alice.dev.DeviceSign, r.signed(w.alice))
	twice := r
	twice.ifNoneMatch = []string{"*", `"x"`}
	wantCode(t, "a second If-None-Match", twice.send(w.alice, proof), http.StatusUnauthorized, "bad_device_proof")
	wantCode(t, "one If-None-Match", r.send(w.alice, proof), http.StatusCreated, "")
}

// former is the proof an open page of the version before makes for r.
func (r sentRequest) former(c *p4Client) string {
	c.env.t.Helper()
	s := r.signed(c)
	sig, err := c.dev.DeviceSign.Sign("kycalendar/e2ee/v2/dpop", e2eeBindFields([]byte(s.Org), []byte(s.Account), []byte(s.Device),
		[]byte(s.Method), []byte(s.Path), []byte(s.Binding), []byte(jsonOf(c.env.t, s.TS)), []byte(s.Nonce)))
	if err != nil {
		c.env.t.Fatal(err)
	}
	return encodeProof(c.env.t, s, sig)
}

// Every route takes the proof of today and no other. A page that was open during the update gets one answer
// everywhere, which tells it to reload, and no handler runs.
func TestFormerDeviceProofIsToldToReloadOnEveryRoute(t *testing.T) {
	hosted, single := newP6World(t), newP4Env(t)
	calID := api.CalendarIDForTest("every-route")
	hosted.createFeedCalendar(hosted.alice, calID, "Mine", "")
	for name, c := range map[string]*p4Client{"multi-tenant": hosted.alice, "single-tenant": single.enroll("u_every", "every@example.com", "user")} {
		fill := strings.NewReplacer("{userId}", c.user.ID, "{slotId}", "slot-x", "{version}", "1", "{name}", "e1.ics", "{id}", calID)
		seen := map[string]bool{}
		for _, pattern := range api.RoutesForTest(c.env.srv) {
			method, path, _ := strings.Cut(pattern, " ")
			if !strings.HasPrefix(path, "/api/e2ee/v1/") {
				continue
			}
			kind := "pins"
			if !strings.Contains(path, "/accounts/") {
				kind = "grant"
			}
			r := sentRequest{method: method, path: strings.ReplaceAll(fill.Replace(path), "{kind}", kind)}
			if method != "GET" {
				r.body = "{}"
			}
			wantCode(t, name+", former proof: "+pattern, r.send(c, r.former(c)), http.StatusUnauthorized, "reload_required")
			rec := r.send(c, deviceProofHeader(t, c.dev.DeviceSign, r.signed(c)))
			if b := rec.Body.String(); strings.Contains(b, "reload_required") || strings.Contains(b, "bad_device_proof") {
				t.Errorf("%s, proof of today: %s: %d %s", name, pattern, rec.Code, b)
			}
			seen[pattern] = true
		}
		if len(seen) < 25 || !seen["PUT /api/e2ee/v1/calendars/{id}/objects/{name}"] || !seen["POST /api/e2ee/v1/accounts/me/reset"] {
			t.Errorf("%s: only %d routes were tried", name, len(seen))
		}
	}
}

// A proof under the label used before isn't taken any more, over whatever fields.
func TestDeviceProofOfTheFormerFormatIsRefused(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("former-proof")
	key := w.createFeedCalendar(w.alice, calID, "Mine", "")
	r := sentRequest{method: "PUT", path: objectPath(calID, "e1.ics"), body: w.eventBody(key, "e1", "one", 0), ifNoneMatch: []string{"*"}}
	wantCode(t, "former label and fields", r.send(w.alice, r.former(w.alice)), http.StatusUnauthorized, "reload_required")
	s := r.signed(w.alice)
	former := e2eeBindFields([]byte(s.Org), []byte(s.Account), []byte(s.Device), []byte(s.Method), []byte(s.Path), []byte(s.Binding),
		[]byte(jsonOf(t, s.TS)), []byte(s.Nonce))
	for name, c := range map[string]struct {
		label string
		msg   []byte
	}{
		"former label, all the parts": {"kycalendar/e2ee/v2/dpop", s.Message()},
		"former fields, this label":   {contentkey.DeviceProofLabel, former},
	} {
		sig, err := w.alice.dev.DeviceSign.Sign(c.label, c.msg)
		if err != nil {
			t.Fatal(err)
		}
		wantCode(t, name, r.send(w.alice, encodeProof(t, s, sig)), http.StatusUnauthorized, "bad_device_proof")
	}
	if len(w.objects(calID)) != 0 {
		t.Error("something was stored")
	}
	wantCode(t, "this format", r.send(w.alice, deviceProofHeader(t, w.alice.dev.DeviceSign, s)), http.StatusCreated, "")
}

// The body is read once for the proof, within the bound that holds everywhere.
func TestDeviceProofBodyBound(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("proof-body")
	w.createFeedCalendar(w.alice, calID, "Mine", "")
	r := sentRequest{method: "PUT", path: objectPath(calID, "e1.ics"), body: strings.Repeat(" ", 2<<20+1), ifNoneMatch: []string{"*"}}
	wantCode(t, "a body over the bound", r.send(w.alice, deviceProofHeader(t, w.alice.dev.DeviceSign, r.signed(w.alice))), http.StatusRequestEntityTooLarge, "too_large")
}
