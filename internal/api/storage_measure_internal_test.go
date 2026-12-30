package api

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/worker"
)

// measuredServer is a second server on first's database, with delay added each way between them.
func measuredServer(t *testing.T, first *Server, delay time.Duration) *Server {
	t.Helper()
	cfg := *first.config
	cfg.Database.DataDir = t.TempDir()
	cfg.Database.MaxIdleConns = 25 // the production default
	if delay > 0 {
		u, err := url.Parse(cfg.Database.DSN)
		if err != nil {
			t.Fatal(err)
		}
		u.Host = delayProxy(t, u.Host, delay)
		cfg.Database.DSN = u.String()
	}
	st, err := store.Open(context.Background(), cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := NewServer(&cfg, st)
	t.Cleanup(s.StopDetached)
	s.signin.Store(first.signin.Load())
	return s
}

// delayProxy forwards TCP to target, holding each chunk back for delay.
func delayProxy(t *testing.T, target string, delay time.Duration) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	type chunk struct {
		at time.Time
		b  []byte
	}
	pipe := func(dst, src net.Conn) {
		defer dst.Close()
		held := make(chan chunk, 1024)
		go func() {
			defer close(held)
			for {
				b := make([]byte, 64<<10)
				n, err := src.Read(b)
				if n > 0 {
					held <- chunk{time.Now().Add(delay), b[:n]}
				}
				if err != nil {
					return
				}
			}
		}()
		for c := range held {
			time.Sleep(time.Until(c.at))
			_, _ = dst.Write(c.b)
		}
	}
	go func() {
		for {
			a, err := l.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", target)
			if err != nil {
				a.Close()
				continue
			}
			go pipe(a, b)
			go pipe(b, a)
		}
	}()
	return l.Addr().String()
}

func spread(d []time.Duration) string {
	if len(d) == 0 {
		return "none"
	}
	slices.Sort(d)
	return fmt.Sprintf("median %v, slowest %v of %d", d[len(d)/2].Round(100*time.Microsecond), d[len(d)-1].Round(100*time.Microsecond), len(d))
}

// TestStorageBacklogMeasure is run by hand (KY_STORAGE_MEASURE_ORGS=2000,10000, PostgreSQL;
// KY_STORAGE_MEASURE_DELAY adds a delay each way to the database): how long the first full pass
// after an outage of two hours takes to renew every org's grant, and how long one person's saves
// take meanwhile. The KyIdentity double answers at once, so its own time comes on top.
func TestStorageBacklogMeasure(t *testing.T) {
	sizes := os.Getenv("KY_STORAGE_MEASURE_ORGS")
	if sizes == "" || os.Getenv("KY_TEST_POSTGRES_DSN") == "" {
		t.Skip("set KY_STORAGE_MEASURE_ORGS and KY_TEST_POSTGRES_DSN to measure")
	}
	delay, _ := time.ParseDuration(os.Getenv("KY_STORAGE_MEASURE_DELAY"))
	for size := range strings.SplitSeq(sizes, ",") {
		orgs, err := strconv.Atoi(size)
		if err != nil {
			t.Fatal(err)
		}
		t.Run(size, func(t *testing.T) {
			ctx := context.Background()
			const own = "22222222-2222-4222-8222-222222222222"
			first, idp := multiTenantSignIn(t, "org-staff", map[string]string{own: "active"})
			first.config.Calendar.MaxBytesPerUser, first.config.Calendar.MaxBytesTotal = 0, 0
			seedIdle(t, first.config.Database.DSN, orgs)
			var down atomic.Bool
			var requests atomic.Int64
			answer := idleSuite(t)
			idp.suite = func(w http.ResponseWriter, r *http.Request) {
				if down.Load() {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				if r.URL.Path == "/api/suite/storage" {
					requests.Add(1)
				}
				answer(w, r)
			}
			s := measuredServer(t, first, delay)
			m := newPoolMember(t, s, idp, own, "ada")
			db, err := sql.Open("pgx", first.config.Database.DSN)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			down.Store(true)
			if _, err := db.Exec(`UPDATE orgs SET pool_seq=2, pool_applied_seq=2, pool_report_want=67108864, pool_ceiling=pool_report_used+67108864,
				pool_sent_at=extract(epoch FROM now())-7200, pool_expires_at=extract(epoch FROM now())-6300 WHERE id <> 'org-staff' AND id <> 'org-default'`); err != nil {
				t.Fatal(err)
			}
			for range 3 { // passes that got no answer
				_ = s.syncStoragePool(ctx)
			}
			due, err := s.store.StorageReportOrgs(ctx, false)
			if err != nil {
				t.Fatal(err)
			}

			stop, stopped := make(chan struct{}), make(chan struct{})
			var saves []time.Duration
			go func() {
				defer close(stopped)
				for {
					select {
					case <-stop:
						return
					case <-time.After(20 * time.Millisecond):
					}
					began := time.Now()
					if code, body := m.save(); code != http.StatusCreated {
						t.Errorf("save during the backlog: %d %s", code, body)
						return
					}
					saves = append(saves, time.Since(began))
				}
			}()
			down.Store(false)
			began := time.Now()
			if err := s.syncStoragePool(ctx); err != nil {
				t.Fatal(err)
			}
			took := time.Since(began)
			close(stop)
			<-stopped
			left, err := s.store.StorageReportOrgs(ctx, false)
			if err != nil || len(left) != 0 {
				t.Fatalf("still due after the pass: %d %v", len(left), err)
			}
			t.Logf("%d orgs due, %v more each way to the database: all renewed in %v by %d requests; saves meanwhile: %s",
				len(due), delay, took.Round(time.Millisecond), requests.Load(), spread(saves))
		})
	}
}

// TestStorageRefusalMeasure is run by hand (KY_STORAGE_MEASURE_REFUSAL=1, PostgreSQL; about two
// minutes): ten orgs save an event and load their calendar list all the time under the real jobs while KyIdentity first renews
// no grant, then stops answering a day after the last report it answered.
func TestStorageRefusalMeasure(t *testing.T) {
	if os.Getenv("KY_STORAGE_MEASURE_REFUSAL") == "" || os.Getenv("KY_TEST_POSTGRES_DSN") == "" {
		t.Skip("set KY_STORAGE_MEASURE_REFUSAL and KY_TEST_POSTGRES_DSN to measure")
	}
	ctx, stop := context.WithCancel(context.Background())
	var jobs sync.WaitGroup
	defer jobs.Wait()
	defer stop()
	pools := &storagePools{size: map[string]int64{}}
	var orgs []string
	states := map[string]string{}
	for i := range 10 {
		org := fmt.Sprintf("22222222-2222-4222-8222-%012d", i)
		orgs = append(orgs, org)
		states[org], pools.size[org] = "active", 1<<30
	}
	first, idp := multiTenantSignIn(t, "org-staff", states)
	first.config.Calendar.MaxBytesPerUser, first.config.Calendar.MaxBytesTotal = 0, 0
	var mu sync.Mutex
	answered := map[string]time.Time{} // the first answer per org since the last reset
	var down atomic.Bool
	other := idleSuite(t)
	idp.suite = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/suite/storage" {
			other(w, r)
			return
		}
		if down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		pools.ServeHTTP(w, r)
		mu.Lock()
		defer mu.Unlock()
		for _, org := range orgs {
			if _, ok := answered[org]; !ok && bytes.Contains(body, []byte(org)) {
				answered[org] = time.Now()
			}
		}
	}
	s := measuredServer(t, first, 0)
	var members []*poolMember
	for i, org := range orgs {
		members = append(members, newPoolMember(t, s, idp, org, fmt.Sprint("member", i)))
	}
	s.wantStoragePass(t)
	db, err := sql.Open("pgx", first.config.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	age := func(set string) {
		t.Helper()
		if _, err := db.Exec(`UPDATE orgs SET ` + set + ` WHERE id LIKE '22222222-%'`); err != nil {
			t.Fatal(err)
		}
	}
	jobs.Add(2)
	go func() { defer jobs.Done(); s.store.ListenWakes(ctx) }()
	go func() {
		defer jobs.Done()
		worker.Run(ctx, s.store.Coordination(), worker.Options{Retry: time.Second, Grace: time.Second}, idleJobs(s))
	}()

	each := func(do func(i int, m *poolMember)) {
		var wg sync.WaitGroup
		for i, m := range members {
			wg.Add(1)
			go func() { defer wg.Done(); do(i, m) }()
		}
		wg.Wait()
	}
	var reads atomic.Int64
	// try saves an event and loads the calendar list, which must always be answered.
	try := func(m *poolMember) int {
		code, _ := m.save()
		if got, body := m.do(http.MethodGet, "/api/calendars", ""); got != http.StatusOK {
			t.Errorf("read: %d %s", got, body)
		}
		reads.Add(1)
		return code
	}
	// until tries every 20 ms until the save gets code or done says so.
	until := func(m *poolMember, code int, done func() bool) {
		for limit := time.Now().Add(90 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
			switch got := try(m); {
			case got == code:
				return
			case got != http.StatusCreated || time.Now().After(limit):
				t.Errorf("save: %d", got)
				return
			}
		}
	}
	stays := func(m *poolMember, code int) {
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if got := try(m); got != code {
				t.Errorf("save once refused: %d", got)
				return
			}
		}
	}

	mu.Lock()
	clear(answered)
	mu.Unlock()
	for _, org := range orgs {
		pools.resize(org, 0)
	}
	age(`pool_sent_at = extract(epoch FROM now()) - 601`) // due at the next full pass
	var filled []time.Duration
	var grown []int64
	each(func(i int, m *poolMember) {
		var at time.Time
		until(m, 0, func() bool {
			mu.Lock()
			defer mu.Unlock()
			at = answered[orgs[i]]
			return !at.IsZero()
		})
		usage := func() int64 {
			sizes, err := s.store.Users().StoredBytes(ctx, []string{m.user})
			if err != nil {
				t.Error(err)
			}
			return sizes[m.user]
		}
		before := usage()
		m.fill()
		until(m, http.StatusInsufficientStorage, func() bool { return false })
		took := time.Since(at)
		mu.Lock()
		filled, grown = append(filled, took), append(grown, usage()-before)
		mu.Unlock()
		stays(m, http.StatusInsufficientStorage)
	})
	slices.Sort(grown)
	t.Logf("renewal refused: each org then stored at most %.2f MiB more, as fast as it could, and was refused after %s; %d reads, all answered",
		float64(grown[len(grown)-1])/(1<<20), spread(filled), reads.Swap(0))

	for _, org := range orgs {
		pools.resize(org, 1<<30)
	}
	s.wantStoragePass(t)
	down.Store(true)
	age(`pool_sent_at = extract(epoch FROM now()) - 86395, pool_expires_at = extract(epoch FROM now()) - 85495`)
	deadline := time.Now().Add(5 * time.Second)
	var after []time.Duration
	each(func(_ int, m *poolMember) {
		until(m, http.StatusServiceUnavailable, func() bool { return false })
		took := time.Since(deadline)
		mu.Lock()
		after = append(after, took)
		mu.Unlock()
		stays(m, http.StatusServiceUnavailable)
	})
	t.Logf("no answer: first refused save %s after 24 hours without one (whole seconds); %d reads, all answered", spread(after), reads.Load())
}
