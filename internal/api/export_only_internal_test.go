package api

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// exportWorld is a hosted server with org-a's member alice.
type exportWorld struct {
	t   *testing.T
	s   *Server
	idp *signingIdP
	pk  string // the key the last sign-in was started with
	// home is the organisation of who signs in next.
	home      string
	noMailbox bool // the token names no mailbox address yet
}

func newExportWorld(t *testing.T) *exportWorld {
	base, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active", "org-b": "active", "org-staff": "active"})
	cfg := *base.config
	cfg.Tenancy.Multi, cfg.Tenancy.StaffOrg = true, "org-staff"
	s := NewServer(&cfg, base.store)
	t.Cleanup(s.Close)
	s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kycalendar", "", idp.Client()))
	return &exportWorld{t: t, s: s, idp: idp, home: "org-a"}
}

func (w *exportWorld) org(set string) {
	w.t.Helper()
	if _, err := rawSQL(w.t, w.s).Exec(`UPDATE orgs SET ` + set + ` WHERE id = 'org-a'`); err != nil {
		w.t.Fatal(err)
	}
}

// signIn is a browser's sign-in with a fresh handoff key. KyIdentity always says the key was
// delivered: what an export-only sign-in may do with it is this server's to hold.
func (w *exportWorld) signIn(sub string, exportOnly bool) (*httptest.ResponseRecorder, xwing.PrivateKey) {
	w.t.Helper()
	return w.signInAs(sub, exportOnly, false)
}

// signInAs with stepUp is the sign-in a browser starts after signing out.
func (w *exportWorld) signInAs(sub string, exportOnly, stepUp bool) (*httptest.ResponseRecorder, xwing.PrivateKey) {
	w.t.Helper()
	key, err := xwing.Generate()
	if err != nil {
		w.t.Fatal(err)
	}
	w.pk = base64.RawURLEncoding.EncodeToString(key.Public().Bytes())
	body, _ := json.Marshal(map[string]any{"return_to": "/calendar", "keyring_pk": w.pk, "auto": false, "step_up": stepUp})
	start := httptest.NewRequest("POST", "/api/sso/kysignon/login", bytes.NewReader(body))
	start.Header.Set("Content-Type", "application/json")
	login := httptest.NewRecorder()
	w.s.ServeHTTP(login, start)
	var response struct {
		URL string `json:"authorizeUrl"`
	}
	if login.Code != 200 || json.Unmarshal(login.Body.Bytes(), &response) != nil {
		w.t.Fatalf("start: %d", login.Code)
	}
	target, err := url.Parse(response.URL)
	if err != nil {
		w.t.Fatal(err)
	}
	w.idp.sub, w.idp.nonce, w.idp.roles = sub, target.Query().Get("nonce"), nil
	w.idp.extra = map[string]any{"aud": "kycalendar", "email": sub + "@private.test", "mailbox_address": sub + "@example.test", "auth_time": time.Now().Unix(), "org_id": w.home,
		"keyring_handoff": map[string]any{"org_id": w.home, "delivered": true, "key_version": 1}}
	if w.noMailbox {
		delete(w.idp.extra, "mailbox_address")
	}
	if exportOnly {
		w.idp.extra["export_only"] = true
	}
	cb := httptest.NewRequest("GET", "/api/sso/kysignon/callback?code=spent&state="+target.Query().Get("state"), nil)
	for _, c := range login.Result().Cookies() {
		cb.AddCookie(c)
	}
	landing := httptest.NewRecorder()
	w.s.ServeHTTP(landing, cb)
	return landing, key
}

// as asks as the browser that landed there.
func (w *exportWorld) as(landing *httptest.ResponseRecorder, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	w.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	for _, c := range landing.Result().Cookies() {
		if c.Value == "" {
			continue
		}
		r.AddCookie(c)
		if c.Name == "ky_csrf" {
			r.Header.Set("X-CSRF-Token", c.Value)
		}
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	out := httptest.NewRecorder()
	w.s.ServeHTTP(out, r)
	return out
}

func (w *exportWorld) read(landing *httptest.ResponseRecorder, path string, into any) {
	w.t.Helper()
	got := w.as(landing, "GET", path, "")
	if got.Code != 200 || json.Unmarshal(got.Body.Bytes(), into) != nil {
		w.t.Fatalf("GET %s: %d %s", path, got.Code, got.Body)
	}
}

type handoffReply struct {
	Expected   bool   `json:"handoff_expected"`
	Delivered  bool   `json:"delivered"`
	ExportOnly bool   `json:"export_only"`
	Cap        string `json:"enrollment_cap_sealed"`
	PK         string `json:"keyring_pk"`
}

func (w *exportWorld) claim(landing *httptest.ResponseRecorder) (b handoffReply) {
	w.t.Helper()
	got := w.as(landing, "POST", "/api/auth/sso/keyring-binding", "")
	if got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &b) != nil || b.PK != w.pk {
		w.t.Fatalf("claim: %d %s", got.Code, got.Body)
	}
	return b
}

func random(t *testing.T, n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// setup is what alice's browser sends to set her account up with payload's keys, at her first sign-in.
func (w *exportWorld) setup(landing *httptest.ResponseRecorder, handoff xwing.PrivateKey) (payload []byte, u *store.User, batch *contentkey.WebEnrollment, c contentkey.EnrollmentCommitment) {
	w.t.Helper()
	t := w.t
	b := w.claim(landing)
	if !b.Expected || !b.Delivered || b.ExportOnly || b.Cap == "" {
		t.Fatalf("ordinary handoff: %+v", b)
	}
	packet, err := base64.RawURLEncoding.DecodeString(b.Cap)
	if err != nil {
		t.Fatal(err)
	}
	aad, _ := json.Marshal([]string{calendarCapLabel, "org-a", "alice", "spent", w.pk})
	secret, err := xwing.Open(handoff, append([]byte(calendarCapLabel+"\x00"), aad...), aad, packet)
	if err != nil {
		t.Fatal(err)
	}
	u, err = w.s.store.Users().GetUserBySSO(t.Context(), "kysignon", "alice")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	payload = append(append([]byte{2}, random(t, 128)...), clientcore.IdentityFingerprint(1, identity.Public().Bytes())...)
	slot, device, signer, err := clientcore.BrowserKeys(payload)
	if err != nil {
		t.Fatal(err)
	}
	email := u.Email
	if email == "" { // the only address such a person could name is what they sign in with
		email = "alice@private.test"
	}
	batch, err = contentkey.BuildWebEnrollment(contentkey.WebEnrollmentInput{Org: "org-a", Account: u.ID, Email: email,
		Device:     contentkey.Device{ID: clientcore.WebDeviceID, Kind: contentkey.ClientWebKeyring, XWing: device.PublicKey(), Signing: signer.Public().Bytes()},
		SlotPublic: slot.PublicKey(), Wrapped: append([]byte{1, 0, 0, 0, 1}, random(t, 64)...),
		CalendarID: CalendarIDForTest("cal-alice"), TaskListID: CalendarIDForTest("tasks-alice")}, identity)
	if err != nil {
		t.Fatal(err)
	}
	c, err = batch.SignCommitment(identity, secret, "org-a", "alice", "spent", w.pk)
	if err != nil {
		t.Fatal(err)
	}
	return payload, u, batch, c
}

func (w *exportWorld) enroll(landing *httptest.ResponseRecorder, handoff xwing.PrivateKey) ([]byte, *store.User) {
	w.t.Helper()
	payload, u, batch, c := w.setup(landing, handoff)
	body, _ := json.Marshal(map[string]any{"batch": batch, "enrollment_proof": c.Proof, "enrollment_commit_sig": c.Signature})
	if got := w.as(landing, "POST", "/api/e2ee/v1/accounts/me/enroll", string(body)); got.Code != 201 {
		w.t.Fatalf("enroll: %d %s", got.Code, got.Body)
	}
	return payload, u
}

type servedChain struct {
	Records []struct {
		Record  []byte `json:"record"`
		Sealed  []byte `json:"sealed"`
		Version uint64 `json:"account_key_version"`
	} `json:"records"`
}

func (c servedChain) rows() (out [][]byte) {
	for _, r := range c.Records {
		out = append(out, r.Record)
	}
	return out
}

// served reads the account and its collections through landing's session alone, with the calls the
// page makes.
func (w *exportWorld) served(landing *httptest.ResponseRecorder, u *store.User) (account []byte, collections []clientcore.CollectionSnapshot) {
	w.t.Helper()
	t := w.t
	const me = "/api/e2ee/v1/accounts/me"
	var slots struct {
		Slots []struct {
			AccountWrap       []byte `json:"account_wrap"`
			AccountWrapRecord []byte `json:"account_wrap_record"`
			Params            string `json:"params"`
		} `json:"slots"`
	}
	w.read(landing, me+"/slots", &slots)
	if len(slots.Slots) != 1 {
		t.Fatalf("slots: %+v", slots)
	}
	inbox, err := base64.RawURLEncoding.DecodeString(slots.Slots[0].Params)
	if err != nil {
		t.Fatal(err)
	}
	chains := map[string]servedChain{}
	for _, kind := range []string{"bundle", "device", "slot", "pins"} {
		var c servedChain
		w.read(landing, me+"/chains/"+kind+"?limit=64&after=0", &c)
		chains[kind] = c
	}
	snapshot := clientcore.AccountSnapshot{Org: "org-a", Account: u.ID, Bundles: chains["bundle"].rows(), Devices: chains["device"].rows(), Slots: chains["slot"].rows(),
		AccountWrap: slots.Slots[0].AccountWrap, AccountWrapRecord: slots.Slots[0].AccountWrapRecord, InboxWrap: inbox}
	for _, p := range chains["pins"].Records {
		snapshot.Pins = append(snapshot.Pins, clientcore.PinSnapshot{Record: p.Record, Sealed: p.Sealed, AccountKeyVersion: p.Version})
	}
	account, _ = json.Marshal(snapshot)
	var list struct {
		Calendars []struct {
			ID       string `json:"id"`
			Metadata []byte `json:"sealed_metadata"`
		} `json:"calendars"`
	}
	w.read(landing, "/api/e2ee/v1/calendars", &list)
	var wraps struct {
		Calendar []struct {
			ID     string `json:"calendar_id"`
			Record []byte `json:"wrap_record"`
			Seed   []byte `json:"wrapped_seed"`
		} `json:"calendar_wraps"`
	}
	w.read(landing, me+"/wraps", &wraps)
	for _, c := range list.Calendars {
		row := clientcore.CollectionSnapshot{ID: c.ID, Metadata: c.Metadata}
		var chain, grants servedChain
		w.read(landing, "/api/e2ee/v1/calendars/"+c.ID+"/chains/calendar?limit=64&after=0", &chain)
		w.read(landing, "/api/e2ee/v1/calendars/"+c.ID+"/chains/grant?limit=64&after=0", &grants)
		row.Chain, row.Grants = chain.rows(), grants.rows()
		for _, wrap := range wraps.Calendar {
			if wrap.ID == c.ID {
				row.WrapRecord, row.WrappedSeed = wrap.Record, wrap.Seed
			}
		}
		collections = append(collections, row)
	}
	return account, collections
}

// open opens what landing's session is served with payload.
func (w *exportWorld) open(landing *httptest.ResponseRecorder, u *store.User, payload []byte) (*clientcore.UnlockedAccount, map[string]*clientcore.Collection) {
	w.t.Helper()
	raw, rows := w.served(landing, u)
	account, err := clientcore.Unlock(raw, payload)
	if err != nil {
		w.t.Fatal(err)
	}
	out := map[string]*clientcore.Collection{}
	for _, row := range rows {
		if out[row.ID], err = account.OpenCollection(row); err != nil {
			w.t.Fatalf("open %s: %v", row.ID, err)
		}
	}
	return account, out
}

func (w *exportWorld) binding(landing *httptest.ResponseRecorder) string {
	w.t.Helper()
	var live struct {
		Binding string `json:"proof_binding"`
	}
	w.read(landing, "/api/auth/session", &live)
	return live.Binding
}

func (w *exportWorld) proof(u *store.User, payload []byte, binding, method, path, body, ifMatch string) string {
	w.t.Helper()
	_, _, signer, err := clientcore.BrowserKeys(payload)
	if err != nil {
		w.t.Fatal(err)
	}
	p := DeviceProof{DeviceID: clientcore.WebDeviceID, TS: time.Now().Unix(), Nonce: base64.RawURLEncoding.EncodeToString(random(w.t, 16))}
	signed := contentkey.DeviceRequest{Org: "org-a", Account: u.ID, Device: p.DeviceID, Binding: binding, Method: method, Path: path,
		Body: sha256.Sum256([]byte(body)), IfMatch: ifMatch, TS: p.TS, Nonce: p.Nonce}
	if p.Sig, err = signer.Sign(contentkey.DeviceProofLabel, signed.Message()); err != nil {
		w.t.Fatal(err)
	}
	raw, _ := json.Marshal(p)
	return base64.RawURLEncoding.EncodeToString(raw)
}

const exportedEvent = "BEGIN:VCALENDAR\r\nPRODID:t\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nDESCRIPTION:bring the minutes\r\nDTEND:20261110T100000Z\r\nDTSTAMP:20261101T000000Z\r\nDTSTART:20261110T090000Z\r\nSUMMARY:Board review\r\nUID:e1\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// The whole way out after a cancellation: a member who used the calendar signs in again while the
// organisation waits for its deletion, takes over the key, reads everything with that session and
// gets back exactly what they had written. That session never writes, sets up or reads anything else,
// and never outlives the state it is for.
func TestExportOnlySignInReadsEverythingAndWritesNothing(t *testing.T) {
	w := newExportWorld(t)
	first, handoff := w.signIn("alice", false)
	if first.Code != 302 || first.Header().Get("Location") != "/calendar" {
		t.Fatalf("ordinary sign-in: %d %s", first.Code, first.Header().Get("Location"))
	}
	payload, u := w.enroll(first, handoff)
	_, cals := w.open(first, u, payload)
	calID := CalendarIDForTest("cal-alice")
	if len(cals) != 2 || cals[calID] == nil {
		t.Fatalf("collections: %v", cals)
	}
	skel, base, err := skeleton.SplitV2([]byte(exportedEvent), skeleton.Holder)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := skeleton.EncodeBase(base, 0)
	if err != nil {
		t.Fatal(err)
	}
	part, err := cals[calID].Key.SealV2("org-a", contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}, "e1", plain)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
	if err != nil {
		t.Fatal(err)
	}
	object := "/api/e2ee/v1/calendars/" + calID + "/objects/e1.ics"
	put, _ := json.Marshal(map[string]any{"skeleton": string(skel), "sealed": wire})
	if got := w.as(first, "PUT", object, string(put), HeaderDeviceProof, w.proof(u, payload, w.binding(first), "PUT", object, string(put), "")); got.Code != 201 {
		t.Fatalf("write: %d %s", got.Code, got.Body)
	}

	// While the organisation still serves, such a token opens nothing.
	if got, _ := w.signIn("alice", true); ssoSession(got) != nil {
		t.Fatalf("export_only while the org is active: %d", got.Code)
	}
	w.org(`status = 'deletion_scheduled'`)
	if got, _ := w.signIn("alice", false); ssoSession(got) != nil {
		t.Fatalf("an ordinary token during deletion_scheduled: %d", got.Code)
	}
	if got, _ := w.signIn("nobody", true); ssoSession(got) != nil || got.Header().Get("Location") != "/login?sso_error=nothing_to_export" {
		t.Fatalf("export_only for an unknown subject: %d %s", got.Code, got.Header().Get("Location"))
	}
	if _, err := w.s.store.Users().GetUserBySSO(t.Context(), "kysignon", "nobody"); err == nil {
		t.Fatal("export_only created an account")
	}
	if got := w.as(first, "GET", object, ""); got.Code != 403 || !strings.Contains(got.Body.String(), "org_not_active") {
		t.Fatalf("the ordinary session during deletion_scheduled: %d %s", got.Code, got.Body)
	}

	out, _ := w.signIn("alice", true)
	c := ssoSession(out)
	if out.Code != 302 || out.Header().Get("Location") != "/" || c == nil {
		t.Fatalf("export-only sign-in: %d %q", out.Code, out.Header().Get("Location"))
	}
	me := w.as(out, "GET", "/api/auth/me", "")
	if !strings.Contains(me.Body.String(), `"exportOnly":true`) || !strings.Contains(me.Body.String(), `"orgLeaving":true`) {
		t.Fatalf("/api/auth/me: %s", me.Body)
	}
	w.org(`status = 'suspended', revision = 3, export_revision = 3`)
	if paused := w.as(out, "GET", "/api/auth/me", ""); !strings.Contains(paused.Body.String(), `"exportOnly":true`) || !strings.Contains(paused.Body.String(), `"orgLeaving":false`) {
		t.Fatalf("/api/auth/me while the plan is paused: %s", paused.Body)
	}
	w.org(`status = 'deletion_scheduled'`)
	if len(me.Result().Cookies()) == 0 {
		t.Fatal("/api/auth/me gives no CSRF token back")
	}
	for _, c := range append(out.Result().Cookies(), me.Result().Cookies()...) {
		if c.Value != "" && (!c.Expires.IsZero() || c.MaxAge != 0) {
			t.Fatalf("%s outlives the browser: %v", c.Name, c)
		}
	}
	if b := w.claim(out); !b.Expected || !b.ExportOnly || b.Delivered || b.Cap != "" {
		t.Fatalf("export-only handoff: %+v", b)
	}
	_, read := w.open(out, u, payload)
	if len(read) != 2 {
		t.Fatalf("export-only session reads %d collections", len(read))
	}
	var changes struct {
		Changes []struct{ Name string }
	}
	w.read(out, "/api/e2ee/v1/calendars/"+calID+"/changes", &changes)
	if len(changes.Changes) != 1 || changes.Changes[0].Name != "e1.ics" {
		t.Fatalf("changes: %+v", changes)
	}
	var item clientcore.PersonalItem
	w.read(out, object, &item)
	if got := w.as(out, "GET", object, "", HeaderPhoneWriterProof, "x"); got.Code != 200 {
		t.Fatalf("reading with a phone writer's proof: %d %s", got.Code, got.Body)
	}
	got, err := read[calID].ExportItem(item)
	if err != nil || string(got) != exportedEvent {
		t.Fatalf("exported %q, %v", got, err)
	}

	// Signing out and in again opens the same session, which still only reads.
	if got := w.as(out, "POST", "/api/auth/logout", ""); got.Code != 200 {
		t.Fatalf("sign-out: %d", got.Code)
	}
	if out, _ = w.signInAs("alice", true, true); ssoSession(out) == nil {
		t.Fatalf("signing in again after a sign-out: %d %s", out.Code, out.Header().Get("Location"))
	}
	if b := w.claim(out); !b.ExportOnly || b.Delivered || b.Cap != "" {
		t.Fatalf("handoff after signing in again: %+v", b)
	}

	before := w.rows()
	binding := w.binding(out)
	for pattern := range hostedRouteAllowlist {
		w.walk(out, pattern, u, payload, binding, calID)
	}
	if after := w.rows(); after != before {
		t.Fatalf("an export-only session changed something: %s, was %s", after, before)
	}

	// An answer too old to go by keeps the session for when a poll answers.
	w.org(fmt.Sprintf(`seen_at = seen_at - %d`, int(store.OrgFresh.Seconds())+1))
	if got := w.as(out, "GET", object, ""); got.Code != 503 || got.Header().Get("Retry-After") == "" {
		t.Fatalf("a stale answer: %d", got.Code)
	}
	if got, _ := w.signIn("alice", true); ssoSession(got) != nil {
		t.Fatalf("export-only sign-in on a stale answer: %d", got.Code)
	}
	w.org(fmt.Sprintf(`seen_at = %d`, time.Now().Unix()))
	if got := w.as(out, "GET", object, ""); got.Code != 200 {
		t.Fatalf("after a fresh answer: %d", got.Code)
	}
	// With the app off nothing is read; back in service, or gone, the session is over.
	w.org(`enabled = FALSE`)
	if got := w.as(out, "GET", object, ""); got.Code != 403 {
		t.Fatalf("with the app off: %d", got.Code)
	}
	w.org(`enabled = TRUE, status = 'active'`)
	if got := w.as(out, "GET", object, ""); got.Code != 401 {
		t.Fatalf("back in service: %d", got.Code)
	}
	w.org(`status = 'deletion_scheduled'`)
	if got := w.as(out, "GET", object, ""); got.Code != 401 {
		t.Fatalf("an ended export-only session came back: %d", got.Code)
	}
	out, _ = w.signIn("alice", true)
	w.org(`status = 'deleted'`)
	if got := w.as(out, "GET", object, ""); got.Code != 401 {
		t.Fatalf("after the deletion: %d", got.Code)
	}
}

// An account that never set up its calendar gets the same session, and no way to set it up with it.
func TestExportOnlySignInNeverSetsUp(t *testing.T) {
	w := newExportWorld(t)
	if first, _ := w.signIn("alice", false); ssoSession(first) == nil {
		t.Fatal("ordinary sign-in")
	}
	w.org(`status = 'deletion_scheduled'`)
	out, _ := w.signIn("alice", true)
	if b := w.claim(out); b.Delivered || b.Cap != "" {
		t.Fatalf("handoff: %+v", b)
	}
	var slots struct{ Slots []any }
	w.read(out, "/api/e2ee/v1/accounts/me/slots", &slots)
	if len(slots.Slots) != 0 {
		t.Fatal("no slot expected")
	}
	if got := w.as(out, "POST", "/api/e2ee/v1/accounts/me/enroll", "{}"); got.Code != 403 || !strings.Contains(got.Body.String(), `"export_only"`) {
		t.Fatalf("enroll: %d %s", got.Code, got.Body)
	}
}

// The store asks again whose session sets an account up: with everything else right, not one for an export.
func TestExportOnlySessionSetsNothingUp(t *testing.T) {
	w := newExportWorld(t)
	landing, handoff := w.signIn("alice", false)
	_, u, batch, c := w.setup(landing, handoff)
	session := crypto.SHA256Hex([]byte(ssoSession(landing).Value))
	for _, exportOnly := range []bool{true, false} {
		if _, err := rawSQL(t, w.s).Exec(fmt.Sprintf(`UPDATE sessions SET export_only = %v`, exportOnly)); err != nil {
			t.Fatal(err)
		}
		err := w.s.store.E2EE().EnrollWebAccount(t.Context(), "org-a", u.ID, session, w.s.config.Security.SessionSecret, batch, c, 0)
		if exportOnly && !errors.Is(err, store.ErrEnrollmentProof) || !exportOnly && err != nil {
			t.Fatalf("export-only %v: %v", exportOnly, err)
		}
	}
}

// Only a session that is not for an export can act as its organisation's administrator, whatever KyIdentity
// says about the person.
func TestExportOnlySessionIsNoOrgAdmin(t *testing.T) {
	w := newExportWorld(t)
	landing, handoff := w.signIn("alice", false)
	_, u := w.enroll(landing, handoff)
	SetOrgAdminClaimForTest(w.s, "org-a", u.ID, "hash")
	for _, exportOnly := range []bool{false, true} {
		r := withSessionUser(httptest.NewRequest("GET", "/", nil), u, &store.Session{TokenHash: "hash", UserID: u.ID, ExportOnly: exportOnly})
		if admin, err := w.s.isOrgAdmin(r.Context(), "org-a", u); err != nil || admin == exportOnly {
			t.Errorf("export-only %v: administrator %v, %v", exportOnly, admin, err)
		}
	}
}

// rows counts what a write would add to.
func (w *exportWorld) rows() string {
	w.t.Helper()
	var out []string
	for _, table := range []string{"kypost_replay", "calendars", "calendar_objects", "calendar_changes", "account_chain_records", "key_slots", "account_previous_keys", "calendar_subscriptions", "booking_types", "calendar_initial_key_setup", "users"} {
		var n int
		if err := rawSQL(w.t, w.s).QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			w.t.Fatalf("%s: %v", table, err)
		}
		out = append(out, fmt.Sprintf("%s=%d", table, n))
	}
	if r, ok := w.s.e2eeReplay.(*kypostReplay); ok { // one process remembers spent device proofs itself
		r.mu.Lock()
		out = append(out, fmt.Sprintf("proofs=%d", len(r.seen)))
		r.mu.Unlock()
	}
	return strings.Join(out, " ")
}

// exportOnlyOpen are the routes an export-only session may read; exportOnlyPublic those that ask for
// no session, so this one neither opens nor closes them. Every other route has to refuse it, by
// name, a new one too.
var (
	exportOnlyOpen = map[string]bool{
		"/api/auth/me": true, "GET /api/auth/session": true,
		"GET /api/e2ee/v1/calendars": true, "GET /api/e2ee/v1/calendars/{id}/changes": true, "GET /api/e2ee/v1/calendars/{id}/objects": true,
		"GET /api/e2ee/v1/calendars/{id}/objects/{name}": true, "GET /api/e2ee/v1/calendars/{id}/chains/{kind}": true,
		"GET /api/e2ee/v1/accounts/me/slots": true, "GET /api/e2ee/v1/accounts/me/wraps": true, "GET /api/e2ee/v1/accounts/{userId}/chains/{kind}": true,
	}
	exportOnlyPublic = map[string]bool{
		"GET /healthz": true, "GET /livez": true, "GET /readyz": true, "/": true, "/api/": true, "/api/settings": true, "/api/auth/pow-challenge": true,
		"/api/sso/kysignon/login": true, "/api/sso/kysignon/callback": true, "/api/sso/kysignon/sync": true, "POST /api/sso/kysignon/backchannel-logout": true,
		nativeStartPattern: true, nativeExchangePattern: true, "GET " + androidCallbackPath: true, "GET " + androidAssetLinksPath: true,
		"GET /api/book/{slug}": true, "POST /api/book/{slug}/hold": true, "POST /api/book/confirm/view": true, "POST /api/book/confirm": true,
		"POST /api/book/manage": true, "POST /api/book/manage/cancel": true, "POST /api/book/manage/reschedule": true,
		"POST /api/itip/inbound": true, "POST /api/kypost/out-of-office": true, "POST /api/kypost/inbox-key": true,
		"/api/auth/logout": true, "POST /api/auth/sso/keyring-binding": true, // the two it may post to, tried above and below
	}
)

func (w *exportWorld) walk(out *httptest.ResponseRecorder, pattern string, u *store.User, payload []byte, binding, calID string) {
	w.t.Helper()
	method, path, ok := strings.Cut(pattern, " ")
	if !ok {
		method, path = "GET", pattern
	}
	kind := "bundle"
	if strings.Contains(path, "/calendars/") {
		kind = "calendar"
	}
	path = strings.NewReplacer("{id}", calID, "{name}", "e1.ics", "{userId}", "me", "{kind}", kind, "{slotId}", "keyring", "{version}", "1", "{slug}", "x").Replace(path)
	if exportOnlyPublic[pattern] {
		return
	}
	// With the proof of the member's own device, which an ordinary session writes with.
	got := w.as(out, method, path, "{}", HeaderDeviceProof, w.proof(u, payload, binding, method, path, "{}", ""))
	refused := got.Code == 403 && strings.Contains(got.Body.String(), `"export_only"`) ||
		strings.Contains(got.Body.String(), `"sign_in_fixed"`) || got.Code == 404 && pattern == "POST /api/itip/respond" // closed to everybody here
	switch {
	case exportOnlyOpen[pattern] && got.Code != 200:
		w.t.Errorf("%s: %d %s, want 200", pattern, got.Code, got.Body)
	case !exportOnlyOpen[pattern] && !refused:
		w.t.Errorf("%s: %d %s, want 403 export_only", pattern, got.Code, got.Body)
	}
	if !strings.HasPrefix(path, "/api/") { // the page answers other methods there
		return
	}
	for _, other := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		if got := w.as(out, other, path, "{}"); got.Code < 400 {
			w.t.Errorf("%s %s: %d", other, path, got.Code)
		}
	}
}
