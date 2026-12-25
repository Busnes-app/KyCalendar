package main

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/testdb"
	"github.com/Busnes-app/kycalendar/internal/worker"
)

// Two idle multi-tenant replicas wired as runConfiguredServer wires them (wake listener,
// sign-in follow, the election and every scheduled job) send at most a fixed number of
// statements and open few database sessions in an idle minute. Before the waking jobs, the
// 5 s pollers, the 2 s election retries on fresh connections and the 5 s sign-in reads sent
// about 140 statements a minute besides pings, and opened about 30 sessions.
func TestIdleStatementBudget(t *testing.T) {
	dsn := requirePostgres(t)
	t.Setenv("KY_ADMIN_PASSWORD", adminPassword)
	db := testdb.Config(t)
	count := newStatementCounter(t, testdb.PostgresTarget(t, dsn))
	u, err := url.Parse(db.DSN)
	if err != nil {
		t.Fatal(err)
	}
	u.Host = count.addr()
	db.DSN = u.String()
	db.MaxIdleConns = 25 // the production default (KY_DB_MAX_IDLE_CONNS: KY_DB_MAX_OPEN_CONNS), not the tests' one

	ctx, stop := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	t.Cleanup(stop)
	useMarks(t)
	for range 2 {
		cfg := multiConfig(t, db)
		cfg.SSO = config.SSOConfig{Enabled: true, AutoProvision: true, KySignOnIssuer: "https://id.idle.test", KySignOnClientID: "kycalendar", KySignOnSecret: "s"}
		cfg.Calendar.Scheduling = config.SchedulingOn
		st, err := openDatabase(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		if err := prepareStart(ctx, cfg, st); err != nil {
			t.Fatal(err)
		}
		if err := st.RaiseRestoreMark(ctx); err != nil {
			t.Fatal(err)
		}
		srv := api.NewServer(cfg, st)
		t.Cleanup(srv.StopDetached)
		if err := srv.LoadSignIn(ctx); err != nil {
			t.Fatal(err)
		}
		wg.Add(3)
		go func() { defer wg.Done(); st.ListenWakes(ctx) }()
		go func() { defer wg.Done(); srv.FollowSignIn(ctx) }()
		go func() {
			defer wg.Done()
			client := recoveryclient.NewClient(recoveryclient.Options{})
			worker.Run(ctx, st.Coordination(), workerOptions(st), scheduledJobs(cfg, st, srv, client, time.Minute))
		}()
	}
	time.Sleep(20 * time.Second) // the election, its grace and every AtStart job
	before, pings0, sessions0 := count.read()
	time.Sleep(time.Minute)
	after, pings1, sessions1 := count.read()
	statements, pings, sessions := after-before, pings1-pings0, sessions1-sessions0
	t.Logf("idle minute: %d statements, %d pings, %d new sessions", statements, pings, sessions)
	// About 30 now (about 140 before): the minute jobs, each waking job's slow poll, the
	// election retry every 10 s and the sign-in safety poll.
	if statements > 70 {
		t.Errorf("an idle minute sent %d statements, want at most 70", statements)
	}
	// The owner's lock probe once a second (store.ProbeBound) and pgx's ping of a pooled
	// connection idle for over a second before reuse.
	if pings > 110 {
		t.Errorf("an idle minute sent %d pings, want at most 110", pings)
	}
	// The minute jobs start together and can open a connection past the idle pool; a losing
	// election try no longer opens one (about 30 a minute before).
	if sessions > 8 {
		t.Errorf("an idle minute opened %d database sessions, want at most 8", sessions)
	}
}

// statementCounter relays loopback connections to PostgreSQL and counts what clients send:
// each Query or Execute message, pings apart, and each new session.
type statementCounter struct {
	ln                         net.Listener
	statements, pings, startup atomic.Int64
}

func newStatementCounter(t *testing.T, target string) *statementCounter {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &statementCounter{ln: ln}
	var conns sync.WaitGroup
	t.Cleanup(func() { _ = ln.Close(); conns.Wait() })
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				_ = in.Close()
				continue
			}
			conns.Add(2)
			go func() { defer conns.Done(); _, _ = io.Copy(in, up); _ = in.Close() }()
			go func() { defer conns.Done(); c.scan(io.TeeReader(in, up)); _ = up.Close() }()
		}
	}()
	return c
}

func (c *statementCounter) addr() string { return c.ln.Addr().String() }

func (c *statementCounter) read() (statements, pings, sessions int64) {
	return c.statements.Load(), c.pings.Load(), c.startup.Load()
}

// scan reads one client's frontend messages (sslmode=disable): untyped start-up packets, then
// typed messages. Q is a simple query (pgx's ping is "-- ping"), E an extended-protocol execute.
func (c *statementCounter) scan(r io.Reader) {
	head := make([]byte, 8)
	for {
		if _, err := io.ReadFull(r, head); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(head[:4])
		if code := binary.BigEndian.Uint32(head[4:]); code == 196608 { // protocol 3.0 start-up
			c.startup.Add(1)
			if _, err := io.CopyN(io.Discard, r, int64(n)-8); err != nil {
				return
			}
			break
		}
		if _, err := io.CopyN(io.Discard, r, int64(n)-8); err != nil { // SSL or GSS request
			return
		}
	}
	typ := make([]byte, 5)
	for {
		if _, err := io.ReadFull(r, typ); err != nil {
			return
		}
		body := make([]byte, binary.BigEndian.Uint32(typ[1:])-4)
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		switch {
		case typ[0] == 'Q' && string(body) == "-- ping\x00":
			c.pings.Add(1)
		case typ[0] == 'Q', typ[0] == 'E':
			c.statements.Add(1)
		}
	}
}
