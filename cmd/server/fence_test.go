package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// useMarks keeps the restore marks in memory for the test.
func useMarks(t *testing.T) *testdb.Marks {
	t.Helper()
	marks, before := testdb.NewMarks(), restoreMarks
	restoreMarks = func(config.ObjectStorageConfig) (store.RestoreMarks, error) { return marks, nil }
	t.Cleanup(func() { restoreMarks = before })
	return marks
}

// started opens cfg's database as a start does, up to serving.
func started(t *testing.T, cfg *config.Config) store.Store {
	t.Helper()
	st, err := openDatabase(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := prepareStart(t.Context(), cfg, st); err != nil {
		t.Fatal(err)
	}
	if err := st.RaiseRestoreMark(t.Context()); err != nil {
		t.Fatal(err)
	}
	return st
}

// A multi-tenant server stops when its database is restored under it, no server starts on that database,
// and the command, which only reports without -confirm, makes it start again.
func TestFenceRestoredDatabaseCommand(t *testing.T) {
	requirePostgres(t)
	t.Setenv("KY_ADMIN_PASSWORD", adminPassword)
	useMarks(t)
	wait, look := fenceWait, fenceLook
	fenceWait, fenceLook = 50*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { fenceWait, fenceLook = wait, look })
	cfg := multiConfig(t, testdb.Migrated(t))
	started(t, cfg).Close()
	restore := testdb.Backup(t, cfg.Database)

	st := started(t, cfg)
	exited := make(chan int, 1)
	go stopWhenRestored(st, func(code int) { exited <- code })
	restore()
	if err := testdb.UntilConnected(func() error {
		_, err := st.Settings().GetSetting(t.Context(), store.TenancySetting)
		return err
	}); err == nil {
		t.Fatal("the running server reads the restored database")
	}
	select {
	case code := <-exited:
		if code != 1 {
			t.Fatalf("exit %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the running server goes on")
	}
	st.Close()
	if _, err := openDatabase(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "fence-restored-database") {
		t.Fatalf("a start: %v", err)
	}

	f := &store.RestoredFence{Restore: "r1", Reason: "test"}
	run := func(cfg *config.Config, confirm string, f *store.RestoredFence) (string, error) {
		t.Helper()
		var out bytes.Buffer
		err := fenceRestored(t.Context(), cfg, confirm, f, &out)
		return out.String(), err
	}
	refused := func(name, want string, change func(*config.Config)) {
		t.Helper()
		other := *cfg
		change(&other)
		if out, err := run(&other, strings.Join(other.Tenancy.Cells, ","), f); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
	refused("another staff org", "another deployment", func(c *config.Config) { c.Tenancy.StaffOrg = "org-other" })
	refused("other cells", "another deployment", func(c *config.Config) { c.Tenancy.Cells = []string{"us-west-1"} })
	refused("another key", "KY_ENCRYPTION_KEY", func(c *config.Config) { c.Security.EncryptionKey = bytes.Repeat([]byte{9}, 32) })
	refused("single-tenant", "multi-tenant", func(c *config.Config) { c.Tenancy.Multi = false })
	if _, err := run(cfg, "us-east-2", f); err == nil || !strings.Contains(err.Error(), "us-east-2,us-east-3") {
		t.Errorf("one of two cells confirmed: %v", err)
	}
	out, err := run(cfg, "", nil)
	if !errors.Is(err, errNotFenced) || !strings.Contains(out, "The database is behind") {
		t.Fatalf("report: %v\n%s", err, out)
	}
	if _, err := openDatabase(t.Context(), cfg); err == nil {
		t.Fatal("the report or a refusal changed the database")
	}

	other := pgDB(t, cfg.Database.DSN)
	if err := other.Ping(); err != nil {
		t.Fatal(err)
	}
	if out, err := run(cfg, "us-east-3, us-east-2", f); !errors.Is(err, store.ErrOthersConnected) || !strings.Contains(out, "Waiting up to") {
		t.Fatalf("somebody connected: %v\n%s", err, out)
	}
	other.Close()

	// Through a pooler, whose own session leaves the database only a while after the last sign-in.
	pooled := *cfg
	pooled.Database = pooler(t, cfg.Database, 300*time.Millisecond)
	fenceWait = 20 * time.Second
	if out, err := run(&pooled, "us-east-3, us-east-2", f); err != nil || !strings.Contains(out, "Waiting up to") || !strings.Contains(out, "Done.") {
		t.Fatalf("fence: %v\n%s", err, out)
	}
	if out, err := run(cfg, "us-east-3,us-east-2", f); err != nil || !strings.Contains(out, "Already fenced for r1") {
		t.Fatalf("again: %v\n%s", err, out)
	}
	started(t, cfg).Close()
	if _, err := run(cfg, "us-east-3,us-east-2", f); !errors.Is(err, store.ErrFenceUsed) {
		t.Fatalf("used since: %v", err)
	}
}

// pooler is a relay to db that does what PgBouncer's auth_query does: each new client makes it use a
// session of its own in the database, which it closes once idle has passed since the last use.
func pooler(t *testing.T, db config.DatabaseConfig, idle time.Duration) config.DatabaseConfig {
	t.Helper()
	own := pgDB(t, db.DSN)
	own.SetMaxOpenConns(1)
	own.SetConnMaxIdleTime(idle)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	target := testdb.PostgresTarget(t, db.DSN)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = own.Ping()
			up, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			go func() { defer up.Close(); _, _ = io.Copy(up, c) }()
			go func() { defer c.Close(); _, _ = io.Copy(c, up) }()
		}
	}()
	db.DSN = strings.Replace(db.DSN, target, ln.Addr().String(), 1)
	return db
}

// Arguments are refused before the configuration is read.
func TestFenceRestoredDatabaseArguments(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"now"}, "usage: "},
		{[]string{"-restore-id", "r1"}, "usage: "},
		{[]string{"-reason", "x"}, "usage: "},
		{[]string{"-confirm", "c1"}, "-restore-id"},
		{[]string{"-confirm", "c1", "-restore-id", "r1"}, "-reason"},
		{[]string{"-confirm", "c1", "-restore-id", "a\nb", "-reason", "x"}, "-restore-id"},
	} {
		if err := runFenceRestored(c.args, &bytes.Buffer{}); err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%q: %v", c.args, err)
		}
	}
}

// A database with a newer schema is left alone.
func TestFenceableSchema(t *testing.T) {
	cfg := &config.Config{Tenancy: config.TenancyConfig{Multi: true, StaffOrg: "s", Cells: []string{"c"}}}
	r := store.RestoredReport{Schema: 5, Known: 5, Tenancy: store.Tenancy{Multi: true, Staff: "s", Cell: "c"}}
	if err := fenceable(cfg, r); err != nil {
		t.Fatal(err)
	}
	r.Schema++
	if fenceable(cfg, r) == nil {
		t.Fatal("a newer schema")
	}
}
