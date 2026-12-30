package api_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// phone is a native session of c with a key of its own, as the Android app has after a sign-in.
type phone struct {
	w       *p6World
	c       *p4Client
	token   string
	hash    string
	binding string
	key     *ecdsa.PrivateKey
}

// newPhone signs c in on a phone, issued ago.
func (w *p6World) newPhone(c *p4Client, ago time.Duration) *phone {
	w.t.Helper()
	p := &phone{w: w, c: c, token: "phone-" + uuid.NewString()}
	p.hash = crypto.SHA256Hex([]byte(p.token))
	p.binding = crypto.ComputeHMACSHA256([]byte("kycalendar-web-keyring-proof/v1\x00"+p.hash), w.env.cfg.Security.SessionSecret)
	now := time.Now().UTC()
	// CreatedAt is the sign-in at KyIdentity, which may be long past.
	if err := w.st.Sessions().CreateSession(w.ctx, &store.Session{TokenHash: p.hash, UserID: c.user.ID, CreatedAt: now.Add(-5 * time.Hour),
		ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(store.NativeSessionTTL - ago), Native: true}, c.user.Credentials()); err != nil {
		w.t.Fatal(err)
	}
	p.key = newP256(w.t)
	return p
}

func newP256(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func p256Public(t *testing.T, k *ecdsa.PrivateKey) []byte {
	t.Helper()
	b, err := k.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func p256Sign(t *testing.T, k *ecdsa.PrivateKey, msg []byte) []byte {
	t.Helper()
	d := sha256.Sum256(msg)
	sig, err := ecdsa.SignASN1(rand.Reader, k, d[:])
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func (p *phone) send(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	p.w.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	signDraft(p.w.t, req)
	rec := httptest.NewRecorder()
	p.w.srv.ServeHTTP(rec, req)
	return rec
}

// registration is the body the phone registers with, edit changing what both keys sign.
func (p *phone) registration(edit func(*contentkey.PhoneWriterRegistration)) map[string]any {
	p.w.t.Helper()
	r := contentkey.PhoneWriterRegistration{Org: string(p.w.env.org), Account: p.c.user.ID, SignerDevice: p.c.dev.DeviceID, Binding: p.binding,
		PublicKey: p256Public(p.w.t, p.key), TS: time.Now().Unix(), Nonce: uuid.NewString()}
	if edit != nil {
		edit(&r)
	}
	endorsed, err := r.Endorse(p.c.dev.DeviceSign)
	if err != nil {
		p.w.t.Fatal(err)
	}
	return map[string]any{"public_key": r.PublicKey, "signer_device": r.SignerDevice, "ts": r.TS, "nonce": r.Nonce,
		"signer_signature": endorsed, "signature": p256Sign(p.w.t, p.key, r.ToSign())}
}

const phoneWriterPath = "/api/e2ee/v1/accounts/me/phone-writer"

func (p *phone) register(body map[string]any) *httptest.ResponseRecorder {
	p.w.t.Helper()
	return p.send("POST", phoneWriterPath, jsonOf(p.w.t, body), nil)
}

func (p *phone) mustRegister() {
	p.w.t.Helper()
	wantCode(p.w.t, "register", p.register(p.registration(nil)), http.StatusOK, "")
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// proof signs a request; edit changes what is signed, not what is sent.
func (p *phone) proof(method, path, body string, headers map[string]string, edit func(*contentkey.PhoneWrite)) string {
	p.w.t.Helper()
	path, query, _ := strings.Cut(path, "?")
	m := contentkey.PhoneWrite{Org: string(p.w.env.org), Account: p.c.user.ID, Binding: p.binding, Method: method, Path: path, Query: query,
		IfMatch: headers["If-Match"], IfNoneMatch: headers["If-None-Match"], Body: sha256.Sum256([]byte(body)), TS: time.Now().Unix(), Nonce: uuid.NewString()}
	if edit != nil {
		edit(&m)
	}
	return base64.RawURLEncoding.EncodeToString([]byte(jsonOf(p.w.t, map[string]any{"ts": m.TS, "nonce": m.Nonce, "sig": p256Sign(p.w.t, p.key, m.ToSign())})))
}

func (p *phone) write(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	p.w.t.Helper()
	h := map[string]string{api.HeaderPhoneWriterProof: p.proof(method, path, body, headers, nil)}
	for k, v := range headers {
		h[k] = v
	}
	return p.send(method, path, body, h)
}

// delete goes to the store past the handler, as the phone's verified write.
func (p *phone) delete(calID, name string, base store.PhoneBase) error {
	p.w.t.Helper()
	st, err := p.w.st.E2EE().AccountAuthState(p.w.ctx, p.w.env.org, p.c.user.ID, p.c.dev.DeviceID)
	if err != nil {
		p.w.t.Fatal(err)
	}
	by := store.PhoneWriteAuth{SessionID: p.hash, UserID: p.c.user.ID, SignerDevice: p.c.dev.DeviceID, Verified: st}
	return p.w.st.E2EE().DeletePhoneObject(p.w.ctx, p.w.env.org, by, calID, name, base, nil)
}

func wantCode(t *testing.T, what string, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var got struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != status || got.Code != code {
		t.Fatalf("%s: %d %s, want %d %q", what, rec.Code, rec.Body.String(), status, code)
	}
}

func objectPath(calID, name string) string {
	return "/api/e2ee/v1/calendars/" + calID + "/objects/" + name
}

// eventBody makes an entry, or changes one that has partsVersion.
func (w *p6World) eventBody(key *contentkey.CalendarKey, uid, title string, partsVersion int64) string {
	w.t.Helper()
	skel, sealed := sealEvent(w.t, string(w.env.org), key, uid, title)
	return jsonOf(w.t, map[string]any{"skeleton": skel, "sealed": sealed, "expect_parts_version": partsVersion})
}

// baseOf is the version a write's answer names.
func baseOf(t *testing.T, rec *httptest.ResponseRecorder) store.PhoneBase {
	t.Helper()
	var got struct {
		ETag  string `json:"etag"`
		Parts int64  `json:"parts_version"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.ETag == "" || got.Parts == 0 {
		t.Fatalf("no version in %s: %v", rec.Body.String(), err)
	}
	return store.PhoneBase{ETag: got.ETag, PartsVersion: got.Parts}
}

func deletePath(path string, b store.PhoneBase) string {
	return path + "?expect_parts_version=" + strconv.FormatInt(b.PartsVersion, 10)
}

var newEntry = map[string]string{"If-None-Match": "*"}

func TestPhoneWriterWritesItsOwnCalendar(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("phone-own")
	key := w.createFeedCalendar(w.alice, calID, "Mine", "")
	p := w.newPhone(w.alice, 0)
	path := objectPath(calID, "e1.ics")

	wantCode(t, "before the registration", p.write("PUT", path, w.eventBody(key, "e1", "one", 0), newEntry), http.StatusForbidden, "phone_writer_inactive")
	reg := p.registration(nil)
	wantCode(t, "register", p.register(reg), http.StatusOK, "")
	wantCode(t, "the same registration again", p.register(reg), http.StatusOK, "")

	created := p.write("PUT", path, w.eventBody(key, "e1", "one", 0), newEntry)
	wantCode(t, "create", created, http.StatusCreated, "")
	first := baseOf(t, created)
	if created.Header().Get("ETag") != first.ETag {
		t.Fatalf("ETag %q, body %q", created.Header().Get("ETag"), first.ETag)
	}
	etag := first.ETag
	wantCode(t, "create it twice", p.write("PUT", path, w.eventBody(key, "e1", "one", 0), newEntry), http.StatusPreconditionFailed, "conflict")
	changed := p.write("PUT", path, w.eventBody(key, "e1", "two", first.PartsVersion), map[string]string{"If-Match": etag})
	wantCode(t, "change", changed, http.StatusOK, "")
	now := baseOf(t, changed)
	wantCode(t, "change an old copy", p.write("PUT", path, w.eventBody(key, "e1", "three", now.PartsVersion), map[string]string{"If-Match": etag}), http.StatusPreconditionFailed, "conflict")
	wantCode(t, "change old parts", p.write("PUT", path, w.eventBody(key, "e1", "three", now.PartsVersion+1), map[string]string{"If-Match": now.ETag}), http.StatusPreconditionFailed, "conflict")
	wantCode(t, "delete an old copy", p.write("DELETE", deletePath(path, now), "", map[string]string{"If-Match": etag}), http.StatusPreconditionFailed, "conflict")
	wantCode(t, "delete old parts", p.write("DELETE", path+"?expect_parts_version=99", "", map[string]string{"If-Match": now.ETag}), http.StatusPreconditionFailed, "conflict")
	wantCode(t, "delete", p.write("DELETE", deletePath(path, now), "", map[string]string{"If-Match": now.ETag}), http.StatusNoContent, "")
	if n := len(w.objects(calID)); n != 0 {
		t.Fatalf("%d entries left", n)
	}
}

func TestPhoneWriterRegistrationIsRefused(t *testing.T) {
	w := newP6World(t)
	bad := func(edit func(p *phone, body map[string]any)) func(*phone) *httptest.ResponseRecorder {
		return func(p *phone) *httptest.ResponseRecorder {
			body := p.registration(nil)
			edit(p, body)
			return p.register(body)
		}
	}
	signed := func(edit func(*contentkey.PhoneWriterRegistration)) func(*phone) *httptest.ResponseRecorder {
		return func(p *phone) *httptest.ResponseRecorder { return p.register(p.registration(edit)) }
	}
	for _, tc := range []struct {
		name   string
		ago    time.Duration
		do     func(*phone) *httptest.ResponseRecorder
		status int
		code   string
	}{
		{"just in time", 9 * time.Minute, signed(nil), 200, ""},
		{"too long after the sign-in", 11 * time.Minute, signed(nil), 403, "phone_writer_late"},
		{"an old time", 0, signed(func(r *contentkey.PhoneWriterRegistration) { r.TS -= 90 }), 401, "bad_writer_proof"},
		{"a future time", 0, signed(func(r *contentkey.PhoneWriterRegistration) { r.TS += 90 }), 401, "bad_writer_proof"},
		{"a short nonce", 0, signed(func(r *contentkey.PhoneWriterRegistration) { r.Nonce = "short" }), 401, "bad_writer_proof"},
		{"another session's binding", 0, signed(func(r *contentkey.PhoneWriterRegistration) { r.Binding = "other" }), 401, "bad_writer_proof"},
		{"another account", 0, signed(func(r *contentkey.PhoneWriterRegistration) { r.Account = w.bob.user.ID }), 401, "bad_writer_proof"},
		{"a device the account doesn't have", 0, signed(func(r *contentkey.PhoneWriterRegistration) { r.SignerDevice = w.bob.dev.DeviceID }), 403, "phone_writer_inactive"},
		{"no endorsement", 0, bad(func(_ *phone, b map[string]any) { b["signer_signature"] = b["signature"] }), 401, "bad_writer_proof"},
		{"another's endorsement", 0, func(p *phone) *httptest.ResponseRecorder {
			mine := *p.c
			mine.dev = &contentkey.VerifiedDevice{DeviceID: p.c.dev.DeviceID, DeviceSign: w.bob.dev.DeviceSign}
			other := *p
			other.c = &mine
			return p.register(other.registration(nil))
		}, 401, "bad_writer_proof"},
		{"no proof of the key", 0, bad(func(p *phone, b map[string]any) { b["signature"] = p256Sign(w.t, newP256(w.t), []byte("x")) }), 401, "bad_writer_proof"},
		{"an unknown field", 0, bad(func(_ *phone, b map[string]any) { b["scope"] = "all" }), 400, "bad_body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := w.newPhone(w.alice, tc.ago)
			wantCode(t, tc.name, tc.do(p), tc.status, tc.code)
			if _, err := w.st.E2EE().PhoneWriterOf(w.ctx, p.hash); (err == nil) != (tc.status == 200) {
				t.Fatalf("stored writer: %v", err)
			}
		})
	}

	p := w.newPhone(w.alice, 0)
	p.mustRegister()
	p.key = newP256(t)
	wantCode(t, "a second key", p.register(p.registration(nil)), http.StatusConflict, "phone_writer_taken")

	// Only the web's signer vouches for a phone.
	for kind, want := range map[string]int{contentkey.ClientWebKeyring: http.StatusOK, "bridge": http.StatusForbidden} {
		u := &store.User{ID: "u_" + kind, Username: kind, Email: kind + "@example.test", Role: "user", Status: "active", OrgID: w.env.org}
		if err := w.st.Users().CreateUser(w.ctx, u); err != nil {
			t.Fatal(err)
		}
		c := &p4Client{env: w.env, user: u, sess: makeE2EESession(t, w.st, w.env.cfg, u)}
		c.dev = &contentkey.VerifiedDevice{DeviceID: "d1", DeviceSign: seedProofDevice(t, w.st, c.sess, "d1", kind)}
		if err := w.st.E2EE().CreateAccountKeySlot(w.ctx, w.env.org, store.E2EEKeySlot{UserID: u.ID, SlotID: "keyring", Kind: "keyring", Wrapped: []byte("sealed")}); err != nil {
			t.Fatal(err)
		}
		signer := w.newPhone(c, 0)
		wantCode(t, "a signer of kind "+kind, signer.register(signer.registration(nil)), want, map[int]string{http.StatusForbidden: "phone_writer_inactive"}[want])
	}

	// A browser's session has no phone, whatever it signs.
	web := w.newPhone(w.alice, 0)
	rec := e2eeReq(t, w.srv, w.alice.sess, "POST", phoneWriterPath, web.registration(nil), nil)
	wantCode(t, "a browser session", rec, http.StatusForbidden, "phone_writer_scope")
}

// Each part of the request that decides what is stored is signed.
func TestPhoneWriteProofCoversTheRequest(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("phone-proof")
	key := w.createFeedCalendar(w.alice, calID, "Mine", "")
	p := w.newPhone(w.alice, 0)
	p.mustRegister()
	path, body := objectPath(calID, "e1.ics"), w.eventBody(key, "e1", "one", 0)
	for name, edit := range map[string]func(*contentkey.PhoneWrite){
		"org":           func(m *contentkey.PhoneWrite) { m.Org = "org-b" },
		"account":       func(m *contentkey.PhoneWrite) { m.Account = w.bob.user.ID },
		"session":       func(m *contentkey.PhoneWrite) { m.Binding = "other" },
		"method":        func(m *contentkey.PhoneWrite) { m.Method = "DELETE" },
		"path":          func(m *contentkey.PhoneWrite) { m.Path = objectPath(calID, "e2.ics") },
		"query":         func(m *contentkey.PhoneWrite) { m.Query = "a=b" },
		"If-Match":      func(m *contentkey.PhoneWrite) { m.IfMatch = "x" },
		"If-None-Match": func(m *contentkey.PhoneWrite) { m.IfNoneMatch = "" },
		"body":          func(m *contentkey.PhoneWrite) { m.Body[0] ^= 1 },
		"old time":      func(m *contentkey.PhoneWrite) { m.TS -= 90 },
		"future time":   func(m *contentkey.PhoneWrite) { m.TS += 90 },
		"short nonce":   func(m *contentkey.PhoneWrite) { m.Nonce = "short" },
	} {
		h := map[string]string{"If-None-Match": "*", api.HeaderPhoneWriterProof: p.proof("PUT", path, body, newEntry, edit)}
		wantCode(t, name, p.send("PUT", path, body, h), http.StatusUnauthorized, "bad_writer_proof")
	}
	// No other phone's key, and no other session of the same person.
	other := w.newPhone(w.alice, 0)
	other.mustRegister()
	h := map[string]string{"If-None-Match": "*", api.HeaderPhoneWriterProof: other.proof("PUT", path, body, newEntry, nil)}
	wantCode(t, "another phone's proof", p.send("PUT", path, body, h), http.StatusUnauthorized, "bad_writer_proof")
	if n := len(w.objects(calID)); n != 0 {
		t.Fatalf("%d entries stored", n)
	}

	h = map[string]string{"If-None-Match": "*", api.HeaderPhoneWriterProof: p.proof("PUT", path, body, newEntry, nil)}
	wantCode(t, "the signed request", p.send("PUT", path, body, h), http.StatusCreated, "")
	wantCode(t, "the same proof again", p.send("PUT", path, body, h), http.StatusUnauthorized, "bad_writer_proof")
	big := `{"skeleton":"` + strings.Repeat("a", 2<<20) + `"}`
	wantCode(t, "a body over the limit", p.write("PUT", path, big, newEntry), http.StatusRequestEntityTooLarge, "too_large")
}

// The proof opens the two object routes only, and only for the native session it belongs to.
func TestPhoneWriteProofOpensNothingElse(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("phone-routes")
	key := w.createFeedCalendar(w.alice, calID, "Mine", "")
	p := w.newPhone(w.alice, 0)
	p.mustRegister()
	n := 0
	for route := range api.HostedRouteAllowlistForTest() {
		method, pattern, _ := strings.Cut(route, " ")
		if !strings.HasPrefix(pattern, "/api/e2ee/v1/") {
			continue
		}
		path := strings.NewReplacer("{id}", calID, "{name}", "e1.ics", "{kind}", "device", "{slotId}", "keyring", "{version}", "1", "{userId}", w.alice.user.ID).Replace(pattern)
		if pattern == "/api/e2ee/v1/calendars/{id}/objects/{name}" && method != "GET" {
			continue
		}
		n++
		wantCode(t, route, p.write(method, path, "{}", nil), http.StatusForbidden, "phone_writer_scope")
	}
	if n < 20 {
		t.Fatalf("only %d routes tried", n)
	}
	path, body := objectPath(calID, "e1.ics"), w.eventBody(key, "e1", "one", 0)
	proof := p.proof("PUT", path, body, newEntry, nil)
	rec := e2eeReq(t, w.srv, w.alice.sess, "PUT", path, body, map[string]string{"If-None-Match": "*", api.HeaderPhoneWriterProof: proof})
	wantCode(t, "a browser session", rec, http.StatusForbidden, "phone_writer_scope")
	both := withHeader(w.alice.proof("PUT", path), api.HeaderPhoneWriterProof, proof)
	wantCode(t, "both proofs", p.send("PUT", path, body, both), http.StatusForbidden, "phone_writer_scope")
	wantCode(t, "no proof", p.send("PUT", path, body, newEntry), http.StatusForbidden, "verified_device_required")
	mixed := e2eeReq(t, w.srv, w.alice.sess, "GET", path, nil, map[string]string{"Authorization": "Bearer " + p.token, api.HeaderPhoneWriterProof: proof})
	wantCode(t, "two sessions at once", mixed, http.StatusForbidden, "mixed_credentials")
}

func TestPhoneWriterWritesTasks(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("phone-tasks")
	key := w.createFeedCalendar(w.alice, calID, "Mine", "")
	p := w.newPhone(w.alice, 0)
	p.mustRegister()
	task := func(status string, partsVersion int64) string {
		skel, base, err := skeleton.SplitV2([]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VTODO\r\nUID:t1\r\nDTSTAMP:20261201T000000Z\r\nSUMMARY:Buy milk\r\nSTATUS:"+status+"\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"), skeleton.Holder)
		if err != nil {
			t.Fatal(err)
		}
		plain, err := skeleton.EncodeBase(base, 0)
		if err != nil {
			t.Fatal(err)
		}
		part, err := key.SealV2(string(w.env.org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, "t1", plain)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
		if err != nil {
			t.Fatal(err)
		}
		return jsonOf(t, map[string]any{"skeleton": string(skel), "sealed": sealed, "expect_parts_version": partsVersion})
	}
	path := objectPath(calID, "t1.ics")
	made := p.write("PUT", path, task("NEEDS-ACTION", 0), newEntry)
	wantCode(t, "create", made, http.StatusCreated, "")
	open := baseOf(t, made)
	done := p.write("PUT", path, task("COMPLETED", open.PartsVersion), map[string]string{"If-Match": open.ETag})
	wantCode(t, "complete", done, http.StatusOK, "")
	closed := baseOf(t, done)
	wantCode(t, "delete", p.write("DELETE", deletePath(path, closed), "", map[string]string{"If-Match": closed.ETag}), http.StatusNoContent, "")
}

// What changed between the check of a proof and the write counts: the store looks again in its transaction.
func TestPhoneWriteIsCheckedAgainInItsTransaction(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("phone-tx")
	key := w.createFeedCalendar(w.alice, calID, "Mine", "")
	p, late := w.newPhone(w.alice, 0), w.newPhone(w.alice, 0)
	p.mustRegister()
	made := p.write("PUT", objectPath(calID, "e1.ics"), w.eventBody(key, "e1", "one", 0), newEntry)
	wantCode(t, "create", made, http.StatusCreated, "")
	base := baseOf(t, made)
	e := w.st.E2EE()
	st, err := e.AccountAuthState(w.ctx, w.env.org, w.alice.user.ID, w.alice.dev.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	by := func(p *phone, edit func(*store.PhoneWriteAuth)) store.PhoneWriteAuth {
		a := store.PhoneWriteAuth{SessionID: p.hash, UserID: p.c.user.ID, SignerDevice: p.c.dev.DeviceID, Verified: st}
		if edit != nil {
			edit(&a)
		}
		return a
	}
	refused := func(what string, want error, p, unregistered *phone, edit func(*store.PhoneWriteAuth)) {
		t.Helper()
		if err := e.DeletePhoneObject(w.ctx, w.env.org, by(p, edit), calID, "e1.ics", base, nil); !errors.Is(err, want) {
			t.Fatalf("%s, delete: %v, want %v", what, err, want)
		}
		o := *w.objects(calID)["e1.ics"]
		if _, err := e.PutPhoneObject(w.ctx, w.env.org, by(p, edit), &o, base, store.OwnerLimits{}); !errors.Is(err, want) {
			t.Fatalf("%s, put: %v, want %v", what, err, want)
		}
		if unregistered == nil {
			return
		}
		if err := e.RegisterPhoneWriter(w.ctx, w.env.org, by(unregistered, edit), p256Public(t, unregistered.key)); !errors.Is(err, want) {
			t.Fatalf("%s, register: %v, want %v", what, err, want)
		}
	}
	other := func(h []byte) []byte { h = bytes.Clone(h); h[0] ^= 1; return h }
	refused("another device chain", store.ErrPhoneWriterMoved, p, late, func(a *store.PhoneWriteAuth) { a.Verified.DeviceHash = other(st.DeviceHash) })
	refused("another bundle", store.ErrPhoneWriterMoved, p, late, func(a *store.PhoneWriteAuth) { a.Verified.BundleHash = other(st.BundleHash) })
	refused("another person", store.ErrPhoneWriterInactive, p, late, func(a *store.PhoneWriteAuth) { a.UserID = w.bob.user.ID })
	refused("no writer", store.ErrPhoneWriterInactive, late, nil, nil)
	refused("another signer", store.ErrPhoneWriterInactive, p, nil, func(a *store.PhoneWriteAuth) { a.SignerDevice = "other" })

	if err := e.RegisterPhoneWriter(w.ctx, w.env.org, by(p, nil), p256Public(t, late.key)); !errors.Is(err, store.ErrPhoneWriterTaken) {
		t.Fatalf("a second key: %v", err)
	}
	invited := *w.objects(calID)["e1.ics"]
	invited.Data = bytes.Replace(invited.Data, []byte("END:VEVENT"), []byte("ORGANIZER:mailto:a@example.com\r\nATTENDEE:mailto:b@example.com\r\nEND:VEVENT"), 1)
	if _, err := e.PutPhoneObject(w.ctx, w.env.org, by(p, nil), &invited, base, store.OwnerLimits{}); !errors.Is(err, store.ErrEventHasGuests) {
		t.Fatalf("guests: %v", err)
	}
	invited.Name, invited.UID, invited.Data = "e2.ics", "e2", bytes.ReplaceAll(invited.Data, []byte("UID:e1"), []byte("UID:e2"))
	if _, err := e.PutPhoneObject(w.ctx, w.env.org, by(p, nil), &invited, store.PhoneBase{}, store.OwnerLimits{}); !errors.Is(err, store.ErrEventHasGuests) {
		t.Fatalf("guests of a new entry: %v", err)
	}

	// The end of a session takes its writer with it.
	gone := w.newPhone(w.alice, 0)
	gone.mustRegister()
	if err := w.st.Sessions().DeleteSession(w.ctx, gone.hash); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PhoneWriterOf(w.ctx, gone.hash); !errors.Is(err, store.ErrPhoneWriterInactive) {
		t.Fatalf("the writer of an ended session: %v", err)
	}
	refused("an ended session", store.ErrPhoneWriterInactive, gone, gone, nil)

	// So does its last moment, before anything has cleaned it up, and the person's own end.
	ph := []string{"?", "?"}
	if w.db.Driver != "sqlite" {
		ph = []string{"$1", "$2"}
	}
	for _, end := range []string{"expires_at", "hard_expires_at"} {
		stale, unregistered := w.newPhone(w.alice, 0), w.newPhone(w.alice, 0)
		stale.mustRegister()
		for _, x := range []*phone{stale, unregistered} {
			if _, err := w.raw().ExecContext(w.ctx, `UPDATE sessions SET `+end+` = `+ph[0]+` WHERE token_hash = `+ph[1], time.Now().Add(-time.Minute).UTC(), x.hash); err != nil {
				t.Fatal(err)
			}
		}
		refused("a session past its "+end, store.ErrPhoneWriterInactive, stale, unregistered, nil)
	}
	for _, status := range []string{"inactive", "active"} {
		if _, err := w.raw().ExecContext(w.ctx, `UPDATE users SET status = '`+status+`' WHERE id = '`+w.alice.user.ID+`'`); err != nil {
			t.Fatal(err)
		}
		if status == "inactive" {
			refused("a disabled person", store.ErrPhoneWriterInactive, p, late, nil)
		}
	}

	if err := e.MarkDeviceRevoked(w.ctx, w.env.org, w.alice.user.ID, w.alice.dev.DeviceID); err != nil {
		t.Fatal(err)
	}
	refused("a signer revoked meanwhile", store.ErrPhoneWriterInactive, p, late, nil)
	if w.objects(calID)["e1.ics"].ETag != base.ETag {
		t.Fatal("the entry changed")
	}
}

func TestPhoneWriteBodyIsStrict(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("phone-body")
	key := w.createFeedCalendar(w.alice, calID, "Mine", "")
	p := w.newPhone(w.alice, 0)
	p.mustRegister()
	skel, sealed := sealEvent(t, string(w.env.org), key, "e1", "one")
	path := objectPath(calID, "e1.ics")
	for name, extra := range map[string]any{"fold_inbox_id": "in1", "meeting": false, "later": 1} {
		body := jsonOf(t, map[string]any{"skeleton": skel, "sealed": sealed, "expect_parts_version": 0, name: extra})
		wantCode(t, name, p.write("PUT", path, body, newEntry), http.StatusForbidden, "phone_writer_scope")
	}
	wantCode(t, "a second value", p.write("PUT", path, w.eventBody(key, "e1", "one", 0)+"{}", newEntry), http.StatusForbidden, "phone_writer_scope")
	parts, err := contentkey.DecodePartsV2(sealed)
	if err != nil {
		t.Fatal(err)
	}
	parts[0].Provenance = "booking"
	if sealed, err = contentkey.EncodePartsV2(parts); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "another's part", p.write("PUT", path, jsonOf(t, map[string]any{"skeleton": skel, "sealed": sealed, "expect_parts_version": 0}), newEntry), http.StatusForbidden, "phone_writer_scope")
}

// Nobody else may ever have had the calendar: each trace of somebody is enough, a former one too.
func TestPhoneWriterNeedsACalendarNobodyElseHad(t *testing.T) {
	w := newP6World(t)
	p := w.newPhone(w.alice, 0)
	p.mustRegister()
	db := w.raw()
	exec := func(t *testing.T, q string) {
		t.Helper()
		if _, err := db.ExecContext(w.ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(t, `INSERT INTO groups (id, display_name, created_at, updated_at, source, org_id) VALUES ('g1', 'G', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 'suite', 'org-a')`)
	empty, hash32 := "''", "zeroblob(32)"
	if w.db.Driver != "sqlite" {
		empty, hash32 = "''::bytea", "decode(repeat('00', 32), 'hex')"
	}
	bob := w.bob.user.ID
	for name, q := range map[string]string{
		"group grant":           `INSERT INTO calendar_grants (calendar_id, group_id, role, org_id) VALUES ('CAL', 'g1', 'reader', 'org-a')`,
		"account grant":         `INSERT INTO calendar_account_grants (calendar_id, user_id, role, org_id) VALUES ('CAL', '` + bob + `', 'reader', 'org-a')`,
		"former key holder":     `INSERT INTO calendar_key_holders (calendar_id, version, user_id, wrapped_seed, former) VALUES ('CAL', 1, '` + bob + `', ` + empty + `, TRUE)`,
		"former group":          `INSERT INTO calendar_group_key_holders (calendar_id, version, group_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record, former) VALUES ('CAL', 1, 'g1', ` + empty + `, 'u', 'd', ` + empty + `, TRUE)`,
		"pending account share": `INSERT INTO pending_calendar_account_shares (calendar_id, user_id, version, queued_at) VALUES ('CAL', '` + bob + `', 1, CURRENT_TIMESTAMP)`,
		"pending group share":   `INSERT INTO pending_calendar_group_shares (calendar_id, group_id, version, queued_at) VALUES ('CAL', 'g1', 1, CURRENT_TIMESTAMP)`,
		"grant record":          `INSERT INTO calendar_chain_records (calendar_id, chain, seq, hash, record, created_at) VALUES ('CAL', 'grant', 1, ` + hash32 + `, ` + empty + `, CURRENT_TIMESTAMP)`,
		"subscription":          `INSERT INTO calendar_subscriptions (calendar_id, url_sealed, url_host, next_check_at) VALUES ('CAL', 's', 'h', CURRENT_TIMESTAMP)`,
		"suite group calendar":  `INSERT INTO suite_group_calendars (suite_group_id, calendar_id, group_id, archived, org_id) VALUES ('sg1', 'CAL', 'g1', TRUE, 'org-a')`,
	} {
		t.Run(name, func(t *testing.T) {
			calID := api.CalendarIDForTest("phone-shared " + name)
			key := w.createFeedCalendar(w.alice, calID, "Mine", "")
			made := p.write("PUT", objectPath(calID, "e1.ics"), w.eventBody(key, "e1", "one", 0), newEntry)
			wantCode(t, "before", made, http.StatusCreated, "")
			exec(t, strings.ReplaceAll(q, "CAL", calID))
			base := baseOf(t, made)
			match := map[string]string{"If-Match": base.ETag}
			wantCode(t, "create", p.write("PUT", objectPath(calID, "e2.ics"), w.eventBody(key, "e2", "two", 0), newEntry), http.StatusForbidden, "phone_writer_scope")
			wantCode(t, "change", p.write("PUT", objectPath(calID, "e1.ics"), w.eventBody(key, "e1", "two", base.PartsVersion), match), http.StatusForbidden, "phone_writer_scope")
			wantCode(t, "delete", p.write("DELETE", deletePath(objectPath(calID, "e1.ics"), base), "", match), http.StatusForbidden, "phone_writer_scope")
			// The store says so by itself, whatever the handler made of the person's role.
			if err := p.delete(calID, "e1.ics", base); !errors.Is(err, store.ErrPhoneWriterScope) {
				t.Fatalf("the store: %v", err)
			}
		})
	}

	calID := api.CalendarIDForTest("phone-of-bob")
	key := w.createFeedCalendar(w.bob, calID, "Theirs", "")
	wantCode(t, "another's calendar", p.write("PUT", objectPath(calID, "e1.ics"), w.eventBody(key, "e1", "one", 0), newEntry), http.StatusNotFound, "not_found")
	theirs := w.newPhone(w.bob, 0)
	theirs.mustRegister()
	made := theirs.write("PUT", objectPath(calID, "e0.ics"), w.eventBody(key, "e0", "zero", 0), newEntry)
	wantCode(t, "their own phone", made, http.StatusCreated, "")
	if err := p.delete(calID, "e0.ics", baseOf(t, made)); !errors.Is(err, store.ErrPhoneWriterScope) {
		t.Fatalf("the store, another's calendar: %v", err)
	}
	exec(t, `INSERT INTO calendar_account_grants (calendar_id, user_id, role, org_id) VALUES ('`+calID+`', '`+w.alice.user.ID+`', 'editor', 'org-a')`)
	wantCode(t, "a calendar shared with them", p.write("PUT", objectPath(calID, "e1.ics"), w.eventBody(key, "e1", "one", 0), newEntry), http.StatusForbidden, "phone_writer_scope")
}

// An entry other people are part of, by what the server has stored, isn't the phone's to touch.
func TestPhoneWriterLeavesOthersEntries(t *testing.T) {
	w := newP6World(t)
	p := w.newPhone(w.alice, 0)
	p.mustRegister()
	calID := api.CalendarIDForTest("phone-entries")
	key := w.createFeedCalendar(w.alice, calID, "Mine", "")
	db := w.raw()
	_, sealed := sealEvent(t, string(w.env.org), key, "x", "x")
	parts, err := contentkey.DecodePartsV2(sealed)
	if err != nil {
		t.Fatal(err)
	}
	parts[0].Provenance = "booking"
	booked, err := contentkey.EncodePartsV2(parts)
	if err != nil {
		t.Fatal(err)
	}
	ph := "?"
	if w.db.Driver != "sqlite" {
		ph = "$1"
	}
	where := ` WHERE calendar_id = '` + calID + `' AND name = 'NAME'`
	if _, err := db.ExecContext(w.ctx, `INSERT INTO booking_types (id, user_id, slug, title, duration_min, zone, windows, notice_min, horizon_days, calendar_id, created_at, updated_at) VALUES ('bt1', '`+w.alice.user.ID+`', 'talk', 'Talk', 30, 'UTC', '[]', 0, 30, '`+calID+`', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	guests := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//T//EN\r\nBEGIN:VEVENT\r\nUID:NAME\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20301215T090000Z\r\nORGANIZER:mailto:a@example.com\r\nATTENDEE:mailto:b@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	for i, tc := range []struct {
		name, q string
		args    []any
		status  int
		code    string
	}{
		{"guests", `UPDATE calendar_objects SET data = ` + ph + where, []any{guests}, 422, "event_has_guests"},
		{"a booking's part", `UPDATE calendar_objects SET sealed = ` + ph + where, []any{booked}, 403, "phone_writer_scope"},
		{"a meeting", `INSERT INTO video_meetings (id, user_id, calendar_id, name, state, next_attempt_at, created_at) VALUES ('v1', '` + w.alice.user.ID + `', '` + calID + `', 'NAME', 'open', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`, nil, 403, "phone_writer_scope"},
		{"a booking", `INSERT INTO bookings (id, type_id, user_id, status, start_at, end_at, calendar_id, object_name, uid, created_at) VALUES ('bk1', 'bt1', '` + w.alice.user.ID + `', 'confirmed', 1, 2, '` + calID + `', 'NAME', 'u', CURRENT_TIMESTAMP)`, nil, 403, "phone_writer_scope"},
		{"an invitation", `UPDATE calendar_objects SET invitation_sender = '` + w.bob.user.ID + `'` + where, nil, 403, "phone_writer_scope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "e" + string(rune('a'+i)) + ".ics"
			uid := strings.TrimSuffix(name, ".ics")
			path := objectPath(calID, name)
			made := p.write("PUT", path, w.eventBody(key, uid, "one", 0), newEntry)
			wantCode(t, "before", made, http.StatusCreated, "")
			if _, err := db.ExecContext(w.ctx, strings.ReplaceAll(tc.q, "NAME", name), tc.args...); err != nil {
				t.Fatal(err)
			}
			o := w.objects(calID)[name]
			base, match := store.PhoneBase{ETag: o.ETag, PartsVersion: o.PartsVersion}, map[string]string{"If-Match": o.ETag}
			wantCode(t, "change", p.write("PUT", path, w.eventBody(key, uid, "two", base.PartsVersion), match), tc.status, tc.code)
			wantCode(t, "delete", p.write("DELETE", deletePath(path, base), "", match), tc.status, tc.code)
		})
	}
}

// Once the web device that vouched for the key is revoked the key is worth nothing, and the answer is
// never the one an app erases its copy for.
func TestPhoneWriterEndsWithItsSigner(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("phone-revoked")
	key := w.createFeedCalendar(w.alice, calID, "Mine", "")
	p, late := w.newPhone(w.alice, 0), w.newPhone(w.alice, 0)
	p.mustRegister()
	if err := w.st.E2EE().MarkDeviceRevoked(w.ctx, w.env.org, w.alice.user.ID, w.alice.dev.DeviceID); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "write", p.write("PUT", objectPath(calID, "e1.ics"), w.eventBody(key, "e1", "one", 0), newEntry), http.StatusForbidden, "phone_writer_inactive")
	wantCode(t, "register", late.register(late.registration(nil)), http.StatusForbidden, "phone_writer_inactive")
	if rec := p.send("GET", "/api/e2ee/v1/calendars", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("reading: %d %s", rec.Code, rec.Body.String())
	}
}

// A phone names the one version it changes: without it a write could take the place of one it never saw.
func TestPhoneWriteNamesItsVersion(t *testing.T) {
	w := newP6World(t)
	calID := api.CalendarIDForTest("phone-version")
	key := w.createFeedCalendar(w.alice, calID, "Mine", "")
	p := w.newPhone(w.alice, 0)
	p.mustRegister()
	path := objectPath(calID, "e1.ics")
	base := baseOf(t, p.write("PUT", path, w.eventBody(key, "e1", "one", 0), newEntry))
	skel, sealed := sealEvent(t, string(w.env.org), key, "e1", "two")
	noVersion := jsonOf(t, map[string]any{"skeleton": skel, "sealed": sealed})
	at := func(v int64) string { return w.eventBody(key, "e1", "two", v) }
	match := map[string]string{"If-Match": base.ETag}
	for _, tc := range []struct {
		name, method, path, body string
		headers                  map[string]string
	}{
		{"no header", "PUT", path, at(base.PartsVersion), nil},
		{"any version", "PUT", path, at(base.PartsVersion), map[string]string{"If-Match": "*"}},
		{"no parts version", "PUT", path, noVersion, match},
		{"parts version 0 of a stored entry", "PUT", path, at(0), match},
		{"both headers", "PUT", path, at(base.PartsVersion), map[string]string{"If-Match": base.ETag, "If-None-Match": "*"}},
		{"both headers for a new entry", "PUT", path, at(0), map[string]string{"If-Match": base.ETag, "If-None-Match": "*"}},
		{"a new entry without a parts version", "PUT", objectPath(calID, "e2.ics"), noVersion, newEntry},
		{"a new entry with a parts version", "PUT", objectPath(calID, "e2.ics"), at(1), newEntry},
		{"a new entry unlike one version", "PUT", objectPath(calID, "e2.ics"), at(0), map[string]string{"If-None-Match": "x"}},
		{"delete, no header", "DELETE", deletePath(path, base), "", nil},
		{"delete, any version", "DELETE", deletePath(path, base), "", map[string]string{"If-Match": "*"}},
		{"delete, no parts version", "DELETE", path, "", match},
		{"delete, parts version 0", "DELETE", path + "?expect_parts_version=0", "", match},
		{"delete a new entry", "DELETE", path + "?expect_parts_version=0", "", newEntry},
	} {
		wantCode(t, tc.name, p.write(tc.method, tc.path, tc.body, tc.headers), http.StatusPreconditionRequired, "precondition_required")
	}
	if all := w.objects(calID); len(all) != 1 || all["e1.ics"].ETag != base.ETag {
		t.Fatalf("stored: %v", all)
	}
}

// meanwhile runs do while a transaction that ran q is open, and commits that once do waits for it.
func (w *p6World) meanwhile(t *testing.T, q string, do func() error) error {
	t.Helper()
	db := w.raw()
	tx, err := db.BeginTx(w.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(w.ctx, q); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- do() }()
	for start := time.Now(); ; time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-done:
			t.Fatalf("didn't wait: %v", err)
		default:
		}
		var waiting int
		if err := db.QueryRowContext(w.ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("neither done nor waiting")
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return <-done
}

// On PostgreSQL other replicas write at the same time: what ends a sign-in, a person or the web device
// comes wholly before a phone's write or after it.
func TestPhoneWriteWaitsForWhatEndsIt(t *testing.T) {
	w := newP6World(t)
	if w.db.Driver == "sqlite" {
		t.Skip("PostgreSQL only: SQLite has one writer")
	}
	calID := api.CalendarIDForTest("phone-race")
	key := w.createFeedCalendar(w.alice, calID, "Mine", "")
	db := w.raw()
	for i, tc := range []struct{ name, q, undo string }{
		{"a sign-out", `DELETE FROM sessions WHERE token_hash = 'HASH'`, ""},
		{"a disabled person", `UPDATE users SET status = 'inactive' WHERE id = 'USER'`, `UPDATE users SET status = 'active' WHERE id = 'USER'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, late := w.newPhone(w.alice, 0), w.newPhone(w.alice, 0)
			p.mustRegister()
			name := "e" + strconv.Itoa(i) + ".ics"
			base := baseOf(t, p.write("PUT", objectPath(calID, name), w.eventBody(key, "e"+strconv.Itoa(i), "one", 0), newEntry))
			sql := func(p *phone) string {
				return strings.NewReplacer("HASH", p.hash, "USER", w.alice.user.ID).Replace(tc.q)
			}
			if err := w.meanwhile(t, sql(p), func() error { return p.delete(calID, name, base) }); !errors.Is(err, store.ErrPhoneWriterInactive) {
				t.Fatalf("delete: %v", err)
			}
			if w.objects(calID)[name] == nil {
				t.Fatal("the entry is gone")
			}
			if tc.undo != "" {
				if _, err := db.ExecContext(w.ctx, strings.ReplaceAll(tc.undo, "USER", w.alice.user.ID)); err != nil {
					t.Fatal(err)
				}
			}
			st, err := w.st.E2EE().AccountAuthState(w.ctx, w.env.org, w.alice.user.ID, w.alice.dev.DeviceID)
			if err != nil {
				t.Fatal(err)
			}
			by := store.PhoneWriteAuth{SessionID: late.hash, UserID: w.alice.user.ID, SignerDevice: w.alice.dev.DeviceID, Verified: st}
			pub := p256Public(t, late.key)
			if err := w.meanwhile(t, sql(late), func() error { return w.st.E2EE().RegisterPhoneWriter(w.ctx, w.env.org, by, pub) }); !errors.Is(err, store.ErrPhoneWriterInactive) {
				t.Fatalf("register: %v", err)
			}
			if tc.undo != "" {
				if _, err := db.ExecContext(w.ctx, strings.ReplaceAll(tc.undo, "USER", w.alice.user.ID)); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	// A phone's write under way holds the organisation's lock shared until its commit.
	underWay := `SELECT pg_advisory_xact_lock_shared(hashtextextended('calendar-total:` + string(w.env.org) + `', 0))`
	if err := w.meanwhile(t, underWay, func() error {
		return w.st.E2EE().MarkDeviceRevoked(w.ctx, w.env.org, w.alice.user.ID, w.alice.dev.DeviceID)
	}); err != nil {
		t.Fatalf("revoke: %v", err)
	}
}
