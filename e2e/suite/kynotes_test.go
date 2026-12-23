package suite

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

const notes = "https://notes.e2e.test"

// notesHdr is what KyNotes' current web client sends on every content request.
var notesHdr = map[string]string{"X-Kynotes-Key-Scheme": "shared-v2"}

// notesData is what one member made at KyNotes through its API: a keyed notebook with a saved
// page and an attachment (in S3), a sealed link and a linked device.
type notesData struct {
	user, cid, oid         string
	sealed                 string // the share link's token
	deviceID, deviceSecret string
	generation             int64
}

// notesID is a KyNotes identifier: prefix, "_", 26 Crockford base32 characters.
func notesID(prefix string) string {
	const alphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	b := make([]byte, 26)
	rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return prefix + "_" + string(b)
}

// notesWrite makes p's notesData at KyNotes. KyNotes encrypts in the client: the driver has no
// client, so it stores the notebook's key envelope the way KyNotes' own tests do
// (keyForTest), a documented shortcut. Every other write goes through the HTTP API.
func (s *suite) notesWrite(t *testing.T, b *browser, org, subject string) notesData {
	t.Helper()
	var d notesData
	d.user = s.sql("kynotes", fmt.Sprintf("SELECT id FROM users WHERE org_id = '%s' AND sso_subject = '%s'", org, subject))
	if d.user == "" || strings.Contains(d.user, "\n") {
		t.Fatalf("kynotes users of org %s with subject %s: %q", org, subject, d.user)
	}
	var c struct{ ID string }
	json.Unmarshal(b.must(200, "POST", notes+"/api/v1/containers", map[string]string{"kind": "workbook", "metaCiphertext": ""}, notesHdr), &c)
	d.cid = c.ID
	dev := notesID("dev")
	gen := s.sql("kynotes", fmt.Sprintf("WITH k AS (UPDATE containers SET shared_generation = key_generation WHERE id = '%s' RETURNING key_generation) SELECT key_generation FROM k", d.cid))
	g, err := strconv.ParseInt(gen, 10, 64)
	if err != nil {
		t.Fatalf("kynotes notebook %s key generation: %q", d.cid, gen)
	}
	// An account has one identity, shared by all its notebooks.
	if had := s.sql("kynotes", fmt.Sprintf("SELECT id FROM devices WHERE user_id = '%s' AND platform = 'identity'", d.user)); had != "" {
		dev = had
	} else {
		s.sql("kynotes", fmt.Sprintf(`INSERT INTO devices(id,user_id,public_key,fingerprint,secret_hash,platform,created_at) VALUES('%s','%s','%s','e2e-%s','identity:e2e','identity','now')`,
			dev, d.user, base64.StdEncoding.EncodeToString(randomBytes(32)), dev))
	}
	s.sql("kynotes", fmt.Sprintf(`INSERT INTO key_envelopes(id,container_id,device_id,key_generation,alg,envelope,created_at)
  VALUES('%s','%s','%s',%d,'hpke-base-xwing-647a-hkdfsha256-aes256gcm-hybridsig',decode(repeat('01',93),'hex'),'now')`,
		notesID("env"), d.cid, dev, g))
	d.generation = g
	var o struct{ ID string }
	json.Unmarshal(b.must(200, "POST", notes+"/api/v1/containers/"+d.cid+"/objects", map[string]string{"kind": "note"}, notesHdr), &o)
	d.oid = o.ID
	base := s.sql("kynotes", fmt.Sprintf("SELECT current_version FROM objects WHERE id = '%s'", d.oid))
	b.must(200, "PUT", notes+"/api/v1/objects/"+d.oid, []byte("ciphertext-"+random(8)), map[string]string{
		"X-Kynotes-Key-Scheme": "shared-v2", "X-Kynotes-Key-Generation": strconv.FormatInt(g, 10), "X-Kynotes-Base-Version": base})
	data := randomBytes(64)
	sum := sha256.Sum256(data)
	var up struct{ UploadID string }
	json.Unmarshal(b.must(200, "POST", notes+"/api/v1/containers/"+d.cid+"/uploads", map[string]any{
		"declaredBytes": len(data), "expectedDigest": hex.EncodeToString(sum[:]), "kind": "attachment"}, notesHdr), &up)
	b.must(200, "PATCH", notes+"/api/v1/uploads/"+up.UploadID, data, map[string]string{"X-Kynotes-Key-Scheme": "shared-v2", "X-Kynotes-Chunk-Index": "0"})
	b.must(200, "POST", notes+"/api/v1/uploads/"+up.UploadID+"/finalize", map[string]any{"metadataCiphertext": "", "keyGeneration": g}, notesHdr)
	expires := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	var link struct{ Token string }
	json.Unmarshal(b.must(200, "POST", notes+"/api/v1/share-links", map[string]string{
		"ciphertext": base64.RawURLEncoding.EncodeToString(randomBytes(32)), "expiresAt": expires}, notesHdr), &link)
	d.sealed = link.Token
	var pair struct{ Token string }
	json.Unmarshal(b.must(200, "POST", notes+"/api/v1/devices/pairing-token", nil, notesHdr), &pair)
	var reg struct {
		ID     string `json:"deviceId"`
		Secret string `json:"deviceSecret"`
	}
	json.Unmarshal(b.must(200, "POST", notes+"/api/v1/devices/register", map[string]string{"pairingToken": pair.Token,
		"publicKey": base64.StdEncoding.EncodeToString(randomBytes(32)), "platform": "unknown", "labelCiphertext": ""}, nil), &reg)
	d.deviceID, d.deviceSecret = reg.ID, reg.Secret
	if d.oid == "" || d.sealed == "" || d.deviceID == "" || d.deviceSecret == "" {
		t.Fatalf("kynotes credentials for org %s incomplete: page %t, link %t, device %t", org, d.oid != "", d.sealed != "", d.deviceID != "")
	}
	return d
}

// notesAnswer is what each of one notesData's credentials gets, as answer writes it.
type notesAnswer struct{ session, device, sealed string }

func (s *suite) notesAnswers(session *browser, d notesData) notesAnswer {
	return notesAnswer{
		session: answer(session.do("GET", notes+"/api/v1/containers", nil, notesHdr)),
		device:  answer(s.notesDevice(d, "/api/v1/sync/pending")),
		sealed:  answer(s.browser().do("GET", notes+"/api/v1/share-links/"+d.sealed, nil, nil)),
	}
}

// notesDevice sends one GET with only d's device credential, as a linked app does.
func (s *suite) notesDevice(d notesData, path string) (int, []byte) {
	return s.native(s.t, "GET", notes+path, nil, map[string]string{
		"X-Kynotes-Device-Id": d.deviceID, "X-Kynotes-Device-Secret": d.deviceSecret, "X-Kynotes-Key-Scheme": "shared-v2"})
}

// notesHeld counts what KyNotes holds of d by d's own IDs, so a table whose rows lost their org_id
// is seen too, and org's files in S3.
func (s *suite) notesHeld(org string, d notesData) map[string]int {
	s.t.Helper()
	held := map[string]int{"files": s.s3OrgFiles("kynotes", org)}
	for what, from := range map[string]string{
		"account":       "users WHERE id = '" + d.user + "'",
		"notebook":      "containers WHERE id = '" + d.cid + "'",
		"page":          "objects WHERE id = '" + d.oid + "'",
		"attachment":    "attachments WHERE container_id = '" + d.cid + "'",
		"sealed link":   "sealed_share_links WHERE owner_user_id = '" + d.user + "'",
		"linked device": "devices WHERE id = '" + d.deviceID + "'",
		"phone":         "devices WHERE user_id = '" + d.user + "' AND sso_issuer <> ''",
	} {
		n, err := strconv.Atoi(s.sql("kynotes", "SELECT count(*) FROM "+from))
		if err != nil {
			s.t.Fatalf("kynotes %s count: %v", what, err)
		}
		held[what] = n
	}
	return held
}

// notesOrgRows counts, per table, the rows of every org_id column in KyNotes' schema that name org.
func (s *suite) notesOrgRows(org string) map[string]string {
	s.t.Helper()
	left := map[string]string{}
	tables := s.sql("kynotes", "SELECT table_name FROM information_schema.columns WHERE column_name = 'org_id' AND table_schema = current_schema() ORDER BY 1")
	for _, table := range strings.Fields(tables) {
		if n := s.sql("kynotes", fmt.Sprintf(`SELECT count(*) FROM "%s" WHERE org_id = '%s'`, table, org)); n != "0" {
			left[table] = n
		}
	}
	return left
}

// notesReported is the usage KyNotes last reported to KyIdentity for org ("" if none).
func (s *suite) notesReported(org string) string {
	return s.sql("kyidentity", fmt.Sprintf(`SELECT s.used_bytes FROM org_storage s JOIN app_registry r ON r.id = s.app_id
WHERE r.client_id = 'kynotes' AND s.org_id = '%s'`, org))
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}
