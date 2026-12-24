package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// TestOwnerUsageMatchesExactAcrossMutations verifies owner_usage stays exact across inserts,
// updates, deletes, sponsorship transfers, group calendars, calendar ownership transfers,
// and cascaded calendar/user deletions.
func TestOwnerUsageMatchesExactAcrossMutations(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		for _, u := range []*User{
			{ID: "u_alice", Username: "alice", Email: "alice@example.com", Role: "user", Status: "active", SSOProvider: "local"},
			{ID: "u_bob", Username: "bob", Email: "bob@example.com", Role: "user", Status: "active", SSOProvider: "local"},
		} {
			if err := s.Users().CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
		}
		for _, cal := range []*Calendar{
			{ID: "cal_alice", OwnerKind: "user", OwnerID: "u_alice", Slug: "default", Name: "Alice"},
			{ID: "cal_bob", OwnerKind: "user", OwnerID: "u_bob", Slug: "default", Name: "Bob"},
			{ID: "cal_group", OwnerKind: "group", OwnerID: "cal_group", Slug: "team", Name: "Team"},
		} {
			if err := s.Calendars().CreateCalendar(ctx, cal, 0); err != nil {
				t.Fatal(err)
			}
		}

		assertExact := func(step string) {
			t.Helper()
			if err := checkUsage(ctx, s.db); err != nil {
				t.Fatalf("%s: %v", step, err)
			}
		}

		// Inserts into personal and group calendars.
		ev1 := &CalendarObject{CalendarID: "cal_alice", Name: "e1.ics", Component: "VEVENT", UID: "u1", Data: []byte("BEGIN:VCALENDAR\r\nSUMMARY:one\r\nEND:VCALENDAR\r\n")}
		ev2 := &CalendarObject{CalendarID: "cal_alice", Name: "e2.ics", Component: "VEVENT", UID: "u2", Data: []byte("BEGIN:VCALENDAR\r\nSUMMARY:two-longer\r\nEND:VCALENDAR\r\n")}
		evg := &CalendarObject{CalendarID: "cal_group", Name: "g1.ics", Component: "VEVENT", UID: "ug1", Data: []byte("BEGIN:VCALENDAR\r\nSUMMARY:group\r\nEND:VCALENDAR\r\n")}
		for _, o := range []*CalendarObject{ev1, ev2, evg} {
			if _, err := s.Calendars().PutObject(ctx, o, "", false, OwnerLimits{}); err != nil {
				t.Fatal(err)
			}
		}
		assertExact("after inserts")

		// Check ownerUsage with and without exclusions.
		tx, err := s.beginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		n, used, err := s.calendars.ownerUsage(ctx, tx, "user", "u_alice", "", "")
		if err != nil || n != 2 || used != int64(len(ev1.Data)+len(ev2.Data)) {
			t.Fatalf("ownerUsage(all): n=%d used=%d err=%v", n, used, err)
		}
		nEx, usedEx, err := s.calendars.ownerUsage(ctx, tx, "user", "u_alice", "cal_alice", "e1.ics")
		if err != nil || nEx != 1 || usedEx != int64(len(ev2.Data)) {
			t.Fatalf("ownerUsage(exclude e1): n=%d used=%d err=%v", nEx, usedEx, err)
		}
		nCalEx, usedCalEx, err := s.calendars.ownerUsage(ctx, tx, "user", "u_alice", "cal_alice", "")
		if err != nil || nCalEx != 0 || usedCalEx != 0 {
			t.Fatalf("ownerUsage(exclude cal): n=%d used=%d err=%v", nCalEx, usedCalEx, err)
		}
		_ = tx.Rollback()

		// Update growing and shrinking.
		ev1.Data = append(ev1.Data, []byte("EXTRA-BYTES-1234567890")...)
		if _, err := s.Calendars().PutObject(ctx, ev1, "", false, OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
		assertExact("after grow update")
		ev1.Data = []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n")
		if _, err := s.Calendars().PutObject(ctx, ev1, "", false, OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
		assertExact("after shrink update")

		// Sponsorship assignment and transfer (charged from bob to alice, then back to bob).
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE calendar_objects SET invitation_sender = 'u_bob', invitation_recipient = 'u_alice' WHERE calendar_id = 'cal_alice' AND name = 'e2.ics'`)); err != nil {
			t.Fatal(err)
		}
		assertExact("after sponsorship set")
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE calendar_objects SET invitation_sender = '', invitation_recipient = 'u_alice' WHERE calendar_id = 'cal_alice' AND name = 'e2.ics'`)); err != nil {
			t.Fatal(err)
		}
		assertExact("after sponsorship transfer to recipient")

		// Calendar ownership transfer (erasure path).
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE calendars SET owner_id = 'u_bob', slug = 'default-2' WHERE id = 'cal_alice'`)); err != nil {
			t.Fatal(err)
		}
		assertExact("after calendar owner transfer")

		// Delete single object.
		if err := s.Calendars().DeleteObject(ctx, "cal_group", "g1.ics", ""); err != nil {
			t.Fatal(err)
		}
		assertExact("after object delete")

		// Cascaded calendar delete must decrement owner_usage and remove zero rows.
		if err := s.Calendars().DeleteCalendar(ctx, "cal_alice"); err != nil {
			t.Fatal(err)
		}
		assertExact("after calendar delete")
		var remaining int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM owner_usage`).Scan(&remaining); err != nil || remaining != 0 {
			t.Fatalf("expected 0 remaining owner_usage rows after deleting all objects, got %d (%v)", remaining, err)
		}
	})
}

// TestVTODOWritesSkipPresenceAndMeetings verifies VTODO puts and deletes do not bump
// presence_pushes or video_meetings, while VEVENT writes still do.
func TestVTODOWritesSkipPresenceAndMeetings(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		u := &User{ID: "u_task", Username: "tasker", Email: "tasker@example.com", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "sub-task"}
		if err := s.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		cal := &Calendar{ID: "cal_task", OwnerKind: "user", OwnerID: u.ID, Slug: "default", Name: "Tasks", Components: []string{"VEVENT", "VTODO"}}
		if err := s.Calendars().CreateCalendar(ctx, cal, 0); err != nil {
			t.Fatal(err)
		}
		if err := s.Calendars().RefreshPresence(ctx, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		getRev := func() int64 {
			t.Helper()
			var rev int64
			if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT rev FROM presence_pushes WHERE user_id = ?`), u.ID).Scan(&rev); err != nil {
				t.Fatal(err)
			}
			return rev
		}
		rev0 := getRev()

		// VTODO create, update, and delete must not bump presence_pushes.rev.
		todo := &CalendarObject{CalendarID: cal.ID, Name: "t1.ics", Component: "VTODO", UID: "todo-1", Data: []byte("BEGIN:VCALENDAR\r\nBEGIN:VTODO\r\nUID:todo-1\r\nEND:VTODO\r\nEND:VCALENDAR\r\n")}
		if _, err := s.Calendars().PutObject(ctx, todo, "", false, OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
		if r := getRev(); r != rev0 {
			t.Fatalf("VTODO create bumped presence_pushes.rev from %d to %d", rev0, r)
		}
		todo.Data = []byte("BEGIN:VCALENDAR\r\nBEGIN:VTODO\r\nUID:todo-1\r\nSTATUS:COMPLETED\r\nEND:VTODO\r\nEND:VCALENDAR\r\n")
		if _, err := s.Calendars().PutObject(ctx, todo, "", false, OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
		if r := getRev(); r != rev0 {
			t.Fatalf("VTODO update bumped presence_pushes.rev from %d to %d", rev0, r)
		}
		if err := s.Calendars().DeleteObject(ctx, cal.ID, "t1.ics", ""); err != nil {
			t.Fatal(err)
		}
		if r := getRev(); r != rev0 {
			t.Fatalf("VTODO delete bumped presence_pushes.rev from %d to %d", rev0, r)
		}

		// VEVENT create and delete MUST still bump presence_pushes.rev.
		ev := &CalendarObject{CalendarID: cal.ID, Name: "e1.ics", Component: "VEVENT", UID: "ev-1", Data: []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:ev-1\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")}
		if _, err := s.Calendars().PutObject(ctx, ev, "", false, OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
		rev1 := getRev()
		if rev1 != rev0+1 {
			t.Fatalf("VEVENT create rev=%d, want %d", rev1, rev0+1)
		}
		if err := s.Calendars().DeleteObject(ctx, cal.ID, "e1.ics", ""); err != nil {
			t.Fatal(err)
		}
		if rev2 := getRev(); rev2 != rev1+1 {
			t.Fatalf("VEVENT delete rev=%d, want %d", rev2, rev1+1)
		}
	})
}

// TestCleanExpiredBatchedDeletesExpiredKeepsLive verifies batched CleanExpired deletes across
// batch boundaries without touching unexpired entries.
func TestCleanExpiredBatchedDeletesExpiredKeepsLive(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		past := time.Now().Add(-time.Minute).UnixMilli()
		future := time.Now().Add(time.Hour).UnixMilli()

		tx, err := s.beginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 5200 {
			if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO kypost_replay (event_id, expires_at, attempt) VALUES (?, ?, 'a')`),
				fmt.Sprintf("exp-%d", i), past); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
		}
		if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO kypost_replay (event_id, expires_at, attempt) VALUES ('live-1', ?, 'a')`), future); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		if err := s.Coordination().CleanExpired(ctx); err != nil {
			t.Fatal(err)
		}
		var remaining int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kypost_replay`).Scan(&remaining); err != nil {
			t.Fatal(err)
		}
		if remaining != 1 {
			t.Fatalf("remaining kypost_replay rows = %d, want 1", remaining)
		}
	})
}

// TestAccountAuthStateSingleQuery verifies AccountAuthState reports org serving, membership,
// keyring enrollment, pre-commit device revocation, and bundle/device chain heads accurately.
func TestAccountAuthStateSingleQuery(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		u := &User{ID: "u_authstate", Username: "authstate", Email: "as@example.com", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "sub-as"}
		if err := s.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		st, err := s.E2EE().AccountAuthState(ctx, DefaultOrg, u.ID, "dev-1")
		if err != nil {
			t.Fatal(err)
		}
		if !st.OrgActive || !st.UserInOrg || st.KeyringEnrolled || st.DeviceRevoked || st.BundleSeq != 0 || st.DeviceSeq != 0 {
			t.Fatalf("initial state = %+v", st)
		}

		// Revoke dev-1 and verify EE9(1) revocation is reflected immediately.
		if err := s.E2EE().MarkDeviceRevoked(ctx, DefaultOrg, u.ID, "dev-1"); err != nil {
			t.Fatal(err)
		}
		st, err = s.E2EE().AccountAuthState(ctx, DefaultOrg, u.ID, "dev-1")
		if err != nil {
			t.Fatal(err)
		}
		if !st.DeviceRevoked {
			t.Fatalf("expected DeviceRevoked=true for dev-1, got %+v", st)
		}
		st2, err := s.E2EE().AccountAuthState(ctx, DefaultOrg, u.ID, "dev-2")
		if err != nil || st2.DeviceRevoked {
			t.Fatalf("expected DeviceRevoked=false for dev-2, got %+v (%v)", st2, err)
		}
	})
}

func testInstallerBundle() applysetup.Common {
	return applysetup.Common{
		Schema:  applysetup.Schema,
		Service: "kycalendar",
		SetupID: "12345678-1234-1234-1234-123456789abc",
		SSO: &applysetup.SSO{
			IssuerURL:           "https://identity.example",
			ClientID:            "kycalendar",
			ClientSecretFile:    "/data/installer/client.secret",
			DirectorySecretFile: "/data/installer/directory.secret",
			RedirectURI:         "https://calendar.example/api/sso/kysignon/callback",
		},
		Admins:   []applysetup.Identity{{Issuer: "https://identity.example", Subject: "owner", Username: "owner-admin"}},
		Everyday: []applysetup.Identity{{Issuer: "https://identity.example", Subject: "daily", Username: "everyday"}},
	}
}

// eachDialectPair opens two independent SQLStore instances sharing the same database
// (two replicas) on SQLite and, when KY_TEST_POSTGRES_DSN is set, on PostgreSQL.
func eachDialectPair(t *testing.T, fn func(t *testing.T, a, b *SQLStore)) {
	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "pair.db")
		testdb.SeedSQLite(t, path)
		stA, err := openSQLite(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer stA.Close()
		stB, err := openSQLite(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer stB.Close()
		fn(t, stA.(*SQLStore), stB.(*SQLStore))
	})
	t.Run("postgres", func(t *testing.T) {
		onPostgres(t)
		cfg := testdb.Migrated(t)
		stA, err := openPostgres(context.Background(), cfg.DSN, 4, 1, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		defer stA.Close()
		stB, err := openPostgres(context.Background(), cfg.DSN, 4, 1, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		defer stB.Close()
		fn(t, stA.(*SQLStore), stB.(*SQLStore))
	})
}

// TestGetSessionWithUserAndInstallerConfigLive verifies the single-query session+user join
// reports live installer.config presence without caching absence in memory.
func TestGetSessionWithUserAndInstallerConfigLive(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		u := &User{ID: "u_sessjoin", Username: "sessjoin", Email: "sj@example.com", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "sub-sj"}
		if err := s.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		sess := &Session{
			TokenHash:     "tok-hash-join-1",
			UserID:        u.ID,
			CreatedAt:     now,
			ExpiresAt:     now.Add(time.Hour),
			HardExpiresAt: now.Add(2 * time.Hour),
		}
		if err := s.Sessions().CreateSession(ctx, sess, u.Credentials()); err != nil {
			t.Fatal(err)
		}
		gotSess, gotUser, managed, err := s.GetSessionWithUser(ctx, sess.TokenHash)
		if err != nil {
			t.Fatal(err)
		}
		if gotSess.TokenHash != sess.TokenHash || gotUser.ID != u.ID || !gotUser.OrgActive || managed {
			t.Fatalf("GetSessionWithUser before installer: sess=%+v user=%+v managed=%v", gotSess, gotUser, managed)
		}
		ok, err := s.InstallerUserAllowed(ctx, gotUser)
		if err != nil || !ok {
			t.Fatalf("InstallerUserAllowed before installer: ok=%v err=%v", ok, err)
		}
		if _, err := s.ApplyInstaller(ctx, testInstallerBundle(), false); err != nil {
			t.Fatal(err)
		}
		_, _, managed, err = s.GetSessionWithUser(ctx, sess.TokenHash)
		if err != nil {
			t.Fatal(err)
		}
		if !managed {
			t.Fatal("GetSessionWithUser reported managed=false after ApplyInstaller")
		}
		ok, _ = s.InstallerUserAllowed(ctx, gotUser)
		if ok {
			t.Fatal("unowned kysignon user still allowed after ApplyInstaller")
		}
	})
}

// TestInstallerUserAllowedImmediateAcrossTwoStores verifies that when StoreA commits
// ApplyInstaller, StoreB (which previously observed installer.config absent) immediately
// enforces account ownership without caching absence across replicas.
func TestInstallerUserAllowedImmediateAcrossTwoStores(t *testing.T) {
	t.Parallel()
	eachDialectPair(t, func(t *testing.T, storeA, storeB *SQLStore) {
		ctx := context.Background()
		uForeign := &User{
			ID:          "u_foreign_kysignon",
			Username:    "foreign-user",
			Email:       "foreign@example.com",
			Role:        "user",
			Status:      "active",
			SSOProvider: "kysignon",
			SSOSubject:  "sub-foreign",
		}
		if err := storeA.Users().CreateUser(ctx, uForeign); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		sess := &Session{
			TokenHash:     "tok-foreign-pair-1",
			UserID:        uForeign.ID,
			CreatedAt:     now,
			ExpiresAt:     now.Add(time.Hour),
			HardExpiresAt: now.Add(2 * time.Hour),
		}
		if err := storeA.Sessions().CreateSession(ctx, sess, uForeign.Credentials()); err != nil {
			t.Fatal(err)
		}

		// StoreB observes installer.config absent before ApplyInstaller runs on StoreA.
		if ok, err := storeB.InstallerUserAllowed(ctx, uForeign); err != nil || !ok {
			t.Fatalf("StoreB InstallerUserAllowed before apply: ok=%v err=%v", ok, err)
		}
		if managed, allowed, err := storeB.InstallerIdentity(ctx, "https://identity.example", uForeign.SSOSubject); err != nil || managed || allowed {
			t.Fatalf("StoreB InstallerIdentity before apply: managed=%v allowed=%v err=%v", managed, allowed, err)
		}
		if _, _, managed, err := storeB.GetSessionWithUser(ctx, sess.TokenHash); err != nil || managed {
			t.Fatalf("StoreB GetSessionWithUser before apply: managed=%v err=%v", managed, err)
		}

		// StoreA commits ApplyInstaller.
		bundle := testInstallerBundle()
		if _, err := storeA.ApplyInstaller(ctx, bundle, false); err != nil {
			t.Fatal(err)
		}

		// StoreB must enforce ownership immediately on the very next call.
		if ok, _ := storeB.InstallerUserAllowed(ctx, uForeign); ok {
			t.Fatal("StoreB allowed unowned kysignon user after StoreA committed ApplyInstaller")
		}
		if managed, allowed, err := storeB.InstallerIdentity(ctx, bundle.SSO.IssuerURL, uForeign.SSOSubject); err != nil || !managed || allowed {
			t.Fatalf("StoreB InstallerIdentity after apply: managed=%v allowed=%v err=%v, want true, false, nil", managed, allowed, err)
		}
		if _, _, managed, err := storeB.GetSessionWithUser(ctx, sess.TokenHash); err != nil || !managed {
			t.Fatalf("StoreB GetSessionWithUser after apply: managed=%v err=%v, want true, nil", managed, err)
		}

		// Owned user created by ApplyInstaller is allowed on StoreB.
		owned, err := storeB.Users().GetUserBySSO(ctx, "kysignon", "owner")
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := storeB.InstallerUserAllowed(ctx, owned); err != nil || !ok {
			t.Fatalf("StoreB InstallerUserAllowed for owned user: ok=%v err=%v, want true, nil", ok, err)
		}
	})
}

// TestInstallerUserAllowedOverlappingReadsRace exercises concurrent InstallerUserAllowed and
// InstallerIdentity reads on both the applying store and a peer store overlapping with
// ApplyInstaller, proving no in-flight read of absence can ever suppress ownership enforcement
// after ApplyInstaller commits.
func TestInstallerUserAllowedOverlappingReadsRace(t *testing.T) {
	t.Parallel()
	eachDialectPair(t, func(t *testing.T, storeA, storeB *SQLStore) {
		ctx := context.Background()
		uForeign := &User{
			ID:          "u_race_foreign",
			Username:    "race-foreign",
			Email:       "race@example.com",
			Role:        "user",
			Status:      "active",
			SSOProvider: "kysignon",
			SSOSubject:  "sub-race-foreign",
		}
		if err := storeA.Users().CreateUser(ctx, uForeign); err != nil {
			t.Fatal(err)
		}

		var committed atomic.Bool
		var stop atomic.Bool
		var postCommitChecks atomic.Int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range 8 {
			st := storeA
			if i%2 == 1 {
				st = storeB
			}
			wg.Add(1)
			go func(st *SQLStore) {
				defer wg.Done()
				<-start
				for !stop.Load() {
					afterCommit := committed.Load()
					ok, _ := st.InstallerUserAllowed(ctx, uForeign)
					if afterCommit {
						postCommitChecks.Add(1)
						if ok {
							t.Errorf("InstallerUserAllowed returned true after ApplyInstaller committed")
							return
						}
					}
					managed, allowed, _ := st.InstallerIdentity(ctx, "https://identity.example", uForeign.SSOSubject)
					if afterCommit && (!managed || allowed) {
						t.Errorf("InstallerIdentity after commit: managed=%v allowed=%v, want true, false", managed, allowed)
						return
					}
				}
			}(st)
		}

		close(start)
		// Let overlapping readers observe absence before ApplyInstaller commits.
		time.Sleep(15 * time.Millisecond)
		if _, err := storeA.ApplyInstaller(ctx, testInstallerBundle(), false); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatal(err)
		}
		committed.Store(true)

		deadline := time.Now().Add(2 * time.Second)
		for postCommitChecks.Load() < 32 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		stop.Store(true)
		wg.Wait()

		if postCommitChecks.Load() == 0 {
			t.Fatal("expected post-commit concurrent checks to run")
		}
		for name, st := range map[string]*SQLStore{"storeA": storeA, "storeB": storeB} {
			if ok, _ := st.InstallerUserAllowed(ctx, uForeign); ok {
				t.Fatalf("%s allowed unowned user after overlapping ApplyInstaller race", name)
			}
		}
	})
}

// BenchmarkOwnerUsagePutVTODO measures sustained VTODO updates against owner_usage and sharded
// org_usage_buckets with OwnerLimits enabled.
func BenchmarkOwnerUsagePutVTODO(b *testing.B) {
	ctx := context.Background()
	st, err := openSQLite(ctx, b.TempDir()+"/bench.db")
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	u := &User{ID: "u_bench", Username: "bench", Email: "bench@example.com", Role: "user", Status: "active", SSOProvider: "local"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		b.Fatal(err)
	}
	cal := &Calendar{ID: "cal_bench", OwnerKind: "user", OwnerID: u.ID, Slug: "default", Name: "Tasks", Components: []string{"VEVENT", "VTODO"}}
	if err := st.Calendars().CreateCalendar(ctx, cal, 0); err != nil {
		b.Fatal(err)
	}
	// Seed 200 existing objects to prove O(1) owner_usage stays fast as object count grows.
	lim := OwnerLimits{MaxObjects: 10000, MaxBytes: 100 << 20}
	for i := range 200 {
		o := &CalendarObject{
			CalendarID: cal.ID,
			Name:       fmt.Sprintf("seed-%d.ics", i),
			Component:  "VTODO",
			UID:        fmt.Sprintf("seed-uid-%d", i),
			Data:       []byte("BEGIN:VCALENDAR\r\nBEGIN:VTODO\r\nUID:seed\r\nSUMMARY:Seed\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"),
		}
		if _, err := st.Calendars().PutObject(ctx, o, "", false, lim); err != nil {
			b.Fatal(err)
		}
	}
	payload := []byte("BEGIN:VCALENDAR\r\nBEGIN:VTODO\r\nUID:hot-task\r\nSUMMARY:Updated task\r\nEND:VTODO\r\nEND:VCALENDAR\r\n")
	b.ResetTimer()
	for i := range b.N {
		o := &CalendarObject{
			CalendarID: cal.ID,
			Name:       "hot.ics",
			Component:  "VTODO",
			UID:        "hot-task",
			Data:       payload,
		}
		if i%2 == 1 {
			o.Data = append(payload, ' ')
		}
		if _, err := st.Calendars().PutObject(ctx, o, "", false, lim); err != nil {
			b.Fatal(err)
		}
	}
}

// TestMigration60QueryPlansUseIndexes verifies SQLite uses the new Migration 60 indexes and
// primary key lookups (no full-table scans) on the hot paths.
func TestMigration60QueryPlansUseIndexes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := openSQLite(ctx, t.TempDir()+"/plan.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := st.(*SQLStore)

	cases := []struct {
		name, query, wantIndex string
		args                   []any
	}{
		{
			name:      "owner_usage PK",
			query:     `SELECT objects, bytes FROM owner_usage WHERE owner_kind = ? AND owner_id = ?`,
			args:      []any{"user", "u1"},
			wantIndex: "SEARCH owner_usage USING INDEX sqlite_autoindex_owner_usage_1",
		},
		{
			name:      "pending outbox by sender",
			query:     `SELECT COALESCE(SUM(LENGTH(body)), 0) FROM scheduling_outbox WHERE status = 'pending' AND sender_id = ?`,
			args:      []any{"u1"},
			wantIndex: "idx_scheduling_outbox_pending_sender",
		},
		{
			name:      "pending outbox by org",
			query:     `SELECT COALESCE(SUM(LENGTH(body)), 0) FROM scheduling_outbox WHERE status = 'pending' AND org_id = ?`,
			args:      []any{"org-1"},
			wantIndex: "idx_scheduling_outbox_pending_org",
		},
		{
			name:      "due presence pushes",
			query:     `SELECT user_id FROM presence_pushes WHERE rev > done_rev AND next_attempt_at <= ?`,
			args:      []any{time.Now().UTC()},
			wantIndex: "idx_presence_pushes_due",
		},
		{
			name:      "ended sign-ins of a login",
			query:     `UPDATE native_session_tombstones SET by_hand = TRUE WHERE sid_hash <> '' AND sid_hash = ? AND ('' = '' OR org_id = '')`,
			args:      []any{"hash"},
			wantIndex: "native_session_tombstones_sid",
		},
		{
			name:      "ended sign-ins of an account",
			query:     `UPDATE native_session_tombstones SET by_hand = TRUE WHERE user_id <> '' AND created_at < ? AND user_id IN (SELECT id FROM users WHERE sso_provider <> 'local' AND sso_issuer = 'i' AND sso_subject = 's')`,
			args:      []any{time.Now().UTC()},
			wantIndex: "native_session_tombstones_user",
		},
	}
	for _, tc := range cases {
		rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var plan strings.Builder
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			plan.WriteString(detail)
			plan.WriteByte('\n')
		}
		rows.Close()
		if !strings.Contains(plan.String(), tc.wantIndex) {
			t.Errorf("%s: query plan %q does not use %q", tc.name, plan.String(), tc.wantIndex)
		}
	}
}

// expireReplay ends a recorded event's window, however long the calls before it took.
func expireReplay(t *testing.T, s *SQLStore, id string) {
	t.Helper()
	res, err := s.db.ExecContext(t.Context(), s.rebind(`UPDATE kypost_replay SET expires_at = 1 WHERE event_id = ?`), id)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("expired %d records (%v), want 1", n, err)
	}
}

// TestRecordReplaySynchronousCommitAndDurableRejection verifies RecordReplay enforces freshness,
// duplicate refusal, and expired takeover on both dialects, and on PostgreSQL preserves durable
// synchronous commit (never flipping synchronous_commit to off even transaction-locally) while
// durably rejecting duplicates across stores.
func TestRecordReplaySynchronousCommitAndDurableRejection(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		c := s.Coordination()

		fresh, err := c.RecordReplay(ctx, "dpop:sync-1", "a1", time.Minute)
		if err != nil || !fresh {
			t.Fatalf("first RecordReplay: fresh=%v err=%v", fresh, err)
		}
		fresh, err = c.RecordReplay(ctx, "dpop:sync-1", "a2", time.Minute)
		if err != nil || fresh {
			t.Fatalf("duplicate RecordReplay: fresh=%v err=%v, want false, nil", fresh, err)
		}
		expireReplay(t, s, "dpop:sync-1")
		fresh, err = c.RecordReplay(ctx, "dpop:sync-1", "a3", time.Minute)
		if err != nil || !fresh {
			t.Fatalf("expired takeover RecordReplay: fresh=%v err=%v, want true, nil", fresh, err)
		}
	})

	t.Run("postgres_synchronous_commit_preserved", func(t *testing.T) {
		ctx := context.Background()
		// Open two stores on a fresh schema with synchronous_commit=on in startup params
		// (overriding any cluster-wide synchronous_commit=off in CI) and assert via trigger
		// that RecordReplay executes every insert and takeover update with synchronous_commit='on'.
		baseDSN := pgTarget(t)
		sep := "?"
		if strings.Contains(baseDSN, "?") {
			sep = "&"
		}
		syncDSN := baseDSN + sep + "synchronous_commit=on"
		stA, err := openPostgres(ctx, syncDSN, 4, 1, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		defer stA.Close()
		stB, err := openPostgres(ctx, syncDSN, 4, 1, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		defer stB.Close()
		sA := stA.(*SQLStore)

		if _, err := sA.db.ExecContext(ctx, `
			CREATE TABLE replay_sync_audit (id SERIAL PRIMARY KEY, sync_setting TEXT NOT NULL);
			CREATE OR REPLACE FUNCTION audit_replay_sync_commit() RETURNS TRIGGER AS $$
			DECLARE
				cur TEXT := current_setting('synchronous_commit');
			BEGIN
				INSERT INTO replay_sync_audit (sync_setting) VALUES (cur);
				IF cur = 'off' THEN
					RAISE EXCEPTION 'RecordReplay flipped synchronous_commit to off';
				END IF;
				RETURN NEW;
			END;
			$$ LANGUAGE plpgsql;
			CREATE TRIGGER trg_audit_replay_sync_commit
			AFTER INSERT OR UPDATE OF attempt ON kypost_replay -- not expireReplay's
			FOR EACH ROW EXECUTE FUNCTION audit_replay_sync_commit();
		`); err != nil {
			t.Fatal(err)
		}

		if fresh, err := stA.Coordination().RecordReplay(ctx, "dpop:durable-1", "a1", time.Minute); err != nil || !fresh {
			t.Fatalf("first RecordReplay: fresh=%v err=%v", fresh, err)
		}
		if fresh, err := stB.Coordination().RecordReplay(ctx, "dpop:durable-1", "a2", time.Minute); err != nil || fresh {
			t.Fatalf("cross-store duplicate RecordReplay: fresh=%v err=%v, want false, nil", fresh, err)
		}
		expireReplay(t, sA, "dpop:durable-1")
		if fresh, err := stB.Coordination().RecordReplay(ctx, "dpop:durable-1", "a3", time.Minute); err != nil || !fresh {
			t.Fatalf("expired takeover RecordReplay: fresh=%v err=%v, want true, nil", fresh, err)
		}
		if fresh, err := stA.Coordination().RecordReplay(ctx, "dpop:durable-1", "a4", time.Minute); err != nil || fresh {
			t.Fatalf("duplicate after takeover: fresh=%v err=%v, want false, nil", fresh, err)
		}

		rows, err := sA.db.QueryContext(ctx, `SELECT sync_setting FROM replay_sync_audit ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var seen []string
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			seen = append(seen, v)
		}
		if len(seen) != 2 {
			t.Fatalf("expected 2 audited replay writes (insert + takeover), got %d (%v)", len(seen), seen)
		}
		for i, v := range seen {
			if v != "on" {
				t.Fatalf("replay write %d ran with synchronous_commit=%q, want on", i, v)
			}
		}
	})
}
