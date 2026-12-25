package testdb

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Busnes-app/kycalendar/internal/config"
)

// Backup copies the PostgreSQL database of Migrated's cfg. The function it returns puts the copy in the
// database's place, as a restore does: every connection ends and the name leads to another database.
// Nothing may be connected during Backup itself.
func Backup(t *testing.T, cfg config.DatabaseConfig) (restore func()) {
	t.Helper()
	u, err := url.Parse(cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	name := strings.TrimPrefix(u.Path, "/")
	u.Path = "/postgres"
	admin, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	copied := "t_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	run := func(statements ...string) {
		t.Helper()
		pgCloneMu.Lock()
		defer pgCloneMu.Unlock()
		for _, statement := range statements {
			if _, err := admin.ExecContext(context.Background(), statement); err != nil {
				t.Fatalf("testdb: %s: %v", statement, err)
			}
		}
	}
	run("CREATE DATABASE " + copied + " TEMPLATE " + name)
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP DATABASE "+copied+" WITH (FORCE)")
		_ = admin.Close()
	})
	return func() {
		t.Helper()
		run("DROP DATABASE "+name+" WITH (FORCE)", "CREATE DATABASE "+name+" TEMPLATE "+copied)
	}
}

// UntilConnected asks until the answer comes from a new connection: after a restore the first ones may
// still take a connection of the pool that has ended (SQLSTATE 57P01).
func UntilConnected(ask func() error) (err error) {
	for range 20 {
		var ended interface{ SQLState() string }
		if err = ask(); !errors.As(err, &ended) || ended.SQLState() != "57P01" {
			return err
		}
	}
	return err
}

// Marks is a bucket of restore marks (store.RestoreMarks) in memory. Err fails every call.
type Marks struct {
	mu    sync.Mutex
	marks map[string]int64
	err   error
	asked int
}

func NewMarks() *Marks { return &Marks{marks: map[string]int64{}} }

func (m *Marks) lock() func() { m.mu.Lock(); return m.mu.Unlock }

// Fail makes every call fail with err, or none with nil.
func (m *Marks) Fail(err error) { defer m.lock()(); m.err = err }

// Clear deletes every mark.
func (m *Marks) Clear() { defer m.lock()(); clear(m.marks) }

// Asked is how many questions were asked.
func (m *Marks) Asked() int { defer m.lock()(); return m.asked }

// All is a copy of the marks by "<cell>/<id>".
func (m *Marks) All() map[string]int64 {
	defer m.lock()()
	out := map[string]int64{}
	for k, v := range m.marks {
		out[k] = v
	}
	return out
}

func (m *Marks) Highest(_ context.Context, cell, id string) (int64, error) {
	defer m.lock()()
	m.asked++
	return m.marks[cell+"/"+id], m.err
}

func (m *Marks) Any(_ context.Context, cell string) (bool, error) {
	defer m.lock()()
	m.asked++
	for k, mark := range m.marks {
		if strings.HasPrefix(k, cell+"/") && mark != 1 { // store.FirstRestoreMark
			return true, m.err
		}
	}
	return false, m.err
}

func (m *Marks) Set(_ context.Context, cell, id string, mark int64) error {
	defer m.lock()()
	if m.err != nil {
		return m.err
	}
	m.marks[cell+"/"+id] = max(mark, m.marks[cell+"/"+id])
	return nil
}
