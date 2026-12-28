package suite

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"testing"
	"time"

	"github.com/bytemare/opaque"
)

// KyIdentity never receives a password (OPAQUE, RFC 9807), so the driver runs the client half
// as KyIdentity's sign-in page does. The password stays in the driver.

// opaqueB64 is how KyIdentity's JSON carries OPAQUE messages.
var opaqueB64 = base64.RawURLEncoding

// ksf is the key stretching KyIdentity asks its sign-in page for (Argon2id). The driver uses it too:
// Chromium signs the same people in (S3), and another setting would be another password.
type ksf struct{ MemoryKiB, Time, Threads uint64 }

func (k ksf) options() *opaque.ClientOptions {
	return &opaque.ClientOptions{KSFParameters: []uint64{k.Time, k.MemoryKiB, k.Threads}, KSFSalt: make([]byte, 16), KSFLength: 64}
}

// authPost posts to KyIdentity, waiting while it answers 429: its limits per address and account
// refill every few seconds, a spent one on an account's confirmations every 90, and this one driver
// is every person in the run.
func (b *browser) authPost(path string, body any) (int, []byte) {
	b.t.Helper()
	code, out := b.do("POST", issuer+path, body, nil)
	for attempt := 0; code == http.StatusTooManyRequests && attempt < 20; attempt++ {
		time.Sleep(5 * time.Second)
		code, out = b.do("POST", issuer+path, body, nil)
	}
	return code, out
}

// register sets the password of the account an activation token names.
func (b *browser) register(token, password string) {
	b.t.Helper()
	client, err := opaque.DefaultConfiguration().Client()
	if err != nil {
		b.t.Fatal(err)
	}
	request, err := client.RegistrationInit([]byte(password))
	if err != nil {
		b.t.Fatal(err)
	}
	authority := map[string]string{"kind": "activation", "token": token}
	code, raw := b.authPost("/api/auth/opaque/register/start", map[string]any{
		"authority": authority, "registrationRequest": opaqueB64.EncodeToString(request.Serialize())})
	var start struct {
		Response string `json:"registrationResponse"`
		Context  string `json:"registrationContext"`
		KSF      ksf    `json:"ksf"`
	}
	if err := json.Unmarshal(raw, &start); code != http.StatusOK || err != nil {
		b.t.Fatalf("register/start: %d, want 200: %s", code, raw)
	}
	response, err := client.Deserialize.RegistrationResponse(unb64(b.t, start.Response))
	if err != nil {
		b.t.Fatalf("register/start answer: %v", err)
	}
	record, _, err := client.RegistrationFinalize(response, nil, nil, start.KSF.options())
	if err != nil {
		b.t.Fatalf("OPAQUE registration: %v", err)
	}
	if code, raw := b.authPost("/api/auth/opaque/register/finish", map[string]any{"authority": authority,
		"registrationRecord": opaqueB64.EncodeToString(record.Serialize()), "registrationContext": start.Context}); code != http.StatusOK {
		b.t.Fatalf("register/finish: %d, want 200: %s", code, raw)
	}
}

// prove runs the client half of one password proof: startPath with KE1 and fields. It returns
// the handle and KE3 for the finish, or the refusal of the start. A password that doesn't open
// the envelope still gives a KE3, which can't verify, as a page that finishes anyway would send.
func (b *browser) prove(password, startPath string, fields map[string]string) (handle, ke3 string, code int, refusal []byte) {
	b.t.Helper()
	client, err := opaque.DefaultConfiguration().Client()
	if err != nil {
		b.t.Fatal(err)
	}
	ke1, err := client.GenerateKE1([]byte(password))
	if err != nil {
		b.t.Fatal(err)
	}
	body := map[string]string{"ke1": opaqueB64.EncodeToString(ke1.Serialize())}
	for k, v := range fields {
		body[k] = v
	}
	code, raw := b.authPost(startPath, body)
	if code != http.StatusOK {
		return "", "", code, raw
	}
	var start struct {
		Handle string `json:"handle"`
		KE2    string `json:"ke2"`
		KSF    ksf    `json:"ksf"`
	}
	if err := json.Unmarshal(raw, &start); err != nil {
		b.t.Fatalf("%s answer: %v", startPath, err)
	}
	ke2, err := client.Deserialize.KE2(unb64(b.t, start.KE2))
	if err != nil {
		b.t.Fatalf("%s KE2: %v", startPath, err)
	}
	proof := make([]byte, 64)
	if m, _, _, err := client.GenerateKE3(ke2, nil, nil, start.KSF.options()); err == nil {
		proof = m.Serialize()
	}
	return start.Handle, opaqueB64.EncodeToString(proof), code, nil
}

// login is one sign-in at KyIdentity, with the passkey once the account has one, for an authorization interaction unless it is "".
// It returns the final answer, or the start's refusal.
func (b *browser) login(username, password, interaction string) (int, []byte) {
	b.t.Helper()
	b.user = username
	handle, ke3, code, refusal := b.prove(password, "/api/auth/opaque/login/start", map[string]string{"username": username})
	if refusal != nil {
		return code, refusal
	}
	return b.secondFactor(b.authPost("/api/auth/opaque/login/finish", map[string]string{"handle": handle, "ke3": ke3, "interaction": interaction}))
}

func unb64(t *testing.T, s string) []byte {
	t.Helper()
	raw, err := opaqueB64.DecodeString(s)
	if err != nil {
		t.Fatalf("OPAQUE message: %v", err)
	}
	return raw
}

var bootstrapLink = regexp.MustCompile(`/activate\?token=(\S+)`)

// firstAdmin creates KyIdentity's bootstrap administrator with its own CLI, sets the password
// through the one-time link that prints, and signs in. It returns the password.
func (s *suite) firstAdmin(b *browser) string {
	s.t.Helper()
	out, err := s.compose("exec", "-T", "kyidentity", "kyidentity", "bootstrap-admin", "-username", firstAdminName)
	link := bootstrapLink.FindStringSubmatch(out)
	if err != nil {
		s.t.Fatalf("bootstrap-admin: %v\n%s", err, out)
	}
	if link == nil {
		s.t.Fatal("bootstrap-admin printed no activation link")
	}
	pass := "Aa1!" + random(12)
	b.must(200, "GET", issuer+"/api/auth/csrf", nil, nil)
	b.register(link[1], pass)
	b.signIn(firstAdminName, pass)
	return pass
}
