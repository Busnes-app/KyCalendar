package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/xwing"
	"golang.org/x/crypto/argon2"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// How long keys live, in months. A browser takes the newest valid key of its build; the older one
// is the reserve and serves builds that don't know the newest yet.
const (
	reserveMonths = 12
	newestMonths  = 24
	// renewMonths is how long before a key's end the next one is due.
	renewMonths = 2
)

// signingFormat and sendingFormat name the two secret files. KyPost reads the second one
// (KYPOST_CALENDAR_SENDING_KEYS_FILE, its docs/calendar-sealed-send.md, section 1).
const (
	signingFormat = "kycalendar-kypost-signing-key/1"
	sendingFormat = "kypost-sending-keys/1"
)

// signingKey signs a cell's sending keys. It says "this key is KyPost's" and nothing else.
type signingKey struct {
	cell string
	priv *hybridsig.PrivateKey
}

func (k *signingKey) id() string { return k.priv.Public().ID() }

// signingJSON is the signing key at rest: its two seeds, AES-256-GCM under Argon2id of the
// passphrase, bound to the format, the cell and the key ID.
type signingJSON struct {
	Format string `json:"format"`
	Cell   string `json:"cell"`
	KeyID  string `json:"key_id"`
	Salt   []byte `json:"salt"`
	Sealed []byte `json:"sealed"`
}

// sendingKeys is KyPost's secret file. This command never writes rooms, and KyPost checks them.
type sendingKeys struct {
	Format string                  `json:"format"`
	Cells  map[string][]sendingKey `json:"cells"`
	Rooms  map[string]string       `json:"rooms,omitempty"`
}

type sendingKey struct {
	Version  uint64 `json:"version"`
	Seed     []byte `json:"seed"`
	NotAfter int64  `json:"not_after"`
}

// made is what one run writes.
type made struct {
	key        *signingKey
	newSigning bool
	secrets    sendingKeys
	arrivals   arrivalKeys
	pins       contentkey.KyPostPinFile
}

func passphraseAEAD(pass string, salt []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(argon2.IDKey([]byte(pass), salt, 3, 256<<10, 4, 32))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (f signingJSON) aad() []byte { return []byte(f.Format + "\x00" + f.Cell + "\x00" + f.KeyID) }

func (k *signingKey) seal(pass string) (signingJSON, error) {
	f := signingJSON{Format: signingFormat, Cell: k.cell, KeyID: k.id(), Salt: make([]byte, 16)}
	rand.Read(f.Salt)
	aead, err := passphraseAEAD(pass, f.Salt)
	if err != nil {
		return f, err
	}
	a, b := k.priv.Seeds()
	f.Sealed = aead.Seal(nil, nil, append(a, b...), f.aad())
	return f, nil
}

func openSigning(raw []byte, pass string) (*signingKey, error) {
	var f signingJSON
	if err := decodeStrict(raw, &f); err != nil || f.Format != signingFormat || !cellName.MatchString(f.Cell) || len(f.Salt) != 16 {
		return nil, errors.New("this is not a signing key file")
	}
	aead, err := passphraseAEAD(pass, f.Salt)
	if err != nil {
		return nil, err
	}
	seeds, err := aead.Open(nil, nil, f.Sealed, f.aad())
	if err != nil || len(seeds) != 2*hybridsig.SeedBytes {
		return nil, errors.New("the signing key doesn't open: another passphrase, or a damaged file")
	}
	priv, err := hybridsig.FromSeeds(seeds[:hybridsig.SeedBytes], seeds[hybridsig.SeedBytes:])
	if err != nil {
		return nil, err
	}
	return &signingKey{f.Cell, priv}, nil
}

// newKeys makes a signing key, two sending keys and two arrival keys for a cell.
func newKeys(cell string, now time.Time) (made, error) {
	priv, err := hybridsig.Generate()
	if err != nil {
		return made{}, err
	}
	m := made{key: &signingKey{cell, priv}, newSigning: true}
	if err := m.fill(nil, now, reserveMonths, newestMonths); err != nil {
		return made{}, err
	}
	return m, m.fillArrivals(nil, true, now)
}

// nextKey makes one more sending key and one more arrival key. The newest of the old sending keys stays
// as the reserve, every arrival key stays while something it signed may count, and other cells stay as
// they are.
func nextKey(key *signingKey, old contentkey.KyPostPinFile, now time.Time) (made, error) {
	valid, err := key.verified(old, now)
	if err != nil {
		return made{}, err
	}
	var keep [][]byte
	for _, rec := range old.Cells[key.cell].SendingKeys {
		r, err := contentkey.DecodeRecord(rec)
		if err != nil || r.Type != contentkey.TypeKyPostKey {
			return made{}, fmt.Errorf("%s: the pin file has a record that is not a sending key", key.cell)
		}
		version := r.FieldInt("key version")
		// Browsers take the highest version, so the new key's must be above every old one.
		if uint64(now.Unix()) <= version {
			return made{}, key.clock("sending", version, now)
		}
		if len(valid) > 0 && version == valid[0].Version {
			keep = append(keep, rec)
		}
	}
	if len(keep) == 0 {
		return made{}, fmt.Errorf("%s: no sending key of the pin file can be used today, so the next one would have no reserve; make new keys with \"new\"", key.cell)
	}
	arrivals, err := key.keptArrivals(old, now)
	if err != nil {
		return made{}, err
	}
	m := made{key: key}
	if err := m.fill(keep, now, newestMonths); err != nil {
		return made{}, err
	}
	if err := m.fillArrivals(arrivals, len(old.Cells[key.cell].ArrivalKeys) == 0, now); err != nil {
		return made{}, err
	}
	for cell, c := range old.Cells {
		if cell != key.cell {
			m.pins.Cells[cell] = c
		}
	}
	return m, nil
}

// verified returns the file's keys that are valid now and signed by k, newest first. k must be
// the only signing key the file names for its cell.
func (k *signingKey) verified(f contentkey.KyPostPinFile, now time.Time) ([]contentkey.KyPostKey, error) {
	c := f.Cells[k.cell]
	if pub, ok := c.ReleaseKeys[k.id()]; !ok || len(c.ReleaseKeys) != 1 || !bytes.Equal(pub, k.priv.Public().Bytes()) {
		return nil, fmt.Errorf("the pin file names another signing key for %s", k.cell)
	}
	return usable(f, k.cell, now)
}

func (k *signingKey) clock(kind string, version uint64, now time.Time) error {
	return fmt.Errorf("%s: %s key %d was made later than now, %s; check this computer's clock and try again", k.cell, kind, version, now.UTC().Format(time.RFC3339))
}

// parsed reads the file the way a browser's build does.
func parsed(f contentkey.KyPostPinFile) (*contentkey.KyPostPins, error) {
	raw, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	return contentkey.ParseKyPostPins(raw)
}

func usable(f contentkey.KyPostPinFile, cell string, now time.Time) ([]contentkey.KyPostKey, error) {
	p, err := parsed(f)
	if err != nil {
		return nil, err
	}
	return p.SendingKeys(cell, now), nil
}

// record is a public key of the signing key's cell, signed by it.
func (k *signingKey) record(typ string, version uint64, public []byte, start, end int64) ([]byte, error) {
	rec, err := contentkey.NewRecord(typ, k.cell, dec(version), public, dec(uint64(start)), dec(uint64(end)))
	if err != nil {
		return nil, err
	}
	if err := rec.Sign(contentkey.SignerRef{Kind: contentkey.SignerKyPostRelease, ID: k.id()}, k.priv); err != nil {
		return nil, err
	}
	return rec.Encode(), nil
}

// fill adds a new sending key per lifetime to the kept records. A version is the time it was made,
// so it is never used twice, whatever became of the files of earlier runs.
func (m *made) fill(keep [][]byte, now time.Time, months ...int) error {
	k := m.key
	m.secrets = sendingKeys{Format: sendingFormat, Cells: map[string][]sendingKey{}}
	for i, n := range months {
		pair, err := xwing.Generate()
		if err != nil {
			return err
		}
		version, end := uint64(now.Unix())+uint64(i), now.AddDate(0, n, 0).Unix()
		// A day back, for browsers whose clock is behind.
		rec, err := k.record(contentkey.TypeKyPostKey, version, pair.Public().Bytes(), now.AddDate(0, 0, -1).Unix(), end)
		if err != nil {
			return err
		}
		keep = append(keep, rec)
		m.secrets.Cells[k.cell] = append(m.secrets.Cells[k.cell], sendingKey{version, pair.Seed(), end})
	}
	m.pins = contentkey.KyPostPinFile{Format: contentkey.KyPostPinFormat, Cells: map[string]contentkey.KyPostPinCell{
		k.cell: {ReleaseKeys: map[string][]byte{k.id(): k.priv.Public().Bytes()}, SendingKeys: keep},
	}}
	return nil
}

func dec(n uint64) []byte { return strconv.AppendUint(nil, n, 10) }

// check says which keys a browser would take in every cell of the pin file. It fails unless all of
// them are usable today, the signing key (if given) is the one the file names for its cell, and the
// secrets (if given) hold every one of them. For the files a run just made (fresh) it looks only at the
// signing key's cell, says so, and wants the secrets of the newest keys alone.
func check(f contentkey.KyPostPinFile, key *signingKey, secrets *sendingKeys, arrivals *arrivalKeys, fresh bool, now time.Time, w io.Writer) error {
	if len(f.Cells) == 0 {
		return errors.New("the pin file names no keys")
	}
	if key != nil {
		if _, err := key.verified(f, now); err != nil {
			return err
		}
	}
	cells := make([]string, 0, len(f.Cells))
	for c := range f.Cells {
		cells = append(cells, c)
	}
	slices.Sort(cells)
	result := "OK"
	for _, cell := range cells {
		if fresh && cell != key.cell {
			fmt.Fprintf(w, "\nCell %s\n  Not checked\n", cell)
			result = "OK for " + key.cell + " only"
			continue
		}
		c := f.Cells[cell]
		p, err := parsed(f)
		if err != nil {
			return err
		}
		keys := p.SendingKeys(cell, now)
		if len(keys) != len(c.SendingKeys) || len(keys) == 0 {
			return fmt.Errorf("%s: %d of %d keys can be used today", cell, len(keys), len(c.SendingKeys))
		}
		ids := make([]string, 0, len(c.ReleaseKeys))
		for id := range c.ReleaseKeys {
			if pub, err := hybridsig.ParsePublicKey(c.ReleaseKeys[id]); err != nil || pub.ID() != id {
				return fmt.Errorf("%s: a signing key has another key's ID", cell)
			}
			ids = append(ids, shortNumber(id))
		}
		if secrets != nil {
			need := keys
			if fresh {
				need = keys[:len(secrets.Cells[cell])]
			}
			if err := secrets.cover(cell, need); err != nil {
				return err
			}
		}
		slices.Sort(ids)
		fmt.Fprintf(w, "\nCell %s\n  Signing key: %s\n", cell, strings.Join(ids, ", "))
		if key != nil && cell != key.cell {
			fmt.Fprintf(w, "  Not compared with the signing key given, which is for %s\n", key.cell)
		}
		first := keys[0].NotAfter
		for i, k := range keys {
			use := "used now"
			if i > 0 {
				use = "reserve"
			}
			fmt.Fprintf(w, "  Sending key %d: until %s, %s\n", k.Version, date(k.NotAfter).Format(time.DateOnly), use)
			first = min(first, k.NotAfter)
		}
		fmt.Fprintf(w, "  Make the next key by %s\n", date(first).AddDate(0, -renewMonths, 0).Format(time.DateOnly))
		if err := checkArrivals(p, c, cell, arrivals, fresh, now, w); err != nil {
			return err
		}
	}
	fmt.Fprintln(w, "\n"+result)
	return nil
}

// cover reports a pinned key whose secret is missing. More secrets than pinned keys are fine: KyPost
// keeps a retired one for browsers that still have an older build.
func (s *sendingKeys) cover(cell string, keys []contentkey.KyPostKey) error {
	for _, k := range keys {
		if !slices.ContainsFunc(s.Cells[cell], func(sec sendingKey) bool {
			priv, err := xwing.FromSeed(sec.Seed)
			return err == nil && sec.Version == k.Version && uint64(sec.NotAfter) == k.NotAfter && bytes.Equal(priv.Public().Bytes(), k.PublicKey)
		}) {
			return fmt.Errorf("%s: the secret of sending key %d is missing in KyPost's file", cell, k.Version)
		}
	}
	return nil
}

// shortNumber is 80 bits of a signing key's ID, for comparing by eye.
func shortNumber(id string) string {
	h := id[strings.LastIndexByte(id, ':')+1:]
	return strings.Join([]string{h[:4], h[4:8], h[8:12], h[12:16], h[16:20]}, "-")
}

// date is a record's time. Anything after the year 9999 is shown as its end.
func date(unix uint64) time.Time {
	const last = 253402300799
	if unix > last {
		return time.Unix(last, 0).UTC()
	}
	return time.Unix(int64(unix), 0).UTC()
}

func readPins(path string) (f contentkey.KyPostPinFile, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return f, err
	}
	if _, err := contentkey.ParseKyPostPins(raw); err != nil {
		return f, err
	}
	return f, decodeStrict(raw, &f)
}

// readSendingKeys refuses what KyPost refuses at its start (its ParseSealedKeys).
func readSendingKeys(path string) (*sendingKeys, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s sendingKeys
	if err := decodeStrict(raw, &s); err != nil || s.Format != sendingFormat || len(s.Cells) == 0 {
		return nil, errors.New("this is not a file with KyPost's sending keys")
	}
	for cell, keys := range s.Cells {
		if len(keys) == 0 {
			return nil, fmt.Errorf("%s: KyPost's file has no sending keys for this cell", cell)
		}
		seen := map[uint64]bool{}
		for _, k := range keys {
			if _, err := xwing.FromSeed(k.Seed); err != nil || k.Version == 0 || k.NotAfter <= 0 {
				return nil, fmt.Errorf("%s: sending key %d in KyPost's file is damaged", cell, k.Version)
			}
			if seen[k.Version] {
				return nil, fmt.Errorf("%s: KyPost's file has sending key %d twice", cell, k.Version)
			}
			seen[k.Version] = true
		}
	}
	return &s, nil
}

func decodeStrict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one value")
	}
	return nil
}
