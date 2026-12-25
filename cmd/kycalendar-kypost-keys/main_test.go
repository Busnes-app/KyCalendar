package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/xwing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

const passphrase = "correct horse battery staple river window"

var start = time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)

// keys runs the command with a passphrase on standard input, and fails if it prints a secret.
func keys(t *testing.T, now time.Time, pass string, args ...string) (string, error) {
	t.Helper()
	in := filepath.Join(t.TempDir(), "in")
	if err := os.WriteFile(in, []byte(pass+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out bytes.Buffer
	err = run(args, f, &out, &out, now)
	for i, a := range args {
		if a != "-out" || err != nil {
			continue
		}
		for _, k := range secretsIn(t, filepath.Join(args[i+1], sendingFile)).Cells["cell-1"] {
			if strings.Contains(out.String(), base64.StdEncoding.EncodeToString(k.Seed)) {
				t.Fatal("a secret was printed")
			}
		}
	}
	if pass != "" && strings.Contains(out.String(), pass) {
		t.Fatal("the passphrase was printed")
	}
	return out.String(), err
}

func secretsIn(t *testing.T, path string) *sendingKeys {
	t.Helper()
	s, err := readSendingKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func pinned(t *testing.T, path string, now time.Time) []contentkey.KyPostKey {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := contentkey.ParseKyPostPins(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p.SendingKeys("cell-1", now)
}

// Mail sealed to a pinned key opens with the secret key of the same version.
func opens(t *testing.T, key contentkey.KyPostKey, secrets *sendingKeys) {
	t.Helper()
	m, sealed, err := contentkey.SealKyPostMail(contentkey.KyPostMail{Cell: "cell-1", Org: "org-1", SenderAccount: "anna",
		Sender: "anna@example.com", Recipient: "bob@example.net", Method: "REQUEST", MessageID: strings.Repeat("A", 22), Expires: 1}, key, []byte("mail"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range secrets.Cells["cell-1"] {
		if s.Version != key.Version {
			continue
		}
		priv, err := xwing.FromSeed(s.Seed)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := xwing.Open(priv, []byte("kycalendar/e2ee/v2/kypost-mail"), m.AAD(), sealed); err != nil || string(got) != "mail" {
			t.Fatalf("version %d doesn't open: %v", key.Version, err)
		}
		return
	}
	t.Fatalf("no secret key of version %d", key.Version)
}

func TestKeysFromNewToNext(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	out, err := keys(t, start, passphrase, "new", "-cell", "cell-1", "-out", first)
	if err != nil || !strings.HasSuffix(out, "\nOK\n") || !strings.Contains(out, "Make the next key by 2027-11-15") {
		t.Fatalf("new: %v\n%s", err, out)
	}
	for _, name := range []string{signingFile, sendingFile, pinsFile} {
		if fi, err := os.Stat(filepath.Join(first, name)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", name, fi, err)
		}
	}
	signing, pins, sending := filepath.Join(first, signingFile), filepath.Join(first, pinsFile), filepath.Join(first, sendingFile)
	had := pinned(t, pins, start)
	if len(had) != 2 || had[0].NotAfter != uint64(start.AddDate(0, 24, 0).Unix()) || had[1].NotAfter != uint64(start.AddDate(0, 12, 0).Unix()) {
		t.Fatalf("pinned: %+v", had)
	}
	for _, k := range had {
		opens(t, k, secretsIn(t, sending))
	}
	// Extra spaces don't matter; other words do.
	if out, err := keys(t, start, "  "+strings.ReplaceAll(passphrase, " ", "  "), "check", "-pins", pins, "-signing-key", signing, "-sending-keys", sending); err != nil {
		t.Fatalf("check: %v\n%s", err, out)
	}
	if _, err := keys(t, start, passphrase+"s", "check", "-pins", pins, "-signing-key", signing); err == nil {
		t.Fatal("another passphrase opened the signing key")
	}
	// Nothing is written over.
	if _, err := keys(t, start, passphrase, "new", "-cell", "cell-1", "-out", first); err == nil {
		t.Fatal("wrote into a directory that was there")
	}

	later := start.AddDate(0, 10, 0)
	if out, err := keys(t, later, passphrase, "next", "-signing-key", signing, "-pins", pins, "-out", second); err != nil {
		t.Fatalf("next: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(second, signingFile)); !os.IsNotExist(err) {
		t.Fatalf("next wrote the signing key again: %v", err)
	}
	now := pinned(t, filepath.Join(second, pinsFile), later)
	added := secretsIn(t, filepath.Join(second, sendingFile))
	if len(now) != 2 || now[0].Version <= had[0].Version || now[1].Version != had[0].Version || len(added.Cells["cell-1"]) != 1 {
		t.Fatalf("after next: %+v, %d secret keys", now, len(added.Cells["cell-1"]))
	}
	opens(t, now[0], added)
	opens(t, now[1], secretsIn(t, sending))
	if _, err := keys(t, later, passphrase, "check", "-pins", filepath.Join(second, pinsFile), "-signing-key", signing); err != nil {
		t.Fatalf("the signing key doesn't belong to the new file: %v", err)
	}
	// The first file has a key that ended by now.
	if _, err := keys(t, start.AddDate(1, 1, 0), "", "check", "-pins", pins); err == nil {
		t.Fatal("check passed a file with an ended key")
	}
}

func TestCheckRefusesKeysThatDontBelongTogether(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, d := range []string{a, b} {
		if out, err := keys(t, start, passphrase, "new", "-cell", "cell-1", "-out", d); err != nil {
			t.Fatalf("new: %v\n%s", err, out)
		}
	}
	if _, err := keys(t, start, passphrase, "check", "-pins", filepath.Join(a, pinsFile), "-signing-key", filepath.Join(b, signingFile)); err == nil {
		t.Error("another signing key passed")
	}
	if _, err := keys(t, start, "", "check", "-pins", filepath.Join(a, pinsFile), "-sending-keys", filepath.Join(b, sendingFile)); err == nil {
		t.Error("other sending keys passed")
	}
	if _, err := keys(t, start, passphrase, "next", "-signing-key", filepath.Join(b, signingFile), "-pins", filepath.Join(a, pinsFile), "-out", filepath.Join(dir, "c")); err == nil {
		t.Error("another signing key made the next one")
	}
	// A record of b under a's signing key.
	mix := func(f func(ca, cb *contentkey.KyPostPinCell)) string {
		pa, err := readPins(filepath.Join(a, pinsFile))
		if err != nil {
			t.Fatal(err)
		}
		pb, err := readPins(filepath.Join(b, pinsFile))
		if err != nil {
			t.Fatal(err)
		}
		ca, cb := pa.Cells["cell-1"], pb.Cells["cell-1"]
		f(&ca, &cb)
		pa.Cells["cell-1"] = ca
		raw, err := json.Marshal(pa)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), "mixed.json")
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	foreign := mix(func(ca, cb *contentkey.KyPostPinCell) { ca.SendingKeys[0] = cb.SendingKeys[0] })
	if _, err := keys(t, start, "", "check", "-pins", foreign); err == nil {
		t.Error("a key signed by somebody else passed")
	}
	second := mix(func(ca, cb *contentkey.KyPostPinCell) {
		for id, pub := range cb.ReleaseKeys {
			ca.ReleaseKeys[id] = pub
		}
	})
	if _, err := keys(t, start, passphrase, "check", "-pins", second, "-signing-key", filepath.Join(a, signingFile)); err == nil {
		t.Error("a second signing key passed")
	}
	// The sealed signing key is bound to its cell.
	raw, err := os.ReadFile(filepath.Join(a, signingFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openSigning(bytes.Replace(raw, []byte("cell-1"), []byte("cell-2"), 1), passphrase); err == nil {
		t.Error("the signing key opened under another cell's name")
	}
}

func TestNextLeavesOtherCellsAlone(t *testing.T) {
	one, err := newKeys("cell-1", start)
	if err != nil {
		t.Fatal(err)
	}
	two, err := newKeys("cell-2", start)
	if err != nil {
		t.Fatal(err)
	}
	one.pins.Cells["cell-2"] = two.pins.Cells["cell-2"]
	got, err := nextKey(one.key, one.pins, start.AddDate(0, 10, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.pins.Cells) != 2 || len(got.pins.Cells["cell-2"].SendingKeys) != 2 || got.secrets.Cells["cell-2"] != nil {
		t.Fatalf("cells: %+v", got.pins.Cells)
	}
}

// A key given for one cell says nothing about the others, and never "OK" for them.
func TestCheckLooksAtEveryCell(t *testing.T) {
	dir := t.TempDir()
	one, two := filepath.Join(dir, "one"), filepath.Join(dir, "two")
	for cell, d := range map[string]string{"cell-1": one, "cell-2": two} {
		if m, err := newKeys(cell, start); err != nil {
			t.Fatal(err)
		} else if err := m.write(d, passphrase, start, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	file, err := readPins(filepath.Join(one, pinsFile))
	if err != nil {
		t.Fatal(err)
	}
	other, err := readPins(filepath.Join(two, pinsFile))
	if err != nil {
		t.Fatal(err)
	}
	file.Cells["cell-2"] = other.Cells["cell-2"]
	both, signing := filepath.Join(dir, "both.json"), filepath.Join(one, signingFile)
	if err := writeNew(both, file); err != nil {
		t.Fatal(err)
	}
	out, err := keys(t, start, passphrase, "check", "-pins", both, "-signing-key", signing)
	if err != nil || !strings.HasSuffix(out, "\nOK\n") || strings.Count(out, "Not compared with the signing key") != 1 {
		t.Fatalf("both good: %v\n%s", err, out)
	}

	stranger, err := newKeys("cell-2", start)
	if err != nil {
		t.Fatal(err)
	}
	file.Cells["cell-2"].SendingKeys[0] = stranger.pins.Cells["cell-2"].SendingKeys[0]
	bad := filepath.Join(dir, "bad.json")
	if err := writeNew(bad, file); err != nil {
		t.Fatal(err)
	}
	if out, err := keys(t, start, passphrase, "check", "-pins", bad, "-signing-key", signing); err == nil || strings.Contains(out, "OK") {
		t.Fatalf("a bad key in the other cell passed:\n%s", out)
	}
	// The next key of one cell doesn't wait for the other, and says what it left out.
	out, err = keys(t, start.AddDate(0, 10, 0), passphrase, "next", "-signing-key", signing, "-pins", bad, "-out", filepath.Join(dir, "next"))
	if err != nil || !strings.HasSuffix(out, "\nOK for cell-1 only\n") || !strings.Contains(out, "Cell cell-2\n  Not checked") {
		t.Fatalf("next: %v\n%s", err, out)
	}
}

func TestDateOfAKeyWithoutAnEnd(t *testing.T) {
	if got := date(math.MaxUint64).Format(time.DateOnly); got != "9999-12-31" {
		t.Fatal(got)
	}
}

func TestNewRefusesWeakPassphrasesAndWrongUse(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out")
	for name, pass := range map[string]string{
		"five words": "correct horse battery staple river", "short words": "a b c d e f", "nothing": "", "an umlaut": passphrase + " über",
	} {
		if _, err := keys(t, start, pass, "new", "-cell", "cell-1", "-out", out); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, args := range [][]string{
		{}, {"old"}, {"new", "-cell", "cell-1"}, {"new", "-cell", "cell-1", "-out", out, "-pins", "x"}, {"new", "-cell", "cell-1", "-out", out, "more"},
		{"new", "-cell", "../x", "-out", out}, {"check"}, {"check", "-signing-key", "x"}, {"next", "-pins", "x", "-out", out},
	} {
		if _, err := keys(t, start, passphrase, args...); err == nil {
			t.Errorf("%q: accepted", args)
		}
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("a refused run left files: %v", err)
	}
}
