// Package suite drives the cross-app multi-tenant end-to-end run
// (docs/superpowers/specs/2026-11-24-multi-tenant-e2e-design.md). Run it with ./run.sh.
package suite

import (
	"bufio"
	"cmp"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"debug/buildinfo"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const (
	composeFile = "compose/compose.yml"
	memBudget   = 5 << 30 // every container together (E3)
	// The staff org every app names (KyIdentity has no staff org yet: its tenancy build step 5).
	staffOrgID = "6f1c2e2e-0000-4000-8000-000000000001"
)

type app struct{ repo, sha string }

// enable_test.go opts in when the harness is built with kye2e.
var suiteEnabled bool

// target is one app in the smoke run: how its kye2e image is built and what each build says.
type target struct {
	name     string   // apps.lock name; images/<name>.Dockerfile
	bin      string   // the binary inside both images
	services []string // compose services that must start in multi mode
	ready    string   // GET on 127.0.0.1 inside each service (or https:// through front) whose body names readiness
	release  string   // the compose service running the release image
	refusal  string   // what the release build says to a complete multi configuration
	issuer   string   // the issuer variable, and what the kye2e build says to a non-.test one (empty if checked at runtime)
	refuseIs string
	// releaseArgs are build arguments for the app's own Dockerfile; fromRelease builds the
	// kye2e image on a digest-pinned context from the local release image.
	releaseArgs []string
	fromRelease bool
}

var targets = []target{
	{"kycalendar", "/app/kycalendar", []string{"kycalendar-x1", "kycalendar-x2", "kycalendar-y"}, "http://127.0.0.1:8080/readyz",
		"kycalendar-release", "every requirement is met, but multi-tenant startup stays refused",
		"KY_KYSIGNON_ISSUER", "serves only an https issuer under .test", nil, false},
	{"kyidentity", "/usr/local/bin/kyidentity", []string{"kyidentity"}, "http://127.0.0.1:5867/readyz",
		"kyidentity-release", "KYIDENTITY_TENANCY=multi is not available in this release",
		"KYIDENTITY_ISSUER_URL", "KYIDENTITY_ISSUER_URL must be a host under .test", nil, false},
	{"kymessages", "/app/kymessages", []string{"kymessages"}, "",
		"kymessages-release", "KY_TENANCY_MODE=multi: multi-tenant mode is unavailable in this release",
		"KY_KYIDENTITY_ISSUER", "this test build accepts only an https issuer under .test", nil, false},
	// KyPost reads its OIDC issuer from kypost_volumes.documents (sso.json) at runtime, so its
	// non-.test issuer refusal is exercised against the running server in TestSmoke.
	{"kypost", "/usr/local/bin/kypost-server", []string{"kypost"}, "https://post.e2e.test/readyz",
		"kypost-release", "KYPOST_TENANCY=multi is not available in this release",
		"", "", []string{"--build-arg", "INSTALL_OLLAMA=false"}, true},
	{"kynotes", "/kynotes-server", []string{"kynotes"}, "https://notes.e2e.test/readyz",
		"kynotes-release", "KYNOTES_TENANCY: multi is not available in this release",
		"KYNOTES_SSO_ISSUER", "this end-to-end test build serves only an https issuer under .test", nil, false},
}

// The first check: each pinned kye2e image starts in multi mode against the .test issuer, the
// release image at the same commit refuses, and the test image refuses any other issuer.
func TestSmoke(t *testing.T) {
	s := start(t)
	probe := s.browser()
	for _, a := range targets {
		for _, svc := range a.services {
			if a.ready == "" {
				continue // healthy is all it reports (compose up --wait)
			}
			if strings.HasPrefix(a.ready, "https://") {
				if code, out := probe.do("GET", a.ready, nil, nil); code != http.StatusOK || !strings.Contains(string(out), `"ready"`) {
					t.Errorf("%s not ready via %s: %d %s", svc, a.ready, code, out)
				}
				continue
			}
			if out, err := s.compose("exec", "-T", svc, "wget", "-q", "-O", "-", a.ready); err != nil || !strings.Contains(out, `"ready"`) {
				t.Errorf("%s not ready: %v %s", svc, err, out)
			}
		}
		refuses(t, s.compose, a.refusal, "run", "--rm", "--no-deps", a.release)
		if a.issuer != "" {
			refuses(t, s.compose, a.refuseIs, "run", "--rm", "--no-deps", "-e", a.issuer+"=https://id.example", a.services[0])
		}
	}
	// KyPost's kye2e build treats any issuer outside https://*.test in sso.json as unconfigured.
	s.setKyPostSSO("https://id.example")
	if code, body := probe.do("GET", "https://post.e2e.test/api/auth/sso-config", nil, nil); code != http.StatusOK || !strings.Contains(string(body), `"enabled":false`) {
		t.Errorf("kypost non-.test issuer sso-config: want 200 enabled:false, got %d %s", code, body)
	}
	if code, body := probe.do("GET", "https://post.e2e.test/api/auth/oidc/login", nil, nil); code != http.StatusServiceUnavailable {
		t.Errorf("kypost non-.test issuer oidc/login: want 503, got %d %s", code, body)
	}
	s.setKyPostSSO(issuer)
	if code, body := probe.do("GET", "https://post.e2e.test/api/auth/sso-config", nil, nil); code != http.StatusOK || !strings.Contains(string(body), `"enabled":true`) {
		t.Errorf("kypost .test issuer sso-config: want 200 enabled:true, got %d %s", code, body)
	}
}

// suite is one running install: every pinned kye2e image in multi mode, KyIdentity's bootstrap
// administrator signed in, and each app's OIDC client registered.
type suite struct {
	t              *testing.T
	pins           map[string]app
	compose        func(...string) (string, error)
	composeIn      func(stdin io.Reader, args ...string) (string, error)
	composeFor     func(limit time.Duration, stdin io.Reader, args ...string) (string, error)
	setenv         func(vars ...string) // for the compose calls that follow
	spki           string               // the run certificate's key pin, for Chromium
	web            *http.Transport      // reaches every *.e2e.test name through front, trusting the run's CA
	adminPass      string
	driveUp        bool            // S5 started KyDrive
	held           map[string]bool // messages that `delivered` has reported
	staff          *browser
	kypostSecret   string
	portalSecret   string
	kypostSystemID string
	systems        []string            // every app's directory connection at KyIdentity
	passkeys       map[string]*passkey // by KyIdentity sign-in name
}

// start builds the pinned images and brings the install up. The stack is removed when t ends.
func start(t *testing.T) *suite {
	t.Helper()
	if !suiteEnabled {
		t.Skip("run e2e/suite/run.sh to start the suite")
	}
	s := &suite{t: t, pins: lock(t), passkeys: map[string]*passkey{}, held: map[string]bool{}}
	ca, cert, key := tlsFiles(t)
	env := append(os.Environ(), "E2E_CA="+ca, "E2E_TLS_CERT="+cert, "E2E_TLS_KEY="+key,
		"E2E_PROJECT="+fmt.Sprintf("kye2e-%d-%s", os.Getpid(), strings.ToLower(t.Name())), "E2E_STAFF_ORG_ID="+staffOrgID,
		"E2E_SESSION_SECRET="+random(32), "E2E_ENCRYPTION_KEY="+random(32), "E2E_ADMIN_PASSWORD="+"Aa1!"+random(12),
		"E2E_POSTGRES_PASSWORD="+random(16), "E2E_S3_SECRET="+random(16), "E2E_KYIDENTITY_SECRET_KEY="+random(32),
		"E2E_KYIDENTITY_RSA="+rsaKey(t), "E2E_KYIDENTITY_VAPID="+vapidKey(t),
		`E2E_KYIDENTITY_SMTP={"host":"smtp.e2e.test","port":1025,"security":"starttls","from":"id@e2e.test"}`, "E2E_KYMESSAGES_SEAL="+random(32),
		"E2E_MEETING_PAIR="+random(32), "E2E_KYPOST_KEYS="+kypostKeys(t), "E2E_KYPOST_VAPID="+ecKey(t),
		"E2E_KYNOTES_PAIRING_SECRET="+random(32), "E2E_KYNOTES_SALT_KEY="+random(32), "E2E_KYNOTES_HMAC_SECRET="+random(32),
		"E2E_KYNOTES_VAPID="+base64.StdEncoding.EncodeToString(rawP256(t)))
	for _, a := range targets {
		pin, ok := s.pins[a.name]
		if !ok {
			t.Fatalf("apps.lock pins no %s", a.name)
		}
		up := strings.ToUpper(a.name)
		env = append(env, up+"_IMAGE=kye2e/"+a.name+":"+pin.sha, up+"_RELEASE_IMAGE=kye2e-release/"+a.name+":"+pin.sha)
	}
	cal := s.pins["kycalendar"]
	env = append(env, "CALENDAR_WEB_IMAGE=kye2e/calendar-web:"+cal.sha, "BROWSER_IMAGE=kye2e/browser:"+cal.sha,
		"KYDRIVE_IMAGE=kye2e/kydrive:"+s.pins["kydrive"].sha, "VAULT_WITNESS_IMAGE=kye2e/vault-witness:"+s.pins["kydrive"].sha)
	s.spki = spki(t, cert)
	s.setenv = func(vars ...string) { env = append(env, vars...) }
	s.compose = func(args ...string) (string, error) { return s.composeIn(nil, args...) }
	s.composeIn = func(stdin io.Reader, args ...string) (string, error) {
		// A one-off container that serves instead of refusing never exits on its own.
		return s.composeFor(4*time.Minute, stdin, args...)
	}
	// Compose files from outside this repository add the billing service and the Vault (profiles billing and vault).
	var more []string
	for _, name := range []string{"E2E_BILLING_COMPOSE", "E2E_VAULT_COMPOSE"} {
		if file := os.Getenv(name); file != "" {
			more = append(more, "-f", file)
		}
	}
	s.composeFor = func(limit time.Duration, stdin io.Reader, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		cmd := exec.CommandContext(ctx, "docker", append(append([]string{"compose", "-f", composeFile}, more...), append([]string{"--profile", "release"}, args...)...)...)
		cmd.Env, cmd.Stdin = env, stdin
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	checkMemory(t, s.compose)
	for _, a := range targets {
		pin := s.pins[a.name]
		img, rel := "kye2e/"+a.name+":"+pin.sha, "kye2e-release/"+a.name+":"+pin.sha
		build(t, rel, append(a.releaseArgs, pin.repo+"#"+pin.sha)...) // the app's own Dockerfile: its release build
		args := []string{"-f", "images/" + a.name + ".Dockerfile", "--build-arg", "REPO=" + pin.repo, "--build-arg", "SHA=" + pin.sha}
		if a.fromRelease {
			args = append(args, releaseContext(t, a, pin)...)
		}
		build(t, img, append(args, "images")...)
		if !hasTag(t, img, a.bin) || hasTag(t, rel, a.bin) {
			t.Fatalf("build tags: %s must carry kye2e, %s must not", img, rel)
		}
	}
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := s.compose("--profile", "browser", "--profile", "drive", "--profile", "billing", "--profile", "vault", "logs", "--no-color")
			t.Log(out)
		}
		// The memory figures the spec's budget records.
		if ids, err := s.compose("ps", "-q"); err == nil && strings.TrimSpace(ids) != "" {
			args := append([]string{"stats", "--no-stream", "--format", "{{.Name}} {{.MemUsage}}"}, strings.Fields(ids)...)
			out, _ := exec.Command("docker", args...).CombinedOutput()
			t.Logf("memory:\n%s", out)
		}
		if out, err := s.compose("--profile", "browser", "--profile", "drive", "--profile", "billing", "--profile", "vault", "down", "-v", "--remove-orphans"); err != nil {
			t.Errorf("compose down: %v\n%s", err, out)
		}
	})

	// KyMessages will not serve before its first sync with KyIdentity, which needs a client.
	if out, err := s.compose("up", "-d", "--wait", "--wait-timeout", "180", "kyidentity", "front", "mail", "s3"); err != nil {
		t.Fatalf("kye2e KyIdentity did not start in multi mode: %v\n%s", err, out)
	}
	for _, name := range []string{"kycalendar", "kynotes", "kypost"} {
		s.bucket(name)
	}
	s.web = frontTransport(t, ca, hostPort(t, s.compose, "front", "443"))
	s.staff = s.browser()
	s.adminPass = s.firstAdmin(s.staff)
	// The apps start with the staff organization KyIdentity made, as a hosted cell configures them.
	env = append(env, "E2E_STAFF_ORG_ID="+s.staff.staffOrg()["X-Ky-Org"])
	s.kypostSecret = registerClient(s.staff, s.adminPass, "kypost", "https://post.e2e.test/api/auth/oidc/backchannel-logout",
		"https://post.e2e.test/api/auth/oidc/callback", "https://post.e2e.test/auth/android/callback")
	kypostSysID, kypostPairing := registerSystem(s.staff, s.adminPass, "kypost", "https://post.e2e.test/api/sync/webhook")
	s.kypostSystemID, s.systems = kypostSysID, []string{kypostSysID}
	env = append(env,
		"E2E_KYMESSAGES_CLIENT_SECRET="+registerClient(s.staff, s.adminPass, "kymessages", "https://messages.e2e.test/api/sso/kyidentity/logout",
			"https://messages.e2e.test/api/sso/kyidentity/callback", "https://messages.e2e.test/auth/android/callback"),
		"E2E_KYCALENDAR_CLIENT_SECRET="+registerClient(s.staff, s.adminPass, "kycalendar", "https://cal-x.e2e.test/api/sso/kysignon/backchannel-logout",
			"https://cal-x.e2e.test/auth/android/callback", "https://cal-x.e2e.test/api/sso/kysignon/callback", "https://cal-y.e2e.test/api/sso/kysignon/callback"),
		"E2E_KYPOST_PAIRING_SECRET="+kypostPairing,
		"E2E_KYNOTES_CLIENT_SECRET="+registerClient(s.staff, s.adminPass, "kynotes", "https://notes.e2e.test/api/v1/auth/oidc/backchannel-logout",
			"https://notes.e2e.test/api/v1/auth/oidc/callback", "https://notes.e2e.test/auth/android/callback"))
	// Every app hears from KyIdentity's directory about its people, as in a hosted cell. KyCalendar's
	// connector names cell X; what it is told about org C it refuses.
	for name, hook := range map[string]string{"KYCALENDAR_HMAC": "kycalendar https://cal-x.e2e.test/api/sso/kysignon/sync",
		"KYMESSAGES_HMAC": "kymessages https://messages.e2e.test/api/sso/kyidentity/sync", "KYNOTES_HMAC_SECRET": "kynotes https://notes.e2e.test/api/v1/sync/events"} {
		app, callback, _ := strings.Cut(hook, " ")
		system, secret := registerSystem(s.staff, s.adminPass, app, callback)
		s.systems = append(s.systems, system)
		env = append(env, "E2E_"+name+"="+secret)
	}
	// The billing portal has no server here (but see startBilling): the driver signs a holder in to it as
	// its backend would.
	s.portalSecret = registerClient(s.staff, s.adminPass, "portal", "", portalCallback, billingOrigin+"/billing/oidc")
	// One client, two deployments: KyIdentity sends each org's members to its cell's origin.
	s.staff.admin(s.adminPass, 200, "PUT", issuer+"/api/admin/clients/kycalendar/regions",
		map[string]any{"regions": map[string]string{"e2e-1": "https://cal-x.e2e.test", "e2e-2": "https://cal-y.e2e.test"}})
	var services []string
	for _, a := range targets {
		services = append(services, a.services...)
	}
	if out, err := s.compose(append([]string{"up", "-d", "--wait", "--wait-timeout", "180"}, services...)...); err != nil {
		t.Fatalf("a kye2e image did not start in multi mode: %v\n%s", err, out)
	}
	s.setKyPostSSO(issuer)
	s.claimMailDomain(t, func(proof string) { env = append(env, "E2E_MAIL_PROOF="+proof) })
	return s
}

// bucket creates a versioned S3 bucket, retrying while SeaweedFS starts.
func (s *suite) bucket(name string) {
	s.t.Helper()
	var out string
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		s.compose("exec", "-T", "s3", "sh", "-c", "echo 's3.bucket.create -name "+name+"' | weed shell")
		if out, _ = s.compose("exec", "-T", "s3", "sh", "-c", "echo 's3.bucket.versioning -name "+name+" -enable' | weed shell"); strings.Contains(out, "set to Enabled") {
			return
		}
	}
	s.t.Fatalf("S3 bucket %s: %s", name, out)
}

// s3Files counts the objects under prefix in bucket, from inside the S3 container.
func (s *suite) s3Files(bucket, prefix string) int {
	s.t.Helper()
	out, err := s.compose("exec", "-T", "s3", "sh", "-c", "echo 'fs.tree /buckets/"+bucket+"/"+prefix+"' | weed shell")
	m := treeFiles.FindStringSubmatch(out)
	if err != nil || m == nil {
		s.t.Fatalf("list s3 %s/%s: %v\n%s", bucket, prefix, err, out)
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

var treeFiles = regexp.MustCompile(`(?m)^\d+ directories, (\d+) files$`)

// s3OrgFiles counts objects in bucket whose key holds orgs/<org>/ after any prefix:
// KyNotes-server #213 moves keys from orgs/<org>/ to cells/<cell>/orgs/<org>/.
func (s *suite) s3OrgFiles(bucket, org string) int {
	s.t.Helper()
	out, err := s.compose("exec", "-T", "s3", "sh", "-c", "echo 'fs.tree /buckets/"+bucket+"/' | weed shell")
	if err != nil || !treeFiles.MatchString(out) {
		s.t.Fatalf("list s3 %s: %v\n%s", bucket, err, out)
	}
	n := 0
	for _, prefix := range orgPrefixes(out, org) {
		n += s.s3Files(bucket, prefix)
	}
	return n
}

// orgPrefixes returns the bucket-relative prefix of every .../orgs/<org>/ directory in an
// fs.tree listing of the bucket root. fs.tree prints top-level entries bare (not the root
// itself), then 4 runes of indent per level, "├──" or "└──" and the name
// (testdata/fs-tree-seaweedfs-4.52.txt).
func orgPrefixes(tree, org string) []string {
	var prefixes, path []string
	for _, line := range strings.Split(tree, "\n") {
		depth, name := 0, line
		if i := strings.Index(line, "──"); i > 0 {
			depth, name = utf8.RuneCountInString(line[:i])/4+1, line[i+len("──"):]
		} else if line == "" || treeFiles.MatchString(line) {
			continue
		}
		path = append(path[:min(depth, len(path))], name)
		if depth > 0 && name == org && path[depth-1] == "orgs" {
			prefixes = append(prefixes, strings.Join(path, "/")+"/")
		}
	}
	return prefixes
}

// sql runs one statement against Postgres database db and returns its unaligned output.
func (s *suite) sql(db, query string) string {
	s.t.Helper()
	out, err := s.compose("exec", "-T", "postgres", "psql", "-v", "ON_ERROR_STOP=1", "-At", "-U", "postgres", "-d", db, "-c", query)
	if err != nil {
		s.t.Fatalf("sql(%s): %v\n%s", db, err, out)
	}
	return strings.TrimSpace(out)
}

// setKyPostSSO writes KyPost's table-mode SSO settings document in kypost_volumes.documents.
func (s *suite) setKyPostSSO(issuerURL string) {
	s.t.Helper()
	raw, err := json.Marshal(map[string]any{
		"enabled": true, "issuerUrl": issuerURL, "clientId": "kypost",
		"clientSecret": s.kypostSecret, "autoProvision": false, "kySignOn": true,
	})
	if err != nil {
		s.t.Fatal(err)
	}
	q := `INSERT INTO kypost_volumes.documents (root, path, owner, body, updated_at)
VALUES ('config', 'sso.json', NULL, convert_to($kye2e$` + string(raw) + `$kye2e$, 'UTF8'), extract(epoch from now())::bigint)
ON CONFLICT (root, path) DO UPDATE
SET body = EXCLUDED.body, revision = kypost_volumes.documents.revision + 1, updated_at = EXCLUDED.updated_at;`
	s.sql("kypost", q)
}

// registerSystem registers a suite_webhook paired system in KyIdentity and returns its ID and HMAC secret.
func registerSystem(b *browser, adminPass, name, callbackURL string) (string, string) {
	b.t.Helper()
	const path = "/api/admin/systems"
	code, raw := b.do("POST", issuer+path, map[string]any{
		"name": name, "systemType": "suite_webhook", "callbackUrl": callbackURL,
	}, b.stepUp(adminPass, "POST", path))
	var ans struct {
		System struct {
			ID string `json:"id"`
		} `json:"system"`
		Token string `json:"bearerToken"`
	}
	if err := json.Unmarshal(raw, &ans); code != http.StatusOK || err != nil || ans.System.ID == "" || ans.Token == "" {
		b.t.Fatalf("paired system %s: %d and no id/token", name, code) // the body holds the secret: never logged
	}
	var registry struct {
		Records []struct {
			ID, ClientID, SystemID string
			Revision               int
		}
	}
	if err := json.Unmarshal(b.must(200, "GET", issuer+"/api/admin/app-registry", nil, b.staffOrg()), &registry); err != nil {
		b.t.Fatal(err)
	}
	var sysRec, clientRec struct {
		id  string
		rev int
	}
	for _, record := range registry.Records {
		if record.SystemID == ans.System.ID {
			sysRec.id, sysRec.rev = record.ID, record.Revision
		}
		if record.ClientID == name {
			clientRec.id, clientRec.rev = record.ID, record.Revision
		}
	}
	if sysRec.id == "" {
		b.t.Fatalf("paired system %s (%s): missing app registry record", name, ans.System.ID)
	}
	if clientRec.id != "" {
		// Merge the paired system into the OIDC client's app record so enabling the app on an org
		// drives both OIDC login and directory webhook provisioning.
		b.admin(adminPass, 200, "POST", issuer+"/api/admin/app-registry/"+clientRec.id+"/link",
			map[string]any{"sourceId": sysRec.id, "targetRevision": clientRec.rev, "sourceRevision": sysRec.rev})
	}
	return ans.System.ID, ans.Token
}

// hostPort is the loopback address compose published for a service's port.
func hostPort(t *testing.T, compose func(...string) (string, error), svc, port string) string {
	t.Helper()
	out, err := compose("port", svc, port)
	if err != nil {
		t.Fatalf("compose port %s %s: %v\n%s", svc, port, err, out)
	}
	lines := strings.Fields(out)
	return lines[len(lines)-1]
}

// registerClient registers a confidential OIDC client and returns its secret, shown once.
// logout is its back-channel logout address, "" for none.
func registerClient(b *browser, adminPass, id, logout string, redirects ...string) string {
	b.t.Helper()
	const path = "/api/admin/clients"
	// The dashboard's card opens the app's own first page, as the hosted cell sets it (ky-kubernetes
	// cell/apps/idp.py). Without it the card starts the sign-in itself, past the app's pages for a refusal.
	launch, err := url.Parse(redirects[0])
	if err != nil {
		b.t.Fatal(err)
	}
	code, raw := b.do("POST", issuer+path, map[string]any{"clientId": id, "clientName": id, "clientType": "confidential", "launchUrl": launch.Scheme + "://" + launch.Host,
		"redirectUris": redirects, "backchannelLogoutUri": logout}, b.stepUp(adminPass, "POST", path))
	var ans struct {
		Secret string `json:"clientSecret"`
	}
	if err := json.Unmarshal(raw, &ans); code != 200 || err != nil || ans.Secret == "" {
		b.t.Fatalf("client %s: %d and no secret", id, code) // the body holds the secret: never logged
	}
	return ans.Secret
}

// tlsFiles makes the run's CA and one certificate for the .test names front and the mail sink serve.
func tlsFiles(t *testing.T) (ca, cert, key string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "kye2e run CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "id.e2e.test"},
		DNSNames: []string{"id.e2e.test", "cal-x.e2e.test", "cal-y.e2e.test", "messages.e2e.test", "post.e2e.test", "notes.e2e.test", "drive.e2e.test", "vault.e2e.test", "billing.e2e.test", "witness.e2e.test", "s3.e2e.test", "smtp.e2e.test", "postgres", "kypost"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, caTmpl, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	enc := func(typ string, b []byte) string { return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b})) }
	return enc("CERTIFICATE", caDER), enc("CERTIFICATE", leafDER), enc("PRIVATE KEY", keyDER)
}

// lock reads apps.lock: <app> <repository> <full SHA> per line.
func lock(t *testing.T) map[string]app {
	t.Helper()
	f, err := os.Open("apps.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	apps := map[string]app{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 || len(fields[2]) != 40 || strings.Trim(fields[2], "0123456789abcdef") != "" || !strings.HasPrefix(fields[1], "https://github.com/Busnes-app/") {
			t.Fatalf("apps.lock: %q is not <app> https://github.com/Busnes-app/<repo>.git <full SHA>", line)
		}
		apps[fields[0]] = app{fields[1], fields[2]}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return apps
}

// releaseContext exports the cached release image as an OCI layout for docker-container builders,
// which cannot read the daemon's images. Both references use the exported image digest.
func releaseContext(t *testing.T, a target, pin app) []string {
	t.Helper()
	dir := t.TempDir()
	oci, metadata := filepath.Join(dir, "release"), filepath.Join(dir, "metadata.json")
	build(t, "", append(a.releaseArgs, "--output", "type=oci,tar=false,dest="+oci, "--metadata-file", metadata, pin.repo+"#"+pin.sha)...)
	var export struct {
		Digest string `json:"containerimage.digest"`
	}
	raw, err := os.ReadFile(metadata)
	if err != nil {
		t.Fatalf("read %s release build metadata: %v", a.name, err)
	}
	if err := json.Unmarshal(raw, &export); err != nil {
		t.Fatalf("decode %s release build metadata: %v", a.name, err)
	}
	sha, ok := strings.CutPrefix(export.Digest, "sha256:")
	if !ok || len(sha) != 64 {
		t.Fatalf("%s release build metadata has no SHA-256 image digest", a.name)
	}
	return []string{"--build-arg", "RELEASE_SHA256=" + sha,
		"--build-context", "release@" + export.Digest + "=oci-layout://" + oci + "@" + export.Digest}
}

// build makes a local image; E2E_BUILDER names a buildx builder (on Major, one with a memory cap).
// An empty tag builds to the --output in args instead of loading an image.
func build(t *testing.T, tag string, args ...string) {
	t.Helper()
	cmd := []string{"buildx", "build"}
	if tag != "" {
		cmd = append(cmd, "--load", "-t", tag)
	}
	if b := os.Getenv("E2E_BUILDER"); b != "" {
		cmd = append(cmd, "--builder", b)
	}
	since := time.Now()
	if out, err := exec.Command("docker", append(cmd, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", tag, err, out)
	}
	t.Logf("built %s in %s", cmp.Or(tag, "a release export"), time.Since(since).Round(time.Second))
}

// hasTag reports whether the image's binary bin was built with -tags kye2e.
func hasTag(t *testing.T, image, bin string) bool {
	t.Helper()
	id, err := exec.Command("docker", "create", image).Output()
	if err != nil {
		t.Fatalf("docker create %s: %v", image, err)
	}
	defer exec.Command("docker", "rm", strings.TrimSpace(string(id))).Run()
	local := filepath.Join(t.TempDir(), "bin")
	if out, err := exec.Command("docker", "cp", strings.TrimSpace(string(id))+":"+bin, local).CombinedOutput(); err != nil {
		t.Fatalf("docker cp %s: %v %s", image, err, out)
	}
	info, err := buildinfo.ReadFile(local)
	if err != nil {
		t.Fatalf("%s: %v", image, err)
	}
	for _, s := range info.Settings {
		if s.Key == "-tags" && strings.Contains(","+s.Value+",", ",kye2e,") {
			return true
		}
	}
	return false
}

// checkMemory refuses a service without a memory limit (swap included) or a total over memBudget.
func checkMemory(t *testing.T, compose func(...string) (string, error)) {
	t.Helper()
	out, err := compose("config", "--format", "json")
	if err != nil {
		t.Fatalf("compose config: %v\n%s", err, out)
	}
	var cfg struct {
		Services map[string]struct {
			Mem  json.RawMessage `json:"mem_limit"`
			Swap json.RawMessage `json:"memswap_limit"`
		} `json:"services"`
	}
	if i := strings.Index(out, "{"); i > 0 {
		out = out[i:] // past any warning compose printed first
	}
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatal(err)
	}
	var total int64
	for name, s := range cfg.Services {
		mem, _ := strconv.ParseInt(strings.Trim(string(s.Mem), `"`), 10, 64)
		swap, _ := strconv.ParseInt(strings.Trim(string(s.Swap), `"`), 10, 64)
		if mem <= 0 || swap != mem {
			t.Errorf("service %s: mem_limit %s and memswap_limit %s must be set and equal", name, s.Mem, s.Swap)
		}
		total += mem
	}
	if total > memBudget {
		t.Errorf("containers total %d bytes, over the %d budget", total, int64(memBudget))
	}
	if t.Failed() {
		t.FailNow() // before anything starts
	}
}

// refuses runs a one-off container that must exit non-zero saying want.
func refuses(t *testing.T, compose func(...string) (string, error), want string, args ...string) string {
	t.Helper()
	out, err := compose(args...)
	if err == nil || !strings.Contains(out, want) {
		t.Errorf("%v: want a refusal saying %q, got %v\n%s", args, want, err, out)
	}
	return out
}

func random(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// rsaKey is KyIdentity's signing key, PKCS#1 PEM.
func rsaKey(t *testing.T) string {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
}

// vapidKey is KyIdentity's Web Push key: the raw P-256 scalar, base64url without padding.
func vapidKey(t *testing.T) string { return base64.RawURLEncoding.EncodeToString(rawP256(t)) }

// rawP256 is a raw P-256 private scalar (Web Push keys; KyNotes takes it standard base64).
func rawP256(t *testing.T) []byte {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k.Bytes()
}

// kypostKeys are the keys KyPost's table mode requires provisioned, "<file> <base64>" per
// line: 32 random bytes each, as an operator makes them.
func kypostKeys(t *testing.T) string {
	var b strings.Builder
	for _, name := range []string{"totp-secret", "pow", "imap-config", "pgp-private-key", "pickup-store", "pairing",
		"relay-identity", "documents", "scheduled-send", "imap-import", "native-relay", "address-tombstone"} {
		k := make([]byte, 32)
		rand.Read(k)
		fmt.Fprintf(&b, "%s.key %s\n", name, base64.StdEncoding.EncodeToString(k))
	}
	return b.String()
}

// ecKey is a P-256 private key, SEC 1 PEM (KyPost's Web Push key).
func ecKey(t *testing.T) string {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
}
