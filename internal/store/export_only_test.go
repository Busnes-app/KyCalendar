package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"

	"github.com/Busnes-app/kycalendar/internal/store"
)

// An export-only session's view answers only while its org waits for its deletion, when the ordinary one
// doesn't, and writes nothing then either.
func TestExportOnlyViewReadsAndWritesNothing(t *testing.T) {
	t.Parallel()
	ordinary := context.Background()
	st := newTestStore(t)
	org := func(status string, revision int64) {
		t.Helper()
		if err := st.ApplyOrgs(ordinary, "org-staff", []store.MirroredOrg{{ID: "org-a", Status: status, Revision: revision, Enabled: true, Quotas: "{}"}}, revision); err != nil {
			t.Fatal(err)
		}
	}
	org("active", 1)
	u := &store.User{ID: "u_a", Username: "a", Email: "a@a.test", Role: "user", Status: "active", SSOProvider: "local", OrgID: "org-a"}
	if err := st.Users().CreateUser(ordinary, u); err != nil {
		t.Fatal(err)
	}
	cal := &store.Calendar{ID: "cal_a", OwnerKind: "user", OwnerID: u.ID, Slug: "personal", Components: []string{"VEVENT"}}
	if err := st.Calendars().CreateCalendar(ordinary, cal, 0); err != nil {
		t.Fatal(err)
	}
	group := &store.Group{ID: "grp_a", DisplayName: "Team", OrgID: "org-a"}
	if err := st.Groups().CreateGroup(ordinary, group); err != nil {
		t.Fatal(err)
	}
	e2ee, export := st.E2EE(), store.ForExportOnly(ordinary)
	reads := map[string]func(context.Context) error{
		"chains": func(ctx context.Context) error {
			_, err := e2ee.ListChainRecords(ctx, "org-a", "calendar", cal.ID, 0, 10)
			return err
		},
		"changes": func(ctx context.Context) error {
			_, _, _, err := e2ee.ChangesSincePaged(ctx, "org-a", cal.ID, 0, 10)
			return err
		},
		"names": func(ctx context.Context) error {
			_, _, err := e2ee.ListSealedObjectNames(ctx, "org-a", cal.ID, "", 10)
			return err
		},
		"slots": func(ctx context.Context) error { _, err := e2ee.ListAccountKeySlots(ctx, "org-a", u.ID); return err },
		"wraps": func(ctx context.Context) error {
			_, err := e2ee.ListAccountWraps(ctx, "org-a", u.ID, false)
			return err
		},
	}
	meta := testMeta(t, cal.ID)
	writes := map[string]func(context.Context) error{
		"metadata": func(ctx context.Context) error {
			return e2ee.UpdateSealedCalendarMetadata(ctx, "org-a", cal.ID, meta, nil)
		},
		"calendar key": func(ctx context.Context) error { return e2ee.SetCalendarRotateRequired(ctx, "org-a", cal.ID, true) },
		"group key":    func(ctx context.Context) error { return e2ee.SetGroupRotateRequired(ctx, "org-a", group.ID, true) },
		"device":       func(ctx context.Context) error { return e2ee.MarkDeviceRevoked(ctx, "org-a", u.ID, "d1") },
		"inbox":        func(ctx context.Context) error { return e2ee.DeleteSchedulingInbox(ctx, "org-a", u.ID, "m1") },
		"object": func(ctx context.Context) error {
			return e2ee.DeleteSealedObject(ctx, "org-a", cal.ID, "e1.ics", "", nil, nil)
		},
		"handoff": func(ctx context.Context) error {
			_, _, err := st.Sessions().ClaimCalendarHandoff(ctx, "org-a", u.ID, "s1", time.Now())
			return err
		},
		"account key": func(ctx context.Context) error {
			return e2ee.PutAccountPreviousKey(ctx, "org-a", store.E2EEPreviousKey{UserID: u.ID, KeyVersion: 1, SealedSeed: []byte{1}, Record: []byte{1}})
		},
	}
	check := func(when string, ordinaryReads bool) {
		t.Helper()
		for name, read := range reads {
			for ctx, want := range map[context.Context]bool{ordinary: ordinaryReads, export: !ordinaryReads} {
				if err := read(ctx); want != (err == nil) || !want && !errors.Is(err, store.ErrNotFound) {
					t.Errorf("%s: %s, for an export %v: %v, want an answer %v", when, name, ctx == export, err, want)
				}
			}
		}
	}
	check("in service", true)
	org("deletion_scheduled", 2)
	check("due for deletion", false)
	for name, write := range writes {
		if err := write(export); err == nil || !strings.Contains(err.Error(), "an export-only session writes nothing") {
			t.Errorf("%s: written, or refused for another reason: %v", name, err)
		}
	}
}

// Every write of the encrypted store goes through exec or beginTx, which refuse one for an export.
func TestSealedWritesAskWhoWrites(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("e2ee*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	direct := regexp.MustCompile(`store\.db\.(Exec|Begin|Conn)`)
	var found []string
	for _, f := range append(files, "calendar_enrollment.go", "calendar_handoff.go") {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		found = append(found, direct.FindAllString(string(b), -1)...)
	}
	if len(found) != 1 { // exec itself
		t.Fatalf("%d writes go straight to the database: %v", len(found)-1, found)
	}
}

// The key a sign-in for an export brings never sets an account up, also if the sign-in says it was delivered.
func TestExportOnlyHandoffAllowsNoSetup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.ApplyOrgs(ctx, "org-staff", []store.MirroredOrg{{ID: "org-a", Status: "active", Revision: 1, Enabled: true, Quotas: "{}"}}, 1); err != nil {
		t.Fatal(err)
	}
	u := &store.User{ID: "u_a", Username: "a", Email: "a@a.test", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "a", OrgID: "org-a"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for token, exportOnly := range map[string]bool{"ordinary": false, "export": true} {
		if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: token, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(time.Hour), ExportOnly: exportOnly,
			Handoff: &store.CalendarHandoff{Delivered: true, Binding: keyringhandoff.Binding{HandoffExpected: true, Issuer: "https://id.example", OrgID: "org-a", UserID: "a", ClientID: "kycalendar",
				RedirectURI: "https://calendar.example/cb", Code: token, Nonce: "n", KeyringPK: "pk-" + token}}}, u.Credentials()); err != nil {
			t.Fatal(err)
		}
		b, nonce, err := st.Sessions().ClaimCalendarHandoff(ctx, "org-a", u.ID, token, now)
		if err != nil || b.ExportOnly != exportOnly || (nonce == "") != exportOnly {
			t.Errorf("%s: %+v, setup allowed %v, %v", token, b, nonce != "", err)
		}
	}
}
