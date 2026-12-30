package api_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// A and B are simultaneous sessions for the same account, organization and signer.
func TestHostedWebProofSessionBinding(t *testing.T) {
	t.Parallel()
	srv, st, cfg := newHostedTestServer(t)
	user := &store.User{ID: "member", Username: "member", Email: "member@example.test", Role: "user", Status: "active", OrgID: "org-a"}
	if err := st.Users().CreateUser(t.Context(), user); err != nil {
		t.Fatal(err)
	}
	a := makeE2EESession(t, st, cfg, user)
	b := makeE2EESession(t, st, cfg, user)
	const sessionPath = "/api/auth/session"
	readBinding := func(session e2eeSession) string {
		t.Helper()
		w := e2eeReq(t, srv, session, http.MethodGet, sessionPath, nil, nil)
		var response struct {
			Binding string `json:"proof_binding"`
		}
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &response) != nil || len(response.Binding) != 64 {
			t.Fatalf("session binding response invalid (status %d)", w.Code)
		}
		return response.Binding
	}
	binding := readBinding(a)
	mac := hmac.New(sha256.New, []byte(cfg.Security.SessionSecret))
	mac.Write([]byte("kycalendar-web-keyring-proof/v1\x00" + a.tokenHash))
	if binding != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatal("binding must be derived from the domain and the stored session ID under the server key")
	}
	if binding == a.tokenHash || binding == a.token || binding != readBinding(a) || binding == readBinding(b) {
		t.Fatal("binding must be distinct from credentials, stable within one session and unique across sessions")
	}
	me := e2eeReq(t, srv, a, http.MethodGet, "/api/auth/me", nil, nil)
	if me.Code != 200 || strings.Contains(me.Body.String(), binding) || strings.Contains(me.Body.String(), "proof_binding") {
		t.Fatal("binding exposed on /me or /me request failed")
	}
	const path = "/api/e2ee/v1/accounts/me/slots"
	for _, credential := range []string{"bearer", "cookie", "device-proof"} {
		for _, target := range []string{sessionPath, path} {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			switch credential {
			case "bearer":
				req.Header.Set("Authorization", "Bearer "+binding)
			case "device-proof":
				req.Header.Set(api.HeaderDeviceProof, binding)
			case "cookie":
				req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: binding})
			}
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			if w.Code != 401 || strings.Contains(w.Body.String(), binding) || (target == sessionPath && w.Header().Get("Cache-Control") != "no-store") {
				t.Fatalf("binding presented as authentication to %s: status %d", target, w.Code)
			}
		}
	}

	const device = "browser-1"
	signer := seedProofDevice(t, st, a, device, contentkey.ClientWebKeyring)
	proof := func(value string) map[string]string {
		session := a
		session.tokenHash = value // the signed field, never an authentication credential
		return map[string]string{api.HeaderDeviceProof: makeDeviceProofHeader(t, session, device, signer, http.MethodGet, path)}
	}
	check := func(session e2eeSession, signed map[string]string, want int) {
		t.Helper()
		w := e2eeReq(t, srv, session, http.MethodGet, path, nil, signed)
		if w.Code != want {
			t.Fatalf("signed request status %d, want %d", w.Code, want)
		}
	}
	check(a, proof(a.tokenHash), 401)
	underA := proof(binding)
	check(b, underA, 401)
	check(a, underA, 200) // B's rejection did not consume A's nonce.
	check(b, proof(readBinding(b)), 200)
	beforeLogout := proof(binding)
	w := e2eeReq(t, srv, a, http.MethodPost, "/api/auth/logout", nil, nil)
	if w.Code != 200 {
		t.Fatalf("logout status %d", w.Code)
	}
	check(a, beforeLogout, 401)
	check(b, beforeLogout, 401)
	expired := e2eeReq(t, srv, a, http.MethodGet, sessionPath, nil, nil)
	if expired.Code != http.StatusUnauthorized || !strings.Contains(expired.Body.String(), "session_revoked") ||
		strings.Contains(expired.Body.String(), binding) || expired.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("signed-out session lookup must return a non-cacheable revocation without a binding")
	}

	nativeUser := &store.User{ID: "native", Username: "native", Email: "native@example.test", Role: "user", Status: "active", OrgID: "org-a"}
	if err := st.Users().CreateUser(t.Context(), nativeUser); err != nil {
		t.Fatal(err)
	}
	native := makeE2EESession(t, st, cfg, nativeUser)
	// Even a device ID that resembles a client kind must use the signed record's kind.
	nativeKey := seedProofDevice(t, st, native, "web-keyring", "bridge")
	check(native, map[string]string{api.HeaderDeviceProof: makeDeviceProofHeader(t, native, "web-keyring", nativeKey, http.MethodGet, path)}, 200)
	wrongFormat := native
	wrongFormat.tokenHash = readBinding(native)
	check(native, map[string]string{api.HeaderDeviceProof: makeDeviceProofHeader(t, wrongFormat, "web-keyring", nativeKey, http.MethodGet, path)}, 401)

}

func seedProofDevice(t *testing.T, st store.Store, session e2eeSession, device, kind string) *hybridsig.PrivateKey {
	t.Helper()
	user := session.user
	identity, signer := e2eeHybridKey(t), e2eeHybridKey(t)
	ref := contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: user.ID, Version: "1"}
	deviceRecord, raw := e2eeSignRec(t, contentkey.TypeDevice, string(session.org), ref, identity,
		[]byte(user.ID), []byte("1"), e2eeEmptyList(t), []byte("add"), []byte(device),
		e2eeKemPub(t, 1), signer.Public().Bytes(), []byte(kind), e2eeEmptyList(t), e2eeEmptyList(t))
	head := deviceRecord.Hash()
	_, bundle := e2eeSignRec(t, contentkey.TypeBundle, string(session.org), ref, identity,
		[]byte(user.ID), []byte(user.Email), []byte("1"), e2eeEmptyList(t),
		[]byte("1"), identity.Public().Bytes(), []byte("1"), e2eeKemPub(t, 2),
		[]byte("1"), e2eeKemPub(t, 3), head[:], e2eeSum32([]byte("slot")), e2eeEmptyList(t))
	for kind, record := range map[string][]byte{"device": raw, "bundle": bundle} {
		if err := st.E2EE().AppendChainRecord(t.Context(), session.org, store.AppendChainRequest{ChainKind: kind, ScopeID: user.ID, Record: record}); err != nil {
			t.Fatal(err)
		}
	}
	return signer
}

func TestWebKeyringCannotPutPreviousKey(t *testing.T) {
	t.Parallel()
	srv, st, cfg := newHostedTestServer(t)
	u := &store.User{ID: "member", Username: "member", Email: "member@example.test", Role: "user", Status: "active", OrgID: "org-a"}
	if err := st.Users().CreateUser(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	session := makeE2EESession(t, st, cfg, u)
	const devID = "browser"
	key := seedProofDevice(t, st, session, devID, contentkey.ClientWebKeyring)
	if err := st.E2EE().CreateAccountKeySlot(t.Context(), session.org, store.E2EEKeySlot{UserID: u.ID, SlotID: "keyring", Kind: "keyring", Wrapped: []byte("sealed")}); err != nil {
		t.Fatal(err)
	}
	initial := store.E2EEPreviousKey{UserID: u.ID, KeyVersion: 1, Record: []byte("previous"), SealedSeed: []byte("seed")}
	if err := st.E2EE().PutAccountPreviousKey(t.Context(), session.org, initial); err != nil {
		t.Fatal(err)
	}
	w := e2eeReq(t, srv, session, http.MethodGet, "/api/auth/session", nil, nil)
	var row struct {
		Binding string `json:"proof_binding"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &row) != nil || row.Binding == "" {
		t.Fatal("could not read the active session binding")
	}
	signed := session
	signed.tokenHash = row.Binding
	for _, action := range []struct{ method, suffix, body string }{
		{"PUT", "previous-keys/1", `{"sealed_seed":"c2VlZA==","record":"bmV3"}`},
		{"PUT", "slots/keyring", "{}"}, {"POST", "reset", "{}"},
		{"POST", "chains/device", "{}"}, {"POST", "chains/bundle", "{}"}, {"POST", "chains/slot", "{}"},
		{"POST", "chains/pins", `{"previous_key":{"key_version":1}}`},
		{"POST", "chains/pins", `{"slot_upserts":[{"slot_id":"keyring"}]}`},
		{"POST", "chains/pins", `{"account_key":{"version":2}}`},
	} {
		path := "/api/e2ee/v1/accounts/me/" + action.suffix
		header := map[string]string{api.HeaderDeviceProof: makeDeviceProofHeader(t, signed, devID, key, action.method, path)}
		w := e2eeReq(t, srv, session, action.method, path, action.body, header)
		if w.Code != 403 || !strings.Contains(w.Body.String(), "web_keyring_forbidden") {
			t.Errorf("%s %s with web proof: %d %s", action.method, action.suffix, w.Code, w.Body.String())
		}
	}
	rows, err := st.E2EE().ListAccountPreviousKeys(t.Context(), session.org, u.ID)
	if err != nil || len(rows) != 1 || string(rows[0].Record) != "previous" || string(rows[0].SealedSeed) != "seed" {
		t.Fatal("history changed")
	}
}

// Only the browser's own signer stores the copy again: another device of the account can't, whatever it signs.
func TestKeyringCopyOnlyFromTheWebDevice(t *testing.T) {
	srv, st, cfg := newHostedTestServer(t)
	was := append([]byte{1, 0, 0, 0, 1}, bytes.Repeat([]byte{7}, 200)...)
	next := append([]byte{1, 0, 0, 0, 1}, bytes.Repeat([]byte{8}, 200)...)
	replaces := sha256.Sum256(was)
	for kind, want := range map[string]int{contentkey.ClientWebKeyring: http.StatusNoContent, "bridge": http.StatusForbidden} {
		u := &store.User{ID: "u_" + kind, Username: kind, Email: kind + "@example.test", Role: "user", Status: "active", OrgID: "org-a"}
		if err := st.Users().CreateUser(t.Context(), u); err != nil {
			t.Fatal(err)
		}
		session := makeE2EESession(t, st, cfg, u)
		signer := seedProofDevice(t, st, session, "d1", kind)
		if err := st.E2EE().CreateAccountKeySlot(t.Context(), session.org, store.E2EEKeySlot{UserID: u.ID, SlotID: "keyring", Kind: "keyring", Wrapped: was}); err != nil {
			t.Fatal(err)
		}
		signed := session
		if kind == contentkey.ClientWebKeyring {
			var row struct {
				Binding string `json:"proof_binding"`
			}
			if w := e2eeReq(t, srv, session, "GET", "/api/auth/session", nil, nil); json.Unmarshal(w.Body.Bytes(), &row) != nil || row.Binding == "" {
				t.Fatal("could not read the active session binding")
			}
			signed.tokenHash = row.Binding
		}
		const path = "/api/e2ee/v1/accounts/me/keyring"
		w := e2eeReq(t, srv, session, "PUT", path, map[string][]byte{"replaces": replaces[:], "wrapped": next},
			map[string]string{api.HeaderDeviceProof: makeDeviceProofHeader(t, signed, "d1", signer, "PUT", path)})
		if w.Code != want || want == http.StatusForbidden && !strings.Contains(w.Body.String(), "Browser session required") {
			t.Errorf("a device of kind %s: %d %s, want %d", kind, w.Code, w.Body, want)
		}
		slots, err := st.E2EE().ListAccountKeySlots(t.Context(), session.org, u.ID)
		if err != nil || len(slots) != 1 || bytes.Equal(slots[0].Wrapped, next) != (want == http.StatusNoContent) {
			t.Errorf("a device of kind %s: the stored copy is wrong (%v)", kind, err)
		}
	}
}

func TestHostedTenantSigningAuthority(t *testing.T) {
	for _, transport := range []string{"cookie", "bearer"} {
		t.Run(transport, func(t *testing.T) { checkTenantSigningAuthority(t, transport) })
	}
}

func checkTenantSigningAuthority(t *testing.T, transport string) {
	t.Helper()
	srv, st, cfg := newHostedTestServer(t)
	for _, principal := range []string{"member", "org-admin"} {
		u := &store.User{ID: principal, Username: principal, Email: principal + "@example.test", Role: "user", Status: "active", OrgID: "org-a"}
		if err := st.Users().CreateUser(t.Context(), u); err != nil {
			t.Fatal(err)
		}
		s := makeE2EESession(t, st, cfg, u)
		const device = "keyring-browser"
		signer := seedProofDevice(t, st, s, device, contentkey.ClientWebKeyring)
		if err := st.E2EE().CreateAccountKeySlot(t.Context(), s.org, store.E2EEKeySlot{UserID: u.ID, SlotID: "keyring", Kind: "keyring", Wrapped: []byte("sealed")}); err != nil {
			t.Fatal(err)
		}
		_, bundle, err := st.E2EE().ChainHead(t.Context(), s.org, "bundle", u.ID)
		if err != nil {
			t.Fatal(err)
		}
		var live struct {
			Binding string `json:"proof_binding"`
		}
		sessionReply := e2eeReq(t, srv, s, "GET", "/api/auth/session", nil, nil)
		if sessionReply.Code != 200 || json.Unmarshal(sessionReply.Body.Bytes(), &live) != nil || live.Binding == "" {
			t.Fatal("missing session binding")
		}
		proofSession := s
		proofSession.tokenHash = live.Binding
		if principal == "org-admin" {
			api.SetOrgAdminClaimForTest(srv, s.org, u.ID, s.tokenHash)
			if got := e2eeReq(t, srv, s, "GET", "/api/e2ee/v1/calendars", nil, nil); got.Code != 200 {
				t.Fatalf("member with Org Admin claim lost calendar access: %d", got.Code)
			}
			if got := e2eeReq(t, srv, s, "GET", "/api/admin/users", nil, nil); got.Code != 403 {
				t.Fatalf("Org Admin reached instance administration: %d", got.Code)
			}
		}
		for _, org := range []string{"org-b", "org-a"} {
			ref := contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: u.ID, Version: device}
			_, record := e2eeSignRec(t, contentkey.TypeOrgRoot, org, ref, signer, []byte("1"), e2eeEmptyList(t), []byte("genesis"), []byte(u.ID), bundle, e2eeEmptyList(t), []byte("admin-signed"), e2eeEmptyList(t), e2eeEmptyList(t))
			const path = "/api/e2ee/v1/org/root"
			hdr := makeDeviceProofHeader(t, proofSession, device, signer, "POST", path)
			headers := map[string]string{api.HeaderDeviceProof: hdr}
			if transport == "bearer" {
				headers["Cookie"] = ""
				headers["Authorization"] = "Bearer " + s.token
			}
			got := e2eeReq(t, srv, s, "POST", path, map[string]any{"record": record}, headers)
			want := 403
			if principal == "org-admin" && org == "org-a" {
				want = 201
			}
			if got.Code != want {
				t.Fatalf("%s signing for %s: %d %s", principal, org, got.Code, got.Body.String())
			}
		}
		if principal == "org-admin" {
			const approvals = "/api/e2ee/v1/org/admin-chains"
			if got := e2eeReq(t, srv, s, "GET", approvals, nil, nil); got.Code != 200 {
				t.Fatalf("claim and root did not authorize signing data: %d", got.Code)
			}
			other := makeE2EESession(t, st, cfg, u)
			if got := e2eeReq(t, srv, other, "GET", approvals, nil, nil); got.Code != 403 {
				t.Fatalf("root standing leaked to another session: %d", got.Code)
			}
		}
	}
}

func sendReset(t *testing.T, srv *api.Server, c e2eeSession, device string, key *hybridsig.PrivateKey) (code int, limited bool) {
	const path = "/api/e2ee/v1/accounts/me/reset"
	w := e2eeReq(t, srv, c, "POST", path, "[]", map[string]string{api.HeaderDeviceProof: makeDeviceProofHeader(t, c, device, key, "POST", path)})
	return w.Code, w.Code == http.StatusTooManyRequests
}

// An account may write 300 records, slots and keys an hour, counted over all their routes together.
// Reading goes on, and nobody else is held up.
// What takes access away has a number of its own for each device.
func TestHostedKeyWritesPerHour(t *testing.T) {
	t.Parallel()
	srv, st, cfg := newHostedTestServer(t)
	const device = "phone"
	keys := map[string]*hybridsig.PrivateKey{}
	member := func(id string) e2eeSession {
		u := &store.User{ID: id, Username: id, Email: id + "@example.test", Role: "user", Status: "active", OrgID: "org-a"}
		if err := st.Users().CreateUser(t.Context(), u); err != nil {
			t.Fatal(err)
		}
		c := makeE2EESession(t, st, cfg, u)
		keys[id] = seedProofDevice(t, st, c, device, "bridge")
		if err := st.E2EE().CreateAccountKeySlot(t.Context(), c.org, store.E2EEKeySlot{UserID: id, SlotID: "keyring", Kind: "keyring", Wrapped: []byte("sealed")}); err != nil {
			t.Fatal(err)
		}
		return c
	}
	// Bodies no route accepts: what counts is the attempt, so nothing has to be sealed here.
	send := func(c e2eeSession, r [2]string) (code int, limited bool) {
		header := map[string]string{api.HeaderDeviceProof: makeDeviceProofHeader(t, c, device, keys[c.user.ID], r[0], r[1])}
		w := e2eeReq(t, srv, c, r[0], r[1], "[]", header)
		return w.Code, w.Code == http.StatusTooManyRequests && strings.Contains(w.Body.String(), "rate_limited") && w.Header().Get("Retry-After") != ""
	}
	routes := [][2]string{
		{"POST", "/api/e2ee/v1/calendars"}, {"POST", "/api/e2ee/v1/accounts/me/chains/pins"},
		{"PUT", "/api/e2ee/v1/accounts/me/slots/keyring"}, {"PUT", "/api/e2ee/v1/accounts/me/previous-keys/1"},
		{"POST", "/api/e2ee/v1/calendars/x/chains/calendar"}, {"POST", "/api/e2ee/v1/groups/x/chains/group"},
		{"POST", "/api/e2ee/v1/org/root"}, {"POST", "/api/e2ee/v1/calendars/x/bootstrap-group-grant"},
		{"POST", "/api/e2ee/v1/accounts/me/phone-writer"},
	}
	alice, bob := member("alice"), member("bob")
	// record adds or revokes a device, as another device of the account signs it.
	chainPath := "/api/e2ee/v1/accounts/me/chains/device"
	post := func(c e2eeSession, by string, key *hybridsig.PrivateKey, record []byte) *httptest.ResponseRecorder {
		return e2eeReq(t, srv, c, "POST", chainPath, map[string]any{"record": record}, map[string]string{api.HeaderDeviceProof: makeDeviceProofHeader(t, c, by, key, "POST", chainPath)})
	}
	record := func(c e2eeSession, by string, key *hybridsig.PrivateKey, action, id string, signer *hybridsig.PrivateKey) []byte {
		t.Helper()
		seq, head, err := st.E2EE().ChainHead(t.Context(), c.org, "device", c.user.ID)
		if err != nil {
			t.Fatal(err)
		}
		var kem, sign, kind []byte
		cut, err := contentkey.EncodeCutoffs(contentkey.Cutoff{ChainID: contentkey.ChainID("device", c.user.ID), Head: [32]byte(head), Current: true})
		if err != nil {
			t.Fatal(err)
		}
		if action == "add" {
			kem, sign, kind, cut = e2eeKemPub(t, 7), signer.Public().Bytes(), []byte("bridge"), e2eeEmptyList(t)
		}
		_, raw := e2eeSignRec(t, contentkey.TypeDevice, string(c.org), contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: c.user.ID, Version: by}, key,
			[]byte(c.user.ID), []byte(strconv.FormatUint(seq+1, 10)), e2eeBindList(head), []byte(action), []byte(id), kem, sign, kind, cut, e2eeEmptyList(t))
		return raw
	}
	stolen := e2eeHybridKey(t)
	if w := post(alice, device, keys["alice"], record(alice, device, keys["alice"], "add", "stolen", stolen)); w.Code != http.StatusCreated {
		t.Fatalf("a second device: %d %s", w.Code, w.Body)
	}
	for i := range 299 { // and the device above
		if code, _ := send(alice, routes[i%len(routes)]); code != 400 && code != 403 && code != 404 {
			t.Fatalf("write %d %v: %d", i+1, routes[i%len(routes)], code)
		}
	}
	for _, r := range routes {
		if code, limited := send(alice, r); !limited {
			t.Errorf("%v past the limit: %d, want 429 rate_limited", r, code)
		}
	}
	// Neither they nor any other device use up what this one needs to take somebody's access away, whatever
	// the other device calls its writes.
	for i := range 301 {
		w := post(alice, "stolen", stolen, record(alice, "stolen", stolen, "revoke", "nobody", nil))
		if want := map[bool]int{false: http.StatusConflict, true: http.StatusTooManyRequests}[i == 300]; w.Code != want {
			t.Fatalf("the stolen device's removal %d: %d %s, want %d", i+1, w.Code, w.Body, want)
		}
	}
	if code, limited := sendReset(t, srv, alice, "stolen", stolen); !limited {
		t.Errorf("the stolen device's reset past its removals: %d, want 429", code)
	}
	if code, limited := sendReset(t, srv, alice, device, keys["alice"]); limited {
		t.Errorf("a reset by the other device: %d", code)
	}
	if w := post(alice, device, keys["alice"], record(alice, device, keys["alice"], "revoke", "stolen", nil)); w.Code != http.StatusCreated {
		t.Errorf("revoking the stolen device: %d %s", w.Code, w.Body)
	}
	if revoked, err := st.E2EE().IsDeviceRevoked(t.Context(), alice.org, "alice", "stolen"); err != nil || !revoked {
		t.Errorf("the stolen device is revoked: %v %v", revoked, err)
	}
	if w := post(alice, device, keys["alice"], record(alice, device, keys["alice"], "add", "d3", e2eeHybridKey(t))); w.Code != http.StatusTooManyRequests {
		t.Errorf("another device past the limit: %d %s, want 429", w.Code, w.Body)
	}
	// A session alone writes nothing and uses nothing up: a stolen cookie can't stop a device's writes.
	carol := member("carol")
	bare := func() int {
		return e2eeReq(t, srv, carol, "POST", "/api/e2ee/v1/calendars", "[]", nil).Code
	}
	for i := range 301 {
		if code := bare(); code != http.StatusForbidden {
			t.Fatalf("write %d of a session alone: %d, want 403", i+1, code)
		}
	}
	if code, limited := send(carol, routes[1]); limited {
		t.Errorf("a device after them: %d", code)
	}
	if code, _ := send(bob, routes[0]); code != 400 {
		t.Errorf("somebody else: %d", code)
	}
	if w := e2eeReq(t, srv, alice, "GET", "/api/e2ee/v1/calendars", nil, nil); w.Code != http.StatusOK {
		t.Errorf("reading past the limit: %d", w.Code)
	}
}
