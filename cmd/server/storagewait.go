package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
)

// storageRetry is how long a starting server waits between two questions to the object storage. Tests
// change it.
var storageRetry = 5 * time.Second

// storageWait keeps a starting multi-tenant server up while the object storage doesn't answer for the
// restore mark: without that answer it must not serve, and ending instead would only be restarted ever
// later. Meanwhile it listens at addr, so that /livez and /readyz say what is going on.
type storageWait struct {
	addr string
	ln   net.Listener
	srv  *http.Server
}

// until repeats step until the object storage answers, and returns every other error at once.
func (w *storageWait) until(ctx context.Context, step func() error) error {
	for {
		err := step()
		if !errors.Is(err, store.ErrRestoreMarks) {
			return err
		}
		log.Printf("[START] not serving yet: waiting for the object storage (KYCALENDAR_S3_*), next try in %s: %s", storageRetry, store.LogText(err))
		if err := w.listen(); err != nil {
			return err
		}
		select {
		case <-time.After(storageRetry):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (w *storageWait) listen() error {
	if w.srv != nil {
		return nil
	}
	ln, err := net.Listen("tcp", w.addr)
	if err != nil {
		return err
	}
	w.ln = ln
	w.srv = &http.Server{Handler: http.HandlerFunc(answerWaiting), ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	go func() { _ = w.srv.Serve(ln) }()
	return nil
}

func answerWaiting(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.Path == "/livez" {
		_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
		return
	}
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(`{"status":"unready","waiting_for":"object_storage"}` + "\n"))
}

// close frees the address for the server itself. srv alone may not have taken over the listener yet.
func (w *storageWait) close() {
	if w.srv != nil {
		_ = w.ln.Close()
		_ = w.srv.Close()
	}
}
