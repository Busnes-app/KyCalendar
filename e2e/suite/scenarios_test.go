package suite

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	calX     = "https://cal-x.e2e.test"
	calY     = "https://cal-y.e2e.test"
	messages = "https://messages.e2e.test"
	post     = "https://post.e2e.test"
	// suiteMail is the suite mail domain mailbox addresses live on.
	suiteMail = "mail.e2e.test"
)

type org struct {
	name, cell, id string
	revision       int64
}

type person struct {
	name, org, email, password, userID string
	holder                             bool
	browser                            *browser
}

func (p *person) mailbox() string { return p.name + "@" + suiteMail }

// TestScenarios runs S1-S3, S6, and S7 of the e2e design, with KyNotes' org isolation: orgs A and B in cell e2e-1, C in e2e-2,
// made through KyIdentity's platform API only (E5), then each app's checks.
func TestScenarios(t *testing.T) {
	s := start(t)
	sink := mailSink{t, "http://" + hostPort(t, s.compose, "mail", "8025")}
	// The suite mail domain is the administrator's HTTP setting; mail itself the deployment's.
	s.staff.admin(s.adminPass, 200, "PUT", issuer+"/api/admin/suite-settings/email-domains",
		map[string]any{"domains": []string{suiteMail}})
	base := "http://" + hostPort(t, s.compose, "kyidentity", "5868")
	billing := platform{t: t, base: base, token: s.platformToken("e2e-billing", "orgs:read,orgs:write,orgs:delete")}
	portal := platform{t: t, base: base, token: s.platformToken("e2e-portal", "members:read,members:write")}

	orgs := map[string]*org{"A": {name: "A", cell: "e2e-1"}, "B": {name: "B", cell: "e2e-1"}, "C": {name: "C", cell: "e2e-2"}}
	people := map[string]*person{
		"a1": {name: "a1", org: "A", holder: true}, "a2": {name: "a2", org: "A"},
		"b1": {name: "b1", org: "B", holder: true}, "c1": {name: "c1", org: "C", holder: true},
	}
	for _, p := range people {
		p.email, p.password = p.name+"@people.e2e.test", password()
	}

	// S1, provisioning: holders with the orgs, then a2, each with a mailbox address. A and B paid eight
	// days ago: KyNotes and KyDrive allow public links from a week after an org's first payment. C, and D
	// later, never paid.
	for _, key := range []string{"A", "B", "C"} {
		o, h := orgs[key], people[strings.ToLower(key)+"1"]
		body := map[string]any{"name": "Org " + key, "home_region": o.cell, "plan": "e2e",
			"max_seats": 20, "storage_bytes": 10 << 30, "storage_per_seat_bytes": 0, "holder_email": h.email, "holder_name": h.name,
			"holder_mailbox_address": h.mailbox(), "apps": appsOn(append(suiteApps, "portal")...), "billing_ref": "e2e-" + key + "-" + random(4), "revision": 1}
		if key != "C" {
			body["first_payment_completed_at"] = time.Now().Add(-8 * 24 * time.Hour).Unix()
		}
		ans := billing.must(201, "POST", "/orgs", body)
		o.id, o.revision, h.userID = str(t, ans, "id"), 1, str(t, ans, "account_holder_user_id")
		if ans["home_region"] != o.cell || ans["status"] != "active" {
			t.Fatalf("org %s: %v", key, ans)
		}
	}
	// Each person activates from the mailed link and signs in, enrolling a passkey.
	activate := func(p *person) {
		b := s.browser()
		b.must(200, "GET", issuer+"/api/auth/csrf", nil, nil)
		b.register(sink.activation(p.email), p.password)
		b.signIn(p.email, p.password)
		p.browser = b
	}
	// KyIdentity gives the holder the apps the org is created with, and each new member too: the
	// driver assigns only KyDrive, which comes later. A holder adds a member while signed in to the billing portal.
	activate(people["a1"])
	portal.holder = s.portalToken(people["a1"].browser)
	a2 := people["a2"]
	ans := portal.must(201, "POST", "/orgs/"+orgs["A"].id+"/members", map[string]any{"email": a2.email, "name": a2.name, "mailbox_address": a2.mailbox()})
	a2.userID = str(t, ans, "user_id")

	for _, name := range []string{"a2", "b1", "c1"} {
		activate(people[name])
	}
	for _, key := range []string{"A", "B", "C"} {
		members := portal.must(200, "GET", "/orgs/"+orgs[key].id+"/members", nil)
		if n := len(members["members"].([]any)); n != map[string]int{"A": 2, "B": 1, "C": 1}[key] {
			t.Errorf("org %s has %d members: %v", key, n, members)
		}
	}

	// KyIdentity lets nobody into an app their org doesn't have.
	staff := &person{name: "staff", email: firstAdminName, password: s.adminPass, browser: s.staff}
	if _, r := staff.signInToApp(t, calX); r.signedIn || r.idpError != "access_denied" {
		t.Errorf("staff at X, which their org doesn't have: %+v", r)
	}

	// KyMessages polls every five minutes and KyPost every minute; restarting both runs their
	// startup full org sync immediately so S1 can proceed without waiting for a poll tick.
	s.restartServices("kymessages", "kypost", "kynotes")
	waitUntil(t, 30*time.Second, "KyPost cached orgs A, B, C", func() bool {
		q := fmt.Sprintf("SELECT count(*) FROM kypost_tenancy.orgs WHERE id IN ('%s','%s','%s') AND status = 'active'",
			orgs["A"].id, orgs["B"].id, orgs["C"].id)
		return s.sql("kypost", q) == "3"
	})
	waitUntil(t, 30*time.Second, "KyNotes mirrored orgs A, B, C enabled", func() bool {
		q := fmt.Sprintf("SELECT count(*) FROM orgs WHERE id IN ('%s','%s','%s') AND status = 'active' AND enabled = 1",
			orgs["A"].id, orgs["B"].id, orgs["C"].id)
		return s.sql("kynotes", q) == "3"
	})
	// KyPost creates accounts in multi mode only from signed directory webhooks, never from OIDC
	// tokens. Trigger a full resync now that KyPost holds orgs A, B, and C. KyIdentity asks for a
	// second factor before one since its 64764fec; earlier versions accept it too.
	// The other apps get one too, so that none waits with an event it had refused.
	for _, system := range s.systems {
		s.staff.admin(s.adminPass, 200, "POST", issuer+"/api/admin/systems/"+system+"/resync", nil)
	}
	waitUntil(t, 45*time.Second, "KyPost provisioned a1, a2, b1, c1 via directory webhook", func() bool {
		q := fmt.Sprintf("SELECT count(*) FROM kypost_tenancy.user_orgs WHERE org_id IN ('%s','%s','%s')",
			orgs["A"].id, orgs["B"].id, orgs["C"].id)
		return s.sql("kypost", q) == "4"
	})

	t.Run("S1 two orgs", func(t *testing.T) {
		defer s.delivered(t)
		for _, c := range []struct {
			app string
			who []string
		}{
			{calX, []string{"a1", "a2", "b1"}}, {calY, []string{"c1"}},
			{messages, []string{"a1", "a2", "b1", "c1"}},
			{post, []string{"a1", "a2", "b1", "c1"}},
			{notes, []string{"a1", "a2", "b1"}}, // KyNotes serves cell e2e-1 only
		} {
			for _, name := range c.who {
				if _, r := people[name].signInToApp(t, c.app); !r.signedIn {
					t.Errorf("%s at %s (org %s): not signed in: %+v", name, c.app, people[name].org, r)
				}
			}
		}
		notRun(t, "KyCalendar OIDC callbacks on a different replica: X uses cookie affinity for its process-local nonce key")
		// KyNotes reports each org it serves to KyIdentity (POST /api/suite/storage); KyIdentity
		// stores it in org_storage, and its answer is the grant KyNotes admits writes under.
		waitUntil(t, 90*time.Second, "KyNotes' storage reports for A and B reach KyIdentity", func() bool {
			return s.notesReported(orgs["A"].id) != "" && s.notesReported(orgs["B"].id) != ""
		})
		if r := s.notesReported(orgs["C"].id); r != "" {
			t.Errorf("KyNotes (cell e2e-1) reported usage %s for org C (e2e-2)", r)
		}
		notRun(t, "the other apps' first storage report reaching KyIdentity: checked for KyNotes only")
		notRun(t, "mail to and from KyPost's mailboxes: native receiving and SMTP are off in this run")
	})

	t.Run("S2 cells", func(t *testing.T) {
		defer s.delivered(t)
		// Refused as an org the deployment does not serve: KyCalendar's org gate answer.
		for _, c := range []struct{ app, who string }{{calX, "c1"}, {calY, "a1"}, {calY, "b1"}, {notes, "c1"}} {
			_, r := people[c.who].signInToApp(t, c.app)
			if r.signedIn || r.status != http.StatusForbidden || !strings.Contains(r.body, `"org_not_active"`) {
				t.Errorf("%s at %s: want 403 org_not_active, got %+v", c.who, c.app, r)
			}
		}
		notRun(t, "KyPost cell isolation and booking page of a slug made on Y: KyPost runs as one deployment serving both cells (e2e-1,e2e-2)")
		notRun(t, "object keys under cells/<cell>/: only KyNotes uses the run's S3, under orgs/<org>/ or, from KyNotes-server #213, cells/<cell>/orgs/<org>/")
	})

	t.Run("S3 encrypted event in the shipped web app", func(t *testing.T) {
		defer s.delivered(t)
		s.buildBrowser(t)
		s.startCalendarWeb(t)
		start := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Hour)
		title := "S3 " + random(8)
		// busy is whether who sees a1 busy in the event's hour.
		a1Mail := people["a1"].signedIn(t, calX).me(calX).Email
		busy := func(who string) bool {
			q := url.Values{"users": {a1Mail}, "start": {start.Format(time.RFC3339)}, "end": {start.Add(time.Hour).Format(time.RFC3339)}}
			raw := people[who].signedIn(t, calX).must(200, "GET", calX+"/api/freebusy?"+q.Encode(), nil, nil)
			var fb struct {
				People []struct {
					Unknown bool  `json:"unknown"`
					Busy    []any `json:"busy"`
				} `json:"people"`
			}
			if err := json.Unmarshal(raw, &fb); err != nil || len(fb.People) != 1 {
				t.Fatalf("%s's free/busy of a1: %s", who, raw)
			}
			if known := !fb.People[0].Unknown; known != (people[who].org == "A") {
				t.Errorf("%s (org %s) knows a1 at KyCalendar: %t", who, people[who].org, known)
			}
			return len(fb.People[0].Busy) > 0
		}
		if busy("a2") {
			t.Error("a1 is busy before the event is made")
		}

		const local = "2006-01-02T15:04" // the browser's time zone is UTC
		s.visit(t, people["a1"], calX,
			visitStep{Do: "create", Title: title, Start: start.Format(local), End: start.Add(time.Hour).Format(local)}, visitStep{Do: "see", Title: title})
		if !busy("a2") {
			t.Error("a2 does not see a1 busy in the event's hour")
		}
		if busy("b1") {
			t.Error("b1, in another org, sees a1 busy")
		}
		s.visit(t, people["a2"], calX, visitStep{Do: "miss", Title: title})

		// Nothing the server stores holds the title, as text or in a bytea column's hex. a1's address,
		// which the server does keep, shows that the dump holds this cell's rows.
		dump, err := s.compose("exec", "-T", "postgres", "pg_dump", "-U", "postgres", "--data-only", "kycal_x")
		if err != nil || !strings.Contains(dump, a1Mail) {
			t.Fatalf("no usable dump of kycal_x: %v", err)
		}
		if strings.Contains(dump, title) || strings.Contains(dump, hex.EncodeToString([]byte(title))) {
			t.Error("the event's title is readable in KyCalendar's database")
		}

		// After a sign-out at KyIdentity the same browser signs in again and still opens its events.
		s.visit(t, people["a1"], calX, visitStep{Do: "again", Title: title}, visitStep{Do: "see", Title: title}, visitStep{Do: "delete", Title: title})
		if busy("a2") {
			t.Error("a2 still sees a1 busy after the event was deleted")
		}
		notRun(t, "inviting a2, the meeting room at KyMessages, and a cancellation freeing a2's hour: the pinned hosted web app refuses people and meetings (web/src/sealedCalendarData.tsx, eventFields)")
		notRun(t, "invitations by mail to and from people outside: native receiving and SMTP are off")
	})

	t.Run("S4 encrypted mail between two members", func(t *testing.T) {
		defer s.delivered(t)
		s.buildBrowser(t)
		a1, a2, b1 := people["a1"], people["a2"], people["b1"]
		title, text, early, draft := "S4 "+random(8), "words "+random(8), "S4 early "+random(8), "S4 draft "+random(8)

		// a2 has not set up encryption yet: a message must not go out readable.
		said := s.visit(t, a1, post, visitStep{Do: "attempt", To: a2.mailbox(), Title: early, Text: text})
		if !strings.Contains(said, "REFUSED") {
			t.Errorf("a1's message to a2, who can't receive encrypted mail yet, was not refused (expected until KyPost #1042 and #1043)")
		}

		s.visit(t, a2, post, visitStep{Do: "none", Title: title, Folder: "Inbox"}) // sets up a2's encryption
		s.visit(t, a1, post, visitStep{Do: "write", To: a2.mailbox(), Title: title, Text: text})
		sent := time.Now()
		s.visit(t, a2, post, visitStep{Do: "read", Title: title, Text: text, Folder: "Inbox"})
		t.Logf("sent, delivered, found, opened and opened again after a reload within %s", time.Since(sent).Round(time.Second))
		s.visit(t, a1, post, visitStep{Do: "read", Title: title, Text: text, Folder: "Sent"},
			visitStep{Do: "draft", To: a2.mailbox(), Title: draft, Text: text})
		s.visit(t, b1, post, visitStep{Do: "none", Title: title, Folder: "Inbox"})

		// Neither the message nor a1's copy nor the draft is readable in the database or the files.
		dump, err := s.compose("exec", "-T", "postgres", "pg_dump", "-U", "postgres", "--data-only", "kypost")
		if err != nil || !strings.Contains(dump, a1.mailbox()) {
			t.Fatalf("no usable dump of kypost: %v", err)
		}
		// First that they are there, as OpenPGP: a1's Sent copy and the draft in the database. a2's copy,
		// which a1's browser encrypted, is an object under the org's key, so a2 asks KyPost for what it holds.
		if n := strings.Count(dump, hex.EncodeToString([]byte("multipart/encrypted"))); n < 2 {
			t.Errorf("KyPost's database holds %d encrypted messages, want a1's Sent copy and the draft", n)
		}
		inbox := a2.signedIn(t, post)
		var list struct {
			ByTab map[string][]struct {
				MessageID string `json:"messageId"`
			} `json:"byTab"`
		}
		if err := json.Unmarshal(inbox.must(200, "GET", post+"/api/inbox?mailbox=INBOX&bodies=0", nil, nil), &list); err != nil {
			t.Fatalf("a2's inbox: %v", err)
		}
		received := 0
		for _, tab := range list.ByTab {
			for _, m := range tab {
				received++
				var held struct {
					Encrypted string `json:"encryptedPayload"`
				}
				raw := inbox.must(200, "GET", post+"/api/mail/pgp-payload?mailbox=INBOX&messageId="+url.QueryEscape(m.MessageID), nil, nil)
				if err := json.Unmarshal(raw, &held); err != nil || !strings.HasPrefix(held.Encrypted, "-----BEGIN PGP MESSAGE-----") {
					t.Errorf("KyPost holds a message in a2's inbox that is not OpenPGP: %v", err)
				}
			}
		}
		if received == 0 {
			t.Error("KyPost lists no message in a2's inbox")
		}
		for what, secret := range map[string]string{"text": text, "subject": title, "draft's subject": draft} {
			for _, form := range []string{secret, hex.EncodeToString([]byte(secret)), strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(secret)), "=")} {
				if strings.Contains(dump, form) {
					t.Errorf("the %s is readable in KyPost's database", what)
					break
				}
			}
			if out, _ := s.compose("exec", "-T", "s3", "grep", "-rlF", secret, "/data"); strings.Contains(out, "/data") {
				t.Errorf("the %s is readable in KyPost's files: %s", what, out)
			}
		}
	})

	var admin2, admin3 *person
	t.Run("S5 encrypted files in Drive", func(t *testing.T) {
		defer s.delivered(t)
		admin2 = s.driveFiles(t, billing, sink, orgs, people)
	})
	t.Run("Staff administrators by role", func(t *testing.T) {
		defer s.delivered(t)
		if admin2 == nil {
			t.Fatal("S5 left no second staff administrator")
		}
		// KyIdentity limits one account's password confirmations, so each app's come from another one.
		admin3 = s.staffPerson(t, sink, admin2, "admin3", "admin")
		operator := s.staffPerson(t, sink, admin2, "operator", "user")
		for i, a := range staffApps {
			t.Run(a.client, func(t *testing.T) {
				s.staffByRole(t, a, []*person{admin2, admin3}[i], operator, people["a2"], orgs["A"].id)
			})
		}
	})
	var orgD *org
	var d1 *person
	t.Run("A new organization while Drive runs", func(t *testing.T) {
		if !s.driveUp {
			t.Fatal("S5 did not start KyDrive")
		}
		if admin3 == nil {
			t.Fatal("there is no third staff administrator")
		}
		defer s.delivered(t)
		orgD, d1 = s.newOrgWhileRunning(t, admin3, billing, portal, sink)
	})

	t.Run("An organization that never paid makes no public link", func(t *testing.T) {
		if orgD == nil {
			t.Fatal("the step before left no organization D")
		}
		defer s.delivered(t)
		s.noPublicLink(t, d1)
	})

	// KyNotes' data for S8, S6 and S7: a1's and b1's notebook, page, attachment, sealed link and device.
	var aNotes, bNotes notesData
	t.Run("KyNotes cross-org isolation on every credential", func(t *testing.T) {
		defer s.delivered(t)
		a1n, b1n := people["a1"].signedIn(t, notes), people["b1"].signedIn(t, notes)
		waitUntil(t, 90*time.Second, "KyNotes holds pool grants for A and B", func() bool {
			return s.sql("kynotes", fmt.Sprintf("SELECT count(*) FROM org_pool WHERE org_id IN ('%s','%s')", orgs["A"].id, orgs["B"].id)) == "2"
		})
		awaitPublicLinks(t, a1n, notes, "A")
		awaitPublicLinks(t, b1n, notes, "B")
		aNotes, bNotes = s.notesWrite(t, a1n, orgs["A"].id, people["a1"].userID), s.notesWrite(t, b1n, orgs["B"].id, people["b1"].userID)
		if s.s3OrgFiles("kynotes", orgs["B"].id) == 0 {
			t.Errorf("no KyNotes object under orgs/%s/ in S3", orgs["B"].id)
		}
		// Each credential works for its own org.
		if got := s.notesAnswers(b1n, bNotes); got != (notesAnswer{"200", "200", "200"}) {
			t.Errorf("b1's KyNotes credentials: %+v", got)
		}
		// KyNotes dropped the readable link to one page (3db4f3de); its route stays refused, for the
		// page's owner and for another org.
		for who, b := range map[string]*browser{"a1, its owner": a1n, "b1, of another org": b1n} {
			if code, body := b.do("POST", notes+"/api/v1/objects/"+aNotes.oid+"/share-links", map[string]any{"version": 1,
				"expiresAt": time.Now().UTC().Add(time.Hour).Format(time.RFC3339)}, notesHdr); code != http.StatusMethodNotAllowed {
				t.Errorf("a page link made by %s: %d, want 405: %s", who, code, body)
			}
		}
		a1n.must(200, "GET", notes+"/api/v1/objects/"+aNotes.oid, nil, notesHdr)
		// And none reaches the other org's notebook: session, device, or the org's links.
		for _, c := range []struct {
			who  string
			code int
		}{
			{"b1 session", func() int { c, _ := b1n.do("GET", notes+"/api/v1/objects/"+aNotes.oid, nil, notesHdr); return c }()},
			{"b1 session changes", func() int {
				c, _ := b1n.do("GET", notes+"/api/v1/containers/"+aNotes.cid+"/changes", nil, notesHdr)
				return c
			}()},
			{"b1 device", func() int { c, _ := s.notesDevice(bNotes, "/api/v1/objects/"+aNotes.oid); return c }()},
			{"a1 session", func() int { c, _ := a1n.do("GET", notes+"/api/v1/objects/"+bNotes.oid, nil, notesHdr); return c }()},
		} {
			if c.code == http.StatusOK || c.code/100 == 5 {
				t.Errorf("%s read the other org's KyNotes page: %d", c.who, c.code)
			}
		}
		var listed []struct{ ID string }
		var wrap struct{ Containers []struct{ ID string } }
		raw := b1n.must(200, "GET", notes+"/api/v1/containers", nil, notesHdr)
		if json.Unmarshal(raw, &listed) != nil {
			json.Unmarshal(raw, &wrap)
			listed = wrap.Containers
		}
		for _, c := range listed {
			if c.ID == aNotes.cid {
				t.Errorf("b1's KyNotes notebook list holds org A's notebook %s", aNotes.cid)
			}
		}
		// The pool usage KyNotes reports to KyIdentity grows with B's writes.
		waitUntil(t, 90*time.Second, "KyNotes reports org B's new bytes to KyIdentity", func() bool {
			n, _ := strconv.ParseInt(s.notesReported(orgs["B"].id), 10, 64)
			return n > 0
		})
	})

	t.Run("S8 a member is disabled and enabled again", func(t *testing.T) {
		defer s.delivered(t)
		a1Has := s.credentials(t, people["a1"], aNotes)
		a2 := people["a2"]
		// Phones that a2 lost and signs out from another browser while they are off. They stay off, too,
		// until a2 is enabled again.
		lost := map[string]phone{}
		for app := range phoneApps {
			lost[app] = s.phone(t, a2, app)
		}
		a2.browser = s.browser()
		a2.browser.signIn(a2.email, a2.password)
		a2.browser.must(200, "POST", issuer+"/api/user/sessions/revoke-others", nil, nil)
		within(t, "KyIdentity's sign-outs for a2", 30*time.Second, func() []string {
			if n := s.sql("kyidentity", fmt.Sprintf("SELECT count(*) FROM logout_deliveries WHERE user_id = '%s' AND status <> 'delivered'", a2.userID)); n != "0" {
				return []string{n + " not delivered"}
			}
			return nil
		})
		a2Notes := s.notesWrite(t, a2.signedIn(t, notes), orgs["A"].id, a2.userID)
		a2Has := s.credentials(t, a2, a2Notes)
		apps := []string{calX, messages, post, notes}
		if s.driveUp {
			apps = append(apps, drive)
			a1Has.browsers[drive], a2Has.browsers[drive] = people["a1"].signedIn(t, drive), a2.signedIn(t, drive)
			a2Has.browsers[drive].noDriveCode(a2)
			a2Has.drive = s.linkDrive(t, a2)
		}
		// Phones that are switched off until a2 is enabled again.
		offline := map[string]phone{}
		for app := range phoneApps {
			offline[app] = s.phone(t, a2, app)
		}
		member := "/orgs/" + orgs["A"].id + "/members/" + a2.userID
		portal.holder = s.portalToken(people["a1"].browser)
		working := func(when string, c credentials) {
			for who, a := range s.answers(t, c) {
				if a != "200" {
					t.Errorf("%s, %s: %s, want 200", when, who, a)
				}
			}
		}
		working("a2 before", a2Has)

		portal.must(200, "POST", member+"/disable", nil)
		since := time.Now()
		within(t, "a2, disabled", 30*time.Second, func() []string {
			var in []string
			for who, a := range s.answers(t, a2Has) {
				if a == "200" && who != "notes sealed link" { // a link belongs to its reader, not to a2's sign-in
					in = append(in, who+" still works")
				}
			}
			return in
		})
		t.Logf("every app refused a2 after %s", time.Since(since).Round(time.Second))
		within(t, "a2's phones, disabled", 30*time.Second, func() []string {
			var bad []string
			for app, both := range s.asked(t, a2Has.phones) {
				if !goneOn(app, both[0]) || !goneOn(app, both[1]) {
					bad = append(bad, fmt.Sprintf("%s phone hears %v, want %v on both", app, both, erases[app][0]))
				}
			}
			return bad
		})
		if a2Has.drive != nil {
			if got := s.driveAnswer(t, a2Has.drive); got != "401 device_revoked wipe" {
				t.Errorf("a2's Drive phone while a2 is disabled: %s, want 401 device_revoked wipe", got)
			}
		}
		t.Logf("a2 while disabled: %v; phones %v", s.answers(t, a2Has), s.asked(t, a2Has.phones))
		b := s.browser()
		b.must(200, "GET", issuer+"/api/auth/csrf", nil, nil)
		if code, body := b.login(a2.email, a2.password, ""); code == http.StatusOK {
			t.Errorf("a2 signed in at KyIdentity while disabled: %s", body)
		}
		working("a1 while a2 is disabled", a1Has)

		portal.must(200, "POST", member+"/enable", nil)
		since = time.Now()
		a2.browser = s.browser()
		a2.browser.signIn(a2.email, a2.password)
		locked := map[string]bool{}
		within(t, "a2, enabled again", 30*time.Second, func() []string {
			clear(locked)
			var out []string
			for _, app := range apps {
				if _, r := a2.signInToApp(t, app); !r.signedIn {
					locked[app] = true
					out = append(out, fmt.Sprintf("%s: %+v%s", app, r, enableChange[appName(app)]))
				}
			}
			return out
		})
		t.Logf("a2 enabled again, %s later, locked out of %v; what KyIdentity told the apps about a2:\n%s", time.Since(since).Round(time.Second), locked,
			s.sql("kyidentity", fmt.Sprintf(`SELECT p.name, e.event_type, e.revision, e.payload_json::json->>'active', e.status, e.attempts, COALESCE(e.last_http_status, 0), left(e.last_error_body, 120), e.created_at, e.updated_at
FROM account_sync_events e JOIN paired_systems p ON p.id = e.system_id WHERE e.user_id = '%s' ORDER BY 1, e.created_at`, a2.userID)))
		for app := range phoneApps {
			if !locked[app] {
				s.phone(t, a2, app)
			}
		}
		// The old sign-ins stay ended: a2 signed in anew.
		old := s.answers(t, a2Has)
		t.Logf("a2's old sign-ins after being enabled again: %v", old)
		for who, a := range old {
			if a == "200" && who != "notes sealed link" {
				t.Errorf("%s: a2's sign-in from before works again", who)
			}
		}
		// More important than the one below: a phone a2 signed out must erase, whatever came later.
		away := s.asked(t, lost)
		t.Logf("phones a2 signed out before all this: %v", away)
		for app, both := range away {
			want, note := erases[app][0], ""
			if app == "cal-x" {
				want, note = "device_revoked", " (expected until KyCalendar's server change)"
			}
			if !strings.Contains(both[0], want) || !strings.Contains(both[1], want) {
				t.Errorf("%s phone that a2 signed out hears %v, want %s on both: a lost phone keeps its data%s", app, both, want, note)
			}
		}
		back := s.asked(t, offline)
		t.Logf("phones that were off while a2 was disabled: %v", back)
		for app, both := range back {
			if erasesOn(app, both[0]) || erasesOn(app, both[1]) {
				say := t.Errorf
				if offlineLimit[app] {
					say = t.Logf
				}
				say("%s phone that was off meanwhile hears %v and erases, though a2 is enabled again%s", app, both, offlineChange[app])
			}
		}
	})

	t.Run("Second factors are reset", func(t *testing.T) {
		if admin3 == nil || orgD == nil {
			t.Fatal("the steps before left no third staff administrator or no organization D")
		}
		t.Run("and the member is disabled and enabled", func(t *testing.T) {
			defer s.delivered(t)
			a2, member := people["a2"], "/orgs/"+orgs["A"].id+"/members/"+people["a2"].userID
			s.factorsReset(t, admin2, admin3, a2, orgs["A"].id, func() {
				portal.holder = s.portalToken(people["a1"].browser)
				portal.must(200, "POST", member+"/disable", nil)
				time.Sleep(10 * time.Second) // KyIdentity tells the apps within a few seconds
				portal.must(200, "POST", member+"/enable", nil)
			})
		})
		t.Run("and the organization is suspended and resumed", func(t *testing.T) {
			defer s.delivered(t)
			s.factorsReset(t, admin2, admin3, d1, orgD.id, func() {
				for _, c := range []struct {
					path, status string
					body         map[string]any
				}{{"/suspend", "suspended", map[string]any{"reason": "payment"}}, {"/resume", "active", map[string]any{}}} {
					orgD.revision++
					c.body["revision"] = orgD.revision
					billing.must(200, "POST", "/orgs/"+orgD.id+c.path, c.body)
					s.restartServices("kymessages")
					s.awaitOrg(t, orgD.id, c.status, c.status)
				}
			})
		})
	})

	var resumedAt time.Time // org B's resume in S6; S7 writes after it
	t.Run("S6 org suspension and resume", func(t *testing.T) {
		defer s.delivered(t)
		b1Old := people["b1"].browser
		a1Has, b1Has := s.credentials(t, people["a1"], aNotes), s.credentials(t, people["b1"], bNotes)
		// serves checks that every credential works.
		serves := func(when string, got map[string]string) {
			for who, a := range got {
				if a != "200" {
					t.Errorf("%s, %s: %s, want 200", when, who, a)
				}
			}
		}
		serves("b1 before the suspension", s.answers(t, b1Has))
		// orgB waits until all four apps hold org B's status.
		orgB := func(status string) { s.awaitOrg(t, orgs["B"].id, status, status) }

		// Suspend org B through the platform API.
		orgs["B"].revision++
		billing.must(200, "POST", "/orgs/"+orgs["B"].id+"/suspend", map[string]any{"reason": "payment", "revision": orgs["B"].revision})
		// KyMessages polls every five minutes; restart it for an immediate sync while letting the
		// others pick up the suspension on their live 1-minute pollers.
		s.restartServices("kymessages")
		orgB("suspended")
		// The logouts KyIdentity sends for the suspension, if any, have been answered.
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
			if s.sql("kyidentity", fmt.Sprintf("SELECT count(*) FROM logout_deliveries WHERE user_id = '%s' AND status = 'queued'", people["b1"].userID)) == "0" {
				break
			}
		}
		t.Logf("KyIdentity's logouts for b1:\n%s", s.sql("kyidentity", fmt.Sprintf(
			"SELECT client_id, status, count(*), max(last_error) FROM logout_deliveries WHERE user_id = '%s' GROUP BY 1, 2 ORDER BY 1, 2", people["b1"].userID)))
		stopped := s.answers(t, b1Has)
		t.Logf("b1 while org B is suspended: %v", stopped)
		if link := stopped["notes sealed link"]; !strings.HasPrefix(link, "404") {
			t.Errorf("b1's sealed link while org B is suspended: %s, want 404", link)
		}
		delete(stopped, "notes sealed link")
		paused(t, "b1 while org B is suspended", stopped, "403 org_not_active")
		s.kept(t, "while org B is suspended", b1Has.phones)

		// Every credential of org B is refused across all four apps.
		if code, _ := b1Old.do("GET", issuer+"/api/auth/me", nil, nil); code == http.StatusOK {
			t.Errorf("b1 old KyIdentity session stayed active while org B suspended: %d", code)
		}
		freshB1 := s.browser()
		freshB1.must(200, "GET", issuer+"/api/auth/csrf", nil, nil)
		// b1 is org B's holder and proved their password: while a payment is open, KyIdentity lets them
		// in to export and to pay, and to nothing else (the apps refused every credential above).
		if code, body := freshB1.login(people["b1"].email, people["b1"].password, ""); code != http.StatusOK ||
			!strings.Contains(string(body), `"exportOnly":true`) || !strings.Contains(string(body), `"paymentPaused":true`) {
			t.Errorf("b1's sign-in at KyIdentity while org B is suspended: %d, want 200 for export only, paused for payment: %s", code, body)
		}
		// Org A stays working across every app.
		people["a1"].browser.must(200, "GET", issuer+"/api/auth/me", nil, nil)
		serves("a1 while org B is suspended", s.answers(t, a1Has))

		// Resume org B through the platform API.
		orgs["B"].revision++
		billing.must(200, "POST", "/orgs/"+orgs["B"].id+"/resume", map[string]any{"revision": orgs["B"].revision})
		resumedAt = time.Now()
		s.savesFromResume(t, b1Has.browsers[notes], orgs["B"].id, bNotes, resumedAt) // first: the window is seconds long
		s.restartServices("kymessages")
		orgB("active")
		resumed := s.answers(t, b1Has)
		t.Logf("b1 after the resume: %v", resumed)
		if _, hasPhone := resumed["post phone"]; !hasPhone {
			delete(resumed, "post browser") // a KyPost from before the pause existed ended it
		}
		paused(t, "b1 after the resume", resumed, "200")
		// Fresh sign-in succeeds across all four apps.
		people["b1"].browser = s.browser()
		people["b1"].browser.signIn(people["b1"].email, people["b1"].password)
		for _, app := range []string{calX, messages, post, notes} {
			if _, r := people["b1"].signInToApp(t, app); !r.signedIn {
				t.Errorf("b1 fresh sign-in at %s after resume failed: %+v", app, r)
			}
		}
		for app := range phoneApps {
			s.phone(t, people["b1"], app)
		}
		notRun(t, "KyCalendar booking page 404 on suspension: booking pages require KyCalendar-KyPost mail pairing")
		notRun(t, "KyPost IMAP/SMTP app passwords on suspension: IMAP and SMTP are off in this run")
	})

	t.Run("S7 org deletion and purge", func(t *testing.T) {
		defer s.delivered(t)
		notRun(t, "KyIdentity stopped longer than a grant, each app still saves up to its last ceiling (owner's 24-hour rule): KyNotes has it since #319; the step isn't written yet")
		// Org B holds real data and live credentials when it is deleted.
		b1n := people["b1"].signedIn(t, notes)
		last := s.notesWriteBy(t, s.afterResume(t, b1n, orgs["B"].id, resumedAt), orgs["B"].id, people["b1"].userID)
		b1Has := s.credentials(t, people["b1"], last)
		held := s.notesHeld(orgs["B"].id, last)
		t.Logf("KyNotes holds of org B before its deletion: %v", held)
		for what, n := range held {
			if n == 0 {
				t.Errorf("KyNotes holds no %s of org B before its deletion, so the purge proves nothing about it", what)
			}
		}
		orgs["B"].revision++
		sched := billing.must(200, "POST", "/orgs/"+orgs["B"].id+"/schedule-deletion", map[string]any{"grace_days": 7, "revision": orgs["B"].revision})
		if sched["status"] != "deletion_scheduled" || sched["delete_after"] == nil {
			t.Fatalf("schedule-deletion org B: %v", sched)
		}
		// A scheduled deletion can still be called off, so no phone erases anything yet.
		s.restartServices("kymessages")
		s.awaitOrg(t, orgs["B"].id, "deletion_scheduled", "suspended")
		s.kept(t, "while org B's deletion is scheduled", b1Has.phones)

		// Documented E2E shortcut (spec S7): advance delete_after into the past on KyIdentity's DB
		// instead of waiting seven real days before calling DELETE /platform/v1/orgs/{id}.
		s.sql("kyidentity", fmt.Sprintf("UPDATE orgs SET delete_after = extract(epoch from now())::bigint - 60 WHERE id = '%s'", orgs["B"].id))
		del := billing.must(200, "DELETE", "/orgs/"+orgs["B"].id, nil)
		if del["status"] != "deleted" {
			t.Fatalf("DELETE org B: %v", del)
		}
		if got := billing.must(200, "GET", "/orgs/"+orgs["B"].id, nil); got["status"] != "deleted" {
			t.Errorf("GET deleted org B tombstone: %v", got)
		}
		if n := s.sql("kyidentity", fmt.Sprintf("SELECT count(*) FROM users WHERE org_id = '%s'", orgs["B"].id)); n != "0" {
			t.Errorf("kyidentity still holds %s users for deleted org B", n)
		}

		// KyMessages polls every five minutes; restart it so SyncTenancy and PurgeDeletedOrgs run.
		// KyCalendar (orgs + org-purge) and KyPost (StartOrgPoller) purge on their 1-minute ticks.
		s.restartServices("kymessages")
		var purge string // the last state seen, for a timeout
		defer func() {
			if t.Failed() {
				t.Logf("purge state: %s", purge)
			}
		}()
		waitUntil(t, 150*time.Second, "KyCalendar X, KyMessages, KyPost and KyNotes purge org B", func() bool {
			calPurged := s.sql("kycal_x", fmt.Sprintf("SELECT status || ':' || (purged_at IS NOT NULL)::text FROM orgs WHERE id = '%s'", orgs["B"].id)) == "deleted:true"
			postPurged := s.sql("kypost", fmt.Sprintf(
				"SELECT o.status || ':' || EXISTS(SELECT 1 FROM kypost_tenancy.org_purges p WHERE p.org_id = o.id AND p.done_at IS NOT NULL)::text FROM kypost_tenancy.orgs o WHERE o.id = '%s'",
				orgs["B"].id)) == "deleted:true"
			msgPurged := s.sql("kymessages", fmt.Sprintf("SELECT status FROM tenants WHERE id = '%s'", orgs["B"].id)) == "deleted" &&
				s.sql("kymessages", fmt.Sprintf("SELECT count(*) FROM users WHERE org_id = '%s'", orgs["B"].id)) == "0"
			notesStatus, notesRows, notesFiles := s.sql("kynotes", fmt.Sprintf("SELECT status FROM orgs WHERE id = '%s'", orgs["B"].id)),
				s.notesOrgRows(orgs["B"].id), s.s3OrgFiles("kynotes", orgs["B"].id)
			purge = fmt.Sprintf("kycal_x %t, kypost %t, kymessages %t, kynotes status %s rows %v objects %d",
				calPurged, postPurged, msgPurged, notesStatus, notesRows, notesFiles)
			// KyNotes keeps erased_subjects (a restore re-erases from it), and org_usage until
			// its late-PUT window has passed (checked below).
			delete(notesRows, "erased_subjects")
			delete(notesRows, "org_usage")
			return calPurged && postPurged && msgPurged && notesStatus == "deleted" && len(notesRows) == 0 && notesFiles == 0
		})
		// KyNotes marks the purge done, deleting org_usage and B's prefix once more, only after a
		// purge run that began 20 minutes (blobstore.LatePutWindow) after it fenced B's writers.
		// Documented shortcut, like delete_after above: move the fence back past that window.
		s.sql("kynotes", fmt.Sprintf("UPDATE server_settings SET value = (value::bigint - 1260)::text WHERE key = 'purge_fence:%s'", orgs["B"].id))
		waitUntil(t, 90*time.Second, "KyNotes marks org B purged", func() bool {
			return s.sql("kynotes", fmt.Sprintf("SELECT purged_at <> '' FROM orgs WHERE id = '%s' AND status = 'deleted'", orgs["B"].id)) == "t"
		})
		// No org_id column names B but erased_subjects, which holds b1's subject only; no
		// object is left under B's prefix; the tombstone stays; B's credentials are refused.
		left := s.notesOrgRows(orgs["B"].id)
		if left["erased_subjects"] != "1" || s.sql("kynotes", fmt.Sprintf("SELECT subject FROM erased_subjects WHERE org_id = '%s'", orgs["B"].id)) != people["b1"].userID {
			t.Errorf("kynotes erased_subjects for org B: want b1's subject only, got %v", left)
		}
		delete(left, "erased_subjects")
		if len(left) != 0 {
			t.Errorf("kynotes rows still naming deleted org B: %v", left)
		}
		if n := s.s3OrgFiles("kynotes", orgs["B"].id); n != 0 {
			t.Errorf("%d KyNotes objects left under deleted org B's prefix", n)
		}
		if r := s.notesReported(orgs["B"].id); r != "" && r != "0" {
			t.Errorf("KyIdentity still holds %s bytes reported by KyNotes for deleted org B, want none or 0", r)
		}
		held = s.notesHeld(orgs["B"].id, last)
		t.Logf("KyNotes holds of org B after the purge: %v", held)
		for what, n := range held {
			if n != 0 {
				t.Errorf("KyNotes still holds org B's %s after the purge: %d", what, n)
			}
		}
		gone := s.answers(t, b1Has)
		t.Logf("b1 after org B's deletion: %v", gone)
		for who, a := range gone {
			if a == "200" {
				t.Errorf("%s still answers after org B's deletion", who)
			}
		}
		s.erased(t, b1Has.phones)
		if !strings.HasPrefix(gone["notes browser"], "401") || !strings.HasPrefix(gone["notes linked device"], "401") || !strings.HasPrefix(gone["notes sealed link"], "404") {
			t.Errorf("deleted org B's KyNotes credentials: want 401 for the session and the device, 404 for the link: %v", gone)
		}
		if a1n, r := people["a1"].signInToApp(t, notes); !r.signedIn {
			t.Errorf("a1 at KyNotes after org B deletion: %+v", r)
		} else {
			a1n.must(200, "GET", notes+"/api/v1/objects/"+aNotes.oid, nil, notesHdr)
		}
		if s.s3OrgFiles("kynotes", orgs["A"].id) == 0 {
			t.Errorf("org A's KyNotes objects went with org B's purge")
		}

		if n := s.sql("kycal_x", fmt.Sprintf("SELECT count(*) FROM users WHERE org_id = '%s'", orgs["B"].id)); n != "0" {
			t.Errorf("kycal_x still holds %s users for deleted org B", n)
		}
		if n := s.sql("kypost", fmt.Sprintf("SELECT count(*) FROM kypost_tenancy.user_orgs WHERE org_id = '%s'", orgs["B"].id)); n != "0" {
			t.Errorf("kypost still holds %s user_orgs for deleted org B", n)
		}
		// KyPost intentionally keeps subject_orgs after purge: opaque IDs stop a purged subject joining another org.
		if n := s.sql("kypost", fmt.Sprintf("SELECT count(*) FROM kypost_tenancy.subject_orgs WHERE org_id = '%s'", orgs["B"].id)); n != "1" {
			t.Errorf("kypost subject_orgs for deleted org B = %s, want 1 (kept as opaque subject tombstone)", n)
		}

		// Orgs A and C stay untouched across every app.
		for _, c := range []struct{ who, app string }{
			{"a1", calX}, {"a1", messages}, {"a1", post},
			{"c1", calY}, {"c1", messages}, {"c1", post},
		} {
			if _, r := people[c.who].signInToApp(t, c.app); !r.signedIn {
				t.Errorf("%s at %s broken after org B deletion: %+v", c.who, c.app, r)
			}
		}
		notRun(t, "KyMessages MarkTenantPurged and S3 attachment prefix deletion: S3/SeaweedFS is not in the run")
		notRun(t, "KyPost address_tombstones for deleted native mailboxes: not checked yet")
		notRun(t, "org B in a database backup taken before its deletion (S6b and S8): the run takes no backup")
	})
}

var suiteApps = []string{"kycalendar", "kymessages", "kypost", "kynotes"}

// appsOn is these apps as an org is created with them.
func appsOn(apps ...string) map[string]any {
	on := map[string]any{}
	for _, a := range apps {
		on[a] = map[string]any{"enabled": true, "quotas": map[string]any{}}
	}
	return on
}

// awaitOrg waits until all four apps hold the org's status; KyMessages has fewer, so chat is its name
// for it there.
func (s *suite) awaitOrg(t *testing.T, id, status, chat string) {
	t.Helper()
	var state map[string]string
	defer func() {
		if t.Failed() {
			t.Logf("org %s in each app: %v", id, state)
		}
	}()
	waitUntil(t, 90*time.Second, "all four apps know the org is "+status, func() bool {
		is := " WHERE id = '" + id + "'"
		state = map[string]string{"kycal_x": s.sql("kycal_x", "SELECT status FROM orgs"+is),
			"kypost":     s.sql("kypost", "SELECT status FROM kypost_tenancy.orgs"+is),
			"kynotes":    s.sql("kynotes", "SELECT status FROM orgs"+is),
			"kymessages": s.sql("kymessages", "SELECT status FROM tenants"+is)}
		return state["kycal_x"] == status && state["kypost"] == status && state["kynotes"] == status && state["kymessages"] == chat
	})
}

// within polls bad until it finds nothing or the time is over, and then reports what is left.
func within(t *testing.T, what string, limit time.Duration, bad func() []string) {
	t.Helper()
	var left []string
	for deadline := time.Now().Add(limit); ; time.Sleep(time.Second) {
		if left = bad(); len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("%s, after %s: %s", what, limit, strings.Join(left, "; "))
			return
		}
	}
}

// restartServices restarts compose services and waits for them to pass healthchecks again.
func (s *suite) restartServices(services ...string) {
	s.t.Helper()
	if out, err := s.compose(append([]string{"restart"}, services...)...); err != nil {
		s.t.Fatalf("restart %v: %v\n%s", services, err, out)
	}
	if out, err := s.compose(append([]string{"up", "-d", "--wait", "--wait-timeout", "120"}, services...)...); err != nil {
		s.t.Fatalf("wait %v: %v\n%s", services, err, out)
	}
}

// waitUntil polls fn until it returns true or timeout elapses.
func waitUntil(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		if fn() {
			return
		}
	}
	if !fn() {
		t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
	}
}

// notRun records a check this run cannot make, so a reader sees it was not proven.
func notRun(t *testing.T, what string) { t.Log("NOT RUN: " + what) }

func str(t *testing.T, m map[string]any, k string) string {
	t.Helper()
	v, _ := m[k].(string)
	if v == "" {
		t.Fatalf("no %q in %v", k, m)
	}
	return v
}

// platformToken mints a platform API token with KyIdentity's own CLI, inside its container.
// The token is never logged.
func (s *suite) platformToken(name, scopes string) string {
	s.t.Helper()
	out, err := s.compose("exec", "-T", "kyidentity", "kyidentity", "platform-token", "create", "--name", name, "--scopes", scopes, "--days", "1")
	if err != nil {
		s.t.Fatalf("platform-token create %s: %v", name, err)
	}
	for _, line := range strings.Split(out, "\n") {
		var tok struct {
			Token string `json:"token"`
		}
		if json.Unmarshal([]byte(line), &tok) == nil && strings.HasPrefix(tok.Token, "kyp_") {
			return tok.Token
		}
	}
	s.t.Fatalf("platform-token create %s: no token printed", name)
	return ""
}

const portalCallback = "https://portal.e2e.test/callback"

// portalToken signs b's person in to the billing portal, as its backend does, and returns the
// access token. It is never logged.
func (s *suite) portalToken(b *browser) string {
	b.t.Helper()
	verifier := random(32)
	sum := sha256.Sum256([]byte(verifier))
	state := random(16)
	res, body := b.send("GET", issuer+"/oauth/authorize?"+url.Values{"client_id": {"portal"}, "redirect_uri": {portalCallback},
		"response_type": {"code"}, "scope": {"openid profile email"}, "state": {state}, "nonce": {random(16)},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}.Encode(), nil, nil)
	at, err := url.Parse(res.Header.Get("Location"))
	if err != nil {
		b.t.Fatalf("portal sign-in: %d, and its Location is no URL: %v", res.StatusCode, err)
	}
	if at.Host != "portal.e2e.test" || at.Query().Get("state") != state || at.Query().Get("code") == "" {
		b.t.Fatalf("portal sign-in: %d, sent to %s%s with error %q: %.300s", res.StatusCode, at.Host, at.Path, at.Query().Get("error"), body)
	}
	code, raw := b.do("POST", issuer+"/oauth/token", []byte(url.Values{"grant_type": {"authorization_code"}, "code": {at.Query().Get("code")},
		"client_id": {"portal"}, "client_secret": {s.portalSecret}, "redirect_uri": {portalCallback}, "code_verifier": {verifier}}.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	var ans struct {
		Token string `json:"access_token"`
	}
	if err := json.Unmarshal(raw, &ans); code != http.StatusOK || err != nil || ans.Token == "" {
		b.t.Fatalf("portal token: %d and no token", code) // the body may hold one: never logged
	}
	return ans.Token
}

// signIn is the result of one OIDC sign-in at an app.
type signIn struct {
	signedIn bool
	idpError string // the error KyIdentity sent back to the app, if any
	status   int    // the app's answer on its callback
	body     string
}

// signInToApp uses the IdP session established during activation and password sign-in.
func (p *person) signInToApp(t *testing.T, app string) (*browser, signIn) {
	b := *p.browser
	b.t = t
	return &b, b.appSignIn(app, p)
}

// signInPaths is where each app starts a browser sign-in.
var signInPaths = map[string]string{
	calX:     "/api/sso/kysignon/login",
	calY:     "/api/sso/kysignon/login",
	messages: "/api/sso/kyidentity/login",
	post:     "/api/auth/oidc/login",
	notes:    "/api/v1/auth/oidc/login",
	drive:    "/api/sso/kysignon/login",
}

func (b *browser) appSignIn(app string, p *person) signIn {
	b.t.Helper()
	start := signInPaths[app]
	next, r := app+start, signIn{}
	for hop := 0; hop < 12; hop++ {
		res, body := b.send("GET", next, nil, nil)
		if res.StatusCode/100 != 3 {
			r.status, r.body = res.StatusCode, string(body)
			break
		}
		loc, err := res.Request.URL.Parse(res.Header.Get("Location"))
		if err != nil {
			b.t.Fatal(err)
		}
		switch {
		case loc.Host == "id.e2e.test" && loc.Path == "/login":
			in := loc.Query().Get("interaction")
			b.must(200, "GET", issuer+"/api/auth/csrf", nil, nil)
			if code, body := b.login(p.email, p.password, in); code != http.StatusOK {
				b.t.Fatalf("sign in %s for an app: %d, want 200: %s", p.name, code, body)
			}
			next = issuer + "/oauth/authorize?interaction=" + url.QueryEscape(in)
			continue
		case loc.Host != "id.e2e.test" && loc.Query().Get("error") != "":
			r.idpError = loc.Query().Get("error")
		case loc.Host != "id.e2e.test" && (loc.Path == "/" || loc.Path == "/read" || loc.Path == "/settings"):
			r.status = res.StatusCode
			hop = 12 // the app's callback sent the browser home
			continue
		}
		next = loc.String()
	}
	mePath := "/api/auth/me"
	if app == notes {
		mePath = "/api/v1/auth/session"
	}
	code, me := b.do("GET", app+mePath, nil, nil)
	r.signedIn = code == 200 && !strings.Contains(string(me), `"authenticated":false`)
	return r
}

// signedIn is a browser p has signed in to app, or the test stops.
func (p *person) signedIn(t *testing.T, app string) *browser {
	t.Helper()
	b, result := p.signInToApp(t, app)
	if !result.signedIn {
		t.Fatalf("%s at %s: %+v", p.name, app, result)
	}
	return b
}

type me struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Email    string `json:"email"`
}

// me reads KyCalendar's /api/auth/me for this browser's user.
func (b *browser) me(app string) me {
	b.t.Helper()
	var ans struct {
		User me `json:"user"`
	}
	if err := json.Unmarshal(b.must(200, "GET", app+"/api/auth/me", nil, nil), &ans); err != nil || ans.User.ID == "" {
		b.t.Fatalf("me at %s: %v", app, err)
	}
	return ans.User
}

// platform calls the platform provisioning API with one token, as billing or the portal does.
type platform struct {
	t     *testing.T
	base  string
	token string
	// holder is the account holder's access token for the billing portal, which member writes need.
	holder string
}

// call sends one platform request; every write carries a fresh Idempotency-Key.
func (p platform) call(method, path string, body any) (int, map[string]any) {
	p.t.Helper()
	var r io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, p.base+"/platform/v1"+path, r)
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")
	if method != "GET" {
		req.Header.Set("Idempotency-Key", random(16))
	}
	if p.holder != "" {
		req.Header.Set("KyIdentity-Holder-Token", p.holder)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatalf("platform %s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	var out map[string]any
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err := json.Unmarshal(raw, &out); err != nil {
		p.t.Fatalf("platform %s %s: %d %s", method, path, res.StatusCode, raw)
	}
	return res.StatusCode, out
}

func (p platform) must(want int, method, path string, body any) map[string]any {
	p.t.Helper()
	code, out := p.call(method, path, body)
	if code != want {
		p.t.Fatalf("platform %s %s: %d, want %d: %v", method, path, code, want, out)
	}
	return out
}

// mailSink reads the mail sink through Mailpit's API.
type mailSink struct {
	t    *testing.T
	base string
}

var activateLink = regexp.MustCompile(`/activate\?token=([A-Za-z0-9_-]+)`)

// activation waits for the activation mail to `to` and returns its token.
func (m mailSink) activation(to string) string {
	m.t.Helper()
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		var list struct {
			Messages []struct {
				ID string `json:"ID"`
			} `json:"messages"`
		}
		m.get("/api/v1/search?query="+url.QueryEscape(fmt.Sprintf("to:%q subject:%q", to, "Activate your account")), &list)
		if len(list.Messages) > 0 {
			var msg struct{ Text string }
			m.get("/api/v1/message/"+list.Messages[0].ID, &msg)
			if tok := activateLink.FindStringSubmatch(msg.Text); tok != nil {
				return tok[1]
			}
			m.t.Fatalf("activation mail to %s has no link", to)
		}
	}
	m.t.Fatalf("no activation mail reached %s", to)
	return ""
}

// count is how many mails reached `to`.
func (m mailSink) count(to string) int {
	m.t.Helper()
	var list struct {
		Total int `json:"messages_count"`
	}
	m.get("/api/v1/search?query="+url.QueryEscape(fmt.Sprintf("to:%q", to)), &list)
	return list.Total
}

func (m mailSink) get(path string, v any) {
	m.t.Helper()
	res, err := http.Get(m.base + path)
	if err != nil {
		m.t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(v) != nil {
		m.t.Fatalf("mail sink GET %s: %d", path, res.StatusCode)
	}
}

// password is a random member password KyIdentity's policy accepts (12+ bytes).
func password() string { return "Pw-" + random(12) }
