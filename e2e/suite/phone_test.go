package suite

import (
	"bytes"
	"crypto/mlkem"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// phone is one app's native sign-in: what the server gave it, sent as these headers with no cookie.
type phone map[string]string

// phoneApps are the apps whose pinned server has the native sign-in, with the read a phone makes.
var phoneApps = map[string]struct{ start, exchange, read string }{
	calX:     {"/api/sso/kysignon/native/start", "/api/sso/kysignon/native/exchange", "/api/calendars"},
	messages: {"/api/sso/kyidentity/native/start", "/api/sso/kyidentity/native/exchange", "/api/v1/rooms"},
	notes:    {"/api/v1/auth/native/oidc/start", "/api/v1/auth/native/oidc/exchange", "/api/v1/sync/pending"},
	post:     {"/api/auth/native/oidc/start", "/api/auth/native/oidc/exchange", "/api/notifications/native/pull"},
}

// native sends one request as an app does: JSON, no cookie and no Origin.
func (s *suite) native(t *testing.T, method, rawURL string, body any, hdr map[string]string) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, rawURL, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := (&http.Client{Transport: s.web, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, out
}

var callbackLink = regexp.MustCompile(`href="(https://[^"]*/auth/android/callback[^"]*)"`)

// phone signs p in to app the way its Android app does: a PKCE flow through the phone's own
// browser, which has its own login at KyIdentity, and the App Link's code exchanged by the app.
// The person has no keyring, so the page that would hand over a key is confirmed without one.
func (s *suite) phone(t *testing.T, p *person, app string) phone {
	t.Helper()
	at := phoneApps[app]
	verifier := random(32)
	sum := sha256.Sum256([]byte(verifier))
	// An X-Wing public key: ML-KEM-768's, then X25519's, which any 32 bytes are.
	kem, err := mlkem.GenerateKey768()
	if err != nil {
		t.Fatal(err)
	}
	pk := base64.RawURLEncoding.EncodeToString(append(kem.EncapsulationKey().Bytes(), randomBytes(32)...))
	code, raw := s.native(t, "POST", app+at.start, map[string]any{"keyring_pk": pk,
		"code_challenge": base64.RawURLEncoding.EncodeToString(sum[:]), "code_challenge_method": "S256"}, nil)
	var flow struct {
		URL   string `json:"authorize_url"`
		State string `json:"state"`
	}
	if json.Unmarshal(raw, &flow); code != http.StatusOK || flow.URL == "" {
		t.Fatalf("%s's phone at %s, start: %d %.300s", p.name, app, code, raw)
	}

	b := s.browser()
	b.t = t
	b.signIn(p.email, p.password)
	res, body := b.send("GET", flow.URL, nil, nil)
	back := res.Header.Get("Location")
	if m := callbackLink.FindSubmatch(body); m != nil {
		back = html.UnescapeString(string(m[1])) // KyIdentity's "return to the app" page
	}
	u, err := url.Parse(back)
	if err != nil {
		t.Fatalf("%s's phone at %s: KyIdentity sent it to no URL: %v", p.name, app, err)
	}
	grant, state := u.Query().Get("code"), u.Query().Get("state")
	if u.Path == "/keyring-handoff" {
		var ans struct{ Code, State string }
		json.Unmarshal(b.must(200, "POST", issuer+"/api/user/keyring/handoff/"+u.Query().Get("interaction")+"/complete", map[string]any{}, nil), &ans)
		grant, state = ans.Code, ans.State
	}
	if grant == "" || state != flow.State {
		t.Fatalf("%s's phone at %s: authorize %d gave no code; sent to %s with error %q", p.name, app, res.StatusCode, u.Path, u.Query().Get("error"))
	}

	in := map[string]any{"code": grant, "state": state, "code_verifier": verifier, "keyring_pk": pk}
	if app == notes {
		in["device_public_key"], in["label_ciphertext"] = base64.StdEncoding.EncodeToString(randomBytes(32)), ""
	}
	code, raw = s.native(t, "POST", app+at.exchange, in, nil)
	var got struct {
		Token  string `json:"token"`
		ID     string `json:"device_id"`
		Secret string `json:"device_secret"`
		// KyPost's names for the same two.
		MailID     string `json:"deviceId"`
		MailSecret string `json:"deviceSecret"`
	}
	json.Unmarshal(raw, &got)
	switch {
	case code == http.StatusOK && got.Token != "":
		return phone{"Authorization": "Bearer " + got.Token}
	case code == http.StatusOK && got.ID != "" && got.Secret != "":
		return phone{"X-Kynotes-Device-Id": got.ID, "X-Kynotes-Device-Secret": got.Secret, "X-Kynotes-Key-Scheme": "shared-v2"}
	case code == http.StatusOK && got.MailID != "" && got.MailSecret != "":
		return phone{"X-Kypost-Device-Id": got.MailID, "X-Kypost-Device-Secret": got.MailSecret}
	case code == http.StatusOK:
		t.Fatalf("%s's phone at %s: the exchange gave no credential", p.name, app) // the body may hold one: never logged
	}
	t.Fatalf("%s's phone at %s, exchange: %d %.300s", p.name, app, code, raw)
	return nil
}

// answer is a status with the error code the app put in its body, such as "403 org_not_active".
func answer(code int, body []byte) string {
	var flat struct {
		Code          string `json:"code"`
		Error         any    `json:"error"`
		Authenticated *bool  `json:"authenticated"`
		Wipe          bool   `json:"wipe"`
	}
	json.Unmarshal(body, &flat)
	out := fmt.Sprint(code)
	nested, _ := flat.Error.(map[string]any)
	switch name, _ := nested["code"].(string); {
	case flat.Code != "":
		out += " " + flat.Code
	case name != "":
		out += " " + name
	case flat.Authenticated != nil && !*flat.Authenticated:
		out += " signed out"
	case flat.Error != nil:
		out += fmt.Sprintf(" %.60v", flat.Error)
	}
	if flat.Wipe {
		out += " wipe"
	}
	return out
}

// credentials are what one person holds at every app, by "app kind".
type credentials struct {
	browsers map[string]*browser
	phones   map[string]phone
	notes    notesData
	apiToken string // KyPost's, the only app with one in hosted mode
}

func (s *suite) credentials(t *testing.T, p *person, d notesData) credentials {
	t.Helper()
	c := credentials{browsers: map[string]*browser{}, phones: map[string]phone{}, notes: d}
	for _, app := range []string{calX, messages, post, notes} {
		c.browsers[app] = p.signedIn(t, app)
	}
	for app := range phoneApps {
		c.phones[app] = s.phone(t, p, app)
	}
	c.apiToken = c.browsers[post].agentToken(p)
	return c
}

// answers is what each credential gets now.
func (s *suite) answers(t *testing.T, c credentials) map[string]string {
	t.Helper()
	name := func(app string) string { return strings.TrimSuffix(strings.TrimPrefix(app, "https://"), ".e2e.test") }
	out := map[string]string{}
	for app, b := range c.browsers {
		path, hdr := "/api/auth/me", map[string]string(nil)
		switch app {
		case calX, messages:
			path = phoneApps[app].read
		case notes:
			path, hdr = "/api/v1/containers", notesHdr
		}
		out[name(app)+" browser"] = answer(b.do("GET", app+path, nil, hdr))
	}
	for app, p := range c.phones {
		out[name(app)+" phone"] = answer(s.native(t, "GET", app+phoneApps[app].read, nil, p))
	}
	token := s.agentAnswer(t, c.apiToken)
	if token == "403 encryption_setup_required" {
		token = "200" // KyPost took the token; it then wants the mail encryption a person sets up in a browser
	}
	out["post API token"] = token
	got := s.notesAnswers(c.browsers[notes], c.notes)
	out["notes linked device"], out["notes sealed link"] = got.device, got.sealed
	return out
}

// erases are the answers on which an app's phone erases what it holds, as the Android apps read them.
var erases = map[string][]string{
	"cal-x":    {"account_revoked"},
	"messages": {"session_revoked", "device_revoked"},
	"notes":    {"device_revoked"},
	"post":     {"device_revoked"},
}

// paused checks the answers of a paused org's credentials against want: "403 org_not_active" during
// the pause and "200" after it. An app that hears of the sign-out before it knows of the pause may
// say the sign-in expired. "Revoked" in any form is wrong for a pause, and on some of those answers
// a phone erases its data.
func paused(t *testing.T, when string, got map[string]string, want string) {
	t.Helper()
	for who, a := range got {
		app, kind, _ := strings.Cut(who, " ")
		phone, hasPhone := got[app+" phone"]
		// KyNotes' browser and linked device and KyPost's browser don't say why a sign-in ended;
		// their phone does.
		unsaid := a == "401 unauthenticated" || a == "200 signed out"
		if a == want || strings.HasSuffix(a, "_expired") || unsaid && strings.HasSuffix(phone, "_expired") {
			continue
		}
		if !hasPhone && want != "200" && (unsaid || strings.HasPrefix(a, "401")) {
			continue // a pinned app from before the pause existed only has to refuse
		}
		note := ""
		for _, code := range erases[app] {
			if kind == "phone" && strings.Contains(a, code) || strings.Contains(a, "wipe") {
				note = "; the phone erases its data on this"
				break
			}
		}
		t.Errorf("%s, %s: %s, want %s%s (expected until KyIdentity #505)", when, who, a, want, note)
	}
}
