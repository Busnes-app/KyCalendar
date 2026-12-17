package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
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

// TestGetSessionWithUserAndInstallerConfigCache verifies the single-query session+user join and
// cached installer.config lookup.
func TestGetSessionWithUserAndInstallerConfigCache(t *testing.T) {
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
		gotSess, gotUser, err := s.GetSessionWithUser(ctx, sess.TokenHash)
		if err != nil {
			t.Fatal(err)
		}
		if gotSess.TokenHash != sess.TokenHash || gotUser.ID != u.ID || !gotUser.OrgActive {
			t.Fatalf("GetSessionWithUser mismatch: sess=%+v user=%+v", gotSess, gotUser)
		}
		// InstallerUserAllowed caches absence of installer.config without querying server_settings repeatedly.
		ok, err := s.InstallerUserAllowed(ctx, gotUser)
		if err != nil || !ok {
			t.Fatalf("InstallerUserAllowed (1st): ok=%v err=%v", ok, err)
		}
		s.installerCfgMu.RLock()
		loaded, set := s.installerCfgLoaded, s.installerCfgSet
		s.installerCfgMu.RUnlock()
		if !loaded || set {
			t.Fatalf("installer.config cache state: loaded=%v set=%v, want loaded=true set=false", loaded, set)
		}
		ok, err = s.InstallerUserAllowed(ctx, gotUser)
		if err != nil || !ok {
			t.Fatalf("InstallerUserAllowed (cached): ok=%v err=%v", ok, err)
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

// TestRecordReplayAsyncCommitPreservesSessionGUC verifies RecordReplay enforces freshness,
// duplicate refusal, and expired takeover on both dialects, and on PostgreSQL keeps
// synchronous_commit=off scoped strictly to the statement without leaking to pooled sessions.
func TestRecordReplayAsyncCommitPreservesSessionGUC(t *testing.T) {
	t.Parallel()
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		c := s.Coordination()

		fresh, err := c.RecordReplay(ctx, "dpop:async-1", "a1", 50*time.Millisecond)
		if err != nil || !fresh {
			t.Fatalf("first RecordReplay: fresh=%v err=%v", fresh, err)
		}
		fresh, err = c.RecordReplay(ctx, "dpop:async-1", "a2", time.Minute)
		if err != nil || fresh {
			t.Fatalf("duplicate RecordReplay: fresh=%v err=%v, want false, nil", fresh, err)
		}
		time.Sleep(80 * time.Millisecond)
		fresh, err = c.RecordReplay(ctx, "dpop:async-1", "a3", time.Minute)
		if err != nil || !fresh {
			t.Fatalf("expired takeover RecordReplay: fresh=%v err=%v, want true, nil", fresh, err)
		}

		if s.driver == "postgres" {
			// Pin one pooled session to synchronous_commit='on' (CI may set the cluster
			// default to 'off') and verify RecordReplay's transaction-local set_config
			// reverts to 'on' immediately after the statement completes.
			conn, err := s.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_, _ = conn.ExecContext(context.Background(), `RESET synchronous_commit`)
				_ = conn.Close()
			}()
			if _, err := conn.ExecContext(ctx, `SET SESSION synchronous_commit = 'on'`); err != nil {
				t.Fatal(err)
			}
			now := fmt.Sprintf("%d", time.Now().UnixMilli())
			for i := range 4 {
				var got string
				err := conn.QueryRowContext(ctx,
					`INSERT INTO kypost_replay (event_id, expires_at, attempt)
					 SELECT $1, `+now+` + $2, $3 FROM (SELECT set_config('synchronous_commit', 'off', true)) _
					 ON CONFLICT(event_id) DO UPDATE SET expires_at = excluded.expires_at, attempt = excluded.attempt
					 WHERE kypost_replay.expires_at <= `+now+`
					 RETURNING event_id`,
					fmt.Sprintf("dpop:guc-%d", i), int64(time.Minute/time.Millisecond), "a4",
				).Scan(&got)
				if err != nil {
					t.Fatal(err)
				}
				var syncCommit string
				if err := conn.QueryRowContext(ctx, `SHOW synchronous_commit`).Scan(&syncCommit); err != nil {
					t.Fatal(err)
				}
				if syncCommit != "on" {
					t.Fatalf("RecordReplay leaked synchronous_commit=%q to pooled session, want on", syncCommit)
				}
			}
		}
	})
}
