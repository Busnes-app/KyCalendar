package config

import (
	"strings"
	"testing"
	"time"
)

func TestAuditRetention(t *testing.T) {
	const day = 24 * time.Hour
	for value, want := range map[string]time.Duration{"": 365 * day, "1": day, " 30 ": 30 * day, "36500": 36500 * day} {
		t.Setenv("KY_AUDIT_RETENTION_DAYS", value)
		if got, err := auditRetention(); err != nil || got != want {
			t.Errorf("%q: %v %v, want %v", value, got, err, want)
		}
	}
	for _, value := range []string{"0", "-1", "1.5", "24h", "36501", "99999999999999999999", "one"} {
		t.Setenv("KY_AUDIT_RETENTION_DAYS", value)
		if got, err := auditRetention(); err == nil || !strings.Contains(err.Error(), "KY_AUDIT_RETENTION_DAYS") {
			t.Errorf("%q: %v %v, want a refusal that names the setting", value, got, err)
		}
	}
}
