package api

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// A driver's error quotes the value it refused or the server it dialled. The log names the kind of
// failure and the client hears neither.
func TestAnUnavailableStoreLogsNoAddress(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	s, _ := davInternalServer(t)

	const who = "person@example.org"
	_, refused := pgx.Connect(t.Context(), "postgres://person%40example.org@127.0.0.1:1/calendar?sslmode=disable&connect_timeout=1")
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, lite := db.Exec(`SELECT "` + who + `".x`)
	driver := map[string]bool{"PostgreSQL refused it, SQLSTATE 22P02": true, "SQLite refused it, code 1": true, "no connection": true}
	for want, err := range map[string]error{
		"PostgreSQL refused it, SQLSTATE 22P02": fmt.Errorf("reading %s: %w", who, &pgconn.PgError{Severity: "ERROR", Code: "22P02", Message: `invalid input syntax for type bigint: "` + who + `"`}),
		"SQLite refused it, code 1":             lite,
		"no connection":                         refused,
		"timed out":                             fmt.Errorf("%s: %w", who, context.DeadlineExceeded),
		"cancelled":                             fmt.Errorf("%s: %w", who, context.Canceled),
		"a row is missing":                      fmt.Errorf("%s: %w", who, sql.ErrNoRows),
		"unexpected *errors.errorString":        errors.New(who),
	} {
		if err == nil || !strings.Contains(err.Error(), who) {
			t.Fatalf("%s: the error itself names nobody: %v", want, err)
		}
		if got := store.Cause(err); got != want {
			t.Errorf("Cause: %q, want %q", got, want)
		}
		if text := store.LogText(err); strings.Contains(text, who) != !driver[want] {
			t.Errorf("LogText: %q for %q", text, want)
		}
		logs.Reset()
		w := httptest.NewRecorder()
		s.writeUnavailable(w, err)
		if !strings.HasSuffix(logs.String(), "[API] unavailable: "+want+"\n") {
			t.Errorf("logged %q, want %q", logs.String(), want)
		}
		if w.Code != 503 || w.Header().Get("Retry-After") != "5" || strings.Contains(w.Body.String(), who) || strings.Contains(w.Body.String(), want) {
			t.Errorf("answered %d %v %s", w.Code, w.Header(), w.Body)
		}
	}
}
