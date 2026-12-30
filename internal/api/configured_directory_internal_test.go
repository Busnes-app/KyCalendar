package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"

	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// directoryRequest is one directory message signed at at with secret, however short that is.
func directoryRequest(t *testing.T, secret string, at time.Time, event, id, body string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/sync", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/scim+json")
	key := []byte(secret)
	if len(key) < syncauth.MinKeyBytes { // HMAC pads a short key with zeros: the same signature
		key = append(key, make([]byte, syncauth.MinKeyBytes-len(key))...)
	}
	h, err := syncauth.Sign(key, at, event, id, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	h.Apply(r)
	return r
}

// handConfigured is a single-tenant server set up by hand and bound to a KyIdentity people can sign in at.
type handConfigured struct {
	*Server
	t      *testing.T
	idp    *signingIdP
	issuer string
	now    time.Time // the next message is signed a second later
	n      int
}

func newHandConfigured(t *testing.T) *handConfigured {
	t.Helper()
	s, _ := davInternalServer(t)
	idp := newSigningIdP(t)
	idp.roles = []string{}
	ctx := t.Context()
	if _, _, err := s.bindAccounts(ctx, kyidentityAt(idp.URL)); err != nil {
		t.Fatal(err)
	}
	issuer, err := s.store.Settings().GetSetting(ctx, sso.KeyBound)
	if err != nil {
		t.Fatal(err)
	}
	s.config.SSO.Enabled, s.config.SSO.KySignOnHMACSecret = true, directorySecret
	s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kc", "", idp.Client()))
	return &handConfigured{Server: s, t: t, idp: idp, issuer: issuer, now: time.Now().Add(-2 * time.Minute)}
}

func (h *handConfigured) sendAt(at time.Time, event, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	h.n++
	w := httptest.NewRecorder()
	h.ServeHTTP(w, directoryRequest(h.t, directorySecret, at, event, fmt.Sprintf("event-%d", h.n), body))
	return w
}

// send delivers the next message and wants it confirmed.
func (h *handConfigured) send(event, body string) {
	h.t.Helper()
	h.now = h.now.Add(time.Second)
	if w := h.sendAt(h.now, event, body); w.Code != http.StatusOK {
		h.t.Fatalf("%s %s: %d %s", event, body, w.Code, w.Body)
	}
}

// person is the account of sub, nil if there is none.
func (h *handConfigured) person(sub string) *store.User {
	h.t.Helper()
	u, err := h.store.Users().GetUserBySSO(h.t.Context(), "kysignon", sub)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		h.t.Fatal(err)
	}
	return u
}

func (h *handConfigured) signIn(sub string) *http.Cookie {
	h.t.Helper()
	h.n++
	return ssoSession(ssoLogin(h.t, h.Server, h.idp, sub, fmt.Sprintf("sid-%d", h.n)))
}

// annBody is a message about ann with the number version.
func annBody(version int, active bool, name, more string) string {
	return fmt.Sprintf(`{"id":"ann","userName":"ann","displayName":%q,"emails":[{"value":"%s@example.test","type":"work","primary":true}],"active":%t,"meta":{"version":"W/\"%d\""}%s}`, name, strings.ToLower(name), active, version, more)
}

// The messages as KyIdentity sent them, recorded from its connector: two people created, one disabled, one
// deleted. Each ends the session and the account.
func TestConfiguredDirectoryAppliesKyIdentitysMessages(t *testing.T) {
	h := newHandConfigured(t)
	raw, err := os.ReadFile("testdata/kyidentity-directory.json")
	if err != nil {
		t.Fatal(err)
	}
	var recorded []struct{ Type, ID, Body string }
	if err := json.Unmarshal(raw, &recorded); err != nil || len(recorded) != 4 {
		t.Fatal(len(recorded), err)
	}
	for _, m := range recorded[:2] {
		h.send(m.Type, m.Body)
	}
	alice, bert := h.person("kyid-alice"), h.person("kyid-bert")
	if alice == nil || alice.Username != "alice" || alice.DisplayName != "alice" || alice.Email != "alice@example.test" || alice.Role != "user" || alice.Status != "active" || alice.SSOIssuer != h.issuer || bert == nil {
		t.Fatalf("created: %+v %+v", alice, bert)
	}
	aliceIn, bertIn := h.signIn("kyid-alice"), h.signIn("kyid-bert")
	if aliceIn == nil || bertIn == nil || !signedIn(h.Server, aliceIn) || !signedIn(h.Server, bertIn) {
		t.Fatal("they could not sign in")
	}
	h.send(recorded[2].Type, recorded[2].Body)
	if u := h.person("kyid-alice"); u == nil || u.Status != "inactive" || signedIn(h.Server, aliceIn) {
		t.Errorf("disabled: %+v, signed in %v", u, signedIn(h.Server, aliceIn))
	}
	if !signedIn(h.Server, bertIn) {
		t.Error("the other person's session went too")
	}
	h.send(recorded[3].Type, recorded[3].Body)
	if u := h.person("kyid-bert"); u != nil || signedIn(h.Server, bertIn) {
		t.Errorf("deleted: %+v, signed in %v", u, signedIn(h.Server, bertIn))
	}
	for _, sub := range []string{"kyid-alice", "kyid-bert"} {
		if h.signIn(sub) != nil {
			t.Errorf("%s signed in again", sub)
		}
	}
	// A repeat changes nothing, and the creations delivered late bring nobody back.
	for _, m := range recorded {
		h.send(m.Type, m.Body)
	}
	if u := h.person("kyid-alice"); u == nil || u.Status != "inactive" || h.person("kyid-bert") != nil {
		t.Errorf("after all of them again: %+v %+v", u, h.person("kyid-bert"))
	}
}

// The first format is refused for good, without its body being read; anything else unsigned or altered is 401.
func TestConfiguredDirectoryRefusesWhatIsNotSignedForIt(t *testing.T) {
	h := newHandConfigured(t)
	h.send("user.created", annBody(1, true, "Ann", ""))
	for _, header := range []string{"X-KySignOn-Signature", "X-Signature-SHA256"} {
		r := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/sync", nil)
		r.Body = unreadBody{t}
		r.Header.Set(header, crypto.ComputeHMACSHA256([]byte(`{"event":"user.deleted","id":"ann"}`), directorySecret))
		w := httptest.NewRecorder()
		h.handleKySignOnSyncWebhook(w, r)
		var got struct{ Code string }
		if _ = json.Unmarshal(w.Body.Bytes(), &got); w.Code != http.StatusGone || got.Code != "directory_format_retired" {
			t.Errorf("%s: %d %s, want 410", header, w.Code, w.Body)
		}
	}
	removal := annBody(2, false, "Ann", "")
	good := func() *http.Request {
		return directoryRequest(t, directorySecret, time.Now(), "user.updated", "e1", removal)
	}
	header := func(name, value string) *http.Request {
		r := good()
		r.Header.Set(name, value)
		return r
	}
	for name, r := range map[string]*http.Request{
		"a wrong secret":     directoryRequest(t, "another-secret-0123456789abcdef0123", time.Now(), "user.updated", "e1", removal),
		"an old timestamp":   directoryRequest(t, directorySecret, time.Now().Add(-time.Hour), "user.updated", "e1", removal),
		"a changed type":     header(syncauth.HeaderEventType, "user.deleted"),
		"a changed ID":       header(syncauth.HeaderEventID, "e2"),
		"a changed time":     header(syncauth.HeaderTimestamp, time.Now().Add(-time.Second).UTC().Format(time.RFC3339)),
		"no signature":       header(syncauth.HeaderSignature, ""),
		"an unknown version": header(syncauth.HeaderSignature, "v2="+strings.Repeat("0", 64)),
	} {
		w := httptest.NewRecorder()
		if h.ServeHTTP(w, r); w.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s, want 401", name, w.Code, w.Body)
		}
	}
	if u := h.person("ann"); u == nil || u.Status != "active" {
		t.Errorf("a refused message was applied: %+v", u)
	}
	w := httptest.NewRecorder()
	if h.ServeHTTP(w, good()); w.Code != http.StatusOK || h.person("ann").Status != "inactive" {
		t.Errorf("the message itself: %d %s", w.Code, w.Body)
	}
}

// unreadBody fails its test when it is read.
type unreadBody struct{ t *testing.T }

func (b unreadBody) Read([]byte) (int, error) {
	b.t.Error("the body was read")
	return 0, errors.New("read")
}
func (unreadBody) Close() error { return nil }

// A secret too short checks nothing, whatever it signed.
func TestConfiguredDirectoryKeyFloorBeforeMutation(t *testing.T) {
	h := newHandConfigured(t)
	for _, short := range []string{"", strings.Repeat("s", syncauth.MinKeyBytes-1)} {
		h.config.SSO.KySignOnHMACSecret = short
		w := httptest.NewRecorder()
		h.ServeHTTP(w, directoryRequest(t, short, time.Now(), "user.created", "e1", annBody(1, true, "Ann", "")))
		isUnavailable(t, fmt.Sprintf("a secret of %d bytes", len(short)), w)
	}
	if u := h.person("ann"); u != nil {
		t.Errorf("made an account: %+v", u)
	}
}

func TestConfiguredDirectoryRefusesWhatItCannotRead(t *testing.T) {
	h := newHandConfigured(t)
	for name, m := range map[string][2]string{
		"no JSON":             {"user.updated", `{`},
		"no ID":               {"user.updated", `{"userName":"x","active":true,"meta":{"version":"W/\"1\""}}`},
		"a removal, no ID":    {"user.deleted", `{"active":false}`},
		"a long ID":           {"user.updated", `{"id":"` + strings.Repeat("x", 257) + `","active":false}`},
		"no active":           {"user.updated", `{"id":"x","userName":"x","meta":{"version":"W/\"1\""}}`},
		"active, no username": {"user.created", `{"id":"x","active":true,"meta":{"version":"W/\"1\""}}`},
		"active, no number":   {"user.created", `{"id":"x","userName":"x","active":true}`},
		"another type":        {"group.updated", `{"id":"x","userName":"x","active":true,"meta":{"version":"W/\"1\""}}`},
	} {
		if w := h.sendAt(time.Now(), m[0], m[1]); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, w.Code, w.Body)
		}
	}
	if u := h.person("x"); u != nil {
		t.Errorf("made an account: %+v", u)
	}
}

// Roles in a message give nothing: the administrator role is proven at sign-in only.
func TestConfiguredDirectoryIgnoresRoles(t *testing.T) {
	h := newHandConfigured(t)
	roles := `,"role":"admin","roles":[{"value":"` + access.AdminAppRole + `"}]`
	h.send("user.created", annBody(1, true, "Ann", roles))
	h.send("user.updated", annBody(2, true, "Ann", roles))
	if u := h.person("ann"); u == nil || u.Role != "user" {
		t.Fatalf("role from a message: %+v", u)
	}
}

// What was ended stays ended, by whatever message; only a pause is lifted.
func TestConfiguredDirectoryNeverGivesAnAccountBack(t *testing.T) {
	h := newHandConfigured(t)
	h.send("user.created", annBody(1, true, "Ann", ""))
	in := h.signIn("ann")
	h.send("user.updated", annBody(2, false, "Ann", `,"ky_reason":"`+store.ReasonOrgNotActive+`"`))
	if u := h.person("ann"); u.Status != store.AccountPaused || signedIn(h.Server, in) {
		t.Fatalf("paused: %+v, signed in %v", u, signedIn(h.Server, in))
	}
	h.send("user.updated", annBody(3, true, "Ann", ""))
	if u := h.person("ann"); u.Status != "active" || !signedIn(h.Server, in) {
		t.Fatalf("the pause lifted: %+v, signed in %v", u, signedIn(h.Server, in))
	}
	h.send("user.updated", annBody(4, false, "Ann", `,"ky_reason":"access_ended"`))
	for i, event := range []string{"user.updated", "user.created"} {
		h.send(event, annBody(5+i, true, "Ann", ""))
		if u := h.person("ann"); u.Status != "inactive" || signedIn(h.Server, in) || h.signIn("ann") != nil {
			t.Fatalf("%s gave the account back: %+v", event, u)
		}
	}
	h.send("user.erased", annBody(7, false, "Ann", ""))
	h.send("user.created", annBody(8, true, "Ann", ""))
	if u := h.person("ann"); u != nil {
		t.Fatalf("made anew after the erasure: %+v", u)
	}
}

// An MFA reset ends the sign-ins from before it, and nothing else.
func TestConfiguredDirectoryMFAReset(t *testing.T) {
	h := newHandConfigured(t)
	h.send("user.created", annBody(1, true, "Ann", ""))
	in := h.signIn("ann")
	h.send("user.mfa_reset", annBody(2, true, "Ann", fmt.Sprintf(`,"ky_event_at":%d`, time.Now().Add(-time.Hour).Unix())))
	if !signedIn(h.Server, in) {
		t.Fatal("a sign-in after the reset ended")
	}
	h.send("user.mfa_reset", annBody(2, true, "Ann", ""))
	if u := h.person("ann"); u.Status != "active" || signedIn(h.Server, in) {
		t.Fatalf("reset: %+v, signed in %v", u, signedIn(h.Server, in))
	}
	h.send("user.mfa_reset", `{"id":"nobody","active":true}`)
	if u := h.person("nobody"); u != nil {
		t.Fatalf("a reset made an account: %+v", u)
	}
}

// A message delivered late changes nothing that a newer one decided. One that is newer but was signed in the
// same second is asked for again.
func TestConfiguredDirectoryOrder(t *testing.T) {
	h := newHandConfigured(t)
	start := h.now
	h.send("user.created", annBody(10, true, "Ann", ""))
	in := h.signIn("ann")
	h.now = h.now.Add(10 * time.Second)
	h.send("user.updated", annBody(30, true, "Newer", ""))
	want := func(when string) {
		t.Helper()
		if u := h.person("ann"); u == nil || u.Status != "active" || u.DisplayName != "Newer" || u.Email != "newer@example.test" || !signedIn(h.Server, in) {
			t.Fatalf("%s: %+v, signed in %v", when, u, signedIn(h.Server, in))
		}
	}
	want("the newer update")
	for name, body := range map[string]string{"update": annBody(20, true, "Older", ""), "removal": annBody(20, false, "Older", "")} {
		if w := h.sendAt(start.Add(5*time.Second), "user.updated", body); w.Code != http.StatusOK {
			t.Fatalf("a late %s: %d %s", name, w.Code, w.Body)
		}
		want("a late " + name)
	}
	isUnavailable(t, "the same second", h.sendAt(h.now, "user.updated", annBody(40, true, "Last", "")))
	want("the same second")
	h.send("user.updated", annBody(40, true, "Last", ""))
	if u := h.person("ann"); u.DisplayName != "Last" {
		t.Fatalf("signed anew: %+v", u)
	}
}

// A removal that waited at KyIdentity, for a person this server knows and for one it doesn't, applies when it
// is sent again: its number is old, its signature new.
func TestConfiguredDirectoryAppliesAWaitingRemoval(t *testing.T) {
	h := newHandConfigured(t)
	// As an earlier version left the account: no message recorded with it.
	if err := h.store.Users().CreateUser(t.Context(), &store.User{ID: "usr_ann", Username: "ann", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "ann", SSOIssuer: h.issuer}); err != nil {
		t.Fatal(err)
	}
	in := h.signIn("ann")
	old := `,"meta":{"version":"W/\"1700000000000\""}`
	h.send("user.updated", `{"id":"ann","userName":"ann","active":false`+old+`}`)
	h.send("user.deactivated", `{"id":"ben","userName":"ben","active":false`+old+`}`)
	if u := h.person("ann"); u.Status != "inactive" || in == nil || signedIn(h.Server, in) {
		t.Fatalf("the waiting removal: %+v", u)
	}
	if h.person("ben") != nil || h.signIn("ben") != nil {
		t.Fatal("somebody removed before their first sign-in has an account")
	}
}

// An account of another sign-in binding is not this directory's, and with a binding to another provider
// nothing is.
func TestConfiguredDirectoryLeavesOtherBindingsAlone(t *testing.T) {
	h := newHandConfigured(t)
	ctx := context.Background()
	if err := h.store.Users().CreateUser(ctx, &store.User{ID: "usr_ann", Username: "ann", DisplayName: "Before", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "ann", SSOIssuer: "kyidentity https://elsewhere.example"}); err != nil {
		t.Fatal(err)
	}
	all := func(when string) {
		t.Helper()
		for _, event := range []string{"user.created", "user.updated", "user.deactivated", "user.mfa_reset", "user.deleted", "user.erased"} {
			h.send(event, annBody(5, event == "user.created", "Ann", ""))
			if u := h.person("ann"); u == nil || u.ID != "usr_ann" || u.Status != "active" || u.DisplayName != "Before" || u.Username != "ann" {
				t.Fatalf("%s, %s: %+v", when, event, u)
			}
		}
	}
	all("another KyIdentity's account")
	if err := h.store.Settings().SetSetting(ctx, sso.KeyBound, "oidc https://elsewhere.example"); err != nil {
		t.Fatal(err)
	}
	all("bound to another provider")
	h.send("user.created", strings.ReplaceAll(annBody(6, true, "Ben", ""), `"ann"`, `"ben"`))
	if u := h.person("ben"); u != nil {
		t.Fatalf("made an account: %+v", u)
	}
}

// SCIM says no time, so its activation from before a removal, delivered after it, makes the account active
// until SCIM's own removal arrives. It brings no sign-in back, and a new one is KyIdentity's to give.
func TestALateSCIMActivationBringsNoSignInBack(t *testing.T) {
	const password = "the password of the old phone"
	for _, owner := range []string{"scim", "kysignon"} {
		t.Run(owner, func(t *testing.T) {
			h := newHandConfigured(t)
			h.config.Captcha.Provider = "none"
			db := rawSQL(t, h.Server)
			activation := scimUser("ann", "ann")
			activation["roles"] = []any{}
			if owner == "scim" {
				if w := scimCall(t, h.Server, "POST", "/scim/v2/Users", activation); w.Code != http.StatusCreated {
					t.Fatalf("SCIM create: %d %s", w.Code, w.Body)
				}
			} else {
				h.send("user.created", annBody(1, true, "Ann", ""))
			}
			u, err := h.store.Users().GetUserBySSO(t.Context(), owner, "ann")
			if err != nil {
				t.Fatal(err)
			}
			in := h.signIn("ann")
			if in == nil || !signedIn(h.Server, in) {
				t.Fatal("could not sign in")
			}
			for _, q := range []string{
				`INSERT INTO app_passwords (id, user_id, label, hash, created_at) VALUES ('a1', '` + u.ID + `', 'old phone', '` + crypto.SHA256Hex([]byte(password)) + `', CURRENT_TIMESTAMP)`,
				`INSERT INTO device_pairings (secret, user_id, created_at, authenticated_at, expires_at) VALUES ('d1', '` + u.ID + `', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '2099-01-01 00:00:00')`,
				`INSERT INTO mfa_challenges (token_hash, user_id, expires_at) VALUES ('m1', '` + u.ID + `', '2099-01-01 00:00:00')`,
			} {
				if _, err := db.Exec(q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			grants := func() (n int) {
				t.Helper()
				for _, table := range []string{"sessions", "mfa_challenges", "device_pairings", "app_passwords"} {
					var rows int
					if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE user_id = '` + u.ID + `'`).Scan(&rows); err != nil {
						t.Fatal(err)
					}
					n += rows
				}
				return n
			}
			// closed wants no way in without KyIdentity: not what ann had, no password, nothing KyIdentity refuses.
			closed := func(when, status string) {
				t.Helper()
				if got := issuerOf(t, h.Server, u.ID); got.Status != status || got.Role != "user" {
					t.Fatalf("%s: %+v, want %s", when, got, status)
				}
				if n := grants(); n != 0 || signedIn(h.Server, in) {
					t.Errorf("%s: %d grants, signed in %v", when, n, signedIn(h.Server, in))
				}
				// There is no CalDAV any more: the app password gets what everybody gets, the web page.
				dav := func(password string) *httptest.ResponseRecorder {
					r := httptest.NewRequest("PROPFIND", "/dav/", nil)
					if password != "" {
						r.SetBasicAuth("ann", password)
					}
					w := httptest.NewRecorder()
					h.ServeHTTP(w, r)
					return w
				}
				if got, want := dav(password), dav(""); got.Code == http.StatusMultiStatus || got.Code != want.Code || got.Body.String() != want.Body.String() || len(got.Result().Cookies()) != len(want.Result().Cookies()) {
					t.Errorf("%s: CalDAV with the app password: %d %s", when, got.Code, got.Body)
				}
				r := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"ann","password":"`+password+`"}`))
				w := httptest.NewRecorder()
				if h.ServeHTTP(w, r); w.Code != http.StatusUnauthorized || ssoSession(w) != nil {
					t.Errorf("%s: a password: %d %s", when, w.Code, w.Body)
				}
				h.idp.tokenError = "invalid_grant"
				if h.signIn("ann") != nil {
					t.Errorf("%s: signed in although KyIdentity refused", when)
				}
				h.idp.tokenError = ""
			}
			if n := grants(); n != 4 {
				t.Fatalf("%d grants before the removal, want 4", n)
			}
			h.send("user.updated", annBody(2, false, "Ann", `,"ky_reason":"access_ended"`))
			closed("removed", "inactive")
			if h.signIn("ann") != nil {
				t.Error("signed in after the removal")
			}

			if w := scimCall(t, h.Server, "PUT", "/scim/v2/Users/"+u.ID, activation); w.Code != http.StatusOK {
				t.Fatalf("the late activation: %d %s", w.Code, w.Body)
			}
			closed("the late activation", "active")

			// Had KyIdentity let them in meanwhile, SCIM's removal ends that too.
			again := h.signIn("ann")
			if again == nil || !signedIn(h.Server, again) {
				t.Fatal("KyIdentity's sign-in was refused")
			}
			removal := map[string]any{
				"schemas":    []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"},
				"Operations": []any{map[string]any{"op": "replace", "path": "active", "value": false}},
			}
			if w := scimCall(t, h.Server, "PATCH", "/scim/v2/Users/"+u.ID, removal); w.Code != http.StatusOK && w.Code != http.StatusNoContent {
				t.Fatalf("SCIM's removal: %d %s", w.Code, w.Body)
			}
			closed("SCIM's removal", "inactive")
			if signedIn(h.Server, again) || h.signIn("ann") != nil {
				t.Error("signed in after SCIM's removal")
			}
		})
	}
}

// A sign-in whose ID token KyIdentity issued before it removed or paused the person makes no session, although
// SCIM's late activation has made the account active meanwhile. A token issued afterwards, once access was
// given back, signs in at once, however old the session at KyIdentity.
func TestConfiguredDirectoryEndsASignInUnderWay(t *testing.T) {
	pause := `,"ky_reason":"` + store.ReasonOrgNotActive + `"`
	for name, c := range map[string]struct {
		owner, event, more string // owner "": nobody has an account yet
		gone               bool   // for good: SCIM can't bring it back
		inactive           bool   // SCIM closed the account before the event
	}{
		"scim, disabled":       {owner: "scim", event: "user.updated", more: `,"ky_reason":"access_ended"`},
		"scim, paused":         {owner: "scim", event: "user.updated", more: pause},
		"scim, deleted":        {owner: "scim", event: "user.deleted"},
		"closed, disabled":     {owner: "scim", event: "user.updated", more: `,"ky_reason":"access_ended"`, inactive: true},
		"closed, paused":       {owner: "scim", event: "user.updated", more: pause, inactive: true},
		"scim, erased":         {owner: "scim", event: "user.erased", gone: true},
		"kysignon, disabled":   {owner: "kysignon", event: "user.deactivated"},
		"kysignon, paused":     {owner: "kysignon", event: "user.updated", more: pause},
		"kysignon, deleted":    {owner: "kysignon", event: "user.deleted", gone: true},
		"no account, disabled": {event: "user.updated"},
		"no account, paused":   {event: "user.updated", more: pause},
		"no account, deleted":  {event: "user.deleted", gone: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHandConfigured(t)
			activation := scimUser("ann", "ann")
			activation["roles"] = []any{}
			scim := func(when string, want int, method, path string) {
				t.Helper()
				if w := scimCall(t, h.Server, method, path, activation); w.Code != want {
					t.Fatalf("%s: %d %s", when, w.Code, w.Body)
				}
			}
			switch c.owner {
			case "scim":
				scim("SCIM create", http.StatusCreated, "POST", "/scim/v2/Users")
			case "kysignon":
				h.send("user.created", annBody(1, true, "Ann", ""))
			}
			path := ""
			if c.owner != "" {
				u, err := h.store.Users().GetUserBySSO(t.Context(), c.owner, "ann")
				if err != nil {
					t.Fatal(err)
				}
				path = "/scim/v2/Users/" + u.ID
			}
			h.now = h.now.Add(time.Second)
			issued := h.now.Add(time.Second) // the second the removal is signed in
			signIn := func(sid string) *http.Cookie {
				return ssoSession(ssoLoginAt(t, h.Server, h.idp, "ann", sid, issued))
			}
			h.idp.onToken = func() {
				h.idp.onToken = nil
				if c.inactive {
					activation["active"] = false
					scim("SCIM's removal", http.StatusOK, "PUT", path)
					activation["active"] = true
				}
				h.send(c.event, annBody(2, false, "Ann", c.more))
				switch {
				case c.gone && path != "": // the account itself is gone
				case path == "":
					want := http.StatusCreated
					if c.gone {
						want = http.StatusForbidden
					}
					scim("SCIM's late creation", want, "POST", "/scim/v2/Users")
				default:
					scim("SCIM's late activation", http.StatusOK, "PUT", path)
				}
			}
			if signIn("before") != nil {
				t.Fatal("the sign-in from before the removal has a session")
			}
			if h.idp.onToken != nil {
				t.Fatal("the removal never arrived")
			}
			if c.gone {
				return
			}
			issued = issued.Add(time.Second)
			h.idp.authTime = h.now.Add(-time.Hour)
			if in := signIn("after"); in == nil || !signedIn(h.Server, in) {
				t.Error("a sign-in from after the removal was refused")
			}
		})
	}
}
