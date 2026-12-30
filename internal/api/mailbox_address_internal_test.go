package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// In multi-tenant mode a person's calendar address is their mailbox address, from the token or the directory,
// and never what they sign in with. No two people have the same.
func TestHostedAddressIsTheMailbox(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active", "org-staff": "active"})
	s.config.SSO.Enabled, s.config.SSO.KySignOnHMACSecret = true, directorySecret
	at := time.Now().Add(-time.Minute) // each step a second after the last: two of one second are in no order
	signInAt := func(iat time.Time, sub, mailbox string) {
		t.Helper()
		idp.extra = map[string]any{"org_id": "org-a", "preferred_username": sub + "@private.example", "email": sub + "@private.example", "email_verified": true, "name": sub}
		if mailbox != "" {
			idp.extra["mailbox_address"] = mailbox
		}
		if ssoSession(ssoLoginAt(t, s, idp, sub, "sid-"+sub, iat)) == nil {
			t.Fatalf("%s isn't signed in", sub)
		}
	}
	signIn := func(sub, mailbox string) { t.Helper(); at = at.Add(time.Second); signInAt(at, sub, mailbox) }
	address := func(sub, want string) {
		t.Helper()
		if u, err := s.store.Users().GetUserBySSO(t.Context(), "kysignon", sub); err != nil || u.Email != want {
			t.Errorf("%s: %+v %v, want %q", sub, u, err, want)
		}
	}
	feedAs := func(want int, id, sub, name string, emails ...any) {
		t.Helper()
		at = at.Add(time.Second)
		body := scimBody(sub, "org-a", true, name)
		body["emails"] = emails
		if code := directoryEventAt(t.Context(), t, s, at, "user.updated", id, body); code != want {
			t.Errorf("%s: %d, want %d", id, code, want)
		}
	}
	feed := func(id, sub string, emails ...any) { t.Helper(); feedAs(http.StatusNoContent, id, sub, sub, emails...) }
	entry := func(kind, value string) any {
		return map[string]any{"type": kind, "value": value, "primary": kind == "work"}
	}

	signIn("alice", "")
	address("alice", "")
	feed("e1", "alice", entry("work", "alice@private.example"))
	address("alice", "")
	feed("e2", "alice", entry("work", "alice@private.example"), entry("mailbox", "Alice@example.com"))
	address("alice", "alice@example.com")
	signIn("alice", "") // an older KyIdentity: what is known stays
	address("alice", "alice@example.com")
	signIn("alice", "alice.b@example.com")
	address("alice", "alice.b@example.com")
	signIn("alice", "no address")
	address("alice", "alice.b@example.com")

	signIn("bob", "ALICE.B@example.com")
	address("bob", "")
	// The directory sends it again until alice's own update has come. The name is saved meanwhile.
	feedAs(http.StatusServiceUnavailable, "e3", "bob", "Bob B", entry("mailbox", "alice.b@example.com"))
	address("bob", "")
	if u, err := s.store.Users().GetUserBySSO(t.Context(), "kysignon", "bob"); err != nil || u.DisplayName != "Bob B" {
		t.Errorf("bob: %+v %v", u, err)
	}
	if got := auditDetails(t, s, "sso.address_refused"); len(got) != 2 || !strings.HasSuffix(got[0], " reason=taken") {
		t.Errorf("audit: %q", got)
	}
	feed("e4", "alice", entry("mailbox", "alice.c@example.com"))
	feedAs(http.StatusNoContent, "e3", "bob", "Bob B", entry("mailbox", "alice.b@example.com"))
	address("bob", "alice.b@example.com")
	address("alice", "alice.c@example.com")
	signIn("bob", "bob@example.com")
	address("bob", "bob@example.com")

	// A sign-in from before the directory's update that finishes after it takes nothing back; a later one counts.
	feed("e5", "bob", entry("mailbox", "robert@example.com"))
	for _, iat := range []time.Time{at.Add(-time.Second), at} {
		signInAt(iat, "bob", "bob@example.com")
		address("bob", "robert@example.com")
	}
	if got := auditDetails(t, s, "sso.address_refused"); len(got) != 2 {
		t.Errorf("audit: %q", got)
	}
	signInAt(at.Add(time.Second), "bob", "bob@example.com")
	address("bob", "bob@example.com")
	// An account without an address takes an older token's too, unless somebody else has it.
	signIn("carol", "")
	feed("e6", "carol", entry("work", "carol@private.example"))
	signInAt(at.Add(-time.Second), "carol", "bob@example.com")
	address("carol", "")
	signInAt(at.Add(-time.Second), "carol", "carol@example.com")
	address("carol", "carol@example.com")
	s.config.Tenancy.Multi = true
	if name := s.hostName(&store.User{Username: "bob@private.example", Email: "bob@example.com"}); name != "bob@example.com" {
		t.Errorf("a booking page names its host %q", name)
	}
}

// In multi-tenant mode an account goes by the username KyIdentity gives the person now, at a sign-in and in the
// directory, also once it is disabled. A name somebody else has leaves no old one behind and stops nothing.
func TestHostedUsernameFollowsKyIdentity(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active", "org-staff": "active"})
	s.config.SSO.Enabled, s.config.SSO.KySignOnHMACSecret = true, directorySecret
	at := time.Now().Add(-time.Minute)
	signInAt := func(iat time.Time, sub, username string) {
		t.Helper()
		idp.extra = map[string]any{"org_id": "org-a", "email": sub + "@private.example", "email_verified": true, "name": sub, "mailbox_address": sub + "@example.com", "preferred_username": username}
		if ssoSession(ssoLoginAt(t, s, idp, sub, "sid-"+sub, iat)) == nil {
			t.Fatalf("%s isn't signed in", sub)
		}
	}
	signIn := func(sub, username string) { t.Helper(); at = at.Add(time.Second); signInAt(at, sub, username) }
	user := func(sub string) *store.User {
		t.Helper()
		u, err := s.store.Users().GetUserBySSO(t.Context(), "kysignon", sub)
		if err != nil {
			t.Fatal(sub, err)
		}
		return u
	}
	goesBy := func(sub, want string) {
		t.Helper()
		if want == "" {
			want = "member-" + user(sub).ID
		}
		if got := user(sub).Username; got != want {
			t.Errorf("%s goes by %q, want %q", sub, got, want)
		}
	}
	revision := 1
	feed := func(want int, event, sub, username string, active bool, reason string) {
		t.Helper()
		at = at.Add(time.Second)
		revision++
		body := scimBody(sub, "org-a", active, sub)
		body["userName"], body["ky_reason"] = username, reason
		body["meta"] = map[string]any{"version": fmt.Sprintf(`W/"%d"`, revision)}
		if code := directoryEventAt(t.Context(), t, s, at, event, fmt.Sprint("u", at.UnixNano()), body); code != want {
			t.Errorf("%s %s as %q: %d, want %d", event, sub, username, code, want)
		}
	}
	const ok, again = http.StatusNoContent, http.StatusServiceUnavailable

	// Accounts from before go by what the person signs in with, until the directory or a sign-in names them anew.
	for _, sub := range []string{"alice", "bob", "carol", "dave", "erin"} {
		signIn(sub, sub+"@private.example")
		goesBy(sub, sub+"@private.example")
	}
	feed(ok, "user.updated", "alice", "alice@example.com", true, "")
	goesBy("alice", "alice@example.com")
	signIn("bob", "bob@example.com")
	goesBy("bob", "bob@example.com")
	signIn("bob", "") // a token without a username says nothing of it
	signIn("bob", "bob@private.example")
	feed(ok, "user.updated", "bob", "", true, "")
	signInAt(at, "bob", "robert@example.com") // from before the directory's word
	goesBy("bob", "bob@example.com")

	// Two people swap names: the first waits without the old one, and is sent again.
	feed(again, "user.updated", "alice", "Bob@example.com", true, "")
	goesBy("alice", "")
	feed(ok, "user.updated", "bob", "alice@example.com", true, "")
	feed(ok, "user.updated", "alice", "bob@example.com", true, "")
	goesBy("alice", "bob@example.com")
	goesBy("bob", "alice@example.com")

	// Neither a sign-in, a pause, a disabling nor a deletion waits for a name, a reserved one included.
	signIn("carol", "bob@example.com")
	goesBy("carol", "")
	feed(ok, "user.updated", "carol", "carol@example.com", false, store.ReasonOrgNotActive)
	goesBy("carol", "carol@example.com")
	revision -= 2
	feed(ok, "user.updated", "carol", "carol@private.example", false, store.ReasonOrgNotActive) // numbered before that one
	goesBy("carol", "carol@example.com")
	revision += 2
	feed(ok, "user.updated", "carol", "removed:"+user("alice").ID, false, "")
	goesBy("carol", "")
	feed(ok, "user.updated", "dave", "alice@example.com", false, store.ReasonOrgNotActive)
	goesBy("dave", "")
	if carol, dave := user("carol"), user("dave"); carol.Status != "inactive" || dave.Status != store.AccountPaused {
		t.Errorf("carol is %s, dave %s", carol.Status, dave.Status)
	}

	// Nobody is given the name that another account would get in place of a taken one.
	signIn("erin", "Member-"+user("bob").ID)
	goesBy("erin", "")
	signIn("bob", "bob@example.com")
	goesBy("bob", "")
	feed(ok, "user.updated", "bob", "bob@example.com", false, store.ReasonOrgNotActive)
	goesBy("bob", "")
	feed(ok, "user.deleted", "erin", "alice@example.com", false, "")
	goesBy("erin", "removed:"+user("erin").ID)
	feed(ok, "user.updated", "erin", "erin@example.com", false, "")
	goesBy("erin", "removed:"+user("erin").ID)
	if got := auditDetails(t, s, "sso.username_refused"); len(got) != 7 || !strings.HasSuffix(got[0], " reason=taken") {
		t.Errorf("audit: %q", got)
	}
}

// Keys are signed for an address once: without one none are made, and the same sign-in isn't used up.
func TestNoKeysWithoutAnAddress(t *testing.T) {
	w := newExportWorld(t)
	landing, handoff := w.signIn("alice", false)
	_, u, batch, c := w.setup(landing, handoff)
	session := crypto.SHA256Hex([]byte(ssoSession(landing).Value))
	for _, address := range []string{"", u.Email} {
		if _, err := rawSQL(t, w.s).Exec(`UPDATE users SET email = '` + address + `'`); err != nil {
			t.Fatal(err)
		}
		err := w.s.store.E2EE().EnrollWebAccount(t.Context(), "org-a", u.ID, session, w.s.config.Security.SessionSecret, batch, c, 0)
		if address == "" && !errors.Is(err, store.ErrNoAddress) || address != "" && err != nil {
			t.Fatalf("address %q: %v", address, err)
		}
	}
}

// How keys can come to name another address than the account has: only by a change after they were made. A
// person known by an outside address alone, or before their mailbox exists, has no address and makes no keys.
func TestKeysNameTheMailboxUntilItChanges(t *testing.T) {
	w := newExportWorld(t)
	w.s.config.SSO.Enabled, w.s.config.SSO.KySignOnHMACSecret = true, directorySecret
	at := time.Now().Add(-time.Minute)
	feed := func(id, mailbox string) {
		t.Helper()
		at = at.Add(time.Second)
		body := scimBody("alice", "org-a", true, "alice")
		emails := []any{map[string]any{"type": "work", "value": "alice@private.test", "primary": true}}
		if mailbox != "" {
			emails = append(emails, map[string]any{"type": "mailbox", "value": mailbox, "primary": false})
		}
		body["emails"] = emails
		if code := directoryEventAt(t.Context(), t, w.s, at, "user.updated", id, body); code != http.StatusNoContent {
			t.Fatalf("%s: %d", id, code)
		}
	}
	alice := func() *store.User {
		t.Helper()
		u, err := w.s.store.Users().GetUserBySSO(t.Context(), "kysignon", "alice")
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	enroll := func(landing *httptest.ResponseRecorder, handoff xwing.PrivateKey) error {
		t.Helper()
		_, u, batch, c := w.setup(landing, handoff)
		return w.s.store.E2EE().EnrollWebAccount(t.Context(), "org-a", u.ID, crypto.SHA256Hex([]byte(ssoSession(landing).Value)), w.s.config.Security.SessionSecret, batch, c, 0)
	}
	w.noMailbox = true
	for _, when := range []string{"before the mailbox exists", "the directory names an outside address"} {
		landing, handoff := w.signIn("alice", false)
		if when != "before the mailbox exists" {
			feed("e1", "")
		}
		if err := enroll(landing, handoff); alice().Email != "" || !errors.Is(err, store.ErrNoAddress) {
			t.Fatalf("%s: address %q, keys: %v", when, alice().Email, err)
		}
	}
	landing, handoff := w.signIn("alice", false)
	feed("e2", "alice@example.com")
	if err := enroll(landing, handoff); err != nil {
		t.Fatal(err)
	}
	u := alice()
	feed("e3", "") // no address given takes none away
	if u = alice(); u.Email != "alice@example.com" || w.s.addressHolds(t.Context(), u) != nil {
		t.Fatalf("keys for %q: %v", u.Email, w.s.addressHolds(t.Context(), u))
	}
	feed("e4", "alicia@example.com")
	if u = alice(); u.Email != "alicia@example.com" || !errors.Is(w.s.addressHolds(t.Context(), u), errAddressChanged) {
		t.Fatalf("after the change: %q %v", u.Email, w.s.addressHolds(t.Context(), u))
	}
}
