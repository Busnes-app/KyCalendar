//go:build !js

package clientitip

import (
	"testing"

	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// What a client plans is what the server's check takes, from the readable halves alone.
func init() {
	serverCheck = func(t *testing.T, self string, prev []byte, plan *GuestPlan, filing bool) {
		t.Helper()
		half := func(raw []byte) []byte {
			sk, _, err := skeleton.SplitV2(raw, skeleton.Holder)
			if err != nil {
				t.Fatal(err)
			}
			return sk
		}
		w := scheduling.GuestWrite{Filing: filing, Unchanged: plan.Unchanged}
		w.Self, _ = itip.ParseAddress("mailto:" + self)
		var err error
		if w.Next, err = itip.Decode(half(plan.Object)); err != nil {
			t.Fatal(err)
		}
		if prev != nil {
			if w.Prev, err = itip.Decode(half(prev)); err != nil {
				t.Fatal(err)
			}
		}
		for _, m := range plan.Messages {
			cal, err := itip.Decode(m.Skeleton)
			if err != nil {
				t.Fatal(err)
			}
			to, _ := itip.ParseAddress(m.To.Address)
			w.Messages = append(w.Messages, scheduling.GuestMessage{To: to, Method: m.Method, Calendar: cal})
		}
		for _, u := range plan.NotTold {
			a, _ := itip.ParseAddress(u.Address)
			w.NotTold = append(w.NotTold, a)
		}
		if _, err := w.Check(); err != nil {
			t.Fatalf("the server refuses the plan: %v", err)
		}
	}
}
