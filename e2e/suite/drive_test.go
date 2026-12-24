package suite

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const drive = "https://drive.e2e.test"

// startDrive adds KyDrive to the running suite, for the orgs given: its image, its keys and its
// witness, its client and directory connection at KyIdentity, and the app for those orgs. It is
// not one of targets: only S5 needs it, and it brings its own memory (profile drive).
func (s *suite) startDrive(t *testing.T, admin *person, billing platform, orgs ...*org) {
	t.Helper()
	staff, pin := admin.browser, s.pins["kydrive"]
	image, witness := "kye2e/kydrive:"+pin.sha, "kye2e/vault-witness:"+pin.sha
	build(t, image, "-f", "images/kydrive.Dockerfile", "--build-arg", "REPO="+pin.repo, "--build-arg", "SHA="+pin.sha, "images")
	build(t, witness, "--target", "vault-witness", pin.repo+"#"+pin.sha)
	keys := s.t.TempDir() // the keys and the witness's records; they outlive S5, as the containers do
	for _, dir := range []string{"state", "marker"} {
		if err := os.Mkdir(filepath.Join(keys, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(keys, "identity"), []byte(random(32)), 0o600); err != nil {
		t.Fatal(err)
	}
	uid := strconv.Itoa(os.Getuid())
	newKey := func(name string) (public string) { // made by the witness program itself, which prints the public half
		out, err := exec.Command("docker", "run", "--rm", "--network", "none", "-u", uid+":"+uid, "-v", keys+":/keys", witness, "-generate-key", "-key-file", "/keys/"+name).Output()
		if err != nil {
			t.Fatalf("%s key: %v", name, err)
		}
		return strings.TrimSpace(string(out))
	}
	s.bucket("kydrive")
	s.setenv("E2E_DRIVE_KEYS="+keys, "E2E_UID="+uid,
		"E2E_PUBLISHER_PUBLIC="+newKey("publisher"), "E2E_WITNESS_PUBLIC="+newKey("witness"), "E2E_WITNESS_PIN="+s.spki,
		"E2E_KYDRIVE_CLIENT_SECRET="+registerClient(staff, admin.password, "kydrive", drive+"/api/sso/kysignon/backchannel-logout", drive+"/api/sso/kysignon/callback"))
	// KyIdentity gives this client refresh tokens from the start, and links it to a directory
	// connection only while their settings are the same: off before the link, on again after it.
	type record struct {
		ID, ClientID   string
		Revision       int
		Authentication map[string]any
	}
	app := func() record {
		var registry struct{ Records []record }
		if err := json.Unmarshal(staff.must(200, "GET", issuer+"/api/admin/app-registry", nil, staff.staffOrg()), &registry); err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(registry.Records, func(r record) bool { return r.ClientID == "kydrive" })
		if i < 0 || registry.Records[i].Authentication["refreshIdle"] == nil {
			t.Fatal("KyIdentity's app registry doesn't show kydrive and its sign-in policy")
		}
		return registry.Records[i]
	}
	set := func(what string, body map[string]any) {
		r := app()
		body["revision"] = r.Revision
		staff.admin(admin.password, 200, "PUT", issuer+"/api/admin/app-registry/"+r.ID+"/"+what, body)
	}
	hosted := app().Authentication
	off := maps.Clone(hosted)
	off["refreshIdle"], off["refreshLifetime"] = 0, 0
	set("authentication-policy", map[string]any{"policy": off})
	system, secret := registerSystem(staff, admin.password, "kydrive", drive+"/api/sso/kysignon/sync")
	s.setenv("E2E_KYDRIVE_HMAC=" + secret)
	set("authentication-policy", map[string]any{"policy": hosted})
	// The orgs' people exist already, and KyIdentity gives an app added later to nobody by itself.
	set("access-policy", map[string]any{"mode": "all_active_users", "enabled": true})
	for _, o := range orgs {
		o.revision++
		billing.must(200, "PATCH", "/orgs/"+o.id, map[string]any{"revision": o.revision, "apps": appsOn(append(suiteApps, "portal", "kydrive")...)})
	}
	if out, err := s.compose("--profile", "drive", "up", "-d", "--wait", "--wait-timeout", "120", "vault-witness", "kydrive"); err != nil {
		t.Fatalf("KyDrive did not start in multi mode: %v\n%s", err, out)
	}
	staff.must(200, "POST", issuer+"/api/admin/systems/"+system+"/resync", nil, nil)
	for _, o := range orgs {
		waitUntil(t, 90*time.Second, "KyDrive holds org "+o.name+" as active", func() bool {
			return s.sql("kydrive", "SELECT count(*) FROM drive_orgs WHERE id = '"+o.id+"' AND status = 'active' AND enabled = 1") == "1"
		})
		// A shortcut: KyDrive allows public links from a week after an org's first payment.
		s.sql("kydrive", fmt.Sprintf("UPDATE drive_orgs SET first_payment_completed_at = %d WHERE id = '%s'", time.Now().Add(-8*24*time.Hour).Unix(), o.id))
		// KyDrive refuses every write until its storage pool has reported the org and applied
		// KyIdentity's answer (pool.go, "No grant refuses growth"). S5 follows straight on, so wait
		// for the grant first, or the first upload races the cold pool and gets a bare 413.
		// TEMPORARY: remove this wait once KyDrive answers "no grant yet" with 503 Retry-After (the
		// builder has it); then S5 must pass without it, the app waiting the first upload out itself.
		since := time.Now()
		waitUntil(t, 90*time.Second, "KyDrive has a storage grant for "+o.name, func() bool {
			return s.sql("kydrive", "SELECT grant_ceiling IS NOT NULL AND grant_expires > EXTRACT(EPOCH FROM now())::bigint FROM drive_orgs WHERE id = '"+o.id+"'") == "t"
		})
		t.Logf("KyDrive's first storage grant for %s arrived %s after startup", o.name, time.Since(since).Round(time.Second))
	}
	notRun(t, "an org's first payment reaching KyDrive: the driver writes its date")
	s.driveUp = true
}

// secondAdmin invites another staff administrator, as an install should have. KyIdentity takes
// 20 password confirmations of one account at once and then one every 90 seconds, and the suite's
// start spends the first administrator's.
func (s *suite) secondAdmin(t *testing.T, sink mailSink) *person {
	t.Helper()
	p := &person{name: "admin2", email: "admin2@people.e2e.test", password: "Aa1!" + random(12), browser: s.browser()}
	first := *s.staff
	first.t, first.org = t, s.staff.staffOrg()["X-Ky-Org"]
	var made struct{ User struct{ ID string } }
	raw := first.admin(s.adminPass, 200, "POST", issuer+"/api/admin/users", map[string]string{"username": p.email, "email": p.email, "displayName": p.name, "role": "admin"})
	if json.Unmarshal(raw, &made) != nil || made.User.ID == "" {
		t.Fatalf("second administrator: %s", raw)
	}
	first.admin(s.adminPass, 200, "POST", issuer+"/api/admin/users/"+made.User.ID+"/activation-link", map[string]bool{"send": true})
	p.browser.must(200, "GET", issuer+"/api/auth/csrf", nil, nil)
	p.browser.register(sink.activation(p.email), p.password)
	p.browser.signIn(p.email, p.password)
	return p
}

// driveFiles is S5: a1's encrypted file and its public link.
func (s *suite) driveFiles(t *testing.T, billing platform, sink mailSink, orgs map[string]*org, people map[string]*person) {
	s.buildBrowser(t)
	admin := s.secondAdmin(t, sink)
	s.startDrive(t, admin, billing, orgs["A"], orgs["B"])
	a1, a2, b1 := people["a1"], people["a2"], people["b1"]
	title, text := "S5 "+random(8)+".txt", "words "+random(8)
	s.visit(t, a1, drive, visitStep{Do: "upload", Title: title, Text: text}, visitStep{Do: "fetch", Title: title, Text: text},
		visitStep{Do: "share", Title: title}, visitStep{Do: "linked", Title: title, Text: text},
		visitStep{Do: "unshare", Title: title}, visitStep{Do: "unlinked", Title: title})
	s.visit(t, a2, drive, visitStep{Do: "without", Title: title})
	s.visit(t, b1, drive, visitStep{Do: "without", Title: title})

	notRun(t, "a folder shared through a KyIdentity group")

	// Neither names nor contents are readable in the database or in the stored objects.
	dump, err := s.compose("exec", "-T", "postgres", "pg_dump", "-U", "postgres", "--data-only", "kydrive")
	if err != nil || !strings.Contains(dump, orgs["A"].id) {
		t.Fatalf("no usable dump of kydrive: %v", err)
	}
	if n := s.s3Files("kydrive", ""); n == 0 {
		t.Error("KyDrive stored no object for the uploaded file")
	}
	for i, secret := range []string{title, text} {
		for _, form := range []string{secret, hex.EncodeToString([]byte(secret)), strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(secret)), "=")} {
			if strings.Contains(dump, form) {
				t.Errorf("the file's name or content (%d) is readable in KyDrive's database", i)
				break
			}
		}
		if out, _ := s.compose("exec", "-T", "s3", "grep", "-rlF", secret, "/data"); strings.Contains(out, "/data") {
			t.Errorf("the file's name or content (%d) is readable in KyDrive's objects: %s", i, out)
		}
	}
}
