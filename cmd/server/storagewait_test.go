package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// A server that starts while the object storage is away doesn't end: it says so in /readyz, stays alive,
// goes on as soon as there is an answer, and leaves the address to the server itself. Every other error,
// a restored database first of all, ends the start at once.
func TestAStartWaitsForTheObjectStorage(t *testing.T) {
	requirePostgres(t)
	marks := useMarks(t)
	retry := storageRetry
	storageRetry = 20 * time.Millisecond
	t.Cleanup(func() { storageRetry = retry })
	cfg := multiConfig(t, testdb.Migrated(t))
	w := &storageWait{addr: fmt.Sprintf("127.0.0.1:%d", freePort(t))}
	t.Cleanup(w.close)
	if err := w.listen(); err != nil {
		t.Fatal(err)
	}

	marks.Fail(fmt.Errorf("%w: down", store.ErrRestoreMarks))
	var st store.Store
	opened := make(chan error, 1)
	go func() {
		opened <- w.until(t.Context(), func() (err error) { st, err = openDatabase(t.Context(), cfg); return err })
	}()
	waitFor(t, func() bool { return strings.Contains(asked(t, w.addr, "/readyz"), "waiting_for") })
	for path, want := range map[string]string{"/livez": `200 {"status":"ok"}`, "/readyz": `503 {"status":"unready","waiting_for":"object_storage"}`, "/api/auth/me": "503 "} {
		if got := asked(t, w.addr, path); !strings.HasPrefix(got, want) {
			t.Errorf("%s: %s, want %s", path, got, want)
		}
	}
	marks.Fail(nil)
	select {
	case err := <-opened:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting")
	}
	defer st.Close()
	if got := asked(t, w.addr, "/readyz"); got != `503 {"status":"unready"}`+"\n" {
		t.Errorf("after the answer: %s", got)
	}

	// The first mark waits the same way.
	marks.Fail(fmt.Errorf("%w: down again", store.ErrRestoreMarks))
	tries := 0
	if err := w.until(t.Context(), func() error {
		if tries++; tries == 3 {
			marks.Fail(nil)
		}
		return st.RaiseRestoreMark(t.Context())
	}); err != nil || tries != 3 {
		t.Fatalf("%v after %d tries", err, tries)
	}
	w.close()
	ln, err := net.Listen("tcp", w.addr)
	if err != nil {
		t.Fatalf("the address is still taken: %v", err)
	}
	ln.Close()

	restored := store.RestoredError{Database: 1, Bucket: 2}
	if err := w.until(t.Context(), func() error { return restored }); !errors.Is(err, restored) {
		t.Fatalf("a restored database: %v", err)
	}
	refusal := errors.New("403")
	marks.Fail(refusal)
	if err := w.until(t.Context(), func() error { return st.RaiseRestoreMark(t.Context()) }); !errors.Is(err, refusal) {
		t.Fatalf("a refusal: %v", err)
	}
}

// asked is the status and body of path at addr, or "" while nothing listens there.
func asked(t *testing.T, addr, path string) string {
	t.Helper()
	res, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + path)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return fmt.Sprintf("%d %s", res.StatusCode, body)
}

// waitFor waits up to a minute for ok.
func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(time.Minute); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("still waiting")
		}
	}
}

// close frees the address even before the waiting server has taken over its listener.
func TestTheWaitFreesTheAddressAtOnce(t *testing.T) {
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	for range 200 {
		w := &storageWait{addr: addr}
		if err := w.listen(); err != nil {
			t.Fatal(err)
		}
		w.close()
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		ln.Close()
	}
}

// guardMarks is the bucket of TestAMultiTenantServerStartsBehindTheGuard's child: every database has mark,
// and no new one is taken. With 0 it never answers.
type guardMarks int64

func (m guardMarks) Highest(ctx context.Context, _, _ string) (int64, error) {
	if m == 0 {
		<-ctx.Done()
		return 0, fmt.Errorf("%w: %w", store.ErrRestoreMarks, ctx.Err())
	}
	return int64(m), nil
}
func (m guardMarks) Any(context.Context, string) (bool, error) { return true, nil }
func (m guardMarks) Set(context.Context, string, string, int64) error {
	return fmt.Errorf("%w: no new mark", store.ErrRestoreMarks)
}

// The server itself, as a process: on a database behind its bucket it ends before it serves, and on any
// other it doesn't serve before its new mark is in the bucket. While its first question is still open, it
// already says that it is alive.
func TestAMultiTenantServerStartsBehindTheGuard(t *testing.T) {
	if dsn := os.Getenv("KYCAL_GUARD_DB"); dsn != "" {
		mark, _ := strconv.ParseInt(os.Getenv("KYCAL_GUARD_MARK"), 10, 64)
		restoreMarks = func(config.ObjectStorageConfig) (store.RestoreMarks, error) { return guardMarks(mark), nil }
		cfg := multiConfig(t, config.DatabaseConfig{Driver: "postgres", DSN: dsn})
		cfg.Server.Port, _ = strconv.Atoi(os.Getenv("KYCAL_GUARD_PORT"))
		runConfiguredServer(cfg)
		return
	}
	requirePostgres(t)
	useMarks(t)
	cfg := multiConfig(t, testdb.Migrated(t))
	t.Setenv("KY_ADMIN_PASSWORD", adminPassword)
	st := started(t, cfg)
	mark, err := st.Settings().GetSetting(t.Context(), "restore_mark")
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	for _, c := range []struct{ mark, want string }{{mark + "0", "was restored from a backup"}, {mark, "no new mark"}, {"0", "deadline exceeded"}} {
		port := freePort(t)
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAMultiTenantServerStartsBehindTheGuard$")
		cmd.Env = append(os.Environ(), "KYCAL_GUARD_DB="+cfg.Database.DSN, "KYCAL_GUARD_MARK="+c.mark, fmt.Sprintf("KYCAL_GUARD_PORT=%d", port), "PUSH_RELAY_URL=", "APNS_RELAY_URL=")
		read, write := io.Pipe()
		cmd.Stdout, cmd.Stderr = write, write
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { _ = cmd.Wait(); write.Close() }()
		if c.mark == "0" {
			addr, got := fmt.Sprintf("127.0.0.1:%d", port), ""
			go func() { <-ctx.Done(); read.Close() }()
			waitFor(t, func() bool { got = asked(t, addr, "/livez"); return got != "" })
			if ready := asked(t, addr, "/readyz"); !strings.HasPrefix(got, "200 ") || ready != `503 {"status":"unready"}`+"\n" {
				t.Errorf("before the storage's first answer: /livez %s, /readyz %s", got, ready)
			}
		}
		var out strings.Builder
		for lines := bufio.NewScanner(read); lines.Scan() && !strings.Contains(out.String(), c.want); {
			out.WriteString(lines.Text() + "\n")
			if strings.Contains(lines.Text(), "listening on") {
				t.Errorf("mark %s: serves: %s", c.mark, lines.Text())
			}
		}
		cancel()
		if !strings.Contains(out.String(), c.want) {
			t.Fatalf("mark %s: no %q in\n%s", c.mark, c.want, out.String())
		}
		_, _ = io.Copy(io.Discard, read) // until it has ended
	}
}
