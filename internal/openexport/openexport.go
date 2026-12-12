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
	maxObjectNameBytes  = sealedexport.MaxObjectNameBytes
	maxObjectUIDBytes   = sealedexport.MaxObjectUIDBytes
	maxProblemBytes     = 1024
	maxCalendarProblems = 256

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
	// Problems are objects that did not open or merge, by object name, with the reason. A calendar
	// with problems is never reported as whole.
	Problems []string
}

// Result is what one member's recovery code opened.
type Result struct {
	UserID    string
	Calendars []Calendar
	// Unopened are sealed calendars this member's keys do not open, with the reason.
	Unopened []string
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

func decodeSingleJSON(r io.Reader, file string, v any, strict bool) error {
	dec := json.NewDecoder(r)
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("openexport: unexpected trailing JSON data in %s", file)
		}
		return err
	}
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	return nil
}

const (
	defaultMaxCommitmentMemoryBytes int64 = 32 << 20
	minCommitmentMemoryBytes        int64 = 1 << 20
	maxCommitmentStringBytes              = 4096
	maxCommitmentSignatureBytes           = 16 << 10
	maxCommitmentHeadsPerChain            = 64
)

type commitMemBudget struct {
	used, limit int64
}

func (m *commitMemBudget) reserve(n int64) error {
	if n < 0 || n > m.limit-m.used {
		return fmt.Errorf("%w: commitment exceeds memory limit of %d bytes", ErrLimitExceeded, m.limit)
	}
	m.used += n
	return nil
}

func readCommitment(root *os.Root, b *budget) (*sealedexport.Commitment, int64, error) {
	memLimit := defaultMaxCommitmentMemoryBytes
	if b.limits.MaxArchiveFiles > defaultMaxArchiveFiles || b.limits.MaxCalendars > defaultMaxCalendars || b.limits.MaxMembers > defaultMaxMembers {
		memLimit = b.limits.MaxMemoryBytes
	} else if b.limits.MaxMemoryBytes < memLimit {
		memLimit = b.limits.MaxMemoryBytes
	}
	if memLimit < minCommitmentMemoryBytes {
		memLimit = minCommitmentMemoryBytes
	}
	if memLimit > b.limits.MaxFileBytes {
		memLimit = b.limits.MaxFileBytes
	}
	limit := min(b.limits.MaxFileBytes, memLimit)
	f, _, err := openRegular(root, sealedexport.CommitmentFile, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("openexport: read %s: %w", sealedexport.CommitmentFile, err)
	}
	defer f.Close()
	br := newBudgetReader(f, sealedexport.CommitmentFile, limit, b)
	commit, err := decodeCommitmentStream(br, b.limits, &commitMemBudget{limit: memLimit})
	if err != nil {
		return nil, 0, fmt.Errorf("openexport: decode %s: %w", sealedexport.CommitmentFile, err)
	}
	return commit, br.fileRead, nil
}

// decodeCommitmentStream stream-decodes commitment.json token by token, enforcing every configured
// collection count limit and commitment memory budget before materializing entries or verifying
// the signature.
func decodeCommitmentStream(br *budgetReader, limits Limits, cm *commitMemBudget) (*sealedexport.Commitment, error) {
	dec := json.NewDecoder(br)
	dec.UseNumber()
	if err := expectDelim(dec, '{'); err != nil {
		return nil, err
	}
	commit := &sealedexport.Commitment{}
	seen := map[string]bool{}
	for dec.More() {
		key, err := readObjectKey(dec, seen)
		if err != nil {
			return nil, err
		}
		switch key {
		case "format":
			s, err := readBoundedString(dec, cm, maxCommitmentStringBytes)
			if err != nil {
				return nil, err
			}
			commit.Format = s
		case "org_id":
			s, err := readBoundedString(dec, cm, maxCommitmentStringBytes)
			if err != nil {
				return nil, err
			}
			commit.OrgID = s
		case "exported_at":
			s, err := readBoundedString(dec, cm, 128)
			if err != nil {
				return nil, err
			}
			t, err := time.Parse(time.RFC3339Nano, s)
			if err != nil {
				return nil, fmt.Errorf("invalid exported_at: %w", err)
			}
			commit.ExportedAt = t
		case "key_id":
			s, err := readBoundedString(dec, cm, maxCommitmentStringBytes)
			if err != nil {
				return nil, err
			}
			commit.KeyID = s
		case "files":
			files, err := decodeCommittedFiles(dec, limits, cm)
			if err != nil {
				return nil, err
			}
			commit.Files = files
		case "members":
			members, err := readBoundedStringSlice(dec, cm, limits.MaxMembers, "members")
			if err != nil {
				return nil, err
			}
			commit.Members = members
		case "calendars":
			cals, err := decodeCommittedCalendars(dec, limits, cm)
			if err != nil {
				return nil, err
			}
			commit.Calendars = cals
		case "chains":
			chains, err := decodeCommittedOrgChains(dec, limits, cm)
			if err != nil {
				return nil, err
			}
			commit.Chains = chains
		case "signature":
			sig, err := readBoundedBase64(dec, cm, maxCommitmentSignatureBytes)
			if err != nil {
				return nil, err
			}
			commit.Signature = sig
		default:
			return nil, fmt.Errorf("unexpected JSON key %q", key)
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("unexpected trailing JSON data in %s", br.file)
		}
		return nil, err
	}
	if _, err := io.Copy(io.Discard, br); err != nil {
		return nil, err
	}
	return commit, nil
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
func stageVerifiedCommittedFile(root *os.Root, committed map[string]sealedexport.CommittedFile, verified map[string]bool, b *budget, file string) (io.Reader, func(), error) {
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

func readCommittedJSON(root *os.Root, committed map[string]sealedexport.CommittedFile, verified map[string]bool, b *budget, file string, v any, strict bool) error {
	r, cleanup, err := stageVerifiedCommittedFile(root, committed, verified, b, file)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := decodeSingleJSON(r, file, v, strict); err != nil {
		return fmt.Errorf("openexport: %s: %w", file, err)
	}
	return nil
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

	commit, commitSize, err := readCommitment(root, b)
	if err != nil {
		return nil, err
	}
	if err := sealedexport.VerifyCommitment(commit, opts.ExportKey); err != nil {
		return nil, fmt.Errorf("openexport: %w", err)
	}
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

	var man manifest
	if err := readCommittedJSON(root, committedFiles, verifiedFiles, b, sealedexport.ManifestFile, &man, false); err != nil {
		return nil, err
	}
	if err := verifyManifest(&man, commit, committedFiles, b.limits); err != nil {
		return nil, err
	}

	var d sealedexport.Directory
	if err := readCommittedJSON(root, committedFiles, verifiedFiles, b, sealedexport.DirectoryFile, &d, true); err != nil {
		return nil, err
	}
	if d.OrgID != commit.OrgID {
		return nil, fmt.Errorf("openexport: directory org_id %q does not match commitment %q", d.OrgID, commit.OrgID)
	}
	a, err := newArchive(d, commit.Chains)
	if err != nil {
		return nil, err
	}

	// Read and validate every committed member file, matching the recovery code against each.
	type matchedMember struct {
		member sealedexport.Member
		keys   map[uint64]*ck.KeyPair
	}
	var matched []matchedMember
	for _, id := range commit.Members {
		var m sealedexport.Member
		if err := readCommittedJSON(root, committedFiles, verifiedFiles, b, sealedexport.MemberFile(id), &m, true); err != nil {
			return nil, err
		}
		if m.UserID != id {
			return nil, fmt.Errorf("openexport: member file of %s names %s", id, m.UserID)
		}
		if err := validateMemberRecords(&m); err != nil {
			return nil, err
		}
		keys, err := a.accountKeys(&m, secret)
		if err != nil {
			return nil, err
		}
		if len(keys) > 0 {
			matched = append(matched, matchedMember{member: m, keys: keys})
		}
	}

	// Verify every sealed calendar's file, ID, timestamp, chains, and chunk inventory once across
	// all matched members so shared files, chunks, and objects are never double-counted against
	// archive-wide budgets.
	if len(matched) == 0 {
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

	active := make([]activeMember, len(matched))
	results := make([]Result, len(matched))
	b.memberDecoded = make([]int64, len(matched))
	for i, mm := range matched {
		groups, err := a.groupKeys(&mm.member, mm.keys)
		if err != nil {
			return nil, err
		}
		active[i] = activeMember{
			userID:        mm.member.UserID,
			calendarWraps: mm.member.CalendarWraps,
			viaGroupWraps: mm.member.ViaGroupWraps,
			keys:          mm.keys,
			groups:        groups,
		}
		results[i] = Result{UserID: mm.member.UserID}
	}
	matched = nil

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

	for _, c := range man.Calendars {
		if !c.Sealed {
			continue
		}
		cc := commitCalByID[c.ID]
		if err := a.openCalendarForMembers(root, committedFiles, verifiedFiles, b, commit.ExportedAt, active, results, cc, onCalendar); err != nil {
			return nil, err
		}
	}

	if err := verifyRemainingFiles(root, commit.Files, committedFiles, verifiedFiles, b); err != nil {
		return nil, err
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

func validateMemberRecords(m *sealedexport.Member) error {
	for i, s := range m.Slots {
		if s.Kind == string(ck.SlotRecovery) || len(s.AccountWrapRecord) > 0 {
			if _, err := ck.DecodeRecord(s.AccountWrapRecord); err != nil {
				return fmt.Errorf("openexport: malformed slot %d account-wrap record for %s: %w", i, m.UserID, err)
			}
		}
	}
	for i, p := range m.PreviousKeys {
		if _, err := ck.DecodeRecord(p.Record); err != nil {
			return fmt.Errorf("openexport: malformed previous-key record %d for %s: %w", i, m.UserID, err)
		}
	}
	for i, w := range m.CalendarWraps {
		if _, err := ck.DecodeRecord(w.Record); err != nil {
			return fmt.Errorf("openexport: malformed calendar wrap record %d for %s: %w", i, m.UserID, err)
		}
	}
	for i, w := range m.GroupWraps {
		if _, err := ck.DecodeRecord(w.Record); err != nil {
			return fmt.Errorf("openexport: malformed group wrap record %d for %s: %w", i, m.UserID, err)
		}
	}
	for i, w := range m.ViaGroupWraps {
		if _, err := ck.DecodeRecord(w.Record); err != nil {
			return fmt.Errorf("openexport: malformed calendar-group wrap record %d for %s: %w", i, m.UserID, err)
		}
	}
	return nil
}

type archive struct {
	org     string
	d       sealedexport.Directory
	dir     ck.Directory
	slots   map[string]*ck.SlotChain
	root    *ck.OrgRoot
	rosters map[string]*ck.AuthChain
	grpKeys map[string]*ck.KeyChain
}

func newArchive(d sealedexport.Directory, committed sealedexport.CommittedOrgChains) (*archive, error) {
	if len(d.Accounts) != len(committed.Accounts) {
		return nil, fmt.Errorf("openexport: directory has %d accounts, commitment has %d", len(d.Accounts), len(committed.Accounts))
	}
	if len(d.Groups) != len(committed.Groups) {
		return nil, fmt.Errorf("openexport: directory has %d groups, commitment has %d", len(d.Groups), len(committed.Groups))
	}
	a := &archive{
		org:     d.OrgID,
		d:       d,
		dir:     ck.Directory{},
		slots:   map[string]*ck.SlotChain{},
		rosters: map[string]*ck.AuthChain{},
		grpKeys: map[string]*ck.KeyChain{},
	}
	for id, ac := range d.Accounts {
		want, ok := committed.Accounts[id]
		if !ok {
			return nil, fmt.Errorf("openexport: directory account %q is not in signed commitment", id)
		}
		bRecs, err := decodeRecords("bundle "+id, ac.Bundle)
		if err != nil {
			return nil, err
		}
		dRecs, err := decodeRecords("device "+id, ac.Device)
		if err != nil {
			return nil, err
		}
		sRecs, err := decodeRecords("slot "+id, ac.Slot)
		if err != nil {
			return nil, err
		}
		bc := ck.VerifyBundles(a.org, id, bRecs)
		dc := ck.VerifyDeviceChain(a.org, id, bc.Identities, dRecs)
		sc := ck.VerifySlotChain(a.org, id, bc.Identities, dc, sRecs)
		if err := checkHeads("bundle "+id, bc.Heads, want.BundleHeads); err != nil {
			return nil, err
		}
		if err := checkHeads("device "+id, dc.Heads, want.DeviceHeads); err != nil {
			return nil, err
		}
		if err := checkHeads("slot "+id, sc.Heads, want.SlotHeads); err != nil {
			return nil, err
		}
		a.dir[id] = &ck.Account{Bundles: bc, Devices: dc}
		a.slots[id] = sc
	}
	if len(d.OrgRoot) > 0 {
		rRecs, err := decodeRecords("org-root", d.OrgRoot)
		if err != nil {
			return nil, err
		}
		a.root = ck.VerifyOrgRoot(a.org, a.dir, nil, rRecs)
		if err := checkHeads("org-root", a.root.Heads, committed.OrgRootHeads); err != nil {
			return nil, err
		}
	} else if len(committed.OrgRootHeads) > 0 {
		return nil, errors.New("openexport: org-root chain missing from directory")
	}
	for id, g := range d.Groups {
		want, ok := committed.Groups[id]
		if !ok {
			return nil, fmt.Errorf("openexport: directory group %q is not in signed commitment", id)
		}
		rRecs, err := decodeRecords("roster "+id, g.Roster)
		if err != nil {
			return nil, err
		}
		kRecs, err := decodeRecords("group "+id, g.Key)
		if err != nil {
			return nil, err
		}
		var rc *ck.AuthChain
		if len(rRecs) > 0 {
			rc = ck.VerifyRoster(a.org, id, a.dir, a.root, rRecs)
			a.rosters[id] = rc
			if err := checkHeads("roster "+id, rc.Heads, want.RosterHeads); err != nil {
				return nil, err
			}
		} else if len(want.RosterHeads) > 0 {
			return nil, fmt.Errorf("openexport: roster chain for group %q missing from directory", id)
		}
		if len(kRecs) > 0 {
			gkc := ck.VerifyKeyChain(a.org, ck.KeyChainIn{Scope: "group", ID: id, Dir: a.dir, Authority: rc}, kRecs)
			a.grpKeys[id] = gkc
			if err := checkHeads("group "+id, gkc.Heads, want.KeyHeads); err != nil {
				return nil, err
			}
		} else if len(want.KeyHeads) > 0 {
			return nil, fmt.Errorf("openexport: key chain for group %q missing from directory", id)
		}
	}
	return a, nil
}

// accountKeys opens m's recovery slots with secret, then walks the previous-key chain back. It
// returns the account key versions that opened, none when the code is not m's.
func (a *archive) accountKeys(m *sealedexport.Member, secret []byte) (map[uint64]*ck.KeyPair, error) {
	acct := a.dir[m.UserID]
	if acct == nil {
		return nil, fmt.Errorf("openexport: member %s missing from directory", m.UserID)
	}
	sc := a.slots[m.UserID]
	keys := map[uint64]*ck.KeyPair{}
	for _, s := range m.Slots {
		if s.Kind != string(ck.SlotRecovery) {
			continue
		}
		aw, err := ck.DecodeRecord(s.AccountWrapRecord)
		if err != nil {
			return nil, fmt.Errorf("openexport: malformed account-wrap record on slot %s: %w", s.ID, err)
		}
		slot, err := ck.OpenSlotV2(a.org, m.UserID, s.ID, ck.SlotRecovery, secret, s.Wrapped)
		if err != nil {
			continue
		}
		d, signed := sc.Slots[s.ID]
		signed = signed && d.Kind == s.Kind && bytes.Equal(d.PublicKey, s.PublicKey)
		k, err := ck.OpenAccountFromSlotV2(a.org, m.UserID, slot, ck.SlotRecovery, s.ID, aw, s.AccountWrap, signed, acct)
		if err != nil {
			continue
		}
		keys[aw.FieldInt("account key version")] = k
	}
	for more := len(keys) > 0; more; {
		more = false
		for _, p := range m.PreviousKeys {
			rec, err := ck.DecodeRecord(p.Record)
			if err != nil {
				return nil, fmt.Errorf("openexport: malformed previous-key record: %w", err)
			}
			if keys[rec.FieldInt("older version")] != nil {
				continue
			}
			newer := keys[rec.FieldInt("newer version")]
			if newer == nil {
				continue
			}
			if k, err := ck.OpenPreviousAccountV2(a.org, m.UserID, newer, rec, p.Sealed, acct); err == nil {
				keys[rec.FieldInt("older version")] = k
				more = true
			}
		}
	}
	return keys, nil
}

// groupKeys opens the group key versions m holds, each checked against the group's verified key chain.
func (a *archive) groupKeys(m *sealedexport.Member, acctKeys map[uint64]*ck.KeyPair) (map[string]map[uint64]*ck.KeyPair, error) {
	out := map[string]map[uint64]*ck.KeyPair{}
	for _, w := range m.GroupWraps {
		rec, err := ck.DecodeRecord(w.Record)
		if err != nil {
			return nil, fmt.Errorf("openexport: malformed group wrap record for %s: %w", w.ScopeID, err)
		}
		kc := a.grpKeys[w.ScopeID]
		if kc == nil {
			continue
		}
		k, _, err := ck.OpenGroupKeyV2(a.org, w.ScopeID, kc, a.dir, acctKeys, rec, w.Sealed)
		if err != nil {
			continue
		}
		if out[w.ScopeID] == nil {
			out[w.ScopeID] = map[uint64]*ck.KeyPair{}
		}
		out[w.ScopeID][w.Version] = k
	}
	return out, nil
}

func (a *archive) loadAndVerifyCalendar(root *os.Root, committedFiles map[string]sealedexport.CommittedFile, verifiedFiles map[string]bool, b *budget, exportedAt time.Time, cc sealedexport.CommittedCalendar) (*sealedexport.Calendar, *ck.KeyChain, error) {
	var cal sealedexport.Calendar
	if err := readCommittedJSON(root, committedFiles, verifiedFiles, b, cc.File, &cal, true); err != nil {
		return nil, nil, err
	}
	if cal.ID != cc.ID {
		return nil, nil, fmt.Errorf("openexport: calendar file %s declares ID %q, expected %q", cc.File, cal.ID, cc.ID)
	}
	if cal.ExportedAt.IsZero() || !cal.ExportedAt.Equal(exportedAt) {
		return nil, nil, fmt.Errorf("openexport: calendar %s exported_at %s does not match commitment %s", cal.ID, cal.ExportedAt.UTC().Format(time.RFC3339Nano), exportedAt.UTC().Format(time.RFC3339Nano))
	}
	if !slices.Equal(cal.ObjectFiles, cc.ObjectFiles) {
		return nil, nil, fmt.Errorf("openexport: calendar %s object_files do not match signed commitment", cal.ID)
	}
	if len(cal.ObjectFiles) > b.limits.MaxChunksPerCalendar {
		return nil, nil, fmt.Errorf("%w: calendar %s has %d object chunks (limit %d)", ErrLimitExceeded, cal.ID, len(cal.ObjectFiles), b.limits.MaxChunksPerCalendar)
	}
	owner := ""
	if cal.OwnerKind == "user" {
		owner = cal.OwnerID
	}
	gRecs, err := decodeRecords("grant "+cal.ID, cal.Grant)
	if err != nil {
		return nil, nil, err
	}
	kRecs, err := decodeRecords("calendar "+cal.ID, cal.Key)
	if err != nil {
		return nil, nil, err
	}
	grants := ck.VerifyGrants(a.org, ck.Grants{Calendar: cal.ID, Owner: owner, Dir: a.dir, Root: a.root, Rosters: a.rosters}, gRecs)
	if err := checkHeads("grant "+cal.ID, grants.Heads, cc.GrantHeads); err != nil {
		return nil, nil, err
	}
	kc := ck.VerifyKeyChain(a.org, ck.KeyChainIn{Scope: "calendar", ID: cal.ID, Owner: owner, Dir: a.dir, Authority: grants, Rosters: a.rosters}, kRecs)
	if err := checkHeads("calendar "+cal.ID, kc.Heads, cc.KeyHeads); err != nil {
		return nil, nil, err
	}
	return &cal, kc, nil
}

func (a *archive) verifyCalendarOnly(root *os.Root, committedFiles map[string]sealedexport.CommittedFile, verifiedFiles map[string]bool, b *budget, exportedAt time.Time, cc sealedexport.CommittedCalendar) error {
	cal, _, err := a.loadAndVerifyCalendar(root, committedFiles, verifiedFiles, b, exportedAt, cc)
	if err != nil {
		return err
	}
	for _, pf := range cal.ObjectFiles {
		if err := verifyCommittedFileHash(root, committedFiles, verifiedFiles, b, pf); err != nil {
			return err
		}
	}
	return nil
}

type activeMember struct {
	userID        string
	calendarWraps []sealedexport.Wrap
	viaGroupWraps []sealedexport.Wrap
	keys          map[uint64]*ck.KeyPair
	groups        map[string]map[uint64]*ck.KeyPair
}

// openCalendarForMembers reads and verifies cal and its chunks exactly once, opening it for every
// matched member that holds a key version for cal.
func (a *archive) openCalendarForMembers(root *os.Root, committedFiles map[string]sealedexport.CommittedFile, verifiedFiles map[string]bool, b *budget, exportedAt time.Time, active []activeMember, results []Result, cc sealedexport.CommittedCalendar, onCalendar CalendarHandler) error {
	cal, kc, err := a.loadAndVerifyCalendar(root, committedFiles, verifiedFiles, b, exportedAt, cc)
	if err != nil {
		return err
	}
	if len(kc.Heads) == 0 {
		for _, pf := range cal.ObjectFiles {
			if err := verifyCommittedFileHash(root, committedFiles, verifiedFiles, b, pf); err != nil {
				return err
			}
		}
		for i := range results {
			results[i].Unopened = append(results[i].Unopened, fmt.Sprintf("%s: its key chain does not verify", cc.ID))
		}
		return nil
	}

	type memberCalState struct {
		idx                int
		keys               map[uint64]*ck.CalendarKey
		out                Calendar
		bodies             []*store.CalendarObject
		bodiesBytes        int64
		retainedProblems   int
		suppressedProblems int
		objProblems        []string
	}
	var openers []*memberCalState
	var calIdentMem int64
	defer func() {
		if calIdentMem > 0 {
			b.releaseMemory(calIdentMem)
			calIdentMem = 0
		}
		for _, st := range openers {
			if st.bodiesBytes > 0 {
				st.bodies = nil
				b.releaseMemory(st.bodiesBytes)
				st.bodiesBytes = 0
			}
		}
	}()
	recordProblem := func(st *memberCalState, target *[]string, msg string) error {
		msg = truncateProblem(msg)
		if st.retainedProblems >= maxCalendarProblems {
			st.suppressedProblems++
			return nil
		}
		probMem := int64(len(msg)) + 64
		if err := b.addMemory(probMem); err != nil {
			return err
		}
		st.retainedProblems++
		*target = append(*target, msg)
		return nil
	}
	for i := range active {
		keys := map[uint64]*ck.CalendarKey{}
		for _, w := range active[i].calendarWraps {
			if w.ScopeID != cal.ID {
				continue
			}
			rec, err := ck.DecodeRecord(w.Record)
			if err != nil {
				return fmt.Errorf("openexport: malformed calendar wrap record for %s: %w", cal.ID, err)
			}
			if k, _, err := ck.OpenCalendarKeyDirectV2(a.org, cal.ID, kc, a.dir, active[i].keys, rec, w.Sealed); err == nil {
				keys[w.Version] = k
			}
		}
		for _, w := range active[i].viaGroupWraps {
			if w.ScopeID != cal.ID {
				continue
			}
			rec, err := ck.DecodeRecord(w.Record)
			if err != nil {
				return fmt.Errorf("openexport: malformed calendar-group wrap record for %s: %w", cal.ID, err)
			}
			if k, _, err := ck.OpenCalendarKeyViaGroupV2(a.org, cal.ID, kc, active[i].groups[w.Holder], a.dir, rec, w.Sealed); err == nil && keys[w.Version] == nil {
				keys[w.Version] = k
			}
		}
		if len(keys) == 0 {
			results[i].Unopened = append(results[i].Unopened, fmt.Sprintf("%s: this member holds no key that opens it", cc.ID))
			continue
		}
		st := &memberCalState{idx: i, keys: keys, out: Calendar{ID: cal.ID}}
		if len(cal.SealedMetadata) > 0 {
			v, ok := ck.CalendarMetaVersion(cal.SealedMetadata)
			if !ok {
				if err := recordProblem(st, &st.out.Problems, "name and description: do not open"); err != nil {
					return err
				}
			} else if isSupersededKeyVersion(kc, v) {
				if err := recordProblem(st, &st.out.Problems, "name and description: "+errSupersededKey.Error()); err != nil {
					return err
				}
			} else if keys[v] == nil {
				if err := recordProblem(st, &st.out.Problems, "name and description: the key version that seals them is not held"); err != nil {
					return err
				}
			} else if st.out.Name, st.out.Description, err = keys[v].OpenCalendarMeta(a.org, cal.SealedMetadata); err != nil {
				if err := recordProblem(st, &st.out.Problems, "name and description: do not open"); err != nil {
					return err
				}
			} else {
				metaBytes := int64(len(st.out.Name) + len(st.out.Description))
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
	if len(openers) == 0 {
		for _, pf := range cal.ObjectFiles {
			if err := verifyCommittedFileHash(root, committedFiles, verifiedFiles, b, pf); err != nil {
				return err
			}
		}
		return nil
	}

	workers := map[string][]byte{}
	for _, w := range cal.Workers {
		if isSupersededKeyVersion(kc, w.Version) {
			continue
		}
		workers[w.ID] = w.Wrapped
	}
	seenNames := map[string]bool{}
	seenUIDs := map[string]bool{}
	calObjects := 0
	processOne := func(o *sealedexport.Object) error {
		calObjects++
		if calObjects > b.limits.MaxObjectsPerCalendar {
			return fmt.Errorf("%w: calendar %s exceeds %d objects", ErrLimitExceeded, cal.ID, b.limits.MaxObjectsPerCalendar)
		}
		b.totalObjects++
		if b.totalObjects > b.limits.MaxTotalObjects {
			return fmt.Errorf("%w: archive exceeds %d total objects", ErrLimitExceeded, b.limits.MaxTotalObjects)
		}
		if o.Name == "" || o.UID == "" {
			return fmt.Errorf("openexport: object in calendar %s is missing name or UID", cal.ID)
		}
		if len(o.Name) > maxObjectNameBytes || len(o.UID) > maxObjectUIDBytes {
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
		if seenNames[o.Name] {
			return fmt.Errorf("openexport: duplicate object name %q in calendar %s", o.Name, cal.ID)
		}
		if seenUIDs[o.UID] {
			return fmt.Errorf("openexport: duplicate object UID %q in calendar %s", o.UID, cal.ID)
		}
		idMem := int64(len(o.Name)) + int64(len(o.UID)) + 192
		if err := b.addMemory(idMem); err != nil {
			return err
		}
		calIdentMem += idMem
		seenNames[o.Name] = true
		seenUIDs[o.UID] = true
		for _, st := range openers {
			body, err := a.openObject(cal.ID, kc, st.keys, workers, o)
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
			st.bodies = append(st.bodies, &store.CalendarObject{Name: o.Name, Data: body})
		}
		return nil
	}
	for i := range cal.Objects {
		if err := processOne(&cal.Objects[i]); err != nil {
			return err
		}
	}
	cal.Objects = nil

	seenParts := map[string]bool{}
	for _, pf := range cal.ObjectFiles {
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
		if err := streamObjectChunk(root, committedFiles, verifiedFiles, b, pf, processOne); err != nil {
			return err
		}
	}
	// Release per-calendar duplicate-detection identifier maps before merging bodies.
	seenNames = nil
	seenUIDs = nil
	if calIdentMem > 0 {
		b.releaseMemory(calIdentMem)
		calIdentMem = 0
	}

	for _, st := range openers {
		sort.Slice(st.bodies, func(i, j int) bool { return st.bodies[i].Name < st.bodies[j].Name })
		sort.Strings(st.objProblems)
		st.out.Problems = append(st.out.Problems, st.objProblems...)
		st.objProblems = nil

		outBuf := &boundedICSBuffer{
			b:         b,
			memberIdx: st.idx,
		}
		items, unmergedNames, err := calexport.MergeICSStream(st.bodies, outBuf, calexport.MemoryHooks{
			Reserve: b.addMemory,
			Release: b.releaseMemory,
		})
		// Release decrypted body accounting only after MergeICSStream has returned and all
		// references to st.bodies are dropped (unmergedNames carries names only).
		st.bodies = nil
		b.releaseMemory(st.bodiesBytes)
		st.bodiesBytes = 0
		if err != nil {
			b.releaseMemory(outBuf.memAccounted)
			outBuf.memAccounted = 0
			outBuf.buf.Reset()
			if errors.Is(err, calexport.ErrTooManyTimezones) {
				return fmt.Errorf("%w: %v", ErrLimitExceeded, err)
			}
			if errors.Is(err, ErrLimitExceeded) {
				return err
			}
			if rerr := recordProblem(st, &st.out.Problems, "merge: "+err.Error()); rerr != nil {
				return rerr
			}
		}
		ics := outBuf.buf.Bytes()
		icsLen := outBuf.memAccounted
		for _, name := range unmergedNames {
			if rerr := recordProblem(st, &st.out.Problems, name+": could not be merged into the calendar file"); rerr != nil {
				b.releaseMemory(icsLen)
				return rerr
			}
		}
		if st.suppressedProblems > 0 {
			summary := fmt.Sprintf("... and %d additional problem(s) omitted", st.suppressedProblems)
			sumMem := int64(len(summary)) + 64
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
			b.releaseMemory(icsLen)
		}
		results[st.idx].Calendars = append(results[st.idx].Calendars, st.out)
	}
	return nil
}

// streamObjectChunk authenticates a committed object chunk file against the signed commitment via
// bounded staging first, then decodes the verified copy one sealedexport.Object at a time.
func streamObjectChunk(root *os.Root, committed map[string]sealedexport.CommittedFile, verified map[string]bool, b *budget, file string, fn func(*sealedexport.Object) error) error {
	r, cleanup, err := stageVerifiedCommittedFile(root, committed, verified, b, file)
	if err != nil {
		return err
	}
	defer cleanup()
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()

	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("openexport: %s: %w", file, err)
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return fmt.Errorf("openexport: %s: expected JSON object", file)
	}
	seenObjectsKey := false
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return fmt.Errorf("openexport: %s: %w", file, err)
		}
		key, ok := kt.(string)
		if !ok || key != "objects" || seenObjectsKey {
			return fmt.Errorf("openexport: %s: unexpected JSON key %v", file, kt)
		}
		seenObjectsKey = true
		vt, err := dec.Token()
		if err != nil {
			return fmt.Errorf("openexport: %s: %w", file, err)
		}
		if vt == nil {
			continue
		}
		if delim, ok := vt.(json.Delim); !ok || delim != '[' {
			return fmt.Errorf("openexport: %s: expected objects array", file)
		}
		for dec.More() {
			var o sealedexport.Object
			if err := dec.Decode(&o); err != nil {
				return fmt.Errorf("openexport: %s: %w", file, err)
			}
			if err := fn(&o); err != nil {
				return err
			}
		}
		endArr, err := dec.Token()
		if err != nil {
			return fmt.Errorf("openexport: %s: %w", file, err)
		}
		if delim, ok := endArr.(json.Delim); !ok || delim != ']' {
			return fmt.Errorf("openexport: %s: expected closing ']'", file)
		}
	}
	endObj, err := dec.Token()
	if err != nil {
		return fmt.Errorf("openexport: %s: %w", file, err)
	}
	if delim, ok := endObj.(json.Delim); !ok || delim != '}' {
		return fmt.Errorf("openexport: %s: expected closing '}'", file)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("openexport: unexpected trailing JSON data in %s", file)
		}
		return fmt.Errorf("openexport: %s: %w", file, err)
	}
	return nil
}

var (
	errNoKey         = errors.New("no key version this member holds opens it")
	errInboxPart     = errors.New("inbox-key part cannot be opened from a calendar archive (invitations live in scheduling_inbox until folded under a calendar key)")
	errSupersededKey = errors.New("sealed under a superseded calendar key version without authenticated pre-rotation ordering evidence")
)

// isSupersededKeyVersion reports whether ver has been superseded by a newer verified head version
// on kc. Offline export archives carry no client-authenticated arrival/rotation ordering evidence,
// so parts sealed under a superseded calendar key version cannot be distinguished from rolled-back
// ciphertext and must be reported and excluded rather than trusted as current holder content.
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
func (a *archive) openObject(calID string, kc *ck.KeyChain, keys map[uint64]*ck.CalendarKey, workers map[string][]byte, o *sealedexport.Object) ([]byte, error) {
	if len(o.Sealed) == 0 {
		if err := skeleton.ValidateV2(o.Skeleton); err != nil {
			return nil, fmt.Errorf("invalid skeleton: %w", err)
		}
		uid, err := objectUID(o.Skeleton)
		if err != nil {
			return nil, err
		}
		if uid != o.UID {
			return nil, fmt.Errorf("opened UID %q does not match declared UID %q", uid, o.UID)
		}
		return o.Skeleton, nil // a skeleton-only write holds nothing sealed
	}
	parts, err := ck.DecodePartsV2(o.Sealed)
	if err != nil {
		return nil, err
	}
	var layers []skeleton.LayerV2
	for _, p := range parts {
		if p.Ref == ck.RefInbox {
			// Delivered invitations sit in scheduling_inbox until clients fold them under a
			// calendar key (RefCalendar); calendar_objects carries neither the envelope record
			// needed for OpenEnvelope's AAD nor wrapped inbox private keys in the server schema.
			return nil, errInboxPart
		}
		if (p.Ref == ck.RefCalendar || p.Ref == ck.RefWorker) && isSupersededKeyVersion(kc, p.KeyVersion) {
			return nil, errSupersededKey
		}
		key := keys[p.KeyVersion]
		if key == nil {
			return nil, errNoKey
		}
		pt, err := key.OpenV2(a.org, p, o.UID, func(id string) ([]byte, error) {
			if w, ok := workers[id]; ok {
				return w, nil
			}
			return nil, ck.ErrOpen
		})
		if err != nil {
			return nil, ck.ErrOpen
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
		return nil, err
	}
	uid, err := objectUID(m.ICal)
	if err != nil {
		return nil, err
	}
	if uid != o.UID {
		return nil, fmt.Errorf("opened UID %q does not match declared UID %q", uid, o.UID)
	}
	return m.ICal, nil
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
