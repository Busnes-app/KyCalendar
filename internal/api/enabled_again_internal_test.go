package api

import (
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// send delivers an update signed at at and returns the answer.
func (w *pauseWorld) send(s *Server, at time.Time, event, org, id string, active bool, reason string) int {
	w.Helper()
	return directoryEventAt(w.Context(), w.T, s, at, event, id, w.updateBody(org, id, active, reason))
}

func (w *pauseWorld) status() string {
	w.Helper()
	u, err := w.s.store.Users().GetUserByID(w.Context(), w.alice.ID)
	if err != nil {
		w.Fatal(err)
	}
	return u.Status
}

// rows counts every table's rows.
func (w *pauseWorld) rows() map[string]int {
	w.Helper()
	db, q := rawSQL(w.T, w.s), `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`
	if w.s.config.Database.Driver == "postgres" {
		q = `SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'`
	}
	found, err := db.Query(q)
	if err != nil {
		w.Fatal(err)
	}
	var names []string
	for found.Next() {
		var name string
		if err := found.Scan(&name); err != nil {
			w.Fatal(err)
		}
		names = append(names, name)
	}
	if err := found.Err(); err != nil {
		w.Fatal(err)
	}
	out := map[string]int{}
	for _, name := range names {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM "` + name + `"`).Scan(&n); err != nil {
			w.Fatal(err)
		}
		out[name] = n
	}
	return out
}

// Somebody disabled in KyIdentity and enabled again has everything back: calendars, shares, groups, keys
// and booking pages. The sign-ins and app passwords of before stay ended. A phone hears that its account
// ended only as long as it is.
func TestAnAccountEnabledAgainHasItsDataBack(t *testing.T) {
	w := newPauseWorld(t)
	db := rawSQL(t, w.s)
	for _, q := range []string{
		`INSERT INTO groups (id, display_name, created_at, updated_at, org_id) VALUES ('g1', 'Team', @now, @now, 'org-a')`,
		`INSERT INTO group_members (group_id, user_id, org_id) VALUES ('g1', '@alice', 'org-a')`,
		`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, created_at, org_id) VALUES ('c1', 'user', '@alice', 'own', 'Own', @now, 'org-a'), ('c2', 'group', 'g1', 'team', 'Team', @now, 'org-a')`,
		`INSERT INTO calendar_grants (calendar_id, group_id, role, org_id) VALUES ('c2', 'g1', 'editor', 'org-a')`,
		`INSERT INTO calendar_account_grants (calendar_id, user_id, role, org_id) VALUES ('c2', '@alice', 'editor', 'org-a')`,
		`INSERT INTO account_keys (user_id, public_key, created_at) VALUES ('@alice', 'key', @now)`,
		`INSERT INTO key_slots (user_id, slot_id, kind, wrapped, created_at) VALUES ('@alice', 's1', 'recovery', 'wrapped', @now)`,
		`INSERT INTO booking_types (id, user_id, slug, title, duration_min, zone, windows, notice_min, horizon_days, calendar_id, created_at, updated_at) VALUES ('b1', '@alice', 'talk', 'Talk', 30, 'UTC', '[]', 0, 30, 'c1', @now, @now)`,
		`INSERT INTO app_passwords (id, user_id, label, hash, created_at) VALUES ('a1', '@alice', 'old phone', 'hash', @now)`,
	} {
		if _, err := db.Exec(sqlNamed(q, w.alice.ID)); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	before := w.rows()
	if before["sessions"] != 2 || before["app_passwords"] != 1 {
		t.Fatalf("before: %v", before)
	}

	w.update("user.updated", false, "")
	w.ended("disabled")
	if r := ssoLoginAt(t, w.s, w.idp, "alice", "sid-disabled", w.clock()); ssoSession(r) != nil {
		t.Fatal("a disabled account signed in")
	}
	w.update("user.updated", true, "")
	w.expired("enabled again")

	after := w.rows()
	if after["sessions"] != 0 || after["app_passwords"] != 0 {
		t.Errorf("sign-ins of before are left: %d sessions, %d app passwords", after["sessions"], after["app_passwords"])
	}
	for _, m := range []map[string]int{before, after} { // sign-ins, and the records of what happened
		for _, table := range []string{"sessions", "app_passwords", "native_session_tombstones", "audit_records", "kypost_replay"} {
			delete(m, table)
		}
	}
	if !maps.Equal(before, after) {
		t.Errorf("rows before %v\nafter %v", before, after)
	}

	old, user := w.phone, w.alice.ID
	w.signIn()
	w.works("signed in anew")
	if w.alice.ID != user {
		t.Errorf("a second account: %s, had %s", w.alice.ID, user)
	}
	w.phone = old
	w.want("the old phone", 200, "", 401, "session_expired")

	w.update("user.deactivated", false, "")
	w.ended("disabled a second time")
	w.update("user.updated", true, "")
	w.expired("enabled a second time")
}

// sqlNamed fills in a test statement's @alice and @now.
func sqlNamed(q, alice string) string {
	return strings.NewReplacer("@alice", alice, "@now", "'"+time.Now().UTC().Format("2006-01-02 15:04:05")+"'").Replace(q)
}

// Whatever order a removal and an activation arrive in, the newer one decides. An activation counts only
// if it is newer both by its number and by the second it was signed in; else it is to be sent again.
func TestTheNewerOfARemovalAndAnActivationDecides(t *testing.T) {
	type step struct {
		id     string
		number int
		signed int
		active bool
		code   int
		status string
	}
	for name, steps := range map[string][]step{
		"removal, activation":                {{"off", 5, -9, false, 204, "inactive"}, {"on", 6, -8, true, 204, "active"}},
		"signed in the same second":          {{"off", 5, -9, false, 204, "inactive"}, {"on", 6, -9, true, 503, "inactive"}, {"on", 6, -8, true, 204, "active"}},
		"signed before the removal":          {{"off", 5, -9, false, 204, "inactive"}, {"on", 6, -10, true, 503, "inactive"}},
		"numbered before the removal":        {{"off", 5, -9, false, 204, "inactive"}, {"on", 4, -8, true, 503, "inactive"}},
		"older in both":                      {{"off", 5, -9, false, 204, "inactive"}, {"on", 4, -10, true, 204, "inactive"}},
		"activation, late removal":           {{"on", 6, -8, true, 204, "active"}, {"off", 5, -9, false, 204, "active"}},
		"late removal of the same second":    {{"on", 6, -8, true, 204, "active"}, {"off", 5, -8, false, 204, "active"}},
		"a removal signed later":             {{"on", 6, -8, true, 204, "active"}, {"off", 5, -7, false, 204, "inactive"}},
		"a removal numbered later":           {{"on", 6, -8, true, 204, "active"}, {"off", 7, -9, false, 204, "inactive"}},
		"a replayed activation":              {{"off", 5, -9, false, 204, "inactive"}, {"on", 6, -8, true, 204, "active"}, {"off-2", 7, -7, false, 204, "inactive"}, {"on", 6, -8, true, 204, "inactive"}, {"on", 6, -6, true, 204, "inactive"}},
		"a replayed removal":                 {{"off", 5, -9, false, 204, "inactive"}, {"on", 6, -8, true, 204, "active"}, {"off", 5, -9, false, 204, "active"}},
		"two removals, then the activation":  {{"off-2", 7, -7, false, 204, "inactive"}, {"off", 5, -6, false, 204, "inactive"}, {"on", 6, -5, true, 503, "inactive"}, {"on-2", 8, -5, true, 204, "active"}},
		"a removal without a number":         {{"on", 6, -8, true, 204, "active"}, {"off", 0, -9, false, 204, "inactive"}},
		"a removal without a number, lifted": {{"off", 0, -9, false, 204, "inactive"}, {"on", 6, -8, true, 204, "active"}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newPauseWorld(t)
			base := time.Now().Truncate(time.Second) // once: the steps' seconds are relative to each other
			for i, st := range steps {
				w.versions[st.id] = st.number
				body := w.updateBody("org-a", st.id, st.active, "")
				if st.number == 0 {
					body["meta"] = map[string]any{}
				}
				code := directoryEventAt(t.Context(), t, w.s, base.Add(time.Duration(st.signed)*time.Second), "user.updated", st.id, body)
				if got := w.status(); code != st.code || got != st.status {
					t.Fatalf("step %d, %s: %d, account %s; want %d, %s", i+1, st.id, code, got, st.code, st.status)
				}
			}
		})
	}
}

// An activation finds the account paused, ended, or first one and then the other. It gives back what the
// newest of the two left.
func TestAPauseAndARemovalMeet(t *testing.T) {
	w := newPauseWorld(t)
	w.update("user.updated", false, store.ReasonOrgNotActive)
	w.paused("paused")
	w.update("user.updated", false, "")
	w.ended("disabled while paused")
	w.update("user.updated", false, store.ReasonOrgNotActive)
	w.ended("a pause of a disabled account")
	w.updateNaming("org-b", "elsewhere", "user.updated", true, "")
	w.ended("another organisation's activation")
	w.updateNaming("", "nowhere", "user.updated", true, "")
	w.ended("an activation that names no organisation")
	w.update("user.updated", true, "")
	w.expired("enabled again")
	w.signIn()
	w.update("user.updated", false, store.ReasonOrgNotActive)
	w.paused("paused after that")
	w.update("user.updated", true, "")
	w.works("the pause lifted")
}

// What the directory didn't end, or erased, no activation gives back, also not after another removal.
func TestAnErasedAccountStaysEnded(t *testing.T) {
	for _, first := range []string{"", "user.deactivated"} {
		for _, how := range []string{"the erasure failed", "another organisation's erasure", "an erasure that names none"} {
			w := newPauseWorld(t)
			if first != "" {
				w.update(first, false, "")
			}
			switch original := w.s.store; how {
			case "the erasure failed":
				w.s.store = refusedErasureStore{original}
				if code := w.send(w.s, w.sign(), "user.erased", "org-a", "gone", false, ""); code != http.StatusServiceUnavailable {
					t.Fatalf("a failed erasure: %d", code)
				}
				w.s.store = original
			case "another organisation's erasure":
				w.updateNaming("org-b", "gone", "user.erased", false, "")
			default:
				w.updateNaming("", "gone", "user.erased", false, "")
			}
			w.ended(how)
			w.update("user.updated", true, "")
			w.ended(how + ", then an activation")
			w.update("user.deactivated", false, "")
			w.update("user.updated", true, "")
			w.ended(how + ", then a removal and an activation")
		}
	}

	w := newPauseWorld(t)
	w.update("user.deactivated", false, "")
	w.update("user.erased", false, "")
	w.ended("erased after it was disabled")
	w.update("user.updated", true, "")
	w.ended("an activation of an erased person")
	if u, err := w.s.store.Users().GetUserBySSO(t.Context(), "kysignon", "alice"); err == nil {
		t.Errorf("the activation made an account: %+v", u)
	}
}

// An activation reaches only accounts of the KyIdentity this server is bound to, and only what its
// directory ended last: a change of the sign-in provider isn't undone by it.
func TestAnActivationIsNoWayRoundTheBinding(t *testing.T) {
	w := newPauseWorld(t)
	w.update("user.deactivated", false, "")
	if _, err := rawSQL(t, w.s).Exec(`UPDATE users SET sso_issuer = 'kyidentity https://earlier.example.com'`); err != nil {
		t.Fatal(err)
	}
	w.update("user.updated", true, "")
	if got := w.status(); got != "inactive" {
		t.Errorf("an account of an earlier issuer: %s", got)
	}

	// The provider changes and changes back. Whoever was here then, however their access stood, comes back
	// only by an administrator: no activation does it, nor a removal and an activation after it.
	change := func(w *pauseWorld) {
		for _, url := range []string{"https://other.example.com", w.idp.URL} {
			if _, _, err := w.s.bindAccounts(t.Context(), kyidentityAt(url)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// What a server from before migration 62 writes for somebody already removed: only the binding.
	changeOnOlderServer := func(w *pauseWorld) {
		for _, url := range []string{"https://other.example.com", w.idp.URL} {
			if _, err := rawSQL(t, w.s).Exec(`UPDATE server_settings SET value = '` + sso.KindKyIdentity + ` ` + url + `' WHERE key = '` + sso.KeyBound + `'`); err != nil {
				t.Fatal(err)
			}
		}
	}
	enable := func(w *pauseWorld) error {
		return w.s.store.Users().EnableKyIdentityUser(t.Context(), store.System, w.alice.ID, w.alice.SSOIssuer)
	}
	for name, before := range map[string]func(*pauseWorld){
		"active":                                 func(*pauseWorld) {},
		"paused":                                 func(w *pauseWorld) { w.update("user.updated", false, store.ReasonOrgNotActive) },
		"removed":                                func(w *pauseWorld) { w.update("user.updated", false, "") },
		"removed, the change on an older server": func(w *pauseWorld) { w.update("user.updated", false, "") },
		"given back":                             func(w *pauseWorld) { w.update("user.updated", false, ""); w.update("user.updated", true, "") },
		"enabled by an administrator": func(w *pauseWorld) {
			w.update("user.updated", false, "")
			if err := enable(w); err != nil || w.status() != "active" {
				t.Fatalf("enable: %v, account %s", err, w.status())
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newPauseWorld(t)
			before(w)
			if name == "removed, the change on an older server" {
				changeOnOlderServer(w)
			} else {
				change(w)
			}
			for _, active := range []bool{true, false, true} {
				w.update("user.updated", active, "")
				if got := w.status(); got != "inactive" {
					t.Fatalf("active %t after the provider changed twice: account %s", active, got)
				}
			}
			if err := enable(w); err != nil || w.status() != "active" {
				t.Fatalf("enable: %v, account %s", err, w.status())
			}
			w.update("user.updated", false, "")
			w.update("user.updated", true, "")
			if got := w.status(); got != "active" {
				t.Errorf("removed and given back after an administrator enabled it: %s", got)
			}
		})
	}
}

// Whom SCIM ended, no activation gives back, whether the directory's removal came before or after it. Once
// SCIM made the account active again, the directory decides about its own removals as for anyone.
func TestAnActivationGivesNothingBackThatSCIMEnded(t *testing.T) {
	for _, c := range []struct {
		steps []string
		want  string
	}{
		{[]string{"revoke", "removal"}, "inactive"},
		{[]string{"removal", "revoke"}, "inactive"},
		{[]string{"update inactive", "removal"}, "inactive"},
		{[]string{"removal", "update inactive"}, "inactive"},
		{[]string{"create inactive", "removal"}, "inactive"},
		{[]string{"update inactive", "update active", "removal"}, "active"},
		{[]string{"removal"}, "active"},
	} {
		t.Run(strings.Join(c.steps, ", "), func(t *testing.T) {
			w := newPauseWorld(t)
			users, scope := w.s.store.Users(), store.SCIMScope{Issuer: w.alice.SSOIssuer, Providers: []string{"kysignon", "scim"}}
			for _, step := range c.steps {
				var err error
				switch what, status, _ := strings.Cut(step, " "); what {
				case "revoke":
					err = users.RevokeSCIMUser(t.Context(), scope, w.alice.ID)
				case "update":
					u, was := *w.alice, w.status()
					u.Status = status
					err = users.UpdateSCIMUser(t.Context(), scope, &u, u.Role, was)
				case "create":
					if _, err := rawSQL(t, w.s).Exec(`UPDATE users SET sso_subject = 'other' WHERE id = '` + w.alice.ID + `'`); err != nil {
						t.Fatal(err)
					}
					w.alice = &store.User{ID: "usr_new", Username: "new", Role: "user", Status: status, SSOProvider: "scim", SSOSubject: "alice", SSOIssuer: w.alice.SSOIssuer, OrgID: "org-a"}
					err = users.CreateUser(t.Context(), w.alice)
				case "removal":
					w.update("user.updated", false, "")
				}
				if err != nil {
					t.Fatalf("%s: %v", step, err)
				}
			}
			w.update("user.updated", true, "")
			if got := w.status(); got != c.want {
				t.Errorf("then an activation: account %s, want %s", got, c.want)
			}
		})
	}
}

// An account given back in an organisation that is stopped or gone is refused like everybody else there.
func TestAnActivationOpensNoStoppedOrg(t *testing.T) {
	w := newPauseWorld(t)
	w.update("user.updated", false, "")
	w.kyIdentitySays("suspended")
	w.s.SyncOrgs(t.Context())
	w.update("user.updated", true, "")
	r := ssoLoginAt(t, w.s, w.idp, "alice", "sid-suspended", w.clock())
	if ssoSession(r) != nil || r.Code != http.StatusForbidden {
		t.Errorf("sign-in to a suspended organisation: %d %s", r.Code, r.Body)
	}
	w.kyIdentitySays("deleted")
	w.s.SyncOrgs(t.Context())
	w.update("user.updated", false, "")
	w.update("user.updated", true, "")
	if r := ssoLoginAt(t, w.s, w.idp, "alice", "sid-deleted", w.clock()); ssoSession(r) != nil {
		t.Error("signed in to a deleted organisation")
	}
	if err := w.s.store.PurgeOrg(t.Context(), "org-staff", "org-a"); err != nil {
		t.Fatal(err)
	}
	w.update("user.updated", true, "")
	if _, err := w.s.store.Users().GetUserBySSO(t.Context(), "kysignon", "alice"); err == nil {
		t.Error("an activation brought back an account of a purged organisation")
	}
}

// Two servers get the two events at once, in either order of the events. Both servers agree on the newer
// one, and an activation that lost the race is applied when it is sent again.
func TestTwoServersAgreeOnTheNewerEvent(t *testing.T) {
	w := newPauseWorld(t)
	b := twin(t, w.s)
	base := time.Now().Truncate(time.Second).Add(-time.Minute)
	for i := range 20 {
		last := i%2 == 0 // the newer event is the activation
		older, newer := fmt.Sprintf("older-%d", i), fmt.Sprintf("newer-%d", i)
		w.versions[older], w.versions[newer] = 10*i+1, 10*i+2
		oldAt, newAt := base.Add(time.Duration(2*i)*time.Second), base.Add(time.Duration(2*i+1)*time.Second)
		bodies := [2]map[string]any{w.updateBody("org-a", older, !last, ""), w.updateBody("org-a", newer, last, "")}
		var codes [2]int
		var wg sync.WaitGroup
		wg.Go(func() { codes[0] = directoryEventAt(t.Context(), t, w.s, oldAt, "user.updated", older, bodies[0]) })
		wg.Go(func() { codes[1] = directoryEventAt(t.Context(), t, b, newAt, "user.updated", newer, bodies[1]) })
		wg.Wait()
		if codes != [2]int{204, 204} {
			t.Fatalf("round %d: %v", i, codes)
		}
		if got, want := w.status(), map[bool]string{true: "active", false: "inactive"}[last]; got != want {
			t.Fatalf("round %d: account %s, want %s", i, got, want)
		}
	}
}
