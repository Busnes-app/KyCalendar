package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/store"
)

const keyringCopyPath = "/api/e2ee/v1/accounts/me/keyring"

type servedSlots struct {
	Slots []map[string]any `json:"slots"`
}

func (w *exportWorld) keyringCopy(u *store.User) (wrapped []byte) {
	w.t.Helper()
	slots, err := w.s.store.E2EE().ListAccountKeySlots(w.t.Context(), store.OrgOf(u), u.ID)
	if err != nil || len(slots) != 1 {
		w.t.Fatalf("slots: %d %v", len(slots), err)
	}
	return slots[0].Wrapped
}

func copyBody(replaces, wrapped []byte) string {
	sum := sha256.Sum256(replaces)
	body, _ := json.Marshal(map[string][]byte{"replaces": sum[:], "wrapped": wrapped})
	return string(body)
}

// anotherCopy is as long as was and has the form of an envelope, which is all the server can tell of one.
func anotherCopy(t *testing.T, was []byte) []byte {
	return append([]byte{1, 0, 0, 0, 1}, random(t, len(was)-5)...)
}

func (w *exportWorld) storeAgain(landing *httptest.ResponseRecorder, u *store.User, payload []byte, body string) *httptest.ResponseRecorder {
	w.t.Helper()
	return w.as(landing, "PUT", keyringCopyPath, body, HeaderDeviceProof, w.proof(u, payload, w.binding(landing), "PUT", keyringCopyPath, body, ""))
}

// rowsButProofs leaves out the device proofs, which every signed request spends.
func (w *exportWorld) rowsButProofs() string {
	return regexp.MustCompile(`(kypost_replay|proofs)=\d+`).ReplaceAllString(w.rows(), "")
}

func wantCode(t *testing.T, got *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if got.Code != status || code != "" && !strings.Contains(got.Body.String(), `"code":"`+code+`"`) {
		t.Fatalf("%d %s, want %d %s", got.Code, got.Body, status, code)
	}
}

// Only the copy changes: the slot's public key, its records, the account's keys and the entries stay, and the
// account's seeds still open them. That a copy holds those seeds is the page's part (web/src/storeKeyAgain.test.ts):
// here it is only something of an envelope's form. Of two browsers that made one from the same copy, one wins.
func TestKeyringCopyIsReplacedOnce(t *testing.T) {
	w := newExportWorld(t)
	first, handoff := w.signIn("alice", false)
	payload, u := w.enroll(first, handoff)
	second, _ := w.signIn("alice", false)
	was, before := w.keyringCopy(u), w.rowsButProofs()
	var slots servedSlots
	w.read(first, "/api/e2ee/v1/accounts/me/slots", &slots)

	one, other := anotherCopy(t, was), anotherCopy(t, was)
	got := w.storeAgain(first, u, payload, copyBody(was, one))
	wantCode(t, got, 204, "")
	if got.Header().Get("Cache-Control") != "no-store" {
		t.Error("the answer may be cached")
	}
	for name, body := range map[string]string{"another browser": copyBody(was, other), "the same again": copyBody(was, one)} {
		t.Run(name, func(t *testing.T) { wantCode(t, w.storeAgain(second, u, payload, body), 409, "keyring_changed") })
	}
	if now := w.keyringCopy(u); !bytes.Equal(now, one) {
		t.Fatal("the copy isn't the first one stored")
	}
	if now := w.rowsButProofs(); now != before {
		t.Fatalf("rows changed:\n%s\n%s", before, now)
	}
	var after servedSlots
	w.read(second, "/api/e2ee/v1/accounts/me/slots", &after)
	delete(slots.Slots[0], "wrapped")
	delete(after.Slots[0], "wrapped")
	a, _ := json.Marshal(slots)
	b, _ := json.Marshal(after)
	if !bytes.Equal(a, b) {
		t.Fatalf("more than the copy changed:\n%s\n%s", a, b)
	}
	w.open(second, u, payload)

	records, _, err := w.s.store.Audit().ListOrgAuditRecords(t.Context(), store.OrgOf(u), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	noted := 0
	for _, r := range records {
		if r.Action == "e2ee.keyring_stored_again" && r.UserID == u.ID {
			noted++
		}
	}
	if noted != 1 {
		t.Errorf("noted %d times", noted)
	}
}

func TestKeyringCopyNeedsTheKeyAndARecentSignIn(t *testing.T) {
	w := newExportWorld(t)
	landing, handoff := w.signIn("alice", false)
	payload, u := w.enroll(landing, handoff)
	was := w.keyringCopy(u)
	body := copyBody(was, anotherCopy(t, was))
	session := func(set string, args ...any) {
		t.Helper()
		if _, err := rawSQL(t, w.s).Exec(`UPDATE sessions SET `+set+` WHERE user_id = '`+u.ID+`'`, args...); err != nil {
			t.Fatal(err)
		}
	}

	wantCode(t, w.as(landing, "PUT", keyringCopyPath, body), 403, "verified_device_required")
	// Somebody else's key, a proof for another copy, and one made in another session.
	other := append([]byte{payload[0]}, append(random(t, 128), payload[129:]...)...)
	if got := w.storeAgain(landing, u, other, body); got.Code != 401 && got.Code != 403 {
		t.Errorf("another key: %d %s", got.Code, got.Body)
	}
	signed := w.proof(u, payload, w.binding(landing), "PUT", keyringCopyPath, body, "")
	if got := w.as(landing, "PUT", keyringCopyPath, copyBody(was, anotherCopy(t, was)), HeaderDeviceProof, signed); got.Code != 401 && got.Code != 403 {
		t.Errorf("another copy: %d %s", got.Code, got.Body)
	}
	later, _ := w.signIn("alice", false)
	if got := w.as(later, "PUT", keyringCopyPath, body, HeaderDeviceProof, signed); got.Code != 401 && got.Code != 403 {
		t.Errorf("another session: %d %s", got.Code, got.Body)
	}

	session("created_at = $1", time.Now().Add(-stepUpWindow-time.Minute).UTC())
	wantCode(t, w.storeAgain(landing, u, payload, body), 403, "reauth_required")
	session("created_at = $1, unproven = TRUE", time.Now().UTC())
	wantCode(t, w.storeAgain(landing, u, payload, body), 403, "reauth_required")
	session("unproven = FALSE")

	for name, bad := range map[string]string{
		"shorter": copyBody(was, was[:len(was)-1]), "longer": copyBody(was, append(anotherCopy(t, was), 0)), "the same": copyBody(was, was),
		"no envelope": copyBody(was, append([]byte{2}, was[1:]...)), "key version 0": copyBody(was, append([]byte{1, 0, 0, 0, 0}, was[5:]...)),
		"nothing": `{}`, "short digest": `{"replaces":"AAAA","wrapped":"AAAA"}`, "more fields": strings.TrimSuffix(body, "}") + `,"slot_id":"x"}`, "two values": body + body,
	} {
		t.Run(name, func(t *testing.T) { wantCode(t, w.storeAgain(landing, u, payload, bad), 400, "") })
	}
	if !bytes.Equal(w.keyringCopy(u), was) {
		t.Fatal("a refused request changed the copy")
	}
	wantCode(t, w.storeAgain(landing, u, payload, body), 204, "")
}

// The store asks again what the request was let in with, since all of it can have changed: the organisation, the
// person, their role, the session and the device. Somebody else's copy never changes, whatever their slot is called.
func TestKeyringCopyIsCheckedAgainWhenItIsStored(t *testing.T) {
	w := newExportWorld(t)
	landing, handoff := w.signIn("alice", false)
	_, alice := w.enroll(landing, handoff)
	w.home = "org-b"
	w.signIn("bob", false)
	bob, err := w.s.store.Users().GetUserBySSO(t.Context(), "kysignon", "bob")
	if err != nil || store.OrgOf(bob) == store.OrgOf(alice) {
		t.Fatal("bob isn't in another organisation", err)
	}
	db := rawSQL(t, w.s)
	exec := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO key_slots (user_id, slot_id, kind, wrapped, params, created_at, public_key, account_wrap, account_key_version, account_wrap_record)
SELECT '` + bob.ID + `', slot_id, kind, wrapped, params, created_at, public_key, account_wrap, account_key_version, account_wrap_record FROM key_slots WHERE user_id = '` + alice.ID + `'`)
	was := w.keyringCopy(alice)
	var session string
	if err := db.QueryRow(`SELECT token_hash FROM sessions WHERE user_id = '` + alice.ID + `'`).Scan(&session); err != nil {
		t.Fatal(err)
	}
	ask := store.KeyringCopy{UserID: alice.ID, SessionID: session, SignerDevice: clientcore.WebDeviceID, SignedInSince: time.Now().Add(-stepUpWindow),
		Replaces: sha256.Sum256(was), Wrapped: anotherCopy(t, was)}
	refused := func(name string, org store.OrgID, c store.KeyringCopy, want error) {
		t.Helper()
		if err := w.s.store.E2EE().ReplaceKeyringCopy(t.Context(), org, c); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", name, err, want)
		}
	}
	bobs := ask
	bobs.UserID = bob.ID
	refused("bob's copy in alice's session", "org-b", bobs, store.ErrSignInAgain)
	refused("bob's copy, alice's organisation", "org-a", bobs, store.ErrSignInAgain)
	refused("alice's copy, bob's organisation", "org-b", ask, store.ErrSignInAgain)
	old := ask
	old.SignedInSince = time.Now().Add(time.Minute)
	refused("an older sign-in", "org-a", old, store.ErrSignInAgain)

	const users, sessions = `UPDATE users SET `, `UPDATE sessions SET `
	of := ` = '` + alice.ID + `'`
	for _, c := range []struct {
		name, change, back string
		want               error
	}{
		{"export only", sessions + `export_only = TRUE WHERE user_id` + of, sessions + `export_only = FALSE WHERE user_id` + of, store.ErrSignInAgain},
		{"unproven", sessions + `unproven = TRUE WHERE user_id` + of, sessions + `unproven = FALSE WHERE user_id` + of, store.ErrSignInAgain},
		{"an administrator now", users + `role = 'admin' WHERE id` + of, users + `role = 'user' WHERE id` + of, store.ErrSignInAgain},
		{"disabled", users + `status = 'disabled' WHERE id` + of, users + `status = 'active' WHERE id` + of, store.ErrSignInAgain},
		{"suspended", `UPDATE orgs SET status = 'suspended' WHERE id = 'org-a'`, `UPDATE orgs SET status = 'active' WHERE id = 'org-a'`, store.ErrNotFound},
		{"a removed browser", `INSERT INTO revoked_devices (user_id, device_id, revoked_at) VALUES ('` + alice.ID + `', '` + clientcore.WebDeviceID + `', CURRENT_TIMESTAMP)`,
			`DELETE FROM revoked_devices WHERE user_id` + of, store.ErrDeviceRevoked},
	} {
		exec(c.change)
		refused(c.name, "org-a", ask, c.want)
		exec(c.back)
	}
	if !bytes.Equal(w.keyringCopy(alice), was) {
		t.Fatal("a refused request changed the copy")
	}
	if err := w.s.store.E2EE().ReplaceKeyringCopy(t.Context(), "org-a", ask); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(w.keyringCopy(alice), ask.Wrapped) || !bytes.Equal(w.keyringCopy(bob), was) {
		t.Fatal("not alice's copy alone changed")
	}
	exec(`DELETE FROM sessions WHERE user_id` + of)
	ask.Replaces, ask.Wrapped = sha256.Sum256(ask.Wrapped), was
	refused("a session that ended", "org-a", ask, store.ErrSignInAgain)
}
