package api_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/store"
)

var e2eeTestKeySeq atomic.Uint32

func e2eeHybridKey(t *testing.T) *hybridsig.PrivateKey {
	t.Helper()
	n := byte(e2eeTestKeySeq.Add(1))
	k, err := hybridsig.FromSeeds(bytes.Repeat([]byte{n}, 32), bytes.Repeat([]byte{n ^ 0xff}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func e2eeKemPub(t *testing.T, tag byte) []byte {
	t.Helper()
	kp, err := contentkey.KeyPairFromSeed(bytes.Repeat([]byte{tag}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return kp.PublicKey()
}

func e2eeSum32(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

func e2eeBindFields(fs ...[]byte) []byte {
	var out []byte
	for _, f := range fs {
		out = binary.BigEndian.AppendUint32(out, uint32(len(f)))
		out = append(out, f...)
	}
	return out
}

func e2eeBindList(items ...[]byte) []byte {
	args := append([][]byte{[]byte(fmt.Sprintf("%d", len(items)))}, items...)
	return e2eeBindFields(args...)
}

func e2eeEmptyList(t *testing.T) []byte {
	t.Helper()
	return e2eeBindList()
}

func e2eeSignRec(t *testing.T, typ, org string, ref contentkey.SignerRef, key *hybridsig.PrivateKey, fields ...[]byte) (contentkey.Record, []byte) {
	t.Helper()
	r, err := contentkey.NewRecord(typ, org, fields...)
	if err != nil {
		t.Fatalf("NewRecord(%s): %v", typ, err)
	}
	if err := r.Sign(ref, key); err != nil {
		t.Fatalf("Sign(%s): %v", typ, err)
	}
	return r, r.Encode()
}

func e2eeV2Skel(uid string, extra ...string) string {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//KyCalendar//E2EE//EN\r\nBEGIN:VEVENT\r\n")
	b.WriteString("UID:" + uid + "\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\n")
	for _, e := range extra {
		b.WriteString(e + "\r\n")
	}
	b.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")
	return b.String()
}

// e2eeTestMeta is a well-formed calendar-level part (EE3) under a test calendar key.
func e2eeTestMeta(t *testing.T, org, calID string, version uint32, name string) []byte {
	t.Helper()
	ck, err := contentkey.CalendarKeyFromSeed(calID, version, bytes.Repeat([]byte{0x31}, 32))
	if err != nil {
		t.Fatal(err)
	}
	b, err := ck.SealCalendarMeta(org, name, "")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func e2eeMustKCP2(t *testing.T, parts ...contentkey.PartV2) []byte {
	t.Helper()
	b, err := contentkey.EncodePartsV2(parts)
	if err != nil {
		t.Fatalf("EncodePartsV2: %v", err)
	}
	return b
}

type e2eeSession struct {
	user      *store.User
	org       store.OrgID
	token     string
	tokenHash string
	csrf      string
}

func makeE2EESession(t *testing.T, st store.Store, cfg *config.Config, u *store.User) e2eeSession {
	return makeHandoffSession(t, st, cfg, u, nil)
}

func makeHandoffSession(t *testing.T, st store.Store, cfg *config.Config, u *store.User, handoff *store.CalendarHandoff) e2eeSession {
	t.Helper()
	ctx := context.Background()
	var rb [16]byte
	_, _ = rand.Read(rb[:])
	tok := base64.RawURLEncoding.EncodeToString(rb[:])
	h := crypto.SHA256Hex([]byte(tok))
	now := time.Now().UTC()
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		Handoff: handoff, TokenHash: h, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}, store.Credentials{}); err != nil {
		t.Fatal(err)
	}
	return e2eeSession{
		user:      u,
		org:       store.OrgOf(u),
		token:     tok,
		tokenHash: h,
		csrf:      auth.SessionCSRFToken(cfg.Security.SessionSecret, tok),
	}
}

// proofDraft is a device proof whose signature waits for the request it goes with.
type proofDraft struct {
	key    *hybridsig.PrivateKey
	signed contentkey.DeviceRequest
}

var proofDrafts sync.Map // the header makeDeviceProofHeader gave out -> proofDraft

// makeDeviceProofHeader is the proof of s for one request. Its time and nonce are fixed here, so using it
// twice is a replay; signDraft adds the signature when the request is sent.
func makeDeviceProofHeader(t *testing.T, s e2eeSession, devID string, devKey *hybridsig.PrivateKey, method, path string) string {
	t.Helper()
	var nb [16]byte
	_, _ = rand.Read(nb[:])
	nonce := base64.RawURLEncoding.EncodeToString(nb[:])
	proofDrafts.Store("draft "+nonce, proofDraft{devKey, contentkey.DeviceRequest{Org: string(s.org), Account: s.user.ID, Device: devID,
		Binding: s.tokenHash, Method: method, Path: path, TS: time.Now().UTC().Unix(), Nonce: nonce}})
	return "draft " + nonce
}

// deviceProofHeader signs r.
func deviceProofHeader(t *testing.T, key *hybridsig.PrivateKey, r contentkey.DeviceRequest) string {
	t.Helper()
	sig, err := key.Sign(contentkey.DeviceProofLabel, r.Message())
	if err != nil {
		t.Fatal(err)
	}
	return encodeProof(t, r, sig)
}

func encodeProof(t *testing.T, r contentkey.DeviceRequest, sig []byte) string {
	t.Helper()
	raw, err := json.Marshal(api.DeviceProof{DeviceID: r.Device, TS: r.TS, Nonce: r.Nonce, Sig: sig})
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// signDraft signs a drafted proof over the rest of req as it is sent. Any other header stays as it is.
func signDraft(t *testing.T, req *http.Request) {
	t.Helper()
	v, ok := proofDrafts.Load(req.Header.Get(api.HeaderDeviceProof))
	if !ok {
		return
	}
	d := v.(proofDraft)
	body, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	d.signed.Query, d.signed.Body = req.URL.RawQuery, sha256.Sum256(body)
	d.signed.IfMatch, d.signed.IfNoneMatch = req.Header.Get("If-Match"), req.Header.Get("If-None-Match")
	req.Header.Set(api.HeaderDeviceProof, deviceProofHeader(t, d.key, d.signed))
}

func e2eeReq(t *testing.T, srv *api.Server, s e2eeSession, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rbody io.Reader
	if body == nil {
		rbody = bytes.NewReader(nil)
	} else if raw, ok := body.(string); ok {
		rbody = bytes.NewReader([]byte(raw))
	} else if rd, ok := body.(io.Reader); ok {
		rbody = rd
	} else {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rbody = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rbody)
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: s.token})
	req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: s.csrf})
	req.Header.Set(auth.HeaderCSRF, s.csrf)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	signDraft(t, req)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

type enrolledAccount struct {
	sess    e2eeSession
	idKey   *hybridsig.PrivateKey
	devID   string
	devKey  *hybridsig.PrivateKey
	devHash []byte
	bndHash []byte
}

func enrollAccount(t *testing.T, srv *api.Server, s e2eeSession, devID string) enrolledAccount {
	t.Helper()
	org := string(s.org)
	ik := e2eeHybridKey(t)
	dk := e2eeHybridKey(t)
	devRec, devBytes := e2eeSignRec(t, contentkey.TypeDevice, org,
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: s.user.ID, Version: "1"}, ik,
		[]byte(s.user.ID), []byte("1"), e2eeEmptyList(t), []byte("add"), []byte(devID),
		e2eeKemPub(t, 1), dk.Public().Bytes(), []byte("bridge"), e2eeEmptyList(t), e2eeEmptyList(t))
	dh := devRec.Hash()
	slotRec, slotBytes := e2eeSignRec(t, contentkey.TypeSlot, org,
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: s.user.ID, Version: "1"}, ik,
		[]byte(s.user.ID), []byte("slot-"+devID), []byte("device"), e2eeKemPub(t, 2),
		[]byte("1"), e2eeEmptyList(t), []byte("add"), e2eeEmptyList(t))
	sh := slotRec.Hash()
	pinsSealed := []byte("initial-pins")
	_, pinsBytes := e2eeSignRec(t, contentkey.TypePins, org,
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: s.user.ID, Version: devID}, dk,
		[]byte(s.user.ID), []byte("1"), e2eeEmptyList(t), e2eeSum32(pinsSealed))
	bndRec, bndBytes := e2eeSignRec(t, contentkey.TypeBundle, org,
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: s.user.ID, Version: "1"}, ik,
		[]byte(s.user.ID), []byte(s.user.Email), []byte("1"), e2eeEmptyList(t),
		[]byte("1"), ik.Public().Bytes(),
		[]byte("1"), e2eeKemPub(t, 3),
		[]byte("1"), e2eeKemPub(t, 4),
		dh[:], sh[:], e2eeEmptyList(t))
	bh := bndRec.Hash()

	for _, step := range []struct {
		kind string
		body map[string]any
	}{
		{"device", map[string]any{"record": devBytes}},
		{"slot", map[string]any{"record": slotBytes}},
		{"pins", map[string]any{"record": pinsBytes, "sealed": pinsSealed, "account_key_version": 1}},
		{"bundle", map[string]any{"record": bndBytes}},
	} {
		w := e2eeReq(t, srv, s, "POST", "/api/e2ee/v1/accounts/me/chains/"+step.kind, step.body, nil)
		if w.Code != http.StatusCreated {
			t.Fatalf("enroll %s: got %d %s", step.kind, w.Code, w.Body.String())
		}
	}
	return enrolledAccount{
		sess:    s,
		idKey:   ik,
		devID:   devID,
		devKey:  dk,
		devHash: dh[:],
		bndHash: bh[:],
	}
}

func (a enrolledAccount) proofHeaders(t *testing.T, method, path string, extra ...map[string]string) map[string]string {
	t.Helper()
	h := map[string]string{
		api.HeaderDeviceProof: makeDeviceProofHeader(t, a.sess, a.devID, a.devKey, method, path),
	}
	for _, m := range extra {
		for k, v := range m {
			h[k] = v
		}
	}
	return h
}

func createSealedCalViaAPI(t *testing.T, srv *api.Server, a enrolledAccount, calID string) []byte {
	t.Helper()
	org := string(a.sess.org)
	wrapped := bytes.Repeat([]byte{0x55}, 64)
	_, wrapRec := e2eeSignRec(t, contentkey.TypeWrap, org,
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: a.sess.user.ID, Version: a.devID}, a.devKey,
		[]byte("calendar"), []byte(calID), []byte("1"), []byte("account"), []byte(a.sess.user.ID), []byte("1"), a.bndHash, e2eeSum32(wrapped))
	holders := e2eeBindList(e2eeBindFields([]byte("account"), []byte(a.sess.user.ID), a.bndHash, []byte("no")))
	wraps := e2eeBindList(e2eeBindFields([]byte("1"), []byte("account"), []byte(a.sess.user.ID), e2eeSum32(wrapped)))
	chRec, chBytes := e2eeSignRec(t, contentkey.TypeChain, org,
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: a.sess.user.ID, Version: a.devID}, a.devKey,
		[]byte("calendar"), []byte(calID), []byte("1"), []byte("1"), e2eeEmptyList(t), []byte("create"),
		e2eeKemPub(t, 10), holders, wraps, nil, nil)
	h := chRec.Hash()
	w := e2eeReq(t, srv, a.sess, "POST", "/api/e2ee/v1/calendars", map[string]any{
		"id":              calID,
		"slug":            calID,
		"sealed_metadata": e2eeTestMeta(t, string(a.sess.org), calID, 1, "name-"+calID),
		"chain_record":    chBytes,
		"wrap_record":     wrapRec,
		"wrapped_seed":    wrapped,
	}, a.proofHeaders(t, "POST", "/api/e2ee/v1/calendars"))
	if w.Code != http.StatusCreated {
		t.Fatalf("create sealed calendar %s: got %d %s", calID, w.Code, w.Body.String())
	}
	return h[:]
}

func TestE2EESyncLifecyclePlaintextSkeletonXMLAndF11Bound(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	st.RequireSealed(true)
	ctx := context.Background()

	u := &store.User{ID: "usr_e2ee_a", Username: "e2eea", Email: "e2eea@example.com", Role: "user", Status: "active"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	acct := enrollAccount(t, srv, makeE2EESession(t, st, cfg, u), "dev-a1")

	// Plaintext calendar create refused (DisallowUnknownFields rejects name/description; empty sealed_metadata refused).
	w := e2eeReq(t, srv, acct.sess, "POST", "/api/e2ee/v1/calendars",
		map[string]any{"name": "Plaintext", "sealed_metadata": []byte("m")},
		acct.proofHeaders(t, "POST", "/api/e2ee/v1/calendars"))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("plaintext calendar name field: got %d %s, want 400", w.Code, w.Body.String())
	}
	w = e2eeReq(t, srv, acct.sess, "POST", "/api/e2ee/v1/calendars",
		map[string]any{"id": "cal_empty"},
		acct.proofHeaders(t, "POST", "/api/e2ee/v1/calendars"))
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "plaintext_refused") {
		t.Fatalf("empty sealed calendar create: got %d %s, want 422 plaintext_refused", w.Code, w.Body.String())
	}

	// Create valid sealed calendar, list, update sealed metadata.
	createSealedCalViaAPI(t, srv, acct, "cal_e2ee_1")
	w = e2eeReq(t, srv, acct.sess, "GET", "/api/e2ee/v1/calendars", nil, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "cal_e2ee_1") {
		t.Fatalf("list calendars: got %d %s", w.Code, w.Body.String())
	}
	w = e2eeReq(t, srv, acct.sess, "PUT", "/api/e2ee/v1/calendars/cal_e2ee_1/metadata", map[string]any{"sealed_metadata": e2eeTestMeta(t, string(acct.sess.org), "cal_e2ee_1", 1, "updated")}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("update metadata: got %d %s", w.Code, w.Body.String())
	}

	objPath := "/api/e2ee/v1/calendars/cal_e2ee_1/objects/ev1.ics"
	validKCP2 := e2eeMustKCP2(t, contentkey.PartV2{
		Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("opaque-ciphertext-1"),
	})

	// 1. Plaintext PUT (no sealed) and v1 KCP1 PUT refused with 422 plaintext_refused.
	w = e2eeReq(t, srv, acct.sess, "PUT", objPath, map[string]any{"skeleton": e2eeV2Skel("ev-1")}, nil)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "plaintext_refused") {
		t.Fatalf("plaintext PUT: got %d %s, want 422 plaintext_refused", w.Code, w.Body.String())
	}
	w = e2eeReq(t, srv, acct.sess, "PUT", objPath, map[string]any{"skeleton": e2eeV2Skel("ev-1"), "sealed": []byte("KCP1legacy")}, nil)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "plaintext_refused") {
		t.Fatalf("v1 KCP1 PUT: got %d %s, want 422 plaintext_refused", w.Code, w.Body.String())
	}

	// 2. Bad skeletons carrying SUMMARY, CN, VALARM or EE3-sealed markers refused (422 plaintext_refused, M3).
	badCases := []struct {
		name  string
		extra string
	}{
		{"SUMMARY", "SUMMARY:Secret"},
		{"CN", `ATTENDEE;CN="Alice Secret":mailto:a@example.com`},
		{"VALARM", "BEGIN:VALARM\r\nACTION:DISPLAY\r\nTRIGGER:-PT15M\r\nEND:VALARM"},
		{"X-KY-REPEAT-FROM", "X-KY-REPEAT-FROM:20261201T000000Z"},
		{"X-KY-HABIT", "X-KY-HABIT:daily"},
		{"X-KY-REF", "X-KY-REF:secret"},
	}
	for _, tc := range badCases {
		w = e2eeReq(t, srv, acct.sess, "PUT", objPath, map[string]any{
			"skeleton": e2eeV2Skel("ev-bad-"+tc.name, tc.extra),
			"sealed":   validKCP2,
		}, nil)
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "plaintext_refused") {
			t.Fatalf("bad skeleton (%s): got %d %s, want 422 plaintext_refused", tc.name, w.Code, w.Body.String())
		}
	}

	// 3. XML body refused (415 xml_refused, EE13).
	for _, ct := range []string{"application/xml", "text/xml; charset=utf-8", "application/atom+xml"} {
		w = e2eeReq(t, srv, acct.sess, "PUT", objPath, "<event/>", map[string]string{"Content-Type": ct})
		if w.Code != http.StatusUnsupportedMediaType || !strings.Contains(w.Body.String(), "xml_refused") {
			t.Fatalf("XML Content-Type %s: got %d %s, want 415 xml_refused", ct, w.Code, w.Body.String())
		}
	}

	// 4. Valid sealed PUT -> GET -> conditional PUT CAS -> paged changes -> conditional DELETE.
	w = e2eeReq(t, srv, acct.sess, "PUT", objPath, map[string]any{
		"skeleton": e2eeV2Skel("ev-1"),
		"sealed":   validKCP2,
	}, map[string]string{"If-None-Match": "*"})
	if w.Code != http.StatusCreated {
		t.Fatalf("valid sealed PUT: got %d %s", w.Code, w.Body.String())
	}
	var putResp struct {
		ETag         string `json:"etag"`
		PartsVersion int64  `json:"parts_version"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &putResp)
	if putResp.ETag == "" || putResp.PartsVersion != 1 {
		t.Fatalf("unexpected put response: %+v", putResp)
	}

	w = e2eeReq(t, srv, acct.sess, "GET", objPath, nil, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "ev-1") {
		t.Fatalf("GET object: got %d %s", w.Code, w.Body.String())
	}

	// Wrong parts_version CAS -> 412 conflict.
	wrongPV := int64(99)
	w = e2eeReq(t, srv, acct.sess, "PUT", objPath, map[string]any{
		"skeleton":             e2eeV2Skel("ev-1"),
		"sealed":               validKCP2,
		"expect_parts_version": wrongPV,
	}, map[string]string{"If-Match": putResp.ETag})
	if w.Code != http.StatusPreconditionFailed {
		t.Fatalf("wrong parts_version CAS: got %d %s, want 412", w.Code, w.Body.String())
	}

	// F11: Folded recurring object with 80 overrides stays writable under 1 MiB bound;
	// adding a huge patch that overflows BoundV2 is refused with 413 too_large.
	var recSkel strings.Builder
	recSkel.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\n")
	recSkel.WriteString("BEGIN:VEVENT\r\nUID:recur-f11\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\nRRULE:FREQ=DAILY;COUNT=85\r\nEND:VEVENT\r\n")
	for i := 1; i <= 80; i++ {
		day := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC).AddDate(0, 0, i)
		stamp := day.Format("20060102T150405Z")
		recSkel.WriteString("BEGIN:VEVENT\r\nUID:recur-f11\r\nRECURRENCE-ID:" + stamp + "\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:" + stamp + "\r\nDTEND:" + day.Add(time.Hour).Format("20060102T150405Z") + "\r\nEND:VEVENT\r\n")
	}
	recSkel.WriteString("END:VCALENDAR\r\n")
	foldedKCP2 := e2eeMustKCP2(t, contentkey.PartV2{
		Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: bytes.Repeat([]byte("A"), 20000),
	})
	f11Path := "/api/e2ee/v1/calendars/cal_e2ee_1/objects/f11.ics"
	w = e2eeReq(t, srv, acct.sess, "PUT", f11Path, map[string]any{"skeleton": recSkel.String(), "sealed": foldedKCP2}, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("F11 folded 80-override PUT: got %d %s, want 201", w.Code, w.Body.String())
	}
	// Adding a small patch with no new overrides stays under 1 MiB.
	withSmallPatch := e2eeMustKCP2(t,
		contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: bytes.Repeat([]byte("A"), 20000)},
		contentkey.PartV2{Kind: contentkey.PartPatch, Seq: 2, Label: "edit", Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: bytes.Repeat([]byte("B"), 5000)},
	)
	w = e2eeReq(t, srv, acct.sess, "PUT", f11Path, map[string]any{"skeleton": recSkel.String(), "sealed": withSmallPatch}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("F11 folded 80-override small patch: got %d %s, want 200", w.Code, w.Body.String())
	}
	// Adding 20 NEW overrides since base + 60 KiB patch overflows 1 MiB bound -> 413 too_large!
	var bigSkel strings.Builder
	bigSkel.WriteString(strings.TrimSuffix(recSkel.String(), "END:VCALENDAR\r\n"))
	for i := 81; i <= 100; i++ {
		day := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC).AddDate(0, 0, i)
		stamp := day.Format("20060102T150405Z")
		bigSkel.WriteString("BEGIN:VEVENT\r\nUID:recur-f11\r\nRECURRENCE-ID:" + stamp + "\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:" + stamp + "\r\nDTEND:" + day.Add(time.Hour).Format("20060102T150405Z") + "\r\nEND:VEVENT\r\n")
	}
	bigSkel.WriteString("END:VCALENDAR\r\n")
	overflowPatch := e2eeMustKCP2(t,
		contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: bytes.Repeat([]byte("A"), 20000)},
		contentkey.PartV2{Kind: contentkey.PartPatch, Seq: 2, Label: "edit", Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: bytes.Repeat([]byte("C"), 60000)},
	)
	w = e2eeReq(t, srv, acct.sess, "PUT", f11Path, map[string]any{"skeleton": bigSkel.String(), "sealed": overflowPatch}, nil)
	if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), "too_large") {
		t.Fatalf("F11 overflow patch: got %d %s, want 413 too_large", w.Code, w.Body.String())
	}

	// Paged changes feed + expired sync token.
	w = e2eeReq(t, srv, acct.sess, "GET", "/api/e2ee/v1/calendars/cal_e2ee_1/changes?limit=1", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("changes page 1: got %d %s", w.Code, w.Body.String())
	}
	var chResp struct {
		Changes   []map[string]any `json:"changes"`
		SyncToken string           `json:"sync_token"`
		HasMore   bool             `json:"has_more"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &chResp)
	if len(chResp.Changes) != 1 || !chResp.HasMore || chResp.SyncToken == "" {
		t.Fatalf("unexpected changes page 1: %+v", chResp)
	}
	w = e2eeReq(t, srv, acct.sess, "GET", "/api/e2ee/v1/calendars/cal_e2ee_1/changes?sync_token=bogus", nil, nil)
	if w.Code != http.StatusGone || !strings.Contains(w.Body.String(), "sync_token_expired") {
		t.Fatalf("bad sync token: got %d %s, want 410 sync_token_expired", w.Code, w.Body.String())
	}

	// DELETE requires If-Match (428 missing, 412 wrong, 204 valid).
	w = e2eeReq(t, srv, acct.sess, "DELETE", objPath, nil, nil)
	if w.Code != http.StatusPreconditionRequired {
		t.Fatalf("DELETE without If-Match: got %d, want 428", w.Code)
	}
	w = e2eeReq(t, srv, acct.sess, "DELETE", objPath, nil, map[string]string{"If-Match": `"wrong"`})
	if w.Code != http.StatusPreconditionFailed {
		t.Fatalf("DELETE wrong If-Match: got %d, want 412", w.Code)
	}
	w = e2eeReq(t, srv, acct.sess, "DELETE", objPath, nil, map[string]string{"If-Match": putResp.ETag})
	if w.Code != http.StatusNoContent {
		t.Fatalf("DELETE valid If-Match: got %d %s, want 204", w.Code, w.Body.String())
	}

	// Outbox refuses plaintext skeleton (even with a valid envelope_record) and missing envelope_record,
	// and accepts valid sealed envelope.
	const msgID = "bXNnLW91dC0yLXJhbmRvbQ"
	skel2 := strings.Replace(e2eeV2Skel("out-2", "ORGANIZER:mailto:"+u.Email), "VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:REQUEST\r\n", 1)
	sealedBody := []byte("sealed-envelope-body")
	ctHash := sha256.Sum256(sealedBody)
	env := contentkey.Envelope{
		Org: string(acct.sess.org), SenderAccount: u.ID, SenderBundleHash: acct.bndHash,
		RecipientAccount: u.ID, InboxKeyVersion: 1, InboxKeyFingerprint: ctHash[:], Method: "REQUEST", UID: "out-2", Sequence: 1,
		DTStamp: "20261206T100000Z", Provenance: "client", SkeletonHash: contentkey.SkeletonHash([]byte(skel2)), MessageID: msgID,
	}
	envRec, err := env.Record(sealedBody)
	if err != nil {
		t.Fatal(err)
	}
	_ = envRec.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: acct.devID}, acct.devKey)
	w = e2eeReq(t, srv, acct.sess, "POST", "/api/e2ee/v1/outbox", map[string]any{
		"recipient": "mailto:e2eea@example.com", "method": "REQUEST", "uid": "out-1", "message_id": msgID,
		"skeleton":        e2eeV2Skel("out-1", "SUMMARY:Plaintext leak"),
		"envelope_record": envRec.Encode(),
		"sealed":          sealedBody,
	}, nil)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "plaintext_refused") {
		t.Fatalf("outbox plaintext skeleton: got %d %s, want 422 plaintext_refused", w.Code, w.Body.String())
	}
	w = e2eeReq(t, srv, acct.sess, "POST", "/api/e2ee/v1/outbox", map[string]any{
		"recipient": "mailto:e2eea@example.com", "method": "REQUEST", "uid": "out-noenv", "message_id": msgID,
		"skeleton": e2eeV2Skel("out-noenv"),
	}, nil)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "plaintext_refused") {
		t.Fatalf("outbox missing envelope_record: got %d %s, want 422 plaintext_refused", w.Code, w.Body.String())
	}
	w = e2eeReq(t, srv, acct.sess, "POST", "/api/e2ee/v1/outbox", map[string]any{
		"recipient": "mailto:e2eea@example.com", "method": "REQUEST", "uid": "out-2", "message_id": msgID,
		"skeleton": skel2, "envelope_record": envRec.Encode(), "sealed": sealedBody,
	}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("valid sealed outbox: got %d %s, want 202", w.Code, w.Body.String())
	}
}

// TestE2EEDatabaseWALAndBackupHoldNoMarkerTitle is the P3 required marker-title grep test:
// after writing sealed events whose plaintext carries a unique marker string, every byte of the
// live SQLite database, WAL, SHM and VACUUM INTO backup holds zero occurrences of the marker.
func TestE2EEDatabaseWALAndBackupHoldNoMarkerTitle(t *testing.T) {
	const marker = "MARKER_TOP_SECRET_TITLE_9F42E1A7"

	srv, st, cfg := setupTestServerOpts(t, true, nil)
	st.RequireSealed(true)
	dbPath := filepath.Join(cfg.Database.DataDir, "kycalendar.db")
	backupPath := filepath.Join(cfg.Database.DataDir, "backup.db")

	ctx := context.Background()
	u := &store.User{ID: "usr_grep", Username: "grepuser", Email: "grep@example.com", Role: "user", Status: "active"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	acct := enrollAccount(t, srv, makeE2EESession(t, st, cfg, u), "dev-grep-1")
	createSealedCalViaAPI(t, srv, acct, "cal_grep_1")

	// Seal the marker title inside real format v2 CalendarKey.SealV2 ciphertext.
	calKey, err := contentkey.NewCalendarKey("cal_grep_1", 1)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		uid := fmt.Sprintf("grep-uid-%d", i)
		plainContent := []byte(fmt.Sprintf(`{"summary":"%s #%d","description":"Confidential %s"}`, marker, i, marker))
		sealedPart, err := calKey.SealV2(string(acct.sess.org), contentkey.PartV2{
			Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client",
		}, uid, plainContent)
		if err != nil {
			t.Fatal(err)
		}
		kcp2 := e2eeMustKCP2(t, sealedPart)
		path := fmt.Sprintf("/api/e2ee/v1/calendars/cal_grep_1/objects/grep-%d.ics", i)
		w := e2eeReq(t, srv, acct.sess, "PUT", path, map[string]any{
			"skeleton": e2eeV2Skel(uid),
			"sealed":   kcp2,
		}, nil)
		if w.Code != http.StatusCreated {
			t.Fatalf("PUT sealed event %d: got %d %s", i, w.Code, w.Body.String())
		}
	}

	// Confirm the sealed rows actually landed in the DB so the grep is non-vacuous.
	objs, err := st.Calendars().ListObjects(ctx, "cal_grep_1")
	if err != nil || len(objs) != 5 {
		t.Fatalf("expected 5 sealed objects in DB, got %d err=%v", len(objs), err)
	}

	// Take a live SQLite backup via VACUUM INTO while the WAL is active.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", backupPath)); err != nil {
		t.Fatalf("VACUUM INTO backup: %v", err)
	}

	// Scan every byte of DB, WAL, SHM (if present) and backup for the marker string.
	markerBytes := []byte(marker)
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm", backupPath} {
		data, rerr := os.ReadFile(p)
		if os.IsNotExist(rerr) {
			if p == dbPath || p == backupPath {
				t.Fatalf("expected file %s to exist", p)
			}
			continue
		}
		if rerr != nil {
			t.Fatalf("read %s: %v", p, rerr)
		}
		if bytes.Contains(data, markerBytes) {
			t.Fatalf("PLAINTEXT LEAK: marker %q found in %s (%d bytes)", marker, filepath.Base(p), len(data))
		}
	}
}

// TestE2EEUnverifiedWebSessionRefusedOnAllSigningRoutes verifies P2 L1507-1510: after enrollment,
// an unverified web session (valid session cookie + CSRF, no X-Ky-Device-Proof) gets 403
// verified_device_required on every chain/key signing route, and DPoP proof replays are refused.
func TestE2EEUnverifiedWebSessionRefusedOnAllSigningRoutes(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()

	u := &store.User{ID: "usr_web", Username: "webuser", Email: "web@example.com", Role: "user", Status: "active"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	acct := enrollAccount(t, srv, makeE2EESession(t, st, cfg, u), "dev-web-1")
	createSealedCalViaAPI(t, srv, acct, "cal_web_1")
	if err := st.Groups().CreateGroup(ctx, &store.Group{ID: "grp_web_1", DisplayName: "Web", Members: []string{u.ID}}); err != nil {
		t.Fatal(err)
	}

	signingRoutes := []struct {
		method, path string
	}{
		{"POST", "/api/e2ee/v1/accounts/me/chains/bundle"},
		{"POST", "/api/e2ee/v1/accounts/me/chains/device"},
		{"POST", "/api/e2ee/v1/accounts/me/chains/slot"},
		{"POST", "/api/e2ee/v1/accounts/me/chains/pins"},
		{"POST", "/api/e2ee/v1/calendars"},
		{"PUT", "/api/e2ee/v1/accounts/me/previous-keys/1"},
		{"POST", "/api/e2ee/v1/org/root"},
		{"POST", "/api/e2ee/v1/calendars/cal_web_1/chains/calendar"},
		{"POST", "/api/e2ee/v1/calendars/cal_web_1/chains/grant"},
		{"POST", "/api/e2ee/v1/groups/grp_web_1/chains/roster"},
		{"POST", "/api/e2ee/v1/groups/grp_web_1/chains/group"},
	}
	for _, rt := range signingRoutes {
		w := e2eeReq(t, srv, acct.sess, rt.method, rt.path, map[string]any{}, nil)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "verified_device_required") {
			t.Fatalf("%s %s without device proof: got %d %s, want 403 verified_device_required", rt.method, rt.path, w.Code, w.Body.String())
		}
	}

	// Passphrase slot kind is refused (EE2); passkey slot is allowed for an unverified web session.
	w := e2eeReq(t, srv, acct.sess, "PUT", "/api/e2ee/v1/accounts/me/slots/slot-pw", map[string]any{
		"kind": "passphrase", "wrapped": []byte("x"),
	}, nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("passphrase slot: got %d %s, want 422", w.Code, w.Body.String())
	}
	w = e2eeReq(t, srv, acct.sess, "PUT", "/api/e2ee/v1/accounts/me/slots/slot-pk", map[string]any{
		"kind": "passkey", "wrapped": []byte("pk-wrap"), "public_key": e2eeKemPub(t, 12),
	}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("passkey slot: got %d %s, want 200", w.Code, w.Body.String())
	}

	// DPoP proof replay is refused on the second request.
	proof := makeDeviceProofHeader(t, acct.sess, acct.devID, acct.devKey, "GET", "/api/e2ee/v1/calendars")
	w1 := e2eeReq(t, srv, acct.sess, "GET", "/api/e2ee/v1/calendars", nil, map[string]string{api.HeaderDeviceProof: proof})
	if w1.Code != http.StatusOK {
		t.Fatalf("first DPoP request: got %d %s, want 200", w1.Code, w1.Body.String())
	}
	w2 := e2eeReq(t, srv, acct.sess, "GET", "/api/e2ee/v1/calendars", nil, map[string]string{api.HeaderDeviceProof: proof})
	if w2.Code != http.StatusUnauthorized || !strings.Contains(w2.Body.String(), "bad_device_proof") {
		t.Fatalf("replayed DPoP request: got %d %s, want 401 bad_device_proof", w2.Code, w2.Body.String())
	}
}

// TestE2EEPreCommitDeviceRevocationStopsSessionImmediately verifies EE9(1) / P2 L1580-1581:
// when a verified device submits a validly signed device revoke whose cutoff CAS fails with
// 409 cutoff_stale, the server still records the target device as revoked BEFORE the CAS so
// the revoked device's very next request is immediately refused with 403 device_revoked.
func TestE2EEPreCommitDeviceRevocationStopsSessionImmediately(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()

	u := &store.User{ID: "usr_rev", Username: "revuser", Email: "rev@example.com", Role: "user", Status: "active"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	acct1 := enrollAccount(t, srv, makeE2EESession(t, st, cfg, u), "dev-1")
	org := string(acct1.sess.org)

	// Add second device dev-2 using dev-1's verified device proof.
	dk2 := e2eeHybridKey(t)
	dev2Rec, dev2Bytes := e2eeSignRec(t, contentkey.TypeDevice, org,
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: "dev-1"}, acct1.devKey,
		[]byte(u.ID), []byte("2"), e2eeBindList(acct1.devHash), []byte("add"), []byte("dev-2"),
		e2eeKemPub(t, 20), dk2.Public().Bytes(), []byte("ios"), e2eeEmptyList(t), e2eeEmptyList(t))
	d2h := dev2Rec.Hash()
	w := e2eeReq(t, srv, acct1.sess, "POST", "/api/e2ee/v1/accounts/me/chains/device",
		map[string]any{"record": dev2Bytes}, acct1.proofHeaders(t, "POST", "/api/e2ee/v1/accounts/me/chains/device"))
	if w.Code != http.StatusCreated {
		t.Fatalf("add dev-2: got %d %s", w.Code, w.Body.String())
	}

	// Confirm dev-2 currently authenticates cleanly.
	acct2 := enrolledAccount{sess: makeE2EESession(t, st, cfg, u), idKey: acct1.idKey, devID: "dev-2", devKey: dk2, devHash: d2h[:], bndHash: acct1.bndHash}
	w = e2eeReq(t, srv, acct2.sess, "GET", "/api/e2ee/v1/calendars", nil, acct2.proofHeaders(t, "GET", "/api/e2ee/v1/calendars"))
	if w.Code != http.StatusOK {
		t.Fatalf("dev-2 before revoke: got %d %s, want 200", w.Code, w.Body.String())
	}

	// Create calendar chain #1 (oldHash) and advance it to #2 so oldHash is stale.
	oldCalHash := createSealedCalViaAPI(t, srv, acct1, "cal_rev_1")
	holders := e2eeBindList(e2eeBindFields([]byte("account"), []byte(u.ID), acct1.bndHash, []byte("no")))
	wraps := e2eeBindList(e2eeBindFields([]byte("2"), []byte("account"), []byte(u.ID), e2eeSum32([]byte("w2"))))
	_, cal2Bytes := e2eeSignRec(t, contentkey.TypeChain, org,
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: "dev-1"}, acct1.devKey,
		[]byte("calendar"), []byte("cal_rev_1"), []byte("2"), []byte("2"), e2eeBindList(oldCalHash), []byte("rotate"),
		e2eeKemPub(t, 21), holders, wraps, nil, nil)
	w = e2eeReq(t, srv, acct1.sess, "POST", "/api/e2ee/v1/calendars/cal_rev_1/chains/calendar",
		map[string]any{"record": cal2Bytes}, acct1.proofHeaders(t, "POST", "/api/e2ee/v1/calendars/cal_rev_1/chains/calendar"))
	if w.Code != http.StatusCreated {
		t.Fatalf("advance calendar chain: got %d %s", w.Code, w.Body.String())
	}

	// dev-1 submits a validly signed revoke of dev-2 naming stale oldCalHash with current="yes".
	var oldCalArr [32]byte
	copy(oldCalArr[:], oldCalHash)
	staleCutoffs, err := contentkey.EncodeCutoffs(contentkey.Cutoff{ChainID: contentkey.ChainID("calendar", "cal_rev_1"), Head: oldCalArr, Current: true})
	if err != nil {
		t.Fatal(err)
	}
	_, revBytes := e2eeSignRec(t, contentkey.TypeDevice, org,
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: "dev-1"}, acct1.devKey,
		[]byte(u.ID), []byte("3"), e2eeBindList(d2h[:]), []byte("revoke"), []byte("dev-2"),
		nil, nil, nil, staleCutoffs, e2eeEmptyList(t))
	w = e2eeReq(t, srv, acct1.sess, "POST", "/api/e2ee/v1/accounts/me/chains/device",
		map[string]any{"record": revBytes}, acct1.proofHeaders(t, "POST", "/api/e2ee/v1/accounts/me/chains/device"))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "cutoff_stale") {
		t.Fatalf("stale revoke submit: got %d %s, want 409 cutoff_stale", w.Code, w.Body.String())
	}

	// Even though the revoke did NOT commit, dev-2 is refused immediately (403 device_revoked)!
	w = e2eeReq(t, srv, acct2.sess, "GET", "/api/e2ee/v1/calendars", nil, acct2.proofHeaders(t, "GET", "/api/e2ee/v1/calendars"))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "device_revoked") {
		t.Fatalf("dev-2 after pre-commit revoke: got %d %s, want 403 device_revoked", w.Code, w.Body.String())
	}
	// dev-1 remains active and unaffected.
	w = e2eeReq(t, srv, acct1.sess, "GET", "/api/e2ee/v1/calendars", nil, acct1.proofHeaders(t, "GET", "/api/e2ee/v1/calendars"))
	if w.Code != http.StatusOK {
		t.Fatalf("dev-1 should still work: got %d %s", w.Code, w.Body.String())
	}
}

// TestE2EEOrgAdminCutoffMetadataWithoutContentOrPersonalGraph verifies EE13 / round 11 Gemini L1
// (narrowed round 14): an org admin can fetch org-root, org roster chains, non-personal calendar
// grant chains and public key-version chains for cutoff signing, but receives NO wrap, private
// key, decryptable content, or personal sharing graph.
func TestE2EEOrgAdminCutoffMetadataWithoutContentOrPersonalGraph(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()

	// Seed org-a in multi-tenant style (admin is a customer org admin listed in org-root).
	multiTenant(t, st)
	if err := st.ApplyOrgs(ctx, "org-staff", []store.MirroredOrg{
		{ID: "org-a", Status: "active", Revision: 1, Enabled: true, Quotas: "{}"},
	}, 1); err != nil {
		t.Fatal(err)
	}
	orgAdminUser := &store.User{ID: "usr_org_adm", Username: "orgadm", Email: "orgadm@a.example", Role: "admin", Status: "active", OrgID: "org-a"}
	aliceUser := &store.User{ID: "usr_alice", Username: "alice", Email: "alice@a.example", Role: "user", Status: "active", OrgID: "org-a"}
	for _, u := range []*store.User{orgAdminUser, aliceUser} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	admAcct := enrollAccount(t, srv, makeE2EESession(t, st, cfg, orgAdminUser), "dev-adm-1")
	aliceAcct := enrollAccount(t, srv, makeE2EESession(t, st, cfg, aliceUser), "dev-alice-1")

	// Commit org-root genesis naming usr_org_adm as org admin.
	_, rootBytes := e2eeSignRec(t, contentkey.TypeOrgRoot, "org-a",
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: orgAdminUser.ID, Version: admAcct.devID}, admAcct.devKey,
		[]byte("1"), e2eeEmptyList(t), []byte("genesis"), []byte(orgAdminUser.ID), admAcct.bndHash,
		e2eeEmptyList(t), []byte("admin-signed"), e2eeEmptyList(t), e2eeEmptyList(t))
	w := e2eeReq(t, srv, admAcct.sess, "POST", "/api/e2ee/v1/org/root",
		map[string]any{"record": rootBytes}, admAcct.proofHeaders(t, "POST", "/api/e2ee/v1/org/root"))
	if w.Code != http.StatusCreated {
		t.Fatalf("org-root genesis: got %d %s", w.Code, w.Body.String())
	}

	// Create Alice's PERSONAL calendar + sealed event + wrap.
	createSealedCalViaAPI(t, srv, aliceAcct, "cal_alice_pers")
	secretCT := []byte("UNIQUE_SECRET_CIPHERTEXT_PAYLOAD_7711")
	kcp2 := e2eeMustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: secretCT})
	w = e2eeReq(t, srv, aliceAcct.sess, "PUT", "/api/e2ee/v1/calendars/cal_alice_pers/objects/pers.ics",
		map[string]any{"skeleton": e2eeV2Skel("pers-1"), "sealed": kcp2}, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("put personal event: got %d %s", w.Code, w.Body.String())
	}

	// Create group grp_eng (Alice is member, orgAdmin is NOT) and non-personal group calendar cal_eng_shared.
	if err := st.Groups().CreateGroup(ctx, &store.Group{ID: "grp_eng", DisplayName: "Engineering", OrgID: "org-a", Members: []string{aliceUser.ID}}); err != nil {
		t.Fatal(err)
	}
	sharedWrap := []byte("UNIQUE_WRAPPED_SEED_BYTES_9933_NEVER_FOR_ADMIN_1234567890123456")
	gh := e2eeSum32([]byte("grp-eng-head"))
	_, gWrapRec := e2eeSignRec(t, contentkey.TypeWrap, "org-a",
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: aliceUser.ID, Version: aliceAcct.devID}, aliceAcct.devKey,
		[]byte("calendar"), []byte("cal_eng_shared"), []byte("1"), []byte("group"), []byte("grp_eng"), []byte("1"), gh, e2eeSum32(sharedWrap))
	gHolders := e2eeBindList(e2eeBindFields([]byte("group"), []byte("grp_eng"), gh, []byte("no")))
	gWraps := e2eeBindList(e2eeBindFields([]byte("1"), []byte("group"), []byte("grp_eng"), e2eeSum32(sharedWrap)))
	_, gChainRec := e2eeSignRec(t, contentkey.TypeChain, "org-a",
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: aliceUser.ID, Version: aliceAcct.devID}, aliceAcct.devKey,
		[]byte("calendar"), []byte("cal_eng_shared"), []byte("1"), []byte("1"), e2eeEmptyList(t), []byte("create"),
		e2eeKemPub(t, 30), gHolders, gWraps, nil, nil)
	if err := st.E2EE().CreateSealedCalendar(ctx, "org-a", &store.Calendar{
		ID: "cal_eng_shared", OrgID: "org-a", OwnerKind: "group", OwnerID: "cal_eng_shared", Slug: "eng", Components: []string{"VEVENT"},
	}, e2eeTestMeta(t, "org-a", "cal_eng_shared", 1, "eng"), gChainRec, gWrapRec, sharedWrap, 0); err != nil {
		t.Fatalf("CreateSealedCalendar group: %v", err)
	}
	if err := st.Org("org-a").SetGrant(ctx, store.CalendarGrant{CalendarID: "cal_eng_shared", GroupID: "grp_eng", Role: "manager"}); err != nil {
		t.Fatal(err)
	}
	// Seed a roster record on grp_eng and a grant record on cal_eng_shared.
	_, rosterRec := e2eeSignRec(t, contentkey.TypeRoster, "org-a",
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: orgAdminUser.ID, Version: admAcct.devID}, admAcct.devKey,
		[]byte("grp_eng"), []byte("1"), e2eeEmptyList(t), []byte("add"), []byte(aliceUser.ID), aliceAcct.bndHash, []byte("yes"), e2eeEmptyList(t), e2eeEmptyList(t))
	w = e2eeReq(t, srv, admAcct.sess, "POST", "/api/e2ee/v1/groups/grp_eng/chains/roster",
		map[string]any{"record": rosterRec}, admAcct.proofHeaders(t, "POST", "/api/e2ee/v1/groups/grp_eng/chains/roster"))
	if w.Code != http.StatusCreated {
		t.Fatalf("admin append roster: got %d %s", w.Code, w.Body.String())
	}

	// Org admin fetches allowed cutoff metadata endpoints (all 200 OK).
	allowedPaths := []string{
		"/api/e2ee/v1/org/root",
		"/api/e2ee/v1/org/admin-chains",
		"/api/e2ee/v1/groups/grp_eng/chains/roster",
		"/api/e2ee/v1/groups/grp_eng/chains/group",
		"/api/e2ee/v1/calendars/cal_eng_shared/chains/grant",
		"/api/e2ee/v1/calendars/cal_eng_shared/chains/calendar",
	}
	var allAdminBodies bytes.Buffer
	for _, p := range allowedPaths {
		w = e2eeReq(t, srv, admAcct.sess, "GET", p, nil, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("org admin GET %s: got %d %s, want 200", p, w.Code, w.Body.String())
		}
		allAdminBodies.Write(w.Body.Bytes())
	}
	// Verify admin-chains listed cal_eng_shared and grp_eng, NEVER cal_alice_pers, NO wrap or ciphertext.
	combined := allAdminBodies.String()
	if !strings.Contains(combined, "cal_eng_shared") || !strings.Contains(combined, "grp_eng") {
		t.Fatalf("expected non-personal calendar and group in org admin metadata")
	}
	for _, forbidden := range []string{
		"cal_alice_pers",
		base64.StdEncoding.EncodeToString(sharedWrap),
		base64.StdEncoding.EncodeToString(secretCT),
	} {
		if strings.Contains(combined, forbidden) {
			t.Fatalf("org admin response leaked forbidden token %q", forbidden)
		}
	}

	// Personal calendar chains are 404 to org admin; calendar objects, changes, wraps and calendars are 403!
	for _, p := range []string{
		"/api/e2ee/v1/calendars/cal_alice_pers/chains/grant",
		"/api/e2ee/v1/calendars/cal_alice_pers/chains/calendar",
	} {
		w = e2eeReq(t, srv, admAcct.sess, "GET", p, nil, nil)
		if w.Code != http.StatusNotFound {
			t.Fatalf("org admin GET %s: got %d %s, want 404", p, w.Code, w.Body.String())
		}
	}
	for _, p := range []string{
		"/api/e2ee/v1/calendars/cal_eng_shared/objects/pers.ics",
		"/api/e2ee/v1/calendars/cal_eng_shared/changes",
		"/api/e2ee/v1/accounts/me/wraps",
		"/api/e2ee/v1/calendars",
	} {
		w = e2eeReq(t, srv, admAcct.sess, "GET", p, nil, nil)
		if w.Code != http.StatusForbidden {
			t.Fatalf("org admin GET %s: got %d %s, want 403", p, w.Code, w.Body.String())
		}
	}
	// Org admin cannot sign group key-version chain or calendar key-version chain without membership/grant (EE22).
	w = e2eeReq(t, srv, admAcct.sess, "POST", "/api/e2ee/v1/groups/grp_eng/chains/group",
		map[string]any{"record": gChainRec}, admAcct.proofHeaders(t, "POST", "/api/e2ee/v1/groups/grp_eng/chains/group"))
	if w.Code != http.StatusForbidden {
		t.Fatalf("org admin POST group key chain: got %d %s, want 403", w.Code, w.Body.String())
	}
	w = e2eeReq(t, srv, admAcct.sess, "POST", "/api/e2ee/v1/calendars/cal_eng_shared/chains/calendar",
		map[string]any{"record": gChainRec}, admAcct.proofHeaders(t, "POST", "/api/e2ee/v1/calendars/cal_eng_shared/chains/calendar"))
	if w.Code != http.StatusNotFound {
		t.Fatalf("org admin POST calendar key chain: got %d %s, want 404", w.Code, w.Body.String())
	}
}

// TestE2EEOrgRootGenesisRequiresAdminInMultiTenant verifies EE22: in multi-tenant mode, a
// non-admin member with a verified device cannot create org-root genesis naming themselves,
// and an admin's genesis must name the acting admin.
func TestE2EEOrgRootGenesisRequiresAdminInMultiTenant(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()
	multiTenant(t, st)
	if err := st.ApplyOrgs(ctx, "org-staff", []store.MirroredOrg{
		{ID: "org-gen", Status: "active", Revision: 1, Enabled: true, Quotas: "{}"},
	}, 1); err != nil {
		t.Fatal(err)
	}
	member := &store.User{ID: "usr_gen_mem", Username: "genmem", Email: "mem@gen.example", Role: "user", Status: "active", OrgID: "org-gen"}
	adminU := &store.User{ID: "usr_gen_adm", Username: "genadm", Email: "adm@gen.example", Role: "admin", Status: "active", OrgID: "org-gen"}
	for _, u := range []*store.User{member, adminU} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	memAcct := enrollAccount(t, srv, makeE2EESession(t, st, cfg, member), "dev-gen-mem")
	admAcct := enrollAccount(t, srv, makeE2EESession(t, st, cfg, adminU), "dev-gen-adm")

	// Non-admin member posts self-signed genesis -> must be 403, and admin-chains remains 403.
	_, memGenesis := e2eeSignRec(t, contentkey.TypeOrgRoot, "org-gen",
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: member.ID, Version: memAcct.devID}, memAcct.devKey,
		[]byte("1"), e2eeEmptyList(t), []byte("genesis"), []byte(member.ID), memAcct.bndHash,
		e2eeEmptyList(t), []byte("admin-signed"), e2eeEmptyList(t), e2eeEmptyList(t))
	w := e2eeReq(t, srv, memAcct.sess, "POST", "/api/e2ee/v1/org/root",
		map[string]any{"record": memGenesis}, memAcct.proofHeaders(t, "POST", "/api/e2ee/v1/org/root"))
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-admin genesis in multi-tenant: got %d %s, want 403", w.Code, w.Body.String())
	}
	w = e2eeReq(t, srv, memAcct.sess, "GET", "/api/e2ee/v1/org/admin-chains", nil, nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-admin GET /org/admin-chains after rejected genesis: got %d %s, want 403", w.Code, w.Body.String())
	}

	// Admin posting genesis naming a different account -> 403.
	_, wrongAdmGenesis := e2eeSignRec(t, contentkey.TypeOrgRoot, "org-gen",
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: adminU.ID, Version: admAcct.devID}, admAcct.devKey,
		[]byte("1"), e2eeEmptyList(t), []byte("genesis"), []byte(member.ID), memAcct.bndHash,
		e2eeEmptyList(t), []byte("admin-signed"), e2eeEmptyList(t), e2eeEmptyList(t))
	w = e2eeReq(t, srv, admAcct.sess, "POST", "/api/e2ee/v1/org/root",
		map[string]any{"record": wrongAdmGenesis}, admAcct.proofHeaders(t, "POST", "/api/e2ee/v1/org/root"))
	if w.Code != http.StatusForbidden {
		t.Fatalf("admin genesis naming another account: got %d %s, want 403", w.Code, w.Body.String())
	}

	// Admin posting genesis naming themselves -> 201.
	_, okGenesis := e2eeSignRec(t, contentkey.TypeOrgRoot, "org-gen",
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: adminU.ID, Version: admAcct.devID}, admAcct.devKey,
		[]byte("1"), e2eeEmptyList(t), []byte("genesis"), []byte(adminU.ID), admAcct.bndHash,
		e2eeEmptyList(t), []byte("admin-signed"), e2eeEmptyList(t), e2eeEmptyList(t))
	w = e2eeReq(t, srv, admAcct.sess, "POST", "/api/e2ee/v1/org/root",
		map[string]any{"record": okGenesis}, admAcct.proofHeaders(t, "POST", "/api/e2ee/v1/org/root"))
	if w.Code != http.StatusCreated {
		t.Fatalf("admin genesis naming self: got %d %s, want 201", w.Code, w.Body.String())
	}
}

// TestE2EEOrgRootAdminSignedRefusedWhilePersonalGroupGrantExists verifies EE22 / round 14 Opus N5:
// an org-root genesis, policy or re-root switching to admin-signed is refused (409 with count only,
// never the personal calendar ID) while any personal calendar is granted to a group, and succeeds
// once the grant is removed.
func TestE2EEOrgRootAdminSignedRefusedWhilePersonalGroupGrantExists(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()
	multiTenant(t, st)
	if err := st.ApplyOrgs(ctx, "org-staff", []store.MirroredOrg{
		{ID: "org-pol", Status: "active", Revision: 1, Enabled: true, Quotas: "{}"},
	}, 1); err != nil {
		t.Fatal(err)
	}
	alice := &store.User{ID: "usr_pol_alice", Username: "polalice", Email: "alice@pol.example", Role: "user", Status: "active", OrgID: "org-pol"}
	adminU := &store.User{ID: "usr_pol_adm", Username: "poladm", Email: "adm@pol.example", Role: "admin", Status: "active", OrgID: "org-pol"}
	for _, u := range []*store.User{alice, adminU} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	aliceAcct := enrollAccount(t, srv, makeE2EESession(t, st, cfg, alice), "dev-pol-alice")
	admAcct := enrollAccount(t, srv, makeE2EESession(t, st, cfg, adminU), "dev-pol-adm")

	createSealedCalViaAPI(t, srv, aliceAcct, "cal_pol_pers")
	if err := st.Groups().CreateGroup(ctx, &store.Group{ID: "grp_pol", DisplayName: "PolGroup", OrgID: "org-pol", Members: []string{alice.ID}}); err != nil {
		t.Fatal(err)
	}
	// Seed a group grant on Alice's personal calendar directly (simulating a confirm-mode personal->group grant).
	execSQL(t, cfg, `INSERT INTO calendar_grants (calendar_id, group_id, role, org_id) VALUES ('cal_pol_pers', 'grp_pol', 'reader', 'org-pol')`)

	_, admSignedGenesis := e2eeSignRec(t, contentkey.TypeOrgRoot, "org-pol",
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: adminU.ID, Version: admAcct.devID}, admAcct.devKey,
		[]byte("1"), e2eeEmptyList(t), []byte("genesis"), []byte(adminU.ID), admAcct.bndHash,
		e2eeEmptyList(t), []byte("admin-signed"), e2eeEmptyList(t), e2eeEmptyList(t))
	w := e2eeReq(t, srv, admAcct.sess, "POST", "/api/e2ee/v1/org/root",
		map[string]any{"record": admSignedGenesis}, admAcct.proofHeaders(t, "POST", "/api/e2ee/v1/org/root"))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "personal_group_grants_exist") {
		t.Fatalf("admin-signed genesis with personal->group grant: got %d %s, want 409 personal_group_grants_exist", w.Code, w.Body.String())
	}
	var conflictBody struct {
		Count int `json:"count"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &conflictBody)
	if conflictBody.Count != 1 {
		t.Fatalf("expected count=1, got %+v (%s)", conflictBody, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "cal_pol_pers") {
		t.Fatalf("conflict response leaked personal calendar ID: %s", w.Body.String())
	}

	// Remove the personal->group grant; posting the same admin-signed genesis now succeeds (201).
	execSQL(t, cfg, `DELETE FROM calendar_grants WHERE calendar_id = 'cal_pol_pers' AND group_id = 'grp_pol'`)
	w = e2eeReq(t, srv, admAcct.sess, "POST", "/api/e2ee/v1/org/root",
		map[string]any{"record": admSignedGenesis}, admAcct.proofHeaders(t, "POST", "/api/e2ee/v1/org/root"))
	if w.Code != http.StatusCreated {
		t.Fatalf("admin-signed genesis after removing personal->group grant: got %d %s, want 201", w.Code, w.Body.String())
	}
}

// TestE2EEIdentityResetRefusedForUnverifiedSessionWhileDeviceActive verifies P2 L1500-1510 / EE18:
// while the account has an active verified device, an unverified web session cannot commit an
// identity reset or mark active devices revoked, and any revoked_ids in a reset must match signed
// revoke records in device_records.
func TestE2EEIdentityResetRefusedForUnverifiedSessionWhileDeviceActive(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()

	u := &store.User{ID: "usr_rst", Username: "rstuser", Email: "rst@example.com", Role: "user", Status: "active"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	acct := enrollAccount(t, srv, makeE2EESession(t, st, cfg, u), "dev-rst-1")
	org := string(acct.sess.org)

	newIK := e2eeHybridKey(t)
	_, resetBundle := e2eeSignRec(t, contentkey.TypeBundle, org,
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "2"}, newIK,
		[]byte(u.ID), []byte(u.Email), []byte("2"), e2eeBindList(acct.bndHash),
		[]byte("2"), newIK.Public().Bytes(),
		[]byte("2"), e2eeKemPub(t, 50),
		[]byte("2"), e2eeKemPub(t, 51),
		nil, nil, e2eeEmptyList(t))

	// Unverified session (no X-Ky-Device-Proof) attempting reset while dev-rst-1 is active -> 403 verified_device_required.
	w := e2eeReq(t, srv, acct.sess, "POST", "/api/e2ee/v1/accounts/me/reset", map[string]any{
		"bundle_record": resetBundle,
		"revoked_ids":   []string{acct.devID},
	}, nil)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "verified_device_required") {
		t.Fatalf("unverified reset while active device exists: got %d %s, want 403 verified_device_required", w.Code, w.Body.String())
	}

	// Enrolled device's next proof-bearing request must still succeed (not revoked!).
	w = e2eeReq(t, srv, acct.sess, "GET", "/api/e2ee/v1/calendars", nil, acct.proofHeaders(t, "GET", "/api/e2ee/v1/calendars"))
	if w.Code != http.StatusOK {
		t.Fatalf("enrolled device after refused reset: got %d %s, want 200", w.Code, w.Body.String())
	}

	// Even WITH a verified device proof, revoked_ids not backed by a signed revoke record in device_records is refused (400).
	w = e2eeReq(t, srv, acct.sess, "POST", "/api/e2ee/v1/accounts/me/reset", map[string]any{
		"bundle_record": resetBundle,
		"revoked_ids":   []string{"dev-unbacked"},
	}, acct.proofHeaders(t, "POST", "/api/e2ee/v1/accounts/me/reset"))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_parts") {
		t.Fatalf("reset with unbacked revoked_ids: got %d %s, want 400 invalid_parts", w.Code, w.Body.String())
	}
}

// TestE2EESlotOverwriteRequiresVerifiedDevice verifies EE2/EE18: once enrolled, an unverified
// session cannot overwrite an existing slot (409) or write recovery/device slots (403), while
// inserting a brand-new passkey slot still succeeds (200).
func TestE2EESlotOverwriteRequiresVerifiedDevice(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()

	u := &store.User{ID: "usr_slotov", Username: "slotov", Email: "slotov@example.com", Role: "user", Status: "active"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	acct := enrollAccount(t, srv, makeE2EESession(t, st, cfg, u), "dev-slot-1")
	devSlotID := "slot-" + acct.devID
	origWrap := []byte("original-device-slot-wrap-bytes")

	// Seed the existing device slot using verified device proof.
	w := e2eeReq(t, srv, acct.sess, "PUT", "/api/e2ee/v1/accounts/me/slots/"+devSlotID, map[string]any{
		"kind": "device", "wrapped": origWrap, "public_key": e2eeKemPub(t, 52),
	}, acct.proofHeaders(t, "PUT", "/api/e2ee/v1/accounts/me/slots/"+devSlotID))
	if w.Code != http.StatusOK {
		t.Fatalf("seed device slot: got %d %s", w.Code, w.Body.String())
	}

	// Unverified session trying to overwrite existing device slot with kind="device" -> 403 verified_device_required.
	w = e2eeReq(t, srv, acct.sess, "PUT", "/api/e2ee/v1/accounts/me/slots/"+devSlotID, map[string]any{
		"kind": "device", "wrapped": []byte("hijacked"),
	}, nil)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "verified_device_required") {
		t.Fatalf("unverified device slot overwrite: got %d %s, want 403 verified_device_required", w.Code, w.Body.String())
	}

	// Unverified session trying to overwrite existing device slot with kind="passkey" -> 409 slot_exists.
	w = e2eeReq(t, srv, acct.sess, "PUT", "/api/e2ee/v1/accounts/me/slots/"+devSlotID, map[string]any{
		"kind": "passkey", "wrapped": []byte("hijacked-pk"),
	}, nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("unverified passkey overwrite of existing slot: got %d %s, want 409", w.Code, w.Body.String())
	}

	// Original wrapped bytes must be completely intact.
	w = e2eeReq(t, srv, acct.sess, "GET", "/api/e2ee/v1/accounts/me/slots", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET slots: got %d %s", w.Code, w.Body.String())
	}
	var slotsResp struct {
		Slots []struct {
			SlotID  string `json:"slot_id"`
			Wrapped []byte `json:"wrapped"`
		} `json:"slots"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &slotsResp)
	if len(slotsResp.Slots) != 1 || slotsResp.Slots[0].SlotID != devSlotID || !bytes.Equal(slotsResp.Slots[0].Wrapped, origWrap) {
		t.Fatalf("existing slot altered: %+v", slotsResp.Slots)
	}

	// Adding a brand-new passkey slot from the same unverified session still succeeds (200).
	w = e2eeReq(t, srv, acct.sess, "PUT", "/api/e2ee/v1/accounts/me/slots/slot-brand-new-pk", map[string]any{
		"kind": "passkey", "wrapped": []byte("new-passkey-wrap"), "public_key": e2eeKemPub(t, 53),
	}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("unverified insert of brand-new passkey slot: got %d %s, want 200", w.Code, w.Body.String())
	}
}

// TestE2EECrossOrgAndCrossCellMatrixWithValidBodies verifies the P3 cross-org and cross-cell
// matrix with valid bodies and valid device proofs on every /api/e2ee/v1/ route.
func TestE2EECrossOrgAndCrossCellMatrixWithValidBodies(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()

	if err := st.ServeCells([]string{"us-east-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyOrgs(ctx, "org-staff", []store.MirroredOrg{
		{ID: "org-a", Status: "active", Revision: 1, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
		{ID: "org-b", Status: "active", Revision: 1, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
		{ID: "org-offcell", Status: "active", Revision: 1, Enabled: true, HomeRegion: "eu-west-1", Quotas: "{}"},
	}, 1); err != nil {
		t.Fatal(err)
	}
	uA := &store.User{ID: "usr_co_a", Username: "coa", Email: "coa@a.example", Role: "user", Status: "active", OrgID: "org-a"}
	uB := &store.User{ID: "usr_co_b", Username: "cob", Email: "cob@b.example", Role: "user", Status: "active", OrgID: "org-b"}
	uOff := &store.User{ID: "usr_co_off", Username: "cooff", Email: "cooff@off.example", Role: "user", Status: "active", OrgID: "org-offcell"}
	for _, u := range []*store.User{uA, uB, uOff} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	acctA := enrollAccount(t, srv, makeE2EESession(t, st, cfg, uA), "dev-coa-1")
	acctB := enrollAccount(t, srv, makeE2EESession(t, st, cfg, uB), "dev-cob-1")
	offSess := makeE2EESession(t, st, cfg, uOff)

	createSealedCalViaAPI(t, srv, acctB, "cal_co_b")
	if err := st.Groups().CreateGroup(ctx, &store.Group{ID: "grp_co_b", DisplayName: "OrgB Team", OrgID: "org-b", Members: []string{uB.ID}}); err != nil {
		t.Fatal(err)
	}
	validKCP2 := e2eeMustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("ct-b")})
	w := e2eeReq(t, srv, acctB.sess, "PUT", "/api/e2ee/v1/calendars/cal_co_b/objects/b.ics",
		map[string]any{"skeleton": e2eeV2Skel("b-1"), "sealed": validKCP2}, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("seed org-b object: got %d %s", w.Code, w.Body.String())
	}

	// 1. Cross-org: Org A's verified device sends valid bodies + valid device proofs targeting
	//    Org B's calendar/group/user/inbox -> every call returns 404, matching missing ID byte-for-byte.
	//    Also verify same-org member cannot read another user's private slot or pins chain (404).
	uA2 := &store.User{ID: "usr_co_a2", Username: "coa2", Email: "coa2@a.example", Role: "user", Status: "active", OrgID: "org-a"}
	if err := st.Users().CreateUser(ctx, uA2); err != nil {
		t.Fatal(err)
	}
	enrollAccount(t, srv, makeE2EESession(t, st, cfg, uA2), "dev-coa2-1")
	for _, privKind := range []string{"slot", "pins"} {
		wPriv := e2eeReq(t, srv, acctA.sess, "GET", "/api/e2ee/v1/accounts/usr_co_a2/chains/"+privKind, nil, nil)
		if wPriv.Code != http.StatusNotFound {
			t.Fatalf("same-org GET other user's %s chain: got %d %s, want 404", privKind, wPriv.Code, wPriv.Body.String())
		}
	}
	validPut := map[string]any{"skeleton": e2eeV2Skel("cross-1"), "sealed": validKCP2}
	crossCases := []struct {
		method, otherPath, missingPath string
		body                           any
		extra                          map[string]string
	}{
		{"PUT", "/api/e2ee/v1/calendars/cal_co_b/metadata", "/api/e2ee/v1/calendars/cal_missing/metadata", map[string]any{"sealed_metadata": []byte("x")}, nil},
		{"GET", "/api/e2ee/v1/calendars/cal_co_b/changes", "/api/e2ee/v1/calendars/cal_missing/changes", nil, nil},
		{"GET", "/api/e2ee/v1/calendars/cal_co_b/objects/b.ics", "/api/e2ee/v1/calendars/cal_missing/objects/b.ics", nil, nil},
		{"PUT", "/api/e2ee/v1/calendars/cal_co_b/objects/b.ics", "/api/e2ee/v1/calendars/cal_missing/objects/b.ics", validPut, nil},
		{"DELETE", "/api/e2ee/v1/calendars/cal_co_b/objects/b.ics", "/api/e2ee/v1/calendars/cal_missing/objects/b.ics", nil, map[string]string{"If-Match": "*"}},
		{"GET", "/api/e2ee/v1/accounts/usr_co_b/chains/bundle", "/api/e2ee/v1/accounts/usr_missing/chains/bundle", nil, nil},
		{"GET", "/api/e2ee/v1/accounts/usr_co_b/chains/device", "/api/e2ee/v1/accounts/usr_missing/chains/device", nil, nil},
		{"GET", "/api/e2ee/v1/calendars/cal_co_b/chains/grant", "/api/e2ee/v1/calendars/cal_missing/chains/grant", nil, nil},
		{"POST", "/api/e2ee/v1/calendars/cal_co_b/chains/grant", "/api/e2ee/v1/calendars/cal_missing/chains/grant", map[string]any{"record": []byte("r")}, nil},
		{"GET", "/api/e2ee/v1/groups/grp_co_b/chains/roster", "/api/e2ee/v1/groups/grp_missing/chains/roster", nil, nil},
		{"POST", "/api/e2ee/v1/groups/grp_co_b/chains/roster", "/api/e2ee/v1/groups/grp_missing/chains/roster", map[string]any{"record": []byte("r")}, nil},
	}
	for _, tc := range crossCases {
		wOther := e2eeReq(t, srv, acctA.sess, tc.method, tc.otherPath, tc.body, acctA.proofHeaders(t, tc.method, tc.otherPath, tc.extra))
		wMiss := e2eeReq(t, srv, acctA.sess, tc.method, tc.missingPath, tc.body, acctA.proofHeaders(t, tc.method, tc.missingPath, tc.extra))
		if wOther.Code != http.StatusNotFound || wMiss.Code != http.StatusNotFound || wOther.Body.String() != wMiss.Body.String() {
			t.Fatalf("cross-org %s %s: other=%d %q, missing=%d %q", tc.method, tc.otherPath, wOther.Code, wOther.Body.String(), wMiss.Code, wMiss.Body.String())
		}
	}

	// 2. Cross-cell: Org C (eu-west-1, not served by us-east-1) is refused (403) on EVERY /api/e2ee/v1/ route!
	allRoutes := []struct {
		method, path string
		body         any
	}{
		{"GET", "/api/e2ee/v1/calendars", nil},
		{"POST", "/api/e2ee/v1/calendars", map[string]any{"sealed_metadata": []byte("m")}},
		{"PUT", "/api/e2ee/v1/calendars/cal_x/metadata", map[string]any{"sealed_metadata": []byte("m")}},
		{"GET", "/api/e2ee/v1/calendars/cal_x/changes", nil},
		{"GET", "/api/e2ee/v1/calendars/cal_x/objects/a.ics", nil},
		{"PUT", "/api/e2ee/v1/calendars/cal_x/objects/a.ics", validPut},
		{"DELETE", "/api/e2ee/v1/calendars/cal_x/objects/a.ics", nil},
		{"GET", "/api/e2ee/v1/accounts/me/inbox", nil},
		{"DELETE", "/api/e2ee/v1/accounts/me/inbox/inb_1", nil},
		{"POST", "/api/e2ee/v1/outbox", map[string]any{"recipient": "mailto:x@example.com", "method": "REQUEST", "skeleton": e2eeV2Skel("x")}},
		{"GET", "/api/e2ee/v1/accounts/me/chains/bundle", nil},
		{"POST", "/api/e2ee/v1/accounts/me/chains/bundle", map[string]any{"record": []byte("r")}},
		{"POST", "/api/e2ee/v1/accounts/me/reset", map[string]any{"bundle_record": []byte("r")}},
		{"GET", "/api/e2ee/v1/accounts/me/slots", nil},
		{"PUT", "/api/e2ee/v1/accounts/me/slots/s1", map[string]any{"kind": "passkey", "wrapped": []byte("w")}},
		{"GET", "/api/e2ee/v1/accounts/me/previous-keys", nil},
		{"PUT", "/api/e2ee/v1/accounts/me/previous-keys/1", map[string]any{"sealed_seed": []byte("s")}},
		{"GET", "/api/e2ee/v1/accounts/me/wraps", nil},
		{"GET", "/api/e2ee/v1/accounts/me/pending-shares", nil},
		{"GET", "/api/e2ee/v1/org/root", nil},
		{"POST", "/api/e2ee/v1/org/root", map[string]any{"record": []byte("r")}},
		{"GET", "/api/e2ee/v1/org/admin-chains", nil},
		{"GET", "/api/e2ee/v1/calendars/cal_x/chains/grant", nil},
		{"POST", "/api/e2ee/v1/calendars/cal_x/chains/grant", map[string]any{"record": []byte("r")}},
		{"GET", "/api/e2ee/v1/groups/grp_x/chains/roster", nil},
		{"POST", "/api/e2ee/v1/groups/grp_x/chains/roster", map[string]any{"record": []byte("r")}},
	}
	for _, rt := range allRoutes {
		w := e2eeReq(t, srv, offSess, rt.method, rt.path, rt.body, nil)
		if w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden {
			t.Fatalf("off-cell %s %s: got %d %s, want 401 or 403", rt.method, rt.path, w.Code, w.Body.String())
		}
	}
}

// TestE2EEChainVerificationCacheAndTruncationFailClosed verifies that verified account and org-root
// chains are cached by DB chain head hash (avoiding per-request ML-DSA-65 re-verification while
// invalidating immediately on any head change) and that exceeding maxChainLoad fails closed rather
// than silently verifying a stale prefix.
func TestE2EEChainVerificationCacheAndTruncationFailClosed(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()

	u := &store.User{ID: "usr_cache", Username: "cacheuser", Email: "cache@example.com", Role: "admin", Status: "active"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	sess := makeE2EESession(t, st, cfg, u)
	acct := enrollAccount(t, srv, sess, "dev-cache-1")
	org := string(sess.org)

	// 1. Repeated proof-bearing requests hit the head-keyed cache (only 1 verification after initial miss).
	for i := range 5 {
		w := e2eeReq(t, srv, sess, "GET", "/api/e2ee/v1/accounts/me/slots", nil, acct.proofHeaders(t, "GET", "/api/e2ee/v1/accounts/me/slots"))
		if w.Code != http.StatusOK {
			t.Fatalf("request %d: got %d %s, want 200", i, w.Code, w.Body.String())
		}
	}
	acctAfterHits, _ := api.E2EEChainVerificationsForTest(srv)
	if acctAfterHits != 1 {
		t.Fatalf("expected 1 account chain verification across 5 cached requests, got %d", acctAfterHits)
	}

	// 2. Appending a new device record changes the device chain head hash and immediately invalidates the cache.
	dev2Key := e2eeHybridKey(t)
	dev2Rec, dev2Bytes := e2eeSignRec(t, contentkey.TypeDevice, org,
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: acct.devID}, acct.devKey,
		[]byte(u.ID), []byte("2"), e2eeBindList(acct.devHash), []byte("add"), []byte("dev-cache-2"),
		e2eeKemPub(t, 71), dev2Key.Public().Bytes(), []byte("bridge"), e2eeEmptyList(t), e2eeEmptyList(t))
	w := e2eeReq(t, srv, sess, "POST", "/api/e2ee/v1/accounts/me/chains/device",
		map[string]any{"record": dev2Bytes}, acct.proofHeaders(t, "POST", "/api/e2ee/v1/accounts/me/chains/device"))
	if w.Code != http.StatusCreated {
		t.Fatalf("add dev-cache-2: got %d %s, want 201", w.Code, w.Body.String())
	}
	dev2Hash := dev2Rec.Hash()
	acct2 := enrolledAccount{sess: sess, idKey: acct.idKey, devID: "dev-cache-2", devKey: dev2Key, bndHash: acct.bndHash, devHash: dev2Hash[:]}
	for i := range 3 {
		w = e2eeReq(t, srv, sess, "GET", "/api/e2ee/v1/accounts/me/slots", nil, acct2.proofHeaders(t, "GET", "/api/e2ee/v1/accounts/me/slots"))
		if w.Code != http.StatusOK {
			t.Fatalf("dev-cache-2 request %d: got %d %s, want 200", i, w.Code, w.Body.String())
		}
	}
	acctAfterAdd, _ := api.E2EEChainVerificationsForTest(srv)
	if acctAfterAdd != 2 {
		t.Fatalf("expected 2 account chain verifications after device head change (re-verified once, then cached), got %d", acctAfterAdd)
	}

	// 3. Org-root admin standing is cached by org-root + signer head hashes and invalidates on head change.
	_, genesis := e2eeSignRec(t, contentkey.TypeOrgRoot, org,
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: acct.devID}, acct.devKey,
		[]byte("1"), e2eeEmptyList(t), []byte("genesis"), []byte(u.ID), acct.bndHash,
		e2eeEmptyList(t), []byte("confirm"), e2eeEmptyList(t), e2eeEmptyList(t))
	w = e2eeReq(t, srv, sess, "POST", "/api/e2ee/v1/org/root",
		map[string]any{"record": genesis}, acct.proofHeaders(t, "POST", "/api/e2ee/v1/org/root"))
	if w.Code != http.StatusCreated {
		t.Fatalf("post org-root genesis: got %d %s, want 201", w.Code, w.Body.String())
	}
	for i := range 4 {
		w = e2eeReq(t, srv, sess, "GET", "/api/e2ee/v1/org/admin-chains", nil, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("org admin-chains %d: got %d %s, want 200", i, w.Code, w.Body.String())
		}
	}
	_, rootAfterHits := api.E2EEChainVerificationsForTest(srv)
	if rootAfterHits != 1 {
		t.Fatalf("expected 1 org-root verification across 4 cached admin-chains requests, got %d", rootAfterHits)
	}

	// 4. Append a 3rd device record (revoking dev-cache-1), which changes both device head and org-root signer head.
	revCut, err := contentkey.EncodeCutoffs(contentkey.Cutoff{ChainID: contentkey.ChainID("device", u.ID), Head: dev2Hash, Current: true})
	if err != nil {
		t.Fatal(err)
	}
	_, rev1Bytes := e2eeSignRec(t, contentkey.TypeDevice, org,
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: acct2.devID}, acct2.devKey,
		[]byte(u.ID), []byte("3"), e2eeBindList(dev2Hash[:]), []byte("revoke"), []byte(acct.devID),
		nil, nil, nil, revCut, e2eeEmptyList(t))
	w = e2eeReq(t, srv, sess, "POST", "/api/e2ee/v1/accounts/me/chains/device",
		map[string]any{"record": rev1Bytes}, acct2.proofHeaders(t, "POST", "/api/e2ee/v1/accounts/me/chains/device"))
	if w.Code != http.StatusCreated {
		t.Fatalf("revoke dev-cache-1: got %d %s, want 201", w.Code, w.Body.String())
	}
	// Org-root cache must notice signer's device head changed, re-verify once, and drop admin
	// standing (403) because dev-cache-1 was revoked without an org-root cutoff (Chain core item 4).
	w = e2eeReq(t, srv, sess, "GET", "/api/e2ee/v1/org/admin-chains", nil, nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("org admin-chains after revoking genesis signer without org-root cutoff: got %d %s, want 403", w.Code, w.Body.String())
	}
	_, rootAfterSignerChange := api.E2EEChainVerificationsForTest(srv)
	if rootAfterSignerChange != 2 {
		t.Fatalf("expected org-root re-verification after signer device head change, got %d", rootAfterSignerChange)
	}

	// 5. Truncation fail-closed: with maxChainLoad=2 and 3 device records (revoke at seq 3),
	//    even if revoked_devices were empty, loadChainRecords must fail closed (503) instead of
	//    verifying a stale 2-record prefix that would still treat dev-cache-1 as active.
	execSQL(t, cfg, `DELETE FROM revoked_devices WHERE user_id = 'usr_cache'`)
	api.SetE2EEMaxChainLoadForTest(srv, 2)
	w = e2eeReq(t, srv, sess, "GET", "/api/e2ee/v1/accounts/me/slots", nil, acct.proofHeaders(t, "GET", "/api/e2ee/v1/accounts/me/slots"))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("revoked device past maxChainLoad must fail closed (503), got %d %s", w.Code, w.Body.String())
	}
	w = e2eeReq(t, srv, sess, "GET", "/api/e2ee/v1/accounts/me/slots", nil, acct2.proofHeaders(t, "GET", "/api/e2ee/v1/accounts/me/slots"))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("active device on chain past maxChainLoad must fail closed (503), got %d %s", w.Code, w.Body.String())
	}
	// Restoring cap >= 3 verifies the full 3-record chain: dev-cache-1 is revoked (403) and dev-cache-2 is active (200).
	api.SetE2EEMaxChainLoadForTest(srv, 3)
	w = e2eeReq(t, srv, sess, "GET", "/api/e2ee/v1/accounts/me/slots", nil, acct.proofHeaders(t, "GET", "/api/e2ee/v1/accounts/me/slots"))
	if w.Code != http.StatusForbidden {
		t.Fatalf("revoked device with cap=3: got %d %s, want 403", w.Code, w.Body.String())
	}
	w = e2eeReq(t, srv, sess, "GET", "/api/e2ee/v1/accounts/me/slots", nil, acct2.proofHeaders(t, "GET", "/api/e2ee/v1/accounts/me/slots"))
	if w.Code != http.StatusOK {
		t.Fatalf("active device with cap=3: got %d %s, want 200", w.Code, w.Body.String())
	}
}

// Single-tenant installs mount /api/e2ee/v1 alongside legacy /api/events and /api/tasks routes.
// Storing a KCP2 object through /api/e2ee/v1 and then attempting a legacy event/task edit must
// return 403 sealed_content and leave the stored KCP2 Sealed bytes untouched.
func TestLegacyEditRefusesSealedObject(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	st.RequireSealed(false)
	ctx := context.Background()

	u := &store.User{ID: "usr_seal_guard", Username: "sealguard", Email: "sealguard@example.com", Role: "user", Status: "active"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	sess := makeE2EESession(t, st, cfg, u)
	acct := enrollAccount(t, srv, sess, "dev-sg1")

	calID := "cal_seal_guard"
	org := string(acct.sess.org)
	wrapped := bytes.Repeat([]byte{0x55}, 64)
	_, wrapRec := e2eeSignRec(t, contentkey.TypeWrap, org,
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: acct.sess.user.ID, Version: acct.devID}, acct.devKey,
		[]byte("calendar"), []byte(calID), []byte("1"), []byte("account"), []byte(acct.sess.user.ID), []byte("1"), acct.bndHash, e2eeSum32(wrapped))
	holders := e2eeBindList(e2eeBindFields([]byte("account"), []byte(acct.sess.user.ID), acct.bndHash, []byte("no")))
	wraps := e2eeBindList(e2eeBindFields([]byte("1"), []byte("account"), []byte(acct.sess.user.ID), e2eeSum32(wrapped)))
	_, chBytes := e2eeSignRec(t, contentkey.TypeChain, org,
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: acct.sess.user.ID, Version: acct.devID}, acct.devKey,
		[]byte("calendar"), []byte(calID), []byte("1"), []byte("1"), e2eeEmptyList(t), []byte("create"),
		e2eeKemPub(t, 10), holders, wraps, nil, nil)
	if w := e2eeReq(t, srv, acct.sess, "POST", "/api/e2ee/v1/calendars", map[string]any{
		"id":              calID,
		"slug":            calID,
		"components":      []string{"VEVENT", "VTODO"},
		"sealed_metadata": e2eeTestMeta(t, string(acct.sess.org), calID, 1, "name-"+calID),
		"chain_record":    chBytes,
		"wrap_record":     wrapRec,
		"wrapped_seed":    wrapped,
	}, acct.proofHeaders(t, "POST", "/api/e2ee/v1/calendars")); w.Code != http.StatusCreated {
		t.Fatalf("create sealed calendar: got %d %s", w.Code, w.Body.String())
	}

	evKCP2 := e2eeMustKCP2(t, contentkey.PartV2{
		Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("sealed-event-ciphertext"),
	})
	w := e2eeReq(t, srv, sess, "PUT", "/api/e2ee/v1/calendars/"+calID+"/objects/ev-sealed.ics", map[string]any{
		"skeleton": e2eeV2Skel("ev-sealed-uid"),
		"sealed":   evKCP2,
	}, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("PUT sealed event: got %d %s", w.Code, w.Body.String())
	}
	evBefore, err := st.Calendars().GetObject(ctx, calID, "ev-sealed.ics")
	if err != nil {
		t.Fatalf("GetObject event: %v", err)
	}

	taskSkel := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//KyCalendar//E2EE//EN\r\nBEGIN:VTODO\r\n" +
		"UID:task-sealed-uid\r\nDTSTAMP:20261206T090000Z\r\nSTATUS:NEEDS-ACTION\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"
	taskKCP2 := e2eeMustKCP2(t, contentkey.PartV2{
		Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("sealed-task-ciphertext"),
	})
	w = e2eeReq(t, srv, sess, "PUT", "/api/e2ee/v1/calendars/"+calID+"/objects/task-sealed.ics", map[string]any{
		"skeleton": taskSkel,
		"sealed":   taskKCP2,
	}, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("PUT sealed task: got %d %s", w.Code, w.Body.String())
	}
	taskBefore, err := st.Calendars().GetObject(ctx, calID, "task-sealed.ics")
	if err != nil {
		t.Fatalf("GetObject task: %v", err)
	}

	// The server's JSON escapes "<" to six bytes, so an accepted object is served larger than any
	// write; the phone's limit must still take it.
	wide, err := json.Marshal(map[string]any{"skeleton": e2eeV2Skel("ev-wide-uid"), "sealed": evKCP2})
	if err != nil {
		t.Fatal(err)
	}
	// Written as a browser writes it, with each "<" as one byte.
	w = e2eeReq(t, srv, sess, "PUT", "/api/e2ee/v1/calendars/"+calID+"/objects/ev-wide.ics",
		strings.Replace(string(wide), "-//KyCalendar//E2EE//EN", strings.Repeat("<", 1000<<10), 1), nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("PUT wide event: got %d %s", w.Code, w.Body.String())
	}
	w = e2eeReq(t, srv, sess, "GET", "/api/e2ee/v1/calendars/"+calID+"/objects/ev-wide.ics", nil, nil)
	if served := w.Body.Len(); w.Code != http.StatusOK || served <= 2<<20+256<<10 || served > clientcore.MaxObjectInput {
		t.Fatalf("GET wide event: %d, %d bytes, want over a write's 2.25 MiB and at most %d", w.Code, served, clientcore.MaxObjectInput)
	}
	if _, err := clientcore.ParseItem(w.Body.Bytes()); err != nil {
		t.Fatalf("the client refused the served event: %v", err)
	}

	// Legacy list endpoints must skip KCP2 sealed rows instead of returning title-less skeletons.
	w = e2eeReq(t, srv, sess, "GET", "/api/events?start=2026-12-09T00:00:00Z&end=2026-12-11T00:00:00Z", nil, nil)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "ev-sealed-uid") {
		t.Fatalf("GET /api/events must omit sealed rows: got %d %s", w.Code, w.Body.String())
	}
	w = e2eeReq(t, srv, sess, "GET", "/api/tasks", nil, nil)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "task-sealed-uid") {
		t.Fatalf("GET /api/tasks must omit sealed rows: got %d %s", w.Code, w.Body.String())
	}

	// Legacy PUT /api/events/{cal}/{uid} must refuse with 403 sealed_content.
	w = e2eeReq(t, srv, sess, "PUT", "/api/events/"+calID+"/ev-sealed-uid", map[string]any{
		"title": "Plaintext overwrite",
		"start": "2026-12-10T09:00:00Z",
		"end":   "2026-12-10T10:00:00Z",
	}, map[string]string{"If-Match": `"` + evBefore.ETag + `"`})
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "sealed_content") {
		t.Fatalf("PUT /api/events on sealed event: got %d %s, want 403 sealed_content", w.Code, w.Body.String())
	}
	evAfter, err := st.Calendars().GetObject(ctx, calID, "ev-sealed.ics")
	if err != nil {
		t.Fatalf("GetObject event after refused edit: %v", err)
	}
	if !bytes.Equal(evAfter.Sealed, evKCP2) || evAfter.PartsVersion != evBefore.PartsVersion {
		t.Fatalf("sealed event changed: sealed=%q pv=%d, want sealed=%q pv=%d",
			evAfter.Sealed, evAfter.PartsVersion, evKCP2, evBefore.PartsVersion)
	}

	// Legacy PATCH /api/tasks/{cal}/{uid} must refuse with 403 sealed_content.
	w = e2eeReq(t, srv, sess, "PATCH", "/api/tasks/"+calID+"/task-sealed-uid", map[string]any{
		"title": "Plaintext task overwrite",
	}, map[string]string{"If-Match": `"` + taskBefore.ETag + `"`})
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "sealed_content") {
		t.Fatalf("PATCH /api/tasks on sealed task: got %d %s, want 403 sealed_content", w.Code, w.Body.String())
	}
	taskAfter, err := st.Calendars().GetObject(ctx, calID, "task-sealed.ics")
	if err != nil {
		t.Fatalf("GetObject task after refused edit: %v", err)
	}
	if !bytes.Equal(taskAfter.Sealed, taskKCP2) || taskAfter.PartsVersion != taskBefore.PartsVersion {
		t.Fatalf("sealed task changed: sealed=%q pv=%d, want sealed=%q pv=%d",
			taskAfter.Sealed, taskAfter.PartsVersion, taskKCP2, taskBefore.PartsVersion)
	}
}

// A native session's device proof signs over the binding the native exchange returns
// (webProofBinding of the session hash), whatever the device's kind; the raw hash a cookie
// session's native client signs over is refused on a native session.
func TestNativeSessionDeviceProofBinding(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()
	u := &store.User{ID: "usr_native", Username: "native", Email: "native@example.com", Role: "user", Status: "active"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	acct := enrollAccount(t, srv, makeE2EESession(t, st, cfg, u), "dev-phone")

	var rb [16]byte
	_, _ = rand.Read(rb[:])
	token := base64.RawURLEncoding.EncodeToString(rb[:])
	hash := crypto.SHA256Hex([]byte(token))
	now := time.Now().UTC()
	if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: hash, UserID: u.ID, CreatedAt: now,
		ExpiresAt: now.Add(time.Hour), Native: true}, store.Credentials{}); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().BindNativeSessionDevice(ctx, hash, acct.devID); err != nil {
		t.Fatal(err)
	}
	native := e2eeSession{user: u, org: store.OrgOf(u), token: token, tokenHash: hash}
	get := func(binding string) *httptest.ResponseRecorder {
		t.Helper()
		signer := native
		signer.tokenHash = binding
		req := httptest.NewRequest("GET", "/api/e2ee/v1/calendars", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set(api.HeaderDeviceProof, makeDeviceProofHeader(t, signer, acct.devID, acct.devKey, "GET", "/api/e2ee/v1/calendars"))
		signDraft(t, req)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	derived := crypto.ComputeHMACSHA256([]byte("kycalendar-web-keyring-proof/v1\x00"+hash), cfg.Security.SessionSecret)
	if w := get(derived); w.Code != http.StatusOK {
		t.Fatalf("a valid proof over the exchange's binding: %d %s", w.Code, w.Body.String())
	}
	if w := get(hash); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "bad_device_proof") {
		t.Fatalf("a proof over the raw session hash: %d %s", w.Code, w.Body.String())
	}
}

// nativeE2EESession is an enrolled account plus a native bearer session for it, bound to
// boundTo when that isn't "".
func nativeE2EESession(t *testing.T, name, boundTo string) (*api.Server, store.Store, enrolledAccount, string, string) {
	t.Helper()
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()
	u := &store.User{ID: "usr_" + name, Username: name, Email: name + "@example.com", Role: "user", Status: "active"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	acct := enrollAccount(t, srv, makeE2EESession(t, st, cfg, u), "dev-phone")
	var rb [16]byte
	_, _ = rand.Read(rb[:])
	token := base64.RawURLEncoding.EncodeToString(rb[:])
	hash := crypto.SHA256Hex([]byte(token))
	now := time.Now().UTC()
	if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: hash, UserID: u.ID, CreatedAt: now,
		ExpiresAt: now.Add(time.Hour), Native: true}, store.Credentials{}); err != nil {
		t.Fatal(err)
	}
	if boundTo != "" {
		if err := st.Sessions().BindNativeSessionDevice(ctx, hash, boundTo); err != nil {
			t.Fatal(err)
		}
	}
	derived := crypto.ComputeHMACSHA256([]byte("kycalendar-web-keyring-proof/v1\x00"+hash), cfg.Security.SessionSecret)
	return srv, st, acct, token, derived
}

func nativeReq(t *testing.T, srv *api.Server, token, method, path string, proof string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if proof != "" {
		req.Header.Set(api.HeaderDeviceProof, proof)
	}
	signDraft(t, req)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

// A native session signs only with the device it is bound to (Android design §5.1, C-1b):
// none before the phone enrolls, never another device of the account, and never without a proof.
func TestNativeSessionRequiresDeviceProof(t *testing.T) {
	const path = "/api/e2ee/v1/calendars"
	for _, tc := range []struct {
		name, boundTo, code string
		ok                  bool
	}{
		{"unbound", "", "device_binding_required", false},
		{"bound to another device", "dev-other", "proof_device_mismatch", false},
		{"bound to the signer", "dev-phone", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, acct, token, derived := nativeE2EESession(t, strings.ReplaceAll(tc.name, " ", ""), tc.boundTo)
			signer := acct.sess
			signer.tokenHash = derived
			w := nativeReq(t, srv, token, "GET", path, makeDeviceProofHeader(t, signer, acct.devID, acct.devKey, "GET", path))
			if tc.ok != (w.Code == http.StatusOK) || (!tc.ok && !strings.Contains(w.Body.String(), tc.code)) {
				t.Fatalf("%d %s, want ok=%v code %q", w.Code, w.Body.String(), tc.ok, tc.code)
			}
			if w := nativeReq(t, srv, token, "PUT", "/api/e2ee/v1/calendars/c1/objects/o1", ""); w.Code != http.StatusForbidden ||
				!strings.Contains(w.Body.String(), "verified_device_required") {
				t.Fatalf("a proof-less write: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

// Once a native session's device is revoked, the session reads nothing (C-1b); it can still
// sign out.
func TestRevokedDeviceSessionCannotRead(t *testing.T) {
	srv, st, acct, token, _ := nativeE2EESession(t, "revoked", "dev-phone")
	for _, path := range []string{"/api/e2ee/v1/calendars", "/api/e2ee/v1/accounts/me/slots"} {
		if w := nativeReq(t, srv, token, "GET", path, ""); w.Code != http.StatusOK {
			t.Fatalf("before the revoke, %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	if err := st.E2EE().MarkDeviceRevoked(context.Background(), acct.sess.org, acct.sess.user.ID, acct.devID); err != nil {
		t.Fatal(err)
	}
	assertDeviceRevoked(t, srv, token)
	if w := nativeReq(t, srv, token, "POST", "/api/auth/logout", ""); w.Code >= 400 {
		t.Fatalf("sign-out after the revoke: %d %s", w.Code, w.Body.String())
	}
}

// assertDeviceRevoked: every route, method and /api/auth/me tell a revoked phone apart from a
// lapsed sign-in (Tier 1R), and nothing reads.
func assertDeviceRevoked(t *testing.T, srv *api.Server, token string) {
	t.Helper()
	for _, path := range []string{"/api/e2ee/v1/calendars", "/api/e2ee/v1/accounts/me/slots", "/api/e2ee/v1/accounts/me/inbox", "/api/calendars", "/api/auth/me"} {
		if w := nativeReq(t, srv, token, "GET", path, ""); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "device_revoked") {
			t.Fatalf("after the revoke, GET %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	for _, path := range []string{"/api/e2ee/v1/calendars", "/api/calendars"} {
		if w := nativeReq(t, srv, token, "HEAD", path, ""); w.Code != http.StatusForbidden {
			t.Fatalf("after the revoke, HEAD %s: %d", path, w.Code)
		}
	}
}

// A revoke through the real chain-append route stops the revoked phone's bound session reading.
func TestChainRevokeStopsBoundSession(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()
	u := &store.User{ID: "usr_crev", Username: "crev", Email: "crev@example.com", Role: "user", Status: "active"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	acct1 := enrollAccount(t, srv, makeE2EESession(t, st, cfg, u), "dev-1")
	org := string(acct1.sess.org)
	const chainPath = "/api/e2ee/v1/accounts/me/chains/device"
	dk2 := e2eeHybridKey(t)
	dev2Rec, dev2Bytes := e2eeSignRec(t, contentkey.TypeDevice, org,
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: "dev-1"}, acct1.devKey,
		[]byte(u.ID), []byte("2"), e2eeBindList(acct1.devHash), []byte("add"), []byte("dev-2"),
		e2eeKemPub(t, 20), dk2.Public().Bytes(), []byte("android"), e2eeEmptyList(t), e2eeEmptyList(t))
	if w := e2eeReq(t, srv, acct1.sess, "POST", chainPath, map[string]any{"record": dev2Bytes}, acct1.proofHeaders(t, "POST", chainPath)); w.Code != http.StatusCreated {
		t.Fatalf("add dev-2: %d %s", w.Code, w.Body.String())
	}
	token := nativeSessionBoundTo(t, st, u.ID, "dev-2")
	if w := nativeReq(t, srv, token, "GET", "/api/e2ee/v1/calendars", ""); w.Code != http.StatusOK {
		t.Fatalf("dev-2 before the revoke: %d %s", w.Code, w.Body.String())
	}
	d2h := dev2Rec.Hash()
	headCutoff, err := contentkey.EncodeCutoffs(contentkey.Cutoff{ChainID: contentkey.ChainID("device", u.ID), Head: d2h, Current: true})
	if err != nil {
		t.Fatal(err)
	}
	_, revBytes := e2eeSignRec(t, contentkey.TypeDevice, org,
		contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: "dev-1"}, acct1.devKey,
		[]byte(u.ID), []byte("3"), e2eeBindList(d2h[:]), []byte("revoke"), []byte("dev-2"),
		nil, nil, nil, headCutoff, e2eeEmptyList(t))
	if w := e2eeReq(t, srv, acct1.sess, "POST", chainPath, map[string]any{"record": revBytes}, acct1.proofHeaders(t, "POST", chainPath)); w.Code != http.StatusCreated {
		t.Fatalf("revoke dev-2: %d %s", w.Code, w.Body.String())
	}
	assertDeviceRevoked(t, srv, token)
}

// nativeSessionBoundTo issues a native session for userID already bound to deviceID.
func nativeSessionBoundTo(t *testing.T, st store.Store, userID, deviceID string) string {
	t.Helper()
	ctx := context.Background()
	var rb [16]byte
	_, _ = rand.Read(rb[:])
	token := base64.RawURLEncoding.EncodeToString(rb[:])
	hash := crypto.SHA256Hex([]byte(token))
	now := time.Now().UTC()
	if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: hash, UserID: userID, CreatedAt: now,
		ExpiresAt: now.Add(time.Hour), Native: true}, store.Credentials{}); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().BindNativeSessionDevice(ctx, hash, deviceID); err != nil {
		t.Fatal(err)
	}
	return token
}
