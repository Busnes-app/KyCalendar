package suite

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestNewcomer rehearses images/browser/newcomer.mjs, the run NEWCOMER.md describes, on a throwaway
// install: two brand-new people, from the set-up link and the invitation to a fresh browser.
// Its own test, so that run.sh's scenarios and the rehearsal don't share an install.
func TestNewcomer(t *testing.T) {
	if os.Getenv("E2E_NEWCOMER") == "" {
		t.Skip("set E2E_NEWCOMER=1 to rehearse the newcomer run")
	}
	s := start(t)
	sink := mailSink{t, "http://" + hostPort(t, s.compose, "mail", "8025")}
	s.staff.admin(s.adminPass, 200, "PUT", issuer+"/api/admin/suite-settings/email-domains", map[string]any{"domains": []string{suiteMail}})
	base := "http://" + hostPort(t, s.compose, "kyidentity", "5868")
	billing := platform{t: t, base: base, token: s.platformToken("e2e-billing", "orgs:read,orgs:write,orgs:delete")}
	portal := platform{t: t, base: base, token: s.platformToken("e2e-portal", "members:read,members:write")}
	s.buildBrowser(t)
	s.startCalendarWeb(t)
	admin := s.secondAdmin(t, sink)
	s.startDrive(t, admin, billing) // for no org yet: the new one is made with it

	s.newcomers(t, billing, portal)
	// While the file E2E_HOLD names exists the install stays up, and each E2E_HOLD.go starts two more
	// people with the script as it is then: a build and a start take far longer than a run.
	for file := os.Getenv("E2E_HOLD"); file != ""; time.Sleep(2 * time.Second) {
		if _, err := os.Stat(file); err != nil {
			break
		}
		if os.Remove(file+".go") == nil {
			t.Run("again", func(t *testing.T) { s.newcomers(t, billing, portal) })
		}
	}
}

// newcomers makes a new organization as billing does, and takes its two people through the script.
func (s *suite) newcomers(t *testing.T, billing, portal platform) {
	billing.t, portal.t = t, t
	// What billing does when somebody finishes its trial page.
	first, second := "try-"+random(3), "try-"+random(3)
	mailbox := first + "@" + suiteMail
	grant := random(32)
	sum := sha256.Sum256([]byte(grant))
	made := billing.must(201, "POST", "/orgs/onboarding", map[string]any{"name": "Try", "home_region": "e2e-1", "plan": "e2e", "max_seats": 6,
		"storage_bytes": 10 << 30, "storage_per_seat_bytes": 0, "holder_email": mailbox, "holder_name": "Try first", "holder_mailbox_address": mailbox,
		"apps": appsOn(append(suiteApps, "portal", "kydrive")...), "billing_ref": "e2e-try-" + random(4), "revision": 1,
		"onboarding_grant_hash": hex.EncodeToString(sum[:]), "onboarding_deadline": time.Now().Add(25 * time.Minute).Unix()})
	orgID := str(t, made, "id")
	s.appsKnow(t, orgID, 1)

	out, err := filepath.Abs(filepath.Join(artifacts, first))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(out, 0o777); err != nil {
		t.Fatal(err)
	}
	os.Chmod(out, 0o777) // Chromium runs as another user
	s.setenv("E2E_BROWSER_MEMORY=2g")
	set := []string{"NEWCOMER_ID=" + issuer, "NEWCOMER_SPKI=" + s.spki, "NEWCOMER_MAIL_DOMAIN=" + suiteMail, "NEWCOMER_MAILPIT=http://mail:8025", "NEWCOMER_VAULT=no",
		"NEWCOMER_FIRST_LOCAL=" + first, "NEWCOMER_SECOND_LOCAL=" + second, "NEWCOMER_START=" + issuer + "/onboarding#grant=" + grant}
	run := func(parts string) {
		t.Helper()
		// The script is mounted over the image's copy, so that it can be changed while an install is held.
		script, _ := filepath.Abs("images/browser/newcomer.mjs")
		args := []string{"--profile", "browser", "run", "--rm", "--no-deps", "-T", "-v", out + ":/out", "-v", script + ":/suite/newcomer.mjs:ro", "--entrypoint", "node"}
		for _, v := range append(set, "NEWCOMER_PARTS="+parts) {
			args = append(args, "-e", v)
		}
		said, err := s.composeFor(30*time.Minute, nil, append(args, "browser", "/suite/newcomer.mjs")...)
		t.Logf("newcomer, %s:\n%s", parts, said)
		if code, ok := err.(*exec.ExitError); ok && code.ExitCode() == 2 {
			return // nothing failed; what was not run is in the report
		} else if err != nil {
			t.Errorf("newcomer, %s: %v", parts, err)
		}
	}
	s.compose("--profile", "browser", "run", "--rm", "--no-deps", "-T", "--entrypoint", "rm", "browser", "-f", "/profile/newcomer.json") // a failed run leaves its people
	run("first")
	portal.holder = s.portalToken(s.newcomer(t, "first", mailbox))
	portal.must(201, "POST", "/orgs/"+orgID+"/members", map[string]any{"email": second + "@people.e2e.test", "name": "Try second", "mailbox_address": second + "@" + suiteMail})
	s.appsKnow(t, orgID, 2)
	run("second")
	run("together")
	run("again")
	notRun(t, "the trial page, the members page and Vault: no billing service and no Vault in this install")
	notRun(t, "the wait for a proof of work: KyIdentity asks for none here")
}

// appsKnow has each app hear of the org and of its people now, not at its next poll.
func (s *suite) appsKnow(t *testing.T, org string, people int) {
	t.Helper()
	s.restartServices("kymessages", "kypost", "kynotes")
	waitUntil(t, 60*time.Second, "KyPost and KyNotes hold the new org", func() bool {
		return s.sql("kypost", "SELECT count(*) FROM kypost_tenancy.orgs WHERE id = '"+org+"' AND status = 'active'") == "1" &&
			s.sql("kynotes", "SELECT count(*) FROM orgs WHERE id = '"+org+"' AND status = 'active' AND enabled = 1") == "1"
	})
	for _, system := range s.systems {
		s.staff.admin(s.adminPass, 200, "POST", issuer+"/api/admin/systems/"+system+"/resync", nil)
	}
	waitUntil(t, 60*time.Second, "KyPost has the new org's people", func() bool {
		return s.sql("kypost", "SELECT count(*) >= "+strconv.Itoa(people)+" FROM kypost_tenancy.user_orgs WHERE org_id = '"+org+"'") == "t"
	})
	waitUntil(t, 120*time.Second, "KyDrive and KyNotes have storage for the new org", func() bool {
		return s.sql("kydrive", "SELECT count(*) FROM drive_orgs WHERE id = '"+org+"' AND enabled = 1 AND grant_ceiling IS NOT NULL AND grant_expires > EXTRACT(EPOCH FROM now())::bigint") == "1" &&
			s.sql("kynotes", "SELECT count(*) FROM org_pool WHERE org_id = '"+org+"' AND granted_at > 0") == "1"
	})
}

// newcomer is a browser of the driver's own, signed in as somebody the script made: billing's members
// page has no server here, and an invitation needs its holder.
func (s *suite) newcomer(t *testing.T, key, email string) *browser {
	t.Helper()
	raw, err := s.compose("--profile", "browser", "run", "--rm", "--no-deps", "-T", "--entrypoint", "cat", "browser", "/profile/newcomer.json")
	var state struct {
		People map[string]struct {
			Password string
			Count    uint32
			Passkeys []struct{ CredentialID, PrivateKey string }
		}
	}
	if i := strings.Index(raw, "{"); err != nil || i < 0 || json.Unmarshal([]byte(raw[i:]), &state) != nil || len(state.People[key].Passkeys) == 0 {
		t.Fatalf("the %s person has no passkey: %v", key, err) // the text holds secrets: never logged
	}
	p := state.People[key]
	id, err1 := base64.StdEncoding.DecodeString(p.Passkeys[0].CredentialID)
	der, err2 := base64.StdEncoding.DecodeString(p.Passkeys[0].PrivateKey)
	if err1 != nil || err2 != nil {
		t.Fatal("the passkey can't be read")
	}
	private, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		t.Fatal("the passkey can't be read")
	}
	s.passkeys[email] = &passkey{id: id, key: private.(*ecdsa.PrivateKey), count: p.Count + 5000}
	b := s.browser()
	b.signIn(email, p.Password)
	return b
}
