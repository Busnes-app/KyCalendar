package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store/migrations"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// tableClass is each table's class in the tenancy spec's Inventory
// (docs/superpowers/specs/2026-11-20-tenancy-design.md): o carries org_id, d is scoped through
// its parent, p is platform-wide and off is a business feature off in multi-tenant mode.
var tableClass = map[string]string{
	"orgs": "p", "org_usage_buckets": "o", "owner_usage": "d",
	"calendar_handoff": "d", "calendar_initial_key_setup": "d", "native_phone_writers": "d", // owned by the session
	"users": "o", "sessions": "d", "restored_sign_ins": "d", "mfa_challenges": "d", "device_pairings": "o",
	"groups": "o", "group_members": "o", "audit_records": "o", "server_settings": "p",
	"calendars": "o", "calendar_meta": "p", "calendar_objects": "o", "calendar_changes": "d",
	"calendar_grants": "o", "calendar_account_grants": "d", "calendar_subscriptions": "d",
	"app_passwords": "d", "mcp_events": "d",
	"scheduling_outbox": "o", "invitation_byte_budget": "o", "cancellation_reservations": "d",
	"sso_logouts": "p", "sso_subject_logouts": "p", "sso_ended_subjects": "p", // its org may be unknown here
	"native_session_tombstones": "p", // token hashes and account IDs only (native_signin_flows is notData, never copied)
	"video_meetings":            "d", "meeting_guests": "d", "presence_pushes": "d",
	"booking_types": "d", "bookings": "d",
	"resources": "off", "resource_groups": "off", "resource_approvers": "off", "resource_bookings": "off", "resource_busy": "off",
	"kypost_out_of_office": "d", "suite_group_calendars": "o",
	"task_areas": "d", "task_views": "d", "task_search": "d", "task_completions": "d", "task_goals": "d", "task_prefs": "d",
	"security_windows": "p", "spent_challenges": "p", "kypost_replay": "p",
	"account_keys": "d", "account_previous_keys": "d", "key_slots": "d", "calendar_keys": "d", "calendar_key_holders": "d", "pending_key_shares": "d", "worker_keys": "d",
	"group_keys": "d", "group_key_holders": "d", "calendar_group_key_holders": "d", "pending_group_member_shares": "d", "pending_calendar_group_shares": "d", "pending_calendar_account_shares": "d",
	"org_root_records": "d", "calendar_chain_records": "d", "group_chain_records": "d", "account_chain_records": "d",
	"revoked_devices": "d", "scheduling_inbox": "d",
}

// TestEveryTableIsClassified fails when a table has no tenancy class, when the org-owned
// tables and migration 37 disagree, or when an org-owned table would be copied before orgs.
func TestEveryTableIsClassified(t *testing.T) {
	t.Parallel()
	for _, table := range migrationTables {
		if _, ok := tableClass[table]; !ok {
			t.Errorf("%s has no tenancy class", table)
		}
	}
	for table := range tableClass {
		if !slices.Contains(migrationTables, table) {
			t.Errorf("%s is classified but not a table", table)
		}
	}
	var owned []string
	for table, class := range tableClass {
		if class == "o" && table != "org_usage_buckets" {
			owned = append(owned, table)
		}
	}
	want := slices.Clone(migrations.OrgOwnedTables)
	slices.Sort(owned)
	slices.Sort(want)
	if !slices.Equal(owned, want) {
		t.Errorf("org-owned tables %v, migration 37 gives org_id to %v", owned, want)
	}
	if migrationTables[0] != "orgs" {
		t.Errorf("orgs must be copied first, not %s", migrationTables[0])
	}
}

// eachDialect runs fn on a migrated SQLite store and, with KY_TEST_POSTGRES_DSN, a PostgreSQL one.
func eachDialect(t *testing.T, fn func(t *testing.T, s *SQLStore)) {
	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "x.db")
		testdb.SeedSQLite(t, path)
		st, err := openSQLite(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		fn(t, st.(*SQLStore))
	})
	t.Run("postgres", func(t *testing.T) {
		onPostgres(t)
		cfg := testdb.Migrated(t)
		st, err := openPostgres(context.Background(), cfg.DSN, 4, 1, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		fn(t, st.(*SQLStore))
	})
}

// TestOrgOwnedTablesHaveOrgID checks the catalog: every org-owned table has org_id, NOT NULL
// apart from audit_records, the immutability trigger, and the existence check (a SQLite trigger,
// a PostgreSQL foreign key).
func TestOrgOwnedTablesHaveOrgID(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		pg := s.driver == "postgres"
		for _, table := range migrations.OrgOwnedTables {
			var nullable bool
			var err error
			if pg {
				var yes string
				err = s.db.QueryRowContext(ctx, `SELECT is_nullable FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = 'org_id'`, table).Scan(&yes)
				nullable = yes == "YES"
			} else {
				var notNull int
				err = s.db.QueryRowContext(ctx, `SELECT "notnull" FROM pragma_table_info(?) WHERE name = 'org_id'`, table).Scan(&notNull)
				nullable = notNull == 0
			}
			if err != nil {
				t.Errorf("%s has no org_id: %v", table, err)
				continue
			}
			if nullable != (table == "audit_records") {
				t.Errorf("%s.org_id nullable = %v", table, nullable)
			}
			triggers := []string{table + "_org_fixed"}
			if !pg {
				triggers = append(triggers, table+"_org_exists")
			}
			for _, name := range triggers {
				var n int
				q := `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name = ?`
				if pg {
					q = `SELECT COUNT(*) FROM pg_trigger WHERE tgname = $1 AND tgrelid = to_regclass($2)`
				}
				args := []any{name}
				if pg {
					args = append(args, table)
				}
				if err := s.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil || n != 1 {
					t.Errorf("%s: trigger %s missing (%v)", table, name, err)
				}
			}
			if pg {
				var n int
				if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_constraint WHERE contype = 'f' AND conrelid = to_regclass($1) AND confrelid = to_regclass('orgs')`, table).Scan(&n); err != nil || n != 1 {
					t.Errorf("%s: %d foreign keys to orgs (%v)", table, n, err)
				}
			}
		}
	})
}

// TestOrgGuardsRefuseCrossOrgRows proves each guard refuses: an unknown org, a changed org, a
// calendar in another org than its owner, a membership, grant or object joining two orgs. It
// also proves org_usage follows writes and a cascaded calendar delete per org.
func TestOrgGuardsRefuseCrossOrgRows(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Now().UTC()
		exec := func(q string, args ...any) error {
			_, err := s.db.ExecContext(ctx, s.rebind(q), args...)
			return err
		}
		must := func(q string, args ...any) {
			t.Helper()
			if err := exec(q, args...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		refused := func(what, q string, args ...any) {
			t.Helper()
			// The refusal must come from an org guard, not some other constraint.
			if err := exec(q, args...); err == nil || !strings.Contains(err.Error(), "org") {
				t.Errorf("%s: %v, want an org refusal", what, err)
			}
		}
		const b = "org-b"
		must(`INSERT INTO orgs (id, status, seen_at) VALUES (?, 'active', `+strconv.FormatInt(time.Now().Unix(), 10)+`)`, b)
		must(`INSERT INTO org_usage_buckets (org_id, bucket, bytes) VALUES (?, 0, 0)`, b)
		must(`INSERT INTO users (id, username, created_at, updated_at) VALUES ('ua', 'a', ?, ?)`, now, now)
		must(`INSERT INTO users (id, username, created_at, updated_at, org_id) VALUES ('ub', 'b', ?, ?, ?)`, now, now, b)
		must(`INSERT INTO groups (id, display_name, created_at, updated_at) VALUES ('ga', 'A', ?, ?)`, now, now)
		must(`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, created_at) VALUES ('ca', 'user', 'ua', 's', 'A', ?)`, now)
		must(`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, created_at, org_id) VALUES ('cb', 'user', 'ub', 's', 'B', ?, ?)`, now, b)
		must(`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, created_at) VALUES ('cg', 'group', 'cg', 'g', 'G', ?)`, now)

		refused("an unknown org", `INSERT INTO users (id, username, created_at, updated_at, org_id) VALUES ('ux', 'x', ?, ?, 'nope')`, now, now)
		refused("an org change", `UPDATE users SET org_id = ? WHERE id = 'ua'`, b)
		refused("a calendar outside its owner's org", `INSERT INTO calendars (id, owner_kind, owner_id, slug, name, created_at) VALUES ('cx', 'user', 'ub', 'x', 'X', ?)`, now)
		refused("a membership across orgs", `INSERT INTO group_members (group_id, user_id) VALUES ('ga', 'ub')`)
		refused("a grant across orgs", `INSERT INTO calendar_grants (calendar_id, group_id, role, org_id) VALUES ('cb', 'ga', 'reader', ?)`, b)
		refused("an object outside its calendar's org", `INSERT INTO calendar_objects (calendar_id, name, uid, etag, data, first_start, modified_at, component, org_id) VALUES ('ca', 'x.ics', 'x', 'e', ?, 0, ?, 'VEVENT', ?)`, []byte("x"), now, b)

		data := []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n")
		must(`INSERT INTO calendar_objects (calendar_id, name, uid, etag, data, first_start, modified_at, component) VALUES ('ca', 'a.ics', 'a', 'e', ?, 0, ?, 'VEVENT')`, data, now)
		must(`INSERT INTO calendar_objects (calendar_id, name, uid, etag, data, first_start, modified_at, component, org_id) VALUES ('cb', 'b.ics', 'b', 'e', ?, 0, ?, 'VEVENT', ?)`, data, now, b)
		must(`UPDATE calendar_objects SET data = ? WHERE calendar_id = 'cb'`, append(data, 'x'))
		usage := func(org string) int64 {
			t.Helper()
			var n int64
			if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT bytes FROM org_usage WHERE org_id = ?`), org).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if a, bb := usage(migrations.DefaultOrgID), usage(b); a != int64(len(data)) || bb != int64(len(data)+1) {
			t.Errorf("org_usage: default %d, b %d", a, bb)
		}
		must(`DELETE FROM calendars WHERE id = 'cb'`) // cascades to its object
		if bb := usage(b); bb != 0 {
			t.Errorf("org_usage after a cascaded delete: %d", bb)
		}
		if err := checkUsage(ctx, s.db); err != nil {
			t.Error(err)
		}
	})
}

// TestOrgStoreAnswersOtherOrgsLikeMissing: through an org's handle, another org's user, group
// or calendar is ErrNotFound, the same answer as an ID that exists nowhere, and nothing is
// written. Suite-group members come only from the handle's org.
func TestOrgStoreAnswersOtherOrgsLikeMissing(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const b OrgID = "org-b"
		if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO orgs (id, status, seen_at) VALUES (?, 'active', `+strconv.FormatInt(time.Now().Unix(), 10)+`)`), b); err != nil {
			t.Fatal(err)
		}
		const binding = "kyidentity https://id.example"
		for _, u := range []*User{
			{ID: "ua", Username: "a", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "sa", SSOIssuer: binding},
			{ID: "ub", Username: "b", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "sb", SSOIssuer: binding, OrgID: b},
		} {
			if err := s.Users().CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
		}
		for _, g := range []*Group{{ID: "ga", DisplayName: "A"}, {ID: "gb", DisplayName: "B", OrgID: b}} {
			if err := s.Groups().CreateGroup(ctx, g); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Calendars().CreateCalendar(ctx, &Calendar{ID: "cg", OwnerKind: "group", OwnerID: "cg", Slug: "g", Name: "G"}, 0); err != nil {
			t.Fatal(err)
		}
		a, ob := s.Org(DefaultOrg), s.Org(b)
		if u, err := ob.GetUser(ctx, "ub"); err != nil || u.OrgID != b {
			t.Fatalf("own user: %+v %v", u, err)
		}
		for name, err := range map[string]error{
			"another org's user":         second(a.GetUser(ctx, "ub")),
			"a missing user":             second(a.GetUser(ctx, "nobody")),
			"another org's group":        second(a.GetGroup(ctx, "gb")),
			"a missing group":            second(a.GetGroup(ctx, "nothing")),
			"a member from another org":  a.AddGroupMember(ctx, "ga", "ub"),
			"a missing member":           a.AddGroupMember(ctx, "ga", "nobody"),
			"a grant to another org":     a.SetGrant(ctx, CalendarGrant{CalendarID: "cg", GroupID: "gb", Role: "reader"}),
			"a grant to a missing group": a.SetGrant(ctx, CalendarGrant{CalendarID: "cg", GroupID: "nothing", Role: "reader"}),
			"another org's calendar":     ob.SetGrant(ctx, CalendarGrant{CalendarID: "cg", GroupID: "gb", Role: "reader"}),
		} {
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("%s: %v, want ErrNotFound", name, err)
			}
		}
		var rows int
		if err := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM group_members) + (SELECT COUNT(*) FROM calendar_grants)`).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("refused writes left %d rows (%v)", rows, err)
		}

		scope := SCIMScope{Issuer: binding, Providers: []string{"kysignon"}}
		if _, err := ob.ReconcileSuiteGroup(ctx, scope, SuiteGroup{ID: "sg1", Name: "Family", Active: true, Subjects: []string{"sa", "sb"}}); err != nil {
			t.Fatal(err)
		}
		var members []string
		if err := func() error {
			r, err := s.db.QueryContext(ctx, s.rebind(`SELECT gm.user_id FROM group_members gm JOIN suite_group_calendars sgc ON sgc.group_id = gm.group_id WHERE sgc.suite_group_id = 'sg1' AND sgc.org_id = ?`), b)
			if err != nil {
				return err
			}
			defer r.Close()
			for r.Next() {
				var id string
				if err := r.Scan(&id); err != nil {
					return err
				}
				members = append(members, id)
			}
			return r.Err()
		}(); err != nil || !slices.Equal(members, []string{"ub"}) {
			t.Fatalf("suite group members %v (%v), want only ub", members, err)
		}
		// The same KyIdentity group reconciled into another org writes nothing.
		if _, err := a.ReconcileSuiteGroup(ctx, scope, SuiteGroup{ID: "sg1", Name: "Family", Active: true, Subjects: []string{"sa"}}); err == nil {
			t.Error("a suite group moved to another org")
		}
	})
}

func second[T any](_ T, err error) error { return err }

// TestNewRowsJoinTheirParentsOrg: a calendar, its objects, a feed's mirror, a queued message and
// the invite budget of another org's user carry that org, not the default.
func TestNewRowsJoinTheirParentsOrg(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const b = "org-b"
		if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO orgs (id, status, seen_at) VALUES (?, 'active', `+strconv.FormatInt(time.Now().Unix(), 10)+`)`), b); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO org_usage_buckets (org_id, bucket, bytes) VALUES (?, 0, 0)`), b); err != nil {
			t.Fatal(err)
		}
		if err := s.Users().CreateUser(ctx, &User{ID: "ub", Username: "b", Role: "user", Status: "active", SSOProvider: "local", OrgID: b}); err != nil {
			t.Fatal(err)
		}
		cs := s.Calendars()
		if err := cs.CreateCalendar(ctx, &Calendar{ID: "cb", OwnerKind: "user", OwnerID: "ub", Slug: "default", Name: "B"}, 0); err != nil {
			t.Fatal(err)
		}
		ics := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:t\r\nBEGIN:VEVENT\r\nUID:e1\r\nDTSTAMP:20261101T000000Z\r\nDTSTART:20261110T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
		plan := func([]byte) ([]byte, []*OutboxMessage, error) {
			return nil, []*OutboxMessage{{ID: "m1", DedupeKey: "d1", SenderID: "ub", Method: "REQUEST", Recipient: "mailto:x@example.com", Body: ics, CountInviteBytes: true}}, nil
		}
		if _, err := cs.PutObjectPlanned(ctx, &CalendarObject{CalendarID: "cb", Name: "e1.ics", Component: "VEVENT", UID: "e1", ETag: "1", Data: ics, WriterID: "ub"}, "", true, OwnerLimits{}, plan); err != nil {
			t.Fatal(err)
		}
		if err := cs.CreateSubscribedCalendar(ctx, &Calendar{ID: "fb", OwnerKind: "user", OwnerID: "ub", Slug: "feed", Name: "F"}, &Subscription{URLSealed: "x", URLHost: "example.com"}, 0, 0); err != nil {
			t.Fatal(err)
		}
		if err := cs.ReplaceSubscriptionObjects(ctx, "ub", "fb", []*CalendarObject{{CalendarID: "fb", Name: "f1.ics", Component: "VEVENT", UID: "f1", ETag: "1", Data: ics}}, OwnerLimits{}, "", nil); err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			`SELECT org_id FROM calendars WHERE id = 'cb'`,
			`SELECT org_id FROM calendars WHERE id = 'fb'`,
			`SELECT org_id FROM calendar_objects WHERE calendar_id = 'cb'`,
			`SELECT org_id FROM calendar_objects WHERE calendar_id = 'fb'`,
			`SELECT org_id FROM scheduling_outbox WHERE id = 'm1'`,
			`SELECT org_id FROM invitation_byte_budget WHERE sender_id = 'ub'`,
		} {
			var org string
			if err := s.db.QueryRowContext(ctx, q).Scan(&org); err != nil || org != b {
				t.Errorf("%s: %q %v", q, org, err)
			}
		}
	})
}

// TestCalendarUserIsScopedToTheOrg (tenancy spec D5): in multi-tenant mode a scheduling peer is
// an account in the org asked for, never one in another org. Without a tenancy_mode row the org
// still decides, so a lost row can never leak across orgs; single-tenant mode is unchanged.
func TestCalendarUserIsScopedToTheOrg(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const b OrgID = "org-b"
		if err := s.ApplyOrgs(ctx, "", []MirroredOrg{{ID: b, Status: "active", Revision: 1, Enabled: true, Quotas: "{}"}}, 1); err != nil {
			t.Fatal(err)
		}
		for _, u := range []*User{
			{ID: "ua", Username: "a", Email: "a@example.com", Role: "user", Status: "active", SSOProvider: "local"},
			{ID: "ub", Username: "b", Email: "b@example.com", Role: "user", Status: "active", SSOProvider: "local", OrgID: b},
		} {
			if err := s.Users().CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
		}
		peer := func(org OrgID, email string) string {
			u, err := s.Users().CalendarUser(ctx, org, email)
			if errors.Is(err, ErrNotFound) {
				return "-"
			} else if err != nil {
				t.Fatal(err)
			}
			return u.ID
		}
		check := func(mode string, want map[[2]string]string) {
			t.Helper()
			for k, id := range want {
				if got := peer(OrgID(k[0]), k[1]); got != id {
					t.Errorf("%s: CalendarUser(%s, %s) = %s, want %s", mode, k[0], k[1], got, id)
				}
			}
		}
		check("single", map[[2]string]string{{string(DefaultOrg), "a@example.com"}: "ua", {string(DefaultOrg), "b@example.com"}: "ub"})
		if err := s.Settings().SetSetting(ctx, TenancySetting, "multi"); err != nil {
			t.Fatal(err)
		}
		multi := map[[2]string]string{
			{string(DefaultOrg), "a@example.com"}: "ua", {string(DefaultOrg), "b@example.com"}: "-",
			{string(b), "b@example.com"}: "ub", {string(b), "a@example.com"}: "-", {"", "a@example.com"}: "-",
		}
		check("multi", multi)
		if err := s.Settings().DeleteSetting(ctx, TenancySetting); err != nil {
			t.Fatal(err)
		}
		check("no tenancy_mode", multi)
		if u, err := s.Users().EmailOwner(ctx, "b@example.com"); err != nil || u.ID != "ub" {
			t.Fatalf("own address without tenancy_mode: %+v %v", u, err)
		}
	})
}

// TestAuditRowsJoinTheirUsersOrg: an audit row joins the org of the user it names; one naming
// no user ("system", the installer) is a platform row, org_id NULL. A pairing takes its user's org.
func TestAuditRowsJoinTheirUsersOrg(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const b = "org-b"
		if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO orgs (id, status, seen_at) VALUES (?, 'active', `+strconv.FormatInt(time.Now().Unix(), 10)+`)`), b); err != nil {
			t.Fatal(err)
		}
		if err := s.Users().CreateUser(ctx, &User{ID: "ub", Username: "b", Role: "user", Status: "active", SSOProvider: "local", OrgID: b}); err != nil {
			t.Fatal(err)
		}
		for _, r := range []*AuditRecord{{UserID: "ub", Action: "t.user"}, {UserID: "system", Action: "t.system"}, {Action: "t.none"}} {
			if err := s.Audit().LogAudit(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Settings().SetSettingAudited(ctx, "t_key", "v", &AuditRecord{UserID: "ub", Action: "t.setting"}); err != nil {
			t.Fatal(err)
		}
		if err := s.Devices().CreatePairing(ctx, &DevicePairing{Secret: "pb", UserID: "ub", Status: "pending", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		for q, want := range map[string]string{
			`SELECT org_id FROM audit_records WHERE action = 't.user'`:    b,
			`SELECT org_id FROM audit_records WHERE action = 't.setting'`: b,
			`SELECT org_id FROM audit_records WHERE action = 't.system'`:  "NULL",
			`SELECT org_id FROM audit_records WHERE action = 't.none'`:    "NULL",
			`SELECT org_id FROM device_pairings WHERE secret = 'pb'`:      b,
		} {
			var org sql.NullString
			if err := s.db.QueryRowContext(ctx, q).Scan(&org); err != nil {
				t.Fatal(q, err)
			}
			if got := cmp.Or(org.String, "NULL"); got != want {
				t.Errorf("%s: %s, want %s", q, got, want)
			}
		}
	})
}

// PeerOrg names the account's org only in multi-tenant mode, and a lost mode row reads as
// multi-tenant (D10, fail closed).
func TestPeerOrgOnlyInMultiTenantMode(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		u := &User{OrgID: "org-a"}
		for _, c := range []struct{ mode, want string }{{"single", ""}, {"multi", "org-a"}, {"", "org-a"}} {
			q := `UPDATE server_settings SET value = ? WHERE key = ?`
			args := []any{c.mode, TenancySetting}
			if c.mode == "" {
				q, args = `DELETE FROM server_settings WHERE key = ?`, []any{TenancySetting}
			}
			if _, err := s.db.ExecContext(ctx, s.rebind(q), args...); err != nil {
				t.Fatal(err)
			}
			if got, err := PeerOrg(ctx, s, u); err != nil || got != c.want {
				t.Errorf("mode %q: %q %v, want %q", c.mode, got, err, c.want)
			}
		}
	})
}

// TestApplyOrgsMirrorsThePoll: a poll adds orgs with a usage row and records its cursor; a row
// never moves back in revision, a tombstone never serves again, the staff and default orgs are
// never touched, and an object written into a polled org grows its usage.
func TestApplyOrgsMirrorsThePoll(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const staff OrgID = "org-staff"
		if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO orgs (id, status, seen_at) VALUES (?, 'active', `+strconv.FormatInt(time.Now().Unix(), 10)+`)`), staff); err != nil {
			t.Fatal(err)
		}
		state := func(id OrgID) string {
			var status, quotas string
			var rev int64
			var enabled bool
			if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT status, revision, enabled, quotas_json FROM orgs WHERE id = ?`), id).Scan(&status, &rev, &enabled, &quotas); err != nil {
				return err.Error()
			}
			return fmt.Sprintf("%s %d %t %s", status, rev, enabled, quotas)
		}
		cursor := func() string {
			v, err := s.Settings().GetSettings(ctx, OrgsCursorSetting)
			if err != nil {
				t.Fatal(err)
			}
			return v[OrgsCursorSetting]
		}
		if err := s.ApplyOrgs(ctx, staff, []MirroredOrg{
			{ID: "org-a", Status: "active", Revision: 3, Enabled: true, Quotas: `{"max_bytes":100}`},
			{ID: "org-gone", Status: "deleted", Revision: 4, Quotas: `{}`},
			{ID: staff, Status: "suspended", Revision: 5, Quotas: `{}`},
			{ID: DefaultOrg, Status: "suspended", Revision: 5, Quotas: `{}`},
		}, 5); err != nil {
			t.Fatal(err)
		}
		if got := state("org-a"); got != `active 3 true {"max_bytes":100}` {
			t.Errorf("org-a: %s", got)
		}
		for _, id := range []OrgID{staff, DefaultOrg} {
			if got := state(id); got != "active 0 true {}" {
				t.Errorf("the poll changed %s: %s", id, got)
			}
		}
		if got := cursor(); got != "5" {
			t.Errorf("cursor %q", got)
		}
		if ok, err := s.OrgServes(ctx, "org-a"); err != nil || !ok {
			t.Fatalf("org-a serves: %t %v", ok, err)
		}

		// An older answer (another replica's slower poll) and a revived tombstone change nothing.
		if err := s.ApplyOrgs(ctx, staff, []MirroredOrg{
			{ID: "org-a", Status: "suspended", Revision: 2, Quotas: `{}`},
			{ID: "org-gone", Status: "active", Revision: 9, Enabled: true, Quotas: `{}`},
		}, 9); err != nil {
			t.Fatal(err)
		}
		if got := state("org-a"); got != `active 3 true {"max_bytes":100}` {
			t.Errorf("an older revision moved org-a: %s", got)
		}
		if got := state("org-gone"); got != "deleted 4 false {}" {
			t.Errorf("a tombstone changed: %s", got)
		}
		if err := s.ApplyOrgs(ctx, staff, []MirroredOrg{{ID: "org-a", Status: "suspended", Revision: 10, Enabled: true, Quotas: `{}`}}, 10); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.OrgServes(ctx, "org-a"); err != nil || ok || cursor() != "10" {
			t.Fatalf("suspended org-a serves: %t %v, cursor %s", ok, err, cursor())
		}

		if err := s.ApplyOrgs(ctx, staff, []MirroredOrg{{ID: "org-new", Status: "active", Revision: 11, Enabled: true, Quotas: `{}`}}, 11); err != nil {
			t.Fatal(err)
		}
		if err := s.Users().CreateUser(ctx, &User{ID: "un", Username: "n", Role: "user", Status: "active", SSOProvider: "local", OrgID: "org-new"}); err != nil {
			t.Fatal(err)
		}
		if err := s.Calendars().CreateCalendar(ctx, &Calendar{ID: "cn", OwnerKind: "user", OwnerID: "un", Slug: "default", Name: "N"}, 0); err != nil {
			t.Fatal(err)
		}
		ics := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:t\r\nBEGIN:VEVENT\r\nUID:e1\r\nDTSTAMP:20261101T000000Z\r\nDTSTART:20261110T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
		if _, err := s.Calendars().PutObjectPlanned(ctx, &CalendarObject{CalendarID: "cn", Name: "e1.ics", Component: "VEVENT", UID: "e1", ETag: "1", Data: ics, WriterID: "un"}, "", true, OwnerLimits{}, nil); err != nil {
			t.Fatal(err)
		}
		var bytes int64
		if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT bytes FROM org_usage WHERE org_id = ?`), "org-new").Scan(&bytes); err != nil || bytes != int64(len(ics)) {
			t.Fatalf("org-new usage %d (%v), want %d", bytes, err, len(ics))
		}
	})
}

// TestAnOrgThatStopsServingIsHeld: when a poll stops an org serving, its sessions end with a
// platform audit row and its app passwords stay; no worker picks its due outbox, feed, meeting
// or presence rows, and a resume picks them up again.
func TestAnOrgThatStopsServingIsHeld(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const b OrgID = "org-b"
		poll := func(status string, rev int64) {
			t.Helper()
			if err := s.ApplyOrgs(ctx, "org-staff", []MirroredOrg{{ID: b, Status: status, Revision: rev, Enabled: true, Quotas: `{}`}}, rev); err != nil {
				t.Fatal(err)
			}
		}
		poll("active", 1)
		u := &User{ID: "ub", Username: "b", Role: "user", Status: "active", SSOProvider: "local", OrgID: b}
		if err := s.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		cs := s.Calendars()
		if err := cs.CreateCalendar(ctx, &Calendar{ID: "cb", OwnerKind: "user", OwnerID: "ub", Slug: "default", Name: "B"}, 0); err != nil {
			t.Fatal(err)
		}
		ics := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:t\r\nBEGIN:VEVENT\r\nUID:e1\r\nDTSTAMP:20261101T000000Z\r\nDTSTART:20261110T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
		plan := func([]byte) ([]byte, []*OutboxMessage, error) {
			return nil, []*OutboxMessage{{ID: "m1", DedupeKey: "d1", SenderID: "ub", Method: "REQUEST", Recipient: "mailto:x@example.com", Body: ics}}, nil
		}
		if _, err := cs.PutObjectPlanned(ctx, &CalendarObject{CalendarID: "cb", Name: "e1.ics", Component: "VEVENT", UID: "e1", ETag: "1", Data: ics, WriterID: "ub"}, "", true, OwnerLimits{}, plan); err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(-time.Hour).UTC()
		if err := cs.CreateSubscribedCalendar(ctx, &Calendar{ID: "fb", OwnerKind: "user", OwnerID: "ub", Slug: "feed", Name: "F"}, &Subscription{URLSealed: "x", URLHost: "example.com", NextCheckAt: past}, 0, 0); err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			`INSERT INTO video_meetings (id, user_id, calendar_id, name, state, rev, done_rev, next_attempt_at, created_at) VALUES ('v1', 'ub', 'cb', 'e1.ics', 'open', 3, 2, ?, ?)`,
			`INSERT INTO presence_pushes (user_id, rev, done_rev, next_attempt_at) VALUES ('ub', 4, 1, ?)`,
		} {
			args := []any{past, past}[:strings.Count(q, "?")]
			if _, err := s.db.ExecContext(ctx, s.rebind(q), args...); err != nil {
				t.Fatal(err)
			}
		}
		now := time.Now().UTC()
		if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: "tok_b", UserID: "ub", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, u.Credentials()); err != nil {
			t.Fatal(err)
		}
		due := func() string {
			t.Helper()
			out, err1 := cs.DueOutbox(ctx, now, 10)
			subs, err2 := cs.DueSubscriptions(ctx, now, 10)
			meets, err3 := cs.DueMeetings(ctx, now, 10)
			pres, err4 := cs.DuePresence(ctx, now, 10)
			if err := errors.Join(err1, err2, err3, err4); err != nil {
				t.Fatal(err)
			}
			return fmt.Sprint(len(out), len(subs), len(meets), len(pres))
		}
		audits := func() string {
			var n int
			var org sql.NullString
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), MAX(org_id) FROM audit_records WHERE action = 'platform.org_stopped'`).Scan(&n, &org); err != nil {
				t.Fatal(err)
			}
			return fmt.Sprint(n, " ", org.Valid)
		}
		if got := due(); got != "1 1 1 1" {
			t.Fatalf("control: due %s", got)
		}

		poll("suspended", 2)
		if got := due(); got != "0 0 0 0" {
			t.Errorf("a suspended org's work is due: %s", got)
		}
		if _, err := s.Sessions().GetSession(ctx, "tok_b"); err != nil {
			t.Errorf("the suspension ended the session: %v", err)
		}
		if got := audits(); got != "1 false" {
			t.Errorf("platform.org_stopped rows (count, has org): %s", got)
		}
		poll("suspended", 3) // still stopped: nothing more to end
		if got := audits(); got != "1 false" {
			t.Errorf("a repeated suspension audited again: %s", got)
		}

		poll("active", 4)
		if got := due(); got != "1 1 1 1" {
			t.Errorf("a resumed org's work is not due: %s", got)
		}
		if got := audits(); got != "1 false" {
			t.Errorf("the resume audited a stop: %s", got)
		}

		// One paused person's work waits too.
		for status, want := range map[string]string{AccountPaused: "0 0 0 0", "active": "1 1 1 1"} {
			if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE users SET status = ? WHERE id = 'ub'`), status); err != nil {
				t.Fatal(err)
			}
			if got := due(); got != want {
				t.Errorf("%s: due %s, want %s", status, got, want)
			}
		}

		poll("deleted", 5)
		if _, err := s.Sessions().GetSession(ctx, "tok_b"); !errors.Is(err, ErrNotFound) {
			t.Errorf("the session outlived the deletion: %v", err)
		}
		if st, err := s.OrgState(ctx, b); err != nil || st != OrgDeleted {
			t.Errorf("a deleted org's state: %v %v", st, err)
		}
	})
}

// A customer org serves only while KyIdentity's answer for it is at most OrgFresh old. Only a
// listing that reached its end vouches for its orgs, and for every other; the default and staff orgs never age; and
// an org already stale that turns suspended still loses its sessions.
func TestAnOrgServesOnlyWhileItsAnswerIsFresh(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const staff OrgID = "org-staff"
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO orgs (id, status, seen_at) VALUES (?, 'active', ` + strconv.FormatInt(time.Now().Unix(), 10) + `)`, []any{staff}},
			{`INSERT INTO server_settings (key, value, updated_at) VALUES (?, ?, ?)`, []any{StaffOrgSetting, string(staff), time.Now().UTC()}},
		} {
			if _, err := s.db.ExecContext(ctx, s.rebind(q.sql), q.args...); err != nil {
				t.Fatal(err)
			}
		}
		poll := func(orgs []MirroredOrg, next int64) {
			t.Helper()
			if err := s.ApplyOrgs(ctx, staff, orgs, next); err != nil {
				t.Fatal(err)
			}
		}
		seenAgo := func(ago time.Duration) {
			t.Helper()
			if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE orgs SET seen_at = `+s.dbNow()+` - ?`), int64(ago.Seconds())); err != nil {
				t.Fatal(err)
			}
		}
		age := func() { t.Helper(); seenAgo(24*time.Hour + time.Second) }
		serving := func() string {
			t.Helper()
			ids, err := s.ServingOrgs(ctx)
			if err != nil {
				t.Fatal(err)
			}
			out := fmt.Sprint(ids)
			for _, id := range []OrgID{"org-a", "org-b"} {
				if ok, err := s.OrgServes(ctx, id); err != nil || ok != slices.Contains(ids, id) {
					t.Fatalf("OrgServes(%s) %t %v disagrees with %s", id, ok, err, out)
				}
			}
			return out
		}
		poll([]MirroredOrg{{ID: "org-a", Status: "active", Revision: 1, Enabled: true, Quotas: `{}`}}, 1)
		for _, u := range []*User{
			{ID: "ua", Username: "a", Role: "user", Status: "active", SSOProvider: "local", OrgID: "org-a"},
			{ID: "ud", Username: "d", Role: "user", Status: "active", SSOProvider: "local", OrgID: DefaultOrg},
		} {
			if err := s.Users().CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
		}
		active := func(id string) bool {
			t.Helper()
			u, err := s.Users().GetUserByID(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			return u.OrgActive
		}
		want := fmt.Sprint([]OrgID{DefaultOrg, "org-a", staff})
		if got := serving(); got != want || !active("ua") {
			t.Fatalf("control: serving %s, ua active %t", got, active("ua"))
		}

		// The limit is 24 hours, spelled out here so a change of OrgFresh shows.
		seenAgo(24*time.Hour - time.Minute)
		if got := serving(); got != want || !active("ua") {
			t.Errorf("a minute inside 24 hours: serving %s, ua active %t", got, active("ua"))
		}

		age()
		if got := serving(); got != fmt.Sprint([]OrgID{DefaultOrg, staff}) || active("ua") || !active("ud") {
			t.Errorf("past OrgFresh: serving %s, ua active %t, ud active %t", got, active("ua"), active("ud"))
		}
		// Up to 5 minutes ahead (the database's clock stepped back) still counts; further is no proof.
		seenAgo(-5 * time.Minute)
		if got := serving(); got != want || !active("ua") {
			t.Errorf("5 minutes ahead: serving %s, ua active %t", got, active("ua"))
		}
		seenAgo(-6 * time.Minute)
		if got := serving(); got != fmt.Sprint([]OrgID{DefaultOrg, staff}) || active("ua") || !active("ud") {
			t.Errorf("6 minutes ahead: serving %s, ua active %t, ud active %t", got, active("ua"), active("ud"))
		}
		if st, err := s.OrgState(ctx, "org-a"); err != nil || st != OrgUnknown {
			t.Errorf("6 minutes ahead: state %d %v, want unknown", st, err)
		}
		poll(nil, 1) // an empty answer that reached the end vouches for org-a
		if got := serving(); got != want || !active("ua") {
			t.Errorf("after an empty complete poll: serving %s, ua active %t", got, active("ua"))
		}

		// A listing cut short (cursor below its last revision) vouches for no org yet, not even one it
		// listed: the rest may say more about it.
		age()
		poll([]MirroredOrg{{ID: "org-b", Status: "active", Revision: 5, Enabled: true, Quotas: `{}`}}, 4)
		if got := serving(); got != fmt.Sprint([]OrgID{DefaultOrg, staff}) {
			t.Errorf("after a partial poll: serving %s", got)
		}
		if st, err := s.OrgState(ctx, "org-b"); err != nil || st != OrgUnknown {
			t.Errorf("an org of a partial poll: state %d %v, want unknown", st, err)
		}

		now := time.Now().UTC()
		u, _ := s.Users().GetUserByID(ctx, "ua")
		if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: "tok_a", UserID: "ua", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, u.Credentials()); err != nil {
			t.Fatal(err)
		}
		poll([]MirroredOrg{{ID: "org-a", Status: "suspended", Revision: 6, Enabled: true, Quotas: `{}`}}, 6)
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE user_id = 'ua'`).Scan(&n); err != nil || n != 1 {
			t.Errorf("a stale org that turned suspended kept %d sessions, want its 1 (%v)", n, err)
		}
		if st, err := s.OrgState(ctx, "org-a"); err != nil || st != OrgStopped {
			t.Errorf("a stale org that turned suspended: state %d %v, want stopped", st, err)
		}
	})
}

// Cells (tenancy spec, C5): with ServeCells set, an org serves only when its mirrored
// home_region is one of them, the staff org always; a poll that moves an org to another cell
// stops it with its sessions, as a suspension does; export_only follows the same rule; nil
// cells (single-tenant) check none.
func TestCellsDecideWhichOrgsServe(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const staff OrgID = "org-staff"
		if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO orgs (id, status, seen_at) VALUES (?, 'active', `+strconv.FormatInt(time.Now().Unix(), 10)+`)`), staff); err != nil {
			t.Fatal(err)
		}
		if err := s.Settings().SetSetting(ctx, StaffOrgSetting, string(staff)); err != nil {
			t.Fatal(err)
		}
		poll := func(rev int64, orgs ...MirroredOrg) {
			t.Helper()
			if err := s.ApplyOrgs(ctx, staff, orgs, rev); err != nil {
				t.Fatal(err)
			}
		}
		org := func(id OrgID, status, region string, rev int64) MirroredOrg {
			return MirroredOrg{ID: id, Status: status, Revision: rev, Enabled: true, Quotas: `{}`, HomeRegion: region}
		}
		poll(4, org("org-here", "active", "us-east-2", 1), org("org-there", "active", "us-east-1", 2),
			org("org-none", "active", "", 3), org("org-leaving", "deletion_scheduled", "us-east-2", 4))
		serving := func() string {
			t.Helper()
			ids, err := s.ServingOrgs(ctx)
			if err != nil {
				t.Fatal(err)
			}
			return fmt.Sprint(ids)
		}
		if got := serving(); got != "[00000000-0000-0000-0000-000000000001 org-here org-none org-staff org-there]" {
			t.Fatalf("no cells: %s", got)
		}
		if err := s.ServeCells([]string{"us-east-2", "us-east-3"}); err != nil {
			t.Fatal(err)
		}
		if got := serving(); got != "[org-here org-staff]" {
			t.Fatalf("cells us-east-2,3: %s", got)
		}
		for id, want := range map[OrgID]bool{"org-here": true, "org-there": false, "org-none": false, staff: true, DefaultOrg: false} {
			if ok, err := s.OrgServes(ctx, id); err != nil || ok != want {
				t.Errorf("%s serves: %t %v, want %t", id, ok, err, want)
			}
		}
		if st, err := s.OrgExportable(ctx, "org-leaving"); err != nil || st != OrgServing {
			t.Errorf("a served cell's org is not exportable: %d %v", st, err)
		}

		// A move away (C4 forbids it at launch; KyIdentity's record still wins) stops the org and keeps its sessions.
		u := &User{ID: "uh", Username: "h", Role: "user", Status: "active", SSOProvider: "local", OrgID: "org-here"}
		if err := s.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: "tok_h", UserID: "uh", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, u.Credentials()); err != nil {
			t.Fatal(err)
		}
		poll(6, org("org-here", "active", "us-east-1", 5), org("org-leaving", "deletion_scheduled", "us-east-1", 6))
		var sessions, audits int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE user_id = 'uh'`).Scan(&sessions); err != nil {
			t.Fatal(err)
		}
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_records WHERE action = 'platform.org_stopped' AND resource = 'org:org-here'`).Scan(&audits); err != nil {
			t.Fatal(err)
		}
		if got := serving(); got != "[org-staff]" || sessions != 1 || audits != 1 {
			t.Fatalf("after the move: serving %s, %d sessions, %d audit rows", got, sessions, audits)
		}
		if st, err := s.OrgExportable(ctx, "org-leaving"); err != nil || st != OrgStopped {
			t.Errorf("another cell's org is exportable: %d %v", st, err)
		}
		if err := s.ServeCells([]string{"us-east-2", "US-East"}); err == nil {
			t.Error("a cell that is not a slug was accepted")
		}
	})
}

// D1 at a server start: a fresh database records multi-tenant mode, its staff org (written
// active and enabled) and its storage cell; a start naming another staff org, cells without
// the storage cell, or single-tenant mode is refused; a single-tenant database with accounts
// never turns multi-tenant.
func TestRecordTenancy(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		cells := []string{"us-east-2", "us-east-3"}
		if err := s.RecordTenancy(ctx, false, "", nil); err != nil {
			t.Fatalf("single on a fresh database: %v", err)
		}
		if err := s.RecordTenancy(ctx, true, "org-staff", cells); err != nil {
			t.Fatal(err)
		}
		ten, err := s.Tenancy(ctx)
		if err != nil || !ten.Multi || ten.Staff != "org-staff" || ten.Cell != "us-east-2" {
			t.Fatalf("recorded %+v %v", ten, err)
		}
		if ok, err := s.OrgServes(ctx, "org-staff"); err != nil || !ok {
			t.Fatalf("staff org serves: %t %v", ok, err)
		}
		// Only configuration writes the staff org: a start makes it active and enabled again.
		if _, err := s.db.ExecContext(ctx, `UPDATE orgs SET status = 'suspended', enabled = FALSE WHERE id = 'org-staff'`); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordTenancy(ctx, true, "org-staff", []string{"us-east-3", "us-east-2", "us-east-9"}); err != nil {
			t.Fatalf("the same settings, cells reordered and added: %v", err)
		}
		if ok, err := s.OrgServes(ctx, "org-staff"); err != nil || !ok {
			t.Fatalf("staff org serves after a start: %t %v", ok, err)
		}
		for name, err := range map[string]error{
			"another staff org":       s.RecordTenancy(ctx, true, "org-other", cells),
			"without the stored cell": s.RecordTenancy(ctx, true, "org-staff", []string{"us-east-3"}),
			"single":                  s.RecordTenancy(ctx, false, "", nil),
		} {
			if !errors.Is(err, ErrTenancyChanged) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		if err := s.Users().CreateUser(ctx, &User{ID: "u1", Username: "admin", Role: "admin", Status: "active", SSOProvider: "local"}); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordTenancy(ctx, true, "org-staff", []string{"us-east-2"}); !errors.Is(err, ErrTenancyChanged) {
			t.Fatalf("a single-tenant install with accounts turned multi: %v", err)
		}
		if ten, _ := s.Tenancy(ctx); ten.Multi {
			t.Fatal("the refused start changed the mode")
		}
	})
}

// OrgState tells an org KyIdentity stopped from one whose state is unknown. An answer that
// serves but is older than OrgFresh, or a restore's 'stale' row, is OrgUnknown; a stopping answer
// is OrgStopped however old; another cell stops whatever the age; the staff org never ages.
// Every user row carries the same state.
func TestOrgStateTellsStoppedFromUnknown(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const staff OrgID = "org-staff"
		old := time.Now().Unix() - int64(OrgFresh.Seconds()) - 1
		for _, r := range []struct {
			id, status, region string
			enabled            bool
			seen               int64
		}{
			{"org-fresh", "active", "us-east-2", true, time.Now().Unix()},
			{"org-old", "active", "us-east-2", true, old},
			{"org-old-off", "active", "us-east-2", false, old},
			{"org-old-suspended", "suspended", "us-east-2", true, old},
			{"org-old-elsewhere", "active", "us-east-1", true, old},
			{"org-restored", "stale", "us-east-2", true, time.Now().Unix()},
			{"org-leaving", "deletion_scheduled", "us-east-2", true, time.Now().Unix()},
			{"org-old-leaving", "deletion_scheduled", "us-east-2", true, old},
			{"org-ahead-leaving", "deletion_scheduled", "us-east-2", true, time.Now().Add(6 * time.Minute).Unix()},
			{string(staff), "active", "", true, old},
			{"org-unpaid", "suspended", "us-east-2", true, time.Now().Unix()},
			{"org-old-unpaid", "suspended", "us-east-2", true, old},
			{"org-unpaid-off", "suspended", "us-east-2", false, time.Now().Unix()},
			{"org-unpaid-elsewhere", "suspended", "us-east-1", true, time.Now().Unix()},
			{"org-abused", "suspended", "us-east-2", true, time.Now().Unix()},
			{"org-unpaid-paid", "active", "us-east-2", true, time.Now().Unix()},
			{"org-unpaid-gone", "deleted", "us-east-2", true, time.Now().Unix()},
			{"org-unpaid-before", "suspended", "us-east-2", true, time.Now().Unix()},
			{"org-unanswered", "suspended", "us-east-2", true, time.Now().Unix()},
		} {
			revision, export := 7, 0
			switch {
			case r.id == "org-unanswered":
				revision = 0
			case r.id == "org-unpaid-before": // an answer since then, written by a server that knows no export
				export = 6
			case strings.Contains(r.id, "unpaid"):
				export = 7
			}
			if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO orgs (id, status, enabled, seen_at, home_region, revision, export_revision) VALUES (?, ?, ?, ?, ?, ?, ?)`), r.id, r.status, r.enabled, r.seen, r.region, revision, export); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Settings().SetSetting(ctx, StaffOrgSetting, string(staff)); err != nil {
			t.Fatal(err)
		}
		if err := s.ServeCells([]string{"us-east-2"}); err != nil {
			t.Fatal(err)
		}
		want := map[OrgID]OrgState{
			"org-fresh": OrgServing, "org-old": OrgUnknown, "org-old-off": OrgStopped, "org-old-suspended": OrgStopped,
			"org-old-elsewhere": OrgStopped, "org-restored": OrgUnknown, "org-leaving": OrgStopped, "org-old-leaving": OrgStopped, "org-unpaid": OrgStopped,
			"org-missing": OrgStopped, staff: OrgServing,
		}
		now := time.Now().UTC()
		for id, w := range want {
			if got, err := s.OrgState(ctx, id); err != nil || got != w {
				t.Errorf("OrgState(%s) = %d %v, want %d", id, got, err, w)
			}
			if id == "org-missing" {
				continue
			}
			u := &User{ID: "u-" + string(id), Username: "u-" + string(id), Role: "user", Status: "active", SSOProvider: "local", OrgID: id}
			if err := s.Users().CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
			if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: "tok-" + string(id), UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, u.Credentials()); err != nil {
				t.Fatal(err)
			}
			got, err := s.Users().GetUserByID(ctx, u.ID)
			if err != nil {
				t.Fatal(err)
			}
			_, joined, _, err := s.GetSessionWithUser(ctx, "tok-"+string(id))
			if err != nil {
				t.Fatal(err)
			}
			for how, u := range map[string]*User{"by ID": got, "with its session": joined} {
				if u.OrgActive != (w == OrgServing) || u.OrgUnknown != (w == OrgUnknown) {
					t.Errorf("user of %s %s: active %t unknown %t, want state %d", id, how, u.OrgActive, u.OrgUnknown, w)
				}
			}
		}
		for id, w := range map[OrgID]OrgState{"org-leaving": OrgServing, "org-old-leaving": OrgUnknown, "org-ahead-leaving": OrgUnknown, "org-restored": OrgUnknown, "org-fresh": OrgStopped, "org-old": OrgStopped,
			"org-unpaid": OrgServing, "org-old-unpaid": OrgUnknown, "org-unpaid-off": OrgStopped, "org-unpaid-elsewhere": OrgStopped,
			"org-abused": OrgStopped, "org-unpaid-paid": OrgStopped, "org-unpaid-gone": OrgStopped, "org-unpaid-before": OrgStopped, "org-unanswered": OrgStopped} {
			if got, err := s.OrgExportable(ctx, id); err != nil || got != w {
				t.Errorf("OrgExportable(%s) = %d %v, want %d", id, got, err, w)
			}
		}
	})
}

// The export belongs to the answer that allowed it: an answer written by a server from before the export
// existed closes it, and an org that serves again ends the sign-ins made for one, also if it stops once
// more before they are used.
func TestTheExportEndsWithItsAnswer(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const id OrgID = "org-a"
		says := func(status string, rev int64, export bool) {
			t.Helper()
			if err := s.ApplyOrgs(ctx, "org-staff", []MirroredOrg{{ID: id, Status: status, Revision: rev, Enabled: true, Quotas: `{}`, Export: export}}, rev); err != nil {
				t.Fatal(err)
			}
		}
		exportable := func(when string, want OrgState) {
			t.Helper()
			if got, err := s.OrgExportable(ctx, id); err != nil || got != want {
				t.Fatalf("%s: %d %v, want %d", when, got, err, want)
			}
		}
		leaving := func(want bool) {
			t.Helper()
			if got, err := s.OrgLeaving(ctx, id); err != nil || got != want {
				t.Fatalf("leaving %t %v, want %t", got, err, want)
			}
		}
		says("suspended", 3, true)
		exportable("paused with the export", OrgServing)
		leaving(false)
		// As the statement before migration 68 writes it.
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE orgs SET status = 'suspended', revision = 4 WHERE id = ?`), id); err != nil {
			t.Fatal(err)
		}
		exportable("a newer answer from an older server", OrgStopped)
		says("suspended", 4, true)
		exportable("the same answer, read again", OrgServing)
		says("suspended", 3, true)
		exportable("an answer from before", OrgServing)

		u := &User{ID: "u1", Username: "u1", Role: "user", Status: "active", SSOProvider: "local", OrgID: id}
		if err := s.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		sessions := func(want string) {
			t.Helper()
			rows, err := s.db.QueryContext(ctx, `SELECT token_hash FROM sessions ORDER BY token_hash`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var got []string
			for rows.Next() {
				var h string
				if err := rows.Scan(&h); err != nil {
					t.Fatal(err)
				}
				got = append(got, h)
			}
			if err := rows.Err(); err != nil || fmt.Sprint(got) != want {
				t.Fatalf("sessions %v %v, want %s", got, err, want)
			}
		}
		for token, export := range map[string]bool{"export": true, "ordinary": false} {
			if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: token, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(time.Hour), ExportOnly: export}, u.Credentials()); err != nil {
				t.Fatal(err)
			}
		}
		says("suspended", 5, false)
		says("deletion_scheduled", 6, false)
		leaving(true)
		says("active", 4, false) // too late to count
		sessions("[export ordinary]")
		says("active", 7, false)
		says("deletion_scheduled", 8, false)
		sessions("[ordinary]")
	})
}

// The readiness answer warns long before OrgFresh runs out: late is five minutes without a poll that
// reached the end, by the database's clock, or no such poll ever. A restore forgets the last one.
func TestOrgsSyncIsLateAfterFiveMinutes(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		late := func(when string, want bool) {
			t.Helper()
			if got, err := s.OrgsSyncLate(ctx); err != nil || got != want {
				t.Errorf("%s: late %t (%v), want %t", when, got, err, want)
			}
		}
		poll := func(next int64, orgs ...MirroredOrg) {
			t.Helper()
			if err := s.ApplyOrgs(ctx, "org-staff", orgs, next); err != nil {
				t.Fatal(err)
			}
		}
		ago := func(d time.Duration) {
			t.Helper()
			if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE server_settings SET value = CAST(`+s.dbNow()+` - `+strconv.Itoa(int(d.Seconds()))+` AS TEXT) WHERE key = ?`), orgsSyncedSetting); err != nil {
				t.Fatal(err)
			}
		}
		late("never", true)
		poll(4, MirroredOrg{ID: "org-a", Status: "active", Revision: 5, Enabled: true, Quotas: `{}`})
		late("a listing cut short", true)
		poll(5)
		late("fresh, and nothing had changed", false)
		ago(5*time.Minute - 10*time.Second)
		late("almost five minutes", false)
		ago(5*time.Minute + time.Second)
		late("more than five minutes", true)
		poll(4, MirroredOrg{ID: "org-a", Status: "active", Revision: 5, Enabled: true, Quotas: `{}`})
		late("a listing cut short after it", true)
		ago(-6 * time.Minute)
		late("a time ahead", true)
		poll(6, MirroredOrg{ID: "org-a", Status: "active", Revision: 6, Enabled: true, Quotas: `{}`})
		late("fresh again", false)
		if err := s.ResetAfterRestore(ctx); err != nil {
			t.Fatal(err)
		}
		late("after a restore", true)
	})
}
