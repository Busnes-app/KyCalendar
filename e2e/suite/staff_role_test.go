package suite

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// appAddress is the address of client's app at KyIdentity, for assign, read as the staff administrator by.
func (s *suite) appAddress(t *testing.T, by *person, client string) string {
	t.Helper()
	staff := *by.browser
	staff.t = t
	var registry struct {
		Records []struct{ ID, ClientID string }
	}
	if err := json.Unmarshal(staff.must(200, "GET", issuer+"/api/admin/app-registry", nil, staff.staffOrg()), &registry); err != nil {
		t.Fatal(err)
	}
	for _, r := range registry.Records {
		if r.ClientID == client {
			return issuer + "/api/admin/app-registry/" + r.ID
		}
	}
	t.Fatalf("no app registry record for %s", client)
	return ""
}

// appRole gives userID, of the staff organization, an app and a new role in it, as the staff
// administrator by: the app is turned on for that organization first. It returns the role's address
// at KyIdentity, for assign.
func (s *suite) appRole(t *testing.T, by *person, client, role, userID string) string {
	t.Helper()
	staff := *by.browser
	staff.t, staff.org = t, s.staff.staffOrg()["X-Ky-Org"]
	app := s.appAddress(t, by, client)
	var made struct{ Role struct{ ID string } }
	raw := staff.admin(by.password, 200, "POST", app+"/roles", map[string]string{"name": role, "description": role})
	if json.Unmarshal(raw, &made) != nil || made.Role.ID == "" {
		t.Fatalf("%s role: %s", role, raw)
	}
	staff.admin(by.password, 200, "PUT", app+"/staff-org", map[string]bool{"enabled": true})
	staff.admin(by.password, 200, "PUT", app+"/assignments/users/"+userID, nil)
	at := app + "/roles/" + made.Role.ID
	s.assign(t, by, "PUT", at, staff.org, userID)
	return at
}

// assign gives (PUT) or takes away (DELETE) the app or the role at for userID of org, as by.
func (s *suite) assign(t *testing.T, by *person, method, at, org, userID string) {
	t.Helper()
	staff := *by.browser
	staff.t, staff.org = t, org
	staff.admin(by.password, 200, method, at+"/assignments/users/"+userID, nil)
}

// staffApp is an app whose staff administrators KyIdentity names by a role.
type staffApp struct {
	app, client, role string
	read, change      string   // administrator routes: a GET, and a PUT of an empty network list
	passwords         []string // POST routes that took a password
	// confirm confirms the change that was refused with body, as p, and returns what its repeat must send.
	confirm func(b *browser, p *person, body []byte) map[string]string
}

var staffApps = []staffApp{
	{app: drive, client: "kydrive", role: "kydrive.admin", read: "/api/settings/rate-limit-networks", change: "/api/settings/rate-limit-networks",
		passwords: []string{"/api/auth/login", "/api/auth/change-password", "/api/auth/step-up"},
		confirm: func(b *browser, p *person, _ []byte) map[string]string {
			b.driveConfirm(p)
			return nil
		}},
	{app: notes, client: "kynotes", role: "kynotes.admin", read: "/api/v1/admin/orgs", change: "/api/v1/admin/rate-limit-networks",
		passwords: []string{"/api/v1/auth/login", "/api/v1/auth/password", "/api/v1/auth/step-up"},
		confirm: func(b *browser, p *person, body []byte) map[string]string {
			var ask struct{ Error struct{ Challenge string } }
			var start struct{ URL string }
			if json.Unmarshal(body, &ask) != nil || ask.Error.Challenge == "" {
				b.t.Fatalf("KyNotes' refusal names no challenge: %.300s", body)
			}
			json.Unmarshal(b.must(200, "POST", notes+"/api/v1/auth/oidc/step-up", map[string]string{"challenge": ask.Error.Challenge}, nil), &start)
			code, _ := b.reauth(p, start.URL)
			b.t.Logf("%s's confirmation at KyNotes ends with %d", p.name, code)
			return map[string]string{"X-Kynotes-Step-Up": ask.Error.Challenge}
		}},
}

// driveConfirm confirms b's KyDrive session through KyIdentity. KyDrive takes it for five minutes.
func (b *browser) driveConfirm(p *person) {
	b.t.Helper()
	code, _ := b.reauth(p, drive+"/api/sso/kysignon/login?step_up=1&return=/")
	b.t.Logf("%s's confirmation at KyDrive ends with %d", p.name, code)
}

// changes sends a's administrator change as p in b, confirming it when asked, and returns every answer.
func (a staffApp) changes(b *browser, p *person) []string {
	b.t.Helper()
	put := func(hdr map[string]string) (string, []byte) {
		code, out := b.do("PUT", a.app+a.change, map[string]string{"networks": ""}, hdr)
		return answer(code, out), out
	}
	first, body := put(nil)
	if !strings.Contains(first, "step_up_required") {
		return []string{first}
	}
	again, _ := put(a.confirm(b, p, body))
	return []string{first, again}
}

func last(answers []string) string { return answers[len(answers)-1] }

// staffByRole checks a's administrators: only somebody of the staff organization with the role in
// KyIdentity is one, for as long as they have it. holder gets the role from by. The first staff
// administrator never has it, and customer, of customerOrg, gets it for a moment.
func (s *suite) staffByRole(t *testing.T, a staffApp, by, holder, customer *person, customerOrg string) {
	staffOrg := s.staff.staffOrg()["X-Ky-Org"]
	role := s.appRole(t, by, a.client, a.role, holder.userID)
	reads := func(b *browser) string { return answer(b.do("GET", a.app+a.read, nil, nil)) }
	no := func(who string, b *browser, p *person) {
		t.Helper()
		if got := reads(b); !strings.HasPrefix(got, "403") {
			t.Errorf("%s reads the administrator page: %s, want 403", who, got)
		}
		if got := a.changes(b, p); !strings.HasPrefix(last(got), "403") {
			t.Errorf("%s changes a setting: %v, want 403", who, got)
		}
	}

	// An app may hear that it is on for the staff organization only at its next poll, within a minute.
	if a.app == notes {
		defer func() {
			t.Logf("KyNotes' staff organization (status|enabled|revision|home region): %s; KyIdentity's home region for it: %s",
				s.sql("kynotes", "SELECT concat_ws('|', status, enabled, revision, home_region) FROM orgs WHERE id = '"+staffOrg+"'"),
				s.sql("kyidentity", "SELECT home_region FROM orgs WHERE id = '"+staffOrg+"'"))
		}()
	}
	var b *browser
	turnedOn := time.Now()
	waitUntil(t, 90*time.Second, "staff with the role signs in at "+a.client, func() bool {
		var r signIn
		b, r = holder.signInToApp(t, a.app)
		return r.signedIn
	})
	t.Logf("staff with the role signed in at %s %s after it was turned on for their organization", a.client, time.Since(turnedOn).Round(time.Second))
	if got := reads(b); got != "200" {
		t.Errorf("staff with the role reads the administrator page: %s, want 200", got)
	}
	if got := a.changes(b, holder); len(got) != 2 || last(got) != "200" {
		t.Errorf("staff with the role changes a setting: %v, want a confirmation and then 200", got)
	}
	for _, path := range a.passwords {
		if code, out := b.do("POST", a.app+path, map[string]string{"username": holder.email, "password": holder.password}, nil); code != http.StatusNotFound {
			t.Errorf("POST %s: %d, want 404: %.200s", path, code, out)
		}
	}
	first := s.firstStaff()
	// The app itself, without the role: else KyIdentity refuses them and the app is never asked.
	giver := *by.browser
	giver.t, giver.org = t, staffOrg
	giver.admin(by.password, 200, "PUT", role[:strings.Index(role, "/roles/")]+"/assignments/users/"+s.sql("kyidentity", "SELECT id FROM users WHERE username = '"+firstAdminName+"'"), nil)
	no("staff without the role", first.signedIn(t, a.app), first)
	s.assign(t, by, "PUT", role, customerOrg, customer.userID)
	no("a customer with a role of that name", customer.signedIn(t, a.app), customer)
	s.assign(t, by, "DELETE", role, customerOrg, customer.userID)

	// The role is taken away while two sessions are open: one with a confirmation, one without.
	other := *holder
	other.browser = s.browser()
	other.browser.signIn(holder.email, holder.password)
	second := other.signedIn(t, a.app)
	s.assign(t, by, "DELETE", role, staffOrg, holder.userID)
	since := time.Now()
	got := a.changes(second, &other)
	t.Logf("right after the role was taken away, a session without a confirmation: %v", got)
	if last(got) == "200" {
		t.Errorf("a change after the role was taken away: %v, want it refused", got)
	}
	// KyIdentity ends the app's sign-ins when a role changes (roleChangeTx).
	within(t, "the role was taken away", 30*time.Second, func() []string {
		var open []string
		for who, b := range map[string]*browser{"the confirmed session": b, "the other session": second} {
			if got := reads(b); got == "200" {
				open = append(open, who+" still reads the administrator page")
			}
		}
		return open
	})
	t.Logf("no open session administers %s, %s after the role was taken away", a.client, time.Since(since).Round(time.Second))
	if got := a.changes(b, holder); last(got) == "200" {
		t.Errorf("the confirmed session after the role was taken away: %v, want it refused", got)
	}
	if again, r := holder.signInToApp(t, a.app); r.signedIn {
		no("staff whose role was taken away, signed in again,", again, holder)
	} else {
		t.Logf("staff whose role was taken away can't sign in at %s: %+v", a.client, r) // KyNotes keeps the two kinds of account apart
	}

	// Ending the person's sessions at KyIdentity ends a confirmed administrator's here, reading included.
	s.assign(t, by, "PUT", role, staffOrg, holder.userID)
	given, tries := time.Now(), 0
	// Giving a role signs the person out of the app too. A sign-in in that same moment may have to start again.
	waitUntil(t, 30*time.Second, "staff with the role again signs in at "+a.client, func() bool {
		var r signIn
		b, r = holder.signInToApp(t, a.app)
		if tries++; !r.signedIn {
			t.Logf("try %d, %s after the role was given again: %+v", tries, time.Since(given).Round(100*time.Millisecond), r)
		}
		return r.signedIn
	})
	if got := a.changes(b, holder); last(got) != "200" {
		t.Errorf("staff with the role again changes a setting: %v, want 200", got)
	}
	staff := *s.staff
	staff.t, staff.org = t, staffOrg
	staff.must(200, "POST", issuer+"/api/admin/users/"+holder.userID+"/revoke-sessions", nil, nil)
	since = time.Now()
	within(t, "the person's sessions were ended at KyIdentity", 30*time.Second, func() []string {
		if got := reads(b); !strings.HasPrefix(got, "401") {
			return []string{"the administrator page answers " + got + ", want 401"}
		}
		return nil
	})
	t.Logf("signed out of %s %s after KyIdentity ended the sessions", a.client, time.Since(since).Round(time.Second))
	holder.browser = s.browser()
	holder.browser.signIn(holder.email, holder.password)
}

// delivered fails when a message from KyIdentity to an app is still open. Each is reported once.
func (s *suite) delivered(t *testing.T) {
	t.Helper()
	within(t, "KyIdentity's messages about people", 20*time.Second, func() []string {
		var held []string
		for _, row := range strings.Split(s.sql("kyidentity", `SELECT concat_ws(' ', p.name, a.event_type, 'about', u.username, 'sent', to_char(a.started_at, 'HH24:MI:SS')) FROM sync_delivery_attempts a
JOIN paired_systems p ON p.id = a.system_id LEFT JOIN users u ON u.id = a.user_id ORDER BY a.started_at`), "\n") {
			if row != "" && !s.held[row] {
				held = append(held, row+" is open")
			}
		}
		return held
	})
	for _, row := range strings.Split(s.sql("kyidentity", `SELECT concat_ws(' ', p.name, a.event_type, 'about', u.username, 'sent', to_char(a.started_at, 'HH24:MI:SS')) FROM sync_delivery_attempts a
JOIN paired_systems p ON p.id = a.system_id LEFT JOIN users u ON u.id = a.user_id`), "\n") {
		s.held[row] = true
	}
	if n := s.sql("kyidentity", "SELECT concat_ws(' ', p.name, e.event_type, max(e.last_http_status), count(*)) FROM account_sync_events e JOIN paired_systems p ON p.id = e.system_id WHERE e.status = 'failed' GROUP BY p.name, e.event_type"); n != "" {
		t.Logf("messages KyIdentity gave up (app, event, last answer, number):\n%s", n)
	}
}

// newOrgWhileRunning turns KyDrive on for an organization whose people have accounts already, gives it
// to them as admin, and expects KyDrive to learn of them, and then of one who is disabled. It returns
// the organization and its holder.
func (s *suite) newOrgWhileRunning(t *testing.T, admin *person, billing, portal platform, sink mailSink) (*org, *person) {
	t.Helper()
	invited := func(name string) *person {
		return &person{name: name, email: name + "@people.e2e.test", password: "Aa1!" + random(12), browser: s.browser()}
	}
	signIn := func(p *person) {
		p.browser.must(200, "GET", issuer+"/api/auth/csrf", nil, nil)
		p.browser.register(sink.activation(p.email), p.password)
		p.browser.signIn(p.email, p.password)
	}
	d1, d2 := invited("d1"), invited("d2")
	ans := billing.must(201, "POST", "/orgs", map[string]any{"name": "Org D", "home_region": "e2e-1", "plan": "e2e", "max_seats": 5,
		"storage_bytes": 1 << 30, "storage_per_seat_bytes": 0, "holder_email": d1.email, "holder_name": d1.name,
		"holder_mailbox_address": d1.mailbox(), "apps": appsOn(append(suiteApps, "portal")...), "billing_ref": "e2e-D-" + random(4), "revision": 1})
	id := str(t, ans, "id")
	d1.userID = str(t, ans, "account_holder_user_id")
	signIn(d1)
	portal.t, portal.holder = t, s.portalToken(d1.browser)
	d2.userID = str(t, portal.must(201, "POST", "/orgs/"+id+"/members", map[string]any{"email": d2.email, "name": d2.name, "mailbox_address": d2.mailbox()}), "user_id")
	signIn(d2)

	// delivered waits for KyIdentity's newest message to KyDrive about p to say active and to arrive.
	delivered := func(p *person, active bool, limit time.Duration) {
		since, last := time.Now(), ""
		within(t, fmt.Sprintf("KyDrive hears that %s is active: %t", p.name, active), limit, func() []string {
			got := s.sql("kyidentity", fmt.Sprintf(`SELECT concat_ws(' ', e.event_type, 'active', e.payload_json::json->>'active', e.status, 'attempts', e.attempts, 'answer', e.last_http_status, e.last_error) FROM account_sync_events e
JOIN paired_systems p ON p.id = e.system_id WHERE p.name = 'kydrive' AND e.user_id = '%s' ORDER BY e.revision DESC LIMIT 1`, p.userID))
			if got != last {
				t.Logf("%s later, KyIdentity's message to KyDrive about %s: %q", time.Since(since).Round(time.Second), p.name, got)
				last = got
			}
			if !strings.Contains(got, fmt.Sprintf(" active %t delivered ", active)) {
				return []string{fmt.Sprintf("KyIdentity's message: %q", got)}
			}
			return nil
		})
	}
	billing.must(200, "PATCH", "/orgs/"+id, map[string]any{"revision": 2, "apps": appsOn(append(suiteApps, "portal", "kydrive")...)})
	kydrive := s.appAddress(t, admin, "kydrive")
	for _, p := range []*person{d1, d2} {
		s.assign(t, admin, "PUT", kydrive, id, p.userID)
	}
	delivered(d1, true, 150*time.Second)
	delivered(d2, true, 60*time.Second)
	portal.must(200, "POST", "/orgs/"+id+"/members/"+d2.userID+"/disable", nil)
	delivered(d2, false, 60*time.Second)
	if got := s.sql("kydrive", "SELECT concat_ws(' ', count(*), max(status)) FROM users WHERE sso_subject = '"+d2.userID+"'"); got != "1 inactive" {
		t.Errorf("KyDrive's account of the disabled member (number, status): %q, want 1 inactive", got)
	}
	return &org{name: "D", cell: "e2e-1", id: id, revision: 2}, d1
}

// resetFactors resets p's second factors at KyIdentity, as staff do for a customer: one administrator
// asks and another approves.
func (s *suite) resetFactors(t *testing.T, asks, approves, p *person, orgID string) {
	t.Helper()
	// A shortcut: KyIdentity takes this only from administrators whose role and passkey are 72 hours old.
	notRun(t, "the 72 hours before a staff administrator may reset a customer's second factors: the driver ages both administrators")
	for _, by := range []*person{asks, approves} {
		s.sql("kyidentity", "UPDATE users SET admin_since = admin_since - interval '73 hours' WHERE username = '"+by.email+"'")
		s.sql("kyidentity", "UPDATE webauthn_credentials SET created_at = created_at - interval '73 hours' WHERE user_id = (SELECT id FROM users WHERE username = '"+by.email+"')")
	}
	for _, by := range []*person{asks, approves} {
		staff := *by.browser
		staff.t, staff.org = t, orgID
		path := "/api/admin/users/" + p.userID + "/reset-mfa"
		if code, out := staff.do("POST", issuer+path, nil, staff.stepUp(by.password, "POST", path)); code/100 != 2 {
			t.Fatalf("%s resets %s's second factors: %d: %.300s", by.name, p.name, code, out)
		}
	}
	delete(s.passkeys, p.email)
}

// factorsReset resets p's second factors. Every app must take the message, and once then has happened, p, with a new
// passkey, must get into every app.
func (s *suite) factorsReset(t *testing.T, asks, approves, p *person, orgID string, then func()) {
	t.Helper()
	apps := []string{calX, messages, post, notes, drive}
	enter := func(when string) {
		t.Helper()
		since, in := time.Now(), map[string]string{}
		within(t, p.name+" signs in at every app "+when, 90*time.Second, func() []string {
			var out []string
			for _, app := range apps {
				if in[appName(app)] != "" {
					continue
				}
				_, r := p.signInToApp(t, app)
				if r.signedIn {
					in[appName(app)] = time.Since(since).Round(100 * time.Millisecond).String()
					continue
				}
				out = append(out, fmt.Sprintf("%s: %+v", appName(app), r))
			}
			return out
		})
		t.Logf("%s got in %s after: %v", p.name, when, in)
	}
	enter("before the reset")
	s.resetFactors(t, asks, approves, p, orgID)
	about := func(where string) string {
		return s.sql("kyidentity", fmt.Sprintf(`SELECT concat_ws(' ', p.name, e.event_type, e.status, 'attempts', e.attempts, 'answer', e.last_http_status) FROM account_sync_events e
JOIN paired_systems p ON p.id = e.system_id WHERE e.user_id = '%s' AND %s ORDER BY p.name, e.created_at`, p.userID, where))
	}
	within(t, "every app takes the reset of "+p.name+"'s second factors", 30*time.Second, func() []string {
		if n := s.sql("kyidentity", "SELECT count(DISTINCT system_id) FROM account_sync_events WHERE event_type = 'user.mfa_reset' AND user_id = '"+p.userID+"'"); n != strconv.Itoa(len(apps)) {
			return []string{n + " apps are told of it, want " + strconv.Itoa(len(apps))}
		}
		if left := about("e.event_type = 'user.mfa_reset' AND e.status <> 'delivered'"); left != "" {
			return strings.Split(left, "\n")
		}
		return nil
	})
	t.Logf("KyIdentity's messages about the reset:\n%s", about("e.event_type = 'user.mfa_reset'"))
	then()
	since := time.Now()
	p.browser = s.browser()
	p.browser.signIn(p.email, p.password)
	t.Logf("%s signed in at KyIdentity with a new passkey in %s", p.name, time.Since(since).Round(100*time.Millisecond))
	enter("afterwards")
	within(t, "KyIdentity's messages about "+p.name, 30*time.Second, func() []string {
		if left := about("e.status <> 'delivered'"); left != "" {
			return strings.Split(left, "\n")
		}
		return nil
	})
}
