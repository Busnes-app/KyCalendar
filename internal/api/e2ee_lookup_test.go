package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/store"
)

// A sharer resolves an address to an active member of its own org, and nothing else: admins,
// suspended accounts and unknown addresses look the same, and lookups are rate limited.
func TestE2EEAccountLookup(t *testing.T) {
	e := newP4Env(t)
	alice := e.enroll("usr_alice", "alice@acme.example", "user")
	ctx := context.Background()
	for _, u := range []*store.User{
		{ID: "usr_bob", Username: "bob", Email: "bob@acme.example", Role: "user", Status: "active", OrgID: e.org},
		{ID: "usr_adm", Username: "adm", Email: "adm@acme.example", Role: "admin", Status: "active", OrgID: e.org},
		{ID: "usr_off", Username: "off", Email: "off@acme.example", Role: "user", Status: "suspended", OrgID: e.org},
	} {
		if err := e.st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	lookupAs := func(c *p4Client, email string) (int, string) {
		w := e2eeReq(t, e.srv, c.sess, "GET", "/api/e2ee/v1/accounts/lookup?email="+email, nil, nil)
		var body struct {
			UserID string `json:"user_id"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body.UserID
	}
	lookup := func(email string) (int, string) { return lookupAs(alice, email) }
	if code, id := lookup("Bob@Acme.example"); code != http.StatusOK || id != "usr_bob" {
		t.Fatalf("member lookup: %d %q", code, id)
	}
	for _, email := range []string{"adm@acme.example", "off@acme.example", "nobody@acme.example"} {
		if code, id := lookup(email); code != http.StatusNotFound || id != "" {
			t.Fatalf("%s: %d %q", email, code, id)
		}
	}
	if code, _ := lookup("not-an-address"); code != http.StatusBadRequest {
		t.Fatalf("bad address: %d", code)
	}
	// Exactly 60 lookups a minute per account; another account keeps its own allowance.
	carol, dave := e.enroll("usr_carol", "carol@acme.example", "user"), e.enroll("usr_dave", "dave@acme.example", "user")
	for i := range 60 {
		if code, _ := lookupAs(carol, "bob@acme.example"); code != http.StatusOK {
			t.Fatalf("lookup %d of 60: %d", i+1, code)
		}
	}
	if code, _ := lookupAs(carol, "bob@acme.example"); code != http.StatusTooManyRequests {
		t.Fatalf("lookup 61: %d", code)
	}
	if code, _ := lookupAs(dave, "bob@acme.example"); code != http.StatusOK {
		t.Fatalf("another account was limited: %d", code)
	}
}
