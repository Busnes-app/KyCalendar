package sealedexport

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/keyfile"
)

// CommitmentLabel is the hybridsig domain-separation label for sealed export snapshot commitments.
const CommitmentLabel = "kycalendar/sealed-export/v1/commitment"

// SigningKeyBytes is the raw length of the two hybridsig private seeds (ML-DSA-65 || Ed25519).
const SigningKeyBytes = 2 * hybridsig.SeedBytes

// maxPublicKeyFileBytes caps reading an export public key file from disk.
const maxPublicKeyFileBytes = 16 << 10

// Commitment is commitment.json: a snapshot commitment signed by an authorized export key over the
// org, export time, every file in the archive, exact sealed calendar IDs, and current chain heads.
type Commitment struct {
	Format     string              `json:"format"`
	OrgID      string              `json:"org_id"`
	ExportedAt time.Time           `json:"exported_at"`
	KeyID      string              `json:"key_id"`
	Files      []CommittedFile     `json:"files"`
	Members    []string            `json:"members"`
	Calendars  []CommittedCalendar `json:"calendars"`
	Chains     CommittedOrgChains  `json:"chains"`
	Signature  []byte              `json:"signature"`
}

// CommittedFile is one archive file's exact size and SHA-256 digest.
type CommittedFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// CommittedCalendar commits one sealed calendar's ID, archive file, chunk files, and chain heads.
type CommittedCalendar struct {
	ID          string   `json:"id"`
	File        string   `json:"file"`
	ObjectFiles []string `json:"object_files,omitempty"`
	GrantHeads  []string `json:"grant_heads,omitempty"`
	KeyHeads    []string `json:"key_heads,omitempty"`
}

// CommittedOrgChains commits the verified chain heads of directory.json.
type CommittedOrgChains struct {
	OrgRootHeads []string                          `json:"org_root_heads,omitempty"`
	Accounts     map[string]CommittedAccountChains `json:"accounts"`
	Groups       map[string]CommittedGroupChains   `json:"groups,omitempty"`
}

// CommittedAccountChains commits an account's verified bundle, device, and slot chain heads.
type CommittedAccountChains struct {
	BundleHeads []string `json:"bundle_heads,omitempty"`
	DeviceHeads []string `json:"device_heads,omitempty"`
	SlotHeads   []string `json:"slot_heads,omitempty"`
}

// CommittedGroupChains commits a group's verified roster and key chain heads.
type CommittedGroupChains struct {
	RosterHeads []string `json:"roster_heads,omitempty"`
	KeyHeads    []string `json:"key_heads,omitempty"`
}

// FormatHeads returns sorted unique lowercase hex strings for a chain's verified head hashes.
func FormatHeads(heads [][32]byte) []string {
	if len(heads) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(heads))
	out := make([]string, 0, len(heads))
	for _, h := range heads {
		s := hex.EncodeToString(h[:])
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// LoadSigningKey loads an export signing key (64-byte hex seed pair, mode 0600) from path.
func LoadSigningKey(file string) (*hybridsig.PrivateKey, error) {
	raw, err := keyfile.Load(file, SigningKeyBytes)
	if err != nil {
		return nil, fmt.Errorf("sealedexport: load signing key: %w", err)
	}
	defer clear(raw)
	k, err := hybridsig.FromSeeds(raw[:hybridsig.SeedBytes], raw[hybridsig.SeedBytes:])
	if err != nil {
		return nil, fmt.Errorf("sealedexport: parse signing key: %w", err)
	}
	return k, nil
}

// StoreSigningKey writes a hybridsig private key's seed pair to path (0600, refusing overwrite).
func StoreSigningKey(file string, key *hybridsig.PrivateKey) error {
	if key == nil {
		return errors.New("sealedexport: nil signing key")
	}
	m, e := key.Seeds()
	defer clear(m)
	defer clear(e)
	raw := make([]byte, 0, SigningKeyBytes)
	raw = append(raw, m...)
	raw = append(raw, e...)
	defer clear(raw)
	if err := keyfile.Store(file, raw, keyfile.Hex); err != nil {
		return fmt.Errorf("sealedexport: store signing key: %w", err)
	}
	return nil
}

// EncodePublicKey encodes an export public key as standard base64 with a trailing newline.
func EncodePublicKey(pub *hybridsig.PublicKey) []byte {
	if pub == nil {
		return nil
	}
	return []byte(base64.StdEncoding.EncodeToString(pub.Bytes()) + "\n")
}

// ParsePublicKey decodes an authorized export public key from raw bytes, standard base64, or hex.
func ParsePublicKey(data []byte) (*hybridsig.PublicKey, error) {
	if len(data) == hybridsig.PublicKeyBytes {
		if pub, err := hybridsig.ParsePublicKey(data); err == nil {
			return pub, nil
		}
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return nil, errors.New("sealedexport: empty export public key")
	}
	if len(s) == 2*hybridsig.PublicKeyBytes {
		if b, err := hex.DecodeString(s); err == nil {
			if pub, err := hybridsig.ParsePublicKey(b); err == nil {
				return pub, nil
			}
		}
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		if pub, err := hybridsig.ParsePublicKey(b); err == nil {
			return pub, nil
		}
	}
	return nil, errors.New("sealedexport: invalid export public key")
}

// LoadPublicKey reads and parses an authorized export public key from path.
func LoadPublicKey(file string) (*hybridsig.PublicKey, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, fmt.Errorf("sealedexport: open export public key: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("sealedexport: export public key %q is not a regular file", file)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxPublicKeyFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("sealedexport: read export public key: %w", err)
	}
	if len(b) > maxPublicKeyFileBytes {
		return nil, fmt.Errorf("sealedexport: export public key %q is too large", file)
	}
	return ParsePublicKey(b)
}

// ValidateCommitment checks the structural invariants of a snapshot commitment.
func ValidateCommitment(c *Commitment) error {
	if c == nil {
		return errors.New("sealedexport: nil commitment")
	}
	if c.Format != Format {
		return fmt.Errorf("sealedexport: unknown commitment format %q", c.Format)
	}
	if c.OrgID == "" {
		return errors.New("sealedexport: commitment missing org_id")
	}
	if c.ExportedAt.IsZero() {
		return errors.New("sealedexport: commitment missing exported_at")
	}
	if c.KeyID == "" {
		return errors.New("sealedexport: commitment missing key_id")
	}
	if len(c.Files) == 0 {
		return errors.New("sealedexport: commitment lists no files")
	}
	files := make(map[string]CommittedFile, len(c.Files))
	lowerFiles := make(map[string]bool, len(c.Files))
	for i, f := range c.Files {
		if !isCleanArchivePath(f.Path) || f.Path == CommitmentFile {
			return fmt.Errorf("sealedexport: invalid committed path %q", f.Path)
		}
		if i > 0 && f.Path <= c.Files[i-1].Path {
			return fmt.Errorf("sealedexport: committed files not strictly sorted at %q", f.Path)
		}
		low := strings.ToLower(f.Path)
		if lowerFiles[low] {
			return fmt.Errorf("sealedexport: duplicate committed path %q", f.Path)
		}
		lowerFiles[low] = true
		if f.Size < 0 {
			return fmt.Errorf("sealedexport: negative size for committed file %q", f.Path)
		}
		if !isHex64(f.SHA256) {
			return fmt.Errorf("sealedexport: invalid sha256 for committed file %q", f.Path)
		}
		files[f.Path] = f
	}
	if _, ok := files[ManifestFile]; !ok {
		return fmt.Errorf("sealedexport: commitment missing %s", ManifestFile)
	}
	if _, ok := files[DirectoryFile]; !ok {
		return fmt.Errorf("sealedexport: commitment missing %s", DirectoryFile)
	}
	for i, id := range c.Members {
		if id == "" {
			return errors.New("sealedexport: empty member ID in commitment")
		}
		if i > 0 && id <= c.Members[i-1] {
			return fmt.Errorf("sealedexport: committed members not strictly sorted at %q", id)
		}
		mf := MemberFile(id)
		if _, ok := files[mf]; !ok {
			return fmt.Errorf("sealedexport: commitment missing member file %s", mf)
		}
		if _, ok := c.Chains.Accounts[id]; !ok {
			return fmt.Errorf("sealedexport: commitment missing account chains for member %q", id)
		}
	}
	usedCalFiles := make(map[string]bool, len(c.Calendars))
	for i, cal := range c.Calendars {
		if cal.ID == "" {
			return errors.New("sealedexport: empty calendar ID in commitment")
		}
		if i > 0 && cal.ID <= c.Calendars[i-1].ID {
			return fmt.Errorf("sealedexport: committed calendars not strictly sorted at %q", cal.ID)
		}
		if !strings.HasPrefix(cal.File, CalendarsDir+"/") {
			return fmt.Errorf("sealedexport: committed calendar %q file %q outside %s", cal.ID, cal.File, CalendarsDir)
		}
		if _, ok := files[cal.File]; !ok {
			return fmt.Errorf("sealedexport: committed calendar %q file %q not in files list", cal.ID, cal.File)
		}
		if usedCalFiles[strings.ToLower(cal.File)] {
			return fmt.Errorf("sealedexport: duplicate calendar file %q in commitment", cal.File)
		}
		usedCalFiles[strings.ToLower(cal.File)] = true
		for _, pf := range cal.ObjectFiles {
			if !strings.HasPrefix(pf, CalendarsDir+"/") {
				return fmt.Errorf("sealedexport: committed chunk %q outside %s", pf, CalendarsDir)
			}
			if _, ok := files[pf]; !ok {
				return fmt.Errorf("sealedexport: committed chunk %q not in files list", pf)
			}
			if usedCalFiles[strings.ToLower(pf)] {
				return fmt.Errorf("sealedexport: duplicate chunk file %q in commitment", pf)
			}
			usedCalFiles[strings.ToLower(pf)] = true
		}
		if err := validateHeads("calendar grant "+cal.ID, cal.GrantHeads); err != nil {
			return err
		}
		if err := validateHeads("calendar key "+cal.ID, cal.KeyHeads); err != nil {
			return err
		}
	}
	if err := validateHeads("org-root", c.Chains.OrgRootHeads); err != nil {
		return err
	}
	for id, ac := range c.Chains.Accounts {
		if id == "" {
			return errors.New("sealedexport: empty account ID in commitment chains")
		}
		if err := validateHeads("account bundle "+id, ac.BundleHeads); err != nil {
			return err
		}
		if err := validateHeads("account device "+id, ac.DeviceHeads); err != nil {
			return err
		}
		if err := validateHeads("account slot "+id, ac.SlotHeads); err != nil {
			return err
		}
	}
	for id, gc := range c.Chains.Groups {
		if id == "" {
			return errors.New("sealedexport: empty group ID in commitment chains")
		}
		if err := validateHeads("group roster "+id, gc.RosterHeads); err != nil {
			return err
		}
		if err := validateHeads("group key "+id, gc.KeyHeads); err != nil {
			return err
		}
	}
	return nil
}

// SignCommitment validates c, binds KeyID to priv, and populates Signature with a hybridsig.
func SignCommitment(c *Commitment, priv *hybridsig.PrivateKey) error {
	if c == nil || priv == nil {
		return errors.New("sealedexport: commitment and signing key are required")
	}
	c.Format = Format
	c.ExportedAt = c.ExportedAt.UTC().Truncate(0)
	c.KeyID = priv.Public().ID()
	if err := ValidateCommitment(c); err != nil {
		return err
	}
	sig, err := priv.Sign(CommitmentLabel, c.signingPayload())
	if err != nil {
		return fmt.Errorf("sealedexport: sign commitment: %w", err)
	}
	c.Signature = sig
	return nil
}

// VerifyCommitment validates c and verifies its hybridsig signature against pub.
func VerifyCommitment(c *Commitment, pub *hybridsig.PublicKey) error {
	if c == nil || pub == nil {
		return errors.New("sealedexport: commitment and export public key are required")
	}
	if err := ValidateCommitment(c); err != nil {
		return err
	}
	if c.KeyID != pub.ID() {
		return fmt.Errorf("sealedexport: commitment signed by key %q, expected %q", c.KeyID, pub.ID())
	}
	if err := pub.Verify(CommitmentLabel, c.signingPayload(), c.Signature); err != nil {
		return fmt.Errorf("sealedexport: commitment signature invalid: %w", err)
	}
	return nil
}

// signingPayload returns the canonical length-prefixed encoding signed under CommitmentLabel.
func (c *Commitment) signingPayload() []byte {
	var b []byte
	b = appendStr(b, c.Format)
	b = appendStr(b, c.OrgID)
	b = appendStr(b, c.ExportedAt.UTC().Format(time.RFC3339Nano))
	b = appendStr(b, c.KeyID)

	b = appendU64(b, uint64(len(c.Files)))
	for _, f := range c.Files {
		b = appendStr(b, f.Path)
		b = appendU64(b, uint64(f.Size))
		b = appendStr(b, f.SHA256)
	}
	b = appendStrs(b, c.Members)

	b = appendU64(b, uint64(len(c.Calendars)))
	for _, cal := range c.Calendars {
		b = appendStr(b, cal.ID)
		b = appendStr(b, cal.File)
		b = appendStrs(b, cal.ObjectFiles)
		b = appendStrs(b, cal.GrantHeads)
		b = appendStrs(b, cal.KeyHeads)
	}

	b = appendStrs(b, c.Chains.OrgRootHeads)

	acctIDs := make([]string, 0, len(c.Chains.Accounts))
	for id := range c.Chains.Accounts {
		acctIDs = append(acctIDs, id)
	}
	sort.Strings(acctIDs)
	b = appendU64(b, uint64(len(acctIDs)))
	for _, id := range acctIDs {
		ac := c.Chains.Accounts[id]
		b = appendStr(b, id)
		b = appendStrs(b, ac.BundleHeads)
		b = appendStrs(b, ac.DeviceHeads)
		b = appendStrs(b, ac.SlotHeads)
	}

	grpIDs := make([]string, 0, len(c.Chains.Groups))
	for id := range c.Chains.Groups {
		grpIDs = append(grpIDs, id)
	}
	sort.Strings(grpIDs)
	b = appendU64(b, uint64(len(grpIDs)))
	for _, id := range grpIDs {
		gc := c.Chains.Groups[id]
		b = appendStr(b, id)
		b = appendStrs(b, gc.RosterHeads)
		b = appendStrs(b, gc.KeyHeads)
	}
	return b
}

// HashFile computes the exact byte size and lowercase hex SHA-256 of a regular file in root.
func HashFile(root *os.Root, rel string) (int64, string, error) {
	f, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return 0, "", fmt.Errorf("sealedexport: %q is not a regular file", rel)
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func appendU64(dst []byte, v uint64) []byte {
	return binary.BigEndian.AppendUint64(dst, v)
}

func appendStr(dst []byte, s string) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(s)))
	return append(dst, s...)
}

func appendStrs(dst []byte, ss []string) []byte {
	dst = appendU64(dst, uint64(len(ss)))
	for _, s := range ss {
		dst = appendStr(dst, s)
	}
	return dst
}

func isCleanArchivePath(p string) bool {
	if p == "" || p == "." || strings.Contains(p, "\\") || !filepath.IsLocal(p) {
		return false
	}
	return path.Clean(p) == p
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func validateHeads(label string, heads []string) error {
	for i, h := range heads {
		if !isHex64(h) {
			return fmt.Errorf("sealedexport: invalid head hash in %s", label)
		}
		if i > 0 && h <= heads[i-1] {
			return fmt.Errorf("sealedexport: head hashes not strictly sorted in %s", label)
		}
	}
	return nil
}
