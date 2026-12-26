package main

import (
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

func arrivalsIn(t *testing.T, path string) *arrivalKeys {
	t.Helper()
	s, err := readArrivalKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// proven reports whether a browser with these pins counts what the secret of version signs at arrival.
func proven(t *testing.T, pins contentkey.KyPostPinFile, secret arrivalKey, arrival, now time.Time) bool {
	t.Helper()
	p, err := parsed(pins)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := secret.private()
	if err != nil {
		t.Fatal(err)
	}
	a := contentkey.KyPostArrival{KyPostInbound: contentkey.KyPostInbound{Cell: "cell-1", Org: "org-1", Proof: contentkey.ProofSender},
		KeyVersion: secret.Version, Mailbox: "bob@example.org", ArrivedAt: uint64(arrival.Unix())}
	sig, err := contentkey.SignKyPostArrival(priv, a, []byte("part"))
	if err != nil {
		t.Fatal(err)
	}
	return p.VerifyArrival(a, []byte("part"), sig, now)
}

func TestArrivalKeysFromNewToNext(t *testing.T) {
	m, err := newKeys("cell-1", start)
	if err != nil {
		t.Fatal(err)
	}
	first := m.arrivals.Cells["cell-1"]
	if len(first) != 2 || first[0].NotAfter != start.AddDate(0, 12, 0).Unix() || first[1].NotAfter != start.AddDate(0, 24, 0).Unix() {
		t.Fatalf("made: %+v", first)
	}
	for _, k := range first {
		if !proven(t, m.pins, k, start, start) {
			t.Fatalf("key %d can't sign on its first day", k.Version)
		}
	}

	// The next one signs only after builds had 90 days to learn it, and the older ones stay.
	later := start.AddDate(0, 10, 0)
	next, err := nextKey(m.key, m.pins, later)
	if err != nil {
		t.Fatal(err)
	}
	added := next.arrivals.Cells["cell-1"]
	notice := later.AddDate(0, 0, noticeDays)
	if len(added) != 1 || added[0].NotBefore != notice.Unix() || len(next.pins.Cells["cell-1"].ArrivalKeys) != 3 {
		t.Fatalf("next: %+v, %d records", added, len(next.pins.Cells["cell-1"].ArrivalKeys))
	}
	if proven(t, next.pins, added[0], notice.Add(-time.Second), notice) || !proven(t, next.pins, added[0], notice, notice) {
		t.Fatal("the notice")
	}

	// A record stays 120 days after its key's end, so that what waits in an inbox still counts.
	end := start.AddDate(0, 12, 0)
	for _, tc := range []struct {
		days, records int
		counts        bool
	}{{119, 4, true}, {121, 3, false}} {
		now := end.AddDate(0, 0, tc.days)
		got, err := nextKey(m.key, next.pins, now)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(got.pins.Cells["cell-1"].ArrivalKeys); n != tc.records || proven(t, got.pins, first[0], end.Add(-time.Hour), now) != tc.counts {
			t.Errorf("%d days after the end: %d records", tc.days, n)
		}
	}

	// A pin file without any gets its first two.
	c := m.pins.Cells["cell-1"]
	c.ArrivalKeys = nil
	m.pins.Cells["cell-1"] = c
	if got, err := nextKey(m.key, m.pins, later); err != nil || len(got.arrivals.Cells["cell-1"]) != 2 || !proven(t, got.pins, got.arrivals.Cells["cell-1"][0], later, later) {
		t.Fatalf("the first ones with \"next\": %v", err)
	}
	c.ArrivalKeys = [][]byte{c.SendingKeys[0]}
	m.pins.Cells["cell-1"] = c
	if _, err := nextKey(m.key, m.pins, later); err == nil || !strings.Contains(err.Error(), "not an arrival key") {
		t.Fatalf("a sending key among them: %v", err)
	}
}

// What KyPost would refuse, a mix-up with the pin file, and a secret that should be gone are never OK.
func TestCheckComparesArrivalSecrets(t *testing.T) {
	m, err := newKeys("cell-1", start)
	if err != nil {
		t.Fatal(err)
	}
	other, err := newKeys("cell-1", start)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pins := filepath.Join(dir, "pins.json")
	if err := writeNew(pins, m.pins); err != nil {
		t.Fatal(err)
	}
	good, foreign := m.arrivals.Cells["cell-1"], other.arrivals.Cells["cell-1"]
	with := func(change func(k *arrivalKey)) map[string][]arrivalKey {
		c := slices.Clone(good)
		change(&c[1])
		return map[string][]arrivalKey{"cell-1": c}
	}
	spare := func(k arrivalKey) map[string][]arrivalKey {
		return map[string][]arrivalKey{"cell-1": append(slices.Clone(good), k)}
	}
	unknown := foreign[0]
	unknown.Version = 1
	ended := start.AddDate(0, 12, 0)
	for name, tc := range map[string]struct {
		cells map[string][]arrivalKey
		now   time.Time
		ok    bool
	}{
		"as made":                {with(func(*arrivalKey) {}), start, true},
		"another cell too":       {map[string][]arrivalKey{"cell-1": good, "cell-2": foreign}, start, true},
		"no cells":               {map[string][]arrivalKey{}, start, false},
		"a cell without any":     {map[string][]arrivalKey{"cell-1": {}}, start, false},
		"another cell":           {map[string][]arrivalKey{"cell-2": good}, start, false},
		"one missing":            {map[string][]arrivalKey{"cell-1": good[:1]}, start, false},
		"one twice":              {spare(good[0]), start, false},
		"one no browser knows":   {spare(unknown), start, false},
		"another version":        {with(func(k *arrivalKey) { k.Version++ }), start, false},
		"another beginning":      {with(func(k *arrivalKey) { k.NotBefore++ }), start, false},
		"another end":            {with(func(k *arrivalKey) { k.NotAfter++ }), start, false},
		"another ML-DSA seed":    {with(func(k *arrivalKey) { k.MLDSASeed = foreign[1].MLDSASeed }), start, false},
		"another Ed25519 seed":   {with(func(k *arrivalKey) { k.Ed25519Seed = foreign[1].Ed25519Seed }), start, false},
		"a damaged seed":         {with(func(k *arrivalKey) { k.MLDSASeed = []byte("x") }), start, false},
		"the secret of an ended": {with(func(*arrivalKey) {}), ended, false},
		"without the ended":      {map[string][]arrivalKey{"cell-1": good[1:]}, ended, true},
	} {
		file := filepath.Join(t.TempDir(), "keys.json")
		if err := writeNew(file, arrivalKeys{Format: arrivalFormat, Cells: tc.cells}); err != nil {
			t.Fatal(err)
		}
		secrets, err := readArrivalKeys(file)
		if err == nil {
			p, perr := parsed(m.pins)
			if perr != nil {
				t.Fatal(perr)
			}
			err = checkArrivals(p, m.pins.Cells["cell-1"], "cell-1", secrets, false, tc.now, io.Discard)
		}
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
		if tc.now.Equal(start) {
			if out, err := keys(t, start, "", "check", "-pins", pins, "-arrival-keys", file); (err == nil) != tc.ok || strings.Contains(out, "OK") != tc.ok {
				t.Errorf("%s: the command: %v\n%s", name, err, out)
			}
		}
	}
	// A record that the signing key didn't sign.
	bad := m.pins.Cells["cell-1"]
	bad.ArrivalKeys = [][]byte{bad.ArrivalKeys[0], other.pins.Cells["cell-1"].ArrivalKeys[1]}
	m.pins.Cells["cell-1"] = bad
	mixed := filepath.Join(dir, "mixed.json")
	if err := writeNew(mixed, m.pins); err != nil {
		t.Fatal(err)
	}
	if _, err := keys(t, start, "", "check", "-pins", mixed); err == nil {
		t.Error("an arrival key signed by somebody else passed")
	}
}

// A due or missing arrival key is said, and never stops a release.
func TestCheckWarnsAboutArrivalKeys(t *testing.T) {
	m, err := newKeys("cell-1", start)
	if err != nil {
		t.Fatal(err)
	}
	none := m.pins.Cells["cell-1"]
	none.ArrivalKeys = nil
	for name, tc := range map[string]struct {
		cell contentkey.KyPostPinCell
		now  time.Time
		says []string
	}{
		"new":        {m.pins.Cells["cell-1"], start, []string{"signs now", "signs after the one before", "Make the next arrival key by 2028-08-17"}},
		"due":        {m.pins.Cells["cell-1"], start.AddDate(0, 20, 0), []string{"WARNING: the next arrival key is due", "ended, \"next\" takes it out"}},
		"one ended":  {m.pins.Cells["cell-1"], start.AddDate(0, 13, 0), []string{"ended, stays until 2028-05-14", "signs now"}},
		"both ended": {m.pins.Cells["cell-1"], start.AddDate(0, 24, 0), []string{"WARNING: no arrival key is valid today"}},
		"none":       {none, start, []string{"No arrival keys"}},
	} {
		p, err := parsed(contentkey.KyPostPinFile{Format: contentkey.KyPostPinFormat, Cells: map[string]contentkey.KyPostPinCell{"cell-1": tc.cell}})
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		if err := checkArrivals(p, tc.cell, "cell-1", nil, false, tc.now, &out); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		for _, want := range tc.says {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: no %q in\n%s", name, want, &out)
			}
		}
		if name == "new" && strings.Contains(out.String(), "WARNING") {
			t.Errorf("new: %s", &out)
		}
	}
}
