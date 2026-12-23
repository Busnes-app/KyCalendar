//go:build js && wasm

package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// servedHead is the hex hash of the bundle head the chains serve, as contactStatus reports it.
func servedHead(t *testing.T, c contactChains) string {
	t.Helper()
	r, err := contentkey.DecodeRecord(c.Bundles[len(c.Bundles)-1])
	if err != nil {
		t.Fatal(err)
	}
	h := r.Hash()
	return hex.EncodeToString(h[:])
}

// A member's key change blocks sharing until the user confirms it: contactStatus names the
// member with the new safety number, confirmContact signs the pin and the choice, and from then
// on the member is confirmed: the calendar shared with them opens and sharing goes through.
func TestConfirmAKeyChange(t *testing.T) {
	defer wipeAccount()
	o := newOwner(t)
	o.share("personal-alice", "bob", "reader", -1)
	o.contacts["bob"] = enrollMember(t, "bob").chains() // bob's served identity changes

	if out, s := o.share("tasks-alice", "bob", "reader", 0); out["blocked"] != true || len(s) != 0 {
		t.Fatalf("a changed key wasn't blocked: %v", out)
	}
	status := func() []any {
		t.Helper()
		out, err := contactStatus([][]byte{mustJSON(t, map[string]contactChains{"bob": o.contacts["bob"]})})
		if err != nil {
			t.Fatal(err)
		}
		return out.([]any)
	}
	changed := status()
	if len(changed) != 1 || changed[0].(map[string]any)["account"] != "bob" || changed[0].(map[string]any)["safetyNumber"] == "" {
		t.Fatalf("contactStatus: %v", changed)
	}

	// The calendar already shared with bob stays closed while his key change is unconfirmed.
	c := o.cals["personal-alice"]
	shared := c.snap
	shared.Grants, shared.Contacts = c.grants, map[string]contactChains{"bob": o.contacts["bob"]}
	if _, err := activeAccount.OpenCollection(shared); err == nil {
		t.Fatal("a calendar opened with an unconfirmed member key")
	}

	if changed[0].(map[string]any)["head"] != servedHead(t, o.contacts["bob"]) || changed[0].(map[string]any)["email"] != "bob@example.test" {
		t.Fatalf("contactStatus head or address: %v", changed[0])
	}
	req := confirmRequest{Binding: strings.Repeat("e", 64), Pins: o.pins, Account: "bob", Contact: o.contacts["bob"], Head: servedHead(t, o.contacts["bob"])}
	out := invokeAccount(t, confirmContact, mustJSON(t, req))
	if out["error"] != nil || out["safetyNumber"] != changed[0].(map[string]any)["safetyNumber"] {
		t.Fatalf("confirm: %v", out)
	}
	s := steps(t, out)
	if len(s) != 2 || !strings.HasSuffix(s[0].Path, "/chains/pins") || !strings.HasSuffix(s[1].Path, "/chains/pins") {
		t.Fatalf("confirm steps: %v", s)
	}
	for _, st := range s {
		var body struct{ Record, Sealed []byte }
		json.Unmarshal([]byte(st.Body), &body)
		o.pins = append(o.pins, pinSnapshot{Record: body.Record, Sealed: body.Sealed, AccountKeyVersion: 1})
	}
	if got := status(); len(got) != 0 {
		t.Fatalf("still changed after confirming: %v", got)
	}
	if _, err := activeAccount.OpenCollection(shared); err != nil {
		t.Fatalf("the shared calendar stays closed after confirming: %v", err)
	}
	if out, s := o.share("tasks-alice", "bob", "reader", -1); out["blocked"] != nil || len(s) == 0 {
		t.Fatalf("sharing after confirming: %v", out)
	}
	// Confirming again writes nothing.
	again := invokeAccount(t, confirmContact, mustJSON(t, confirmRequest{Binding: strings.Repeat("e", 64), Pins: o.pins, Account: "bob", Contact: o.contacts["bob"], Head: servedHead(t, o.contacts["bob"])}))
	if list, ok := again["steps"].([]any); again["error"] != nil || !ok || len(list) != 0 {
		t.Fatalf("a repeat confirmation: %v", again)
	}
}

// An interrupted confirmation recovers: after only the pin was saved, or after both writes were
// lost (or their success responses were), a retry re-sends exactly the missing signed writes, and
// once they are saved the member is confirmed and a further retry writes nothing.
func TestConfirmRecoversInterruptedWrites(t *testing.T) {
	for _, saved := range []int{1, 0} {
		t.Run(map[int]string{1: "pin saved, choice lost", 0: "both lost"}[saved], func(t *testing.T) {
			defer wipeAccount()
			o := newOwner(t)
			o.share("personal-alice", "bob", "reader", -1)
			o.contacts["bob"] = enrollMember(t, "bob").chains()
			confirm := func() []wireStep {
				t.Helper()
				out := invokeAccount(t, confirmContact, mustJSON(t, confirmRequest{Binding: strings.Repeat("e", 64), Pins: o.pins, Account: "bob", Contact: o.contacts["bob"], Head: servedHead(t, o.contacts["bob"])}))
				if out["error"] != nil {
					t.Fatalf("confirm: %v", out["error"])
				}
				return steps(t, out)
			}
			commit := func(s []wireStep) {
				for _, st := range s {
					var body struct{ Record, Sealed []byte }
					json.Unmarshal([]byte(st.Body), &body)
					o.pins = append(o.pins, pinSnapshot{Record: body.Record, Sealed: body.Sealed, AccountKeyVersion: 1})
				}
			}
			first := confirm()
			if len(first) != 2 {
				t.Fatalf("first confirm: %v", first)
			}
			commit(first[:saved])
			retry := confirm()
			if len(retry) != 2-saved {
				t.Fatalf("retry after %d saved: %d writes", saved, len(retry))
			}
			for i, st := range retry {
				if st.Body != first[saved+i].Body {
					t.Fatalf("retry write %d isn't the original signed record", i)
				}
			}
			commit(retry)
			if out, err := contactStatus([][]byte{mustJSON(t, map[string]contactChains{"bob": o.contacts["bob"]})}); err != nil || len(out.([]any)) != 0 {
				t.Fatalf("not confirmed after recovery: %v %v", out, err)
			}
			if again := confirm(); len(again) != 0 {
				t.Fatalf("a further retry wrote %v", again)
			}
		})
	}
}

// The confirmation pins only the key whose number the user compared: if the server serves
// another key at confirm time, nothing is written.
func TestConfirmRefusesASwappedKey(t *testing.T) {
	defer wipeAccount()
	o := newOwner(t)
	o.share("personal-alice", "bob", "reader", -1)
	shown := enrollMember(t, "bob").chains()   // what contactStatus showed
	swapped := enrollMember(t, "bob").chains() // what the server serves at confirm
	out := invokeAccount(t, confirmContact, mustJSON(t, confirmRequest{Binding: strings.Repeat("e", 64), Pins: o.pins, Account: "bob",
		Contact: swapped, Head: servedHead(t, shown)}))
	if out["error"] == nil || out["steps"] != nil {
		t.Fatalf("confirmed a key the user never saw: %v", out)
	}
	if _, ok := activeAccount.Pins.Contact("bob").SealTo(); !ok {
		t.Fatal("a refused confirmation changed the retained pins")
	}
}

// A member this account never pinned has no key to change: contactStatus doesn't list them and
// confirmContact won't pin them (first use happens only when sharing).
func TestConfirmIgnoresNeverPinnedMembers(t *testing.T) {
	defer wipeAccount()
	o := newOwner(t)
	o.share("personal-alice", "bob", "reader", -1)
	carol := enrollMember(t, "carol").chains()
	out, err := contactStatus([][]byte{mustJSON(t, map[string]contactChains{"carol": carol})})
	if err != nil || len(out.([]any)) != 0 {
		t.Fatalf("a never-pinned member listed as a key change: %v %v", out, err)
	}
	got := invokeAccount(t, confirmContact, mustJSON(t, confirmRequest{Binding: strings.Repeat("e", 64), Pins: o.pins, Account: "carol",
		Contact: carol, Head: servedHead(t, carol)}))
	if got["error"] == nil || got["steps"] != nil {
		t.Fatalf("confirmed a member never pinned: %v", got)
	}
}

// Within a session a later history can't drop a confirmed choice: this session's own choice is
// folded back in (and re-sent), and once the record came from the server it is required.
func TestConfirmedChoiceSurvivesAHistoryWithoutIt(t *testing.T) {
	defer wipeAccount()
	o := newOwner(t)
	o.share("personal-alice", "bob", "reader", -1)
	o.contacts["bob"] = enrollMember(t, "bob").chains()
	before := o.pins
	out := invokeAccount(t, confirmContact, mustJSON(t, confirmRequest{Binding: strings.Repeat("e", 64), Pins: o.pins, Account: "bob",
		Contact: o.contacts["bob"], Head: servedHead(t, o.contacts["bob"])}))
	for _, st := range steps(t, out) {
		var body struct{ Record, Sealed []byte }
		json.Unmarshal([]byte(st.Body), &body)
		o.pins = append(o.pins, pinSnapshot{Record: body.Record, Sealed: body.Sealed, AccountKeyVersion: 1})
	}
	if err := activeAccount.LoadPins(before); err != nil {
		t.Fatalf("this session's own choice wasn't folded back in: %v", err)
	}
	newHead, _ := contentkey.DecodeRecord(o.contacts["bob"].Bundles[0])
	if c, ok := activeAccount.Pins.Contact("bob").SealTo(); !ok || !bytes.Equal(c.Key, newHead.Field("identity public key")) {
		t.Fatal("the confirmation was lost from an older history")
	}
	activeAccount.PendingPins = nil // the confirmation now comes from the server, as in another tab
	if err := activeAccount.LoadPins(o.pins); err != nil {
		t.Fatal(err)
	}
	if activeAccount.LoadPins(before) == nil {
		t.Fatal("accepted a history without the confirmed choice")
	}
}
