// Package openexport opens a sealed `kycalendar export-org` archive on a client with a member's
// recovery code (E2EE spec, Org lifecycle; build plan P8). It first verifies the archive's signed
// snapshot commitment (org, export time, exact file hashes, calendar IDs, and verified chain heads)
// against an authorized export public key, enforces cumulative resource budgets while streaming
// object chunks, and then opens the recovery slot, account key versions, calendar key versions, and
// each sealed part against the archive's verified chains.
//
// Client only: it opens slots, wraps and parts, so no server package imports it
// (TestServerForbiddenImports).
package openexport

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/calexport"
	ck "github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
)

var (
	// ErrNoMember is a recovery code that opens no member of the archive.
	ErrNoMember = errors.New("openexport: this recovery code opens no member of the archive")
	// ErrLimitExceeded is returned when an archive exceeds any per-file, cumulative byte, count,
	// or decoded output budget.
	ErrLimitExceeded = errors.New("openexport: archive limit exceeded")
)

const (
	defaultMaxFileBytes                int64 = sealedexport.MaxFileBytes
	defaultMaxTotalBytes               int64 = sealedexport.MaxTotalBytes
	defaultMaxArchiveFiles                   = sealedexport.MaxArchiveFiles
	defaultMaxArchiveDirs                    = 4_096
	defaultMaxMembers                        = sealedexport.MaxMembers
	defaultMaxCalendars                      = sealedexport.MaxCalendars
	defaultMaxChunksPerCalendar              = sealedexport.MaxChunksPerCalendar
	defaultMaxTotalChunks                    = sealedexport.MaxTotalChunks
	defaultMaxObjectsPerCalendar             = sealedexport.MaxObjectsPerCalendar
	defaultMaxTotalObjects                   = sealedexport.MaxTotalObjects
	defaultMaxDecodedOutputBytes       int64 = sealedexport.MaxDecodedOutputBytes
	defaultMaxMemberDecodedOutputBytes int64 = sealedexport.MaxMemberDecodedOutputBytes
	defaultMaxMemoryBytes              int64 = sealedexport.MaxMemoryBytes

	// Per-object identifier and per-calendar diagnostic bounds enforced while opening calendars.
	maxObjectNameBytes      = sealedexport.MaxObjectNameBytes
	maxObjectUIDBytes       = sealedexport.MaxObjectUIDBytes
	maxProblemBytes         = sealedexport.MaxProblemBytes
	maxDiagnosticsPerHolder = sealedexport.MaxDiagnosticsPerHolder

	// Files up to stageInMemThreshold are staged in a bounded byte buffer for pre-decode SHA-256
	// authentication; larger committed files stream to a private 0600 temp file using a fixed
	// 32 KiB copy buffer so unauthenticated files cannot trigger large heap allocations.
	stageInMemThreshold int64 = 64 << 10
	readDirBatchSize          = 256
)

func truncateProblem(s string) string {
	if len(s) <= maxProblemBytes {
		return s
	}
	return s[:maxProblemBytes-3] + "..."
}

// Limits bounds the total bytes, counts, decoded output, and live decoded memory Open will process
// from one archive. Zero fields fall back to DefaultLimits (with MaxMemberDecodedOutputBytes and
// MaxMemoryBytes defaulting to MaxDecodedOutputBytes when left zero).
type Limits struct {
	MaxFileBytes                int64
	MaxTotalBytes               int64
	MaxArchiveFiles             int
	MaxMembers                  int
	MaxCalendars                int
	MaxChunksPerCalendar        int
	MaxTotalChunks              int
	MaxObjectsPerCalendar       int
	MaxTotalObjects             int
	MaxDecodedOutputBytes       int64
	MaxMemberDecodedOutputBytes int64
	MaxMemoryBytes              int64
	// MaxTimezones bounds the distinct VTIMEZONE definitions merged into one calendar. Sealed zone
	// properties can make definitions distinct where export-org cannot see it, so a calendar over
	// it is reported with the value that opens it; MaxMemoryBytes still bounds what they hold.
	MaxTimezones int
}

// DefaultLimits returns conservative cumulative limits for opening a sealed archive.
func DefaultLimits() Limits {
	return Limits{
		MaxFileBytes:                defaultMaxFileBytes,
		MaxTotalBytes:               defaultMaxTotalBytes,
		MaxArchiveFiles:             defaultMaxArchiveFiles,
		MaxMembers:                  defaultMaxMembers,
		MaxCalendars:                defaultMaxCalendars,
		MaxChunksPerCalendar:        defaultMaxChunksPerCalendar,
		MaxTotalChunks:              defaultMaxTotalChunks,
		MaxObjectsPerCalendar:       defaultMaxObjectsPerCalendar,
		MaxTotalObjects:             defaultMaxTotalObjects,
		MaxDecodedOutputBytes:       defaultMaxDecodedOutputBytes,
		MaxMemberDecodedOutputBytes: defaultMaxMemberDecodedOutputBytes,
		MaxMemoryBytes:              defaultMaxMemoryBytes,
		MaxTimezones:                calexport.DefaultMaxTimezones,
	}
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = d.MaxFileBytes
	}
	if l.MaxTotalBytes <= 0 {
		l.MaxTotalBytes = d.MaxTotalBytes
	}
	if l.MaxArchiveFiles <= 0 {
		l.MaxArchiveFiles = d.MaxArchiveFiles
	}
	if l.MaxMembers <= 0 {
		l.MaxMembers = d.MaxMembers
	}
	if l.MaxCalendars <= 0 {
		l.MaxCalendars = d.MaxCalendars
	}
	if l.MaxChunksPerCalendar <= 0 {
		l.MaxChunksPerCalendar = d.MaxChunksPerCalendar
	}
	if l.MaxTotalChunks <= 0 {
		l.MaxTotalChunks = d.MaxTotalChunks
	}
	if l.MaxObjectsPerCalendar <= 0 {
		l.MaxObjectsPerCalendar = d.MaxObjectsPerCalendar
	}
	if l.MaxTotalObjects <= 0 {
		l.MaxTotalObjects = d.MaxTotalObjects
	}
	if l.MaxDecodedOutputBytes <= 0 {
		l.MaxDecodedOutputBytes = d.MaxDecodedOutputBytes
	}
	if l.MaxMemberDecodedOutputBytes <= 0 {
		l.MaxMemberDecodedOutputBytes = l.MaxDecodedOutputBytes
	}
	if l.MaxMemoryBytes <= 0 {
		l.MaxMemoryBytes = l.MaxDecodedOutputBytes
	}
	if l.MaxTimezones <= 0 {
		l.MaxTimezones = d.MaxTimezones
	}
	return l
}

// Options configures archive authentication, freshness checks, and resource limits for Open.
type Options struct {
	// ExportKey is the authorized export public key whose signature over commitment.json must
	// verify. Required: Open refuses an archive without an authorized key.
	ExportKey *hybridsig.PublicKey
	// ExpectedOrgID, when non-empty, requires the signed commitment's org_id to match.
	ExpectedOrgID string
	// NotBefore, when non-zero, refuses archives whose signed exported_at is earlier than NotBefore.
	NotBefore time.Time
	// NotAfter, when non-zero, refuses archives whose signed exported_at is later than NotAfter.
	NotAfter time.Time
	// Limits overrides DefaultLimits when non-zero fields are set.
	Limits Limits
}

// Archive is the verified result of opening a sealed export archive.
type Archive struct {
	OrgID       string
	ExportedAt  time.Time
	SignerKeyID string
	Members     []Result
}

// Calendar is one calendar a member's keys opened.
type Calendar struct {
	ID, Name, Description string
	ICS                   []byte
	Items                 int
	// NotMerged marks a calendar whose own part is over a limit and named in Result.NotRecovered: ICS
	// is empty, and the calendar is here for what Older holds.
	NotMerged bool
	// Problems are objects that did not open or merge, by object name, with the reason. A calendar
	// with problems is never reported as whole.
	Problems []string
	// Missing counts the objects and metadata that did not open or merge, exactly, even when the
	// diagnostic cap leaves some of them out of Problems. Non-zero means partly recovered.
	Missing int
	// Older is what is sealed under an earlier version of the calendar's key, apart from the rest;
	// nil when there is none.
	Older *Older
	// HandImports are objects that opened but cannot go into ICS (each is also a problem and
	// counted in Missing), kept so a person can check them and import them by hand.
	HandImports []HandImport
}

// Older is the part of a calendar sealed under a key version that a later one replaced, as after
// somebody's access ended. The archive can't show when it was written, so whoever held that key and
// could write to the server may have put it there or brought it back: it is never mixed into the
// calendar's own ICS, and a person decides whether to keep it. Name and Description are set only when
// they are sealed that way.
type Older struct {
	Name, Description string
	ICS               []byte
	Items             int
}

// HandImport is an object whose iCalendar has a parameter value over calendar.MaxParamValue,
// which the merge will not decode (an older or faulty client sealed it). ICal is its text byte
// for byte: the merged object when only the result was over the limit, otherwise the newest
// sealed base, which Note qualifies.
type HandImport struct {
	Name string
	ICal []byte
	Note string
}

// longParamObject is openObject's error for an object kept as a HandImport.
type longParamObject struct {
	ical []byte
	note string
}

func (*longParamObject) Error() string { return "parameter value too long" }

// longParamText is the text openObject keeps when the merge refused an over-long parameter in the
// skeleton or the newest base: that base's iCalendar exactly as sealed, or nil if neither holds one.
func longParamText(skel []byte, layers []skeleton.LayerV2) *longParamObject {
	newest := -1
	for i, l := range layers {
		if l.Base && (newest < 0 || l.Seq > layers[newest].Seq) {
			newest = i
		}
	}
	if newest < 0 {
		return nil
	}
	base, err := skeleton.DecodeBase(layers[newest].Plaintext)
	if err != nil || !(calendar.LongParams(skel) || calendar.LongParams(base.ICal)) {
		return nil
	}
	later := 0
	for _, l := range layers {
		if !l.Base && l.Seq > layers[newest].Seq {
			later++
		}
	}
	note := "the object as last sealed in full; attendee parameters kept apart from it (such as names) are not included"
	if later > 0 {
		note += fmt.Sprintf(", nor %d later change(s)", later)
	}
	return &longParamObject{ical: base.ICal, note: note}
}

// Result is what one member's recovery code opened.
type Result struct {
	UserID    string
	Calendars []Calendar
	// Unopened are sealed calendars this member's keys do not open, with the reason.
	Unopened []string
	// NotRecovered are calendars this member holds a key for that could not be recovered, with the
	// reason, one entry per calendar and never capped. Each is skipped on its own; the member's
	// other calendars are still opened.
	NotRecovered []string
}

type manifest struct {
	Format     string             `json:"format"`
	OrgID      string             `json:"org_id"`
	ExportedAt time.Time          `json:"exported_at"`
	Notice     string             `json:"notice"`
	Members    []string           `json:"members"`
	Calendars  []manifestCalendar `json:"calendars"`
}

type manifestCalendar struct {
	ID            string `json:"id"`
	File          string `json:"file"`
	Sealed        bool   `json:"sealed"`
	PlaintextFile string `json:"plaintext_file"`
	Unmerged      []struct {
		File string `json:"file"`
		Name string `json:"name"`
	} `json:"unmerged"`
}

type budget struct {
	limits        Limits
	totalBytes    int64
	totalChunks   int
	totalObjects  int
	totalDecoded  int64
	memberDecoded []int64
	liveMem       int64
	// Retained diagnostic strings per member, shared across every calendar and Unopened list, and
	// the unopened calendars past the cap.
	diag, unopenedOmitted []int
}

// retainDiag reserves memory for one retained diagnostic string of member i. It reports false,
// reserving nothing, once the member's shared cap is spent.
func (b *budget) retainDiag(i int, msg string) (bool, error) {
	if b.diag[i] >= maxDiagnosticsPerHolder {
		return false, nil
	}
	if err := b.addMemory(int64(len(msg)) + sealedexport.DiagnosticOverheadBytes); err != nil {
		return false, err
	}
	b.diag[i]++
	return true, nil
}

// addUnopened records why member i's keys do not open a calendar, within the shared cap.
func (b *budget) addUnopened(results []Result, i int, msg string) error {
	msg = truncateProblem(msg)
	ok, err := b.retainDiag(i, msg)
	if err != nil {
		return err
	}
	if !ok {
		b.unopenedOmitted[i]++
		return nil
	}
	results[i].Unopened = append(results[i].Unopened, msg)
	return nil
}

// addNotRecovered records why a calendar member i holds a key for could not be recovered. It is
// outside the diagnostic cap, so every such calendar keeps its own entry: there is at most one per
// committed calendar, each cut to MaxProblemBytes and charged to MaxMemoryBytes.
func (b *budget) addNotRecovered(results []Result, i int, msg string) error {
	msg = truncateProblem(msg)
	if err := b.addMemory(int64(len(msg)) + sealedexport.DiagnosticOverheadBytes); err != nil {
		return err
	}
	results[i].NotRecovered = append(results[i].NotRecovered, msg)
	return nil
}

func (b *budget) addBytes(file string, n int64) error {
	if n < 0 {
		return fmt.Errorf("openexport: invalid byte count for %s", file)
	}
	if n > b.limits.MaxTotalBytes-b.totalBytes {
		return fmt.Errorf("%w: total archive bytes exceed %d while reading %s", ErrLimitExceeded, b.limits.MaxTotalBytes, file)
	}
	b.totalBytes += n
	return nil
}

// addDecoded enforces both the per-member decoded output cap (MaxMemberDecodedOutputBytes) and the
// archive-wide cumulative decoded output budget (MaxDecodedOutputBytes) across all matched members.
func (b *budget) addDecoded(memberIdx int, n int64) error {
	if n < 0 {
		return errors.New("openexport: invalid decoded output size")
	}
	if n > b.limits.MaxMemberDecodedOutputBytes-b.memberDecoded[memberIdx] {
		return fmt.Errorf("%w: member decoded output exceeds %d bytes", ErrLimitExceeded, b.limits.MaxMemberDecodedOutputBytes)
	}
	if n > b.limits.MaxDecodedOutputBytes-b.totalDecoded {
		return fmt.Errorf("%w: archive decoded output exceeds %d bytes", ErrLimitExceeded, b.limits.MaxDecodedOutputBytes)
	}
	b.memberDecoded[memberIdx] += n
	b.totalDecoded += n
	return nil
}

// addMemory enforces the archive-wide live decoded memory budget across all in-flight and retained
// decoded buffers.
func (b *budget) addMemory(n int64) error {
	if n < 0 {
		return errors.New("openexport: invalid memory size")
	}
	if n > b.limits.MaxMemoryBytes-b.liveMem {
		return fmt.Errorf("%w: archive decoded memory exceeds %d bytes", ErrLimitExceeded, b.limits.MaxMemoryBytes)
	}
	b.liveMem += n
	return nil
}

func (b *budget) releaseMemory(n int64) {
	if n <= 0 {
		return
	}
	b.liveMem -= n
	if b.liveMem < 0 {
		b.liveMem = 0
	}
}

func (b *budget) remainingMemory() int64 {
	if b.liveMem >= b.limits.MaxMemoryBytes {
		return 0
	}
	return b.limits.MaxMemoryBytes - b.liveMem
}

// boundedICSBuffer buffers the merged ICS bytes for one calendar while charging decoded output
// and live memory before every write.
type boundedICSBuffer struct {
	b            *budget
	memberIdx    int
	memAccounted int64
	buf          bytes.Buffer
}

func (w *boundedICSBuffer) Write(p []byte) (int, error) {
	n := int64(len(p))
	if n == 0 {
		return 0, nil
	}
	if err := w.b.addDecoded(w.memberIdx, n); err != nil {
		return 0, err
	}
	if err := w.b.addMemory(n); err != nil {
		return 0, err
	}
	w.memAccounted += n
	return w.buf.Write(p)
}

// budgetReader enforces per-file and cumulative archive byte limits while computing SHA-256 over
// the exact bytes read.
type budgetReader struct {
	r        io.Reader
	file     string
	fileMax  int64
	fileRead int64
	b        *budget
	h        hash.Hash
}

func newBudgetReader(r io.Reader, file string, fileMax int64, b *budget) *budgetReader {
	return &budgetReader{r: r, file: file, fileMax: fileMax, b: b, h: sha256.New()}
}

func (br *budgetReader) Read(p []byte) (int, error) {
	n, err := br.r.Read(p)
	if n > 0 {
		br.fileRead += int64(n)
		if br.fileRead > br.fileMax {
			return 0, fmt.Errorf("%w: %s exceeds per-file limit of %d bytes", ErrLimitExceeded, br.file, br.fileMax)
		}
		if berr := br.b.addBytes(br.file, int64(n)); berr != nil {
			return 0, berr
		}
		_, _ = br.h.Write(p[:n])
	}
	return n, err
}

func (br *budgetReader) sumHex() string {
	return hex.EncodeToString(br.h.Sum(nil))
}

func openRegular(root *os.Root, file string, maxBytes int64) (*os.File, os.FileInfo, error) {
	if !filepath.IsLocal(file) || strings.Contains(file, "\\") {
		return nil, nil, fmt.Errorf("openexport: %q is outside the archive", file)
	}
	f, err := root.Open(filepath.FromSlash(file))
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("openexport: %s is not a regular file", file)
	}
	if fi.Size() > maxBytes {
		f.Close()
		return nil, nil, fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrLimitExceeded, file, fi.Size(), maxBytes)
	}
	return f, fi, nil
}

const (
	defaultMaxCommitmentMemoryBytes int64 = 32 << 20
	maxCommitmentStringBytes              = 4096
	maxCommitmentSignatureBytes           = 16 << 10
	maxCommitmentHeadsPerChain            = 64
)

type commitMemBudget struct {
	lease       *memLease
	used, limit int64
}

func (m *commitMemBudget) reserve(n int64) error {
	if n < 0 || n > m.limit-m.used {
		return fmt.Errorf("%w: commitment exceeds memory limit of %d bytes", ErrLimitExceeded, m.limit)
	}
	if m.lease != nil {
		if err := m.lease.add(n); err != nil {
			return err
		}
	}
	m.used += n
	return nil
}

func readCommitment(root *os.Root, b *budget) (*sealedexport.Commitment, int64, memLease, int64, int64, error) {
	memLimit := defaultMaxCommitmentMemoryBytes
	if b.limits.MaxArchiveFiles > defaultMaxArchiveFiles || b.limits.MaxCalendars > defaultMaxCalendars || b.limits.MaxMembers > defaultMaxMembers {
		memLimit = b.limits.MaxMemoryBytes
	} else if b.limits.MaxMemoryBytes < memLimit {
		memLimit = b.limits.MaxMemoryBytes
	}
	if memLimit > b.limits.MaxFileBytes {
		memLimit = b.limits.MaxFileBytes
	}
	limit := min(b.limits.MaxFileBytes, memLimit)
	f, _, err := openRegular(root, sealedexport.CommitmentFile, limit)
	if err != nil {
		return nil, 0, memLease{b: b}, 0, 0, fmt.Errorf("openexport: read %s: %w", sealedexport.CommitmentFile, err)
	}
	defer f.Close()
	br := newBudgetReader(f, sealedexport.CommitmentFile, limit, b)
	lease := memLease{b: b}
	cm := &commitMemBudget{lease: &lease, limit: memLimit}
	commit, sigMem, chainsMem, err := decodeCommitmentStream(br, b.limits, cm)
	if err != nil {
		lease.releaseAll()
		return nil, 0, memLease{b: b}, 0, 0, fmt.Errorf("openexport: decode %s: %w", sealedexport.CommitmentFile, err)
	}
	return commit, br.fileRead, lease, sigMem, chainsMem, nil
}

// decodeCommitmentStream stream-decodes commitment.json token by token, enforcing every configured
// collection count limit and commitment memory budget before materializing entries or verifying
// the signature.
func decodeCommitmentStream(br *budgetReader, limits Limits, cm *commitMemBudget) (*sealedexport.Commitment, int64, int64, error) {
	dec := json.NewDecoder(br)
	dec.UseNumber()
	if err := expectDelim(dec, '{'); err != nil {
		return nil, 0, 0, err
	}
	commit := &sealedexport.Commitment{}
	var sigMem, chainsMem int64
	seen := map[string]bool{}
	for dec.More() {
		key, err := readObjectKey(dec, seen)
		if err != nil {
			return nil, 0, 0, err
		}
		switch key {
		case "format":
			s, err := readBoundedString(dec, cm, maxCommitmentStringBytes)
			if err != nil {
				return nil, 0, 0, err
			}
			commit.Format = s
		case "org_id":
			s, err := readBoundedString(dec, cm, maxCommitmentStringBytes)
			if err != nil {
				return nil, 0, 0, err
			}
			commit.OrgID = s
		case "exported_at":
			s, err := readBoundedString(dec, cm, 128)
			if err != nil {
				return nil, 0, 0, err
			}
			t, err := time.Parse(time.RFC3339Nano, s)
			if err != nil {
				return nil, 0, 0, fmt.Errorf("invalid exported_at: %w", err)
			}
			commit.ExportedAt = t
		case "key_id":
			s, err := readBoundedString(dec, cm, maxCommitmentStringBytes)
			if err != nil {
				return nil, 0, 0, err
			}
			commit.KeyID = s
		case "files":
			files, err := decodeCommittedFiles(dec, limits, cm)
			if err != nil {
				return nil, 0, 0, err
			}
			commit.Files = files
		case "members":
			members, err := readBoundedStringSlice(dec, cm, limits.MaxMembers, "members")
			if err != nil {
				return nil, 0, 0, err
			}
			commit.Members = members
		case "calendars":
			cals, err := decodeCommittedCalendars(dec, limits, cm)
			if err != nil {
				return nil, 0, 0, err
			}
			commit.Calendars = cals
		case "chains":
			before := cm.used
			chains, err := decodeCommittedOrgChains(dec, limits, cm)
			if err != nil {
				return nil, 0, 0, err
			}
			chainsMem = cm.used - before
			commit.Chains = chains
		case "signature":
			before := cm.used
			sig, err := readBoundedBase64(dec, cm, maxCommitmentSignatureBytes)
			if err != nil {
				return nil, 0, 0, err
			}
			sigMem = cm.used - before
			commit.Signature = sig
		default:
			return nil, 0, 0, fmt.Errorf("unexpected JSON key %q", key)
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return nil, 0, 0, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, 0, 0, fmt.Errorf("unexpected trailing JSON data in %s", br.file)
		}
		return nil, 0, 0, err
	}
	if _, err := io.Copy(io.Discard, br); err != nil {
		return nil, 0, 0, err
	}
	return commit, sigMem, chainsMem, nil
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := tok.(json.Delim); !ok || d != want {
		return fmt.Errorf("expected %q, got %v", want, tok)
	}
	return nil
}

func readObjectKey(dec *json.Decoder, seen map[string]bool) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	key, ok := tok.(string)
	if !ok {
		return "", fmt.Errorf("expected string key, got %T", tok)
	}
	if len(key) > maxCommitmentStringBytes {
		return "", fmt.Errorf("%w: commitment key exceeds %d bytes", ErrLimitExceeded, maxCommitmentStringBytes)
	}
	if seen[key] {
		return "", fmt.Errorf("duplicate JSON key %q", key)
	}
	seen[key] = true
	return key, nil
}

func readBoundedString(dec *json.Decoder, cm *commitMemBudget, maxLen int) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	if tok == nil {
		return "", nil
	}
	s, ok := tok.(string)
	if !ok {
		return "", fmt.Errorf("expected JSON string, got %T", tok)
	}
	if len(s) > maxLen {
		return "", fmt.Errorf("%w: commitment string exceeds %d bytes", ErrLimitExceeded, maxLen)
	}
	if err := cm.reserve(int64(len(s)) + 16); err != nil {
		return "", err
	}
	return s, nil
}

func readBoundedBase64(dec *json.Decoder, cm *commitMemBudget, maxDecoded int) ([]byte, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, nil
	}
	s, ok := tok.(string)
	if !ok {
		return nil, fmt.Errorf("expected base64 string, got %T", tok)
	}
	if len(s) > base64.StdEncoding.EncodedLen(maxDecoded) {
		return nil, fmt.Errorf("%w: commitment signature exceeds %d bytes", ErrLimitExceeded, maxDecoded)
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	if len(b) > maxDecoded {
		return nil, fmt.Errorf("%w: commitment signature exceeds %d bytes", ErrLimitExceeded, maxDecoded)
	}
	if err := cm.reserve(int64(len(b)) + 24); err != nil {
		return nil, err
	}
	return b, nil
}

func readBoundedInt64(dec *json.Decoder) (int64, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, fmt.Errorf("expected integer, got %T", tok)
	}
	return strconv.ParseInt(string(num), 10, 64)
}

func readBoundedStringSlice(dec *json.Decoder, cm *commitMemBudget, maxEntries int, label string) ([]string, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, fmt.Errorf("expected JSON array for %s", label)
	}
	var out []string
	for dec.More() {
		if len(out) >= maxEntries {
			return nil, fmt.Errorf("%w: commitment %s exceeds limit of %d", ErrLimitExceeded, label, maxEntries)
		}
		s, err := readBoundedString(dec, cm, maxCommitmentStringBytes)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	if err := expectDelim(dec, ']'); err != nil {
		return nil, err
	}
	return out, nil
}

func decodeCommittedFiles(dec *json.Decoder, limits Limits, cm *commitMemBudget) ([]sealedexport.CommittedFile, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, errors.New("expected JSON array for files")
	}
	maxFiles := max(0, limits.MaxArchiveFiles-1)
	var out []sealedexport.CommittedFile
	for dec.More() {
		if len(out) >= maxFiles {
			return nil, fmt.Errorf("%w: commitment archive has more than %d files (limit %d)", ErrLimitExceeded, limits.MaxArchiveFiles, limits.MaxArchiveFiles)
		}
		if err := cm.reserve(96); err != nil {
			return nil, err
		}
		if err := expectDelim(dec, '{'); err != nil {
			return nil, err
		}
		var cf sealedexport.CommittedFile
		seen := map[string]bool{}
		for dec.More() {
			k, err := readObjectKey(dec, seen)
			if err != nil {
				return nil, err
			}
			switch k {
			case "path":
				s, err := readBoundedString(dec, cm, maxCommitmentStringBytes)
				if err != nil {
					return nil, err
				}
				cf.Path = s
			case "size":
				sz, err := readBoundedInt64(dec)
				if err != nil {
					return nil, err
				}
				cf.Size = sz
			case "sha256":
				s, err := readBoundedString(dec, cm, 128)
				if err != nil {
					return nil, err
				}
				cf.SHA256 = s
			default:
				return nil, fmt.Errorf("unexpected JSON key %q in files entry", k)
			}
		}
		if err := expectDelim(dec, '}'); err != nil {
			return nil, err
		}
		out = append(out, cf)
	}
	if err := expectDelim(dec, ']'); err != nil {
		return nil, err
	}
	return out, nil
}

func decodeCommittedCalendars(dec *json.Decoder, limits Limits, cm *commitMemBudget) ([]sealedexport.CommittedCalendar, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, errors.New("expected JSON array for calendars")
	}
	var out []sealedexport.CommittedCalendar
	totalChunks := 0
	for dec.More() {
		if len(out) >= limits.MaxCalendars {
			return nil, fmt.Errorf("%w: commitment calendars exceeds limit of %d", ErrLimitExceeded, limits.MaxCalendars)
		}
		if err := cm.reserve(128); err != nil {
			return nil, err
		}
		if err := expectDelim(dec, '{'); err != nil {
			return nil, err
		}
		var cc sealedexport.CommittedCalendar
		seen := map[string]bool{}
		for dec.More() {
			k, err := readObjectKey(dec, seen)
			if err != nil {
				return nil, err
			}
			switch k {
			case "id":
				s, err := readBoundedString(dec, cm, maxCommitmentStringBytes)
				if err != nil {
					return nil, err
				}
				cc.ID = s
			case "file":
				s, err := readBoundedString(dec, cm, maxCommitmentStringBytes)
				if err != nil {
					return nil, err
				}
				cc.File = s
			case "object_files":
				remaining := limits.MaxTotalChunks - totalChunks
				capHere := min(limits.MaxChunksPerCalendar, remaining)
				files, err := readBoundedStringSlice(dec, cm, max(0, capHere), "object_files")
				if err != nil {
					return nil, err
				}
				totalChunks += len(files)
				cc.ObjectFiles = files
			case "grant_heads":
				heads, err := readBoundedStringSlice(dec, cm, maxCommitmentHeadsPerChain, "grant_heads")
				if err != nil {
					return nil, err
				}
				cc.GrantHeads = heads
			case "key_heads":
				heads, err := readBoundedStringSlice(dec, cm, maxCommitmentHeadsPerChain, "key_heads")
				if err != nil {
					return nil, err
				}
				cc.KeyHeads = heads
			default:
				return nil, fmt.Errorf("unexpected JSON key %q in calendars entry", k)
			}
		}
		if err := expectDelim(dec, '}'); err != nil {
			return nil, err
		}
		out = append(out, cc)
	}
	if err := expectDelim(dec, ']'); err != nil {
		return nil, err
	}
	return out, nil
}

func decodeCommittedOrgChains(dec *json.Decoder, limits Limits, cm *commitMemBudget) (sealedexport.CommittedOrgChains, error) {
	var out sealedexport.CommittedOrgChains
	tok, err := dec.Token()
	if err != nil {
		return out, err
	}
	if tok == nil {
		return out, nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return out, errors.New("expected JSON object for chains")
	}
	seen := map[string]bool{}
	for dec.More() {
		k, err := readObjectKey(dec, seen)
		if err != nil {
			return out, err
		}
		switch k {
		case "org_root_heads":
			heads, err := readBoundedStringSlice(dec, cm, maxCommitmentHeadsPerChain, "org_root_heads")
			if err != nil {
				return out, err
			}
			out.OrgRootHeads = heads
		case "accounts":
			accts, err := decodeCommittedAccounts(dec, limits, cm)
			if err != nil {
				return out, err
			}
			out.Accounts = accts
		case "groups":
			groups, err := decodeCommittedGroups(dec, limits, cm)
			if err != nil {
				return out, err
			}
			out.Groups = groups
		default:
			return out, fmt.Errorf("unexpected JSON key %q in chains", k)
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return out, err
	}
	return out, nil
}

func decodeCommittedAccounts(dec *json.Decoder, limits Limits, cm *commitMemBudget) (map[string]sealedexport.CommittedAccountChains, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("expected JSON object for chains.accounts")
	}
	out := map[string]sealedexport.CommittedAccountChains{}
	seen := map[string]bool{}
	for dec.More() {
		if len(out) >= limits.MaxMembers {
			return nil, fmt.Errorf("%w: commitment accounts exceeds limit of %d", ErrLimitExceeded, limits.MaxMembers)
		}
		id, err := readObjectKey(dec, seen)
		if err != nil {
			return nil, err
		}
		if err := cm.reserve(int64(len(id)) + 128); err != nil {
			return nil, err
		}
		if err := expectDelim(dec, '{'); err != nil {
			return nil, err
		}
		var ac sealedexport.CommittedAccountChains
		fseen := map[string]bool{}
		for dec.More() {
			fk, err := readObjectKey(dec, fseen)
			if err != nil {
				return nil, err
			}
			switch fk {
			case "bundle_heads":
				ac.BundleHeads, err = readBoundedStringSlice(dec, cm, maxCommitmentHeadsPerChain, "bundle_heads")
			case "device_heads":
				ac.DeviceHeads, err = readBoundedStringSlice(dec, cm, maxCommitmentHeadsPerChain, "device_heads")
			case "slot_heads":
				ac.SlotHeads, err = readBoundedStringSlice(dec, cm, maxCommitmentHeadsPerChain, "slot_heads")
			default:
				return nil, fmt.Errorf("unexpected JSON key %q in chains.accounts[%q]", fk, id)
			}
			if err != nil {
				return nil, err
			}
		}
		if err := expectDelim(dec, '}'); err != nil {
			return nil, err
		}
		out[id] = ac
	}
	if err := expectDelim(dec, '}'); err != nil {
		return nil, err
	}
	return out, nil
}

func decodeCommittedGroups(dec *json.Decoder, limits Limits, cm *commitMemBudget) (map[string]sealedexport.CommittedGroupChains, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("expected JSON object for chains.groups")
	}
	maxGroups := max(limits.MaxCalendars, limits.MaxMembers)
	out := map[string]sealedexport.CommittedGroupChains{}
	seen := map[string]bool{}
	for dec.More() {
		if len(out) >= maxGroups {
			return nil, fmt.Errorf("%w: commitment groups exceeds limit of %d", ErrLimitExceeded, maxGroups)
		}
		id, err := readObjectKey(dec, seen)
		if err != nil {
			return nil, err
		}
		if err := cm.reserve(int64(len(id)) + 96); err != nil {
			return nil, err
		}
		if err := expectDelim(dec, '{'); err != nil {
			return nil, err
		}
		var gc sealedexport.CommittedGroupChains
		fseen := map[string]bool{}
		for dec.More() {
			fk, err := readObjectKey(dec, fseen)
			if err != nil {
				return nil, err
			}
			switch fk {
			case "roster_heads":
				gc.RosterHeads, err = readBoundedStringSlice(dec, cm, maxCommitmentHeadsPerChain, "roster_heads")
			case "key_heads":
				gc.KeyHeads, err = readBoundedStringSlice(dec, cm, maxCommitmentHeadsPerChain, "key_heads")
			default:
				return nil, fmt.Errorf("unexpected JSON key %q in chains.groups[%q]", fk, id)
			}
			if err != nil {
				return nil, err
			}
		}
		if err := expectDelim(dec, '}'); err != nil {
			return nil, err
		}
		out[id] = gc
	}
	if err := expectDelim(dec, '}'); err != nil {
		return nil, err
	}
	return out, nil
}

// stageVerifiedCommittedFile copies file from root into bounded trusted staging (an in-memory
// buffer for small files <= stageInMemThreshold, or a private 0600 temp file streamed via a fixed
// 32 KiB buffer for larger files), verifies exact byte count and SHA-256 against the signed
// commitment, and returns a reader over the verified copy only after authentication succeeds.
func stageVerifiedCommittedFile(root *os.Root, committed map[string]sealedexport.CommittedFile, verified map[string]bool, b *budget, file string) (io.ReadSeeker, func(), error) {
	cf, ok := committed[file]
	if !ok {
		return nil, nil, fmt.Errorf("openexport: %q is not listed in the signed commitment", file)
	}
	if cf.Size > b.limits.MaxFileBytes {
		return nil, nil, fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrLimitExceeded, file, cf.Size, b.limits.MaxFileBytes)
	}
	f, fi, err := openRegular(root, file, b.limits.MaxFileBytes)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	if fi.Size() != cf.Size {
		return nil, nil, fmt.Errorf("openexport: %s size %d does not match committed size %d", file, fi.Size(), cf.Size)
	}
	br := newBudgetReader(f, file, b.limits.MaxFileBytes, b)
	copyBuf := make([]byte, 32<<10)
	if cf.Size <= stageInMemThreshold {
		buf := bytes.NewBuffer(make([]byte, 0, cf.Size))
		if _, err := io.CopyBuffer(buf, br, copyBuf); err != nil {
			return nil, nil, err
		}
		if br.fileRead != cf.Size {
			return nil, nil, fmt.Errorf("openexport: %s read %d bytes, committed %d", file, br.fileRead, cf.Size)
		}
		if got := br.sumHex(); got != cf.SHA256 {
			return nil, nil, fmt.Errorf("openexport: %s digest mismatch against signed commitment", file)
		}
		verified[file] = true
		return bytes.NewReader(buf.Bytes()), func() {}, nil
	}

	tmp, err := os.CreateTemp("", "kyopen-stage-*")
	if err != nil {
		return nil, nil, fmt.Errorf("openexport: stage %s: %w", file, err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := io.CopyBuffer(tmp, br, copyBuf); err != nil {
		cleanup()
		return nil, nil, err
	}
	if br.fileRead != cf.Size {
		cleanup()
		return nil, nil, fmt.Errorf("openexport: %s read %d bytes, committed %d", file, br.fileRead, cf.Size)
	}
	if got := br.sumHex(); got != cf.SHA256 {
		cleanup()
		return nil, nil, fmt.Errorf("openexport: %s digest mismatch against signed commitment", file)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("openexport: rewind staged %s: %w", file, err)
	}
	verified[file] = true
	return tmp, cleanup, nil
}

func verifyCommittedFileHash(root *os.Root, committed map[string]sealedexport.CommittedFile, verified map[string]bool, b *budget, file string) error {
	cf, ok := committed[file]
	if !ok {
		return fmt.Errorf("openexport: %q is not listed in the signed commitment", file)
	}
	if cf.Size > b.limits.MaxFileBytes {
		return fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrLimitExceeded, file, cf.Size, b.limits.MaxFileBytes)
	}
	f, fi, err := openRegular(root, file, b.limits.MaxFileBytes)
	if err != nil {
		return err
	}
	defer f.Close()
	if fi.Size() != cf.Size {
		return fmt.Errorf("openexport: %s size %d does not match committed size %d", file, fi.Size(), cf.Size)
	}
	br := newBudgetReader(f, file, b.limits.MaxFileBytes, b)
	if _, err := io.Copy(io.Discard, br); err != nil {
		return err
	}
	if br.fileRead != cf.Size {
		return fmt.Errorf("openexport: %s read %d bytes, committed %d", file, br.fileRead, cf.Size)
	}
	if got := br.sumHex(); got != cf.SHA256 {
		return fmt.Errorf("openexport: %s digest mismatch against signed commitment", file)
	}
	verified[file] = true
	return nil
}

// decodeRecords decodes every record strictly; a malformed record is always refused, never dropped.
func decodeRecords(label string, raw [][]byte) ([]ck.Record, error) {
	out := make([]ck.Record, 0, len(raw))
	for i, b := range raw {
		r, err := ck.DecodeRecord(b)
		if err != nil {
			return nil, fmt.Errorf("openexport: malformed %s record %d: %w", label, i, err)
		}
		out = append(out, r)
	}
	return out, nil
}

func checkHeads(label string, got [][32]byte, want []string) error {
	actual := sealedexport.FormatHeads(got)
	if !slices.Equal(actual, want) {
		return fmt.Errorf("openexport: %s chain heads do not match signed commitment", label)
	}
	return nil
}

// CalendarHandler receives each opened calendar as soon as its archive file and object chunks have
// passed commitment, chain, and digest verification. OpenStream drops cal.ICS immediately after the
// handler returns so live memory stays bounded to the active calendar instead of the whole archive.
type CalendarHandler func(userID string, cal Calendar) error

// Open verifies and opens the sealed archive in dir with a recovery code's secret
// (ck.ParseRecoveryCode) and Options (requiring an authorized ExportKey). It returns the verified
// archive metadata (org ID, export time, signing key ID) plus one Result per member the code opens,
// and ErrNoMember when the archive is valid but the code opens no member.
func Open(dir string, secret []byte, opts Options) (*Archive, error) {
	return openArchive(dir, secret, opts, nil)
}

// OpenStream verifies and opens the sealed archive in dir like Open, streaming each verified
// calendar to onCalendar and releasing its ICS buffer immediately afterward. When onCalendar is
// non-nil, the returned Archive carries calendar metadata, item counts, and Problems with ICS nil.
func OpenStream(dir string, secret []byte, opts Options, onCalendar CalendarHandler) (*Archive, error) {
	return openArchive(dir, secret, opts, onCalendar)
}

// OpenStreamRoot is OpenStream over an already-pinned archive root handle so callers that have
// validated filesystem identity on the root never reopen the archive by pathname.
func OpenStreamRoot(root *os.Root, secret []byte, opts Options, onCalendar CalendarHandler) (*Archive, error) {
	if root == nil {
		return nil, errors.New("openexport: nil archive root")
	}
	return openArchiveRoot(root, secret, opts, onCalendar)
}

func openArchive(dir string, secret []byte, opts Options, onCalendar CalendarHandler) (*Archive, error) {
	if opts.ExportKey == nil {
		return nil, errors.New("openexport: an authorized export public key is required")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return openArchiveRoot(root, secret, opts, onCalendar)
}

func openArchiveRoot(root *os.Root, secret []byte, opts Options, onCalendar CalendarHandler) (*Archive, error) {
	if opts.ExportKey == nil {
		return nil, errors.New("openexport: an authorized export public key is required")
	}
	b := &budget{limits: opts.Limits.withDefaults()}

	commit, commitSize, commitLease, sigMem, chainsMem, err := readCommitment(root, b)
	if err != nil {
		return nil, err
	}
	defer commitLease.releaseAll()
	if err := sealedexport.VerifyCommitment(commit, opts.ExportKey); err != nil {
		return nil, fmt.Errorf("openexport: %w", err)
	}
	commit.Signature = nil
	commitLease.release(sigMem)
	if opts.ExpectedOrgID != "" && commit.OrgID != opts.ExpectedOrgID {
		return nil, fmt.Errorf("openexport: archive is for org %q, expected %q", commit.OrgID, opts.ExpectedOrgID)
	}
	if !opts.NotBefore.IsZero() && commit.ExportedAt.Before(opts.NotBefore) {
		return nil, fmt.Errorf("openexport: archive exported at %s is older than allowed %s", commit.ExportedAt.UTC().Format(time.RFC3339), opts.NotBefore.UTC().Format(time.RFC3339))
	}
	if !opts.NotAfter.IsZero() && commit.ExportedAt.After(opts.NotAfter) {
		return nil, fmt.Errorf("openexport: archive exported at %s is newer than allowed %s", commit.ExportedAt.UTC().Format(time.RFC3339), opts.NotAfter.UTC().Format(time.RFC3339))
	}

	// Pre-check committed inventory counts and declared sizes against resource budgets before
	// touching any other files.
	if len(commit.Files)+1 > b.limits.MaxArchiveFiles {
		return nil, fmt.Errorf("%w: archive has %d files (limit %d)", ErrLimitExceeded, len(commit.Files)+1, b.limits.MaxArchiveFiles)
	}
	if len(commit.Members) > b.limits.MaxMembers {
		return nil, fmt.Errorf("%w: archive has %d members (limit %d)", ErrLimitExceeded, len(commit.Members), b.limits.MaxMembers)
	}
	if len(commit.Calendars) > b.limits.MaxCalendars {
		return nil, fmt.Errorf("%w: archive has %d calendars (limit %d)", ErrLimitExceeded, len(commit.Calendars), b.limits.MaxCalendars)
	}
	committedFiles := make(map[string]sealedexport.CommittedFile, len(commit.Files))
	declaredTotal := commitSize
	for _, cf := range commit.Files {
		if cf.Size > b.limits.MaxFileBytes {
			return nil, fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrLimitExceeded, cf.Path, cf.Size, b.limits.MaxFileBytes)
		}
		if declaredTotal+cf.Size > b.limits.MaxTotalBytes {
			return nil, fmt.Errorf("%w: archive declared size exceeds %d bytes", ErrLimitExceeded, b.limits.MaxTotalBytes)
		}
		declaredTotal += cf.Size
		committedFiles[cf.Path] = cf
	}
	commitCalByID := make(map[string]sealedexport.CommittedCalendar, len(commit.Calendars))
	declaredChunks := 0
	for _, cc := range commit.Calendars {
		if len(cc.ObjectFiles) > b.limits.MaxChunksPerCalendar {
			return nil, fmt.Errorf("%w: calendar %s has %d object chunks (limit %d)", ErrLimitExceeded, cc.ID, len(cc.ObjectFiles), b.limits.MaxChunksPerCalendar)
		}
		declaredChunks += len(cc.ObjectFiles)
		if declaredChunks > b.limits.MaxTotalChunks {
			return nil, fmt.Errorf("%w: archive has %d object chunks (limit %d)", ErrLimitExceeded, declaredChunks, b.limits.MaxTotalChunks)
		}
		commitCalByID[cc.ID] = cc
	}

	// Walk the archive directory to ensure there are no uncommitted files, no symlinks or special
	// files, and no missing committed files.
	if err := verifyArchiveInventory(root, committedFiles, b.limits); err != nil {
		return nil, err
	}

	verifiedFiles := make(map[string]bool, len(committedFiles))

	sealedCalOrder, err := readAndVerifyManifest(root, committedFiles, verifiedFiles, b, commit)
	if err != nil {
		return nil, err
	}

	a, err := loadArchiveStream(root, committedFiles, verifiedFiles, b, commit.OrgID, commit.Chains)
	if err != nil {
		return nil, err
	}
	defer a.releaseAll()
	commit.Chains = sealedexport.CommittedOrgChains{}
	commitLease.release(chainsMem)

	// Stream, validate, and immediately reduce every committed member file so transient slots,
	// previous keys, and group wraps are never retained across members and all retained matched
	// member state is charged to MaxMemoryBytes.
	var active []activeMember
	defer func() {
		for i := range active {
			active[i].lease.releaseAll()
		}
	}()
	for _, id := range commit.Members {
		am, ok, err := a.streamAndReduceMember(root, committedFiles, verifiedFiles, b, commitCalByID, id, secret)
		if err != nil {
			return nil, err
		}
		if ok {
			active = append(active, am)
		}
	}
	// Slot and group key chains are only needed while reducing member files.
	a.releaseMemberPhase()

	// Verify every sealed calendar's file, ID, timestamp, chains, and chunk inventory once across
	// all matched members so shared files, chunks, and objects are never double-counted against
	// archive-wide budgets.
	if len(active) == 0 {
		for _, cc := range commit.Calendars {
			if err := a.verifyCalendarOnly(root, committedFiles, verifiedFiles, b, commit.ExportedAt, cc); err != nil {
				return nil, err
			}
		}
		if err := verifyRemainingFiles(root, commit.Files, committedFiles, verifiedFiles, b); err != nil {
			return nil, err
		}
		return nil, ErrNoMember
	}

	results := make([]Result, len(active))
	b.memberDecoded = make([]int64, len(active))
	b.diag, b.unopenedOmitted = make([]int, len(active)), make([]int, len(active))
	for i := range active {
		results[i] = Result{UserID: active[i].userID}
	}

	// Verify non-sealed committed files (e.g. legacy plaintext calendars in a mixed org) before
	// streaming any opened calendars out to onCalendar.
	sealedCalPaths := make(map[string]bool, len(commit.Calendars)*2)
	for _, cc := range commit.Calendars {
		sealedCalPaths[cc.File] = true
		for _, pf := range cc.ObjectFiles {
			sealedCalPaths[pf] = true
		}
	}
	for _, f := range commit.Files {
		if verifiedFiles[f.Path] || sealedCalPaths[f.Path] {
			continue
		}
		if err := verifyCommittedFileHash(root, committedFiles, verifiedFiles, b, f.Path); err != nil {
			return nil, err
		}
	}

	for _, calID := range sealedCalOrder {
		cc := commitCalByID[calID]
		if err := a.openCalendarForMembers(root, committedFiles, verifiedFiles, b, commit.ExportedAt, active, results, cc, onCalendar); err != nil {
			return nil, err
		}
	}

	if err := verifyRemainingFiles(root, commit.Files, committedFiles, verifiedFiles, b); err != nil {
		return nil, err
	}
	for i, n := range b.unopenedOmitted {
		if n == 0 {
			continue
		}
		msg := fmt.Sprintf("... and %d more calendar(s) not opened", n)
		if err := b.addMemory(int64(len(msg)) + sealedexport.DiagnosticOverheadBytes); err != nil {
			return nil, err
		}
		results[i].Unopened = append(results[i].Unopened, msg)
	}

	return &Archive{
		OrgID:       commit.OrgID,
		ExportedAt:  commit.ExportedAt.UTC(),
		SignerKeyID: commit.KeyID,
		Members:     results,
	}, nil
}

// walkRootBounded enumerates root incrementally using bounded ReadDir batches (never reading or
// sorting an entire wide directory into memory), enforcing maxFiles and maxDirs as entries arrive.
func walkRootBounded(root *os.Root, maxFiles, maxDirs int, fn func(rel string, d fs.DirEntry) error) error {
	queue := []string{"."}
	filesSeen := 0
	dirsSeen := 0
	for len(queue) > 0 {
		dirRel := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		f, err := root.Open(dirRel)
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
					if maxDirs > 0 && dirsSeen > maxDirs {
						_ = f.Close()
						return fmt.Errorf("%w: archive contains too many directories", ErrLimitExceeded)
					}
					if err := fn(rel, d); err != nil {
						_ = f.Close()
						return err
					}
					queue = append(queue, rel)
					continue
				}
				filesSeen++
				if maxFiles > 0 && filesSeen > maxFiles {
					_ = f.Close()
					return fmt.Errorf("%w: archive contains more than %d files", ErrLimitExceeded, maxFiles)
				}
				if err := fn(rel, d); err != nil {
					_ = f.Close()
					return err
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
	return nil
}

func verifyArchiveInventory(root *os.Root, committed map[string]sealedexport.CommittedFile, limits Limits) error {
	found := make(map[string]bool, len(committed))
	maxDirs := max(defaultMaxArchiveDirs, limits.MaxArchiveFiles)
	if err := walkRootBounded(root, limits.MaxArchiveFiles, maxDirs, func(rel string, d fs.DirEntry) error {
		typ := d.Type()
		if typ.IsDir() {
			return nil
		}
		if !typ.IsRegular() {
			return fmt.Errorf("openexport: archive contains non-regular entry %q", rel)
		}
		if rel == sealedexport.CommitmentFile {
			return nil
		}
		if _, ok := committed[rel]; !ok {
			return fmt.Errorf("openexport: uncommitted file %q present in archive", rel)
		}
		found[rel] = true
		return nil
	}); err != nil {
		return err
	}
	for rel := range committed {
		if !found[rel] {
			return fmt.Errorf("openexport: committed file %q is missing from archive", rel)
		}
	}
	return nil
}

func verifyRemainingFiles(root *os.Root, files []sealedexport.CommittedFile, committed map[string]sealedexport.CommittedFile, verified map[string]bool, b *budget) error {
	for _, f := range files {
		if verified[f.Path] {
			continue
		}
		if err := verifyCommittedFileHash(root, committed, verified, b, f.Path); err != nil {
			return err
		}
	}
	return nil
}

func verifyManifest(man *manifest, commit *sealedexport.Commitment, committedFiles map[string]sealedexport.CommittedFile, limits Limits) error {
	if man.Format != sealedexport.Format {
		return fmt.Errorf("openexport: unknown archive format %q", man.Format)
	}
	if man.OrgID != commit.OrgID {
		return fmt.Errorf("openexport: manifest org_id %q does not match commitment %q", man.OrgID, commit.OrgID)
	}
	if man.ExportedAt.IsZero() || !man.ExportedAt.Equal(commit.ExportedAt) {
		return fmt.Errorf("openexport: manifest exported_at %s does not match commitment %s", man.ExportedAt.UTC().Format(time.RFC3339Nano), commit.ExportedAt.UTC().Format(time.RFC3339Nano))
	}
	if len(man.Members) > limits.MaxMembers {
		return fmt.Errorf("%w: manifest lists %d members (limit %d)", ErrLimitExceeded, len(man.Members), limits.MaxMembers)
	}
	if len(man.Calendars) > limits.MaxCalendars {
		return fmt.Errorf("%w: manifest lists %d calendars (limit %d)", ErrLimitExceeded, len(man.Calendars), limits.MaxCalendars)
	}
	// Exact member set match with no duplicates.
	seenMembers := make(map[string]bool, len(man.Members))
	for _, id := range man.Members {
		if id == "" || seenMembers[id] {
			return fmt.Errorf("openexport: duplicate or empty member %q in manifest", id)
		}
		seenMembers[id] = true
	}
	if len(seenMembers) != len(commit.Members) {
		return fmt.Errorf("openexport: manifest member list does not match signed commitment")
	}
	for _, id := range commit.Members {
		if !seenMembers[id] {
			return fmt.Errorf("openexport: committed member %q missing from manifest", id)
		}
	}

	// Exact calendar inventory check: no duplicate IDs or file paths, 1-to-1 match on sealed calendars.
	commitCals := make(map[string]sealedexport.CommittedCalendar, len(commit.Calendars))
	for _, cc := range commit.Calendars {
		commitCals[cc.ID] = cc
	}
	seenCalIDs := make(map[string]bool, len(man.Calendars))
	seenFiles := make(map[string]bool, len(man.Calendars))
	sealedCount := 0
	for _, c := range man.Calendars {
		if c.ID == "" {
			return errors.New("openexport: calendar entry missing ID in manifest")
		}
		if seenCalIDs[c.ID] {
			return fmt.Errorf("openexport: duplicate calendar ID %q in manifest", c.ID)
		}
		seenCalIDs[c.ID] = true
		if c.File == "" {
			return fmt.Errorf("openexport: calendar %q missing file in manifest", c.ID)
		}
		if _, ok := committedFiles[c.File]; !ok {
			return fmt.Errorf("openexport: manifest calendar %q file %q is not committed", c.ID, c.File)
		}
		if seenFiles[strings.ToLower(c.File)] {
			return fmt.Errorf("openexport: duplicate calendar file %q in manifest", c.File)
		}
		seenFiles[strings.ToLower(c.File)] = true
		if !c.Sealed {
			return fmt.Errorf("openexport: sealed archive manifest calendar %q is not marked sealed", c.ID)
		}
		if c.PlaintextFile != "" {
			return fmt.Errorf("openexport: sealed archive manifest calendar %q must not include plaintext file %q", c.ID, c.PlaintextFile)
		}
		if len(c.Unmerged) > 0 {
			return fmt.Errorf("openexport: sealed archive manifest calendar %q must not include unmerged plaintext files", c.ID)
		}
		cc, ok := commitCals[c.ID]
		if !ok {
			return fmt.Errorf("openexport: sealed calendar %q in manifest is not committed", c.ID)
		}
		if cc.File != c.File {
			return fmt.Errorf("openexport: manifest file %q for calendar %q does not match committed file %q", c.File, c.ID, cc.File)
		}
		sealedCount++
	}
	if sealedCount != len(commit.Calendars) {
		return fmt.Errorf("openexport: manifest lists %d sealed calendars, commitment has %d", sealedCount, len(commit.Calendars))
	}
	return nil
}

type archive struct {
	org          string
	dir          ck.Directory
	slots        map[string]*ck.SlotChain
	root         *ck.OrgRoot
	rosters      map[string]*ck.AuthChain
	grpKeys      map[string]*ck.KeyChain
	dirLease     memLease
	slotsLease   memLease
	grpKeysLease memLease
}

func (a *archive) releaseMemberPhase() {
	a.slots = nil
	a.slotsLease.releaseAll()
	a.grpKeys = nil
	a.grpKeysLease.releaseAll()
}

func (a *archive) releaseAll() {
	a.releaseMemberPhase()
	a.dir = nil
	a.root = nil
	a.rosters = nil
	a.dirLease.releaseAll()
}

func (a *archive) verifyCalendarOnly(root *os.Root, committedFiles map[string]sealedexport.CommittedFile, verifiedFiles map[string]bool, b *budget, exportedAt time.Time, cc sealedexport.CommittedCalendar) error {
	lc, err := a.loadAndVerifyCalendarStream(root, committedFiles, verifiedFiles, b, exportedAt, cc)
	if err != nil {
		return err
	}
	defer lc.releaseAll()
	return checkUnopenedCalendar(root, committedFiles, verifiedFiles, b, lc, cc)
}

// objectCheck applies the rules every committed object of one calendar meets, whether or not the
// recovery code opens the calendar: a name and a UID, neither repeated, and the per-calendar and
// archive-wide object limits. Its duplicate-detection memory stays charged until release.
type objectCheck struct {
	b           *budget
	calID       string
	count       int
	names, uids map[string]bool
	identMem    int64
}

func newObjectCheck(b *budget, calID string) *objectCheck {
	return &objectCheck{b: b, calID: calID, names: map[string]bool{}, uids: map[string]bool{}}
}

// check reports oversized for an object whose name or UID is over the identifier limit: it is
// counted but not tracked, and an opened calendar reports it as a problem.
func (c *objectCheck) check(o *sealedexport.Object) (oversized bool, err error) {
	b := c.b
	c.count++
	if c.count > b.limits.MaxObjectsPerCalendar {
		return false, fmt.Errorf("%w: calendar %s exceeds %d objects", ErrLimitExceeded, c.calID, b.limits.MaxObjectsPerCalendar)
	}
	b.totalObjects++
	if b.totalObjects > b.limits.MaxTotalObjects {
		return false, fmt.Errorf("%w: archive exceeds %d total objects", ErrLimitExceeded, b.limits.MaxTotalObjects)
	}
	if o.Name == "" || o.UID == "" {
		return false, fmt.Errorf("openexport: object in calendar %s is missing name or UID", c.calID)
	}
	if len(o.Name) > maxObjectNameBytes || len(o.UID) > maxObjectUIDBytes {
		return true, nil
	}
	if c.names[o.Name] {
		return false, fmt.Errorf("openexport: duplicate object name %q in calendar %s", o.Name, c.calID)
	}
	if c.uids[o.UID] {
		return false, fmt.Errorf("openexport: duplicate object UID %q in calendar %s", o.UID, c.calID)
	}
	idMem := int64(len(o.Name)) + int64(len(o.UID)) + 192
	if err := b.addMemory(idMem); err != nil {
		return false, err
	}
	c.identMem += idMem
	c.names[o.Name] = true
	c.uids[o.UID] = true
	return false, nil
}

func (c *objectCheck) release() {
	c.names, c.uids = nil, nil
	if c.identMem > 0 {
		c.b.releaseMemory(c.identMem)
		c.identMem = 0
	}
}

// streamCalendarChunks checks a calendar's committed chunk paths (inside CalendarsDir, none
// repeated), charges MaxTotalChunks, and streams each chunk's objects to fn.
func streamCalendarChunks(root *os.Root, committed map[string]sealedexport.CommittedFile, verified map[string]bool, b *budget, files []string, fn func(*sealedexport.Object) error) error {
	seenParts := map[string]bool{}
	for _, pf := range files {
		clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(pf)))
		if !filepath.IsLocal(pf) || strings.Contains(pf, "\\") || !strings.HasPrefix(clean, sealedexport.CalendarsDir+"/") {
			return fmt.Errorf("openexport: object chunk %q is outside %s", pf, sealedexport.CalendarsDir)
		}
		if seenParts[clean] {
			return fmt.Errorf("openexport: duplicate object chunk %q", pf)
		}
		seenParts[clean] = true
		b.totalChunks++
		if b.totalChunks > b.limits.MaxTotalChunks {
			return fmt.Errorf("%w: archive exceeds %d total object chunks", ErrLimitExceeded, b.limits.MaxTotalChunks)
		}
		if err := streamObjectChunk(root, committed, verified, b, pf, fn); err != nil {
			return err
		}
	}
	return nil
}

// checkUnopenedCalendar runs the objects of a calendar that no matched member opens through the
// same structure checks, object rules and limits as an opened calendar's, and releases lc.
func checkUnopenedCalendar(root *os.Root, committed map[string]sealedexport.CommittedFile, verified map[string]bool, b *budget, lc *loadedCalendar, cc sealedexport.CommittedCalendar) error {
	chk := newObjectCheck(b, cc.ID)
	defer chk.release()
	fn := func(o *sealedexport.Object) error {
		_, err := chk.check(o)
		return err
	}
	if lc.hasInlineObjects {
		if err := streamCalendarInlineObjects(lc.staged, cc.File, b, fn); err != nil {
			return err
		}
	}
	objectFiles := append([]string(nil), lc.cal.ObjectFiles...)
	lc.releaseAll()
	return streamCalendarChunks(root, committed, verified, b, objectFiles, fn)
}

type activeMember struct {
	userID        string
	calendarWraps map[string][]sealedexport.Wrap
	calWrapMem    map[string]int64
	viaGroupWraps map[string][]sealedexport.Wrap
	viaWrapMem    map[string]int64
	keys          map[uint64]*ck.KeyPair
	groups        map[string]map[uint64]*ck.KeyPair
	lease         memLease
}

func (m *activeMember) releaseCalendarWraps(calID string) {
	delete(m.calendarWraps, calID)
	if mem := m.calWrapMem[calID]; mem > 0 {
		m.lease.release(mem)
		delete(m.calWrapMem, calID)
	}
	delete(m.viaGroupWraps, calID)
	if mem := m.viaWrapMem[calID]; mem > 0 {
		m.lease.release(mem)
		delete(m.viaWrapMem, calID)
	}
}

// openCalendarForMembers reads and verifies cal and its chunks exactly once, opening it for every
// matched member that holds a key version for cal.
func (a *archive) openCalendarForMembers(root *os.Root, committedFiles map[string]sealedexport.CommittedFile, verifiedFiles map[string]bool, b *budget, exportedAt time.Time, active []activeMember, results []Result, cc sealedexport.CommittedCalendar, onCalendar CalendarHandler) error {
	lc, err := a.loadAndVerifyCalendarStream(root, committedFiles, verifiedFiles, b, exportedAt, cc)
	if err != nil {
		return err
	}
	defer lc.releaseAll()
	cal := &lc.cal
	kc := lc.kc
	if len(kc.Heads) == 0 {
		holds := make([]bool, len(active))
		for i := range active {
			holds[i] = len(active[i].calendarWraps[cc.ID]) > 0 || len(active[i].viaGroupWraps[cc.ID]) > 0
			active[i].releaseCalendarWraps(cc.ID)
		}
		if err := checkUnopenedCalendar(root, committedFiles, verifiedFiles, b, lc, cc); err != nil {
			return err
		}
		for i := range results {
			msg := fmt.Sprintf("%s: its key chain does not verify", cc.ID)
			add := b.addUnopened
			if holds[i] {
				add = b.addNotRecovered
			}
			if err := add(results, i, msg); err != nil {
				return err
			}
		}
		return nil
	}

	type memberCalState struct {
		idx                int
		keys               map[uint64]*ck.CalendarKey
		out                Calendar
		bodies, older      []*store.CalendarObject
		bodiesBytes        int64 // both lists
		handBytes          int64 // HandImports' memory, released once the calendar is handed over
		suppressedProblems int
		objProblems        []string
	}
	var openers []*memberCalState
	defer func() {
		for _, st := range openers {
			if st.bodiesBytes > 0 {
				st.bodies, st.older = nil, nil
				b.releaseMemory(st.bodiesBytes)
				st.bodiesBytes = 0
			}
			if st.handBytes > 0 && onCalendar != nil {
				st.out.HandImports = nil
				b.releaseMemory(st.handBytes)
				st.handBytes = 0
			}
		}
	}()
	// Every problem is one object or the metadata missing from the calendar: it is counted in
	// Missing whether or not its text fits under the diagnostic cap.
	recordProblem := func(st *memberCalState, target *[]string, msg string) error {
		st.out.Missing++
		msg = truncateProblem(msg)
		ok, err := b.retainDiag(st.idx, msg)
		if err != nil {
			return err
		}
		if !ok {
			st.suppressedProblems++
			return nil
		}
		*target = append(*target, msg)
		return nil
	}
	for i := range active {
		keys := map[uint64]*ck.CalendarKey{}
		for _, w := range active[i].calendarWraps[cal.ID] {
			rec, err := ck.DecodeRecord(w.Record)
			if err != nil {
				return fmt.Errorf("openexport: malformed calendar wrap record for %s: %w", cal.ID, err)
			}
			if k, _, err := ck.OpenCalendarKeyDirectV2(a.org, cal.ID, kc, a.dir, active[i].keys, rec, w.Sealed); err == nil {
				if keys[w.Version] == nil {
					if err := lc.lease.add(keyPairMemBytes); err != nil {
						return err
					}
				}
				keys[w.Version] = k
			}
		}
		for _, w := range active[i].viaGroupWraps[cal.ID] {
			rec, err := ck.DecodeRecord(w.Record)
			if err != nil {
				return fmt.Errorf("openexport: malformed calendar-group wrap record for %s: %w", cal.ID, err)
			}
			if k, _, err := ck.OpenCalendarKeyViaGroupV2(a.org, cal.ID, kc, active[i].groups[w.Holder], a.dir, rec, w.Sealed); err == nil && keys[w.Version] == nil {
				if err := lc.lease.add(keyPairMemBytes); err != nil {
					return err
				}
				keys[w.Version] = k
			}
		}
		active[i].releaseCalendarWraps(cal.ID)
		if len(keys) == 0 {
			if err := b.addUnopened(results, i, fmt.Sprintf("%s: this member holds no key that opens it", cc.ID)); err != nil {
				return err
			}
			continue
		}
		// The result keeps the calendar's ID for the rest of the run.
		if err := b.addMemory(int64(len(cal.ID)) + sealedexport.CalendarResultBytes); err != nil {
			return err
		}
		st := &memberCalState{idx: i, keys: keys, out: Calendar{ID: cal.ID}}
		if len(cal.SealedMetadata) > 0 {
			v, ok := ck.CalendarMetaVersion(cal.SealedMetadata)
			if !ok {
				if err := recordProblem(st, &st.out.Problems, "name and description: do not open"); err != nil {
					return err
				}
			} else if keys[v] == nil {
				if err := recordProblem(st, &st.out.Problems, fmt.Sprintf("name and description: %v", noKeyError(v))); err != nil {
					return err
				}
			} else if name, description, err := keys[v].OpenCalendarMeta(a.org, cal.SealedMetadata); err != nil {
				if err := recordProblem(st, &st.out.Problems, "name and description: do not open"); err != nil {
					return err
				}
			} else {
				if isSupersededKeyVersion(kc, v) {
					st.out.Older = &Older{Name: name, Description: description}
				} else {
					st.out.Name, st.out.Description = name, description
				}
				metaBytes := int64(len(name) + len(description))
				if err := b.addDecoded(st.idx, metaBytes); err != nil {
					return err
				}
				if err := b.addMemory(metaBytes); err != nil {
					return err
				}
			}
		} else if cal.Name != "" || cal.Description != "" {
			st.out.Name, st.out.Description = cal.Name, cal.Description
			metaBytes := int64(len(st.out.Name) + len(st.out.Description))
			if err := b.addDecoded(st.idx, metaBytes); err != nil {
				return err
			}
			if err := b.addMemory(metaBytes); err != nil {
				return err
			}
		}
		openers = append(openers, st)
	}
	lc.releaseMetaRaw()
	if len(openers) == 0 {
		return checkUnopenedCalendar(root, committedFiles, verifiedFiles, b, lc, cc)
	}

	// By ID alone: each worker run makes a key with a random ID and wraps it once, for one key version.
	// The server stores one row an ID (its primary key) and never wraps a key again.
	workers := map[string][]byte{}
	for _, w := range cal.Workers {
		workers[w.ID] = w.Wrapped
	}
	cal.Workers = nil
	chk := newObjectCheck(b, cal.ID)
	defer chk.release()
	processOne := func(o *sealedexport.Object) error {
		oversized, err := chk.check(o)
		if err != nil {
			return err
		}
		if oversized {
			nameLabel := o.Name
			if len(nameLabel) > 64 {
				nameLabel = nameLabel[:64] + "..."
			}
			for _, st := range openers {
				if rerr := recordProblem(st, &st.objProblems, fmt.Sprintf("%s: object name or UID exceeds %d bytes and was skipped", nameLabel, maxObjectNameBytes)); rerr != nil {
					return rerr
				}
			}
			return nil
		}
		for _, st := range openers {
			body, older, err := a.openObject(cal.ID, kc, st.keys, workers, o)
			if lp := (*longParamObject)(nil); errors.As(err, &lp) {
				if older {
					lp.note += "; sealed under an earlier version of the calendar's key"
				}
				// Kept within the same output and memory limits as an opened object.
				n := int64(len(lp.ical) + len(lp.note) + len(o.Name) + 64)
				if err := b.addDecoded(st.idx, n); err != nil {
					return err
				}
				if err := b.addMemory(n); err != nil {
					return err
				}
				st.handBytes += n
				st.out.HandImports = append(st.out.HandImports, HandImport{Name: o.Name, ICal: lp.ical, Note: lp.note})
				if rerr := recordProblem(st, &st.objProblems, fmt.Sprintf("%s: %v; kept to import by hand", o.Name, err)); rerr != nil {
					return rerr
				}
				continue
			}
			if err != nil {
				if rerr := recordProblem(st, &st.objProblems, fmt.Sprintf("%s: %v", o.Name, err)); rerr != nil {
					return rerr
				}
				continue
			}
			bodyMem := int64(len(body)) + int64(len(o.Name)) + 64
			if err := b.addMemory(bodyMem); err != nil {
				return err
			}
			st.bodiesBytes += bodyMem
			obj := &store.CalendarObject{Name: o.Name, Data: body}
			if older {
				st.older = append(st.older, obj)
			} else {
				st.bodies = append(st.bodies, obj)
			}
		}
		return nil
	}
	if lc.hasInlineObjects {
		if err := streamCalendarInlineObjects(lc.staged, cc.File, b, processOne); err != nil {
			return err
		}
	}
	lc.closeStaged()

	if err := streamCalendarChunks(root, committedFiles, verifiedFiles, b, cal.ObjectFiles, processOne); err != nil {
		return err
	}
	// Release per-calendar duplicate-detection maps, chains, workers, and calendar keys before
	// merging decrypted bodies so merge working-set accounting has maximum headroom.
	chk.release()
	workers = nil
	kc = nil
	for _, st := range openers {
		st.keys = nil
	}
	lc.releaseAll()

	// merge writes one list of st's objects as one ICS, charging what it holds. ok is false when the
	// calendar's time zones are over the limit, which is reported as not recovered.
	merge := func(st *memberCalState, bodies []*store.CalendarObject, what string) (ics []byte, items int, mem int64, ok bool, err error) {
		sort.Slice(bodies, func(i, j int) bool { return bodies[i].Name < bodies[j].Name })
		outBuf := &boundedICSBuffer{b: b, memberIdx: st.idx}
		items, unmergedNames, err := calexport.MergeICSStream(bodies, outBuf, calexport.MemoryHooks{
			Reserve:      b.addMemory,
			Release:      b.releaseMemory,
			MaxTimezones: b.limits.MaxTimezones,
		})
		if err != nil {
			b.releaseMemory(outBuf.memAccounted)
			outBuf.memAccounted = 0
			outBuf.buf.Reset()
			// Any member with edit access can add time zone variants, so the limit fails this
			// calendar alone: the member's other calendars are still recovered.
			if tz := (*calexport.TooManyTimezonesError)(nil); errors.As(err, &tz) {
				return nil, 0, 0, false, b.addNotRecovered(results, st.idx, fmt.Sprintf("%s%s: %d distinct time zone definitions, over the limit of %d; open the archive again with -max-timezones %d to recover it", cc.ID, what, tz.Needed, tz.Limit, tz.Needed))
			}
			if errors.Is(err, ErrLimitExceeded) {
				return nil, 0, 0, false, err
			}
			if rerr := recordProblem(st, &st.out.Problems, "merge"+what+": "+err.Error()); rerr != nil {
				return nil, 0, 0, false, rerr
			}
		}
		for _, name := range unmergedNames {
			if rerr := recordProblem(st, &st.out.Problems, name+": could not be merged into the calendar file"); rerr != nil {
				b.releaseMemory(outBuf.memAccounted)
				return nil, 0, 0, false, rerr
			}
		}
		return outBuf.buf.Bytes(), items, outBuf.memAccounted, true, nil
	}

	for _, st := range openers {
		sort.Strings(st.objProblems)
		st.out.Problems = append(st.out.Problems, st.objProblems...)
		st.objProblems = nil

		ics, items, icsLen, ok, err := merge(st, st.bodies, "")
		var older []byte
		if err == nil && len(st.older) > 0 {
			// The two are merged independently: one over a limit is reported by itself, and the other
			// is still recovered.
			var n int
			var mem int64
			var merged bool
			if older, n, mem, merged, err = merge(st, st.older, " (content under an earlier key)"); merged {
				icsLen += mem
				if st.out.Older == nil {
					st.out.Older = &Older{}
				}
				st.out.Older.ICS, st.out.Older.Items = older, n
			}
		}
		// Release decrypted body accounting only after both merges have returned and all references
		// to the bodies are dropped.
		st.bodies, st.older = nil, nil
		b.releaseMemory(st.bodiesBytes)
		st.bodiesBytes = 0
		if err != nil {
			b.releaseMemory(icsLen)
			return err
		}
		if !ok && st.out.Older == nil {
			b.releaseMemory(icsLen)
			continue
		}
		st.out.NotMerged = !ok
		if st.suppressedProblems > 0 {
			summary := fmt.Sprintf("... and %d additional problem(s) omitted", st.suppressedProblems)
			sumMem := int64(len(summary)) + sealedexport.DiagnosticOverheadBytes
			if rerr := b.addMemory(sumMem); rerr != nil {
				b.releaseMemory(icsLen)
				return rerr
			}
			st.out.Problems = append(st.out.Problems, summary)
		}
		st.out.ICS, st.out.Items = ics, items
		if onCalendar != nil {
			if err := onCalendar(active[st.idx].userID, st.out); err != nil {
				b.releaseMemory(icsLen)
				return err
			}
			st.out.ICS = nil
			if st.out.Older != nil {
				st.out.Older.ICS = nil
			}
			b.releaseMemory(icsLen)
			st.out.HandImports = nil
			b.releaseMemory(st.handBytes)
			st.handBytes = 0
		}
		results[st.idx].Calendars = append(results[st.idx].Calendars, st.out)
	}
	return nil
}

// streamObjectChunk authenticates a committed object chunk file against the signed commitment via
// bounded staging first, then decodes the verified copy one sealedexport.Object at a time under
// MaxMemoryBytes.
func streamObjectChunk(root *os.Root, committed map[string]sealedexport.CommittedFile, verified map[string]bool, b *budget, file string, fn func(*sealedexport.Object) error) error {
	r, cleanup, err := stageVerifiedCommittedFile(root, committed, verified, b, file)
	if err != nil {
		return err
	}
	defer cleanup()
	tr := newTokenBoundedReader(r, b)
	dec := json.NewDecoder(tr)
	dec.UseNumber()

	if err := expectStreamDelim(dec, tr, '{'); err != nil {
		return fmt.Errorf("openexport: %s: %w", file, err)
	}
	seenObjectsKey := false
	for streamMore(dec, tr) {
		key, err := readStreamKey(dec, tr, nil)
		if err != nil {
			return fmt.Errorf("openexport: %s: %w", file, err)
		}
		if key != "objects" || seenObjectsKey {
			return fmt.Errorf("openexport: %s: unexpected JSON key %q", file, key)
		}
		seenObjectsKey = true
		vt, err := readStreamToken(dec, tr)
		if err != nil {
			return fmt.Errorf("openexport: %s: %w", file, err)
		}
		if delim, ok := vt.(json.Delim); !ok || delim != '[' {
			return fmt.Errorf("openexport: %s: expected objects array", file)
		}
		for streamMore(dec, tr) {
			objLease := memLease{b: b}
			o, err := decodeObjectStream(dec, tr, &objLease)
			if err != nil {
				objLease.releaseAll()
				return fmt.Errorf("openexport: %s: %w", file, err)
			}
			perr := fn(&o)
			objLease.releaseAll()
			if perr != nil {
				return perr
			}
		}
		if err := expectStreamDelim(dec, tr, ']'); err != nil {
			return fmt.Errorf("openexport: %s: %w", file, err)
		}
	}
	if err := expectStreamDelim(dec, tr, '}'); err != nil {
		return fmt.Errorf("openexport: %s: %w", file, err)
	}
	if !seenObjectsKey {
		return fmt.Errorf("openexport: %s: missing objects array", file)
	}
	return verifyStreamEOF(dec, tr, file)
}

var (
	errNoKey     = errors.New("no key version this member holds opens it")
	errInboxPart = errors.New("inbox-key part cannot be opened from a calendar archive (invitations live in scheduling_inbox until folded under a calendar key)")
)

// noKeyError is errNoKey with the calendar key version that is missing.
func noKeyError(ver uint64) error {
	return fmt.Errorf("%w (it is sealed under key version %d)", errNoKey, ver)
}

// isSupersededKeyVersion reports whether ver has been superseded by a newer verified head version
// on kc. Offline export archives carry no client-authenticated arrival/rotation ordering evidence,
// so parts sealed under a superseded calendar key version cannot be distinguished from rolled-back
// ciphertext: they are kept apart (Older) rather than trusted as current holder content.
func isSupersededKeyVersion(kc *ck.KeyChain, ver uint64) bool {
	if kc == nil || len(kc.Heads) == 0 {
		return true
	}
	var maxHeadVer uint64
	headVers := make(map[uint64]bool, len(kc.Heads))
	for _, h := range kc.Heads {
		v := kc.Accepted[h].FieldInt("version")
		headVers[v] = true
		if v > maxHeadVer {
			maxHeadVer = v
		}
	}
	return !headVers[ver] || ver < maxHeadVer
}

// openObject is the object a reader is shown: its skeleton with the opened parts merged in (EE4).
// older reports that some part of it is sealed under a superseded key version.
func (a *archive) openObject(calID string, kc *ck.KeyChain, keys map[uint64]*ck.CalendarKey, workers map[string][]byte, o *sealedexport.Object) (_ []byte, older bool, _ error) {
	if len(o.Sealed) == 0 {
		if calendar.LongParams(o.Skeleton) {
			return nil, false, &longParamObject{ical: o.Skeleton, note: "the object exactly as stored"}
		}
		if err := skeleton.ValidateV2(o.Skeleton); err != nil {
			return nil, false, fmt.Errorf("invalid skeleton: %w", err)
		}
		uid, err := objectUID(o.Skeleton)
		if err != nil {
			return nil, false, err
		}
		if uid != o.UID {
			return nil, false, fmt.Errorf("opened UID %q does not match declared UID %q", uid, o.UID)
		}
		return o.Skeleton, false, nil // a skeleton-only write holds nothing sealed
	}
	parts, err := ck.DecodePartsV2(o.Sealed)
	if err != nil {
		return nil, false, err
	}
	var layers []skeleton.LayerV2
	for _, p := range parts {
		if p.Ref == ck.RefInbox {
			// Delivered invitations sit in scheduling_inbox until clients fold them under a
			// calendar key (RefCalendar); calendar_objects carries neither the envelope record
			// needed for OpenEnvelope's AAD nor wrapped inbox private keys in the server schema.
			return nil, false, errInboxPart
		}
		older = older || isSupersededKeyVersion(kc, p.KeyVersion)
		key := keys[p.KeyVersion]
		if key == nil {
			return nil, false, noKeyError(p.KeyVersion)
		}
		pt, err := key.OpenV2(a.org, p, o.UID, func(id string) ([]byte, error) {
			if w, ok := workers[id]; ok {
				return w, nil
			}
			return nil, ck.ErrOpen
		})
		if err != nil {
			return nil, false, ck.ErrOpen
		}
		src := skeleton.Holder
		if p.Kind == ck.PartBase {
			src = "" // a trusted base keeps its own trust map
		}
		if kc.PartUntrusted(p, 0, 0) {
			// No holder vouches for it: its provenance label, or "mail" when it claims "client".
			src = skeleton.Source("mail")
			if p.Provenance != "client" {
				src = skeleton.Source(p.Provenance)
			}
		}
		layers = append(layers, skeleton.LayerV2{Layer: skeleton.Layer{Base: p.Kind == ck.PartBase, KeepAlarms: p.KeepAlarms, Seq: p.Seq, Plaintext: pt}, Source: src})
	}
	m, err := skeleton.MergeV2(o.Skeleton, layers, nil)
	if err != nil {
		if lp := longParamText(o.Skeleton, layers); lp != nil {
			return nil, older, lp
		}
		return nil, false, err
	}
	uid, err := objectUID(m.ICal)
	if err != nil {
		if calendar.LongParams(m.ICal) {
			return nil, older, &longParamObject{ical: m.ICal, note: "the merged object exactly as opened"}
		}
		return nil, false, err
	}
	if uid != o.UID {
		return nil, false, fmt.Errorf("opened UID %q does not match declared UID %q", uid, o.UID)
	}
	return m.ICal, older, nil
}

// objectUID returns the single UID carried by all non-VTIMEZONE components of data.
func objectUID(data []byte) (uid string, err error) {
	if calendar.LongParams(data) {
		return "", errors.New("invalid iCalendar: parameter value too long")
	}
	defer func() {
		if r := recover(); r != nil {
			uid = ""
			err = fmt.Errorf("invalid iCalendar: %v", r)
		}
	}()
	cal, err := ical.NewDecoder(bytes.NewReader(data)).Decode()
	if err != nil {
		return "", fmt.Errorf("invalid iCalendar: %w", err)
	}
	for _, c := range cal.Children {
		if c.Name == ical.CompTimezone {
			continue
		}
		p := c.Props.Get(ical.PropUID)
		if p == nil || p.Value == "" {
			return "", errors.New("component missing UID")
		}
		if uid != "" && p.Value != uid {
			return "", fmt.Errorf("mixed component UIDs %q and %q", uid, p.Value)
		}
		uid = p.Value
	}
	if uid == "" {
		return "", errors.New("object has no component UID")
	}
	return uid, nil
}
