package sso_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func TestOAuthAuthorizationURLUsesDiscoveryAndPKCE(t *testing.T) {
	t.Parallel()
	var issuer string
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
			"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys",
		})
	}))
	defer idp.Close()
	issuer = idp.URL

	p := sso.NewProvider(sso.KindKyIdentity, "KyIdentity", issuer, "client", "", idp.Client())
	authURL, err := p.AuthURL(context.Background(), "https://app.example/callback", "state", "verifier", "nonce", false, "")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	if parsed.Path != "/authorize" || query.Get("state") != "state" || query.Get("nonce") != "nonce" || query.Get("code_challenge_method") != "S256" || query.Get("code_challenge") == "" {
		t.Fatalf("unexpected authorization URL: %s", authURL)
	}
	if query.Has("max_age") || query.Has("prompt") {
		t.Fatalf("a plain sign-in asks for fresh credentials: %s", authURL)
	}
	// A step-up asks the provider to check the credentials again (Q6).
	fresh, err := p.AuthURL(context.Background(), "https://app.example/callback", "state", "verifier", "nonce", true, "")
	if err != nil {
		t.Fatal(err)
	}
	if parsed, _ := url.Parse(fresh); parsed.Query().Get("max_age") != "0" || parsed.Query().Get("prompt") != "login" {
		t.Fatalf("step-up authorization URL: %s", fresh)
	}
}

func TestKySignOnWebhookSync(t *testing.T) {
	t.Parallel()
	st, err := boundStore(t)
	if err != nil {
		t.Fatalf("failed to open store: %v", err)
	}
	defer st.Close()

	client := sso.NewKySignOnClient(st)

	// 1. Sync create user
	event := sso.DirectoryEvent{Type: "user.created", Subject: "ext-usr-456", Active: true, Username: "bob", Email: "bob@busnes.app", DisplayName: "Bob Engineer"}
	if err := webhook(client, event); err != nil {
		t.Fatalf("create failed: %v", err)
	}

	created, err := st.Users().GetUserBySSO(context.Background(), "kysignon", "ext-usr-456")
	if err != nil {
		t.Fatalf("GetUserBySSO failed: %v", err)
	}
	if created.Username != "bob" || created.DisplayName != "Bob Engineer" {
		t.Errorf("unexpected created user: %+v", created)
	}
	if created.SSOIssuer != sso.KindKyIdentity+" https://idp.example" {
		t.Errorf("created user stamped %q, want the binding", created.SSOIssuer)
	}

	// 2. Sync deactivation
	event.Type = "user.deactivated"
	if err := webhook(client, event); err != nil {
		t.Fatalf("deactivation failed: %v", err)
	}

	updated, _ := st.Users().GetUserBySSO(context.Background(), "kysignon", "ext-usr-456")
	if updated.Status != "inactive" {
		t.Errorf("expected inactive status, got %s", updated.Status)
	}
}

func TestSAMLServiceProvider(t *testing.T) {
	t.Parallel()
	sp := sso.NewSAMLServiceProvider("https://app.busnes.app/saml/metadata", "https://app.busnes.app/saml/acs")

	metadata := sp.GenerateMetadata()
	if len(metadata) == 0 || !testing.Verbose() && len(metadata) < 50 {
		if len(metadata) == 0 {
			t.Errorf("expected non-empty metadata")
		}
	}

}

// The webhook cannot see app roles: an update for a stored admin ends their sessions so the
// role is re-proved at the next sign-in; an everyday user's session survives.
func TestKySignOnWebhookUpdateRevokesAdminSessionsOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := boundStore(t)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	client := sso.NewKySignOnClient(st)

	for _, tc := range []struct {
		role        string
		wantSession bool
	}{{"admin", false}, {"user", true}} {
		id := "usr_" + tc.role
		if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: tc.role, Role: tc.role, Status: "active", SSOProvider: "kysignon", SSOSubject: "ext-" + tc.role, SSOIssuer: idpBinding}); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "tok_" + tc.role, UserID: id, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, store.Credentials{PasswordHash: ""}); err != nil {
			t.Fatal(err)
		}
		if err := webhook(client, sso.DirectoryEvent{Type: "user.updated", Subject: "ext-" + tc.role, Active: true, Username: tc.role}); err != nil {
			t.Fatal(err)
		}
		_, err := st.Sessions().GetSession(ctx, "tok_"+tc.role)
		if (err == nil) != tc.wantSession {
			t.Fatalf("%s: session survived=%v, want %v (%v)", tc.role, err == nil, tc.wantSession, err)
		}
		u, err := st.Users().GetUserByID(ctx, id)
		if err != nil || u.Role != tc.role {
			t.Fatalf("%s: stored role changed: %+v %v", tc.role, u, err)
		}
	}
}

// failingUpdates refuses the webhook's profile write and every whole-row UpdateUser.
type failingUpdates struct{ store.Store }
type failingUserStore struct{ store.UserStore }

func (f failingUpdates) Users() store.UserStore { return failingUserStore{f.Store.Users()} }
func (failingUserStore) UpdateUser(context.Context, *store.User) error {
	return errors.New("update refused")
}
func (f failingUserStore) BoundTo(issuer string) store.BoundUsers {
	return failingProfile{f.UserStore.BoundTo(issuer)}
}

type failingProfile struct{ store.BoundUsers }

func (failingProfile) UpdateKySignOnProfile(context.Context, string, string, string, int64) error {
	return errors.New("update refused")
}

var directoryClock atomic.Int64

// webhook applies ev as the next event KyIdentity sends: numbered and signed a second after the last.
func webhook(client *sso.KySignOnClient, ev sso.DirectoryEvent) error {
	return webhookAt(client, ev, time.Now().Unix()-3600+directoryClock.Add(1))
}

func webhookAt(client *sso.KySignOnClient, ev sso.DirectoryEvent, second int64) error {
	ev.Order = store.DirectoryOrder{Revision: second * 1000, Signed: time.Unix(second, 0)}
	return client.ApplyDirectory(context.Background(), ev)
}

// KyIdentity's SCIM externalId is its user ID, the webhook's id: a SCIM-provisioned user is
// the same user, so the webhook reaches it (deactivating it) instead of colliding or ignoring it.
func TestKySignOnWebhookReachesSCIMUsers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := boundStore(t)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	client := sso.NewKySignOnClient(st)
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_s", Username: "sam", Role: "user", Status: "active", SSOProvider: "scim", SSOSubject: "ext-s", SSOIssuer: idpBinding}); err != nil {
		t.Fatal(err)
	}
	if err := webhook(client, sso.DirectoryEvent{Type: "user.updated", Subject: "ext-s", Username: "sam", DisplayName: "Sam S", Active: true}); err != nil {
		t.Fatalf("update of a SCIM user: %v", err)
	}
	if u, _ := st.Users().GetUserByID(ctx, "usr_s"); u.DisplayName != "" {
		t.Fatalf("webhook rewrote a SCIM-owned profile: %+v", u)
	}
	if n, _ := st.Users().CountUsers(ctx); n != 1 {
		t.Fatalf("webhook created a second user: %d users", n)
	}
	if err := webhook(client, sso.DirectoryEvent{Type: "user.deactivated", Subject: "ext-s"}); err != nil {
		t.Fatal(err)
	}
	if u, _ := st.Users().GetUserByID(ctx, "usr_s"); u.Status != "inactive" {
		t.Fatalf("SCIM user not deactivated: %q", u.Status)
	}
}

// Revocation comes before the profile write: a failed write still signs a stored admin out.
func TestKySignOnWebhookRevokesBeforeStoring(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	real, err := boundStore(t)
	if err != nil {
		t.Fatal(err)
	}
	defer real.Close()
	client := sso.NewKySignOnClient(failingUpdates{real})
	if err := real.Users().CreateUser(ctx, &store.User{ID: "usr_k", Username: "kim", Role: "admin", Status: "active", SSOProvider: "kysignon", SSOSubject: "ext-k", SSOIssuer: idpBinding}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := real.Sessions().CreateSession(ctx, &store.Session{TokenHash: "tok_k", UserID: "usr_k", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, store.Credentials{PasswordHash: ""}); err != nil {
		t.Fatal(err)
	}
	if err := webhook(client, sso.DirectoryEvent{Type: "user.updated", Subject: "ext-k", Username: "kim", DisplayName: "Kim", Active: true}); err == nil {
		t.Fatal("update succeeded despite the failing write")
	}
	if _, err := real.Sessions().GetSession(ctx, "tok_k"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("admin session survived a failed update: %v", err)
	}
	// Deactivation never takes the whole-row path, so the refused UpdateUser cannot stop it.
	if err := webhook(client, sso.DirectoryEvent{Type: "user.deactivated", Subject: "ext-k"}); err != nil {
		t.Fatal(err)
	}
	if u, _ := real.Users().GetUserByID(ctx, "usr_k"); u.Status != "inactive" || u.Role != "admin" {
		t.Fatalf("want inactive with the stored role kept: %+v", u)
	}
}

// After a move from KyIdentity issuer A to issuer B, A's webhook may still hold the HMAC secret.
// A's row is not the bound directory's: the webhook neither re-activates nor rewrites it, so a
// B login with a colliding subject stays refused.
func TestKySignOnWebhookNeverReactivatesAfterIssuerMove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Seeded(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_a", Username: "ann", DisplayName: "Ann", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "ext-a", SSOIssuer: sso.KindKyIdentity + " https://issuer-a.example"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Users().BindSignIn(ctx, store.System, store.SignInBinding{Disable: []string{"kysignon"}}, map[string]string{sso.KeyBound: sso.KindKyIdentity + " https://issuer-b.example"}); err != nil {
		t.Fatal(err)
	}
	client := sso.NewKySignOnClient(st)
	for _, event := range []string{"user.updated", "user.created"} {
		if err := webhook(client, sso.DirectoryEvent{Type: event, Subject: "ext-a", Username: "ann", DisplayName: "Ann " + event, Active: true}); err != nil {
			t.Fatalf("%s: %v", event, err)
		}
	}
	u, err := st.Users().GetUserByID(ctx, "usr_a")
	if err != nil || u.Status != "inactive" || u.DisplayName != "Ann" || u.SSOIssuer != sso.KindKyIdentity+" https://issuer-a.example" {
		t.Fatalf("want the row untouched and still inactive: %+v %v", u, err)
	}
	if n, _ := st.Users().CountUsers(ctx); n != 1 {
		t.Fatalf("webhook created a second row for a known id: %d users", n)
	}
}

// disableAfterRead disables every kysignon account right after the webhook reads its row, the
// interleaving where a stale whole-row write would put status=active back.
type disableAfterRead struct{ store.Store }
type disableAfterReadUsers struct{ store.UserStore }

func (d disableAfterRead) Users() store.UserStore { return disableAfterReadUsers{d.Store.Users()} }
func (d disableAfterReadUsers) GetUserBySSO(ctx context.Context, provider, subject string) (*store.User, error) {
	u, err := d.UserStore.GetUserBySSO(ctx, provider, subject)
	if err == nil {
		if _, err := d.BindSignIn(ctx, store.System, store.SignInBinding{Disable: []string{"kysignon"}}, nil); err != nil {
			return nil, err
		}
	}
	return u, err
}

func TestKySignOnWebhookCannotUndoAConcurrentDisable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := boundStore(t)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_r", Username: "rex", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "ext-r", SSOIssuer: idpBinding}); err != nil {
		t.Fatal(err)
	}
	client := sso.NewKySignOnClient(disableAfterRead{st})
	if err := webhook(client, sso.DirectoryEvent{Type: "user.updated", Subject: "ext-r", DisplayName: "Rex", Active: true}); err != nil {
		t.Fatal(err)
	}
	if u, _ := st.Users().GetUserByID(ctx, "usr_r"); u.Status != "inactive" {
		t.Fatalf("webhook wrote back a stale status over a concurrent disable: %+v", u)
	}
}

// SCIM owns a SCIM-provisioned user: the webhook may take access away, never give it back.
func TestKySignOnWebhookCannotRestoreSCIMUsers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := boundStore(t)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	client := sso.NewKySignOnClient(st)
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_o", Username: "olga", DisplayName: "Olga", Role: "user", Status: "inactive", SSOProvider: "scim", SSOSubject: "ext-o", SSOIssuer: idpBinding}); err != nil {
		t.Fatal(err)
	}
	if err := webhook(client, sso.DirectoryEvent{Type: "user.updated", Subject: "ext-o", Username: "root", DisplayName: "Root", Active: true}); err != nil {
		t.Fatal(err)
	}
	u, _ := st.Users().GetUserByID(ctx, "usr_o")
	if u.Status != "inactive" || u.Username != "olga" || u.DisplayName != "Olga" {
		t.Fatalf("webhook overrode a SCIM-owned user: %+v", u)
	}
}

// Deleting a user deletes their personal calendars; for a SCIM-owned user that is SCIM's call.
// The webhook's delete only deactivates them.
func TestKySignOnWebhookDeleteOnlyDeactivatesSCIMUsers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := boundStore(t)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	client := sso.NewKySignOnClient(st)
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_d", Username: "dora", Role: "user", Status: "active", SSOProvider: "scim", SSOSubject: "ext-d", SSOIssuer: idpBinding}); err != nil {
		t.Fatal(err)
	}
	if err := webhook(client, sso.DirectoryEvent{Type: "user.deleted", Subject: "ext-d"}); err != nil {
		t.Fatal(err)
	}
	u, err := st.Users().GetUserByID(ctx, "usr_d")
	if err != nil || u.Status != "inactive" {
		t.Fatalf("want the SCIM user kept and inactive: %+v %v", u, err)
	}
}

// user.erased asks for the person's data to go, so it deletes a SCIM-owned account as well, and neither SCIM
// nor a sign-in under way makes it anew.
func TestKySignOnWebhookErasesSCIMUsers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := boundStore(t)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	account := func(id string) *store.User {
		return &store.User{ID: id, Username: "dora", Role: "user", Status: "active", SSOProvider: "scim", SSOSubject: "ext-d", SSOIssuer: idpBinding}
	}
	if err := st.Users().CreateUser(ctx, account("usr_d")); err != nil {
		t.Fatal(err)
	}
	client := sso.NewKySignOnClient(st)
	var closed []string
	client.BeforeDelete = func(_ context.Context, id string) error { closed = append(closed, id); return nil }
	if err := webhook(client, sso.DirectoryEvent{Type: "user.erased", Subject: "ext-d"}); err != nil {
		t.Fatal(err)
	}
	if u, err := st.Users().GetUserByID(ctx, "usr_d"); !errors.Is(err, store.ErrNotFound) || len(closed) != 1 {
		t.Fatalf("want the account gone and its meetings closed: %+v %v %v", u, err, closed)
	}
	if err := st.Users().CreateDirectoryUser(ctx, account("usr_d2"), nil); !errors.Is(err, store.ErrSubjectEnded) {
		t.Fatalf("SCIM made it anew: %v", err)
	}
}

// rebound saves another sign-in provider just before the directory makes an account.
type rebound struct{ store.Store }
type reboundUsers struct{ store.UserStore }

func (r rebound) Users() store.UserStore { return reboundUsers{r.Store.Users()} }

func (u reboundUsers) CreateDirectoryUser(ctx context.Context, user *store.User, at *store.DirectoryOrder) error {
	if _, err := u.BindSignIn(ctx, store.System, store.SignInBinding{}, map[string]string{sso.KeyBound: sso.KindOIDC + " https://other.example"}); err != nil {
		return err
	}
	return u.UserStore.CreateDirectoryUser(ctx, user, at)
}

// A provider saved while a message is applied: no account of the old one appears, and the message, which was
// for that, is confirmed.
func TestKySignOnWebhookBesideAProviderChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := boundStore(t)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	client := sso.NewKySignOnClient(rebound{st})
	ann := sso.DirectoryEvent{Type: "user.created", Subject: "ann-1", Username: "ann", Active: true}
	if err := webhook(client, ann); err != nil {
		t.Fatal(err)
	}
	if n, err := st.Users().CountUsers(ctx); err != nil || n != 0 {
		t.Fatalf("%d accounts %v", n, err)
	}
}

// reattachAfterRead moves sign-in to another KyIdentity right after the message's account was read, and
// reattaches that account to it. The person signs in there at once.
type reattachAfterRead struct {
	store.Store
	t *testing.T
}
type reattachAfterReadUsers struct {
	store.UserStore
	r reattachAfterRead
}

const nextBinding = sso.KindKyIdentity + " https://next.example"

func (r reattachAfterRead) Users() store.UserStore { return reattachAfterReadUsers{r.Store.Users(), r} }
func (u reattachAfterReadUsers) GetUserBySSO(ctx context.Context, provider, subject string) (*store.User, error) {
	user, err := u.UserStore.GetUserBySSO(ctx, provider, subject)
	if err != nil {
		return user, err
	}
	if _, err := u.BindSignIn(ctx, store.System, store.SignInBinding{Disable: []string{"kysignon", "scim"}}, map[string]string{sso.KeyBound: nextBinding}); err != nil {
		u.r.t.Fatal(err)
	}
	if _, err := u.ReattachSSOUser(ctx, store.System, user.ID, nextBinding); err != nil {
		u.r.t.Fatal(err)
	}
	if err := u.r.Sessions().CreateSession(ctx, &store.Session{TokenHash: "after", UserID: user.ID, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, store.Credentials{Binding: nextBinding}); err != nil {
		u.r.t.Fatal(err)
	}
	return user, nil
}

// Whatever the message, an account that was reattached to another KyIdentity between its read and the write
// stays as it is, and the message is confirmed.
func TestKySignOnWebhookBesideAReattachment(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	at := time.Now().Add(time.Hour)
	for name, ev := range map[string]sso.DirectoryEvent{
		"a rename and a new address": {Type: "user.updated", Active: true, Username: "ann", DisplayName: "Old", Email: "old@example.test"},
		"disabled":                   {Type: "user.updated", Username: "ann", DisplayName: "Old", Email: "old@example.test"},
		"paused":                     {Type: "user.updated", Paused: true, Username: "ann", DisplayName: "Old", Email: "old@example.test"},
		"deactivated":                {Type: "user.deactivated"},
		"deleted":                    {Type: "user.deleted"},
		"erased":                     {Type: "user.erased"},
		"the second factor reset":    {Type: "user.mfa_reset", Active: true, At: at},
	} {
		for _, provider := range []string{"kysignon", "scim"} {
			for _, role := range []string{"user", "admin"} {
				t.Run(name+"/"+provider+"/"+role, func(t *testing.T) {
					t.Parallel()
					st, err := boundStore(t)
					if err != nil {
						t.Fatal(err)
					}
					defer st.Close()
					if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_ann", Username: "ann", DisplayName: "Ann", Email: "ann@example.test", Role: role, Status: "active", SSOProvider: provider, SSOSubject: "ann-1", SSOIssuer: idpBinding}); err != nil {
						t.Fatal(err)
					}
					client := sso.NewKySignOnClient(reattachAfterRead{st, t})
					client.BeforeDelete = func(context.Context, string) error { t.Error("its deletion began"); return nil }
					ev := ev
					ev.Subject = "ann-1"
					if err := webhook(client, ev); err != nil {
						t.Errorf("answered %v: it would be sent again", err)
					}
					u, err := st.Users().GetUserByID(ctx, "usr_ann")
					if err != nil || u.Status != "active" || u.SSOIssuer != nextBinding || u.Username != "ann" || u.DisplayName != "Ann" || u.Email != "ann@example.test" || u.Role != role {
						t.Errorf("the account: %+v %v", u, err)
					}
					if s, err := st.Sessions().GetSession(ctx, "after"); err != nil || s == nil {
						t.Errorf("the new sign-in ended: %v", err)
					}
				})
			}
		}
	}
}

// idpBinding is the binding boundStore records; rows the webhook may touch carry it.
const idpBinding = sso.KindKyIdentity + " https://idp.example"

// boundStore is a test store whose accounts are bound to a KyIdentity provider, the only
// binding the directory webhook writes under.
func boundStore(t *testing.T) (store.Store, error) {
	t.Helper()
	st, err := store.Open(context.Background(), testdb.Seeded(t))
	if err != nil {
		return nil, err
	}
	return st, st.Settings().SetSetting(context.Background(), sso.KeyBound, idpBinding)
}

// A webhook secret left over from KyIdentity must not create or re-activate rows once sign-in
// is bound elsewhere (or nowhere): another provider's login could adopt them.
func TestKySignOnWebhookIgnoredUnlessBoundToKyIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, bound := range []string{"", sso.KindOIDC + " https://other.example"} {
		st, err := store.Open(ctx, testdb.Seeded(t))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if bound != "" {
			if err := st.Settings().SetSetting(ctx, sso.KeyBound, bound); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_off", Username: "off", Role: "user", Status: "inactive", SSOProvider: "kysignon", SSOSubject: "ext-off"}); err != nil {
			t.Fatal(err)
		}
		client := sso.NewKySignOnClient(st)
		for _, ev := range []sso.DirectoryEvent{
			{Type: "user.created", Subject: "ext-new", Active: true, Username: "newbie"},
			{Type: "user.updated", Subject: "ext-off", Active: true, Username: "off"},
		} {
			if err := webhook(client, ev); err != nil {
				t.Fatalf("bound %q: %v, want the webhook ignored without error", bound, err)
			}
		}
		if _, err := st.Users().GetUserBySSO(ctx, "kysignon", "ext-new"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("bound %q: webhook created a user (%v)", bound, err)
		}
		if u, _ := st.Users().GetUserByID(ctx, "usr_off"); u.Status != "inactive" {
			t.Errorf("bound %q: webhook re-activated a row", bound)
		}
	}
}

// A row stamped with another issuer, or unstamped, is not the bound directory's: every event for
// its sub is ignored, so the row and its calendar stay as they are and no second row appears.
func TestKySignOnWebhookIgnoresAnotherIssuersRow(t *testing.T) {
	t.Parallel()
	for _, issuer := range []string{sso.KindKyIdentity + " https://other.example", ""} {
		st, err := boundStore(t)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_a", Username: "ann", DisplayName: "Ann", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "ext-a", SSOIssuer: issuer}); err != nil {
			t.Fatal(err)
		}
		if err := st.Calendars().CreateCalendar(ctx, &store.Calendar{ID: "cal_a", OwnerKind: "user", OwnerID: "usr_a", Slug: "home", Name: "Home"}, 0); err != nil {
			t.Fatal(err)
		}
		client := sso.NewKySignOnClient(st)
		for _, event := range []string{"user.updated", "user.deactivated", "user.deleted", "user.created"} {
			if err := webhook(client, sso.DirectoryEvent{Type: event, Subject: "ext-a", Username: "ann2", DisplayName: "Mallory"}); err != nil {
				t.Fatalf("issuer %q %s: %v", issuer, event, err)
			}
		}
		u, err := st.Users().GetUserByID(ctx, "usr_a")
		if err != nil || u.Status != "active" || u.DisplayName != "Ann" || u.SSOIssuer != issuer {
			t.Fatalf("issuer %q: row changed: %+v %v", issuer, u, err)
		}
		if _, err := st.Calendars().GetCalendarBySlug(ctx, "user", "usr_a", "home"); err != nil {
			t.Fatalf("issuer %q: calendar gone: %v", issuer, err)
		}
		if n, _ := st.Users().CountUsers(ctx); n != 1 {
			t.Fatalf("issuer %q: %d users, want 1", issuer, n)
		}
		_ = st.Close()
	}
}

// Without tenants too: a removal that comes before the account, or that deletes it, holds for a first
// sign-in that is under way. An enabling takes a disabling back, nothing a deletion.
func TestKySignOnWebhookRemovalBeforeTheAccount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := boundStore(t)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	client := sso.NewKySignOnClient(st)
	event := func(kind, id, status string) {
		t.Helper()
		if err := webhook(client, sso.DirectoryEvent{Type: kind, Subject: id, Active: status == "active", Username: id}); err != nil {
			t.Fatalf("%s %s: %v", kind, id, err)
		}
	}
	signIn := func(id string) error { // as upsertSSOUser makes an account
		return st.Users().CreateUser(ctx, &store.User{ID: "usr_late_" + id, Username: id, Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: id, SSOIssuer: idpBinding})
	}
	event("user.deactivated", "ann", "")
	if err := signIn("ann"); !errors.Is(err, store.ErrSubjectEnded) {
		t.Fatalf("disabled meanwhile: %v", err)
	}
	event("user.updated", "ann", "active")
	if u, err := st.Users().GetUserBySSO(ctx, "kysignon", "ann"); err != nil || u.Status != "active" {
		t.Fatalf("enabled again: %+v %v", u, err)
	}
	event("user.deleted", "ben", "") // no account yet
	event("user.deleted", "ann", "") // the account goes
	for _, id := range []string{"ann", "ben"} {
		if err := signIn(id); !errors.Is(err, store.ErrSubjectEnded) {
			t.Fatalf("%s, deleted meanwhile: %v", id, err)
		}
		event("user.created", id, "active")
		event("user.updated", id, "inactive")
	}
	if n, err := st.Users().CountUsers(ctx); err != nil || n != 0 {
		t.Fatalf("%d accounts %v", n, err)
	}
}

// fasterSignIn makes the account of a first sign-in under way just before the directory's own write about
// somebody without one.
type fasterSignIn struct {
	store.Store
	account *store.User
}
type fasterSignInUsers struct {
	store.UserStore
	f *fasterSignIn
}

func (f *fasterSignIn) Users() store.UserStore { return fasterSignInUsers{f.Store.Users(), f} }

func (u fasterSignInUsers) signIn(ctx context.Context) error {
	if u.f.account == nil {
		return nil
	}
	account := u.f.account
	u.f.account = nil
	return u.UserStore.CreateUser(ctx, account)
}

func (u fasterSignInUsers) CreateDirectoryUser(ctx context.Context, user *store.User, at *store.DirectoryOrder) error {
	return errors.Join(u.signIn(ctx), u.UserStore.CreateDirectoryUser(ctx, user, at))
}

func (u fasterSignInUsers) EndUnknownSubject(ctx context.Context, issuer, subject string, org store.OrgID, final bool, at store.DirectoryOrder) error {
	return errors.Join(u.signIn(ctx), u.UserStore.EndUnknownSubject(ctx, issuer, subject, org, final, at))
}

// An event beside the person's first sign-in is applied to that sign-in's account, in the same delivery.
func TestKySignOnWebhookBesideAFirstSignIn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct{ kind, status, want string }{
		{"user.created", "active", "active"},
		{"user.updated", "active", "active"},
		{"user.updated", "inactive", "inactive"},
		{"user.deactivated", "", "inactive"},
		{"user.deleted", "", ""},
	} {
		st, err := boundStore(t)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		faster := &fasterSignIn{Store: st, account: &store.User{ID: "usr_ann", Username: "ann", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "ann-1", SSOIssuer: idpBinding}}
		ev := sso.DirectoryEvent{Type: tc.kind, Subject: "ann-1", Active: tc.status == "active", Username: "ann", DisplayName: "Ann"}
		if err := webhook(sso.NewKySignOnClient(faster), ev); err != nil {
			t.Fatalf("%s %s: %v", tc.kind, tc.status, err)
		}
		u, err := st.Users().GetUserBySSO(ctx, "kysignon", "ann-1")
		if tc.want == "" {
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%s: %+v %v", tc.kind, u, err)
			}
			continue
		}
		if err != nil || u.ID != "usr_ann" || u.Status != tc.want || u.DisplayName != "Ann" {
			t.Fatalf("%s %s: %+v %v", tc.kind, tc.status, u, err)
		}
	}
}

// An activation that isn't after the removal is refused for
// now, not swallowed: KyIdentity sends it again, signed anew. And an update for somebody whose deletion
// could not be finished yet is answered, but gives nothing back.
func TestKySignOnWebhookAsksForAnotherTry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := boundStore(t)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	client := sso.NewKySignOnClient(st)
	now := time.Now().Unix() - 60
	event := func(kind, status string, at int64) error {
		return webhookAt(client, sso.DirectoryEvent{Type: kind, Subject: "ann-1", Active: status == "active", Username: "ann", DisplayName: "Ann", Email: "ann@example.com"}, at)
	}
	if err := event("user.deactivated", "", now); err != nil {
		t.Fatal(err)
	}
	for _, at := range []int64{now - 1, now} {
		if err := event("user.updated", "active", at); !errors.Is(err, store.ErrOutOfOrder) {
			t.Fatalf("an activation at %+d: %v", at-now, err)
		}
	}
	if err := event("user.updated", "active", now+1); err != nil {
		t.Fatal(err)
	}
	ann, err := st.Users().GetUserBySSO(ctx, "kysignon", "ann-1")
	if err != nil || ann.Status != "active" {
		t.Fatalf("%+v %v", ann, err)
	}

	client.BeforeDelete = func(context.Context, string) error { return errors.New("not yet") }
	if err := event("user.deleted", "", now+2); err == nil {
		t.Fatal("an unfinished deletion was acknowledged")
	}
	if err := event("user.updated", "active", now+3); err != nil {
		t.Fatalf("an update after it: %v", err)
	}
	if u, err := st.Users().GetUserByID(ctx, ann.ID); err != nil || u.Status != "inactive" || u.DisplayName != "" || u.Email != "" {
		t.Fatalf("%+v %v", u, err)
	}
}
