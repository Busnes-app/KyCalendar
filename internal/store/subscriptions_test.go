package store_test

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func subscribed(t *testing.T, cs store.CalendarStore, id string) *store.Calendar {
	t.Helper()
	c := &store.Calendar{ID: id, OwnerKind: "user", OwnerID: "usr_a", Slug: "s-" + id, Name: "Work"}
	sub := &store.Subscription{URLSealed: "sealed", URLHost: "outlook.office365.com", NextCheckAt: time.Now()}
	if err := cs.CreateSubscribedCalendar(context.Background(), c, sub, 0, 0); err != nil {
		t.Fatal(err)
	}
	return c
}

func names(t *testing.T, cs store.CalendarStore, calID string) map[string]string {
	t.Helper()
	objs, err := cs.ListObjects(context.Background(), calID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, o := range objs {
		out[o.Name] = string(o.Data)
	}
	return out
}

func TestReplaceSubscriptionObjectsDiff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs, _ := calStore(t)
	c := subscribed(t, cs, "cal_sub")
	if got, err := cs.GetCalendarByID(ctx, c.ID); err != nil || !got.Subscribed {
		t.Fatalf("calendar reads back Subscribed=%v, %v", got != nil && got.Subscribed, err)
	}

	first := []*store.CalendarObject{obj("", "a.ics", "a", "A1", 1, i64(2)), obj("", "b.ics", "b", "B1", 1, i64(2)), obj("", "c.ics", "c", "C1", 1, nil)}
	if err := cs.ReplaceSubscriptionObjects(ctx, "usr_a", c.ID, first, store.OwnerLimits{}, "", nil); err != nil {
		t.Fatal(err)
	}
	after1, _ := cs.GetCalendarByID(ctx, c.ID)

	// Unchanged feed: no writes, no changes, no seq bump.
	same := []*store.CalendarObject{obj("", "a.ics", "a", "A1", 1, i64(2)), obj("", "b.ics", "b", "B1", 1, i64(2)), obj("", "c.ics", "c", "C1", 1, nil)}
	if err := cs.ReplaceSubscriptionObjects(ctx, "usr_a", c.ID, same, store.OwnerLimits{}, "", nil); err != nil {
		t.Fatal(err)
	}
	if again, _ := cs.GetCalendarByID(ctx, c.ID); again.Seq != after1.Seq {
		t.Fatalf("an unchanged feed moved seq %d -> %d", after1.Seq, again.Seq)
	}

	// a unchanged, b moved, c gone, d new: exactly three changes.
	next := []*store.CalendarObject{obj("", "a.ics", "a", "A1", 1, i64(2)), obj("", "b.ics", "b", "B2", 5, i64(6)), obj("", "d.ics", "d", "D1", 1, i64(2))}
	if err := cs.ReplaceSubscriptionObjects(ctx, "usr_a", c.ID, next, store.OwnerLimits{}, "", nil); err != nil {
		t.Fatal(err)
	}
	changes, err := cs.ChangesSince(ctx, c.ID, after1.Seq)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, ch := range changes {
		got[ch.Name] = ch.Deleted
	}
	if len(changes) != 3 || got["b.ics"] || !got["c.ics"] || got["d.ics"] {
		t.Fatalf("changes %+v, want b and d changed and c deleted", changes)
	}
	if n := names(t, cs, c.ID); len(n) != 3 || n["b.ics"] != "B2" || n["c.ics"] != "" || n["d.ics"] != "D1" {
		t.Fatalf("objects %v", n)
	}

	// An empty feed empties the calendar.
	if err := cs.ReplaceSubscriptionObjects(ctx, "usr_a", c.ID, nil, store.OwnerLimits{}, "", nil); err != nil {
		t.Fatal(err)
	}
	if n := names(t, cs, c.ID); len(n) != 0 {
		t.Fatalf("objects after an empty feed: %v", n)
	}
}

func TestSubscribedCalendarRefusesEventWrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs, plain := calStore(t)
	c := subscribed(t, cs, "cal_sub")
	if err := cs.ReplaceSubscriptionObjects(ctx, "usr_a", c.ID, []*store.CalendarObject{obj("", "a.ics", "a", "A1", 1, i64(2))}, store.OwnerLimits{}, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.PutObject(ctx, obj(c.ID, "new.ics", "n", "N", 1, i64(2)), "", false, store.OwnerLimits{}); !errors.Is(err, store.ErrReadOnly) {
		t.Errorf("create: %v, want ErrReadOnly", err)
	}
	if _, err := cs.PutObject(ctx, obj(c.ID, "a.ics", "a", "edited", 1, i64(2)), "*", false, store.OwnerLimits{}); !errors.Is(err, store.ErrReadOnly) {
		t.Errorf("overwrite: %v, want ErrReadOnly", err)
	}
	if err := cs.DeleteObject(ctx, c.ID, "a.ics", ""); !errors.Is(err, store.ErrReadOnly) {
		t.Errorf("delete: %v, want ErrReadOnly", err)
	}
	if n := names(t, cs, c.ID); n["a.ics"] != "A1" || len(n) != 1 {
		t.Fatalf("objects changed: %v", n)
	}
	// Renaming the calendar is still the owner's to do.
	name := "Work (Contoso)"
	if err := cs.UpdateCalendar(ctx, c.ID, &name, nil, nil); err != nil {
		t.Errorf("rename: %v", err)
	}
	// A normal calendar is untouched by the guard, and refresh never writes there.
	if _, err := cs.PutObject(ctx, obj(plain.ID, "p.ics", "p", "P", 1, i64(2)), "", false, store.OwnerLimits{}); err != nil {
		t.Errorf("plain calendar: %v", err)
	}
	if err := cs.ReplaceSubscriptionObjects(ctx, "usr_a", plain.ID, nil, store.OwnerLimits{}, "", nil); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("replace on a plain calendar: %v, want ErrNotFound", err)
	}
}

func TestSubscriptionLimitsAndQuota(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs, _ := calStore(t) // usr_a already owns one calendar
	sub := func(id string, maxCals, maxSubs int) error {
		return cs.CreateSubscribedCalendar(ctx, &store.Calendar{ID: id, OwnerKind: "user", OwnerID: "usr_a", Slug: id, Name: id},
			&store.Subscription{URLSealed: "x", URLHost: "h", NextCheckAt: time.Now()}, maxCals, maxSubs)
	}
	if err := sub("s1", 0, 1); err != nil {
		t.Fatal(err)
	}
	if err := sub("s2", 0, 1); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Errorf("second subscription over a limit of 1: %v", err)
	}
	if err := sub("s3", 2, 0); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Errorf("third calendar over a limit of 2: %v", err)
	}

	// The owner's object quota counts the new feed, not the content it replaces.
	lim := store.OwnerLimits{MaxObjects: 3}
	if _, err := cs.PutObject(ctx, obj("cal_1", "p.ics", "p", "P", 1, i64(2)), "", false, lim); err != nil {
		t.Fatal(err)
	}
	two := []*store.CalendarObject{obj("", "a.ics", "a", "A", 1, i64(2)), obj("", "b.ics", "b", "B", 1, i64(2))}
	if err := cs.ReplaceSubscriptionObjects(ctx, "usr_a", "s1", two, lim, "", nil); err != nil {
		t.Fatalf("2 + 1 within 3: %v", err)
	}
	if err := cs.ReplaceSubscriptionObjects(ctx, "usr_a", "s1", two, lim, "", nil); err != nil {
		t.Fatalf("the same 2 again: %v", err)
	}
	three := append(two, obj("", "c.ics", "c", "C", 1, i64(2)))
	if err := cs.ReplaceSubscriptionObjects(ctx, "usr_a", "s1", three, lim, "", nil); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("3 + 1 over 3: %v", err)
	}
	if n := names(t, cs, "s1"); len(n) != 2 {
		t.Fatalf("a refused feed changed the calendar: %v", n)
	}
	if err := cs.ReplaceSubscriptionObjects(ctx, "usr_a", "s1", two, store.OwnerLimits{MaxTotalBytes: 2}, "", nil); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("instance byte cap: %v", err)
	}
}

func TestSubscriptionCheckAndCascade(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs, _ := calStore(t)
	c := subscribed(t, cs, "cal_sub")
	due, err := cs.DueSubscriptions(ctx, time.Now().Add(time.Second), 10)
	if err != nil || len(due) != 1 || due[0].OwnerID != "usr_a" || due[0].RefreshedAt != nil {
		t.Fatalf("due: %v %+v", err, due)
	}
	now := time.Now().UTC().Truncate(time.Second)
	sub := due[0]
	sub.ETag, sub.Failures, sub.Error, sub.CheckedAt, sub.RefreshedAt, sub.NextCheckAt = `"v2"`, 0, "", &now, &now, now.Add(time.Hour)
	if err := cs.RecordSubscriptionCheck(ctx, sub); err != nil {
		t.Fatal(err)
	}
	if due, _ := cs.DueSubscriptions(ctx, now.Add(time.Minute), 10); len(due) != 0 {
		t.Fatalf("not due for an hour, listed: %+v", due)
	}
	got, err := cs.GetSubscription(ctx, c.ID)
	if err != nil || got.ETag != `"v2"` || got.RefreshedAt == nil || !got.RefreshedAt.Equal(now) {
		t.Fatalf("read back %+v %v", got, err)
	}

	// A new link and its content are one write: refused, nothing of either is stored.
	link := *got
	link.URLSealed, link.URLHost, link.ETag, link.LastModified, link.Failures = "sealed2", "calendar.google.com", "", "then", 1
	replace := func(lim store.OwnerLimits) error {
		return cs.ReplaceSubscriptionObjects(ctx, "usr_a", c.ID, []*store.CalendarObject{obj("", "n.ics", "n", "NEW", 1, i64(2)), obj("", "o.ics", "o", "NEW", 1, i64(2))}, lim, link.Claim, &link)
	}
	if link.Claim, err = cs.ClaimSubscription(ctx, c.ID, now); err != nil || link.Claim == "" {
		t.Fatalf("claim: %q %v", link.Claim, err)
	}
	if err := replace(store.OwnerLimits{MaxObjects: 1}); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("over the limit: %v", err)
	}
	if after, err := cs.GetSubscription(ctx, c.ID); err != nil || !reflect.DeepEqual(after, got) || len(names(t, cs, c.ID)) != 0 {
		t.Fatalf("a refused link stored %+v %v, had %+v", after, err, got)
	}
	if err := replace(store.OwnerLimits{}); err != nil {
		t.Fatal(err)
	}
	link.Claim = ""
	if after, err := cs.GetSubscription(ctx, c.ID); err != nil || !reflect.DeepEqual(after, &link) || len(names(t, cs, c.ID)) != 2 {
		t.Fatalf("the new link: %+v %v, want %+v", after, err, link)
	}
	if claim, err := cs.ClaimSubscription(ctx, c.ID, now); err != nil || claim == "" {
		t.Fatalf("the claim outlived the new link: %q %v", claim, err)
	}
	if err := cs.DeleteCalendar(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.GetSubscription(ctx, c.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("subscription outlived its calendar: %v", err)
	}
}

// A stop of the owner and a write of a check's result never overlap on PostgreSQL: a write that runs
// into a stop waits for it and stores nothing, and a stop waits for a write past its check.
func TestAStopAndASubscriptionWriteWaitForEachOther(t *testing.T) {
	cfg := testdb.Seeded(t)
	if cfg.Driver != "postgres" {
		t.Skip("postgres only: SQLite's single connection serialises the two")
	}
	ctx := t.Context()
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	raw, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	seedUsers(t, st, &store.User{ID: "usr_a", Username: "a", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "a"})
	cs := st.Calendars()
	c := subscribed(t, cs, "cal_stop")
	if err := cs.ReplaceSubscriptionObjects(ctx, "usr_a", c.ID, []*store.CalendarObject{obj("", "a.ics", "a", "OLD", 1, i64(2))}, store.OwnerLimits{}, "", nil); err != nil {
		t.Fatal(err)
	}
	stored := func() (string, store.Subscription) {
		t.Helper()
		sub, err := cs.GetSubscription(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return names(t, cs, c.ID)["a.ics"], *sub
	}
	// settle returns once done has an answer or n transactions wait for a row.
	settle := func(done chan error, n int) (err error, finished bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			select {
			case err := <-done:
				return err, true
			default:
			}
			var waiting int
			if err := raw.QueryRowContext(ctx, `SELECT COUNT(1) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event IN ('transactionid', 'tuple')`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting >= n {
				return nil, false
			}
		}
		t.Fatal("neither finished nor waiting")
		return nil, false
	}
	begin := func(query string) *sql.Tx {
		t.Helper()
		tx, err := raw.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
		return tx
	}

	var updates int64
	next := func() store.DirectoryOrder {
		updates++
		return store.DirectoryOrder{Revision: updates, Signed: time.Unix(updates, 0)}
	}
	for name, write := range map[string]struct {
		row string // a row the write needs after its check
		do  func() error
	}{
		"replace": {`SELECT 1 FROM calendars WHERE id = 'cal_stop' FOR UPDATE`, func() error {
			return cs.ReplaceSubscriptionObjects(ctx, "usr_a", c.ID, []*store.CalendarObject{obj("", "a.ics", "a", "NEW", 1, i64(2))}, store.OwnerLimits{}, "", nil)
		}},
		"link": {`SELECT 1 FROM calendar_subscriptions WHERE calendar_id = 'cal_stop' FOR UPDATE`, func() error {
			_, sub := stored()
			sub.URLSealed, sub.URLHost = "sealed-new", "new.example"
			return cs.ReplaceSubscriptionObjects(ctx, "usr_a", c.ID, []*store.CalendarObject{obj("", "a.ics", "a", "LINKED", 1, i64(2))}, store.OwnerLimits{}, "", &sub)
		}},
		"check": {`SELECT 1 FROM calendar_subscriptions WHERE calendar_id = 'cal_stop' FOR UPDATE`, func() error {
			_, sub := stored()
			sub.ETag, sub.Failures = "new", sub.Failures+1
			return cs.RecordSubscriptionCheck(ctx, &sub)
		}},
	} {
		data, sub := stored()

		// The stop is written but not committed when the write checks the owner.
		stop := begin(`UPDATE users SET status = '` + store.AccountPaused + `' WHERE id = 'usr_a'`)
		written := make(chan error, 1)
		go func() { written <- write.do() }()
		err, finished := settle(written, 1)
		if cerr := stop.Commit(); cerr != nil {
			t.Fatal(cerr)
		}
		if !finished {
			err = <-written
		}
		if !errors.Is(err, store.ErrOwnerPaused) {
			t.Errorf("%s during a stop: %v, want ErrOwnerPaused", name, err)
		}
		if d, s := stored(); d != data || !reflect.DeepEqual(s, sub) {
			t.Errorf("%s during a stop stored %s %+v, had %s %+v", name, d, s, data, sub)
		}
		if err := st.Users().ResumeSSOUser(ctx, "usr_a", next()); err != nil {
			t.Fatal(err)
		}

		// The write is past its check when the stop comes.
		held := begin(write.row)
		go func() { written <- write.do() }()
		if err, finished := settle(written, 1); finished {
			t.Fatalf("%s didn't wait for its row: %v", name, err)
		}
		stopped := make(chan error, 1)
		order := next()
		go func() { stopped <- st.Users().PauseSSOUser(ctx, "usr_a", order) }()
		if err, finished := settle(stopped, 2); finished {
			t.Errorf("%s: the stop was committed before the write was: %v", name, err)
			stopped <- nil
		}
		if err := held.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(<-written, <-stopped); err != nil {
			t.Errorf("%s then stop: %v", name, err)
		}
		if err := st.Users().ResumeSSOUser(ctx, "usr_a", next()); err != nil {
			t.Fatal(err)
		}
	}
}

// The subscriptions of a paused, disabled or removed owner, or of one who became an administrator, aren't due and take no write; once the
// owner is back they are due again and take the new version.
func TestSubscriptionsOfAStoppedOwnerWait(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, err := store.Open(ctx, testdb.Seeded(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	const issuer = "kyidentity https://id.example"
	seedUsers(t, st, &store.User{ID: "usr_a", Username: "a", Role: "user", Status: "active", SSOProvider: "kysignon", SSOIssuer: issuer, SSOSubject: "a"})
	users, cs := st.Users(), st.Calendars()
	c := subscribed(t, cs, "cal_wait")
	var updates int64
	next := func() store.DirectoryOrder {
		updates++
		return store.DirectoryOrder{Revision: updates, Signed: time.Unix(updates, 0)}
	}
	replace := func(data string) error {
		return cs.ReplaceSubscriptionObjects(ctx, "usr_a", c.ID, []*store.CalendarObject{obj("", "a.ics", "a", data, 1, i64(2))}, store.OwnerLimits{}, "", nil)
	}
	due := func() int {
		t.Helper()
		subs, err := cs.DueSubscriptions(ctx, time.Now().Add(time.Hour), 20)
		if err != nil {
			t.Fatal(err)
		}
		return len(subs)
	}
	resume := func() error { return users.ResumeSSOUser(ctx, "usr_a", next()) }
	enable := func() error { return users.EnableKyIdentityUser(ctx, store.System, "usr_a", issuer) }
	setRole := func(role string) error {
		db, q := store.DBForTest(st)
		_, err := db.ExecContext(ctx, q(`UPDATE users SET role = ? WHERE id = 'usr_a'`), role)
		return err
	}
	if err := replace("start"); err != nil {
		t.Fatal(err)
	}
	last := "start"
	for _, k := range []struct {
		name       string
		stop, back func() error
	}{
		{"paused", func() error { return users.PauseSSOUser(ctx, "usr_a", next()) }, resume},
		{"administrator", func() error { return setRole("admin") }, func() error { return setRole("user") }},
		{"disabled", func() error { return users.EndSSOUser(ctx, "usr_a", next()) }, resume},
		{"removed", func() error { return users.RevokeSSOUser(ctx, "usr_a", true) }, enable},
	} {
		if err := k.stop(); err != nil {
			t.Fatalf("%s: %v", k.name, err)
		}
		before, err := cs.GetSubscription(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if n := due(); n != 0 {
			t.Errorf("%s: %d due, want none", k.name, n)
		}
		if paused, err := cs.SubscriptionPaused(ctx, c.ID); err != nil || !paused {
			t.Errorf("%s: paused %v %v, want true", k.name, paused, err)
		}
		changed := *before
		changed.ETag, changed.Failures = "new", 3
		for what, err := range map[string]error{
			"replace": replace(k.name),
			"check":   cs.RecordSubscriptionCheck(ctx, &changed),
			"link":    cs.ReplaceSubscriptionObjects(ctx, "usr_a", c.ID, nil, store.OwnerLimits{}, "", &changed),
		} {
			if !errors.Is(err, store.ErrOwnerPaused) {
				t.Errorf("%s: %s: %v, want ErrOwnerPaused", k.name, what, err)
			}
		}
		if after, err := cs.GetSubscription(ctx, c.ID); err != nil || !reflect.DeepEqual(after, before) || names(t, cs, c.ID)["a.ics"] != last {
			t.Errorf("%s: stored %+v %v, had %+v", k.name, after, err, before)
		}

		if err := k.back(); err != nil {
			t.Fatalf("back from %s: %v", k.name, err)
		}
		if n := due(); n != 1 {
			t.Errorf("back from %s: %d due, want 1", k.name, n)
		}
		if err := replace(k.name); err != nil || names(t, cs, c.ID)["a.ics"] != k.name {
			t.Errorf("back from %s: %v %v", k.name, err, names(t, cs, c.ID))
		}
		last = k.name
	}
}

// One server checks a link at a time. The claim keeps the loop of every server and the refresh by hand away,
// ends with the check's outcome or a release, and by itself if its server stopped.
func TestASubscriptionIsClaimed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs, _ := calStore(t)
	c := subscribed(t, cs, "cal_sub")
	now := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	var held store.Claim
	got := func(what string, claim store.Claim, err error, want bool) {
		t.Helper()
		if err != nil || (claim != "") != want {
			t.Errorf("%s: claimed %q %v, want %v", what, claim, err, want)
		}
		if claim != "" {
			held = claim
		}
	}
	release := func() {
		t.Helper()
		if err := cs.ReleaseSubscription(ctx, c.ID, held); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(what string, at time.Time, want bool) {
		t.Helper()
		due, err := cs.DueSubscriptions(ctx, at, 10)
		if err != nil || (len(due) == 1) != want {
			t.Errorf("%s: %d due %v, want it listed: %v", what, len(due), err, want)
		}
		claim, err := cs.ClaimDueSubscription(ctx, c.ID, at)
		got(what, claim, err, want)
	}
	byHand := func(what string, at time.Time, want bool) {
		t.Helper()
		claim, err := cs.ClaimSubscriptionCheck(ctx, c.ID, at, at.Add(-time.Minute))
		got(what+", by hand", claim, err, want)
	}
	claim("free", now, true)
	claim("claimed", now.Add(time.Minute), false)
	byHand("claimed", now.Add(time.Minute), false)
	claim("its server stopped", now.Add(store.SubscriptionClaim), true)
	release()
	byHand("released", now, true)
	claim("claimed by hand", now.Add(time.Minute), false)
	sub, err := cs.GetSubscription(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	sub.Claim = held
	if err := cs.RecordSubscriptionCheck(ctx, sub); err != nil {
		t.Fatal(err)
	}
	claim("recorded and due again", now, true)
	link := func(what string, at time.Time, want bool) {
		t.Helper()
		claim, err := cs.ClaimSubscription(ctx, c.ID, at)
		got(what+", for a new link", claim, err, want)
	}
	link("a check runs", now.Add(time.Minute), false)
	release()
	link("free, not due", now.Add(-24*time.Hour), true)
	release()
	link("free", now, true)
	claim("a new link is loading", now.Add(time.Minute), false)
	byHand("a new link is loading", now.Add(time.Minute), false)
}

// A check may outlast its claim. Once another server has claimed the subscription, nothing the first one does
// late ends that claim or changes what is stored, also after the second one is done. The claim is what the
// database stored: PostgreSQL keeps microseconds, the times here have nanoseconds.
func TestALateCheckLeavesTheNextClaimAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs, _ := calStore(t)
	start := time.Now().UTC().Truncate(time.Second).Add(123456789 * time.Nanosecond)
	until := start.Add(store.SubscriptionClaim)
	c := &store.Calendar{ID: "cal_sub", OwnerKind: "user", OwnerID: "usr_a", Slug: "s", Name: "Work"}
	first := &store.Subscription{URLSealed: "sealed", URLHost: "outlook.office365.com", NextCheckAt: start, ClaimedUntil: &until}
	if err := cs.CreateSubscribedCalendar(ctx, c, first, 0, 0); err != nil {
		t.Fatal(err)
	}
	replace := func(what string, claim store.Claim, link *store.Subscription) error {
		return cs.ReplaceSubscriptionObjects(ctx, "usr_a", c.ID, []*store.CalendarObject{obj("", "a.ics", "a", what, 1, i64(2))}, store.OwnerLimits{}, claim, link)
	}
	if err := replace("FIRST", first.Claim, nil); err != nil {
		t.Fatalf("the first, in time: %v", err)
	}
	// Ended but taken by nobody: still the first one's.
	if err := replace("FIRST AGAIN", first.Claim, nil); err != nil {
		t.Fatalf("the first, with nobody else there: %v", err)
	}
	next, err := cs.ClaimDueSubscription(ctx, c.ID, until.Add(time.Microsecond))
	if err != nil || next == "" || next == first.Claim {
		t.Fatalf("the second: %q %v, the first had %q", next, err, first.Claim)
	}
	late := func(when, events string) {
		t.Helper()
		before, err := cs.GetSubscription(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		link := *before
		link.URLSealed, link.ETag, link.Failures, link.Claim = "older", "older", 7, first.Claim
		for _, w := range []struct {
			what string
			do   func() error
			want error
		}{
			{"record", func() error { return cs.RecordSubscriptionCheck(ctx, &link) }, store.ErrClaimLost},
			{"events", func() error { return replace("LATE", first.Claim, nil) }, store.ErrClaimLost},
			{"link", func() error { return replace("LATE", first.Claim, &link) }, store.ErrClaimLost},
			{"detach", func() error { return cs.DetachSubscription(ctx, "usr_a", c.ID, first.Claim) }, nil},
			{"release", func() error { return cs.ReleaseSubscription(ctx, c.ID, first.Claim) }, nil},
			{"delete", func() error { return cs.DeleteSubscribedCalendar(ctx, "usr_a", c.ID, first.Claim) }, store.ErrClaimLost},
		} {
			if err := w.do(); !errors.Is(err, w.want) {
				t.Errorf("%s, a late %s: %v, want %v", when, w.what, err, w.want)
			}
			if after, err := cs.GetSubscription(ctx, c.ID); err != nil || !reflect.DeepEqual(after, before) || names(t, cs, c.ID)["a.ics"] != events {
				t.Fatalf("%s, a late %s: stored %+v %v %v, had %+v", when, w.what, after, err, names(t, cs, c.ID), before)
			}
		}
	}
	late("while the second loads", "FIRST AGAIN")
	if claim, err := cs.ClaimSubscription(ctx, c.ID, until.Add(time.Minute)); err != nil || claim != "" {
		t.Fatalf("a third: %q %v, want the second's claim to stand", claim, err)
	}
	if err := replace("SECOND", next, nil); err != nil {
		t.Fatalf("the second's events: %v", err)
	}
	sub, err := cs.GetSubscription(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	sub.ETag, sub.Claim = "second", next
	if err := cs.RecordSubscriptionCheck(ctx, sub); err != nil {
		t.Fatalf("the second's outcome: %v", err)
	}
	late("after the second", "SECOND")

	// Whoever does hold the claim can delete the calendar, if it is still that owner's.
	third, err := cs.ClaimSubscription(ctx, c.ID, until.Add(time.Hour))
	if err != nil || third == "" {
		t.Fatalf("the third: %q %v", third, err)
	}
	if err := cs.DeleteSubscribedCalendar(ctx, "usr_b", c.ID, third); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleted for somebody else: %v, want ErrNotFound", err)
	}
	if err := cs.DeleteSubscribedCalendar(ctx, "usr_a", c.ID, third); err != nil {
		t.Errorf("deleted under its claim: %v", err)
	}
	if _, err := cs.GetCalendarByID(ctx, c.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the calendar after its deletion: %v, want ErrNotFound", err)
	}
}
