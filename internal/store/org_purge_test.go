package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// refs counts, per table, the rows any text column of which holds one of ids. orgs is left
// out: a purged org keeps its row as a tombstone.
func refs(t *testing.T, s *SQLStore, ids []string) map[string]int {
	t.Helper()
	ctx := context.Background()
	in := "'" + strings.Join(ids, "','") + "'"
	out := map[string]int{}
	for _, table := range migrationTables {
		if table == "orgs" {
			continue
		}
		rows, err := s.db.QueryContext(ctx, "SELECT * FROM "+table+" WHERE 1 = 0")
		if err != nil {
			t.Fatal(err)
		}
		types, err := rows.ColumnTypes()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
		var conds []string
		for _, ct := range types {
			if name := strings.ToUpper(ct.DatabaseTypeName()); strings.Contains(name, "TEXT") || strings.Contains(name, "CHAR") {
				conds = append(conds, ct.Name()+" IN ("+in+")")
			}
		}
		if len(conds) == 0 {
			continue
		}
		var n int
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE "+strings.Join(conds, " OR ")).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			out[table] = n
		}
	}
	return out
}

func values(t *testing.T, s *SQLStore, q string, args ...any) []string {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), s.rebind(q), args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

// purgeWorld is the round-trip fixture (a row in every table, all in the default org, which
// is purged here through the unguarded purgeOrg) beside org-a, which must survive. Both orgs'
// accounts have logout fences for the same subject under different issuers.
func purgeWorld(t *testing.T, s *SQLStore) (gone, kept []string) {
	t.Helper()
	ctx := context.Background()
	for _, f := range fixture {
		if _, err := s.db.ExecContext(ctx, s.rebind(f.sql), f.args...); err != nil {
			t.Fatalf("%s: %v", f.sql, err)
		}
	}
	for _, q := range []string{
		`UPDATE users SET sso_subject = 'sub-1' WHERE id = 'u1'`,
		`INSERT INTO sso_subject_logouts (issuer, subject, cutoff, expires_at) VALUES ('kyidentity https://id.example', 'sub-1', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO orgs (id, status, seen_at) VALUES ('org-a', 'active', ` + strconv.FormatInt(time.Now().Unix(), 10) + `)`,
		`INSERT INTO org_usage_buckets (org_id, bucket, bytes) VALUES ('org-a', 0, 0)`,
		`INSERT INTO users (id, username, sso_provider, sso_subject, sso_issuer, created_at, updated_at, org_id) VALUES ('ua', 'a', 'kysignon', 'sub-1', 'kyidentity https://other.example', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 'org-a')`,
		`INSERT INTO sso_subject_logouts (issuer, subject, cutoff, expires_at) VALUES ('kyidentity https://other.example', 'sub-1', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO sso_ended_subjects (issuer, subject, org_id, state, revision, signed) VALUES ('kyidentity https://id.example', 'gone-a', 'org-a', 1, 1, 1)`,
		// Kept without an org, and under another one, of two people of the org that is purged.
		`INSERT INTO sso_ended_subjects (issuer, subject, org_id, state, revision, signed) VALUES ('kyidentity https://id.example', 'sub-1', '', 2, 1, 1), ('kyidentity https://id.example', 'sub-off', 'org-x', 2, 1, 1)`,
		`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, created_at, org_id) VALUES ('ca', 'user', 'ua', 'default', 'A', CURRENT_TIMESTAMP, 'org-a')`,
		`INSERT INTO calendar_objects (calendar_id, name, uid, etag, data, first_start, modified_at, component, org_id) VALUES ('ca', 'x.ics', 'uid-x', 'e', 'BEGIN:VCALENDAR', 1, CURRENT_TIMESTAMP, 'VEVENT', 'org-a')`,
		`INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES ('sa', 'ua', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO groups (id, display_name, created_at, updated_at, org_id) VALUES ('ga', 'A team', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 'org-a')`,
		`INSERT INTO users (id, username, status, sso_provider, sso_subject, sso_issuer, created_at, updated_at, org_id) VALUES ('u-off', 'off', 'inactive', 'kysignon', 'sub-off', 'kyidentity https://id.example', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '` + string(DefaultOrg) + `')`,
		// Phones: one of each org signed out before the purge, one still signed in, and those of someone
		// disabled before.
		`INSERT INTO sessions (token_hash, user_id, created_at, expires_at, hard_expires_at, native) VALUES ('phone-out', 'u1', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, TRUE), ('phone-in', 'u1', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, TRUE), ('phone-a', 'ua', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, TRUE),
('off-out', 'u-off', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, TRUE), ('off-in', 'u-off', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, TRUE)`,
		`UPDATE sessions SET sid_hash = user_id, device_id = user_id WHERE native`, // stand for the login and the device
		`DELETE FROM sessions WHERE token_hash IN ('phone-out', 'phone-a', 'off-out')`,
	} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	org := string(DefaultOrg)
	gone = append([]string{org}, values(t, s, `SELECT id FROM users WHERE org_id = ?`, org)...)
	gone = append(gone, values(t, s, `SELECT id FROM calendars WHERE org_id = ?`, org)...)
	gone = append(gone, values(t, s, `SELECT id FROM groups WHERE org_id = ?`, org)...)
	if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE video_meetings SET state = 'closed', done_rev = rev WHERE id = 'v1'`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE orgs SET status = 'deleted' WHERE id = ?`), org); err != nil {
		t.Fatal(err)
	}
	return gone, []string{"org-a", "ua", "ca", "ga"}
}

// TestPurgeLeavesNothingOfTheOrg is the tenancy spec's purge test: after a purge cut short
// between batches and run again, no row in any table names the org, its accounts, calendars
// or groups; the other org's rows are untouched; the tombstone stays, marked purged, with the
// started and deleted audit rows; a second run changes nothing.
func TestPurgeLeavesNothingOfTheOrg(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		defer func(r int, b int64) { purgeBatchRows, purgeBatchBytes = r, b }(purgeBatchRows, purgeBatchBytes)
		purgeBatchRows = 1
		gone, kept := purgeWorld(t, s)
		before := refs(t, s, kept)
		if got := refs(t, s, gone); got["calendar_objects"] != 2 || len(got) < 20 {
			t.Fatalf("control: the fixture's org has %v", got)
		}

		ends := func(when string) {
			t.Helper()
			for tok, want := range map[string]NativeSessionEnd{"phone-out": NativeSessionRevoked, "phone-in": NativeSessionRevoked, "phone-a": NativeSessionRevoked, "off-out": NativeAccountEnded, "off-in": NativeAccountEnded} {
				if when == "before" && strings.HasSuffix(tok, "-in") {
					continue // still a session
				}
				if end, err := s.Sessions().NativeSessionEnded(ctx, tok, time.Now()); err != nil || end != want {
					t.Errorf("%s the purge: %s: %v %v, want %v", when, tok, end, err, want)
				}
			}
		}
		ends("before")

		// One batch, then a crash: the next run finishes.
		if n, err := s.purgeObjectBatch(ctx, DefaultOrg); err != nil || n != 1 {
			t.Fatalf("first batch: %d %v", n, err)
		}
		if got := refs(t, s, gone)["calendar_objects"]; got != 1 {
			t.Fatalf("after one batch of one: %d objects", got)
		}
		if err := s.purgeOrg(ctx, DefaultOrg); err != nil {
			t.Fatal(err)
		}
		if got := refs(t, s, gone); len(got) != 0 {
			t.Errorf("rows naming the purged org remain: %v", got)
		}
		if got := fmt.Sprint(values(t, s, `SELECT subject FROM sso_ended_subjects`)); got != "[gone-a]" {
			t.Errorf("removals kept: %s", got)
		}
		if got := refs(t, s, kept); fmt.Sprint(got) != fmt.Sprint(before) {
			t.Errorf("the other org's rows changed: %v, were %v", got, before)
		}
		// A phone that asks only now gets the answer it would have had before, though nothing names it.
		ends("after")
		if got := values(t, s, `SELECT issuer FROM sso_subject_logouts WHERE subject = 'sub-1'`); fmt.Sprint(got) != "[kyidentity https://other.example]" {
			t.Errorf("logout fences left: %v", got)
		}
		var status string
		var purged sql.NullInt64
		if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT status, purged_at FROM orgs WHERE id = ?`), DefaultOrg).Scan(&status, &purged); err != nil || status != "deleted" || !purged.Valid {
			t.Fatalf("tombstone: %s %v %v", status, purged, err)
		}
		audit := func() string {
			return fmt.Sprint(values(t, s, `SELECT action FROM audit_records WHERE action LIKE 'platform.org_%' AND org_id IS NULL ORDER BY id`))
		}
		if got := audit(); got != "[platform.org_purge_started platform.org_deleted]" {
			t.Errorf("platform audit %s", got)
		}
		if err := s.purgeOrg(ctx, DefaultOrg); err != nil {
			t.Fatal(err)
		}
		if got := audit(); got != "[platform.org_purge_started platform.org_deleted]" {
			t.Errorf("a second run audited again: %s", got)
		}
		// KyIdentity goes on listing a deleted org, for which the default org can't stand: no listing names it.
		if _, err := s.db.ExecContext(ctx, `UPDATE orgs SET status = 'deleted' WHERE id = 'org-a'`); err != nil {
			t.Fatal(err)
		}
		if err := s.purgeOrg(ctx, "org-a"); err != nil {
			t.Fatal(err)
		}
		left := fmt.Sprint(refs(t, s, kept))
		if err := s.ApplyOrgs(ctx, "org-staff", []MirroredOrg{{ID: "org-a", Status: "deleted", Revision: 9, Quotas: "{}"}, {ID: "org-new", Status: "active", Revision: 10, Quotas: "{}"}}, 10); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(refs(t, s, kept)); got != left || left != "map[]" {
			t.Errorf("rows of the purged org after a listing: %s, before it: %s", got, left)
		}
		if got := refs(t, s, []string{"org-new"}); got["org_usage_buckets"] != 1 {
			t.Errorf("a new org of the same listing has %v", got)
		}
	})
}

// A batch stops at its byte bound, and the purge refuses without its audit row (fail closed),
// any org that is not deleted, and the staff and default orgs.
func TestPurgeIsBoundedAndFailsClosed(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		defer func(r int, b int64) { purgeBatchRows, purgeBatchBytes = r, b }(purgeBatchRows, purgeBatchBytes)
		purgeBatchBytes = 1
		gone, _ := purgeWorld(t, s)
		if n, err := s.purgeObjectBatch(ctx, DefaultOrg); err != nil || n != 1 {
			t.Fatalf("a batch past its byte bound: %d %v", n, err)
		}
		for _, org := range []OrgID{DefaultOrg, "org-staff"} {
			if err := s.PurgeOrg(ctx, "org-staff", org); !errors.Is(err, ErrNotPurgeable) {
				t.Errorf("purge of %s: %v", org, err)
			}
		}
		if err := s.PurgeOrg(ctx, "org-staff", "org-a"); !errors.Is(err, ErrNotPurgeable) {
			t.Errorf("purge of an active org: %v", err)
		}
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE audit_records RENAME TO audit_gone`); err != nil {
			t.Fatal(err)
		}
		if err := s.purgeOrg(ctx, DefaultOrg); err == nil {
			t.Fatal("purged without its audit row")
		}
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE audit_gone RENAME TO audit_records`); err != nil {
			t.Fatal(err)
		}
		if got := refs(t, s, gone)["calendar_objects"]; got != 1 {
			t.Errorf("objects after a refused purge: %d, want the 1 the batch left", got)
		}
	})
}

// TestPurgeToldPhonesLeaveAHashAndADay: the purge of an org KyIdentity deleted keeps, for each phone,
// its token's hash and the day of the purge, and nothing that names a person or an org. The sweeper drops
// it 100 days after that day.
func TestPurgeToldPhonesLeaveAHashAndADay(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		purgeWorld(t, s)
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE orgs SET erase_phones = 1 WHERE id = ?`), DefaultOrg); err != nil {
			t.Fatal(err)
		}
		ends := func(when string, want map[string]NativeSessionEnd) {
			t.Helper()
			for tok, w := range want {
				if end, err := s.Sessions().NativeSessionEnded(ctx, tok, time.Now()); err != nil || end != w {
					t.Errorf("%s: %s: %v %v, want %v", when, tok, end, err, w)
				}
			}
		}
		ends("deleted", map[string]NativeSessionEnd{"phone-out": NativeEndUnknown, "phone-a": NativeSessionRevoked, "off-out": NativeAccountEnded})
		if err := s.startPurge(ctx, DefaultOrg); err != nil {
			t.Fatal(err)
		}
		ends("begun", map[string]NativeSessionEnd{"phone-out": NativeAccountEnded, "phone-a": NativeSessionRevoked})
		day := time.Now().UTC().Truncate(24 * time.Hour)
		if err := s.purgeOrg(ctx, DefaultOrg); err != nil {
			t.Fatal(err)
		}
		if time.Now().UTC().Truncate(24*time.Hour) != day {
			t.Skip("the day changed during the purge")
		}
		told := map[string]NativeSessionEnd{"phone-out": NativeAccountEnded, "phone-in": NativeAccountEnded, "off-out": NativeAccountEnded, "off-in": NativeAccountEnded}
		ends("purged", told)
		for tok := range told {
			var user, org string
			var revoked, erased bool
			var expires, hard time.Time
			if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT user_id || sid_hash || device_id || CASE WHEN created_at IS NULL THEN '' ELSE 'when' END, org_id, org_erased, revoked, expires_at, hard_expires_at FROM native_session_tombstones WHERE token_hash = ?`), tok).Scan(&user, &org, &erased, &revoked, &expires, &hard); err != nil ||
				user != "" || org != "" || !erased || !revoked || !expires.Equal(day.Add(24*time.Hour)) || !hard.Equal(expires) {
				t.Errorf("%s: %q %q %v %v %v (%v)", tok, user, org, revoked, expires, hard, err)
			}
		}
		end := day.Add(24*time.Hour + NativeTombstoneTTL)
		if err := s.sessions.cleanNativeSignin(ctx, end.Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		ends("on the last day", told)
		if err := s.sessions.cleanNativeSignin(ctx, end); err != nil {
			t.Fatal(err)
		}
		ends("after 100 days", map[string]NativeSessionEnd{"phone-out": NativeSessionUnknown, "off-in": NativeSessionUnknown})
	})
}

// A deleted account's phones still learn that it is gone, from rows that name nobody.
func TestADeletedAccountsPhonesNameNobody(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		purgeWorld(t, s)
		// A deletion holds its organisation's lock: it looks only at that person's sign-ins.
		if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO native_session_tombstones (token_hash, expires_at, hard_expires_at, revoked, user_id) VALUES ('nobodys', ?, ?, TRUE, 'nobody')`), time.Now().UTC(), time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if err := s.Users().DeleteUser(ctx, "ua"); err != nil {
			t.Fatal(err)
		}
		if n, err := RowCountForTest(s, "native_session_tombstones", "token_hash = 'nobodys' AND user_id = 'nobody'"); err != nil || n != 1 {
			t.Errorf("the deletion went through other people's sign-ins (%v)", err)
		}
		if got := refs(t, s, []string{"ua"}); got["native_session_tombstones"] != 0 {
			t.Errorf("the ended sign-ins still name the account, its login or its phone: %v", got)
		}
		if n, err := RowCountForTest(s, "native_session_tombstones", "token_hash = 'phone-a' AND created_at IS NULL"); err != nil || n != 1 {
			t.Errorf("the ended sign-in still says when it began (%v)", err)
		}
		if end, err := s.Sessions().NativeSessionEnded(ctx, "phone-a", time.Now()); err != nil || end != NativeAccountEnded {
			t.Errorf("the phone is told %v (%v)", end, err)
		}
	})
}

// What only counts together with the account goes when its ended sign-ins stop naming it. Nothing would clear
// it later. Only a restore keeps the login's hash: the provider may still end that login.
func TestEndedSignInsKeepNoLooseIDs(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		row := func(tok string) (got string) {
			t.Helper()
			if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT user_id || '|' || device_id || '|' || sid_hash || '|' || CASE WHEN created_at IS NULL THEN '' ELSE 'when' END FROM native_session_tombstones WHERE token_hash = ?`), tok).Scan(&got); err != nil {
				t.Fatal(err)
			}
			return
		}
		purgeWorld(t, s)
		if _, err := s.db.ExecContext(ctx, `UPDATE users SET sso_provider = CASE id WHEN 'u1' THEN 'kysignon' ELSE 'local' END`); err != nil {
			t.Fatal(err)
		}
		if got := row("phone-out"); got != "u1|u1|u1|when" {
			t.Fatalf("an ended sign-in keeps %q", got)
		}
		if _, err := s.Users().BindSignIn(ctx, System, SignInBinding{Disable: []string{"kysignon"}}, nil); err != nil {
			t.Fatal(err)
		}
		for tok, want := range map[string]string{"phone-out": "|||", "phone-in": "|||", "phone-a": "ua|ua|ua|when"} {
			if got := row(tok); got != want {
				t.Errorf("another sign-in provider: %s keeps %q, want %q", tok, got, want)
			}
		}
		if err := s.ResetAfterRestore(ctx); err != nil {
			t.Fatal(err)
		}
		if got := row("phone-a"); got != "||ua|" {
			t.Errorf("a restore: %q", got)
		}
	})
	eachDialect(t, func(t *testing.T, s *SQLStore) { // an operator's purge, which tells no phone to erase
		purgeWorld(t, s)
		if _, err := s.db.ExecContext(t.Context(), `UPDATE orgs SET status = 'deleted' WHERE id = '`+string(DefaultOrg)+`'`); err != nil {
			t.Fatal(err)
		}
		if err := s.purgeOrg(t.Context(), DefaultOrg); err != nil {
			t.Fatal(err)
		}
		if n, err := RowCountForTest(s, "native_session_tombstones", "token_hash = 'phone-out' AND NOT org_erased AND user_id || device_id || sid_hash = '' AND created_at IS NULL"); err != nil || n != 1 {
			t.Errorf("an operator's purge leaves more than the hash (%v)", err)
		}
	})
}

// A removed phone is told so also when it asks only after the server forgot whose it was, whether its sign-in
// had ended before or ended with that. The answer of a phone nobody removed doesn't change.
func TestARemovedPhoneIsToldAfterItsAccountIsForgotten(t *testing.T) {
	for name, forget := range map[string]func(context.Context, *SQLStore) error{
		"a restore": func(ctx context.Context, s *SQLStore) error { return s.ResetAfterRestore(ctx) },
		"another sign-in provider": func(ctx context.Context, s *SQLStore) error {
			_, err := s.Users().BindSignIn(ctx, System, SignInBinding{Disable: []string{"kysignon"}}, nil)
			return err
		},
		"an operator's purge": func(ctx context.Context, s *SQLStore) error {
			if _, err := s.db.ExecContext(ctx, `UPDATE orgs SET status = 'deleted' WHERE id = '`+string(DefaultOrg)+`'`); err != nil {
				return err
			}
			return s.purgeOrg(ctx, DefaultOrg)
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachDialect(t, func(t *testing.T, s *SQLStore) {
				ctx := context.Background()
				purgeWorld(t, s)
				now := time.Now().UTC()
				exec := func(q string, args ...any) {
					t.Helper()
					if _, err := s.db.ExecContext(ctx, s.rebind(q), args...); err != nil {
						t.Fatalf("%s: %v", q, err)
					}
				}
				exec(`UPDATE users SET sso_provider = 'kysignon' WHERE id = 'u1'`)
				const day = 24 * time.Hour
				for _, tok := range []string{"lost ended", "lost live", "lost expired", "kept ended", "kept live", "kept expired"} {
					ends := now.Add(time.Hour)
					if strings.HasSuffix(tok, "expired") {
						ends = now.Add(-90 * day) // long before the phone was removed
					}
					exec(`INSERT INTO sessions (token_hash, user_id, created_at, expires_at, hard_expires_at, native, device_id) VALUES (?, 'u1', ?, ?, ?, TRUE, ?)`, tok, ends.Add(-time.Hour), ends, ends, "dev "+tok)
				}
				exec(`DELETE FROM sessions WHERE token_hash LIKE '% ended' OR token_hash LIKE '% expired'`)
				if err := s.sessions.markExpired(ctx, s.db, []string{"lost expired", "kept expired"}); err != nil {
					t.Fatal(err)
				}
				for _, tok := range []string{"lost ended", "lost live", "lost expired"} {
					exec(`INSERT INTO revoked_devices (user_id, device_id, revoked_at) VALUES ('u1', ?, ?)`, "dev "+tok, now)
				}
				if err := forget(ctx, s); err != nil {
					t.Fatal(err)
				}
				for tok, want := range map[string]NativeSessionEnd{
					"lost ended": NativeSignedOutByHand, "lost live": NativeSignedOutByHand, "lost expired": NativeSignedOutByHand,
					"kept ended": NativeSessionRevoked, "kept live": NativeSessionRevoked, "kept expired": NativeSessionExpired,
				} {
					if end, err := s.Sessions().NativeSessionEnded(ctx, tok, now); err != nil || end != want {
						t.Errorf("%s: %v %v, want %v", tok, end, err, want)
					}
				}
				if n, err := RowCountForTest(s, "native_session_tombstones", "user_id = 'u1' OR token_hash LIKE 'lost %' AND user_id || device_id <> ''"); err != nil || n != 0 {
					t.Errorf("%d ended sign-ins still name the account or the phone (%v)", n, err)
				}
				// The answer lasts for 100 days from the removal, or from the sign-in's own end if that is later.
				left := func(when time.Duration, want string) {
					t.Helper()
					if err := s.sessions.cleanNativeSignin(ctx, now.Add(when)); err != nil {
						t.Fatal(err)
					}
					if got := fmt.Sprint(values(t, s, `SELECT token_hash FROM native_session_tombstones WHERE token_hash LIKE 'lost %' OR token_hash = 'kept expired' ORDER BY token_hash`)); got != want {
						t.Errorf("%v later: %s, want %s", when, got, want)
					}
				}
				if name == "an operator's purge" { // everybody's ends with the day of the purge
					left(NativeTombstoneTTL-time.Minute, "[kept expired lost ended lost expired lost live]")
				} else {
					left(97*day, "[lost ended lost expired lost live]")
					left(NativeTombstoneTTL+30*time.Minute, "[lost ended lost live]")
				}
				left(NativeTombstoneTTL+25*time.Hour, "[]")
			})
		})
	}
}

// TestRestoreMakesCustomerOrgsStale is the tenancy spec's restore test at the store: after
// ResetAfterRestore every customer org but a tombstone is stale, refused with every account,
// and the poll cursor is gone; the staff org is untouched. A full poll then brings back the
// listed orgs, a deletion since the capsule is purged, and an org the listing omits stays stale
// with its data. A single-tenant install keeps its default org active.
func TestRestoreMakesCustomerOrgsStale(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const staff OrgID = "org-staff"
		for _, q := range []string{
			`INSERT INTO orgs (id, status, seen_at) VALUES ('org-staff', 'active', ` + strconv.FormatInt(time.Now().Unix(), 10) + `)`,
			`INSERT INTO orgs (id, status, revision, seen_at) VALUES ('org-a', 'active', 4, ` + strconv.FormatInt(time.Now().Unix(), 10) + `)`,
			`INSERT INTO orgs (id, status, revision, seen_at) VALUES ('org-b', 'suspended', 4, ` + strconv.FormatInt(time.Now().Unix(), 10) + `)`,
			`INSERT INTO orgs (id, status, revision, seen_at) VALUES ('org-c', 'active', 4, ` + strconv.FormatInt(time.Now().Unix(), 10) + `)`,
			`INSERT INTO orgs (id, status, revision, purged_at, seen_at) VALUES ('org-d', 'deleted', 3, 1, ` + strconv.FormatInt(time.Now().Unix(), 10) + `)`,
		} {
			if _, err := s.db.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range []OrgID{"org-a", "org-b", "org-c"} {
			if err := s.Users().CreateUser(ctx, &User{ID: "u-" + string(id), Username: string(id), Role: "user", Status: "active", SSOProvider: "local", OrgID: id}); err != nil {
				t.Fatal(err)
			}
		}
		state := func() string {
			return fmt.Sprint(values(t, s, `SELECT id || ':' || status || ':' || CAST(revision AS TEXT) FROM orgs WHERE id LIKE 'org-%' ORDER BY id`))
		}

		// Single-tenant: nothing about orgs changes.
		if err := s.ResetAfterRestore(ctx); err != nil {
			t.Fatal(err)
		}
		if got := state(); got != "[org-a:active:4 org-b:suspended:4 org-c:active:4 org-d:deleted:3 org-staff:active:0]" {
			t.Fatalf("single-tenant restore changed orgs: %s", got)
		}

		for k, v := range map[string]string{TenancySetting: "multi", StaffOrgSetting: string(staff), OrgsCursorSetting: "9"} {
			if err := s.Settings().SetSetting(ctx, k, v); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.ResetAfterRestore(ctx); err != nil {
			t.Fatal(err)
		}
		if got := state(); got != "[org-a:stale:0 org-b:stale:0 org-c:stale:0 org-d:deleted:3 org-staff:active:0]" {
			t.Errorf("after the reset: %s", got)
		}
		if u, err := s.Users().GetUserByID(ctx, "u-org-a"); err != nil || u.OrgActive {
			t.Errorf("a stale org's account serves: %+v %v", u, err)
		}
		if v, err := s.Settings().GetSettings(ctx, OrgsCursorSetting); err != nil || v[OrgsCursorSetting] != "" {
			t.Errorf("cursor %q %v, want none: the next poll reads from revision 0", v[OrgsCursorSetting], err)
		}

		// The full poll: org-a still active, org-b deleted since the capsule, org-c not listed.
		if err := s.ApplyOrgs(ctx, staff, []MirroredOrg{
			{ID: "org-a", Status: "active", Revision: 5, Enabled: true, Quotas: `{}`},
			{ID: "org-b", Status: "deleted", Revision: 6, Quotas: `{}`},
			{ID: "org-d", Status: "deleted", Revision: 3, Quotas: `{}`},
		}, 6); err != nil {
			t.Fatal(err)
		}
		due, err := s.OrgsToPurge(ctx)
		if err != nil || len(due) != 1 || due[0] != (OrgToPurge{ID: "org-b", Revision: 6, Confirm: true}) {
			t.Fatalf("orgs to purge %v %v", due, err)
		}
		if err := s.PurgeOrg(ctx, staff, "org-b"); err != nil {
			t.Fatal(err)
		}
		if got := state(); got != "[org-a:active:5 org-b:deleted:6 org-c:stale:0 org-d:deleted:3 org-staff:active:0]" {
			t.Errorf("after the poll: %s", got)
		}
		if got := values(t, s, `SELECT id FROM users ORDER BY id`); fmt.Sprint(got) != "[u-org-a u-org-c]" {
			t.Errorf("accounts after the purge: %v", got)
		}
		if u, err := s.Users().GetUserByID(ctx, "u-org-a"); err != nil || !u.OrgActive {
			t.Errorf("org-a does not serve after the poll: %+v %v", u, err)
		}

		// An operator gave org-c up before KyIdentity reports it deleted: the purge asks for that report
		// again, so it needs the newest one's revision, also from a KyIdentity that was restored.
		if err := s.TombstoneOrg(ctx, staff, "org-c"); err != nil {
			t.Fatal(err)
		}
		for _, want := range []int64{9, 8} {
			if err := s.ApplyOrgs(ctx, staff, []MirroredOrg{{ID: "org-c", Status: "deleted", Revision: want, Quotas: `{}`}}, want); err != nil {
				t.Fatal(err)
			}
			if due, err := s.OrgsToPurge(ctx); err != nil || len(due) != 1 || due[0] != (OrgToPurge{ID: "org-c", Revision: want, Confirm: true}) {
				t.Errorf("reported at %d: to purge %v %v", want, due, err)
			}
		}
	})
}

// TestMeasurePurge times the purge of a large org on PostgreSQL: the slowest batch is the
// longest any other org's write waits. Run with KY_MEASURE_PURGE=<objects>.
func TestMeasurePurge(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("KY_MEASURE_PURGE"))
	if n == 0 {
		t.Skip("set KY_MEASURE_PURGE to an object count")
	}
	ctx := context.Background()
	st, err := openPostgres(ctx, pgTarget(t), 4, 4, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := st.(*SQLStore)
	for _, q := range []string{
		`INSERT INTO orgs (id, status, seen_at) VALUES ('org-m', 'deleted', ` + strconv.FormatInt(time.Now().Unix(), 10) + `)`,
		`INSERT INTO users (id, username, created_at, updated_at, org_id) VALUES ('um', 'm', now(), now(), 'org-m')`,
		`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, created_at, org_id) VALUES ('cm', 'user', 'um', 'default', 'M', now(), 'org-m')`,
		`INSERT INTO calendar_objects (calendar_id, name, uid, etag, data, first_start, modified_at, component, org_id)
		 SELECT 'cm', 'o' || g || '.ics', 'u' || g, 'e', convert_to(repeat('x', 2000), 'UTF8'), 1, now(), 'VEVENT', 'org-m' FROM generate_series(1, ` + strconv.Itoa(n) + `) g`,
	} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	var slowest time.Duration
	batches := 0
	for {
		b := time.Now()
		k, err := s.purgeObjectBatch(ctx, "org-m")
		if err != nil {
			t.Fatal(err)
		}
		if k == 0 {
			break
		}
		batches++
		slowest = max(slowest, time.Since(b))
	}
	if err := s.purgeOrg(ctx, "org-m"); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d objects of 2000 bytes: %d batches of %d rows / %d bytes, slowest %v, total %v", n, batches, purgeBatchRows, purgeBatchBytes, slowest, time.Since(start))
}

// A purge that keeps failing audits its start once, and a second run that reaches the final
// step after another finished (the worker beside purge-org) changes and audits nothing.
func TestPurgeAuditsOnceThroughRetriesAndRaces(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		purgeWorld(t, s)
		count := func(action string) int {
			var n int
			if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM audit_records WHERE action = ?`), action).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE device_pairings RENAME TO pairings_gone`); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := s.purgeOrg(ctx, DefaultOrg); err == nil {
				t.Fatal("the final step succeeded without device_pairings")
			}
		}
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE pairings_gone RENAME TO device_pairings`); err != nil {
			t.Fatal(err)
		}
		if err := s.purgeOrg(ctx, DefaultOrg); err != nil {
			t.Fatal(err)
		}
		var purgedAt int64
		if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT purged_at FROM orgs WHERE id = ?`), DefaultOrg).Scan(&purgedAt); err != nil {
			t.Fatal(err)
		}
		if err := s.purgeRest(ctx, DefaultOrg, 0, 0); err != nil { // the slower of two runs
			t.Fatal(err)
		}
		var after int64
		if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT purged_at FROM orgs WHERE id = ?`), DefaultOrg).Scan(&after); err != nil || after != purgedAt {
			t.Errorf("purged_at %d, was %d (%v)", after, purgedAt, err)
		}
		if got := fmt.Sprint(count("platform.org_purge_started"), count("platform.org_deleted")); got != "1 1" {
			t.Errorf("started and deleted audit rows: %s, want 1 1", got)
		}
	})
}

// PurgeOrg refuses to delete an org while any of its video meetings are open or closing,
// without writing platform.org_purge_started or deleting data. ApplyOrgs(deleted),
// TombstoneOrg and CloseOrgMeetings durably mark open meetings closing while preserving
// already-closing backoff state and leaving other orgs untouched; deleted orgs also cannot
// open new meetings via touchMeeting.
func TestPurgeOrgRefusesUnclosedMeetingsAndCloseOrgMeetingsGuards(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		const staff OrgID = "org-staff"
		if err := s.RecordTenancy(ctx, true, staff, []string{"us-east-2"}); err != nil {
			t.Fatal(err)
		}
		if err := s.ApplyOrgs(ctx, staff, []MirroredOrg{
			{ID: "org-a", Status: "active", Revision: 1, Enabled: true, Quotas: `{}`, HomeRegion: "us-east-2"},
			{ID: "org-b", Status: "active", Revision: 1, Enabled: true, Quotas: `{}`, HomeRegion: "us-east-2"},
			{ID: "org-c", Status: "active", Revision: 1, Enabled: true, Quotas: `{}`, HomeRegion: "us-east-2"},
		}, 1); err != nil {
			t.Fatal(err)
		}
		seedOrgUser := func(id string, org OrgID) (*User, *Calendar) {
			u := &User{ID: id, Username: id, Email: id + "@example.com", DisplayName: id, Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "sub-" + id, SSOIssuer: "kyidentity https://id.example", OrgID: org}
			if err := s.Users().CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
			cal := &Calendar{ID: "cal_" + id, OwnerKind: "user", OwnerID: id, Slug: "personal", Name: "Personal", Components: []string{"VEVENT"}}
			if err := s.Calendars().CreateCalendar(ctx, cal, 0); err != nil {
				t.Fatal(err)
			}
			return u, cal
		}
		uA, calA := seedOrgUser("u_org_a", "org-a")
		uB, calB := seedOrgUser("u_org_b", "org-b")
		uC, calC := seedOrgUser("u_org_c", "org-c")

		seedOpenMeeting(t, s, calA.ID, uA.ID, "a1.ics", "meet_org_a_open_0001")
		seedOpenMeeting(t, s, calA.ID, uA.ID, "a2.ics", "meet_org_a_close_002")
		seedOpenMeeting(t, s, calB.ID, uB.ID, "b1.ics", "meet_org_b_open_0001")
		seedOpenMeeting(t, s, calC.ID, uC.ID, "c1.ics", "meet_org_c_open_0001")

		// CloseOrgMeetings refuses staff, default, active, and unknown orgs without touching meetings.
		for _, bad := range []OrgID{staff, DefaultOrg, "org-a"} {
			if err := s.Calendars().CloseOrgMeetings(ctx, staff, bad); !errors.Is(err, ErrNotPurgeable) {
				t.Errorf("CloseOrgMeetings(%s) = %v, want ErrNotPurgeable", bad, err)
			}
		}
		if err := s.Calendars().CloseOrgMeetings(ctx, staff, "org-missing"); !errors.Is(err, ErrNotFound) {
			t.Errorf("CloseOrgMeetings(org-missing) = %v, want ErrNotFound", err)
		}
		if m, err := s.Calendars().OpenMeeting(ctx, calA.ID, "a1.ics"); err != nil || m.State != "open" {
			t.Fatalf("active org-a meeting touched: %+v %v", m, err)
		}

		// Simulate a2 already closing with persisted retry/backoff before org-a is deleted.
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE video_meetings SET state = 'closing' WHERE id = 'meet_org_a_close_002'`)); err != nil {
			t.Fatal(err)
		}
		backoffAt := time.Now().UTC().Add(10 * time.Minute).Truncate(time.Second)
		if err := s.Calendars().RetryMeeting(ctx, "meet_org_a_close_002", backoffAt, "unavailable"); err != nil {
			t.Fatal(err)
		}

		// ApplyOrgs(deleted) marks org-a's open meeting closing while keeping a2's backoff intact
		// and leaving org-b/org-c untouched.
		if err := s.ApplyOrgs(ctx, staff, []MirroredOrg{
			{ID: "org-a", Status: "deleted", Revision: 2, Enabled: false, Quotas: `{}`, HomeRegion: "us-east-2"},
		}, 2); err != nil {
			t.Fatal(err)
		}
		unclosedA, err := s.Calendars().UnclosedOrgMeetings(ctx, "org-a")
		if err != nil || len(unclosedA) != 2 {
			t.Fatalf("org-a unclosed after ApplyOrgs(deleted): %+v %v", unclosedA, err)
		}
		byID := map[string]*VideoMeeting{}
		for _, m := range unclosedA {
			byID[m.ID] = m
		}
		if byID["meet_org_a_open_0001"].State != "closing" || byID["meet_org_a_open_0001"].Attempts != 0 {
			t.Fatalf("a1 after ApplyOrgs(deleted): %+v", byID["meet_org_a_open_0001"])
		}
		if byID["meet_org_a_close_002"].State != "closing" || byID["meet_org_a_close_002"].Attempts != 1 || byID["meet_org_a_close_002"].LastError != "unavailable" || !byID["meet_org_a_close_002"].NextAttempt.UTC().Truncate(time.Second).Equal(backoffAt) {
			t.Fatalf("a2 backoff was overwritten: %+v (want %v)", byID["meet_org_a_close_002"], backoffAt)
		}

		// Deleted org cannot open a new video meeting via touchMeeting.
		seedOpenMeeting(t, s, calA.ID, uA.ID, "a3.ics", "meet_org_a_new_00003")
		if _, err := s.Calendars().OpenMeeting(ctx, calA.ID, "a3.ics"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("deleted org opened a new video meeting: %v", err)
		}

		// PurgeOrg refuses org-a while meetings remain unclosed, writing no start audit and
		// deleting no objects or users.
		if err := s.PurgeOrg(ctx, staff, "org-a"); !errors.Is(err, ErrUnclosedMeetings) {
			t.Fatalf("PurgeOrg with unclosed meetings = %v, want ErrUnclosedMeetings", err)
		}
		var started int
		if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM audit_records WHERE action = 'platform.org_purge_started' AND resource = 'org:org-a'`)).Scan(&started); err != nil || started != 0 {
			t.Fatalf("platform.org_purge_started written despite unclosed meetings: %d %v", started, err)
		}
		if _, err := s.Users().GetUserByID(ctx, uA.ID); err != nil {
			t.Fatalf("org-a user deleted despite unclosed meetings: %v", err)
		}

		// Closing only one meeting still blocks PurgeOrg.
		if err := s.Calendars().ClosedMeeting(ctx, "meet_org_a_open_0001"); err != nil {
			t.Fatal(err)
		}
		if err := s.PurgeOrg(ctx, staff, "org-a"); !errors.Is(err, ErrUnclosedMeetings) {
			t.Fatalf("PurgeOrg with 1 unclosed meeting = %v, want ErrUnclosedMeetings", err)
		}

		// Closing the last meeting admits PurgeOrg, leaving org-b untouched.
		if err := s.Calendars().ClosedMeeting(ctx, "meet_org_a_close_002"); err != nil {
			t.Fatal(err)
		}
		if err := s.PurgeOrg(ctx, staff, "org-a"); err != nil {
			t.Fatalf("PurgeOrg after all meetings closed: %v", err)
		}
		if _, err := s.Users().GetUserByID(ctx, uA.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("org-a user still present: %v", err)
		}
		if m, err := s.Calendars().OpenMeeting(ctx, calB.ID, "b1.ics"); err != nil || m.State != "open" {
			t.Fatalf("org-b meeting affected: %+v %v", m, err)
		}

		// TombstoneOrg on a stale org durably marks its open meetings closing.
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE orgs SET status = 'stale' WHERE id = 'org-c'`)); err != nil {
			t.Fatal(err)
		}
		if err := s.TombstoneOrg(ctx, staff, "org-c"); err != nil {
			t.Fatal(err)
		}
		unclosedC, err := s.Calendars().UnclosedOrgMeetings(ctx, "org-c")
		if err != nil || len(unclosedC) != 1 || unclosedC[0].ID != "meet_org_c_open_0001" || unclosedC[0].State != "closing" {
			t.Fatalf("org-c unclosed after TombstoneOrg: %+v %v", unclosedC, err)
		}
		if err := s.PurgeOrg(ctx, staff, "org-c"); !errors.Is(err, ErrUnclosedMeetings) {
			t.Fatalf("PurgeOrg(org-c) before meeting closed = %v, want ErrUnclosedMeetings", err)
		}
		if m, err := s.Calendars().OpenMeeting(ctx, calB.ID, "b1.ics"); err != nil || m.State != "open" {
			t.Fatalf("org-b meeting affected by org-c tombstone: %+v %v", m, err)
		}
	})
}

// KyIdentity reports an org deleted while an operator's purge of it runs. Up to the purge's last
// transaction its phones are told to erase, also when that transaction was already waiting for the
// report; after it they stay signed out with their copy, and the late report changes nothing.
func TestAReportDuringAnOperatorsPurge(t *testing.T) {
	eachDialectPair(t, func(t *testing.T, a, b *SQLStore) {
		ctx := t.Context()
		pg := a.driver == "postgres"
		purgeWorld(t, a)
		report := func(s *SQLStore, org OrgID) error {
			return s.ApplyOrgs(ctx, "org-staff", []MirroredOrg{{ID: org, Status: "deleted", Revision: 9, Quotas: "{}"}}, 9)
		}
		// waits until a statement of the other store waits for a lock (PostgreSQL).
		waits := func() {
			for range 500 {
				var n int
				if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_locks l JOIN pg_stat_activity p ON p.pid = l.pid WHERE NOT l.granted AND p.datname = current_database()`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n > 0 {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("nothing waited")
		}
		for name, c := range map[string]struct {
			pgOnly bool
			run    func(org OrgID) error // the report and the purge's last transaction
			want   NativeSessionEnd
			mark   int
		}{
			"before": {false, func(org OrgID) error { return errors.Join(report(b, org), a.purgeRest(ctx, org, 0, 0)) }, NativeAccountEnded, erasePhonesNow},
			"after":  {false, func(org OrgID) error { return errors.Join(a.purgeRest(ctx, org, 0, 0), report(b, org)) }, NativeSessionRevoked, 0},
			"the purge waits for the report": {true, func(org OrgID) error {
				tx, err := b.beginTx(ctx)
				if err != nil {
					return err
				}
				defer tx.Rollback()
				if _, err := tx.ExecContext(ctx, b.rebind(`UPDATE orgs SET erase_phones = 1 WHERE id = ? AND purged_at IS NULL`), org); err != nil {
					return err
				}
				done := make(chan error, 1)
				go func() { done <- a.purgeRest(ctx, org, 0, 0) }()
				waits()
				return errors.Join(tx.Commit(), <-done)
			}, NativeAccountEnded, erasePhonesNow},
			"the report waits for the purge": {true, func(org OrgID) error {
				hold, err := b.db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer hold.Rollback()
				if _, err := hold.ExecContext(ctx, `LOCK TABLE sso_subject_logouts IN ACCESS EXCLUSIVE MODE`); err != nil {
					return err
				}
				purged, reported := make(chan error, 1), make(chan error, 1)
				go func() { purged <- a.purgeRest(ctx, org, 0, 0) }() // has its row, waits for that table
				waits()
				go func() { reported <- report(b, org) }()
				time.Sleep(200 * time.Millisecond)
				select {
				case err := <-reported:
					return errors.Join(errors.New("the report did not wait"), err)
				default:
				}
				return errors.Join(hold.Commit(), <-purged, <-reported)
			}, NativeSessionRevoked, 0},
		} {
			t.Run(name, func(t *testing.T) {
				if c.pgOnly && !pg {
					t.Skip("SQLite has one writer at a time")
				}
				id := strings.ReplaceAll(name, " ", "-")
				org, phone := OrgID("org-"+id), "phone-"+id
				for _, q := range []string{
					`INSERT INTO orgs (id, status) VALUES (?1, 'stale')`,
					`INSERT INTO users (id, username, created_at, updated_at, org_id) VALUES (?2, ?2, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, ?1)`,
					`INSERT INTO sessions (token_hash, user_id, created_at, expires_at, hard_expires_at, native) VALUES (?2, ?2, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, TRUE)`,
				} {
					q = strings.NewReplacer("?1", "'"+string(org)+"'", "?2", "'"+phone+"'").Replace(q)
					if _, err := a.db.ExecContext(ctx, q); err != nil {
						t.Fatalf("%s: %v", q, err)
					}
				}
				if err := a.TombstoneOrg(ctx, "org-staff", org); err != nil {
					t.Fatal(err)
				}
				if err := a.startPurge(ctx, org); err != nil {
					t.Fatal(err)
				}
				if _, err := a.PurgedPhonesErase(ctx, org); !errors.Is(err, ErrNotFound) {
					t.Errorf("what the phones hear is settled before the end: %v", err)
				}
				if err := c.run(org); err != nil {
					t.Fatal(err)
				}
				var mark int
				if err := a.db.QueryRowContext(ctx, a.rebind(`SELECT erase_phones FROM orgs WHERE id = ? AND purged_at IS NOT NULL`), org).Scan(&mark); err != nil || mark != c.mark {
					t.Errorf("mark %d (%v), want %d", mark, err, c.mark)
				}
				if erase, err := a.PurgedPhonesErase(ctx, org); err != nil || erase != (c.want == NativeAccountEnded) {
					t.Errorf("the command is told %v (%v)", erase, err)
				}
				if end, err := a.Sessions().NativeSessionEnded(ctx, phone, time.Now()); err != nil || end != c.want {
					t.Errorf("the phone hears %v (%v), want %v", end, err, c.want)
				}
			})
		}
	})
}
