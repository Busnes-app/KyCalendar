package suite

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
)

// artifacts holds a screenshot of each visit that failed; the workflow keeps it.
const artifacts = "artifacts"

// visitStep is one thing a person does in a hosted app (images/browser/visit.mjs).
type visitStep struct {
	Do    string `json:"do"` // Calendar: create, see, miss, again, delete; Mail: write, attempt, read, none, draft; Drive: see visit.mjs
	Title string `json:"title"`
	To    string `json:"to,omitempty"`
	Text  string `json:"text,omitempty"`
	// Folder is Mail's folder to look in.
	Folder string `json:"folder,omitempty"`
	Start  string `json:"start,omitempty"`
	End    string `json:"end,omitempty"`
}

// buildBrowser builds Chromium's image.
func (s *suite) buildBrowser(t *testing.T) {
	t.Helper()
	build(t, "kye2e/browser:"+s.pins["kycalendar"].sha, "images/browser")
}

// startCalendarWeb starts the hosted web app of the pinned KyCalendar.
func (s *suite) startCalendarWeb(t *testing.T) {
	t.Helper()
	pin := s.pins["kycalendar"]
	build(t, "kye2e/calendar-web:"+pin.sha, "-f", "images/calendar-web.Dockerfile", "--build-arg", "REPO="+pin.repo, "--build-arg", "SHA="+pin.sha, "images")
	if out, err := s.compose("--profile", "browser", "up", "-d", "--no-deps", "calendar-web"); err != nil {
		t.Fatalf("the hosted Calendar web app did not start: %v\n%s", err, out)
	}
}

// ready is the button that shows that an app is open in Chromium.
var ready = map[string]string{calX: "New event", post: "New email", drive: "Upload files"}

// visit opens app as p in Chromium and does the steps there. p's browser profile, with the
// keys the web apps keep in it, lasts from one visit to the next. It returns what the script printed.
func (s *suite) visit(t *testing.T, p *person, app string, steps ...visitStep) string {
	t.Helper()
	key := s.passkeys[p.email]
	if key == nil {
		t.Fatalf("%s has no passkey yet", p.name)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key.key)
	if err != nil {
		t.Fatal(err)
	}
	key.count += 1000 // past anything used so far; Chromium counts on from here
	in, err := json.Marshal(map[string]any{"origin": app, "ready": ready[app], "issuer": issuer, "username": p.email, "password": p.password, "spki": s.spki, "steps": steps, "profile": p.name,
		"passkey": map[string]any{"id": base64.StdEncoding.EncodeToString(key.id), "key": base64.StdEncoding.EncodeToString(der), "count": key.count}})
	if err != nil {
		t.Fatal(err)
	}
	key.count += 1000
	out, err := filepath.Abs(artifacts)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(out, 0o777); err != nil {
		t.Fatal(err)
	}
	os.Chmod(out, 0o777) // Chromium runs as another user
	said, err := s.composeIn(bytes.NewReader(in), "--profile", "browser", "run", "--rm", "--no-deps", "-T",
		"-v", out+":/out", "browser")
	t.Logf("%s in %s:\n%s", p.name, appName(app), said)
	if err != nil {
		t.Fatalf("%s in %s: %v", p.name, appName(app), err)
	}
	return said
}

// spki is the certificate's public key pin, as Chromium takes it.
func spki(t *testing.T, certPEM string) string {
	t.Helper()
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		t.Fatal("run certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return base64.StdEncoding.EncodeToString(sum[:])
}
