package api

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/iphash"
	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/kycalendar/internal/auth"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/feed"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

var ipHashTokenPattern = regexp.MustCompile(`^iph_[0-9a-f]{16}$`)

type failingRecoveryClient struct{}

func (failingRecoveryClient) ClaimPairing(context.Context, string, string, string, string) (recoveryclient.PairingResult, error) {
	return recoveryclient.PairingResult{}, errors.New("pairing rejected")
}

func (failingRecoveryClient) Deposit(context.Context, string, string, []byte) (recoveryclient.Receipt, error) {
	return recoveryclient.Receipt{}, errors.New("deposit rejected")
}

// TestServerCloseZeroesIPHasher verifies that Server.hashIP produces ephemeral iph_ tokens
// while open and stops returning tokens after Close (and that Close is idempotent).
func TestServerCloseZeroesIPHasher(t *testing.T) {
	s, _ := davInternalServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.RemoteAddr = "203.0.113.42:54321"

	tok1 := s.hashIP(req)
	tok2 := s.hashIP(req)
	if !ipHashTokenPattern.MatchString(tok1) {
		t.Fatalf("hashIP = %q, want %s", tok1, ipHashTokenPattern)
	}
	if tok1 != tok2 {
		t.Fatalf("same IP produced different tokens within one window: %q vs %q", tok1, tok2)
	}
	if strings.Contains(tok1, "203.0.113.42") {
		t.Fatalf("hashIP leaked raw IP: %q", tok1)
	}

	s.Close()
	s.Close() // idempotent
	if got := s.hashIP(req); got != "" {
		t.Fatalf("hashIP after Close = %q, want empty", got)
	}
}

// TestAuditAndSessionPrivacyEndToEnd drives real HTTP flows with canary PII/IP values and
// verifies that:
//   - sessions persist empty ip_address and user_agent
//   - success audit_records persist empty ip_address and omit usernames, group names, raw paths,
//     and external feed hostnames
//   - failure/denial audit_records persist an iph_... hash (never raw IP)
func TestAuditAndSessionPrivacyEndToEnd(t *testing.T) {
	const (
		canaryIP      = "203.0.113.42"
		canaryUA      = "CanaryUA/9.9"
		canaryUser    = "canary_user_99"
		canaryRenamed = "canary_renamed_99"
		canaryGrp1    = "CanaryGroupAlpha"
		canaryGrp2    = "CanaryGroupBeta"
		canaryHost    = "canary-feed.example.invalid"
		canaryPass    = "InitialCanaryPass123!"
		canaryNewPass = "UpdatedCanaryPass456!"
	)

	s, _ := davInternalServer(t)
	s.config.Captcha.Provider = "none"
	s.config.Security.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	s.recovery = failingRecoveryClient{}

	// Feed server whose Host header / URL contains a distinct canary host is simulated via
	// TLS server; we verify both the TLS server's host and any feed host are absent from audits.
	icsBody := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VEVENT\r\nUID:e1\r\nDTSTAMP:20261212T000000Z\r\nDTSTART:20261212T100000Z\r\nDTEND:20261212T110000Z\r\nSUMMARY:Check\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	feedTS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/calendar")
		_, _ = w.Write([]byte(icsBody))
	}))
	t.Cleanup(feedTS.Close)
	feedURL, _ := url.Parse(feedTS.URL)
	feedHost := strings.ToLower(feedURL.Hostname())
	roots := x509.NewCertPool()
	roots.AddCert(feedTS.Certificate())
	s.feed.Client = feed.NewClient(func(netip.Addr) error { return nil }, roots)

	ctx := context.Background()
	adminHash, err := password.Hash(canaryPass)
	if err != nil {
		t.Fatal(err)
	}
	userHash, err := password.Hash(canaryPass)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.Users().CreateUser(ctx, &store.User{
		ID: "usr_admin_priv", Username: "priv_admin", PasswordHash: adminHash,
		Role: "admin", Status: "active", SSOProvider: "local",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.Users().CreateUser(ctx, &store.User{
		ID: "usr_member_priv", Username: canaryUser, PasswordHash: userHash,
		Role: "user", Status: "active", SSOProvider: "local",
	}); err != nil {
		t.Fatal(err)
	}

	doReq := func(method, path, body string, cookie *http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "10.0.0.5:40000"
		req.Header.Set("X-Forwarded-For", canaryIP)
		req.Header.Set("User-Agent", canaryUA)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if cookie != nil {
			req.AddCookie(cookie)
			tok := auth.SessionCSRFToken(s.config.Security.SessionSecret, cookie.Value)
			req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: tok})
			req.Header.Set(auth.HeaderCSRF, tok)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}

	login := func(username, pass string) *http.Cookie {
		t.Helper()
		b, _ := json.Marshal(map[string]string{"username": username, "password": pass})
		w := doReq(http.MethodPost, "/api/auth/login", string(b), nil, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("login %s: %d %s", username, w.Code, w.Body.String())
		}
		c := ssoSession(w)
		if c == nil {
			t.Fatalf("login %s: no session cookie", username)
		}
		sess, err := s.store.Sessions().GetSession(ctx, crypto.SHA256Hex([]byte(c.Value)))
		if err != nil {
			t.Fatal(err)
		}
		if sess.IPAddress != "" || sess.UserAgent != "" {
			t.Errorf("session for %s persisted ip=%q ua=%q, want empty", username, sess.IPAddress, sess.UserAgent)
		}
		return c
	}

	adminCookie := login("priv_admin", canaryPass)
	memberCookie := login(canaryUser, canaryPass)

	// Success: group create, rename, delete (must omit group display names and IP).
	w := doReq(http.MethodPost, "/api/admin/groups", `{"display_name":"`+canaryGrp1+`"}`, adminCookie, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("create group: %d %s", w.Code, w.Body.String())
	}
	var grp struct{ ID string }
	_ = json.Unmarshal(w.Body.Bytes(), &grp)
	if w := doReq(http.MethodPatch, "/api/admin/groups/"+grp.ID, `{"display_name":"`+canaryGrp2+`"}`, adminCookie, nil); w.Code != http.StatusOK {
		t.Fatalf("rename group: %d %s", w.Code, w.Body.String())
	}
	if w := doReq(http.MethodDelete, "/api/admin/groups/"+grp.ID, "", adminCookie, nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete group: %d %s", w.Code, w.Body.String())
	}

	// Success: user rename (must omit usernames and IP).
	if w := doReq(http.MethodPatch, "/api/admin/users/usr_member_priv", `{"username":"`+canaryRenamed+`"}`, adminCookie, nil); w.Code != http.StatusOK {
		t.Fatalf("rename user: %d %s", w.Code, w.Body.String())
	}

	// Success: password change (must omit IP).
	if w := doReq(http.MethodPost, "/api/auth/change-password", `{"current_password":"`+canaryPass+`","new_password":"`+canaryNewPass+`"}`, memberCookie, nil); w.Code != http.StatusOK {
		t.Fatalf("change password: %d %s", w.Code, w.Body.String())
	}
	memberCookie = login(canaryRenamed, canaryNewPass)

	// Success: subscription create & URL change (must omit feed host and IP).
	subBody, _ := json.Marshal(map[string]string{"name": "SubCal", "url": feedTS.URL + "/a.ics"})
	w = doReq(http.MethodPost, "/api/subscriptions", string(subBody), memberCookie, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("create subscription: %d %s", w.Code, w.Body.String())
	}
	var subCal struct{ ID string }
	_ = json.Unmarshal(w.Body.Bytes(), &subCal)
	patchBody, _ := json.Marshal(map[string]string{"url": feedTS.URL + "/b.ics"})
	if w := doReq(http.MethodPatch, "/api/subscriptions/"+subCal.ID, string(patchBody), memberCookie, nil); w.Code != http.StatusOK {
		t.Fatalf("patch subscription: %d %s", w.Code, w.Body.String())
	}

	// Success: rate-limit networks & backup schedule (must omit IP).
	if w := doReq(http.MethodPut, "/api/settings/rate-limit-networks", `{"networks":"198.51.100.0/24"}`, adminCookie, nil); w.Code != http.StatusOK {
		t.Fatalf("rate-limit-networks: %d %s", w.Code, w.Body.String())
	}
	if w := doReq(http.MethodPut, "/api/backup/schedule", `{"interval_sec":3600}`, adminCookie, nil); w.Code != http.StatusOK {
		t.Fatalf("backup schedule: %d %s", w.Code, w.Body.String())
	}

	// Success + Failure: SCIM user create (opaque ID, no username, empty IP) and SCIM refusal (hashed IP).
	scimAuth := map[string]string{"Authorization": "Bearer " + s.config.SCIM.BearerToken}
	scimCreate := `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"userName":"scim_canary_user","externalId":"ext-1","active":true}`
	if w := doReq(http.MethodPost, "/scim/v2/Users", scimCreate, nil, scimAuth); w.Code != http.StatusCreated {
		t.Fatalf("scim create: %d %s", w.Code, w.Body.String())
	}
	// Duplicate username clashes with existing account -> scim.user.refused (failure with iph_).
	scimDup := `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"userName":"` + canaryRenamed + `","externalId":"ext-dup","active":true}`
	if w := doReq(http.MethodPost, "/scim/v2/Users", scimDup, nil, scimAuth); w.Code != http.StatusConflict {
		t.Fatalf("scim dup create: %d %s", w.Code, w.Body.String())
	}

	// Failure: backup pairing failure (must record iph_...).
	pairBody := `{"recovery_url":"https://` + canaryHost + `","pairing_code":"123456"}`
	if w := doReq(http.MethodPost, "/api/backup/pair-remote", pairBody, adminCookie, nil); w.Code != http.StatusBadRequest {
		t.Fatalf("pair-remote: %d %s", w.Code, w.Body.String())
	}

	// Failure: sign-in test discovery failure (must record iph_...).
	if w := doReq(http.MethodPost, "/api/admin/signin/test", `{"provider":"oidc","display_name":"Test","issuer":"https://127.0.0.1:1","client_id":"cid","client_secret":"sec"}`, adminCookie, nil); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("signin test: %d %s", w.Code, w.Body.String())
	}

	// Back-channel logout: first call succeeds (empty IP), replay fails (iph_...).
	idp := newSigningIdP(t)
	if _, _, err := s.bindAccounts(ctx, kyidentityAt(idp.URL)); err != nil {
		t.Fatal(err)
	}
	s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kc", "", idp.Client()))
	logoutTok := idp.logoutToken(t, "sub-1", "sid-1")
	logoutForm := url.Values{"logout_token": {logoutTok}}.Encode()
	formHdr := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	if w := doReq(http.MethodPost, "/api/sso/kysignon/backchannel-logout", logoutForm, nil, formHdr); w.Code != http.StatusOK {
		t.Fatalf("backchannel logout: %d %s", w.Code, w.Body.String())
	}
	if w := doReq(http.MethodPost, "/api/sso/kysignon/backchannel-logout", logoutForm, nil, formHdr); w.Code != http.StatusBadRequest {
		t.Fatalf("replayed backchannel logout: %d %s", w.Code, w.Body.String())
	}

	// Inspect every audit record written across all flows above.
	recs, _, err := s.store.Audit().ListAuditRecords(ctx, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	expectedHash := s.ipHasher.Hash(canaryIP)
	if !ipHashTokenPattern.MatchString(expectedHash) {
		t.Fatalf("expectedHash = %q", expectedHash)
	}

	mustBeEmptyIP := map[string]bool{
		"auth.login":                  true,
		"auth.password_changed":       true,
		"admin.group_create":          true,
		"admin.group_rename":          true,
		"admin.group_delete":          true,
		"user.renamed":                true,
		"admin.user_update":           true,
		"subscription.create":         true,
		"subscription.url_change":     true,
		"admin.rate_limit_networks":   true,
		"admin.backup_schedule":       true,
		"scim.user.create":            true,
		"auth.sso_backchannel_logout": true,
	}
	mustBeHashedIP := map[string]bool{
		"backup.pair_failed":       true,
		"admin.signin_test":        true,
		"auth.sso_logout_replayed": true,
		"scim.user.refused":        true,
	}
	seen := map[string]bool{}
	for _, r := range recs {
		seen[r.Action] = true
		blob := r.UserID + " " + r.Action + " " + r.Resource + " " + r.Details + " " + r.IPAddress
		for _, forbidden := range []string{canaryIP, canaryUA, canaryUser, canaryRenamed, "scim_canary_user", canaryGrp1, canaryGrp2} {
			if strings.Contains(blob, forbidden) {
				t.Errorf("audit %s leaked forbidden string %q: %+v", r.Action, forbidden, r)
			}
		}
		if (r.Action == "subscription.create" || r.Action == "subscription.url_change") && strings.Contains(blob, feedHost) {
			t.Errorf("subscription audit %s leaked feed host %q: %+v", r.Action, feedHost, r)
		}
		if r.Action == "scim.user.create" && !strings.HasPrefix(r.Resource, "usr_") {
			t.Errorf("scim.user.create resource = %q, want opaque user ID", r.Resource)
		}
		if mustBeEmptyIP[r.Action] && r.IPAddress != "" {
			t.Errorf("success audit %s persisted IPAddress=%q, want empty", r.Action, r.IPAddress)
		}
		if mustBeHashedIP[r.Action] && r.IPAddress != expectedHash {
			t.Errorf("failure audit %s IPAddress=%q, want %q", r.Action, r.IPAddress, expectedHash)
		}
	}
	for act := range mustBeEmptyIP {
		if !seen[act] {
			t.Errorf("expected success audit action %q was not recorded", act)
		}
	}
	for act := range mustBeHashedIP {
		if !seen[act] {
			t.Errorf("expected failure audit action %q was not recorded", act)
		}
	}
}

// TestStaffReadAuditUsesRoutePatternNotRawPath verifies that staffOrg records the registered
// route pattern (never raw r.URL.Path) and writes an empty IPAddress.
func TestStaffReadAuditUsesRoutePatternNotRawPath(t *testing.T) {
	t.Setenv("KY_DATA_DIR", t.TempDir())
	cfg, _ := config.LoadFromEnv()
	db := testdb.Migrated(t)
	db.DataDir = cfg.Database.DataDir
	cfg.Database = db
	if db.Driver == "sqlite" {
		testdb.SeedSQLite(t, db.DSN)
	}
	st, err := store.Open(context.Background(), cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	if err := st.RecordTenancy(ctx, true, "org-staff", []string{"us-east-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ServeCells([]string{"us-east-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyOrgs(ctx, "org-staff", []store.MirroredOrg{
		{ID: "org-a", Status: "active", Revision: 1, Enabled: true, HomeRegion: "us-east-1", Quotas: "{}"},
	}, 1); err != nil {
		t.Fatal(err)
	}
	s := NewServer(cfg, st)
	t.Cleanup(s.Close)

	staff := &store.User{ID: "usr_staff_1", Username: "staff1", Role: "admin", Status: "active", SSOProvider: "kysignon", OrgID: "org-staff"}
	req := httptest.NewRequest(http.MethodGet, "/api/admin/users/canary-secret-path-segment?org=org-a", nil)
	req.RemoteAddr = "203.0.113.77:12345"
	req = withSessionUser(req, staff, &store.Session{TokenHash: "h"})
	w := httptest.NewRecorder()
	org, ok := s.staffOrg(w, req, true, "GET /api/admin/users")
	if !ok || org != "org-a" {
		t.Fatalf("staffOrg = (%q, %v), want (org-a, true)", org, ok)
	}
	recs, _, err := st.Audit().ListOrgAuditRecords(ctx, "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range recs {
		if r.Action != "staff.read" {
			continue
		}
		found = true
		if r.IPAddress != "" {
			t.Errorf("staff.read persisted IPAddress=%q, want empty", r.IPAddress)
		}
		if strings.Contains(r.Details, "canary-secret-path-segment") {
			t.Errorf("staff.read recorded raw r.URL.Path: %q", r.Details)
		}
		if r.Details != "org=org-a route=GET /api/admin/users" {
			t.Errorf("staff.read details = %q, want %q", r.Details, "org=org-a route=GET /api/admin/users")
		}
	}
	if !found {
		t.Fatal("staff.read audit record not found")
	}
}

// TestSSOCallbackLogsOmitPreferredUsername verifies that an SSO sign-in username-collision
// refusal logs neither the subject ID nor claims.PreferredUsername.
func TestSSOCallbackLogsOmitPreferredUsername(t *testing.T) {
	const canaryUsername = "canary_sso_username_99"
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	s, _ := davInternalServer(t)
	ctx := context.Background()
	idp := newSigningIdP(t)
	if _, _, err := s.bindAccounts(ctx, kyidentityAt(idp.URL)); err != nil {
		t.Fatal(err)
	}
	s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kc", "", idp.Client()))

	// Seed a local account already holding canaryUsername so SSO provisioning hits errUsernameTaken.
	if err := s.store.Users().CreateUser(ctx, &store.User{
		ID: "usr_local_clash", Username: canaryUsername, Role: "user", Status: "active", SSOProvider: "local",
	}); err != nil {
		t.Fatal(err)
	}

	// Use a distinct opaque subject while preferred_username collides with canaryUsername.
	idp.extra = map[string]any{"preferred_username": canaryUsername}
	t.Cleanup(func() { idp.extra = nil })
	w := ssoLogin(t, s, idp, "sub-opaque-42", "sid-clash")
	if w.Code != http.StatusConflict {
		t.Fatalf("SSO username clash with opaque sub: got %d %s, want 409", w.Code, w.Body.String())
	}
	got := logs.String()
	if !strings.Contains(got, "username belongs to another account") || strings.Contains(got, "sub-opaque-42") {
		t.Errorf("expected the refusal without its subject in the log, got %q", got)
	}
	if strings.Contains(got, canaryUsername) {
		t.Errorf("SSO refusal log leaked PreferredUsername %q: %q", canaryUsername, got)
	}
}

// TestSourceLogAndAuditPrivacyGuard walks non-test Go sources in cmd/ and internal/ to prevent
// regressions that reintroduce raw IP persistence in sessions/audits, UserAgent persistence in
// sessions, forbidden PII keys in logging calls, or PreferredUsername/URLHost in log calls.
func TestSourceLogAndAuditPrivacyGuard(t *testing.T) {
	root := filepath.Join("..", "..")
	forbiddenLogKeys := map[string]bool{
		"ip": true, "remote_ip": true, "client_ip": true,
		"user_agent": true, "email": true, "username": true,
		"preferred_username": true, "password": true, "secret": true,
		"token": true, "device_secret": true, "csrf_token": true,
	}

	fset := token.NewFileSet()
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CompositeLit:
					typeName := exprTypeName(node.Type)
					if typeName == "AuditRecord" || typeName == "store.AuditRecord" {
						for _, elt := range node.Elts {
							kv, ok := elt.(*ast.KeyValueExpr)
							if !ok {
								continue
							}
							if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "IPAddress" {
								if callsForbiddenIPSource(kv.Value) {
									t.Errorf("%s: AuditRecord.IPAddress must never receive raw client IP (use \"\" on success or iphash.Hash on failure)", fset.Position(kv.Pos()))
								}
							}
						}
					}
					if typeName == "Session" || typeName == "store.Session" {
						for _, elt := range node.Elts {
							kv, ok := elt.(*ast.KeyValueExpr)
							if !ok {
								continue
							}
							if id, ok := kv.Key.(*ast.Ident); ok && (id.Name == "IPAddress" || id.Name == "UserAgent") {
								if !isEmptyStringLit(kv.Value) {
									t.Errorf("%s: Session.%s must be empty string (Decision #2)", fset.Position(kv.Pos()), id.Name)
								}
							}
						}
					}
				case *ast.CallExpr:
					pkg, fn := callPkgFunc(node.Fun)
					if pkg == "log" || pkg == "slog" || pkg == "logging" {
						for _, arg := range node.Args {
							if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
								if unq, err := strconv.Unquote(lit.Value); err == nil && forbiddenLogKeys[strings.ToLower(unq)] {
									t.Errorf("%s: %s.%s uses forbidden log key %q", fset.Position(arg.Pos()), pkg, fn, unq)
								}
							}
							ast.Inspect(arg, func(sub ast.Node) bool {
								if sel, ok := sub.(*ast.SelectorExpr); ok {
									switch sel.Sel.Name {
									case "PreferredUsername", "URLHost", "UserAgent":
										t.Errorf("%s: %s.%s must not log %s", fset.Position(sel.Pos()), pkg, fn, sel.Sel.Name)
									}
								}
								return true
							})
						}
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	_ = iphash.Prefix
}

func exprTypeName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		if x, ok := t.X.(*ast.Ident); ok {
			return x.Name + "." + t.Sel.Name
		}
	}
	return ""
}

func callPkgFunc(e ast.Expr) (string, string) {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return "", ""
	}
	if id, ok := sel.X.(*ast.Ident); ok {
		return id.Name, sel.Sel.Name
	}
	return "", ""
}

func callsForbiddenIPSource(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if sel.Sel.Name == "requestIP" || sel.Sel.Name == "ClientIP" || sel.Sel.Name == "RemoteAddr" {
				found = true
				return false
			}
		}
		if id, ok := n.(*ast.Ident); ok && id.Name == "ClientIP" {
			found = true
			return false
		}
		return true
	})
	return found
}

func isEmptyStringLit(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	return ok && lit.Kind == token.STRING && lit.Value == `""`
}
