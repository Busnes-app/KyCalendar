package feed

import (
	"bytes"
	"context"
	"crypto/x509"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// TestRefreshLogsOmitExternalHost verifies that feed refresh logs (both skipped invalid events
// and failed background refreshes) record only the opaque calendar ID and never the external
// feed hostname or URL.
func TestRefreshLogsOmitExternalHost(t *testing.T) {
	const canaryHost = "canary-feed-host.example.invalid"

	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	// 1. Refresher.Load with an ICS containing skipped invalid events.
	icsWithSkipped := fixture(t)
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail.ics" {
			http.Error(w, "gone", http.StatusGone)
			return
		}
		w.Header().Set("Content-Type", "text/calendar")
		_, _ = w.Write(icsWithSkipped)
	}))
	t.Cleanup(ts.Close)

	roots := x509.NewCertPool()
	roots.AddCert(ts.Certificate())
	client := NewClient(func(netip.Addr) error { return nil }, roots)

	st, err := store.Open(context.Background(), testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	key := bytes.Repeat([]byte{0x42}, 32)
	ref := &Refresher{Store: st, Key: key, Client: client}

	if _, _, err := ref.Load(context.Background(), func() error { return nil }, "cal_skip_1", canaryHost, ts.URL+"/ok.ics", "", ""); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := logs.String(); !strings.Contains(got, "cal_skip_1") || !strings.Contains(got, "skipped") {
		t.Fatalf("expected skipped-events log for cal_skip_1, got %q", got)
	}
	if strings.Contains(logs.String(), canaryHost) {
		t.Fatalf("Refresher.Load leaked external feed hostname %q in log: %q", canaryHost, logs.String())
	}

	// 2. Refresher.RunDue on a failing subscription whose stored URLHost is canaryHost.
	logs.Reset()
	ctx := context.Background()
	if err := st.Users().CreateUser(ctx, &store.User{
		ID: "usr_feed_1", Username: "feeduser", Role: "user", Status: "active", SSOProvider: "local",
	}); err != nil {
		t.Fatal(err)
	}
	sealed, err := Seal(key, ts.URL+"/fail.ics")
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().UTC().Add(-time.Hour)
	cal := &store.Calendar{ID: "cal_fail_1", OwnerKind: "user", OwnerID: "usr_feed_1", Slug: "feed-fail", Name: "Sub"}
	sub := &store.Subscription{URLSealed: sealed, URLHost: canaryHost, NextCheckAt: past}
	if err := st.Calendars().CreateSubscribedCalendar(ctx, cal, sub, 50, MaxPerUser); err != nil {
		t.Fatal(err)
	}

	ref.RunDue(ctx, time.Now().UTC())
	if got := logs.String(); !strings.Contains(got, "cal_fail_1") {
		t.Fatalf("expected failure log for cal_fail_1, got %q", got)
	}
	if strings.Contains(logs.String(), canaryHost) || strings.Contains(logs.String(), "/fail.ics") {
		t.Fatalf("Refresher.RunDue leaked external feed hostname/URL in log: %q", logs.String())
	}
}
