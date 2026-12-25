//go:build js && wasm

package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// save is the server's side of pin writes: it takes them one after the other, and refuses one that is too
// large or doesn't follow the last one it has (internal/store insertChainRecordTx). It returns how many it took.
func (g *guest) save(s []wireStep) int {
	g.t.Helper()
	for i, st := range s {
		var b struct{ Record, Sealed []byte }
		if err := json.Unmarshal([]byte(st.Body), &b); err != nil || st.Path != pinsPath || st.Proof == "" {
			g.t.Fatalf("pin write %+v", st)
		}
		r, err := contentkey.DecodeRecord(b.Record)
		if err != nil {
			g.t.Fatal(err)
		}
		last, _ := contentkey.DecodeRecord(g.pins[len(g.pins)-1].Record)
		if r.FieldInt("pin sequence") != last.FieldInt("pin sequence")+1 || !slices.Contains(r.PreviousHashes(), last.Hash()) ||
			len(b.Record)+len(b.Sealed) > contentkey.MaxRecordSize {
			return i
		}
		g.pins = append(g.pins, pinSnapshot{Record: b.Record, Sealed: b.Sealed, AccountKeyVersion: 1})
	}
	return len(s)
}

// tab is one open page of g: what it remembers of the account.
type tab struct {
	g    *guest
	kept unlockedAccount
}

func (b *tab) run(op func() map[string]any) map[string]any {
	other := activeAccount
	activeAccount = b.kept
	defer func() { b.kept, activeAccount = activeAccount, other }()
	return op()
}

// saves is a save attempt with the pin writes the page would send for it.
func (b *tab) saves(guests ...string) []wireStep {
	b.g.t.Helper()
	out := b.run(func() map[string]any {
		return b.g.try(saveGuests, guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: at(guests...)})
	})
	if out["body"] == nil {
		b.g.t.Fatalf("save: %v", out)
	}
	return steps(b.g.t, out)
}

// confirms accepts id's identity as served, its number compared.
func (b *tab) confirms(id string) []wireStep {
	b.g.t.Helper()
	c := b.g.town.served[id]
	out := b.run(func() map[string]any {
		b.g.signIn()
		return invokeAccount(b.g.t, confirmContact, mustJSON(b.g.t, confirmRequest{Binding: strings.Repeat("e", 64), Pins: b.g.pins,
			Account: id, Contact: c, Head: servedHead(b.g.t, c), Compared: true}))
	})
	if out["error"] != nil || out["steps"] == nil {
		b.g.t.Fatalf("confirm %s: %v", id, out)
	}
	return steps(b.g.t, out)
}

// trusts is how far the tab trusts id's identity as served now.
func (b *tab) trusts(id string) string {
	b.g.t.Helper()
	out := b.run(func() map[string]any { return b.g.try(guestPeople, guestRequest{}) })
	for _, p := range out["people"].([]any) {
		if m := p.(map[string]any); m["account"] == id {
			return m["trust"].(string)
		}
	}
	b.g.t.Fatalf("%s isn't served", id)
	return ""
}

func (b *tab) loads() {
	b.g.t.Helper()
	b.run(func() map[string]any {
		if err := activeAccount.LoadPins(b.g.pins); err != nil {
			b.g.t.Fatalf("load pins: %v", err)
		}
		return nil
	})
}

func twoTabs(t *testing.T, ids ...string) (*guest, *tab, *tab) {
	w := newTown(t, append([]string{"alice"}, ids...)...)
	alice := w.people["alice"]
	return alice, &tab{g: alice}, &tab{g: alice}
}

// 25 people never seen before are remembered in records the server takes, and nothing is left over.
func TestTwentyFiveNewGuests(t *testing.T) {
	defer wipeAccount()
	var ids []string
	for i := range 25 {
		ids = append(ids, fmt.Sprintf("guest%02d", i))
	}
	alice, one, _ := twoTabs(t, ids...)
	s := one.saves(slices.Clone(ids)...)
	if n := alice.save(s); n != len(s) || n != 4 {
		t.Fatalf("the server took %d of %d pin writes, want 4", n, len(s))
	}
	if again := one.saves(slices.Clone(ids)...); len(again) != 0 {
		t.Fatalf("%d pin writes are left over", len(again))
	}
	if got := one.trusts("guest24"); got != string(clientcore.TrustKnown) {
		t.Fatalf("guest24 is %s", got)
	}
}

// Two pages remember somebody at the same time: the one whose record lost its place signs what it said anew.
func TestTwoTabsRememberPeople(t *testing.T) {
	defer wipeAccount()
	alice, one, two := twoTabs(t, "bob", "carol", "dave")
	late := one.saves("bob", "dave")
	if s := two.saves("carol", "dave"); alice.save(s) != 1 {
		t.Fatal("the first page's write was refused")
	}
	if alice.save(late) != 0 {
		t.Fatal("the late write was taken")
	}
	one.loads() // between two saves the page may read the pins again
	s := one.saves("bob", "dave")
	if len(s) != 1 || alice.save(s) != 1 {
		t.Fatalf("%d pin writes after the lost one, want one that fits", len(s))
	}
	for _, b := range []*tab{one, two} {
		for _, id := range []string{"bob", "carol", "dave"} {
			if got := b.trusts(id); got != string(clientcore.TrustKnown) {
				t.Errorf("%s is %s", id, got)
			}
		}
		if s := b.saves("bob", "carol", "dave"); len(s) != 0 {
			t.Errorf("%d pin writes are left over", len(s))
		}
	}
}

// A page's decision about a changed key survives another page's unrelated write.
func TestTwoTabsKeepADecision(t *testing.T) {
	defer wipeAccount()
	alice, one, two := twoTabs(t, "bob", "carol")
	alice.save(one.saves("bob"))
	alice.town.served["bob"] = enrollMember(t, "bob").chains()
	if got := one.trusts("bob"); got != string(clientcore.TrustChanged) {
		t.Fatalf("bob is %s", got)
	}
	late := one.confirms("bob")
	alice.save(two.saves("carol"))
	if len(late) != 3 || alice.save(late) != 0 {
		t.Fatalf("late decision: %d writes", len(late))
	}
	if s := one.saves("bob"); len(s) != 3 || alice.save(s) != 3 {
		t.Fatalf("%d writes for the decision, want 3 that fit", len(s))
	}
	if a, b := one.trusts("bob"), two.trusts("bob"); a != string(clientcore.TrustVerified) || b != a {
		t.Fatalf("bob is %s and %s", a, b)
	}
}

// A decision that another page replaced meanwhile isn't put back: nothing is sealed to the identity it chose.
func TestTwoTabsNeverPutADecisionBack(t *testing.T) {
	defer wipeAccount()
	alice, one, two := twoTabs(t, "bob")
	alice.save(one.saves("bob"))
	first, second := enrollMember(t, "bob").chains(), enrollMember(t, "bob").chains()
	alice.town.served["bob"] = first
	late := one.confirms("bob")
	alice.town.served["bob"] = second
	if s := two.confirms("bob"); alice.save(s) != len(s) {
		t.Fatal("the newer decision was refused")
	}
	if alice.save(late) != 0 {
		t.Fatal("the late decision was taken")
	}
	alice.town.served["bob"] = first
	if got := one.trusts("bob"); got != string(clientcore.TrustChanged) {
		t.Fatalf("the replaced identity is %s", got)
	}
	// Both changes are on record then, and the person decides once more, over all of them.
	alice.town.served["bob"] = second
	if s := one.confirms("bob"); alice.save(s) != len(s) {
		t.Fatal("deciding again was refused")
	}
	for _, b := range []*tab{one, two} {
		if got := b.trusts("bob"); got != string(clientcore.TrustVerified) {
			t.Errorf("bob is %s", got)
		}
	}
}
