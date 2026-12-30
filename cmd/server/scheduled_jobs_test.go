package main

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func TestHostedBookingPruneHasSeparateSchedule(t *testing.T) {
	st := openStore(t, serverConfig(t, testdb.Config(t)))
	for _, multi := range []bool{false, true} {
		cfg := &config.Config{Tenancy: config.TenancyConfig{Multi: multi}}
		periods := map[string]time.Duration{}
		for _, job := range scheduledJobs(cfg, st, &api.Server{}, nil, time.Minute) {
			periods[job.Name] = job.Every
		}
		// EE10: sealed outbox payloads expire within a minute of their 24 hours, in every mode.
		if periods["outbox-expiry"] != time.Minute {
			t.Errorf("multi=%t: outbox-expiry = %v", multi, periods["outbox-expiry"])
		}
		if raised, there := periods["restore-mark"]; there != multi || there && raised != store.RestoreMarkInterval {
			t.Errorf("multi=%t: restore-mark = %v (present: %t)", multi, raised, there)
		}
		if every, there := periods["erased"]; there != multi || there && every != api.OrgsInterval {
			t.Errorf("multi=%t: erased = %v (present: %t)", multi, every, there)
		}
		booking, separate := periods["booking-prune"]
		if separate != multi || (separate && booking != time.Minute) || periods["subscriptions"] != time.Minute {
			t.Errorf("multi=%t: subscriptions = %v, booking-prune = %v (present: %t)", multi, periods["subscriptions"], booking, separate)
		}
	}
}

// The daily job removes sign-ins past their deadline, a browser's and a phone's, and leaves the live ones and
// what the phone has yet to hear.
func TestTheDailyJobRemovesExpiredSignIns(t *testing.T) {
	cfg := serverConfig(t, testdb.Config(t))
	st := openStore(t, cfg)
	ctx := context.Background()
	u := &store.User{ID: "usr_ann", Username: "ann", Role: "user", Status: "active"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for name, ends := range map[string]time.Time{"old": now.Add(-time.Minute), "live": now.Add(time.Hour)} {
		for _, native := range []bool{false, true} {
			token := name + "-browser"
			if native {
				token = name + "-phone"
			}
			if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: token, UserID: u.ID, CreatedAt: now.Add(-time.Hour), ExpiresAt: ends, HardExpiresAt: ends, Native: native}, u.Credentials()); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, job := range scheduledJobs(cfg, st, &api.Server{}, nil, time.Minute) {
		if job.Name != "prune" {
			continue
		}
		if job.Every != 24*time.Hour || !job.AtStart {
			t.Errorf("the clean-up runs every %v, at the start: %t", job.Every, job.AtStart)
		}
		job.Run(ctx)
	}
	name := "sqlite"
	if cfg.Database.Driver == "postgres" {
		name = "pgx"
	}
	db, err := sql.Open(name, cfg.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	left := ""
	rows, err := db.Query(`SELECT token_hash FROM sessions ORDER BY token_hash`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var token string
		if err := rows.Scan(&token); err != nil {
			t.Fatal(err)
		}
		left += token + " "
	}
	if rows.Err() != nil || left != "live-browser live-phone " {
		t.Errorf("left: %q (%v), want the two live ones", left, rows.Err())
	}
	if end, err := st.Sessions().NativeSessionEnded(ctx, "old-phone", now); err != nil || end != store.NativeSessionExpired {
		t.Errorf("the phone hears %v (%v), want that its sign-in ran out", end, err)
	}
}

// The job keeps what the setting says, runs hourly for a day's records, and keeps a year without a setting.
func TestTheAuditLogIsKeptAsLongAsConfigured(t *testing.T) {
	const day = 24 * time.Hour
	st := openStore(t, serverConfig(t, testdb.Config(t)))
	for _, c := range []struct {
		keep, every time.Duration
		left        int
	}{{0, day, 2}, {365 * day, day, 2}, {day, time.Hour, 1}} {
		for _, age := range []time.Duration{23 * time.Hour, 25 * time.Hour, 366 * day} {
			if err := st.Audit().LogAudit(t.Context(), &store.AuditRecord{Action: "x", CreatedAt: time.Now().Add(-age).UTC()}); err != nil {
				t.Fatal(err)
			}
		}
		for _, job := range scheduledJobs(&config.Config{AuditRetention: c.keep}, st, &api.Server{}, nil, time.Minute) {
			if job.Name != "audit-prune" {
				continue
			}
			if job.Every != c.every || !job.AtStart {
				t.Errorf("keep %v: every %v, at the start: %t", c.keep, job.Every, job.AtStart)
			}
			job.Run(t.Context())
		}
		if _, n, err := st.Audit().ListAuditRecords(t.Context(), 0, 1); err != nil || n != c.left {
			t.Errorf("keep %v: %d records left (%v), want %d", c.keep, n, err, c.left)
		}
		if err := st.Audit().PruneAudit(t.Context(), time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
}
