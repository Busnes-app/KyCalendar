package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/config"
)

// The production deadline is 14 s and below the listener's write timeout, so its 503 still
// reaches the client (spec AC3).
func TestRequestDeadlineFitsTheWriteTimeout(t *testing.T) {
	t.Setenv("KY_DATA_DIR", t.TempDir())
	cfg, err := config.LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if requestDeadline != 14*time.Second || requestDeadline >= cfg.Server.WriteTimeout {
		t.Fatalf("request deadline %v, write timeout %v; want 14 s and below it", requestDeadline, cfg.Server.WriteTimeout)
	}
}

// A handler that ignores its context still gets its answer replaced by the 503 at the
// deadline, with the security headers every answer carries.
func TestStalledHandlerAnswersAtTheDeadline(t *testing.T) {
	s, _ := davInternalServer(t)
	old := requestDeadline
	requestDeadline = 300 * time.Millisecond
	defer func() { requestDeadline = old }()
	release := make(chan struct{})
	defer close(release)
	s.mux.HandleFunc("GET /test/stall", func(w http.ResponseWriter, _ *http.Request) {
		<-release // ignores its context
		w.WriteHeader(http.StatusOK)
	})
	h := s.withDeadline(http.HandlerFunc(s.serve), requestDeadline)
	w := httptest.NewRecorder()
	start := time.Now()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/test/stall", nil))
	if d := time.Since(start); w.Code != http.StatusServiceUnavailable || d > 1300*time.Millisecond {
		t.Fatalf("stalled handler: %d after %v", w.Code, d)
	}
	for _, h := range []string{"Content-Security-Policy", "X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy"} {
		if w.Header().Get(h) == "" {
			t.Errorf("the deadline's 503 lacks %s", h)
		}
	}
}

// A deadline-bound answer past maxBufferedResponse is refused whole with a 507, never sent
// cut off, and the buffer stops growing (H8).
func TestOversizedAnswerIsRefusedWhole(t *testing.T) {
	s, _ := davInternalServer(t)
	old := maxBufferedResponse
	maxBufferedResponse = 1 << 10
	defer func() { maxBufferedResponse = old }()
	var writeErr error
	s.mux.HandleFunc("GET /test/big", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMultiStatus)
		for range 4 {
			if _, err := w.Write(make([]byte, 600)); err != nil {
				writeErr = err
				return
			}
		}
	})
	s.mux.HandleFunc("GET /test/small", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(make([]byte, 1<<10))
	})
	h := s.withDeadline(http.HandlerFunc(s.serve), requestDeadline)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/test/big", nil))
	if w.Code != http.StatusInsufficientStorage || writeErr == nil || w.Body.Len() > 512 {
		t.Fatalf("oversized answer: %d, write error %v, %d bytes", w.Code, writeErr, w.Body.Len())
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/test/small", nil))
	if w.Code != http.StatusOK || w.Body.Len() != 1<<10 {
		t.Fatalf("answer at the limit: %d, %d bytes", w.Code, w.Body.Len())
	}
}

// A shared-window statement takes the request's own deadline where it has one, and
// windowTimeout only without one (code review round 2, F1).
func TestWindowStatementsUseTheRequestDeadline(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), requestDeadline)
	defer cancel()
	want, _ := parent.Deadline()
	c, done := windowContext(parent)
	got, _ := c.Deadline()
	done()
	if !got.Equal(want) {
		t.Fatalf("under a request deadline the window statement ends at %v, want the request's %v", got, want)
	}
	c, done = windowContext(context.Background())
	defer done()
	if got, ok := c.Deadline(); !ok || time.Until(got) > windowTimeout {
		t.Fatalf("without a request deadline: %v %v, want at most windowTimeout", got, ok)
	}
}
