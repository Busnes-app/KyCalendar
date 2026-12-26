package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// Arrival keys: KyPost's receiving process signs each arriving calendar part with one, and browsers
// count the part's proof only under a key of their build. KyPost signs with the oldest key that is
// valid, since the most builds know it.

// arrivalFormat names KyPost's secret file (KYPOST_CALENDAR_ARRIVAL_KEYS_FILE).
const arrivalFormat = "kypost-arrival-keys/1"

// noticeDays is how long before its first signature a later key is made, so that builds with it are out.
const noticeDays = 90

type arrivalKeys struct {
	Format string                  `json:"format"`
	Cells  map[string][]arrivalKey `json:"cells"`
}

type arrivalKey struct {
	Version     uint64 `json:"version"`
	MLDSASeed   []byte `json:"mldsa_seed"`
	Ed25519Seed []byte `json:"ed25519_seed"`
	NotBefore   int64  `json:"not_before"`
	NotAfter    int64  `json:"not_after"`
}

// fillArrivals adds new arrival keys to the kept records of the key's cell. A cell's first keys may sign
// at once; every later one starts after the notice.
func (m *made) fillArrivals(keep [][]byte, first bool, now time.Time) error {
	k := m.key
	months, start := []int{newestMonths}, now.AddDate(0, 0, noticeDays)
	if first {
		months, start = []int{reserveMonths, newestMonths}, now.AddDate(0, 0, -1)
	}
	m.arrivals = arrivalKeys{Format: arrivalFormat, Cells: map[string][]arrivalKey{}}
	for i, n := range months {
		priv, err := hybridsig.Generate()
		if err != nil {
			return err
		}
		version, end := uint64(now.Unix())+uint64(i), now.AddDate(0, n, 0).Unix()
		rec, err := k.record(contentkey.TypeKyPostArrivalKey, version, priv.Public().Bytes(), start.Unix(), end)
		if err != nil {
			return err
		}
		keep = append(keep, rec)
		a, b := priv.Seeds()
		m.arrivals.Cells[k.cell] = append(m.arrivals.Cells[k.cell], arrivalKey{version, a, b, start.Unix(), end})
	}
	c := m.pins.Cells[k.cell]
	c.ArrivalKeys = keep
	m.pins.Cells[k.cell] = c
	return nil
}

// keptArrivals are the arrival records of the key's cell that something in an inbox may still need.
func (k *signingKey) keptArrivals(old contentkey.KyPostPinFile, now time.Time) ([][]byte, error) {
	p, err := parsed(old)
	if err != nil {
		return nil, err
	}
	known := p.ArrivalKeys(k.cell)
	if len(known) != len(old.Cells[k.cell].ArrivalKeys) {
		return nil, fmt.Errorf("%s: the pin file has a record that is not an arrival key", k.cell)
	}
	var keep [][]byte
	for _, rec := range old.Cells[k.cell].ArrivalKeys {
		r, err := contentkey.DecodeRecord(rec)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(known, func(a contentkey.KyPostArrivalKey) bool { return a.Version == r.FieldInt("key version") })
		if uint64(now.Unix()) <= known[i].Version {
			return nil, k.clock("arrival", known[i].Version, now)
		}
		if !known[i].Expired(now) {
			keep = append(keep, rec)
		}
	}
	return keep, nil
}

// checkArrivals says what each arrival key of a cell does today, and compares the secrets, if given,
// with the records. fresh is a run's own file, which holds the newest keys' secrets alone. A key that is
// due is a warning: it must never hold up a release.
func checkArrivals(p *contentkey.KyPostPins, c contentkey.KyPostPinCell, cell string, secrets *arrivalKeys, fresh bool, now time.Time, w io.Writer) error {
	keys := p.ArrivalKeys(cell)
	if len(keys) != len(c.ArrivalKeys) {
		return fmt.Errorf("%s: %d of %d arrival keys are signed by the signing key", cell, len(keys), len(c.ArrivalKeys))
	}
	if secrets != nil {
		if err := secrets.match(cell, keys, fresh, now); err != nil {
			return err
		}
	}
	if len(keys) == 0 {
		fmt.Fprintln(w, "  No arrival keys: arriving mail is only offered, never proven")
		return nil
	}
	at, signs, last := uint64(now.Unix()), false, uint64(0)
	for _, k := range keys {
		var use string
		switch {
		case k.Expired(now):
			use = "ended, \"next\" takes it out"
		case at >= k.NotAfter:
			use = "ended, stays until " + date(k.NotAfter).Add(contentkey.KyPostArrivalGrace).Format(time.DateOnly)
		case at < k.NotBefore:
			use = "signs from " + date(k.NotBefore).Format(time.DateOnly)
		case signs:
			use = "signs after the one before"
		default:
			use, signs = "signs now", true
		}
		fmt.Fprintf(w, "  Arrival key %d: until %s, %s\n", k.Version, date(k.NotAfter).Format(time.DateOnly), use)
		last = max(last, k.NotAfter)
	}
	if !signs {
		fmt.Fprintln(w, "  WARNING: no arrival key is valid today, so arriving mail is only offered")
	}
	due := date(last).AddDate(0, -renewMonths, -noticeDays)
	fmt.Fprintf(w, "  Make the next arrival key by %s\n", due.Format(time.DateOnly))
	if now.After(due) {
		fmt.Fprintln(w, "  WARNING: the next arrival key is due")
	}
	return nil
}

// match compares the public half of every secret with the record of its version. A mix-up would
// otherwise only show as "nothing is proven".
func (s *arrivalKeys) match(cell string, keys []contentkey.KyPostArrivalKey, fresh bool, now time.Time) error {
	have := map[uint64]bool{}
	for _, sec := range s.Cells[cell] {
		if sec.NotAfter <= now.Unix() {
			return fmt.Errorf("%s: arrival key %d in KyPost's file ended; take its secret out", cell, sec.Version)
		}
		priv, err := sec.private()
		if err != nil || !slices.ContainsFunc(keys, func(k contentkey.KyPostArrivalKey) bool {
			return k.Version == sec.Version && k.NotBefore == uint64(sec.NotBefore) && k.NotAfter == uint64(sec.NotAfter) && k.Matches(priv)
		}) {
			return fmt.Errorf("%s: arrival key %d in KyPost's file is not the one of the pin file", cell, sec.Version)
		}
		have[sec.Version] = true
	}
	for _, k := range keys {
		if !fresh && k.NotAfter > uint64(now.Unix()) && !have[k.Version] {
			return fmt.Errorf("%s: the secret of arrival key %d is missing in KyPost's file", cell, k.Version)
		}
	}
	return nil
}

func (k arrivalKey) private() (*hybridsig.PrivateKey, error) {
	return hybridsig.FromSeeds(k.MLDSASeed, k.Ed25519Seed)
}

// readArrivalKeys refuses what KyPost refuses at its start.
func readArrivalKeys(path string) (*arrivalKeys, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s arrivalKeys
	if err := decodeStrict(raw, &s); err != nil || s.Format != arrivalFormat || len(s.Cells) == 0 {
		return nil, errors.New("this is not a file with KyPost's arrival keys")
	}
	for cell, keys := range s.Cells {
		if len(keys) == 0 {
			return nil, fmt.Errorf("%s: KyPost's file has no arrival keys for this cell", cell)
		}
		seen := map[uint64]bool{}
		for _, k := range keys {
			if _, err := k.private(); err != nil || k.Version == 0 || k.NotBefore <= 0 || k.NotAfter <= k.NotBefore {
				return nil, fmt.Errorf("%s: arrival key %d in KyPost's file is damaged", cell, k.Version)
			}
			if seen[k.Version] {
				return nil, fmt.Errorf("%s: KyPost's file has arrival key %d twice", cell, k.Version)
			}
			seen[k.Version] = true
		}
	}
	return &s, nil
}
