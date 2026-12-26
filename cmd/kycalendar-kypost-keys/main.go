// Command kycalendar-kypost-keys makes the keys that a browser seals mail for guests outside
// Krotri with, and those that KyPost signs arriving calendar mail with
// (docs/KYPOST-SEALED-SCHEDULING.md, section 1). It runs offline: it opens no network
// connection, writes secrets only to new files that their owner alone can read, and prints none.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/readsecret"
)

const usage = `usage:
  kycalendar-kypost-keys new   -cell <cell> -out <new directory>
  kycalendar-kypost-keys check -pins <file> [-signing-key <file>] [-sending-keys <file>] [-arrival-keys <file>]
  kycalendar-kypost-keys next  -signing-key <file> -pins <file> -out <new directory>`

// The files a run writes. All but the last are secret.
const (
	signingFile = "signing-key.json"
	sendingFile = "calendar-sending-keys.json"
	arrivalFile = "calendar-arrival-keys.json"
	pinsFile    = "kypost-pins.json"
)

// cellName is a KyIdentity home region, as KY_CELLS lists them.
var cellName = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, time.Now()); err != nil {
		fmt.Fprintln(os.Stderr, "kycalendar-kypost-keys:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin *os.File, stdout, stderr io.Writer, now time.Time) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	fs := flag.NewFlagSet("kycalendar-kypost-keys "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	cell := fs.String("cell", "", "the cell the keys are for, as KY_CELLS names it")
	out := fs.String("out", "", "new directory for the files")
	pins := fs.String("pins", "", "public pin file")
	signing := fs.String("signing-key", "", "signing key file, sealed with its passphrase")
	sending := fs.String("sending-keys", "", "KyPost's file with its secret sending keys")
	arrival := fs.String("arrival-keys", "", "KyPost's file with its secret arrival keys")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = f.Value.String() != "" })
	exactly := func(need string, may ...string) bool {
		n := 0
		for _, f := range append(strings.Fields(need), may...) {
			if given[f] {
				n++
			} else if strings.Contains(" "+need+" ", " "+f+" ") {
				return false
			}
		}
		return n == len(given) && fs.NArg() == 0
	}
	switch {
	case args[0] == "new" && exactly("cell out"):
		if !cellName.MatchString(*cell) {
			return fmt.Errorf("%q is not a cell's name", *cell)
		}
		pass, err := choosePassphrase(stdin, stderr)
		if err != nil {
			return err
		}
		made, err := newKeys(*cell, now)
		if err != nil {
			return err
		}
		return made.write(*out, pass, now, stdout)
	case args[0] == "next" && exactly("signing-key pins out"):
		key, pass, err := openSigningKey(*signing, stdin, stderr)
		if err != nil {
			return err
		}
		old, err := readPins(*pins)
		if err != nil {
			return err
		}
		made, err := nextKey(key, old, now)
		if err != nil {
			return err
		}
		return made.write(*out, pass, now, stdout)
	case args[0] == "check" && exactly("pins", "signing-key", "sending-keys", "arrival-keys"):
		file, err := readPins(*pins)
		if err != nil {
			return err
		}
		var key *signingKey
		if *signing != "" {
			if key, _, err = openSigningKey(*signing, stdin, stderr); err != nil {
				return err
			}
		}
		var secrets *sendingKeys
		if *sending != "" {
			if secrets, err = readSendingKeys(*sending); err != nil {
				return err
			}
		}
		var arrivals *arrivalKeys
		if *arrival != "" {
			if arrivals, err = readArrivalKeys(*arrival); err != nil {
				return err
			}
		}
		return check(file, key, secrets, arrivals, false, now, stdout)
	}
	return errors.New(usage)
}

// minWords is how many random words a passphrase needs: it alone protects a lost stick.
const minWords = 6

// choosePassphrase asks for a new passphrase, twice on a terminal.
func choosePassphrase(stdin *os.File, stderr io.Writer) (string, error) {
	pass, err := readPassphrase(stdin, stderr, "New passphrase (at least six random words)")
	if err != nil {
		return "", err
	}
	if len(strings.Fields(pass)) < minWords || len(pass) < 4*minWords {
		return "", fmt.Errorf("the passphrase needs at least %d words", minWords)
	}
	if fi, err := stdin.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return pass, err
	}
	again, err := readPassphrase(stdin, stderr, "The same passphrase again")
	if err != nil {
		return "", err
	}
	if again != pass {
		return "", errors.New("the two passphrases differ; nothing was written")
	}
	return pass, nil
}

// readPassphrase reads words of plain letters, which every keyboard types the same way, and
// ignores how many spaces are between them.
func readPassphrase(stdin *os.File, stderr io.Writer, what string) (string, error) {
	line, err := readsecret.Line(stdin, stderr, what)
	if err != nil {
		return "", err
	}
	for _, r := range line {
		if r > '~' {
			return "", errors.New("use only plain letters, digits and signs in the passphrase")
		}
	}
	return strings.Join(strings.Fields(line), " "), nil
}

func openSigningKey(path string, stdin *os.File, stderr io.Writer) (*signingKey, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	pass, err := readPassphrase(stdin, stderr, "Passphrase of the signing key")
	if err != nil {
		return nil, "", err
	}
	key, err := openSigning(raw, pass)
	return key, pass, err
}

// write puts the files into a new directory, reads them back and checks its own cell as `check`
// does: another cell that is due must not hold up this one. On an error it removes what it wrote.
func (m made) write(dir, pass string, now time.Time, stdout io.Writer) (err error) {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(dir))
		}
	}()
	names := []string{sendingFile, arrivalFile, pinsFile}
	if m.newSigning {
		sealed, err := m.key.seal(pass)
		if err != nil {
			return err
		}
		if err := writeNew(filepath.Join(dir, signingFile), sealed); err != nil {
			return err
		}
		names = append([]string{signingFile}, names...)
	}
	for name, v := range map[string]any{sendingFile: m.secrets, arrivalFile: m.arrivals, pinsFile: m.pins} {
		if err := writeNew(filepath.Join(dir, name), v); err != nil {
			return err
		}
	}
	key := m.key
	if m.newSigning {
		raw, err := os.ReadFile(filepath.Join(dir, signingFile))
		if err != nil {
			return err
		}
		if key, err = openSigning(raw, pass); err != nil {
			return err
		}
	}
	pins, err := readPins(filepath.Join(dir, pinsFile))
	if err != nil {
		return err
	}
	secrets, err := readSendingKeys(filepath.Join(dir, sendingFile))
	if err != nil {
		return err
	}
	arrivals, err := readArrivalKeys(filepath.Join(dir, arrivalFile))
	if err != nil {
		return err
	}
	for _, n := range names {
		kind := "SECRET"
		if n == pinsFile {
			kind = "public"
		}
		fmt.Fprintf(stdout, "%s  %s\n", kind, filepath.Join(dir, n))
	}
	return check(pins, key, secrets, arrivals, true, now, stdout)
}

// writeNew writes v as JSON to a file that doesn't exist yet and only its owner can read.
func writeNew(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return errors.Join(err, f.Sync(), f.Close())
}
