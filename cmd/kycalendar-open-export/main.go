// Command kycalendar-open-export opens a sealed `kycalendar export-org` archive with a member's
// recovery code, offline. It is a separate binary because the server never links code that opens
// a slot, a wrap or a part (EE2; TestServerBuildOpensNoSlot).
package main

import (
	"crypto/sha256"
	"encoding/hex"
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

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/openexport"
	"github.com/Busnes-app/kycalendar/internal/readsecret"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "kycalendar-open-export:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin *os.File, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("kycalendar-open-export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	in := fs.String("in", "", "directory of the export-org archive (required)")
	out := fs.String("out", "", "new directory to write the opened calendars into (required)")
	code := fs.String("recovery-code", "", `recovery code; "-" reads it from standard input (required)`)
	exportKeyPath := fs.String("export-key", "", "path to the authorized export signing public key (required)")
	expectedOrg := fs.String("org", "", "expected org ID (optional; refuses archives for another org)")
	notBeforeStr := fs.String("not-before", "", "minimum acceptable export timestamp in RFC3339 (optional)")
	maxFileBytes := fs.Int64("max-file-bytes", 0, "override per-file byte limit (0 = default)")
	maxTotalBytes := fs.Int64("max-total-bytes", 0, "override cumulative archive byte limit (0 = default)")
	maxFiles := fs.Int("max-files", 0, "override archive file count limit (0 = default)")
	maxMembers := fs.Int("max-members", 0, "override member count limit (0 = default)")
	maxCalendars := fs.Int("max-calendars", 0, "override calendar count limit (0 = default)")
	maxChunksPerCal := fs.Int("max-chunks-per-calendar", 0, "override object chunk limit per calendar (0 = default)")
	maxTotalChunks := fs.Int("max-total-chunks", 0, "override total object chunk limit (0 = default)")
	maxObjsPerCal := fs.Int("max-objects-per-calendar", 0, "override object limit per calendar (0 = default)")
	maxTotalObjs := fs.Int("max-total-objects", 0, "override total object limit (0 = default)")
	maxDecodedBytes := fs.Int64("max-decoded-bytes", 0, "override archive-wide cumulative decoded output byte limit (0 = default)")
	maxMemberDecodedBytes := fs.Int64("max-member-decoded-bytes", 0, "override per-member decoded output byte limit (0 = default)")
	maxMemoryBytes := fs.Int64("max-memory-bytes", 0, "override archive-wide live decoded memory byte limit (0 = default)")
	maxTimezones := fs.Int("max-timezones", 0, "override distinct time zone definitions per calendar (0 = default); a calendar over it is reported with the value that opens it")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" || *out == "" || *code != "-" || *exportKeyPath == "" || fs.NArg() > 0 {
		return fmt.Errorf(`usage: kycalendar-open-export -in <dir> -out <dir> -export-key <pubkey-file> -recovery-code - [-org <id>] [-not-before <RFC3339>]   (the recovery code is read from standard input)`)
	}
	if *maxFileBytes < 0 || *maxTotalBytes < 0 || *maxFiles < 0 || *maxMembers < 0 || *maxCalendars < 0 ||
		*maxChunksPerCal < 0 || *maxTotalChunks < 0 || *maxObjsPerCal < 0 || *maxTotalObjs < 0 ||
		*maxDecodedBytes < 0 || *maxMemberDecodedBytes < 0 || *maxMemoryBytes < 0 || *maxTimezones < 0 {
		return fmt.Errorf("resource limits must be non-negative")
	}
	pub, err := sealedexport.LoadPublicKey(*exportKeyPath)
	if err != nil {
		return err
	}
	var notBefore time.Time
	if *notBeforeStr != "" {
		notBefore, err = time.Parse(time.RFC3339, *notBeforeStr)
		if err != nil {
			return fmt.Errorf("invalid -not-before timestamp %q: %w", *notBeforeStr, err)
		}
	}
	line, err := readsecret.Line(stdin, stderr, "Recovery code")
	if err != nil {
		return err
	}
	secret, err := contentkey.ParseRecoveryCode(strings.TrimSpace(line))
	if err != nil {
		return err
	}
	opts := openexport.Options{
		ExportKey:     pub,
		ExpectedOrgID: *expectedOrg,
		NotBefore:     notBefore,
		Limits: openexport.Limits{
			MaxFileBytes:                *maxFileBytes,
			MaxTotalBytes:               *maxTotalBytes,
			MaxArchiveFiles:             *maxFiles,
			MaxMembers:                  *maxMembers,
			MaxCalendars:                *maxCalendars,
			MaxChunksPerCalendar:        *maxChunksPerCal,
			MaxTotalChunks:              *maxTotalChunks,
			MaxObjectsPerCalendar:       *maxObjsPerCal,
			MaxTotalObjects:             *maxTotalObjs,
			MaxDecodedOutputBytes:       *maxDecodedBytes,
			MaxMemberDecodedOutputBytes: *maxMemberDecodedBytes,
			MaxMemoryBytes:              *maxMemoryBytes,
			MaxTimezones:                *maxTimezones,
		},
	}
	return streamOpenAndWrite(*in, *out, secret, opts, stdout, stderr)
}

var unsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// safeName makes an archive ID into one file or folder name that is valid on Linux, macOS and
// Windows. Only ASCII letters, digits, '.', '_' and '-' are kept. A long name is cut and tagged
// with a hash of the whole, as export-org does, so it stays far below the 255-byte component limit
// with a "~N" suffix and ".ics" added. Windows device names (CON, NUL, COM1, ... with or without an
// extension) get a "_" prefix, and a trailing dot, which Windows drops, gets a "_" suffix.
func safeName(raw, fallback string) string {
	s := unsafe.ReplaceAllString(raw, "_")
	if s == "" || s == "." || s == ".." {
		return fallback
	}
	if len(s) > 100 {
		h := sha256.Sum256([]byte(raw))
		s = s[:64] + "~" + hex.EncodeToString(h[:8])
	}
	if strings.HasSuffix(s, ".") {
		s += "_"
	}
	if windowsDeviceName(s) {
		s = "_" + s
	}
	return s
}

// windowsDeviceName reports whether name, up to its first dot, is a Windows device name.
func windowsDeviceName(name string) bool {
	base, _, _ := strings.Cut(strings.ToUpper(name), ".")
	switch base {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	return len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '0' && base[3] <= '9'
}

type report struct {
	OrgID       string           `json:"org_id"`
	ExportedAt  time.Time        `json:"exported_at"`
	SignerKeyID string           `json:"signer_key_id"`
	UserID      string           `json:"user_id"`
	Calendars   []reportCalendar `json:"calendars"`
	// NotRecovered are calendars this member holds a key for that were not written, with the
	// reason. The command exits non-zero when any member has one.
	NotRecovered []string `json:"not_recovered,omitempty"`
	Unopened     []string `json:"unopened,omitempty"`
}

type reportCalendar struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	File        string `json:"file"` // empty when Status is "not_recovered"
	Items       int    `json:"items"`
	// Status is "recovered", or "partly_recovered" when Missing objects or metadata did not open
	// or merge; File then holds everything that did, and Problems names what is missing. It is
	// "not_recovered" when File could not be made and only OlderKey was; the member's NotRecovered
	// says why.
	Status   string   `json:"status"`
	Missing  int      `json:"missing,omitempty"`
	Problems []string `json:"problems,omitempty"`
	// ImportByHand lists objects that opened but could not go into File, each saved as its own
	// file to check and import by hand. They are also counted in Missing.
	ImportByHand []reportHandImport `json:"import_by_hand,omitempty"`
	// OlderKey is what is sealed under an earlier version of the calendar's key. It isn't in File,
	// Items or Name, and it isn't missing.
	OlderKey *reportOlderKey `json:"older_key,omitempty"`
}

type reportOlderKey struct {
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	File        string `json:"file,omitempty"` // empty when only the name and description are
	Items       int    `json:"items,omitempty"`
	Note        string `json:"note"`
}

const olderKeyNote = "Sealed under a key the calendar no longer uses, for example since somebody's access ended. " +
	"Whoever had access then could have changed it or brought it back later, and the archive can't show whether they did. " +
	"Check it with the member before importing it."

type reportHandImport struct {
	Object string `json:"object"`
	File   string `json:"file"` // relative to the member's folder
	Note   string `json:"note"`
}

const (
	statusRecovered       = "recovered"
	statusPartlyRecovered = "partly_recovered"
	statusNotRecovered    = "not_recovered"
)

// calendarStatus is a calendar's status and the number of objects or metadata it is missing,
// counted by the opener even past the diagnostic cap.
func calendarStatus(c openexport.Calendar) (string, int) {
	missing := max(c.Missing, len(c.Problems))
	if c.NotMerged {
		return statusNotRecovered, missing
	}
	if missing > 0 {
		return statusPartlyRecovered, missing
	}
	return statusRecovered, 0
}

// olderMetadata names what o holds beside its items, or "".
func olderMetadata(o *reportOlderKey) string {
	switch {
	case o == nil || o.Name == "" && o.Description == "":
		return ""
	case o.Description == "":
		return "name"
	case o.Name == "":
		return "description"
	}
	return "name and description"
}

// Test hooks for deterministic symlink-swap regression tests; nil in production.
var (
	afterParentRootValidate func()
	afterOutRootOpen        func()
	afterUserDirMkdir       func(folder string)
	afterUserRootOpen       func(folder string)
	openStreamRoot          = openexport.OpenStreamRoot
)

// validatePinnedParentOutsideArchive checks by filesystem identity (os.SameFile) that the
// already-pinned output parent directory is neither the pinned input archive root nor any
// directory inside it, and that baseName does not yet exist in parentRoot. Because both roots are
// pinned before validation and never reopened by pathname, swapping pathnames afterward cannot
// redirect writes into the archive.
func validatePinnedParentOutsideArchive(inRoot, parentRoot *os.Root, baseName, in, out string, maxArchiveFiles int) error {
	inInfo, err := inRoot.Stat(".")
	if err != nil {
		return fmt.Errorf("stat input directory: %w", err)
	}
	if !inInfo.IsDir() {
		return fmt.Errorf("input archive %q is not a directory", in)
	}
	pInfo, err := parentRoot.Stat(".")
	if err != nil {
		return fmt.Errorf("stat output parent directory: %w", err)
	}
	if !pInfo.IsDir() {
		return fmt.Errorf("output parent of %q is not a directory", out)
	}
	if os.SameFile(pInfo, inInfo) {
		return fmt.Errorf("output directory %q must not be inside input archive %q", out, in)
	}
	maxFiles := maxArchiveFiles
	if maxFiles <= 0 {
		maxFiles = openexport.DefaultLimits().MaxArchiveFiles
	}
	maxDirs := max(4096, maxFiles)
	filesSeen := 0
	dirsSeen := 0
	const readDirBatchSize = 256
	errInsideArchive := fmt.Errorf("output directory %q must not be inside input archive %q", out, in)
	queue := []string{"."}
	for len(queue) > 0 {
		dirRel := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		f, err := inRoot.Open(dirRel)
		if err != nil {
			return err
		}
		for {
			entries, readErr := f.ReadDir(readDirBatchSize)
			for _, d := range entries {
				name := d.Name()
				rel := name
				if dirRel != "." {
					rel = dirRel + "/" + name
				}
				if d.Type().IsDir() {
					dirsSeen++
					if dirsSeen > maxDirs {
						_ = f.Close()
						return fmt.Errorf("%w: input archive %q contains too many directories", openexport.ErrLimitExceeded, in)
					}
					fi, err := inRoot.Stat(rel)
					if err != nil {
						_ = f.Close()
						return err
					}
					if os.SameFile(pInfo, fi) {
						_ = f.Close()
						return errInsideArchive
					}
					queue = append(queue, rel)
					continue
				}
				filesSeen++
				if filesSeen > maxFiles {
					_ = f.Close()
					return fmt.Errorf("%w: input archive %q contains more than %d files", openexport.ErrLimitExceeded, in, maxFiles)
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				_ = f.Close()
				return readErr
			}
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	if _, err := parentRoot.Lstat(baseName); err == nil {
		return fmt.Errorf("the output directory must be new: %s already exists", out)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("check output directory: %w", err)
	}
	return nil
}

// streamOpenAndWrite streams each verified calendar directly to disk through pinned os.Root
// handles so large multi-calendar archives do not retain every calendar's ICS bytes in memory at
// once. A calendar that cannot be recovered or written is listed in its member's report.json and
// the rest are still written; the run then returns an error so the command exits non-zero. If the
// archive fails verification or the output cannot be written at all, every directory created
// inside the pinned output root is removed before returning.
func streamOpenAndWrite(in, out string, secret []byte, opts openexport.Options, stdout, stderr io.Writer) error {
	cleanOut := filepath.Clean(out)
	baseName := filepath.Base(cleanOut)
	if out == "" || baseName == "." || baseName == ".." || baseName == string(filepath.Separator) {
		return fmt.Errorf("invalid output directory %q", out)
	}
	inRoot, err := os.OpenRoot(in)
	if err != nil {
		return fmt.Errorf("open input archive: %w", err)
	}
	defer inRoot.Close()
	parentRoot, err := os.OpenRoot(filepath.Dir(cleanOut))
	if err != nil {
		return fmt.Errorf("open output parent directory: %w", err)
	}
	defer parentRoot.Close()
	if err := validatePinnedParentOutsideArchive(inRoot, parentRoot, baseName, in, out, opts.Limits.MaxArchiveFiles); err != nil {
		return err
	}
	if afterParentRootValidate != nil {
		afterParentRootValidate()
	}

	const maxMemberReportProblems = 1024
	type memberStream struct {
		folderName     string
		files          names
		calendars      []reportCalendar
		notWritten     []string
		reportProblems int
	}
	var outRoot *os.Root
	folders := names{}
	byUser := map[string]*memberStream{}
	var createdFolders []string
	done := false
	defer func() {
		if !done && outRoot != nil {
			for _, f := range createdFolders {
				_ = outRoot.RemoveAll(f)
			}
			_ = outRoot.Close()
			_ = parentRoot.Remove(baseName)
		} else if outRoot != nil {
			_ = outRoot.Close()
		}
	}()

	ensureOutRoot := func() error {
		if outRoot != nil {
			return nil
		}
		if err := parentRoot.Mkdir(baseName, 0o700); err != nil {
			return fmt.Errorf("the output directory must be new: %w", err)
		}
		r, err := parentRoot.OpenRoot(baseName)
		if err != nil {
			_ = parentRoot.Remove(baseName)
			return fmt.Errorf("open output directory without following symlinks: %w", err)
		}
		outRoot = r
		if afterOutRootOpen != nil {
			afterOutRootOpen()
		}
		return nil
	}

	ensureMember := func(userID string) (*memberStream, error) {
		if ms, ok := byUser[userID]; ok {
			return ms, nil
		}
		if err := ensureOutRoot(); err != nil {
			return nil, err
		}
		folderName := folders.unique(safeName(userID, "user"), "")
		if err := outRoot.Mkdir(folderName, 0o700); err != nil {
			return nil, err
		}
		createdFolders = append(createdFolders, folderName)
		if afterUserDirMkdir != nil {
			afterUserDirMkdir(folderName)
		}
		ms := &memberStream{folderName: folderName, files: names{"report.json": true}}
		byUser[userID] = ms
		return ms, nil
	}

	arch, err := openStreamRoot(inRoot, secret, opts, func(userID string, c openexport.Calendar) error {
		ms, err := ensureMember(userID)
		if err != nil {
			return err
		}
		userRoot, err := outRoot.OpenRoot(ms.folderName)
		if err != nil {
			return fmt.Errorf("open member output directory %s without following symlinks: %w", ms.folderName, err)
		}
		if afterUserRootOpen != nil {
			afterUserRootOpen(ms.folderName)
		}
		file := ms.files.unique(safeName(c.ID, "calendar"), ".ics")
		var werr error
		if !c.NotMerged {
			werr = writeNewInRoot(userRoot, file, c.ICS)
		}
		var hand []reportHandImport
		var handProblems []string
		if werr == nil && len(c.HandImports) > 0 {
			hand, handProblems = writeHandImports(userRoot, ms.files.unique(strings.TrimSuffix(file, ".ics")+".import-by-hand", ""), c.HandImports)
		}
		var older *reportOlderKey
		if o := c.Older; werr == nil && o != nil {
			older = &reportOlderKey{Name: o.Name, Description: o.Description, Items: o.Items, Note: olderKeyNote}
			if len(o.ICS) > 0 {
				older.File = ms.files.unique(strings.TrimSuffix(file, ".ics")+".older-key", ".ics")
				if err := writeNewInRoot(userRoot, older.File, o.ICS); err != nil {
					ms.notWritten = append(ms.notWritten, fmt.Sprintf("%s: the %d items under an earlier key could not be written: %v", c.ID, o.Items, err))
					older.File, older.Items = "", 0
				}
			}
		}
		cerr := userRoot.Close()
		if cerr != nil {
			return cerr
		}
		if werr != nil {
			// One calendar that cannot be written must not cost the member the others.
			ms.notWritten = append(ms.notWritten, fmt.Sprintf("%s: could not be written: %v", c.ID, werr))
			return nil
		}
		probs := c.Problems
		if len(probs) > 0 {
			rem := maxMemberReportProblems - ms.reportProblems
			if rem <= 0 {
				probs = []string{fmt.Sprintf("... %d problem(s) omitted (member report limit %d reached)", len(probs), maxMemberReportProblems)}
			} else if len(probs) > rem {
				omitted := len(probs) - rem
				probs = append(append([]string(nil), probs[:rem]...), fmt.Sprintf("... and %d additional problem(s) omitted (member report limit %d reached)", omitted, maxMemberReportProblems))
				ms.reportProblems = maxMemberReportProblems
			} else {
				ms.reportProblems += len(probs)
			}
		}
		status, missing := calendarStatus(c)
		written, shown := file, file
		if c.NotMerged {
			written, shown = "", "the calendar's file"
		}
		ms.calendars = append(ms.calendars, reportCalendar{
			ID: c.ID, Name: c.Name, Description: c.Description, File: written, Items: c.Items,
			Status: status, Missing: missing, Problems: append(probs, handProblems...), ImportByHand: hand, OlderKey: older,
		})
		if older != nil && older.File != "" {
			fmt.Fprintf(stderr, "! %s: %s: %d items are not in %s; saved as %s/%s. %s\n", userID, c.ID, older.Items, shown, ms.folderName, older.File, older.Note)
		}
		if what := olderMetadata(older); what != "" {
			fmt.Fprintf(stderr, "! %s: %s: an older %s is under older_key in report.json. %s\n", userID, c.ID, what, older.Note)
		}
		for _, h := range hand {
			fmt.Fprintf(stderr, "! %s: %s: object %s did not go into %s; saved as %s/%s to check and import by hand (%s)\n", userID, c.ID, h.Object, shown, ms.folderName, h.File, h.Note)
		}
		return nil
	})
	if err != nil {
		return err
	}

	if err := ensureOutRoot(); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Archive verified: org %s, exported at %s (key %s)\n", arch.OrgID, arch.ExportedAt.UTC().Format(time.RFC3339), arch.SignerKeyID)
	notRecovered, partly := 0, 0
	for _, r := range arch.Members {
		ms, err := ensureMember(r.UserID)
		if err != nil {
			return err
		}
		failed := append(append([]string(nil), r.NotRecovered...), ms.notWritten...)
		notRecovered += len(failed)
		rep := report{
			OrgID:        arch.OrgID,
			ExportedAt:   arch.ExportedAt,
			SignerKeyID:  arch.SignerKeyID,
			UserID:       r.UserID,
			Calendars:    ms.calendars,
			NotRecovered: failed,
			Unopened:     r.Unopened,
		}
		b, err := json.MarshalIndent(&rep, "", "  ")
		if err != nil {
			return err
		}
		userRoot, err := outRoot.OpenRoot(ms.folderName)
		if err != nil {
			return fmt.Errorf("open member output directory %s without following symlinks: %w", ms.folderName, err)
		}
		werr := writeNewInRoot(userRoot, "report.json", append(b, '\n'))
		cerr := userRoot.Close()
		if werr != nil {
			return werr
		}
		if cerr != nil {
			return cerr
		}
		recovered, memberPartly := 0, 0
		for _, rc := range ms.calendars {
			switch rc.Status {
			case statusRecovered:
				recovered++
			case statusPartlyRecovered:
				memberPartly++
			}
		}
		partly += memberPartly
		fmt.Fprintf(stdout, "%s: %d calendars recovered, %d partly recovered, %d not recovered, %d not opened (no key held; see report.json)\n",
			r.UserID, recovered, memberPartly, len(failed), len(r.Unopened))
		for _, rc := range ms.calendars {
			if rc.Status == statusNotRecovered {
				continue // named below with the reason; what is under an earlier key was named above
			}
			if rc.Status == statusPartlyRecovered {
				fmt.Fprintf(stdout, "  PARTLY recovered %s -> %s/%s (%d items; %d objects or metadata missing)\n", rc.ID, ms.folderName, rc.File, rc.Items, rc.Missing)
				fmt.Fprintf(stderr, "! %s: partly recovered: %s: %d objects or metadata did not open (listed in report.json)\n", r.UserID, rc.ID, rc.Missing)
				continue
			}
			fmt.Fprintf(stdout, "  recovered %s -> %s/%s (%d items)\n", rc.ID, ms.folderName, rc.File, rc.Items)
		}
		for _, f := range failed {
			fmt.Fprintf(stderr, "! %s: not recovered: %s\n", r.UserID, f)
		}
	}
	done = true
	if notRecovered > 0 || partly > 0 {
		return fmt.Errorf("%d calendar(s) not recovered and %d partly recovered (listed above and in report.json); everything that was recovered is in %s", notRecovered, partly, out)
	}
	return nil
}

// writeHandImports saves each object in its own .ics file in a new folder of the member's folder,
// named after the calendar file, and lists what it saved. An object it cannot save is reported
// as a problem instead; the others are still saved.
func writeHandImports(userRoot *os.Root, folder string, objs []openexport.HandImport) ([]reportHandImport, []string) {
	fail := func(name string, err error) string {
		return fmt.Sprintf("%s: could not be saved to import by hand: %v", name, err)
	}
	var problems []string
	if err := userRoot.Mkdir(folder, 0o700); err != nil {
		for _, o := range objs {
			problems = append(problems, fail(o.Name, err))
		}
		return nil, problems
	}
	dir, err := userRoot.OpenRoot(folder)
	if err != nil {
		for _, o := range objs {
			problems = append(problems, fail(o.Name, err))
		}
		return nil, problems
	}
	defer dir.Close()
	files := names{}
	var saved []reportHandImport
	for _, o := range objs {
		f := files.unique(safeName(strings.TrimSuffix(o.Name, ".ics"), "object"), ".ics")
		if err := writeNewInRoot(dir, f, o.ICal); err != nil {
			problems = append(problems, fail(o.Name, err))
			continue
		}
		saved = append(saved, reportHandImport{Object: o.Name, File: folder + "/" + f, Note: o.Note})
	}
	return saved, problems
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

// writeNewInRoot creates name exclusively and writes data to it. A file it created but could not
// finish is removed, so no partial calendar is left behind; an existing file is never touched.
func writeNewInRoot(root *os.Root, name string, data []byte) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = root.Remove(name)
	}
	return err
}
