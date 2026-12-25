package api

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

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
