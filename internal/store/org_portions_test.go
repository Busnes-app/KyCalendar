package store

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/testdb"
)

const portionStaff OrgID = "org-staff"

func manyOrgs(n int) []MirroredOrg {
	orgs := make([]MirroredOrg, n)
	for i := range orgs {
		orgs[i] = MirroredOrg{ID: OrgID(fmt.Sprintf("org-n%04d", i+1)), Status: "active", Revision: int64(i + 1), Enabled: true, Quotas: `{}`}
	}
	return orgs
}

// cutAt is orgs with a row at index i that the database refuses, so ApplyOrgs ends there.
func cutAt(orgs []MirroredOrg, i int) []MirroredOrg {
	orgs = append([]MirroredOrg(nil), orgs...)
	orgs[i].Status = "cut"
	return orgs
}

// mirrorState is the cursor, how many customer orgs are mirrored, and how many of them serve.
func mirrorState(t *testing.T, s *SQLStore) string {
	t.Helper()
	v, err := s.Settings().GetSettings(context.Background(), OrgsCursorSetting)
	if err != nil {
		t.Fatal(err)
	}
	var orgs, serving int
	if err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN `+s.orgServes("o.id")+` THEN 1 ELSE 0 END), 0) FROM orgs o WHERE o.id LIKE 'org-n%'`).Scan(&orgs, &serving); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("cursor %s, %d orgs, %d serve", v[OrgsCursorSetting], orgs, serving)
}

func wantMirror(t *testing.T, s *SQLStore, when, want string) {
	t.Helper()
	if got := mirrorState(t, s); got != want {
		t.Fatalf("%s: %s, want %s", when, got, want)
	}
}

// TestACutOffListingGoesOnWhereItStopped: a listing of every org is written in portions. One that is cut
// off keeps the portions it wrote, the next goes on behind them, and only the end of the listing
// vouches for an org.
func TestACutOffListingGoesOnWhereItStopped(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		orgs := manyOrgs(2100)
		if err := s.ApplyOrgs(ctx, portionStaff, cutAt(orgs, orgPortion-1), 2100); err == nil {
			t.Fatal("a refused row was written")
		}
		wantMirror(t, s, "cut in the first portion", "cursor , 0 orgs, 0 serve")
		if err := s.ApplyOrgs(ctx, portionStaff, cutAt(orgs, 3*orgPortion), 2100); err == nil {
			t.Fatal("a refused row was written")
		}
		wantMirror(t, s, "cut in the fourth portion", "cursor 600, 600 orgs, 0 serve")
		if st, err := s.OrgState(ctx, "org-n0001"); err != nil || st != OrgUnknown {
			t.Fatalf("a new org before the end: state %d %v, want unknown", st, err)
		}
		if late, err := s.OrgsSyncLate(ctx); err != nil || !late {
			t.Fatalf("half a listing counts as a finished poll: %t %v", !late, err)
		}

		if err := s.ApplyOrgs(ctx, portionStaff, orgs[600:], 2100); err != nil {
			t.Fatal(err)
		}
		wantMirror(t, s, "after the end", "cursor 2100, 2100 orgs, 2100 serve")
		if late, err := s.OrgsSyncLate(ctx); err != nil || late {
			t.Fatalf("a finished poll is late: %t %v", late, err)
		}
		var usage int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM org_usage_buckets WHERE org_id LIKE 'org-n%'`).Scan(&usage); err != nil || usage != 2100 {
			t.Fatalf("%d usage rows (%v), want 2100", usage, err)
		}

		// A server that is behind changes neither the cursor nor what a later poll wrote.
		if err := s.ApplyOrgs(ctx, portionStaff, orgs[:300], 300); err != nil {
			t.Fatal(err)
		}
		wantMirror(t, s, "after a slower server's poll", "cursor 2100, 2100 orgs, 2100 serve")
	})
}

// TestAPortionDoesNotSplitARevision: the cursor can't stand inside a revision, so the orgs that share one
// are written together, also when they are more than one statement writes.
func TestAPortionDoesNotSplitARevision(t *testing.T) {
	t.Parallel()
	for shared, want := range map[int]string{
		orgPortion + 3:  "cursor 199, 203 orgs, 0 serve",
		orgPortion * 30: "cursor 199, 6000 orgs, 0 serve", // 42,000 values, more than SQLite takes at once
	} {
		t.Run(strconv.Itoa(shared), func(t *testing.T) {
			eachDialect(t, func(t *testing.T, s *SQLStore) {
				orgs := manyOrgs(shared + 10)
				for i := orgPortion - 2; i < shared; i++ {
					orgs[i].Revision = orgPortion - 1
				}
				last := orgs[len(orgs)-1].Revision
				if err := s.ApplyOrgs(context.Background(), portionStaff, cutAt(orgs, shared), last); err == nil {
					t.Fatal("a refused row was written")
				}
				wantMirror(t, s, "first portion", want)
				if err := s.ApplyOrgs(context.Background(), portionStaff, orgs[shared:], last); err != nil {
					t.Fatal(err)
				}
				wantMirror(t, s, "after the end", fmt.Sprintf("cursor %d, %d orgs, %[2]d serve", last, shared+10))
			})
		})
	}
}

// TestASuspensionBehindACutArrivesWithTheNextPoll: an org behind the point where a poll was cut off
// keeps what it had, and one before it keeps the age it had; the next poll brings the suspension.
func TestASuspensionBehindACutArrivesWithTheNextPoll(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		orgs := manyOrgs(300)
		if err := s.ApplyOrgs(ctx, portionStaff, orgs, 300); err != nil {
			t.Fatal(err)
		}
		const seen = `UPDATE orgs SET seen_at = seen_at - 3600`
		if _, err := s.db.Exec(seen); err != nil {
			t.Fatal(err)
		}
		for i := range orgs {
			orgs[i].Revision += 1000
		}
		orgs[orgPortion+50].Status = "suspended"
		if err := s.ApplyOrgs(ctx, portionStaff, cutAt(orgs, orgPortion+60), 1300); err == nil {
			t.Fatal("a refused row was written")
		}
		wantMirror(t, s, "cut in the second portion", "cursor 1200, 300 orgs, 300 serve")
		var ages int
		if err := s.db.QueryRow(`SELECT COUNT(DISTINCT seen_at) FROM orgs WHERE id LIKE 'org-n%'`).Scan(&ages); err != nil || ages != 1 {
			t.Fatalf("a cut-off poll moved the age of an answer: %d ages, %v", ages, err)
		}

		if err := s.ApplyOrgs(ctx, portionStaff, orgs[orgPortion:], 1300); err != nil {
			t.Fatal(err)
		}
		wantMirror(t, s, "after the end", "cursor 1300, 300 orgs, 299 serve")
		var stops int
		var org string
		if err := s.db.QueryRow(`SELECT COUNT(*), MIN(resource) FROM audit_records WHERE action = 'platform.org_stopped'`).Scan(&stops, &org); err != nil || stops != 1 || org != "org:org-n0251" {
			t.Fatalf("%d stops, %s (%v)", stops, org, err)
		}
	})
}

// TestAnOrgListedTwice: an org that changes while its listing is read is in it twice, and the later
// state counts, with both changes audited.
func TestAnOrgListedTwice(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		orgs := manyOrgs(4)
		orgs[2].ID, orgs[2].Status = orgs[0].ID, "suspended"
		orgs[3].ID = orgs[0].ID
		if err := s.ApplyOrgs(ctx, portionStaff, orgs, 4); err != nil {
			t.Fatal(err)
		}
		wantMirror(t, s, "listed three times", "cursor 4, 2 orgs, 2 serve")
		var stops int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM audit_records WHERE action = 'platform.org_stopped'`).Scan(&stops); err != nil || stops != 1 {
			t.Fatalf("%d stops, %v", stops, err)
		}
	})
}

// TestWhatEndsWithAListing: in one listing, a deletion ends every session and meeting of each deleted org, a
// return ends the export-only sign-ins of each org that serves again, and nothing else ends, in
// particular not in an org whose row the listing does not change.
func TestWhatEndsWithAListing(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		orgs := manyOrgs(6)
		if err := s.ApplyOrgs(ctx, portionStaff, orgs, 6); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		for _, o := range orgs {
			id := string(o.ID)
			u := &User{ID: "u-" + id, Username: id, Role: "user", Status: "active", SSOProvider: "local", OrgID: o.ID}
			if err := s.Users().CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
			if err := s.Calendars().CreateCalendar(ctx, &Calendar{ID: "c-" + id, OwnerKind: "user", OwnerID: u.ID, Slug: "default", Name: "C"}, 0); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(s.rebind(`INSERT INTO video_meetings (id, user_id, calendar_id, name, state, rev, done_rev, next_attempt_at, created_at) VALUES (?, ?, ?, 'e.ics', 'open', 3, 2, ?, ?)`), "v-"+id, u.ID, "c-"+id, now, now); err != nil {
				t.Fatal(err)
			}
			for _, export := range []bool{false, true} {
				hash := fmt.Sprintf("%s %t", id, export)
				if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: hash, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, u.Credentials()); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.Exec(s.rebind(`UPDATE sessions SET export_only = ? WHERE token_hash = ?`), export, hash); err != nil {
					t.Fatal(err)
				}
			}
		}
		// Two are deleted, two are active again, one is suspended, and the last answer is an old one.
		for i, status := range []string{"deleted", "deleted", "active", "active", "suspended", "deleted"} {
			orgs[i].Status, orgs[i].Revision = status, int64(i+7)
		}
		orgs[5].Revision = 12
		if _, err := s.db.Exec(`UPDATE orgs SET revision = 50 WHERE id = 'org-n0006'`); err != nil {
			t.Fatal(err)
		}
		if err := s.ApplyOrgs(ctx, portionStaff, orgs, 12); err != nil {
			t.Fatal(err)
		}
		list := func(q string) (out []string) {
			t.Helper()
			rows, err := s.db.Query(q)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				var v string
				if err := rows.Scan(&v); err != nil {
					t.Fatal(err)
				}
				out = append(out, v)
			}
			return out
		}
		for q, want := range map[string]string{
			`SELECT token_hash FROM sessions ORDER BY token_hash`:                                               "[org-n0003 false org-n0004 false org-n0005 false org-n0005 true org-n0006 false org-n0006 true]",
			`SELECT id FROM video_meetings WHERE state = 'closing' ORDER BY id`:                                 "[v-org-n0001 v-org-n0002]",
			`SELECT id FROM orgs WHERE erase_phones = ` + strconv.Itoa(erasePhonesOncePurging) + ` ORDER BY id`: "[org-n0001 org-n0002]",
		} {
			if got := fmt.Sprint(list(q)); got != want {
				t.Errorf("%s:\n got %s\nwant %s", q, got, want)
			}
		}
	})
}

// TestARestoreServesOnlyAfterTheWholeListing: a restored answer may be young, but no org serves on it, nor
// on a listing that has not reached its end.
func TestARestoreServesOnlyAfterTheWholeListing(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		orgs := manyOrgs(300)
		if err := s.ApplyOrgs(ctx, portionStaff, orgs, 300); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`DELETE FROM server_settings WHERE key = '` + TenancySetting + `'`); err != nil { // multi-tenant
			t.Fatal(err)
		}
		if err := s.ResetAfterRestore(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.ApplyOrgs(ctx, portionStaff, cutAt(orgs, 250), 300); err == nil {
			t.Fatal("a refused row was written")
		}
		wantMirror(t, s, "cut after a restore", "cursor 200, 300 orgs, 0 serve")
		if err := s.ApplyOrgs(ctx, portionStaff, orgs[200:], 300); err != nil {
			t.Fatal(err)
		}
		wantMirror(t, s, "after the end", "cursor 300, 300 orgs, 300 serve")
	})
}

// distant is a TCP relay to addr that holds every message to the database back by delay, as a server far from
// it would see. trips counts those messages.
func distant(t *testing.T, addr string, delay time.Duration, trips *atomic.Int64) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	pass := func(to, from net.Conn, each func()) {
		defer to.Close()
		defer from.Close()
		buf := make([]byte, 1<<20)
		for {
			n, err := from.Read(buf)
			if n > 0 {
				each()
				if _, err := to.Write(buf[:n]); err != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", addr)
			if err != nil {
				client.Close()
				continue
			}
			go pass(server, client, func() { trips.Add(1); time.Sleep(delay) })
			go pass(client, server, func() {})
		}
	}()
	return ln.Addr().String()
}

// TestALargeListingFromADistantDatabase: more than 2,000 orgs fit well inside a poll's 30 seconds, also
// from a server that is some milliseconds away from its database.
func TestALargeListingFromADistantDatabase(t *testing.T) {
	onPostgres(t)
	cfg := testdb.Migrated(t)
	dsn, err := url.Parse(cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	var trips atomic.Int64
	dsn.Host = distant(t, dsn.Host, 3*time.Millisecond, &trips)
	st, err := openPostgres(context.Background(), dsn.String(), 4, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := st.(*SQLStore)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	trips.Store(0)
	began := time.Now()
	if err := s.ApplyOrgs(ctx, portionStaff, manyOrgs(2100), 2100); err != nil {
		t.Fatal(err)
	}
	took, n := time.Since(began), trips.Load()
	t.Logf("2,100 orgs: %s, %d trips", took.Round(time.Millisecond), n)
	wantMirror(t, s, "after the end", "cursor 2100, 2100 orgs, 2100 serve")
	if took > 10*time.Second || n > 400 {
		t.Fatalf("took %s and %d trips", took, n)
	}
}
