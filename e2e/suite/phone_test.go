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
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// phone is one app's native sign-in: what the server gave it, sent as these headers with no cookie.
type phone map[string]string

// phoneApps are the apps whose pinned server has the native sign-in: its two steps, the read a
// phone makes, and the two endpoints the app asks before it erases its data (it needs the same
// answer from both). KyDrive's phone signs each request, so it has functions of its own (linkDrive).
var phoneApps = map[string]struct {
	start, exchange, read string
	asks                  [2]string
}{
	calX: {"/api/sso/kysignon/native/start", "/api/sso/kysignon/native/exchange", "/api/calendars",
		[2]string{"/api/e2ee/v1/calendars", "/api/e2ee/v1/accounts/me/wraps"}},
	messages: {"/api/sso/kyidentity/native/start", "/api/sso/kyidentity/native/exchange", "/api/v1/rooms",
		[2]string{"/api/auth/me", "/api/v1/suite/apps"}},
	notes: {"/api/v1/auth/native/oidc/start", "/api/v1/auth/native/oidc/exchange", "/api/v1/sync/pending",
		[2]string{"/api/v1/sync/pending", "/api/v1/me/identity"}},
	post: {"/api/auth/native/oidc/start", "/api/auth/native/oidc/exchange", "/api/notifications/native/pull",
		[2]string{"/api/pgp/bootstrap", "/api/client/version"}},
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

// phoneCode starts p's sign-in to app at the address start the way its Android app does: a PKCE flow
// through the phone's own browser, which has its own login at KyIdentity. It returns what the app then
// exchanges for its credential: the App Link's code and what belongs to it. The person has no keyring,
// so the page that would hand over a key is confirmed without one.
func (s *suite) phoneCode(t *testing.T, p *person, app, start string) map[string]any {
	t.Helper()
	verifier := random(32)
	sum := sha256.Sum256([]byte(verifier))
	// An X-Wing public key: ML-KEM-768's, then X25519's, which any 32 bytes are.
	kem, err := mlkem.GenerateKey768()
	if err != nil {
		t.Fatal(err)
	}
	pk := base64.RawURLEncoding.EncodeToString(append(kem.EncapsulationKey().Bytes(), randomBytes(32)...))
	code, raw := s.native(t, "POST", app+start, map[string]any{"keyring_pk": pk,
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

	return map[string]any{"code": grant, "state": state, "code_verifier": verifier, "keyring_pk": pk}
}

// phone signs p in to app as its Android app does.
func (s *suite) phone(t *testing.T, p *person, app string) phone {
	t.Helper()
	at := phoneApps[app]
	in := s.phoneCode(t, p, app, at.start)
	if app == notes {
		in["device_public_key"], in["label_ciphertext"] = base64.StdEncoding.EncodeToString(randomBytes(32)), ""
	}
	code, raw := s.native(t, "POST", app+at.exchange, in, nil)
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
	drive    *drivePhone
}

func (s *suite) credentials(t *testing.T, p *person, d notesData) credentials {
	t.Helper()
	if !d.complete() {
		t.Fatalf("there is no KyNotes page, link and device of %s: the step that makes them failed", p.name)
	}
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
	out := map[string]string{}
	for app, b := range c.browsers {
		path, hdr := "/api/auth/me", map[string]string(nil)
		switch app {
		case calX, messages:
			path = phoneApps[app].read
		case notes:
			path, hdr = "/api/v1/containers", notesHdr
		case drive:
			path = "/api/drive/workspaces"
		}
		out[appName(app)+" browser"] = answer(b.do("GET", app+path, nil, hdr))
	}
	for app, p := range c.phones {
		out[appName(app)+" phone"] = answer(s.native(t, "GET", app+phoneApps[app].read, nil, p))
	}
	token := s.agentAnswer(t, c.apiToken)
	if token == "403 encryption_setup_required" {
		token = "200" // KyPost took the token; it then wants the mail encryption a person sets up in a browser
	}
	out["post API token"] = token
	if c.drive != nil {
		out["drive phone"] = s.driveAnswer(t, c.drive)
	}
	got := s.notesAnswers(c.browsers[notes], c.notes)
	out["notes linked device"], out["notes sealed link"] = got.device, got.sealed
	return out
}

// erases are the answers on which an app's phone erases what it holds, as the Android apps read them.
var erases = map[string][]string{
	"cal-x":    {"account_revoked", "device_revoked"}, // session_revoked only hides the data: a restore says it too
	"messages": {"session_revoked", "device_revoked"},
	"notes":    {"device_revoked"},
	"post":     {"device_revoked"},
}

func appName(app string) string {
	return strings.TrimSuffix(strings.TrimPrefix(app, "https://"), ".e2e.test")
}

// erasesOn reports whether app's phone erases its data on the answer a.
func erasesOn(app, a string) bool {
	return strings.Contains(a, "wipe") || slices.ContainsFunc(erases[app], func(code string) bool { return strings.Contains(a, code) })
}

// goneOn reports whether a says that app's account is gone: disabled, or its org deleted. KyCalendar
// has a word of its own for that; the others say it like any sign-out that erases.
func goneOn(app, a string) bool {
	return erasesOn(app, a) && (app != "cal-x" || strings.Contains(a, "account_revoked"))
}

// asked is what each phone hears on the two endpoints its app asks before it erases.
func (s *suite) asked(t *testing.T, phones map[string]phone) map[string][2]string {
	t.Helper()
	out := map[string][2]string{}
	for app, p := range phones {
		var both [2]string
		for i, path := range phoneApps[app].asks {
			both[i] = answer(s.native(t, "GET", app+path, nil, p))
		}
		out[appName(app)] = both
	}
	return out
}

// kept fails for a phone that is told, on either endpoint, to erase what it holds.
func (s *suite) kept(t *testing.T, when string, phones map[string]phone) {
	t.Helper()
	for app, both := range s.asked(t, phones) {
		if erasesOn(app, both[0]) || erasesOn(app, both[1]) {
			t.Errorf("%s, %s phone: %v, and it erases its data on this (expected until KyIdentity #505)", when, app, both)
		}
	}
}

// eraseChange is the change that makes an app tell a deleted org's phones to erase, while the
// pinned commit does not have it.
var eraseChange = map[string]string{
	"cal-x": "KyCalendar's change after #389",
}

// enableChange notes the app that does not take a person back who is enabled again.
var enableChange = map[string]string{"cal-x": " (known, needs a KyCalendar PR)"}

// offlineChange notes the app that still tells a phone to erase after its person is enabled again,
// when it should only say that the sign-in expired.
var offlineChange = map[string]string{
	"cal-x":    " (known limit until KyIdentity's logouts say access_ended, after launch)",
	"messages": " (known limit until KyIdentity's logouts say access_ended, after launch)",
	"post":     " (known limit until KyIdentity's logouts say access_ended, after launch)",
}

// offlineLimit are the apps where that is accepted for the launch: logged, not a failure.
var offlineLimit = map[string]bool{"cal-x": true, "messages": true, "post": true}

// erased checks that each phone of a deleted org is told on both endpoints to erase, and that
// somebody who only knows of the phone, with a wrong secret, hears nothing but a refusal.
func (s *suite) erased(t *testing.T, phones map[string]phone) {
	t.Helper()
	for app, both := range s.asked(t, phones) {
		if !goneOn(app, both[0]) || !goneOn(app, both[1]) {
			note := ""
			if change := eraseChange[app]; change != "" {
				note = " (expected until " + change + ")"
			}
			t.Errorf("after the org's deletion, %s phone: %v, want %v on both%s", app, both, erases[app][0], note)
		}
	}
	wrong := map[string]phone{}
	for app, p := range phones {
		wrong[app] = maps.Clone(p)
		for k, v := range p {
			if k == "Authorization" || strings.HasSuffix(k, "-Secret") {
				last := "0"
				if strings.HasSuffix(v, last) {
					last = "1"
				}
				wrong[app][k] = v[:len(v)-1] + last
			}
		}
	}
	for app, both := range s.asked(t, wrong) {
		for _, a := range both {
			if (!strings.HasPrefix(a, "401") && a != "200 signed out") || strings.Contains(a, "revoked") || strings.Contains(a, "wipe") {
				t.Errorf("after the org's deletion, %s phone with a wrong secret: %v, want a plain 401", app, both)
				break
			}
		}
	}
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
		note := " (expected until KyIdentity #505)"
		if who == "post browser" || who == "post API token" {
			// KyPost itself ends or refuses these for a suspended org, whatever a logout says.
			note = " (known, needs a KyPost PR)"
		}
		if kind == "phone" && erasesOn(app, a) {
			note = "; the phone erases its data on this" + note
		}
		t.Errorf("%s, %s: %s, want %s%s", when, who, a, want, note)
	}
}
