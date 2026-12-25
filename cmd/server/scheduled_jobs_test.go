package main

import (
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
