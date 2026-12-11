// Command kycalendar-open-export opens a sealed `kycalendar export-org` archive with a member's
// recovery code, offline. It is a separate binary because the server never links code that opens
// a slot, a wrap or a part (EE2; TestServerBuildOpensNoSlot).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/openexport"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "kycalendar-open-export:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin *os.File, stderr io.Writer) error {
	fs := flag.NewFlagSet("kycalendar-open-export", flag.ContinueOnError)
	in := fs.String("in", "", "directory of the export-org archive (required)")
	out := fs.String("out", "", "new directory to write the opened calendars into (required)")
	code := fs.String("recovery-code", "", `recovery code; "-" reads it from standard input (required)`)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" || *out == "" || *code != "-" || fs.NArg() > 0 {
		return fmt.Errorf(`usage: kycalendar-open-export -in <dir> -out <dir> -recovery-code -   (the code is read from standard input)`)
	}
	line, err := readRecoveryCode(stdin, stderr)
	if err != nil {
		return err
	}
	secret, err := contentkey.ParseRecoveryCode(strings.TrimSpace(line))
	if err != nil {
		return err
	}
	res, err := openexport.Open(*in, secret)
	if err != nil {
		return err
	}
	return write(*out, res)
}

var unsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

type report struct {
	UserID    string           `json:"user_id"`
	Calendars []reportCalendar `json:"calendars"`
	Unopened  []string         `json:"unopened,omitempty"`
}

type reportCalendar struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	File     string   `json:"file"`
	Items    int      `json:"items"`
	Problems []string `json:"problems,omitempty"`
}

// write puts each opened calendar in <out>/<user>/<calendar>.ics, 0600 in 0700 folders, beside a
// report.json that lists what did not open: an export is never silently short. Every directory is
// made with Mkdir and every file with O_EXCL, so nothing existing, a symlink included, is followed
// or overwritten, and IDs that sanitize alike get distinct names (case-insensitively).
func write(out string, res []openexport.Result) error {
	if err := os.Mkdir(out, 0o700); err != nil {
		return fmt.Errorf("the output directory must be new: %w", err)
	}
	folders := names{}
	for _, r := range res {
		rep := report{UserID: r.UserID, Unopened: r.Unopened}
		folder := filepath.Join(out, folders.unique(unsafe.ReplaceAllString(r.UserID, "_"), ""))
		if err := os.Mkdir(folder, 0o700); err != nil {
			return err
		}
		files := names{"report.json": true}
		for _, c := range r.Calendars {
			file := files.unique(unsafe.ReplaceAllString(c.ID, "_"), ".ics")
			if err := writeNew(filepath.Join(folder, file), c.ICS); err != nil {
				return err
			}
			rep.Calendars = append(rep.Calendars, reportCalendar{ID: c.ID, Name: c.Name, File: file, Items: c.Items, Problems: c.Problems})
			if len(c.Problems) > 0 {
				fmt.Fprintf(os.Stderr, "! %s: %d objects did not open (see report.json)\n", c.ID, len(c.Problems))
			}
		}
		b, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		if err := writeNew(filepath.Join(folder, "report.json"), append(b, '\n')); err != nil {
			return err
		}
		fmt.Printf("%s: %d calendars opened, %d not opened\n", r.UserID, len(r.Calendars), len(r.Unopened))
	}
	return nil
}

// names hands out names no earlier one equals, ignoring case.
type names map[string]bool

func (n names) unique(stem, ext string) string {
	name := stem + ext
	for i := 2; n[strings.ToLower(name)]; i++ {
		name = fmt.Sprintf("%s~%d%s", stem, i, ext)
	}
	n[strings.ToLower(name)] = true
	return name
}

func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
