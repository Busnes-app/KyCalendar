package store

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/testdb"
	"github.com/jackc/pgx/v5/stdlib"
)

// A connection the pool opens for waiting callers must not hang on a server that accepts the
// dial and never answers: database/sql dials for them in one background goroutine with no
// deadline of its own, so only the dial's own limit frees the slot. The callers get an answer
// within the connect timeout, and the pool recovers once new dials are answered again.
func TestPostgresPoolDialIsBounded(t *testing.T) {
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL only")
	}
	relay := testdb.NewRelay(t, testdb.PostgresTarget(t, cfg.DSN))
	pc, err := pgConfig(testdb.Via(t, cfg, relay).DSN)
	if err != nil {
		t.Fatal(err)
	}
	db := openPGPool(pc, 1, 1, time.Hour)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	held, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := held.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		err   error
		after time.Duration
	}
	answers := make(chan answer, 2)
	start := time.Now()
	for range 2 {
		go func() {
			qctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			var one int
			err := db.QueryRowContext(qctx, `SELECT 1`).Scan(&one)
			answers <- answer{err, time.Since(start)}
		}()
	}
	for db.Stats().WaitCount < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	// The only connection dies while new dials go unanswered: the pool dials its replacement.
	relay.HoldNew(true)
	if err := held.Raw(func(dc any) error { return dc.(*stdlib.Conn).Conn().Close(ctx) }); err != nil {
		t.Fatal(err)
	}
	_ = held.Close()
	time.Sleep(time.Second)
	relay.HoldNew(false)
	ok := 0
	for range 2 {
		a := <-answers
		if a.after > pgConnectTimeout+3*time.Second {
			t.Fatalf("a caller waited %s for a connection: %v", a.after, a.err)
		}
		if a.err == nil {
			ok++
		}
	}
	if ok == 0 {
		t.Fatal("no caller got a connection once dials were answered again")
	}
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("pool did not recover: %v", err)
	}
}

// Each pooled connection gets its own end of life within the last fifth of the lifetime, and one
// past it is replaced the next time it is taken.
func TestPostgresPoolSpreadsConnectionLifetimes(t *testing.T) {
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL only")
	}
	pc, err := pgConfig(cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	if pc.ConnectTimeout != pgConnectTimeout {
		t.Fatalf("connect timeout %s, want %s", pc.ConnectTimeout, pgConnectTimeout)
	}
	db := openPGPool(pc, 1, 1, time.Hour)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	pid := func(expire bool) int {
		t.Helper()
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		var n int
		if err := c.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		_ = c.Raw(func(dc any) error {
			data := dc.(*stdlib.Conn).Conn().PgConn().CustomData()
			at, _ := data[pgExpiresKey].(time.Time)
			if left := time.Until(at); left < 47*time.Minute || left > time.Hour {
				t.Errorf("connection ends in %s, want 48 to 60 minutes", left)
			}
			if expire {
				data[pgExpiresKey] = time.Now().Add(-time.Second)
			}
			return nil
		})
		return n
	}
	first := pid(false)
	if again := pid(true); again != first {
		t.Fatalf("a live connection was replaced: %d then %d", first, again)
	}
	time.Sleep(1100 * time.Millisecond) // past stdlib's one-second reset check interval
	if after := pid(false); after == first {
		t.Fatal("a connection past its end of life was reused")
	}
}

// A DSN's own nonzero connect_timeout is kept.
func TestPGConfigKeepsTheDSNConnectTimeout(t *testing.T) {
	for dsn, want := range map[string]time.Duration{
		"postgres://u@127.0.0.1:5432/d":                    pgConnectTimeout,
		"postgres://u@127.0.0.1:5432/d?connect_timeout=2":  2 * time.Second,
		"host=127.0.0.1 user=u dbname=d connect_timeout=9": 9 * time.Second,
	} {
		t.Setenv("PGCONNECT_TIMEOUT", "")
		cfg, err := pgConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ConnectTimeout != want {
			t.Errorf("%s: connect timeout %s, want %s", dsn, cfg.ConnectTimeout, want)
		}
	}
}
