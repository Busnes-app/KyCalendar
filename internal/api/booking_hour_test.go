package api_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/kypost"
)

// inMemory answers a client's requests with h, without a connection.
type inMemory struct{ h http.Handler }

func (m inMemory) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	m.h.ServeHTTP(w, r)
	return w.Result(), nil
}

// The hour turns between reading the page and holding a slot: the first slot offered at hh:59:59
// is refused a second later, and the one lasting gives is held. The server and its database are
// made outside the bubble, so only the requests run on its clock, and KyPost answers in memory:
// an open connection would stop that clock. SQLite only: pgx keeps timers on its connections, which
// can't be shared with a bubble.
func TestBookingHoldWhenTheHourTurns(t *testing.T) {
	if os.Getenv("KY_TEST_POSTGRES_DSN") != "" {
		t.Skip("pgx connections made outside a synctest bubble can't be used in it; the rule is the same on SQLite")
	}
	w := newBookingWorld(t)
	api.SetKyPostClientForTest(w.srv, &kypost.Client{BaseURL: "https://kypost.example", Secret: kypostSecret, HTTP: &http.Client{Transport: inMemory{w.fake}}})
	turn := time.Now().UTC().Truncate(time.Hour).Add(2 * time.Hour)
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(turn.Add(-time.Second)))
		v := newVisitor()
		slots := v.page(t, w, w.slug).Slots
		if first := turn.Add(time.Hour).Format(time.RFC3339); slots[0].Start != first {
			t.Fatalf("first slot at %s is %s, want %s", time.Now().UTC(), slots[0].Start, first)
		}
		time.Sleep(1500 * time.Millisecond)
		r := v.do(t, w.srv, "POST", "/api/book/"+w.slug+"/hold", holdBody(slots[0].Start, "carol@example.net"))
		if r.Code != 409 || codeOf(t, r.Body.Bytes()) != "slot_unavailable" {
			t.Fatalf("first slot after the hour turned: %d %s", r.Code, r.Body.String())
		}
		w.hold(t, v, lasting(t, slots)[0].Start)
	})
}
