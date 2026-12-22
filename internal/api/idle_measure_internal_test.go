package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kycalendar/internal/backup"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/worker"
)

// idleJobs mirrors cmd/server's scheduledJobs in multi-tenant mode (prune and the backup run
// itself aside: daily, and off here).
func idleJobs(s *Server) []worker.Job {
	st := s.store
	return []worker.Job{
		{Name: "subscriptions", Every: time.Minute, Run: s.RefreshDueSubscriptions},
		{Name: "outbox-expiry", Every: time.Minute, Run: func(ctx context.Context) { _, _ = st.Calendars().ExpireOutbox(ctx, time.Now()) }},
		{Name: "deliveries", Every: 5 * time.Second, Idle: time.Minute, Wake: st.Wake(store.WakeOutbox), Poll: s.DeliverScheduled},
		{Name: "meetings", Every: 5 * time.Second, Idle: time.Minute, Wake: st.Wake(store.WakeMeetings), Poll: func(ctx context.Context) bool {
			m := s.SyncMeetings(ctx)
			return s.SyncPresence(ctx) || m
		}},
		{Name: "orgs", Every: OrgsInterval, AtStart: true, Run: s.SyncOrgs},
		{Name: "org-purge", Every: OrgsInterval, Run: s.PurgeDeletedOrgs},
		{Name: "storage-refresh", Every: 5 * time.Second, Idle: time.Minute, Wake: st.Wake(store.WakeStorage), Poll: s.SyncStorageRefresh},
		{Name: "suite-groups", Every: SuiteGroupsInterval, AtStart: true, Run: s.SyncSuiteGroups},
		{Name: "coordination-cleanup", Every: 10 * time.Minute, AtStart: true, Run: func(ctx context.Context) { _ = st.Coordination().CleanExpired(ctx) }},
		{Name: "booking-prune", Every: time.Minute, Run: s.PruneBookings},
		{Name: "backup", Every: time.Minute, Run: func(ctx context.Context) {
			_, _ = backup.WithRunLock(ctx, st, func(ctx context.Context) error {
				_ = backup.Settings(ctx, st.Settings())
				return nil
			})
		}},
	}
}

// TestIdleMeasure is the idle measurement harness, run by hand (KY_IDLE_MEASURE=<duration>,
// PostgreSQL with pg_stat_statements loaded): three multi-tenant replicas on one database,
// each wired as runConfiguredServer wires it (sign-in follow, the election and its jobs), a
// seeded fixture of KY_IDLE_ORGS orgs answered by a KyIdentity double, a readiness probe per
// replica every 5 s, two canaries, and no user. It prints statements per second by query.
func TestIdleMeasure(t *testing.T) {
	window, err := time.ParseDuration(os.Getenv("KY_IDLE_MEASURE"))
	if err != nil || os.Getenv("KY_TEST_POSTGRES_DSN") == "" {
		t.Skip("set KY_IDLE_MEASURE to a duration and KY_TEST_POSTGRES_DSN to measure")
	}
	orgs, _ := strconv.Atoi(os.Getenv("KY_IDLE_ORGS"))
	if orgs == 0 {
		orgs = 300
	}
	ctx, stop := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop()

	first, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-staff": "active"})
	if err := first.store.RecordTenancy(ctx, true, "org-staff", []string{"us-east-2"}); err != nil {
		t.Fatal(err)
	}
	seedIdle(t, first.config.Database.DSN, orgs)
	if err := first.store.ServeCells([]string{"us-east-2"}); err != nil {
		t.Fatal(err)
	}
	idp.suite = idleSuite(t)

	var replicas []*Server
	for range 3 {
		cfg := *first.config
		cfg.Database.DataDir = t.TempDir()
		cfg.Database.MaxIdleConns = 25 // the production default (KY_DB_MAX_IDLE_CONNS: KY_DB_MAX_OPEN_CONNS)
		st, err := store.Open(ctx, cfg.Database)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		if err := st.ServeCells([]string{"us-east-2"}); err != nil {
			t.Fatal(err)
		}
		s := NewServer(&cfg, st)
		t.Cleanup(s.StopDetached)
		replicas = append(replicas, s)
	}
	for _, s := range replicas {
		s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", idp.URL, "kc", "", idp.Client()))
		saved, err := s.store.Settings().GetAllSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		d := signinDigest(saved)
		s.signinDigest.Store(&d)
		wg.Add(3)
		go func() { defer wg.Done(); s.store.ListenWakes(ctx) }()
		go func() { defer wg.Done(); s.FollowSignIn(ctx) }()
		go func() {
			defer wg.Done()
			worker.Run(ctx, s.store.Coordination(), worker.Options{Retry: 10 * time.Second, Grace: store.ProbeBound() + time.Second}, idleJobs(s))
		}()
	}
	var bases []string
	for _, s := range replicas {
		hs := httptest.NewServer(s)
		t.Cleanup(hs.Close)
		bases = append(bases, hs.URL)
	}
	probe := func(url string) {
		defer wg.Done()
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			if res, err := http.Get(url); err == nil {
				res.Body.Close()
			}
		}
	}
	for _, b := range bases {
		wg.Add(1)
		go probe(b + "/api/settings") // the Kubernetes readiness probe
	}
	wg.Add(2)
	go probe(bases[0] + "/healthz") // canaries
	go probe(bases[1] + "/healthz")

	stats, err := sql.Open("pgx", first.config.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer stats.Close()
	time.Sleep(75 * time.Second) // past elections, AtStart jobs and the first minute's passes
	if _, err := stats.Exec(`CREATE EXTENSION IF NOT EXISTS pg_stat_statements WITH SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if _, err := stats.Exec(`SELECT public.pg_stat_statements_reset()`); err != nil {
		t.Fatal(err)
	}
	counters := func() (sessions, xacts int64) {
		if err := stats.QueryRow(`SELECT sessions, xact_commit + xact_rollback FROM pg_stat_database WHERE datname = current_database()`).Scan(&sessions, &xacts); err != nil {
			t.Fatal(err)
		}
		return
	}
	s0, x0 := counters()
	start := time.Now()
	time.Sleep(window)
	elapsed := time.Since(start).Seconds()
	s1, x1 := counters()
	t.Logf("new sessions %.3f/s, transactions %.2f/s", float64(s1-s0)/elapsed, float64(x1-x0)/elapsed)
	rows, err := stats.Query(`SELECT calls, query FROM public.pg_stat_statements WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database()) ORDER BY calls DESC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var total int64
	for rows.Next() {
		var n int64
		var q string
		if err := rows.Scan(&n, &q); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(q, "pg_stat_statements") {
			continue
		}
		total += n
		t.Logf("%8.3f/s %6d  %.240s", float64(n)/elapsed, n, strings.Join(strings.Fields(q), " "))
	}
	t.Logf("TOTAL %.2f statements/s over %.0fs, %d orgs", float64(total)/elapsed, elapsed, orgs)
}

// idleSuite answers KyIdentity's suite directory for an idle cell: no org changes, no groups,
// and every storage report granted.
func idleSuite(t *testing.T) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/suite/orgs":
			fmt.Fprintf(w, `{"orgs":[],"next":%q}`, r.URL.Query().Get("since"))
		case "/api/suite/groups":
			fmt.Fprint(w, `{"groups":[]}`)
		case "/api/suite/storage":
			var in struct {
				Reports []suitedir.StorageReport `json:"reports"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			results := make([]map[string]any, 0, len(in.Reports))
			for _, v := range in.Reports {
				results = append(results, map[string]any{"org_id": v.OrgID, "result": "ok", "seq": v.Seq, "ceiling_bytes": v.UsedBytes + v.WantBytes, "ttl_seconds": 900, "pool_bytes": 100 << 30, "org_used_bytes": v.UsedBytes})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
		default:
			http.NotFound(w, r)
		}
	}
}

// seedIdle mirrors n orgs into cell us-east-2, each with two users holding a personal
// calendar of ten events, and settled storage grants of staggered ages.
func seedIdle(t *testing.T, dsn string, n int) {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`UPDATE orgs SET home_region = 'us-east-2'`,
		`INSERT INTO orgs (id, status, revision, seen_at, pool_since, home_region, pool_seq, pool_applied_seq, pool_report_used, pool_report_want, pool_ceiling, pool_sent_at, pool_expires_at)
		 SELECT '11111111-1111-4111-8111-' || lpad(i::text, 12, '0'), 'active', 1, extract(epoch FROM now()), extract(epoch FROM now()), 'us-east-2', 2, 2, 16777216, 67108864, 83886080, extract(epoch FROM now()) - (i % 240), extract(epoch FROM now()) + 900 - (i % 240)
		 FROM generate_series(1, ` + strconv.Itoa(n) + `) AS i`,
		`INSERT INTO org_usage_buckets (org_id, bucket, bytes) SELECT id, 0, 0 FROM orgs WHERE id LIKE '11111111-%'`,
		`INSERT INTO users (id, username, created_at, updated_at, org_id, sso_subject, sso_provider)
		 SELECT o.id || '-' || u, o.id || '-' || u, now(), now(), o.id, 'sub-' || o.id || '-' || u, 'kysignon'
		 FROM orgs o CROSS JOIN generate_series(1, 2) AS u WHERE o.id LIKE '11111111-%'`,
		`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, created_at, org_id)
		 SELECT id, 'user', id, 'personal', 'Personal', now(), org_id FROM users WHERE org_id LIKE '11111111-%'`,
		`INSERT INTO calendar_objects (calendar_id, name, uid, etag, data, first_start, last_end, modified_at, org_id)
		 SELECT c.id, i || '.ics', c.id || i, 'fixture', convert_to(repeat('x', 1024), 'UTF8'), 0, 1, now(), c.org_id
		 FROM calendars c CROSS JOIN generate_series(1, 10) AS i WHERE c.org_id LIKE '11111111-%'`,
		`ANALYZE`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
}
