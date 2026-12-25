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
