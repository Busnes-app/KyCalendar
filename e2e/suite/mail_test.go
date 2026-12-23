package suite

import (
	"cmp"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"
)

// confirmed sends one KyPost request that needs a fresh confirmation, as its web client does: the
// request is refused with a challenge, p signs in again at KyIdentity for exactly this action, and
// the request is sent once more.
func (b *browser) confirmed(p *person, method, path string, body any) (int, []byte) {
	b.t.Helper()
	code, raw := b.do(method, post+path, body, nil)
	var ask struct{ Error, Challenge string }
	if json.Unmarshal(raw, &ask); code != http.StatusForbidden || ask.Error != "sso_step_up_required" || ask.Challenge == "" {
		b.t.Fatalf("%s %s without a confirmation: %d, want 403 sso_step_up_required: %.300s", method, path, code, raw)
	}
	var start struct {
		URL string `json:"authorizeUrl"`
	}
	json.Unmarshal(b.must(200, "POST", post+"/api/auth/oidc/step-up", map[string]string{"challenge": ask.Challenge}, nil), &start)
	next, status := start.URL, 0
	for hop := 0; hop < 8; hop++ {
		res, out := b.send("GET", next, nil, nil)
		if status = res.StatusCode; status/100 != 3 {
			if status != http.StatusOK {
				b.t.Fatalf("%s's confirmation at KyPost: %d %.300s", p.name, status, out)
			}
			break
		}
		loc, err := res.Request.URL.Parse(res.Header.Get("Location"))
		if err != nil {
			b.t.Fatal(err)
		}
		next = loc.String()
		if loc.Host == "id.e2e.test" && loc.Path == "/login" {
			in := loc.Query().Get("interaction")
			b.must(200, "GET", issuer+"/api/auth/csrf", nil, nil)
			if code, out := b.login(p.email, p.password, in); code != http.StatusOK {
				b.t.Fatalf("%s's sign-in for a confirmation: %d, want 200: %s", p.name, code, out)
			}
			next = issuer + "/oauth/authorize?interaction=" + url.QueryEscape(in)
		}
	}
	if status != http.StatusOK {
		b.t.Fatalf("%s's confirmation at KyPost did not end: last answer %d", p.name, status)
	}
	return b.do(method, post+path, body, map[string]string{"X-Kypost-Step-Up": ask.Challenge})
}

// claimMailDomain claims the suite mail domain as the hosted service does: the staff administrator
// signs in at KyPost and uses its administrator API, each write behind a fresh confirmation. The
// suite's DNS then serves the proof KyPost asks for, and KyPost looks it up itself.
func (s *suite) claimMailDomain(t *testing.T, serve func(proof string)) {
	t.Helper()
	s.staffAtKyPost()
	// KyPost learns of accounts, the staff administrator's too, only from KyIdentity's directory.
	s.staff.must(200, "POST", issuer+"/api/admin/systems/"+s.kypostSystemID+"/resync", nil, nil)
	staff := &person{name: "staff", email: "admin", password: s.adminPass, browser: s.staff}
	var b *browser
	var r signIn
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(3 * time.Second) {
		if b, r = staff.signInToApp(t, post); r.signedIn {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the staff administrator can't sign in at KyPost: %+v", r)
		}
	}
	code, raw := b.confirmed(staff, "POST", "/api/admin/mail-domains", map[string]string{"domain": suiteMail})
	var claim struct{ RecordName, RecordValue string }
	if json.Unmarshal(raw, &claim); code != http.StatusOK || claim.RecordName != "_kypost-mail."+suiteMail || claim.RecordValue == "" {
		t.Fatalf("claiming %s at KyPost: %d %.300s", suiteMail, code, raw)
	}
	serve(claim.RecordValue)
	if out, err := s.compose("up", "-d", "--no-deps", "--wait", "dns"); err != nil {
		t.Fatalf("the suite's DNS server did not start: %v\n%s", err, out)
	}
	awaitTXT(t, claim.RecordName, claim.RecordValue)
	if code, raw := b.confirmed(staff, "POST", "/api/admin/mail-domains/"+suiteMail+"/verify", map[string]any{}); code != http.StatusOK {
		t.Fatalf("verifying %s at KyPost: %d %.300s", suiteMail, code, raw)
	}
}

// awaitTXT waits until the suite's DNS serves the record: Compose calls a container up before its
// server listens, and KyPost asks only once. The driver reaches it over the run's own network.
func awaitTXT(t *testing.T, name, want string) {
	t.Helper()
	subnet := cmp.Or(os.Getenv("E2E_NET"), "10.213.77")
	dns := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, subnet+".251:53")
	}}
	var got []string
	var err error
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(300 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		got, err = dns.LookupTXT(ctx, name+".")
		cancel()
		if err == nil && slices.Equal(got, []string{want}) {
			return
		}
	}
	t.Fatalf("the suite's DNS serves %s as %q, want %q: %v", name, got, want, err)
}

// staffAtKyPost makes the staff administrator one at KyPost too, as the hosted runbook does: KyPost is
// turned on for the staff organization, and the administrator holds KyPost's administrator role.
func (s *suite) staffAtKyPost() {
	b := *s.staff
	var registry struct {
		Records []struct{ ID, ClientID string }
	}
	if err := json.Unmarshal(b.must(200, "GET", issuer+"/api/admin/app-registry", nil, b.staffOrg()), &registry); err != nil {
		b.t.Fatal(err)
	}
	app := ""
	for _, r := range registry.Records {
		if r.ClientID == "kypost" {
			app = issuer + "/api/admin/app-registry/" + r.ID
		}
	}
	if app == "" {
		b.t.Fatal("no app registry record for kypost")
	}
	var made struct{ Role struct{ ID string } }
	raw := b.admin(s.adminPass, 200, "POST", app+"/roles", map[string]string{"name": "kypost.admin", "description": "KyPost administrator"})
	if json.Unmarshal(raw, &made) != nil || made.Role.ID == "" {
		b.t.Fatalf("KyPost's administrator role: %s", raw)
	}
	b.org = b.staffOrg()["X-Ky-Org"]
	b.admin(s.adminPass, 200, "PUT", app+"/staff-org", map[string]bool{"enabled": true})
	admin := "/assignments/users/" + s.sql("kyidentity", "SELECT id FROM users WHERE username = 'admin'")
	b.admin(s.adminPass, 200, "PUT", app+admin, nil)
	b.admin(s.adminPass, 200, "PUT", app+"/roles/"+made.Role.ID+admin, nil)
}

// agentToken makes a read-only KyPost API token for p. It is never logged.
func (b *browser) agentToken(p *person) string {
	b.t.Helper()
	code, raw := b.confirmed(p, "POST", "/api/agent-tokens", map[string]string{"label": "e2e", "scope": "mcp:read"})
	var ans struct{ Token string }
	if err := json.Unmarshal(raw, &ans); code != http.StatusCreated || err != nil || ans.Token == "" {
		b.t.Fatalf("%s's KyPost API token: %d and no token", p.name, code)
	}
	return ans.Token
}

// agentAnswer is what an API token gets on the first call of an agent's session.
func (s *suite) agentAnswer(t *testing.T, token string) string {
	t.Helper()
	return answer(s.native(t, "POST", post+"/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "e2e", "version": "1"}}},
		map[string]string{"Authorization": "Bearer " + token, "Accept": "application/json, text/event-stream"}))
}
