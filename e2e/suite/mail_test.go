package suite

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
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
