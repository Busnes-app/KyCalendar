package suite

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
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
// witness, its client and directory connection at KyIdentity, and the app for those orgs and for
// their people. It is not one of targets: only S5 needs it, and it brings its own memory
// (profile drive).
func (s *suite) startDrive(t *testing.T, admin *person, billing platform, people map[string]*person, orgs ...*org) {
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
		"E2E_PUBLISHER_PUBLIC="+newKey("publisher"), "E2E_WITNESS_PUBLIC="+newKey("witness"), "E2E_WITNESS_PIN="+s.spki)
	client, system, hmac := lateApp(t, admin, "kydrive", drive+"/api/sso/kysignon/backchannel-logout", drive+"/api/sso/kysignon/sync",
		drive+"/api/sso/kysignon/callback", drive+"/auth/android/callback")
	s.setenv("E2E_KYDRIVE_CLIENT_SECRET="+client, "E2E_KYDRIVE_HMAC="+hmac)
	for _, o := range orgs {
		o.revision++
		billing.must(200, "PATCH", "/orgs/"+o.id, map[string]any{"revision": o.revision, "apps": appsOn(append(suiteApps, "portal", "kydrive")...)})
	}
	if out, err := s.compose("--profile", "drive", "up", "-d", "--wait", "--wait-timeout", "120", "vault-witness", "kydrive"); err != nil {
		t.Fatalf("KyDrive did not start in multi mode: %v\n%s", err, out)
	}
	// Only now: KyIdentity tells KyDrive of each person at once, and waits a minute for an answer that a
	// server not yet up never gives.
	kydrive := s.appAddress(t, admin, "kydrive")
	for _, o := range orgs {
		for _, p := range people {
			if p.org == o.name {
				s.assign(t, admin, "PUT", kydrive, o.id, p.userID)
			}
		}
	}
	staff.admin(admin.password, 200, "POST", issuer+"/api/admin/systems/"+system+"/resync", nil)
	for _, o := range orgs {
		waitUntil(t, 90*time.Second, "KyDrive holds org "+o.name+" as active", func() bool {
			return s.sql("kydrive", "SELECT count(*) FROM drive_orgs WHERE id = '"+o.id+"' AND status = 'active' AND enabled = 1") == "1"
		})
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
		awaitPublicLinks(t, letIn(t, people[strings.ToLower(o.name)+"1"], drive), drive, o.name)
	}
	s.driveUp = true
}

// lateApp registers an app whose client KyIdentity gives refresh tokens from the start (KyDrive and KyVault).
// KyIdentity links such a client to a directory connection only while their settings are the same: the
// tokens are off before the link, and on again after it. People who exist already get the app from
// nobody but an administrator (assign); an org made with it gives it to its people by itself.
func lateApp(t *testing.T, admin *person, id, logout, sync string, redirects ...string) (client, system, hmac string) {
	t.Helper()
	staff := admin.browser
	client = registerClient(staff, admin.password, id, logout, redirects...)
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
		i := slices.IndexFunc(registry.Records, func(r record) bool { return r.ClientID == id })
		if i < 0 || registry.Records[i].Authentication["refreshIdle"] == nil {
			t.Fatalf("KyIdentity's app registry doesn't show %s and its sign-in policy", id)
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
	system, hmac = registerSystem(staff, admin.password, id, sync)
	set("authentication-policy", map[string]any{"policy": hosted})
	return client, system, hmac
}

// secondAdmin invites another staff administrator, as an install should have. KyIdentity takes
// 20 password confirmations of one account at once and then one every 90 seconds, and the suite's
// start spends the first administrator's.
func (s *suite) secondAdmin(t *testing.T, sink mailSink) *person {
	t.Helper()
	return s.staffPerson(t, sink, s.firstStaff(), "admin2", "admin")
}

// firstAdminName is BOOTSTRAP_ADMIN_USER in compose.yml. In the staff organization KyIdentity gives
// administrator rights, an app's too, only to a user name that starts with adm_.
const firstAdminName = "adm_first"

// firstStaff is the staff administrator the install began with.
func (s *suite) firstStaff() *person {
	return &person{name: "staff", email: firstAdminName, password: s.adminPass, browser: s.staff}
}

// staffPerson adds somebody to the staff organization, as the staff administrator by, with KyIdentity's
// own role admin or user, and signs them in.
func (s *suite) staffPerson(t *testing.T, sink mailSink, by *person, name, role string) *person {
	t.Helper()
	p := &person{name: name, email: "adm_" + name + "@people.e2e.test", password: "Aa1!" + random(12), browser: s.browser()}
	staff := *by.browser
	staff.t, staff.org = t, s.staff.staffOrg()["X-Ky-Org"]
	var made struct{ User struct{ ID string } }
	raw := staff.admin(by.password, 200, "POST", issuer+"/api/admin/users", map[string]string{"username": p.email, "email": p.email, "displayName": p.name, "role": role})
	if json.Unmarshal(raw, &made) != nil || made.User.ID == "" {
		t.Fatalf("staff account %s: %s", name, raw)
	}
	p.userID = made.User.ID
	staff.admin(by.password, 200, "POST", issuer+"/api/admin/users/"+p.userID+"/activation-link", map[string]bool{"send": true})
	p.browser.must(200, "GET", issuer+"/api/auth/csrf", nil, nil)
	p.browser.register(sink.activation(p.email), p.password)
	p.browser.signIn(p.email, p.password)
	return p
}

// driveFiles is S5: a1's encrypted file and its public link. It returns the second staff administrator.
func (s *suite) driveFiles(t *testing.T, billing platform, sink mailSink, orgs map[string]*org, people map[string]*person) *person {
	s.buildBrowser(t)
	admin := s.secondAdmin(t, sink)
	s.startDrive(t, admin, billing, people, orgs["A"], orgs["B"])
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
	return admin
}

// drivePhone is a phone linked to somebody's KyDrive: its token works only on requests it signs with
// its own key.
type drivePhone struct {
	token string
	key   *ecdsa.PrivateKey
}

// linkDrive signs p in to KyDrive's Android app, which gives the phone a link that only reads.
func (s *suite) linkDrive(t *testing.T, p *person) *drivePhone {
	t.Helper()
	d := &drivePhone{}
	var err error
	if d.key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		t.Fatal(err)
	}
	pub, err := x509.MarshalPKIXPublicKey(&d.key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	in := s.phoneCode(t, p, drive, "/api/sso/kysignon/native/start")
	in["public_key"], in["name"], in["platform"] = base64.StdEncoding.EncodeToString(pub), "suite phone", "android"
	code, raw := s.native(t, "POST", drive+"/api/sso/kysignon/native/exchange", in, nil)
	if code != http.StatusOK {
		t.Fatalf("%s's phone at KyDrive, exchange: %d %.300s", p.name, code, raw)
	}
	var got struct{ Token string }
	if json.Unmarshal(raw, &got); got.Token == "" {
		t.Fatal("KyDrive gave the phone no token") // the body may hold one: never logged
	}
	d.token = got.Token
	return d
}

// noDriveCode checks that a hosted KyDrive gives p, signed in in b, no code to link a phone with: a
// program linked that way could write, and a hosted server admits none.
func (b *browser) noDriveCode(p *person) {
	b.t.Helper()
	b.driveConfirm(p) // or KyDrive asks for that first
	if got := answer(b.do("POST", drive+"/api/devices/phone-code", map[string]string{}, nil)); got != "403 program_not_supported" {
		b.t.Errorf("%s asks KyDrive for a code to link a phone: %s, want 403 program_not_supported", p.name, got)
	}
}

// driveAnswer is what KyDrive tells d about its account, asked as its app does (KyDrive's devicesig.go).
func (s *suite) driveAnswer(t *testing.T, d *drivePhone) string {
	t.Helper()
	const path = "/api/drive/device"
	none := sha256.Sum256(nil) // neither a signed header nor a body
	empty := hex.EncodeToString(none[:])
	date, nonce := strconv.FormatInt(time.Now().UnixMilli(), 10), base64.RawURLEncoding.EncodeToString(randomBytes(16))
	sum := sha256.Sum256([]byte(strings.Join([]string{"kydrive-request-v1", drive, "GET", path, date, nonce, empty, empty}, "|")))
	sig, err := ecdsa.SignASN1(rand.Reader, d.key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return answer(s.native(t, "GET", drive+path, nil, map[string]string{"Authorization": "Bearer " + d.token, "KyDrive-Date": date,
		"KyDrive-Nonce": nonce, "KyDrive-Content-SHA256": empty, "KyDrive-Signature": base64.StdEncoding.EncodeToString(sig)}))
}
