package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/store"
)

func captureQuotaLog(t *testing.T, request func()) string {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	func() {
		log.SetOutput(&buf)
		defer log.SetOutput(old)
		request()
	}()
	return buf.String()
}

func assertQuotaTelemetry(t *testing.T, srv *api.Server, admin *http.Cookie, logText, reason, unit string, wantLimit, wantUsed int64) {
	t.Helper()
	prefix := "quota refused: reason=" + reason + " unit=" + unit + " "
	for _, secret := range []string{"private title", "private notes", "bob@example.com", "alice@example.com", "private-uid"} {
		if strings.Contains(logText, secret) {
			t.Fatalf("quota log contains private fixture data: %q", secret)
		}
	}
	if strings.Count(logText, "quota refused:") != 1 {
		t.Fatalf("want one quota refusal log, got %q", logText)
	}
	_, values, ok := strings.Cut(strings.TrimSpace(logText), prefix)
	var limit, used, requestSize int64
	if n, err := fmt.Sscanf(values, "limit=%d used=%d request_size=%d", &limit, &used, &requestSize); !ok || err != nil || n != 3 ||
		values != fmt.Sprintf("limit=%d used=%d request_size=%d", limit, used, requestSize) ||
		limit != wantLimit || (wantUsed >= 0 && used != wantUsed) || used < 0 || requestSize <= 0 || used+requestSize <= limit {
		t.Fatalf("invalid quota accounting log: %q", logText)
	}
	w := do(t, srv, "GET", "/metrics", admin)
	want := fmt.Sprintf("# HELP kycalendar_quota_refusals_total Calendar quota refusals by reason.\n# TYPE kycalendar_quota_refusals_total counter\nkycalendar_quota_refusals_total{reason=%q} 1\n", reason)
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/plain; version=0.0.4; charset=utf-8" || w.Body.String() != want {
		t.Fatalf("metrics: %d %s", w.Code, w.Body.String())
	}
}

func TestQuotaDiagnosticsAllReasons(t *testing.T) {
	evPayload := `{"title":"private title","description":"private notes ` + strings.Repeat("x", 1000) + `","start":"2026-11-10T09:00:00Z","end":"2026-11-10T10:00:00Z","zone":"UTC","attendees":["bob@example.com"]}`
	for _, tc := range []struct {
		reason, unit, wording string
		cap, total, org       int64
		limit, used           int64
	}{
		{reason: "user_cap", unit: "bytes", wording: "owner", cap: int64(len(evA)), limit: int64(len(evA)), used: int64(len(evA))},
		{reason: "instance_cap", unit: "bytes", wording: "service", total: 100, limit: 100},
		{reason: "org_pool", unit: "bytes", wording: "organization", org: 100, limit: 100},
		{reason: "scheduling_reservation", unit: "bytes", wording: "queue the scheduling messages", total: 3500, limit: 3500, used: -1},
		{reason: "cancellation_reservation", unit: "bytes", wording: "meeting cancellations", cap: 1600, limit: 1600},
		{reason: "calendar_cap", unit: "calendars", wording: "number of calendars", limit: 1, used: 1},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			if tc.reason == "calendar_cap" {
				t.Setenv("KY_CALENDAR_MAX_CALENDARS_PER_USER", "1")
			}
			cap := tc.cap
			if cap == 0 {
				cap = 100000
			}
			w, db, cfg := cancellationWorldCfg(t, cap, tc.total)
			admin := loginAs(t, w.srv, w.st, "ops", "admin")
			aliceCookie := sessionFor(t, w.st, w.user("alice"))
			aliceCal := defaultCal(t, w.st, "usr_alice")
			if tc.org > 0 {
				setOrgQuotas(t, cfg, store.DefaultOrg, fmt.Sprintf(`{"max_bytes":%d}`, tc.org))
			}
			if tc.reason == "user_cap" || tc.reason == "calendar_cap" {
				if code, _ := w.put("alice", "seed.ics", evA, ""); code != http.StatusCreated {
					t.Fatalf("seed PUT: %d", code)
				}
			}
			before, reserves, reserveRows := reservationUsage(t, db)
			logText := captureQuotaLog(t, func() {
				wantCode := http.StatusInsufficientStorage
				var rec *httptest.ResponseRecorder
				if tc.reason == "calendar_cap" {
					wantCode = http.StatusConflict
					rec = call(t, w.srv, "POST", "/api/calendars", `{"name":"Overflow"}`, aliceCookie)
				} else {
					rec = call(t, w.srv, "POST", "/api/calendars/"+aliceCal.ID+"/events", evPayload, aliceCookie)
				}
				var errBody map[string]string
				if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil || rec.Code != wantCode || errBody["code"] != "quota" || errBody["reason"] != tc.reason || !strings.Contains(errBody["error"], tc.wording) {
					t.Errorf("JSON quota refusal: %d, body %q", rec.Code, rec.Body.String())
				}
			})
			assertQuotaTelemetry(t, w.srv, admin, logText, tc.reason, tc.unit, tc.limit, tc.used)
			if used, reserved, rows := reservationUsage(t, db); used != before || reserved != reserves || rows != reserveRows {
				t.Fatalf("refusal spent storage or reservations: %d %d %d", used, reserved, rows)
			}
		})
	}
}

func TestQuotaDiagnosticsJSON(t *testing.T) {
	t.Setenv("KY_CALENDAR_MAX_BYTES_PER_USER", "100")
	srv, st, _ := setupTestServer(t)
	user, cal := webUser(t, srv, st, "alice")
	admin := loginAs(t, srv, st, "ops", "admin")
	logText := captureQuotaLog(t, func() {
		body := `{"title":"private title","description":"private notes","start":"2026-06-03T10:00:00Z","end":"2026-06-03T11:00:00Z","zone":"UTC"}`
		w := call(t, srv, "POST", "/api/calendars/"+cal+"/events", body, user)
		var errBody map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &errBody); err != nil || w.Code != http.StatusInsufficientStorage || errBody["code"] != "quota" ||
			errBody["reason"] != "user_cap" || !strings.Contains(errBody["error"], "storage limit") || len(errBody) != 3 {
			t.Errorf("JSON quota refusal: %d %s", w.Code, w.Body.String())
		}
	})
	assertQuotaTelemetry(t, srv, admin, logText, "user_cap", "bytes", 100, 0)
}
