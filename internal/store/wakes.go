package store

import (
	"context"
	"database/sql"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Wake topics: committed work a waiting job should pick up now instead of at its next poll.
const (
	WakeOutbox   = "outbox"   // a scheduling message was queued
	WakeMeetings = "meetings" // a video meeting or a member's busy blocks are owed to KyMessages
	WakeStorage  = "storage"  // an org's storage report is marked for refresh
	WakeSignIn   = "signin"   // the stored sign-in settings changed
)

var wakeTopics = []string{WakeOutbox, WakeMeetings, WakeStorage, WakeSignIn}

// wakeChannel is the PostgreSQL NOTIFY channel; the payload is "<schema> <topic>", so
// schemas sharing one database never wake each other.
const wakeChannel = "kycalendar_wake"

// wakeRetry is how long ListenWakes waits before listening again after a failure.
var wakeRetry = 5 * time.Second

func newWakes() map[string]chan struct{} {
	m := make(map[string]chan struct{}, len(wakeTopics))
	for _, t := range wakeTopics {
		m[t] = make(chan struct{}, 1)
	}
	return m
}

// Wake is topic's signal in this process. Signals coalesce: one pending wake stands for any
// number. A wake is only a hint; waiters keep a slow poll, so a lost one only delays.
func (s *SQLStore) Wake(topic string) <-chan struct{} { return s.wakes[topic] }

func (s *SQLStore) signal(topic string) {
	select {
	case s.wakes[topic] <- struct{}{}:
	default:
	}
}

// wake announces topic when q's transaction commits: on PostgreSQL a NOTIFY every replica's
// ListenWakes receives, delivered only on commit. SQLite has one process, signalled at once;
// its single connection keeps the waiter's read behind this commit.
func (s *SQLStore) wake(ctx context.Context, q txQuerier, topic string) error {
	if s.driver != "postgres" {
		s.signal(topic)
		return nil
	}
	_, err := q.ExecContext(ctx, `SELECT pg_notify('`+wakeChannel+`', current_schema() || ' ' || $1)`, topic)
	return err
}

// wakeIf is wake when res changed a row.
func (s *SQLStore) wakeIf(ctx context.Context, q txQuerier, res sql.Result, topic string) error {
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return s.wake(ctx, q, topic)
}

// ListenWakes relays every replica's wakes into this process until ctx ends, on a connection
// of its own outside the pool (KY_DB_MAX_OPEN_CONNS does not count it). Each time it starts
// listening it signals every topic, for any wake sent while it was not. A no-op on SQLite.
func (s *SQLStore) ListenWakes(ctx context.Context) {
	if s.driver != "postgres" {
		return
	}
	for ctx.Err() == nil {
		if err := s.listenWakes(ctx); err != nil && ctx.Err() == nil {
			log.Printf("[STORE] wake listener: %s; polling until it reconnects", LogText(err))
		}
		select {
		case <-ctx.Done():
		case <-time.After(wakeRetry):
		}
	}
}

func (s *SQLStore) listenWakes(ctx context.Context) error {
	conn, err := pgx.ConnectConfig(ctx, s.pgConfig)
	if err != nil {
		return err
	}
	defer func() {
		closing, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Close(closing)
	}()
	var schema string
	if err := conn.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `LISTEN `+wakeChannel); err != nil {
		return err
	}
	for _, t := range wakeTopics {
		s.signal(t)
	}
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		if sch, topic, ok := strings.Cut(n.Payload, " "); ok && sch == schema {
			if _, known := s.wakes[topic]; known {
				s.signal(topic)
			}
		}
	}
}
