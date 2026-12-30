package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

var errDown = errors.New("injected store failure")

// ssoDown is a store that fails one step of a single sign-on or a directory delivery.
type ssoDown struct {
	store.Store
	step  string
	spent func() // runs once a native flow was spent
}

func (d *ssoDown) fails(step string) error {
	if d.step == step {
		return fmt.Errorf("%w: account person@example.org", errDown) // as a database names a row it refused
	}
	return nil
}

func (d *ssoDown) Users() store.UserStore        { return ssoDownUsers{d.Store.Users(), d} }
func (d *ssoDown) Sessions() store.SessionStore  { return ssoDownSessions{d.Store.Sessions(), d} }
func (d *ssoDown) Settings() store.SettingsStore { return ssoDownSettings{d.Store.Settings(), d} }
func (d *ssoDown) ApplyInstallerDirectory(ctx context.Context, issuer, subject, event, version, digest string, active, admin bool, reason string, at time.Time) error {
	if err := d.fails("apply"); err != nil {
		return err
	}
	return d.Store.ApplyInstallerDirectory(ctx, issuer, subject, event, version, digest, active, admin, reason, at)
}

type ssoDownUsers struct {
	store.UserStore
	d *ssoDown
}

func (u ssoDownUsers) GetUserBySSO(ctx context.Context, provider, sub string) (*store.User, error) {
	if err := u.d.fails("account"); err != nil {
		return nil, err
	}
	return u.UserStore.GetUserBySSO(ctx, provider, sub)
}

func (u ssoDownUsers) RevokeSSOUser(ctx context.Context, id string, deactivate bool) error {
	if err := u.d.fails("revoke"); err != nil {
		return err
	}
	return u.UserStore.RevokeSSOUser(ctx, id, deactivate)
}

func (u ssoDownUsers) EndSSOUser(ctx context.Context, id string, at store.DirectoryOrder) error {
	if err := u.d.fails("revoke"); err != nil {
		return err
	}
	return u.UserStore.EndSSOUser(ctx, id, at)
}

func (u ssoDownUsers) EndSSOSignIns(ctx context.Context, id string, until time.Time) error {
	if err := u.d.fails("revoke"); err != nil {
		return err
	}
	return u.UserStore.EndSSOSignIns(ctx, id, until)
}

func (u ssoDownUsers) BoundTo(issuer string) store.BoundUsers {
	return ssoDownBound{u.UserStore.BoundTo(issuer), u.d}
}

type ssoDownBound struct {
	store.BoundUsers
	d *ssoDown
}

func (u ssoDownBound) EndSSOUser(ctx context.Context, id string, at store.DirectoryOrder) error {
	if err := u.d.fails("revoke"); err != nil {
		return err
	}
	return u.BoundUsers.EndSSOUser(ctx, id, at)
}

type ssoDownSessions struct {
	store.SessionStore
	d *ssoDown
}

func (s ssoDownSessions) EndSSOSubject(ctx context.Context, issuer, subject string, org store.OrgID, before, fenceUntil time.Time, how store.LoginEnd) error {
	if err := s.d.fails("logout"); err != nil {
		return err
	}
	return s.SessionStore.EndSSOSubject(ctx, issuer, subject, org, before, fenceUntil, how)
}

func (s ssoDownSessions) EndSSOSession(ctx context.Context, sid string, org store.OrgID, fenceUntil time.Time, how store.LoginEnd) error {
	if err := s.d.fails("logout"); err != nil {
		return err
	}
	return s.SessionStore.EndSSOSession(ctx, sid, org, fenceUntil, how)
}

func (s ssoDownSessions) ConsumeNativeFlow(ctx context.Context, state string, now time.Time) (*store.NativeFlow, error) {
	if s.d.spent != nil {
		defer s.d.spent()
	}
	return s.SessionStore.ConsumeNativeFlow(ctx, state, now)
}

func (s ssoDownSessions) CreateSession(ctx context.Context, sess *store.Session, c store.Credentials) error {
	if err := s.d.fails("session"); err != nil {
		return err
	}
	return s.SessionStore.CreateSession(ctx, sess, c)
}

type ssoDownSettings struct {
	store.SettingsStore
	d *ssoDown
}

func (s ssoDownSettings) GetSetting(ctx context.Context, key string) (string, error) {
	if key == sso.KeyBound {
		if err := s.d.fails("binding"); err != nil {
			return "", err
		}
	}
	return s.SettingsStore.GetSetting(ctx, key)
}

func isUnavailable(t *testing.T, what string, w *httptest.ResponseRecorder) {
	t.Helper()
	var body struct{ Code string }
	if _ = json.Unmarshal(w.Body.Bytes(), &body); w.Code != http.StatusServiceUnavailable || body.Code != "unavailable" || w.Header().Get("Retry-After") == "" || strings.Contains(w.Body.String(), errDown.Error()) {
		t.Errorf("%s: %d %q Retry-After %q, want 503 unavailable", what, w.Code, w.Body.String(), w.Header().Get("Retry-After"))
	}
}

// A database that fails while a single sign-on prepares the account or writes its session is 503, or
// the sign-in page with Try again in the browser flow, never a plain error. Nobody is signed in, and
// the same person's next sign-in succeeds.
func TestSSOWhileTheDatabaseFailsIsUnavailable(t *testing.T) {
	for _, step := range []string{"account", "session"} {
		t.Run("web/"+step, func(t *testing.T) {
			base, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active", "org-staff": "active"})
			down := &ssoDown{Store: base.store}
			s := NewServer(base.config, down)
			t.Cleanup(s.Close)
			s.signin.Store(base.signin.Load())
			idp.extra = map[string]any{"org_id": "org-a"}
			down.step = step
			w := ssoLogin(t, s, idp, "alice", "sid-1")
			if isUnavailable(t, "callback", w); ssoSession(w) != nil {
				t.Error("a session came with the failure")
			}
			browser := func() *httptest.ResponseRecorder {
				start := httptest.NewRecorder()
				s.ServeHTTP(start, httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/login?return_to=%2F&retry=1", nil))
				u, err := url.Parse(start.Header().Get("Location"))
				if err != nil || u.Path != "/authorize" {
					t.Fatalf("start: %d %q", start.Code, start.Header().Get("Location"))
				}
				idp.nonce, idp.sub = u.Query().Get("nonce"), "alice"
				req := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/callback?code=c&state="+u.Query().Get("state"), nil)
				for _, c := range start.Result().Cookies() {
					req.AddCookie(c)
				}
				w := httptest.NewRecorder()
				s.ServeHTTP(w, req)
				return w
			}
			w = browser()
			if w.Code != http.StatusFound || !strings.HasPrefix(w.Header().Get("Location"), "/login?") || !strings.Contains(w.Header().Get("Location"), "sso_error=1") || ssoSession(w) != nil {
				t.Errorf("browser flow: %d %q", w.Code, w.Header().Get("Location"))
			}
			down.step = ""
			if w := ssoLogin(t, s, idp, "alice", "sid-2"); w.Code != http.StatusFound || ssoSession(w) == nil {
				t.Errorf("the next sign-in: %d %s", w.Code, w.Body.String())
			}
			if w := browser(); w.Header().Get("Location") != "/" || ssoSession(w) == nil {
				t.Errorf("the next browser sign-in: %d %q", w.Code, w.Header().Get("Location"))
			}
		})
		t.Run("app/"+step, func(t *testing.T) {
			h := newNativeHarness(t)
			down := &ssoDown{Store: h.st}
			s := NewServer(h.s.config, down)
			t.Cleanup(s.Close)
			s.signin.Store(h.s.signin.Load())
			h.s = s
			signIn := func() *httptest.ResponseRecorder {
				st := h.start(false)
				h.signIn(st, "alice", nil, time.Now())
				return h.exchange(st, st.verifier, st.pk)
			}
			down.step = step
			isUnavailable(t, "exchange", signIn())
			down.step = ""
			decodeNative(t, signIn())
		})
	}
}

// The log says why a sign-in failed and never who tried: with a provider other than KyIdentity the
// subject can be a name or an address, a database error can name the account, and the provider's
// answer can quote what was sent.
func TestSSOFailuresLogNoSubject(t *testing.T) {
	const who = "person@example.org"
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	base, _ := davInternalServer(t)
	idp := newSigningIdP(t)
	ctx := context.Background()
	if _, _, err := base.bindAccounts(ctx, kyidentityAt(idp.URL)); err != nil {
		t.Fatal(err)
	}
	down := &ssoDown{Store: base.store}
	s := NewServer(base.config, down)
	t.Cleanup(s.Close)
	s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kc", "", idp.Client()))
	add := func(u *store.User) {
		t.Helper()
		u.Role, u.Status = "user", "active"
		if err := base.store.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, logged string
		code         int
		stepUp       bool
		arrange      func()
	}{
		{"account", "provisioning failed", 503, false, func() { down.step = "account" }},
		{"session", "session creation failed", 503, false, func() { down.step = "session" }},
		{"step-up", "step-up refused", 401, true, func() {}},
		{"refused code", "answered HTTP 400 invalid_grant\n", 401, false, func() { idp.tokenError = "invalid_grant" }},
		{"refused with a code of its own", "answered HTTP 400\n", 401, false, func() { idp.tokenError = "no such user: " + who }},
		{"username", "username belongs to another account", 409, false, func() {
			add(&store.User{ID: "usr_local", Username: "clash", SSOProvider: "local"})
			idp.extra = map[string]any{"preferred_username": "clash"}
		}},
		{"other provider", "another sign-in provider", 403, false, func() {
			add(&store.User{ID: "usr_other", Username: "other", SSOProvider: "kysignon", SSOSubject: "other." + who, SSOIssuer: "oidc https://other.example"})
		}},
	} {
		logs.Reset()
		idp.extra, idp.tokenError, down.step = nil, "", ""
		c.arrange()
		sub := who
		if c.name == "username" || c.name == "other provider" {
			sub = map[string]string{"username": "new.", "other provider": "other."}[c.name] + who
		}
		req := idp.login(t, s, sub)
		if c.stepUp {
			start := httptest.NewRecorder()
			s.ServeHTTP(start, httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/login?step_up=1", nil))
			u, err := url.Parse(start.Header().Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			idp.nonce = u.Query().Get("nonce")
			req = httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/callback?code=c&state="+u.Query().Get("state"), nil)
			for _, ck := range start.Result().Cookies() {
				req.AddCookie(ck)
			}
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		got := logs.String()
		if w.Code != c.code || !strings.Contains(got, c.logged) || strings.Contains(got, who) || strings.Contains(got, "MARKER-PII") {
			t.Errorf("%s: %d %s, want %d; logged %q, want %q and nobody's name", c.name, w.Code, w.Body, c.code, got, c.logged)
		}
	}

	// A logout the database fails to apply.
	logs.Reset()
	down.step = "logout"
	ended := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/backchannel-logout", strings.NewReader(url.Values{"logout_token": {idp.logoutToken(t, who, "")}}.Encode()))
	ended.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, ended)
	if got := logs.String(); w.Code != http.StatusInternalServerError || !strings.Contains(got, "logout failed: ending the sessions") || strings.Contains(got, who) {
		t.Errorf("a failed logout: %d %s; logged %q", w.Code, w.Body, got)
	}
	down.step = ""

	// A provider that answers discovery with an error page, at the start of a sign-in and at a logout.
	broken := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no session for "+who, http.StatusBadGateway)
	}))
	t.Cleanup(broken.Close)
	s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", broken.URL, "kc", "", broken.Client()))
	logout := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/backchannel-logout", strings.NewReader("logout_token=x"))
	logout.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for what, req := range map[string]*http.Request{"authorization URL failed": httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/login", nil), "provider unusable": logout} {
		logs.Reset()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if got := logs.String(); w.Code != http.StatusBadGateway || !strings.Contains(got, what+": the provider could not be reached") || strings.Contains(got, who) {
			t.Errorf("%s: %d %s; logged %q, want no word of the provider's answer", what, w.Code, w.Body, got)
		}
	}
}

// The directory webhook of a server set up by hand: a database that fails after the signature was checked is 503, not a
// refusal, and the same delivery applies once it answers.
// A wrong signature stays 401, whether or not the database answers.
func TestDirectoryWebhookWhileTheDatabaseFailsIsUnavailable(t *testing.T) {
	const secret = "0123456789abcdef0123456789abcdef"
	base, _ := davInternalServer(t)
	idp := newSigningIdP(t)
	ctx := context.Background()
	if _, _, err := base.bindAccounts(ctx, kyidentityAt(idp.URL)); err != nil {
		t.Fatal(err)
	}
	issuer, err := base.store.Settings().GetSetting(ctx, sso.KeyBound)
	if err != nil {
		t.Fatal(err)
	}
	if err := base.store.Users().CreateUser(ctx, &store.User{ID: "usr_alice", Username: "alice", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "alice", SSOIssuer: issuer}); err != nil {
		t.Fatal(err)
	}
	cfg := *base.config
	cfg.SSO.KySignOnHMACSecret = secret
	down := &ssoDown{Store: base.store}
	s := NewServer(&cfg, down)
	t.Cleanup(s.Close)
	at := time.Now()
	deliver := func(signing string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, directoryRequest(t, signing, at, "user.deactivated", "e1", `{"id":"alice","active":false}`))
		return w
	}
	const good, bad = secret, "fedcba9876543210fedcba9876543210"
	for _, step := range []string{"binding", "account", "revoke"} {
		down.step = step
		isUnavailable(t, step, deliver(good))
		if w := deliver(bad); w.Code != http.StatusUnauthorized {
			t.Errorf("%s failing, wrong signature: %d %s", step, w.Code, w.Body.String())
		}
	}
	down.step = ""
	if w := deliver(bad); w.Code != http.StatusUnauthorized {
		t.Errorf("wrong signature: %d %s", w.Code, w.Body.String())
	}
	if w := deliver(good); w.Code != http.StatusOK {
		t.Errorf("the same delivery again: %d %s", w.Code, w.Body.String())
	}
	if u, err := base.store.Users().GetUserByID(ctx, "usr_alice"); err != nil || u.Status == "active" {
		t.Errorf("the account after the delivery: %+v %v", u, err)
	}
}

// What else is this server's in that webhook: a configured secret too short to check anything
// with, and a name another account here holds. The same delivery applies once that is repaired.
func TestDirectoryWebhookServerFaultsAreNoRefusal(t *testing.T) {
	const secret = "0123456789abcdef0123456789abcdef"
	base, _ := davInternalServer(t)
	idp := newSigningIdP(t)
	ctx := context.Background()
	if _, _, err := base.bindAccounts(ctx, kyidentityAt(idp.URL)); err != nil {
		t.Fatal(err)
	}
	issuer, err := base.store.Settings().GetSetting(ctx, sso.KeyBound)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []*store.User{
		{ID: "usr_alice", Username: "alice", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "alice", SSOIssuer: issuer},
		{ID: "usr_bob", Username: "bob", Role: "user", Status: "active", SSOProvider: "local"},
	} {
		if err := base.store.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	deliver := func(configured, signing, event, body string) *httptest.ResponseRecorder {
		t.Helper()
		cfg := *base.config
		cfg.SSO.KySignOnHMACSecret = configured
		s := NewServer(&cfg, base.store)
		t.Cleanup(s.Close)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, directoryRequest(t, signing, time.Now(), event, "e1", body))
		return w
	}
	const removal, removalBody = "user.deactivated", `{"id":"alice","active":false}`
	isUnavailable(t, "a configured secret too short", deliver("short", secret, removal, removalBody))
	isUnavailable(t, "the short secret's own signature", deliver("short", "short", removal, removalBody))
	if w := deliver(secret, "fedcba9876543210fedcba9876543210", removal, removalBody); w.Code != http.StatusUnauthorized {
		t.Errorf("a wrong signature: %d %s, want 401", w.Code, w.Body.String())
	}
	if w := deliver(secret, secret, removal, removalBody); w.Code != http.StatusOK {
		t.Errorf("the secret is repaired: %d %s", w.Code, w.Body.String())
	}
	if u, err := base.store.Users().GetUserByID(ctx, "usr_alice"); err != nil || u.Status == "active" {
		t.Errorf("the account after the removal: %+v %v", u, err)
	}

	const created = `{"id":"bob-sub","userName":"bob","active":true,"meta":{"version":"W/\"1\""}}`
	isUnavailable(t, "a name another account holds", deliver(secret, secret, "user.created", created))
	if err := base.store.Users().RenameUser(ctx, "usr_bob", "usr_bob", "robert"); err != nil {
		t.Fatal(err)
	}
	if w := deliver(secret, secret, "user.created", created); w.Code != http.StatusOK {
		t.Errorf("the name is free: %d %s", w.Code, w.Body.String())
	}
}

// cutBody is a request body whose connection fails before its end.
type cutBody struct{}

func (cutBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// A delivery whose body did not arrive whole can be sent again, in each form of the route; one that
// is too large never applies.
func TestDirectoryBodyCutShortIsNoRefusal(t *testing.T) {
	s, _ := davInternalServer(t)
	for form, handle := range map[string]http.HandlerFunc{"by hand": s.handleKySignOnSyncWebhook, "managed": s.handleInstallerDirectory, "multi-tenant": s.handleTenantDirectory} {
		w := httptest.NewRecorder()
		handle(w, httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/sync", cutBody{}))
		isUnavailable(t, form+" form, body cut short", w)
		w = httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/sync", strings.NewReader(strings.Repeat("x", 2<<20)))
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		if handle(w, r); w.Code != http.StatusBadRequest {
			t.Errorf("%s form, body too large: %d, want 400", form, w.Code)
		}
	}
}

// The installer-managed form of the same route: a database failure is 503. An event that can never
// apply stays 422, and a wrong signature 401.
func TestInstallerDirectoryWhileTheDatabaseFailsIsUnavailable(t *testing.T) {
	base, _ := davInternalServer(t)
	if base.config.Database.Driver == "postgres" {
		t.Skip("installer setup is SQLite only")
	}
	ctx := context.Background()
	const key = "private-fixture-credential-of-32-bytes"
	dir := t.TempDir()
	client, directory := filepath.Join(dir, "client"), filepath.Join(dir, "directory")
	for _, p := range []string{client, directory} {
		if err := os.WriteFile(p, []byte(key), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := *base.config
	cfg.Server.AppURL = "https://calendar.example.test"
	b := applysetup.Common{Schema: applysetup.Schema, Service: "kycalendar", SetupID: "271333e2-c221-4601-b249-563b3d828530",
		SSO:      &applysetup.SSO{IssuerURL: "https://identity.example", ClientID: "kc", ClientSecretFile: client, DirectorySecretFile: directory, RedirectURI: cfg.Server.AppURL + "/api/sso/kysignon/callback"},
		Admins:   []applysetup.Identity{{Issuer: "https://identity.example", Subject: "owner", Username: "owner-admin"}},
		Everyday: []applysetup.Identity{{Issuer: "https://identity.example", Subject: "daily", Username: "everyday"}}}
	if _, err := base.store.ApplyInstaller(ctx, b, false); err != nil {
		t.Fatal(err)
	}
	if err := config.ApplyInstallerConfiguration(&cfg, b); err != nil {
		t.Fatal(err)
	}
	down := &ssoDown{Store: base.store}
	s := NewServer(&cfg, down)
	t.Cleanup(s.Close)
	person, active, reason := "daily", false, ""
	deliver := func(secret, revision string) int {
		t.Helper()
		raw := []byte(`{"id":"` + person + `","active":` + strconv.FormatBool(active) + reason + `,"meta":{"version":"W/\"` + revision + `\""}}`)
		h, err := syncauth.Sign([]byte(secret), time.Now(), "user.updated", "evt-"+revision, raw)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/sync", bytes.NewReader(raw))
		h.Apply(req)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code == http.StatusServiceUnavailable {
			isUnavailable(t, "revision "+revision, w)
		}
		return w.Code
	}
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	down.step = "apply"
	if got := deliver(key, "5"); got != http.StatusServiceUnavailable || !strings.Contains(logs.String(), "not applied: store failed") || strings.Contains(logs.String(), "person@") {
		t.Errorf("a removal while the database fails: %d, want 503; logged %q, want no cause", got, logs.String())
	}
	down.step = ""
	if got := deliver(key, "5"); got != http.StatusNoContent {
		t.Errorf("the same removal again: %d", got)
	}
	if u, err := base.store.Users().GetUserBySSO(ctx, "kysignon", "daily"); err != nil || u.Status == "active" {
		t.Errorf("the account after the removal: %+v %v", u, err)
	}
	// This server's own records, unreadable or missing, are no refusal either: the same event applies
	// once they are repaired.
	settings := base.store.Settings()
	ownHash := sha256.Sum256([]byte("https://identity.example\x00daily"))
	own := hex.EncodeToString(ownHash[:])
	raw, err := sql.Open("sqlite", base.config.Database.DSN) // the store writes no installer record for anyone else
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	set := func(record, value string) {
		t.Helper()
		if _, err := raw.Exec(`UPDATE server_settings SET value=? WHERE key=?`, value, record); err != nil {
			t.Fatal(err)
		}
	}
	next := 6
	for _, record := range []string{store.InstallerConfigKey, "installer.user." + own, "installer.directory." + own} {
		kept, err := settings.GetSetting(ctx, record)
		if err != nil {
			t.Fatal(record, err)
		}
		for _, broken := range []string{"{", "{}"} {
			set(record, broken)
			if got := deliver(key, strconv.Itoa(next)); got != http.StatusServiceUnavailable {
				t.Errorf("%s = %s: %d, want 503", record, broken, got)
			}
			set(record, kept)
			if got := deliver(key, strconv.Itoa(next)); got != http.StatusNoContent {
				t.Errorf("%s repaired: %d, want the same event applied", record, got)
			}
			next++
			if kept, err = settings.GetSetting(ctx, record); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The record that assigns the person is gone while their account is active. Someone never assigned
	// is refused all the same.
	if _, err := raw.Exec(`UPDATE users SET status='active' WHERE sso_subject='daily'`); err != nil {
		t.Fatal(err)
	}
	rename := func(from, to string) {
		t.Helper()
		if _, err := raw.Exec(`UPDATE server_settings SET key=? WHERE key=?`, to, from); err != nil {
			t.Fatal(err)
		}
	}
	rename("installer.user."+own, "kept")
	if got := deliver(key, "15"); got != http.StatusServiceUnavailable {
		t.Errorf("no record of the person: %d, want 503", got)
	}
	person = "stranger"
	if got := deliver(key, "15"); got != http.StatusUnprocessableEntity {
		t.Errorf("an unassigned person: %d, want 422", got)
	}
	person = "daily"
	rename("kept", "installer.user."+own)
	if got := deliver(key, "15"); got != http.StatusNoContent {
		t.Errorf("the record is back: %d, want the same removal applied", got)
	}
	if u, err := base.store.Users().GetUserBySSO(ctx, "kysignon", "daily"); err != nil || u.Status == "active" {
		t.Errorf("the account after that removal: %+v %v", u, err)
	}
	// So is their account when it has another ID, or its sign-in was changed here, and the whole setup record.
	record, err := settings.GetSetting(ctx, "installer.user."+own)
	if err != nil {
		t.Fatal(err)
	}
	account, err := base.store.Users().GetUserBySSO(ctx, "kysignon", "daily")
	if err != nil {
		t.Fatal(err)
	}
	run := func(q string, args ...any) {
		t.Helper()
		if _, err := raw.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range []struct {
		what           string
		damage, repair func()
	}{
		{"their account has another ID", func() { set("installer.user."+own, strings.Replace(record, account.ID, "usr_gone", 1)) }, func() { set("installer.user."+own, record) }},
		{"its sign-in was changed here", func() { run(`UPDATE users SET sso_issuer='other' WHERE id=?`, account.ID) }, func() { run(`UPDATE users SET sso_issuer=? WHERE id=?`, account.SSOIssuer, account.ID) }},
		{"their account is another sign-in's", func() { run(`UPDATE users SET sso_subject='another' WHERE id=?`, account.ID) }, func() { run(`UPDATE users SET sso_subject=? WHERE id=?`, account.SSOSubject, account.ID) }},
		{"the setup record is gone", func() { rename(store.InstallerConfigKey, "kept") }, func() { rename("kept", store.InstallerConfigKey) }},
	} {
		run(`UPDATE users SET status='active' WHERE id=?`, account.ID)
		revision := strconv.Itoa(16 + i)
		c.damage()
		if got := deliver(key, revision); got != http.StatusServiceUnavailable {
			t.Errorf("%s: %d, want 503", c.what, got)
		}
		c.repair()
		if got := deliver(key, revision); got != http.StatusNoContent {
			t.Errorf("%s, repaired: %d, want the same removal applied", c.what, got)
		}
		if u, err := base.store.Users().GetUserByID(ctx, account.ID); err != nil || u.Status == "active" {
			t.Errorf("%s, repaired: the account %+v %v", c.what, u, err)
		}
	}
	// Taking access away needs only the person: with another role here the removal applies at once and
	// ends their sessions. Giving it back needs the role setup assigned.
	status := func() string {
		t.Helper()
		u, err := base.store.Users().GetUserByID(ctx, account.ID)
		if err != nil {
			t.Fatal(err)
		}
		return u.Status
	}
	run(`UPDATE users SET status='active' WHERE id=?`, account.ID)
	if err := base.store.Sessions().CreateSession(ctx, &store.Session{TokenHash: "drifted", UserID: account.ID, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().Add(time.Hour).UTC()}, account.Credentials()); err != nil {
		t.Fatal(err)
	}
	run(`UPDATE users SET role='admin' WHERE id=?`, account.ID)
	if got := deliver(key, "20"); got != http.StatusNoContent || status() != "inactive" {
		t.Errorf("a removal after a role change here: %d, account %s", got, status())
	}
	if _, err := base.store.Sessions().GetSession(ctx, "drifted"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the session after that removal: %v", err)
	}
	active = true
	if got := deliver(key, "21"); got != http.StatusServiceUnavailable || status() != "inactive" {
		t.Errorf("access given back to another role: %d, account %s, want 503 and nothing changed", got, status())
	}
	run(`UPDATE users SET role=? WHERE id=?`, account.Role, account.ID)
	if got := deliver(key, "21"); got != http.StatusNoContent || status() != "active" {
		t.Errorf("the role repaired: %d, account %s, want the same event applied", got, status())
	}
	// So does a pause: it needs no role, and its end does.
	run(`UPDATE users SET role='admin' WHERE id=?`, account.ID)
	active, reason = false, `,"ky_reason":"`+store.ReasonOrgNotActive+`"`
	if got := deliver(key, "22"); got != http.StatusNoContent || status() != store.AccountPaused {
		t.Errorf("a pause after a role change here: %d, account %s", got, status())
	}
	active, reason = true, ""
	if got := deliver(key, "23"); got != http.StatusServiceUnavailable || status() != store.AccountPaused {
		t.Errorf("the end of a pause for another role: %d, account %s, want 503 and nothing changed", got, status())
	}
	run(`UPDATE users SET role=? WHERE id=?`, account.Role, account.ID)
	active = false
	for what, content := range map[string]string{"a credential too short": "short", "an empty credential": ""} {
		if err := os.WriteFile(directory, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := deliver(key, "24"); got != http.StatusServiceUnavailable {
			t.Errorf("%s: %d, want 503", what, got)
		}
	}
	if err := os.WriteFile(directory, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := deliver(key, "4"); got != http.StatusUnprocessableEntity {
		t.Errorf("an older revision: %d, want 422", got)
	}
	if got := deliver("another-credential-of-at-least-32-bytes", "30"); got != http.StatusUnauthorized {
		t.Errorf("a wrong secret: %d, want 401", got)
	}
	// A removal takes nothing from an account that is gone: it is recorded as applied, not sent again
	// for ever. Giving access to it is not.
	run(`DELETE FROM users WHERE id=?`, account.ID)
	for _, c := range []struct {
		what     string
		active   bool
		revision string
		want     int
	}{
		{"access given to an account that is gone", true, "30", http.StatusServiceUnavailable},
		{"a removal of an account that is gone", false, "31", http.StatusNoContent},
		{"the same removal again", false, "31", http.StatusNoContent},
		{"an older removal", false, "30", http.StatusUnprocessableEntity},
	} {
		active = c.active
		if got := deliver(key, c.revision); got != c.want {
			t.Errorf("%s: %d, want %d", c.what, got, c.want)
		}
	}
}

// A client credential file this server can't read is its own fault: every step that needs it is 503, or
// the browser flow's page with Try again, never a provider failure or a refusal, and nothing is
// spent. Once the file is back the same sign-in finishes.
func TestAnUnreadableClientCredentialIsUnavailable(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "client.secret")
	set := func(there bool) {
		t.Helper()
		err := os.Remove(secret)
		if there {
			err = os.WriteFile(secret, []byte("disposable-private-credential"), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	managed := func(s *Server, idp *signingIdP, client string) {
		p := sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, client, "", idp.Client())
		p.CredentialFile = secret
		s.signin.Store(p)
	}
	set(true)

	h := newNativeHarness(t)
	down := &ssoDown{Store: h.st}
	h.s = NewServer(h.s.config, down)
	t.Cleanup(h.s.Close)
	managed(h.s, h.idp, "kycalendar")
	pk, verifier := keyringKey(t), strings.Repeat("v", 43)
	start := func() *httptest.ResponseRecorder {
		return h.do("POST", "/api/sso/kysignon/native/start", map[string]any{"keyring_pk": pk, "code_challenge": s256Challenge(verifier), "code_challenge_method": "S256"}, nil)
	}
	st := h.start(false)
	h.signIn(st, "alice", nil, time.Now())
	set(false)
	isUnavailable(t, "native start", start())
	isUnavailable(t, "native exchange", h.exchange(st, st.verifier, st.pk))
	set(true)
	if w := start(); w.Code != 200 {
		t.Errorf("native start once repaired: %d %s", w.Code, w.Body)
	}
	if w := h.exchange(st, st.verifier, st.pk); w.Code != 200 {
		t.Errorf("the same native exchange once repaired: %d %s", w.Code, w.Body)
	}
	st = h.start(false)
	h.signIn(st, "alice", nil, time.Now())
	down.spent = func() { set(false) }
	isUnavailable(t, "native exchange, the file gone after its first check", h.exchange(st, st.verifier, st.pk))
	set(true)

	s, _ := davInternalServer(t)
	idp := newSigningIdP(t)
	if _, _, err := s.bindAccounts(t.Context(), kyidentityAt(idp.URL)); err != nil {
		t.Fatal(err)
	}
	managed(s, idp, "kc")
	get := func(req *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}
	login := func(query string) *httptest.ResponseRecorder {
		return get(httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/login"+query, nil))
	}
	const web = "?return_to=%2F&retry=1"
	callback := idp.login(t, s, "bob")
	apiNonce := idp.nonce
	begun := login(web)
	u, err := url.Parse(begun.Header().Get("Location"))
	if err != nil || u.Path != "/authorize" {
		t.Fatalf("start: %d %q", begun.Code, begun.Header().Get("Location"))
	}
	page := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/callback?code=c&state="+u.Query().Get("state"), nil)
	for _, c := range begun.Result().Cookies() {
		page.AddCookie(c)
	}
	tryAgain := func(what string, w *httptest.ResponseRecorder) {
		t.Helper()
		if at := w.Header().Get("Location"); w.Code != http.StatusFound || !strings.HasPrefix(at, "/login?") || !strings.Contains(at, "sso_error=1") || ssoSession(w) != nil {
			t.Errorf("%s: %d %q, want the sign-in page with Try again", what, w.Code, at)
		}
	}
	set(false)
	isUnavailable(t, "start", login(""))
	isUnavailable(t, "callback", get(callback))
	tryAgain("browser start", login(web))
	tryAgain("browser callback", get(page))
	set(true)
	if w := login(""); w.Code != http.StatusFound {
		t.Errorf("start once repaired: %d %s", w.Code, w.Body)
	}
	idp.nonce = apiNonce
	if w := get(callback); ssoSession(w) == nil {
		t.Errorf("the same callback once repaired: %d %s", w.Code, w.Body)
	}
	idp.nonce = u.Query().Get("nonce")
	if w := get(page); ssoSession(w) == nil {
		t.Errorf("the same browser callback once repaired: %d %q", w.Code, w.Header().Get("Location"))
	}
}
