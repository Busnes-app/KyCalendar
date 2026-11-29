package main

import (
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/config"
)

func TestHostedBookingPruneHasSeparateSchedule(t *testing.T) {
	for _, multi := range []bool{false, true} {
		cfg := &config.Config{Tenancy: config.TenancyConfig{Multi: multi}}
		periods := map[string]time.Duration{}
		for _, job := range scheduledJobs(cfg, nil, &api.Server{}, nil, time.Minute) {
			periods[job.Name] = job.Every
		}
		booking, separate := periods["booking-prune"]
		if separate != multi || (separate && booking != time.Minute) || periods["subscriptions"] != time.Minute {
			t.Errorf("multi=%t: subscriptions = %v, booking-prune = %v (present: %t)", multi, periods["subscriptions"], booking, separate)
		}
	}
}
