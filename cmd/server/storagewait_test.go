package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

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

	marks.Fail(errors.New("down"))
	var st store.Store
	opened := make(chan error, 1)
	go func() {
		opened <- w.until(t.Context(), func() (err error) { st, err = openDatabase(t.Context(), cfg); return err })
	}()
	waitStatus(t, "http://"+w.addr+"/readyz", http.StatusServiceUnavailable, 10*time.Second)
	for path, want := range map[string]string{"/livez": `200 {"status":"ok"}`, "/readyz": `503 {"status":"unready","waiting_for":"object_storage"}`, "/api/auth/me": "503 "} {
		res, err := http.Get("http://" + w.addr + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if got := fmt.Sprintf("%d %s", res.StatusCode, body); !strings.HasPrefix(got, want) {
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

	// The first mark waits the same way.
	marks.Fail(errors.New("down again"))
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
}
