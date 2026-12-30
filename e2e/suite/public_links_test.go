package suite

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// awaitPublicLinks waits until app itself tells its member in b that their org may make public links:
// it then holds the first payment that billing reported to KyIdentity.
func awaitPublicLinks(t *testing.T, b *browser, app, org string) {
	t.Helper()
	path, hdr := "/api/v1/share-links/status", notesHdr
	if app == drive {
		path, hdr = "/api/public-links/status", nil
	}
	var last string
	defer func() {
		if t.Failed() {
			t.Logf("%s's last answer about org %s's public links: %s", appName(app), org, last)
		}
	}()
	waitUntil(t, 90*time.Second, appName(app)+" takes over org "+org+"'s first payment and allows its public links", func() bool {
		code, body := b.do("GET", app+path, nil, hdr)
		var status struct{ Allowed bool }
		last = answer(code, body) + " " + string(body)
		return code == http.StatusOK && json.Unmarshal(body, &status) == nil && status.Allowed
	})
}

// letIn is a browser p has signed in to app, once app has heard of p.
func letIn(t *testing.T, p *person, app string) (b *browser) {
	t.Helper()
	waitUntil(t, 90*time.Second, appName(app)+" lets "+p.name+" in", func() bool {
		var r signIn
		b, r = p.signInToApp(t, app)
		return r.signedIn
	})
	return b
}

// noPublicLink expects KyNotes and KyDrive to refuse p, whose org never paid, a public link.
func (s *suite) noPublicLink(t *testing.T, p *person) {
	t.Helper()
	atNotes, atDrive := letIn(t, p, notes), letIn(t, p, drive)
	atDrive.driveConfirm(p)
	const want = "403 public_links_off"
	if got := answer(atNotes.do("POST", notes+"/api/v1/share-links", map[string]string{
		"ciphertext": base64.RawURLEncoding.EncodeToString(randomBytes(32)), "expiresAt": time.Now().UTC().Add(time.Hour).Format(time.RFC3339)}, notesHdr)); got != want {
		t.Errorf("KyNotes, asked for a public link by an org that never paid: %s, want %s", got, want)
	}
	if got := answer(atDrive.do("POST", drive+"/api/public-links", map[string]int{"size": 32}, nil)); got != want {
		t.Errorf("KyDrive, asked for a public link by an org that never paid: %s, want %s", got, want)
	}
}
