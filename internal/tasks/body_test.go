package tasks

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// Body.Patch is the one check both the Tasks API and the hosted browser run on a client's change.
func TestBodyPatch(t *testing.T) {
	var b Body
	if err := json.Unmarshal([]byte(`{"title":" Buy milk ","due":"2026-12-20","zone":"Europe/Berlin","tags":["a","a","b"],"reminders":[{"before_min":15},{"at":"2026-12-20T08:00:00Z"}],"rrule":"FREQ=WEEKLY"}`), &b); err != nil {
		t.Fatal(err)
	}
	p, err := b.Patch()
	if err != nil {
		t.Fatal(err)
	}
	if *p.Title != "Buy milk" || !p.Due.AllDay || p.Zone.String() != "Europe/Berlin" || len(*p.Tags) != 2 || len(*p.Reminders) != 2 ||
		(*p.Reminders)[0].Before != 15*time.Minute || *p.RRule != "FREQ=WEEKLY" {
		t.Fatalf("patch: %+v", p)
	}
	for body, want := range map[string]string{
		`{"title":"  "}`:                            "A title is 1 to 1000 bytes without control characters",
		`{"status":"DONE"}`:                         "status must be NEEDS-ACTION, IN-PROCESS, COMPLETED or CANCELLED",
		`{"priority":10}`:                           "priority must be 0 to 9",
		`{"due":"20 Dec"}`:                          "Dates are YYYY-MM-DD or RFC 3339, years 1900 to 9000",
		`{"due":"1800-01-01"}`:                      "Dates are YYYY-MM-DD or RFC 3339, years 1900 to 9000",
		`{"zone":"Local"}`:                          "zone must be an IANA time zone",
		`{"duration_min":1441}`:                     "Lengths are 0 to 1440 minutes",
		`{"tags":["a,b"]}`:                          "A tag is 1 to 64 bytes without commas or control characters",
		`{"rrule":"FREQ=HOURLY"}`:                   "The repeat rule must be an RFC 5545 RRULE, daily to yearly",
		`{"reminders":[{"before_min":1,"at":"x"}]}`: "A reminder is before_min (within 31 days) or at",
	} {
		var b Body
		json.Unmarshal([]byte(body), &b)
		_, err := b.Patch()
		if !errors.Is(err, ErrBadBody) || Message(err) != want {
			t.Errorf("%s: %v", body, err)
		}
	}
}
