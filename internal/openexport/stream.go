package openexport

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"time"

	ck "github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
)

const (
	// Conservative per-keypair memory estimate covering X-Wing/AES key material and map entry overhead.
	keyPairMemBytes int64 = 4096
	// Maximum JSON nesting depth allowed when skipping unknown fields in manifest.json.
	maxSkipJSONDepth = 64
)

// memLease tracks live memory charged to a budget so temporary or phase-scoped structures release
// their exact charge on every return path without leaking or underflowing.
type memLease struct {
	b    *budget
	used int64
}

func (m *memLease) add(n int64) error {
	if n <= 0 {
		return nil
	}
	if err := m.b.addMemory(n); err != nil {
		return err
	}
	m.used += n
	return nil
}

func (m *memLease) release(n int64) {
	if n <= 0 || m.used <= 0 {
		return
	}
	if n > m.used {
		n = m.used
	}
	m.b.releaseMemory(n)
	m.used -= n
}

func (m *memLease) releaseAll() {
	if m.used > 0 {
		m.b.releaseMemory(m.used)
		m.used = 0
	}
}

func (m *memLease) transfer(dst *memLease) {
	if m.used <= 0 {
		return
	}
	dst.used += m.used
	m.used = 0
}

// tokenBoundedReader prevents json.Decoder from buffering a single oversized token (such as a
// multi-megabyte base64 string) beyond the remaining MaxMemoryBytes budget before returning.
type tokenBoundedReader struct {
	r     io.Reader
	b     *budget
	read  int64
	limit int64
}

func newTokenBoundedReader(r io.Reader, b *budget) *tokenBoundedReader {
	tr := &tokenBoundedReader{r: r, b: b}
	tr.limit = tr.maxTokenAdvance()
	return tr
}

func (tr *tokenBoundedReader) maxTokenAdvance() int64 {
	rem := tr.b.remainingMemory()
	const base = int64(8192)
	if rem <= 0 {
		return base
	}
	halfMax := tr.b.limits.MaxFileBytes / 2
	if halfMax > 0 && rem > halfMax {
		return tr.b.limits.MaxFileBytes + base
	}
	return rem*2 + base
}

func (tr *tokenBoundedReader) allow(dec *json.Decoder) {
	tr.limit = dec.InputOffset() + tr.maxTokenAdvance()
}

func (tr *tokenBoundedReader) Read(p []byte) (int, error) {
	if tr.read >= tr.limit {
		return 0, fmt.Errorf("%w: JSON token exceeds archive memory limit of %d bytes", ErrLimitExceeded, tr.b.limits.MaxMemoryBytes)
	}
	avail := tr.limit - tr.read
	if int64(len(p)) > avail {
		p = p[:avail]
	}
	n, err := tr.r.Read(p)
	tr.read += int64(n)
	return n, err
}

func streamMore(dec *json.Decoder, tr *tokenBoundedReader) bool {
	tr.allow(dec)
	return dec.More()
}

func readStreamToken(dec *json.Decoder, tr *tokenBoundedReader) (json.Token, error) {
	tr.allow(dec)
	return dec.Token()
}

func expectStreamDelim(dec *json.Decoder, tr *tokenBoundedReader, want json.Delim) error {
	tok, err := readStreamToken(dec, tr)
	if err != nil {
		return err
	}
	if d, ok := tok.(json.Delim); !ok || d != want {
		return fmt.Errorf("expected %q, got %v", want, tok)
	}
	return nil
}

func readStreamKey(dec *json.Decoder, tr *tokenBoundedReader, seen map[string]bool) (string, error) {
	tok, err := readStreamToken(dec, tr)
	if err != nil {
		return "", err
	}
	key, ok := tok.(string)
	if !ok {
		return "", fmt.Errorf("expected string key, got %T", tok)
	}
	if seen != nil {
		if seen[key] {
			return "", fmt.Errorf("duplicate JSON key %q", key)
		}
		seen[key] = true
	}
	return key, nil
}

func readStreamString(dec *json.Decoder, tr *tokenBoundedReader, lease *memLease) (string, error) {
	tok, err := readStreamToken(dec, tr)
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
	if lease != nil {
		if err := lease.add(int64(len(s)) + 16); err != nil {
			return "", err
		}
	}
	return s, nil
}

func readStreamBase64(dec *json.Decoder, tr *tokenBoundedReader, lease *memLease) ([]byte, error) {
	tok, err := readStreamToken(dec, tr)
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
	decodedMax := int64(base64.StdEncoding.DecodedLen(len(s)))
	if lease != nil && decodedMax > lease.b.remainingMemory() {
		return nil, fmt.Errorf("%w: archive decoded memory exceeds %d bytes", ErrLimitExceeded, lease.b.limits.MaxMemoryBytes)
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	if lease != nil {
		if err := lease.add(int64(len(raw)) + 24); err != nil {
			return nil, err
		}
	}
	return raw, nil
}

func readStreamUint64(dec *json.Decoder, tr *tokenBoundedReader) (uint64, error) {
	tok, err := readStreamToken(dec, tr)
	if err != nil {
		return 0, err
	}
	if tok == nil {
		return 0, nil
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, fmt.Errorf("expected integer, got %T", tok)
	}
	return strconv.ParseUint(string(num), 10, 64)
}

func readStreamBool(dec *json.Decoder, tr *tokenBoundedReader) (bool, error) {
	tok, err := readStreamToken(dec, tr)
	if err != nil {
		return false, err
	}
	if tok == nil {
		return false, nil
	}
	v, ok := tok.(bool)
	if !ok {
		return false, fmt.Errorf("expected boolean, got %T", tok)
	}
	return v, nil
}

func readStreamBytesSlice(dec *json.Decoder, tr *tokenBoundedReader, lease *memLease) ([][]byte, error) {
	tok, err := readStreamToken(dec, tr)
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, fmt.Errorf("expected JSON array, got %v", tok)
	}
	var out [][]byte
	for streamMore(dec, tr) {
		item, err := readStreamBase64(dec, tr, lease)
		if err != nil {
			return nil, err
		}
		if lease != nil {
			if err := lease.add(24); err != nil {
				return nil, err
			}
		}
		out = append(out, item)
	}
	if err := expectStreamDelim(dec, tr, ']'); err != nil {
		return nil, err
	}
	return out, nil
}

func readStreamStringSlice(dec *json.Decoder, tr *tokenBoundedReader, lease *memLease, maxEntries int, label string) ([]string, error) {
	tok, err := readStreamToken(dec, tr)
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
	for streamMore(dec, tr) {
		if maxEntries > 0 && len(out) >= maxEntries {
			return nil, fmt.Errorf("%w: %s exceeds limit of %d", ErrLimitExceeded, label, maxEntries)
		}
		s, err := readStreamString(dec, tr, lease)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	if err := expectStreamDelim(dec, tr, ']'); err != nil {
		return nil, err
	}
	return out, nil
}

func skipStreamJSONValue(dec *json.Decoder, tr *tokenBoundedReader, depth int) error {
	if depth > maxSkipJSONDepth {
		return errors.New("JSON nesting depth exceeded")
	}
	tok, err := readStreamToken(dec, tr)
	if err != nil {
		return err
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch d {
	case '{':
		for streamMore(dec, tr) {
			if _, err := readStreamKey(dec, tr, nil); err != nil {
				return err
			}
			if err := skipStreamJSONValue(dec, tr, depth+1); err != nil {
				return err
			}
		}
		return expectStreamDelim(dec, tr, '}')
	case '[':
		for streamMore(dec, tr) {
			if err := skipStreamJSONValue(dec, tr, depth+1); err != nil {
				return err
			}
		}
		return expectStreamDelim(dec, tr, ']')
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", d)
	}
}

func verifyStreamEOF(dec *json.Decoder, tr *tokenBoundedReader, file string) error {
	if _, err := readStreamToken(dec, tr); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("openexport: unexpected trailing JSON data in %s", file)
		}
		return fmt.Errorf("openexport: %s: %w", file, err)
	}
	return nil
}

func recordMem(r ck.Record) int64 { return r.MemBytes() }

func acceptedMapMem(m map[[32]byte]ck.Record) int64 {
	var n int64 = 64
	for _, r := range m {
		n += 64 + recordMem(r)
	}
	return n
}

func bundleChainMem(bc *ck.BundleChain) int64 {
	if bc == nil {
		return 0
	}
	return acceptedMapMem(bc.Accepted) + int64(len(bc.Heads))*32 + int64(len(bc.Refused))*96 + int64(len(bc.Identities))*128 + 128
}

func deviceChainMem(dc *ck.DeviceChain) int64 {
	if dc == nil {
		return 0
	}
	return acceptedMapMem(dc.Accepted) + int64(len(dc.Heads))*32 + int64(len(dc.Refused))*96 + int64(len(dc.Known))*256 + 128
}

func slotChainMem(sc *ck.SlotChain) int64 {
	if sc == nil {
		return 0
	}
	return acceptedMapMem(sc.Accepted) + int64(len(sc.Heads))*32 + int64(len(sc.Refused))*96 + int64(len(sc.Slots))*128 + 128
}

func keyChainMem(kc *ck.KeyChain) int64 {
	if kc == nil {
		return 0
	}
	return acceptedMapMem(kc.Accepted) + int64(len(kc.Heads))*32 + int64(len(kc.Refused))*96 + int64(len(kc.Versions))*64 + int64(len(kc.Wraps))*128 + 128
}

// readAndVerifyManifest stream-decodes manifest.json under MaxMemoryBytes, verifies it against the
// signed commitment, releases all transient manifest memory, and returns the ordered sealed
// calendar IDs.
func readAndVerifyManifest(root *os.Root, committed map[string]sealedexport.CommittedFile, verified map[string]bool, b *budget, commit *sealedexport.Commitment) ([]string, error) {
	r, cleanup, err := stageVerifiedCommittedFile(root, committed, verified, b, sealedexport.ManifestFile)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	lease := memLease{b: b}
	defer lease.releaseAll()

	tr := newTokenBoundedReader(r, b)
	dec := json.NewDecoder(tr)
	dec.UseNumber()

	if err := expectStreamDelim(dec, tr, '{'); err != nil {
		return nil, fmt.Errorf("openexport: %s: %w", sealedexport.ManifestFile, err)
	}
	var man manifest
	for streamMore(dec, tr) {
		k, err := readStreamKey(dec, tr, nil)
		if err != nil {
			return nil, fmt.Errorf("openexport: %s: %w", sealedexport.ManifestFile, err)
		}
		switch k {
		case "format":
			man.Format, err = readStreamString(dec, tr, &lease)
		case "org_id":
			man.OrgID, err = readStreamString(dec, tr, &lease)
		case "exported_at":
			var s string
			s, err = readStreamString(dec, tr, &lease)
			if err == nil && s != "" {
				man.ExportedAt, err = time.Parse(time.RFC3339Nano, s)
			}
		case "notice":
			man.Notice, err = readStreamString(dec, tr, &lease)
		case "members":
			man.Members, err = readStreamStringSlice(dec, tr, &lease, b.limits.MaxMembers, "manifest members")
		case "calendars":
			man.Calendars, err = decodeManifestCalendarsStream(dec, tr, &lease, b.limits.MaxCalendars)
		default:
			err = skipStreamJSONValue(dec, tr, 0)
		}
		if err != nil {
			return nil, fmt.Errorf("openexport: %s: %w", sealedexport.ManifestFile, err)
		}
	}
	if err := expectStreamDelim(dec, tr, '}'); err != nil {
		return nil, fmt.Errorf("openexport: %s: %w", sealedexport.ManifestFile, err)
	}
	if err := verifyStreamEOF(dec, tr, sealedexport.ManifestFile); err != nil {
		return nil, err
	}
	if err := verifyManifest(&man, commit, committed, b.limits); err != nil {
		return nil, err
	}
	order := make([]string, 0, len(man.Calendars))
	for _, c := range man.Calendars {
		if c.Sealed {
			order = append(order, c.ID)
		}
	}
	return order, nil
}

func decodeManifestCalendarsStream(dec *json.Decoder, tr *tokenBoundedReader, lease *memLease, maxCals int) ([]manifestCalendar, error) {
	tok, err := readStreamToken(dec, tr)
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, errors.New("expected JSON array for calendars")
	}
	var out []manifestCalendar
	for streamMore(dec, tr) {
		if len(out) >= maxCals {
			return nil, fmt.Errorf("%w: manifest lists more than %d calendars", ErrLimitExceeded, maxCals)
		}
		if err := lease.add(96); err != nil {
			return nil, err
		}
		if err := expectStreamDelim(dec, tr, '{'); err != nil {
			return nil, err
		}
		var mc manifestCalendar
		for streamMore(dec, tr) {
			k, err := readStreamKey(dec, tr, nil)
			if err != nil {
				return nil, err
			}
			switch k {
			case "id":
				mc.ID, err = readStreamString(dec, tr, lease)
			case "file":
				mc.File, err = readStreamString(dec, tr, lease)
			case "sealed":
				mc.Sealed, err = readStreamBool(dec, tr)
			case "plaintext_file":
				mc.PlaintextFile, err = readStreamString(dec, tr, lease)
			case "unmerged":
				tok, err = readStreamToken(dec, tr)
				if err == nil && tok != nil {
					if d, ok := tok.(json.Delim); !ok || d != '[' {
						err = errors.New("expected JSON array for unmerged")
					} else {
						for streamMore(dec, tr) {
							if err = skipStreamJSONValue(dec, tr, 0); err != nil {
								break
							}
							if len(mc.Unmerged) == 0 {
								mc.Unmerged = append(mc.Unmerged, struct {
									File string `json:"file"`
									Name string `json:"name"`
								}{})
							}
						}
						if err == nil {
							err = expectStreamDelim(dec, tr, ']')
						}
					}
				}
			default:
				err = skipStreamJSONValue(dec, tr, 0)
			}
			if err != nil {
				return nil, err
			}
		}
		if err := expectStreamDelim(dec, tr, '}'); err != nil {
			return nil, err
		}
		out = append(out, mc)
	}
	if err := expectStreamDelim(dec, tr, ']'); err != nil {
		return nil, err
	}
	return out, nil
}

// loadArchiveStream stream-decodes directory.json under MaxMemoryBytes, verifying each account and
// group chain incrementally and dropping raw record bytes immediately after verification so live
// memory only retains the verified chains actually needed by later phases.
func loadArchiveStream(root *os.Root, committed map[string]sealedexport.CommittedFile, verified map[string]bool, b *budget, orgID string, committedChains sealedexport.CommittedOrgChains) (*archive, error) {
	r, cleanup, err := stageVerifiedCommittedFile(root, committed, verified, b, sealedexport.DirectoryFile)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	a := &archive{
		org:          orgID,
		dir:          make(ck.Directory, len(committedChains.Accounts)),
		slots:        make(map[string]*ck.SlotChain, len(committedChains.Accounts)),
		rosters:      make(map[string]*ck.AuthChain, len(committedChains.Groups)),
		grpKeys:      make(map[string]*ck.KeyChain, len(committedChains.Groups)),
		dirLease:     memLease{b: b},
		slotsLease:   memLease{b: b},
		grpKeysLease: memLease{b: b},
	}
	okReturn := false
	defer func() {
		if !okReturn {
			a.releaseAll()
		}
	}()

	rawLease := memLease{b: b}
	defer rawLease.releaseAll()

	tr := newTokenBoundedReader(r, b)
	dec := json.NewDecoder(tr)
	dec.UseNumber()

	if err := expectStreamDelim(dec, tr, '{'); err != nil {
		return nil, fmt.Errorf("openexport: %s: %w", sealedexport.DirectoryFile, err)
	}

	var (
		gotOrgID        string
		seenOrgID       bool
		seenOrgRoot     bool
		seenAccounts    bool
		verifiedOrgRoot bool
		verifiedGroups  int
		rawOrgRoot      [][]byte
		rawOrgRootMem   int64
		deferredGroups  map[string]sealedexport.GroupChains
		deferredGrpMem  map[string]int64
	)

	verifyOrgRootNow := func() error {
		if verifiedOrgRoot {
			return nil
		}
		if len(rawOrgRoot) > 0 {
			rRecs, err := decodeRecords("org-root", rawOrgRoot)
			if err != nil {
				return err
			}
			a.root = ck.VerifyOrgRoot(a.org, a.dir, nil, rRecs)
			if err := checkHeads("org-root", a.root.Heads, committedChains.OrgRootHeads); err != nil {
				return err
			}
			if err := a.dirLease.add(a.root.RetainedBytes()); err != nil {
				return err
			}
		} else if len(committedChains.OrgRootHeads) > 0 {
			return errors.New("openexport: org-root chain missing from directory")
		}
		rawOrgRoot = nil
		rawLease.release(rawOrgRootMem)
		rawOrgRootMem = 0
		verifiedOrgRoot = true
		return nil
	}

	verifyOneGroup := func(id string, g sealedexport.GroupChains, want sealedexport.CommittedGroupChains) error {
		rRecs, err := decodeRecords("roster "+id, g.Roster)
		if err != nil {
			return err
		}
		kRecs, err := decodeRecords("group "+id, g.Key)
		if err != nil {
			return err
		}
		var rc *ck.AuthChain
		if len(rRecs) > 0 {
			rc = ck.VerifyRoster(a.org, id, a.dir, a.root, rRecs)
			if err := checkHeads("roster "+id, rc.Heads, want.RosterHeads); err != nil {
				return err
			}
			if err := a.dirLease.add(rc.RetainedBytes() + int64(len(id)) + 64); err != nil {
				return err
			}
			a.rosters[id] = rc
		} else if len(want.RosterHeads) > 0 {
			return fmt.Errorf("openexport: roster chain for group %q missing from directory", id)
		}
		if len(kRecs) > 0 {
			gkc := ck.VerifyKeyChain(a.org, ck.KeyChainIn{Scope: "group", ID: id, Dir: a.dir, Authority: rc}, kRecs)
			if err := checkHeads("group "+id, gkc.Heads, want.KeyHeads); err != nil {
				return err
			}
			if err := a.grpKeysLease.add(keyChainMem(gkc) + int64(len(id)) + 64); err != nil {
				return err
			}
			a.grpKeys[id] = gkc
		} else if len(want.KeyHeads) > 0 {
			return fmt.Errorf("openexport: key chain for group %q missing from directory", id)
		}
		verifiedGroups++
		return nil
	}

	seen := map[string]bool{}
	for streamMore(dec, tr) {
		k, err := readStreamKey(dec, tr, seen)
		if err != nil {
			return nil, fmt.Errorf("openexport: %s: %w", sealedexport.DirectoryFile, err)
		}
		switch k {
		case "org_id":
			s, err := readStreamString(dec, tr, &rawLease)
			if err != nil {
				return nil, fmt.Errorf("openexport: %s: %w", sealedexport.DirectoryFile, err)
			}
			gotOrgID = s
			seenOrgID = true
			if gotOrgID != orgID {
				return nil, fmt.Errorf("openexport: directory org_id %q does not match commitment %q", gotOrgID, orgID)
			}
		case "org_root":
			before := rawLease.used
			recs, err := readStreamBytesSlice(dec, tr, &rawLease)
			if err != nil {
				return nil, fmt.Errorf("openexport: %s: %w", sealedexport.DirectoryFile, err)
			}
			rawOrgRoot = recs
			rawOrgRootMem = rawLease.used - before
			seenOrgRoot = true
			if verifiedOrgRoot && len(recs) > 0 {
				verifiedOrgRoot = false
			}
		case "accounts":
			tok, err := readStreamToken(dec, tr)
			if err != nil {
				return nil, fmt.Errorf("openexport: %s: %w", sealedexport.DirectoryFile, err)
			}
			if tok == nil {
				seenAccounts = true
				continue
			}
			if d, ok := tok.(json.Delim); !ok || d != '{' {
				return nil, fmt.Errorf("openexport: %s: expected JSON object for accounts", sealedexport.DirectoryFile)
			}
			acctSeen := map[string]bool{}
			for streamMore(dec, tr) {
				id, err := readStreamKey(dec, tr, acctSeen)
				if err != nil {
					return nil, fmt.Errorf("openexport: %s: %w", sealedexport.DirectoryFile, err)
				}
				want, ok := committedChains.Accounts[id]
				if !ok {
					return nil, fmt.Errorf("openexport: directory account %q is not in signed commitment", id)
				}
				ac, acctLease, err := decodeAccountChainsStream(dec, tr, b)
				if err != nil {
					return nil, fmt.Errorf("openexport: %s: %w", sealedexport.DirectoryFile, err)
				}
				verr := func() error {
					defer acctLease.releaseAll()
					bRecs, err := decodeRecords("bundle "+id, ac.Bundle)
					if err != nil {
						return err
					}
					dRecs, err := decodeRecords("device "+id, ac.Device)
					if err != nil {
						return err
					}
					sRecs, err := decodeRecords("slot "+id, ac.Slot)
					if err != nil {
						return err
					}
					bc := ck.VerifyBundles(a.org, id, bRecs)
					dc := ck.VerifyDeviceChain(a.org, id, bc.Identities, dRecs)
					sc := ck.VerifySlotChain(a.org, id, bc.Identities, dc, sRecs)
					if err := checkHeads("bundle "+id, bc.Heads, want.BundleHeads); err != nil {
						return err
					}
					if err := checkHeads("device "+id, dc.Heads, want.DeviceHeads); err != nil {
						return err
					}
					if err := checkHeads("slot "+id, sc.Heads, want.SlotHeads); err != nil {
						return err
					}
					if err := a.dirLease.add(bundleChainMem(bc) + deviceChainMem(dc) + int64(len(id)) + 128); err != nil {
						return err
					}
					if err := a.slotsLease.add(slotChainMem(sc) + int64(len(id)) + 64); err != nil {
						return err
					}
					a.dir[id] = &ck.Account{Bundles: bc, Devices: dc}
					a.slots[id] = sc
					return nil
				}()
				if verr != nil {
					return nil, verr
				}
			}
			if err := expectStreamDelim(dec, tr, '}'); err != nil {
				return nil, fmt.Errorf("openexport: %s: %w", sealedexport.DirectoryFile, err)
			}
			seenAccounts = true
		case "groups":
			tok, err := readStreamToken(dec, tr)
			if err != nil {
				return nil, fmt.Errorf("openexport: %s: %w", sealedexport.DirectoryFile, err)
			}
			if tok == nil {
				continue
			}
			if d, ok := tok.(json.Delim); !ok || d != '{' {
				return nil, fmt.Errorf("openexport: %s: expected JSON object for groups", sealedexport.DirectoryFile)
			}
			canVerifyInline := seenAccounts && len(a.dir) == len(committedChains.Accounts) && (seenOrgRoot || len(committedChains.OrgRootHeads) == 0)
			if canVerifyInline {
				if err := verifyOrgRootNow(); err != nil {
					return nil, err
				}
			}
			grpSeen := map[string]bool{}
			for streamMore(dec, tr) {
				id, err := readStreamKey(dec, tr, grpSeen)
				if err != nil {
					return nil, fmt.Errorf("openexport: %s: %w", sealedexport.DirectoryFile, err)
				}
				want, ok := committedChains.Groups[id]
				if !ok {
					return nil, fmt.Errorf("openexport: directory group %q is not in signed commitment", id)
				}
				gc, grpLease, err := decodeGroupChainsStream(dec, tr, b)
				if err != nil {
					return nil, fmt.Errorf("openexport: %s: %w", sealedexport.DirectoryFile, err)
				}
				if canVerifyInline {
					verr := verifyOneGroup(id, gc, want)
					grpLease.releaseAll()
					if verr != nil {
						return nil, verr
					}
				} else {
					if deferredGroups == nil {
						deferredGroups = make(map[string]sealedexport.GroupChains, len(committedChains.Groups))
						deferredGrpMem = make(map[string]int64, len(committedChains.Groups))
					}
					if err := grpLease.add(int64(len(id)) + 64); err != nil {
						grpLease.releaseAll()
						return nil, err
					}
					deferredGrpMem[id] = grpLease.used
					grpLease.transfer(&rawLease)
					deferredGroups[id] = gc
				}
			}
			if err := expectStreamDelim(dec, tr, '}'); err != nil {
				return nil, fmt.Errorf("openexport: %s: %w", sealedexport.DirectoryFile, err)
			}
		default:
			return nil, fmt.Errorf("openexport: %s: unexpected JSON key %q", sealedexport.DirectoryFile, k)
		}
	}
	if err := expectStreamDelim(dec, tr, '}'); err != nil {
		return nil, fmt.Errorf("openexport: %s: %w", sealedexport.DirectoryFile, err)
	}
	if err := verifyStreamEOF(dec, tr, sealedexport.DirectoryFile); err != nil {
		return nil, err
	}
	if !seenOrgID || gotOrgID != orgID {
		return nil, fmt.Errorf("openexport: directory org_id %q does not match commitment %q", gotOrgID, orgID)
	}
	if len(a.dir) != len(committedChains.Accounts) {
		return nil, fmt.Errorf("openexport: directory has %d accounts, commitment has %d", len(a.dir), len(committedChains.Accounts))
	}
	if err := verifyOrgRootNow(); err != nil {
		return nil, err
	}
	for id, g := range deferredGroups {
		want := committedChains.Groups[id]
		if err := verifyOneGroup(id, g, want); err != nil {
			return nil, err
		}
		delete(deferredGroups, id)
		rawLease.release(deferredGrpMem[id])
		delete(deferredGrpMem, id)
	}
	if verifiedGroups != len(committedChains.Groups) {
		return nil, fmt.Errorf("openexport: directory has %d groups, commitment has %d", verifiedGroups, len(committedChains.Groups))
	}

	okReturn = true
	return a, nil
}

func decodeAccountChainsStream(dec *json.Decoder, tr *tokenBoundedReader, b *budget) (sealedexport.AccountChains, memLease, error) {
	lease := memLease{b: b}
	var ac sealedexport.AccountChains
	if err := expectStreamDelim(dec, tr, '{'); err != nil {
		return ac, lease, err
	}
	seen := map[string]bool{}
	for streamMore(dec, tr) {
		k, err := readStreamKey(dec, tr, seen)
		if err != nil {
			lease.releaseAll()
			return ac, lease, err
		}
		switch k {
		case "bundle":
			ac.Bundle, err = readStreamBytesSlice(dec, tr, &lease)
		case "device":
			ac.Device, err = readStreamBytesSlice(dec, tr, &lease)
		case "slot":
			ac.Slot, err = readStreamBytesSlice(dec, tr, &lease)
		default:
			lease.releaseAll()
			return ac, lease, fmt.Errorf("unexpected JSON key %q in account chains", k)
		}
		if err != nil {
			lease.releaseAll()
			return ac, lease, err
		}
	}
	if err := expectStreamDelim(dec, tr, '}'); err != nil {
		lease.releaseAll()
		return ac, lease, err
	}
	return ac, lease, nil
}

func decodeGroupChainsStream(dec *json.Decoder, tr *tokenBoundedReader, b *budget) (sealedexport.GroupChains, memLease, error) {
	lease := memLease{b: b}
	var gc sealedexport.GroupChains
	if err := expectStreamDelim(dec, tr, '{'); err != nil {
		return gc, lease, err
	}
	seen := map[string]bool{}
	for streamMore(dec, tr) {
		k, err := readStreamKey(dec, tr, seen)
		if err != nil {
			lease.releaseAll()
			return gc, lease, err
		}
		switch k {
		case "roster":
			gc.Roster, err = readStreamBytesSlice(dec, tr, &lease)
		case "key":
			gc.Key, err = readStreamBytesSlice(dec, tr, &lease)
		default:
			lease.releaseAll()
			return gc, lease, fmt.Errorf("unexpected JSON key %q in group chains", k)
		}
		if err != nil {
			lease.releaseAll()
			return gc, lease, err
		}
	}
	if err := expectStreamDelim(dec, tr, '}'); err != nil {
		lease.releaseAll()
		return gc, lease, err
	}
	return gc, lease, nil
}

func decodeSlotStream(dec *json.Decoder, tr *tokenBoundedReader, lease *memLease) (sealedexport.Slot, error) {
	var s sealedexport.Slot
	if err := lease.add(160); err != nil {
		return s, err
	}
	if err := expectStreamDelim(dec, tr, '{'); err != nil {
		return s, err
	}
	seen := map[string]bool{}
	for streamMore(dec, tr) {
		k, err := readStreamKey(dec, tr, seen)
		if err != nil {
			return s, err
		}
		switch k {
		case "id":
			s.ID, err = readStreamString(dec, tr, lease)
		case "kind":
			s.Kind, err = readStreamString(dec, tr, lease)
		case "wrapped":
			s.Wrapped, err = readStreamBase64(dec, tr, lease)
		case "public_key":
			s.PublicKey, err = readStreamBase64(dec, tr, lease)
		case "account_wrap":
			s.AccountWrap, err = readStreamBase64(dec, tr, lease)
		case "account_key_version":
			s.AccountKeyVersion, err = readStreamUint64(dec, tr)
		case "account_wrap_record":
			s.AccountWrapRecord, err = readStreamBase64(dec, tr, lease)
		default:
			return s, fmt.Errorf("unexpected JSON key %q in slot", k)
		}
		if err != nil {
			return s, err
		}
	}
	if err := expectStreamDelim(dec, tr, '}'); err != nil {
		return s, err
	}
	return s, nil
}

func decodePreviousKeyStream(dec *json.Decoder, tr *tokenBoundedReader, lease *memLease) (sealedexport.PreviousKey, error) {
	var p sealedexport.PreviousKey
	if err := lease.add(80); err != nil {
		return p, err
	}
	if err := expectStreamDelim(dec, tr, '{'); err != nil {
		return p, err
	}
	seen := map[string]bool{}
	for streamMore(dec, tr) {
		k, err := readStreamKey(dec, tr, seen)
		if err != nil {
			return p, err
		}
		switch k {
		case "key_version":
			p.KeyVersion, err = readStreamUint64(dec, tr)
		case "sealed":
			p.Sealed, err = readStreamBase64(dec, tr, lease)
		case "record":
			p.Record, err = readStreamBase64(dec, tr, lease)
		default:
			return p, fmt.Errorf("unexpected JSON key %q in previous_key", k)
		}
		if err != nil {
			return p, err
		}
	}
	if err := expectStreamDelim(dec, tr, '}'); err != nil {
		return p, err
	}
	return p, nil
}

func decodeWrapStream(dec *json.Decoder, tr *tokenBoundedReader, lease *memLease) (sealedexport.Wrap, error) {
	var w sealedexport.Wrap
	if err := lease.add(112); err != nil {
		return w, err
	}
	if err := expectStreamDelim(dec, tr, '{'); err != nil {
		return w, err
	}
	seen := map[string]bool{}
	for streamMore(dec, tr) {
		k, err := readStreamKey(dec, tr, seen)
		if err != nil {
			return w, err
		}
		switch k {
		case "scope_id":
			w.ScopeID, err = readStreamString(dec, tr, lease)
		case "holder":
			w.Holder, err = readStreamString(dec, tr, lease)
		case "version":
			w.Version, err = readStreamUint64(dec, tr)
		case "sealed":
			w.Sealed, err = readStreamBase64(dec, tr, lease)
		case "record":
			w.Record, err = readStreamBase64(dec, tr, lease)
		default:
			return w, fmt.Errorf("unexpected JSON key %q in wrap", k)
		}
		if err != nil {
			return w, err
		}
	}
	if err := expectStreamDelim(dec, tr, '}'); err != nil {
		return w, err
	}
	return w, nil
}

// streamAndReduceMember stages, stream-decodes, validates, and reduces one committed member file
// immediately under MaxMemoryBytes. Transient slots, previous keys, group wraps, and wraps for
// uncommitted calendars or unheld groups are validated and discarded on the fly; only opened keys
// and retained wraps for matched members remain charged in activeMember.lease.
// prevKeyIndexBytes is the memory charged per previous-key record while resolving.
const prevKeyIndexBytes = 64

// resolvePreviousKeys opens every older account key version reachable from keys through prev.
// Records are indexed once by the newer version they are sealed to and each key version is
// expanded once, so every record is decoded at most twice and tried at most once whatever order
// the archive lists them in. open returns a nil key when a record does not open.
func resolvePreviousKeys(prev []sealedexport.PreviousKey, keys map[uint64]*ck.KeyPair, lease *memLease,
	decode func([]byte) (ck.Record, error), open func(newer *ck.KeyPair, rec ck.Record, sealed []byte) (*ck.KeyPair, error)) error {
	if len(keys) == 0 || len(prev) == 0 {
		return nil
	}
	if err := lease.add(int64(len(prev)) * prevKeyIndexBytes); err != nil {
		return err
	}
	byNewer := make(map[uint64][]int, len(prev))
	for i, p := range prev {
		rec, err := decode(p.Record)
		if err != nil {
			return fmt.Errorf("openexport: malformed previous-key record: %w", err)
		}
		newer := rec.FieldInt("newer version")
		byNewer[newer] = append(byNewer[newer], i)
	}
	queue := make([]uint64, 0, len(keys))
	for v := range keys {
		queue = append(queue, v)
	}
	slices.Sort(queue)
	for len(queue) > 0 {
		v := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		for _, i := range byNewer[v] {
			rec, err := decode(prev[i].Record)
			if err != nil {
				return fmt.Errorf("openexport: malformed previous-key record: %w", err)
			}
			older := rec.FieldInt("older version")
			if keys[older] != nil {
				continue
			}
			k, err := open(keys[v], rec, prev[i].Sealed)
			if err != nil {
				return err
			}
			if k != nil {
				keys[older] = k
				queue = append(queue, older)
			}
		}
		delete(byNewer, v)
	}
	return nil
}

func (a *archive) streamAndReduceMember(root *os.Root, committed map[string]sealedexport.CommittedFile, verified map[string]bool, b *budget, commitCalByID map[string]sealedexport.CommittedCalendar, id string, secret []byte) (activeMember, bool, error) {
	file := sealedexport.MemberFile(id)
	r, cleanup, err := stageVerifiedCommittedFile(root, committed, verified, b, file)
	if err != nil {
		return activeMember{}, false, err
	}
	defer cleanup()

	acct := a.dir[id]
	if acct == nil {
		return activeMember{}, false, fmt.Errorf("openexport: member %s missing from directory", id)
	}
	sc := a.slots[id]

	tmpLease := memLease{b: b}
	defer tmpLease.releaseAll()
	prevLease := memLease{b: b}
	defer prevLease.releaseAll()
	memberLease := memLease{b: b}
	calWrapLease := memLease{b: b}
	viaWrapLease := memLease{b: b}

	matchedReturn := false
	defer func() {
		if !matchedReturn {
			calWrapLease.releaseAll()
			viaWrapLease.releaseAll()
			memberLease.releaseAll()
		}
	}()

	tr := newTokenBoundedReader(r, b)
	dec := json.NewDecoder(tr)
	dec.UseNumber()

	if err := expectStreamDelim(dec, tr, '{'); err != nil {
		return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
	}

	var (
		userID            string
		seenUserID        bool
		seenSlots         bool
		seenPrevKeys      bool
		seenGroupWraps    bool
		keys              = map[uint64]*ck.KeyPair{}
		groups            = map[string]map[uint64]*ck.KeyPair{}
		prevKeys          []sealedexport.PreviousKey
		pendingGroupWraps []sealedexport.Wrap
		calWraps          map[string][]sealedexport.Wrap
		calWrapMem        map[string]int64
		viaGroupWraps     map[string][]sealedexport.Wrap
		viaWrapItemMem    map[string][]int64
		viaWrapMem        map[string]int64
	)

	resolvePrevKeys := func() error {
		err := resolvePreviousKeys(prevKeys, keys, &prevLease, ck.DecodeRecord, func(newer *ck.KeyPair, rec ck.Record, sealed []byte) (*ck.KeyPair, error) {
			k, err := ck.OpenPreviousAccountV2(a.org, id, newer, rec, sealed, acct)
			if err != nil {
				return nil, nil
			}
			if err := memberLease.add(keyPairMemBytes); err != nil {
				return nil, err
			}
			return k, nil
		})
		prevKeys = nil
		prevLease.releaseAll()
		return err
	}

	tryOpenGroupWrap := func(w sealedexport.Wrap, rec ck.Record) (bool, error) {
		kc := a.grpKeys[w.ScopeID]
		if kc == nil {
			return false, nil
		}
		k, _, err := ck.OpenGroupKeyV2(a.org, w.ScopeID, kc, a.dir, keys, rec, w.Sealed)
		if err != nil {
			return false, nil
		}
		if groups[w.ScopeID] == nil {
			groups[w.ScopeID] = map[uint64]*ck.KeyPair{}
		}
		if groups[w.ScopeID][w.Version] == nil {
			if err := memberLease.add(keyPairMemBytes + int64(len(w.ScopeID)) + 64); err != nil {
				return false, err
			}
		}
		groups[w.ScopeID][w.Version] = k
		return true, nil
	}

	seen := map[string]bool{}
	for streamMore(dec, tr) {
		k, err := readStreamKey(dec, tr, seen)
		if err != nil {
			return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
		}
		switch k {
		case "user_id":
			strLease := memLease{b: b}
			s, err := readStreamString(dec, tr, &strLease)
			strLease.releaseAll()
			if err != nil {
				return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
			}
			userID = s
			seenUserID = true
			if userID != id {
				return activeMember{}, false, fmt.Errorf("openexport: member file of %s names %s", id, userID)
			}
		case "username", "email":
			strLease := memLease{b: b}
			_, err := readStreamString(dec, tr, &strLease)
			strLease.releaseAll()
			if err != nil {
				return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
			}
		case "slots":
			tok, err := readStreamToken(dec, tr)
			if err != nil {
				return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
			}
			if tok != nil {
				if d, ok := tok.(json.Delim); !ok || d != '[' {
					return activeMember{}, false, fmt.Errorf("openexport: %s: expected JSON array for slots", file)
				}
				slotIdx := 0
				for streamMore(dec, tr) {
					slotLease := memLease{b: b}
					s, err := decodeSlotStream(dec, tr, &slotLease)
					if err != nil {
						slotLease.releaseAll()
						return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
					}
					if s.Kind == string(ck.SlotRecovery) || len(s.AccountWrapRecord) > 0 {
						aw, err := ck.DecodeRecord(s.AccountWrapRecord)
						if err != nil {
							slotLease.releaseAll()
							return activeMember{}, false, fmt.Errorf("openexport: malformed slot %d account-wrap record for %s: %w", slotIdx, id, err)
						}
						if s.Kind == string(ck.SlotRecovery) {
							if slot, err := ck.OpenSlotV2(a.org, id, s.ID, ck.SlotRecovery, secret, s.Wrapped); err == nil {
								d, signed := sc.Slots[s.ID]
								signed = signed && d.Kind == s.Kind && bytes.Equal(d.PublicKey, s.PublicKey)
								if ak, err := ck.OpenAccountFromSlotV2(a.org, id, slot, ck.SlotRecovery, s.ID, aw, s.AccountWrap, signed, acct); err == nil {
									ver := aw.FieldInt("account key version")
									if keys[ver] == nil {
										if err := memberLease.add(keyPairMemBytes); err != nil {
											slotLease.releaseAll()
											return activeMember{}, false, err
										}
									}
									keys[ver] = ak
								}
							}
						}
					}
					slotLease.releaseAll()
					slotIdx++
				}
				if err := expectStreamDelim(dec, tr, ']'); err != nil {
					return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
				}
			}
			seenSlots = true
			if len(keys) > 0 && len(prevKeys) > 0 {
				if err := resolvePrevKeys(); err != nil {
					return activeMember{}, false, err
				}
			}
		case "previous_keys":
			tok, err := readStreamToken(dec, tr)
			if err != nil {
				return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
			}
			if tok != nil {
				if d, ok := tok.(json.Delim); !ok || d != '[' {
					return activeMember{}, false, fmt.Errorf("openexport: %s: expected JSON array for previous_keys", file)
				}
				idx := 0
				for streamMore(dec, tr) {
					itemLease := memLease{b: b}
					p, err := decodePreviousKeyStream(dec, tr, &itemLease)
					if err != nil {
						itemLease.releaseAll()
						return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
					}
					if _, err := ck.DecodeRecord(p.Record); err != nil {
						itemLease.releaseAll()
						return activeMember{}, false, fmt.Errorf("openexport: malformed previous-key record %d for %s: %w", idx, id, err)
					}
					if seenSlots && len(keys) == 0 {
						itemLease.releaseAll()
					} else {
						itemLease.transfer(&prevLease)
						prevKeys = append(prevKeys, p)
					}
					idx++
				}
				if err := expectStreamDelim(dec, tr, ']'); err != nil {
					return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
				}
			}
			seenPrevKeys = true
			if seenSlots && len(keys) > 0 && len(prevKeys) > 0 {
				if err := resolvePrevKeys(); err != nil {
					return activeMember{}, false, err
				}
			}
		case "group_wraps":
			tok, err := readStreamToken(dec, tr)
			if err != nil {
				return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
			}
			if tok != nil {
				if d, ok := tok.(json.Delim); !ok || d != '[' {
					return activeMember{}, false, fmt.Errorf("openexport: %s: expected JSON array for group_wraps", file)
				}
				idx := 0
				for streamMore(dec, tr) {
					itemLease := memLease{b: b}
					w, err := decodeWrapStream(dec, tr, &itemLease)
					if err != nil {
						itemLease.releaseAll()
						return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
					}
					rec, err := ck.DecodeRecord(w.Record)
					if err != nil {
						itemLease.releaseAll()
						return activeMember{}, false, fmt.Errorf("openexport: malformed group wrap record %d for %s: %w", idx, id, err)
					}
					switch {
					case seenSlots && len(keys) == 0:
						itemLease.releaseAll()
					case seenSlots && len(keys) > 0:
						opened, err := tryOpenGroupWrap(w, rec)
						if err != nil {
							itemLease.releaseAll()
							return activeMember{}, false, err
						}
						if opened || seenPrevKeys {
							itemLease.releaseAll()
						} else {
							itemLease.transfer(&tmpLease)
							pendingGroupWraps = append(pendingGroupWraps, w)
						}
					default:
						itemLease.transfer(&tmpLease)
						pendingGroupWraps = append(pendingGroupWraps, w)
					}
					idx++
				}
				if err := expectStreamDelim(dec, tr, ']'); err != nil {
					return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
				}
			}
			seenGroupWraps = true
		case "calendar_wraps":
			tok, err := readStreamToken(dec, tr)
			if err != nil {
				return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
			}
			if tok != nil {
				if d, ok := tok.(json.Delim); !ok || d != '[' {
					return activeMember{}, false, fmt.Errorf("openexport: %s: expected JSON array for calendar_wraps", file)
				}
				idx := 0
				for streamMore(dec, tr) {
					itemLease := memLease{b: b}
					w, err := decodeWrapStream(dec, tr, &itemLease)
					if err != nil {
						itemLease.releaseAll()
						return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
					}
					if _, err := ck.DecodeRecord(w.Record); err != nil {
						itemLease.releaseAll()
						return activeMember{}, false, fmt.Errorf("openexport: malformed calendar wrap record %d for %s: %w", idx, id, err)
					}
					_, committedCal := commitCalByID[w.ScopeID]
					if (seenSlots && len(keys) == 0) || !committedCal {
						itemLease.releaseAll()
					} else {
						if calWraps == nil {
							calWraps = map[string][]sealedexport.Wrap{}
							calWrapMem = map[string]int64{}
						}
						calWrapMem[w.ScopeID] += itemLease.used
						itemLease.transfer(&calWrapLease)
						calWraps[w.ScopeID] = append(calWraps[w.ScopeID], w)
					}
					idx++
				}
				if err := expectStreamDelim(dec, tr, ']'); err != nil {
					return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
				}
			}
		case "calendar_group_wraps":
			tok, err := readStreamToken(dec, tr)
			if err != nil {
				return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
			}
			if tok != nil {
				if d, ok := tok.(json.Delim); !ok || d != '[' {
					return activeMember{}, false, fmt.Errorf("openexport: %s: expected JSON array for calendar_group_wraps", file)
				}
				idx := 0
				for streamMore(dec, tr) {
					itemLease := memLease{b: b}
					w, err := decodeWrapStream(dec, tr, &itemLease)
					if err != nil {
						itemLease.releaseAll()
						return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
					}
					if _, err := ck.DecodeRecord(w.Record); err != nil {
						itemLease.releaseAll()
						return activeMember{}, false, fmt.Errorf("openexport: malformed calendar-group wrap record %d for %s: %w", idx, id, err)
					}
					_, committedCal := commitCalByID[w.ScopeID]
					canDropUnheldGroup := seenSlots && seenGroupWraps && len(pendingGroupWraps) == 0 && len(prevKeys) == 0 && groups[w.Holder] == nil
					if (seenSlots && len(keys) == 0) || !committedCal || canDropUnheldGroup {
						itemLease.releaseAll()
					} else {
						if viaGroupWraps == nil {
							viaGroupWraps = map[string][]sealedexport.Wrap{}
							viaWrapItemMem = map[string][]int64{}
							viaWrapMem = map[string]int64{}
						}
						wMem := itemLease.used
						viaWrapMem[w.ScopeID] += wMem
						viaWrapItemMem[w.ScopeID] = append(viaWrapItemMem[w.ScopeID], wMem)
						itemLease.transfer(&viaWrapLease)
						viaGroupWraps[w.ScopeID] = append(viaGroupWraps[w.ScopeID], w)
					}
					idx++
				}
				if err := expectStreamDelim(dec, tr, ']'); err != nil {
					return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
				}
			}
		default:
			return activeMember{}, false, fmt.Errorf("openexport: %s: unexpected JSON key %q", file, k)
		}
	}
	if err := expectStreamDelim(dec, tr, '}'); err != nil {
		return activeMember{}, false, fmt.Errorf("openexport: %s: %w", file, err)
	}
	if err := verifyStreamEOF(dec, tr, file); err != nil {
		return activeMember{}, false, err
	}
	if !seenUserID || userID != id {
		return activeMember{}, false, fmt.Errorf("openexport: member file of %s names %s", id, userID)
	}
	if len(keys) == 0 {
		return activeMember{}, false, nil
	}
	if len(prevKeys) > 0 {
		if err := resolvePrevKeys(); err != nil {
			return activeMember{}, false, err
		}
	}
	for _, w := range pendingGroupWraps {
		rec, err := ck.DecodeRecord(w.Record)
		if err != nil {
			return activeMember{}, false, fmt.Errorf("openexport: malformed group wrap record for %s: %w", w.ScopeID, err)
		}
		if _, err := tryOpenGroupWrap(w, rec); err != nil {
			return activeMember{}, false, err
		}
	}
	pendingGroupWraps = nil
	tmpLease.releaseAll()

	// Drop any retained via-group wraps for groups this member does not hold.
	for calID, wraps := range viaGroupWraps {
		itemMems := viaWrapItemMem[calID]
		kept := wraps[:0]
		var keptMem int64
		for i, w := range wraps {
			if groups[w.Holder] != nil {
				kept = append(kept, w)
				keptMem += itemMems[i]
			}
		}
		oldMem := viaWrapMem[calID]
		if len(kept) == 0 {
			delete(viaGroupWraps, calID)
			delete(viaWrapMem, calID)
			viaWrapLease.release(oldMem)
		} else {
			viaGroupWraps[calID] = kept
			if oldMem > keptMem {
				viaWrapLease.release(oldMem - keptMem)
				viaWrapMem[calID] = keptMem
			}
		}
	}

	calWrapLease.transfer(&memberLease)
	viaWrapLease.transfer(&memberLease)
	if err := memberLease.add(int64(len(id)) + 128); err != nil {
		return activeMember{}, false, err
	}
	matchedReturn = true
	return activeMember{
		userID:        id,
		calendarWraps: calWraps,
		calWrapMem:    calWrapMem,
		viaGroupWraps: viaGroupWraps,
		viaWrapMem:    viaWrapMem,
		keys:          keys,
		groups:        groups,
		lease:         memberLease,
	}, true, nil
}

func decodeWorkerStream(dec *json.Decoder, tr *tokenBoundedReader, lease *memLease) (sealedexport.Worker, error) {
	var w sealedexport.Worker
	if err := lease.add(64); err != nil {
		return w, err
	}
	if err := expectStreamDelim(dec, tr, '{'); err != nil {
		return w, err
	}
	seen := map[string]bool{}
	for streamMore(dec, tr) {
		k, err := readStreamKey(dec, tr, seen)
		if err != nil {
			return w, err
		}
		switch k {
		case "id":
			w.ID, err = readStreamString(dec, tr, lease)
		case "version":
			w.Version, err = readStreamUint64(dec, tr)
		case "wrapped":
			w.Wrapped, err = readStreamBase64(dec, tr, lease)
		default:
			return w, fmt.Errorf("unexpected JSON key %q in worker", k)
		}
		if err != nil {
			return w, err
		}
	}
	if err := expectStreamDelim(dec, tr, '}'); err != nil {
		return w, err
	}
	return w, nil
}

func decodeObjectStream(dec *json.Decoder, tr *tokenBoundedReader, lease *memLease) (sealedexport.Object, error) {
	var o sealedexport.Object
	if err := lease.add(96); err != nil {
		return o, err
	}
	if err := expectStreamDelim(dec, tr, '{'); err != nil {
		return o, err
	}
	seen := map[string]bool{}
	for streamMore(dec, tr) {
		k, err := readStreamKey(dec, tr, seen)
		if err != nil {
			return o, err
		}
		switch k {
		case "name":
			o.Name, err = readStreamString(dec, tr, lease)
		case "uid":
			o.UID, err = readStreamString(dec, tr, lease)
		case "skeleton":
			o.Skeleton, err = readStreamBase64(dec, tr, lease)
		case "sealed":
			o.Sealed, err = readStreamBase64(dec, tr, lease)
		default:
			return o, fmt.Errorf("unexpected JSON key %q in object", k)
		}
		if err != nil {
			return o, err
		}
	}
	if err := expectStreamDelim(dec, tr, '}'); err != nil {
		return o, err
	}
	return o, nil
}

type loadedCalendar struct {
	cal              sealedexport.Calendar
	kc               *ck.KeyChain
	hasInlineObjects bool
	staged           io.ReadSeeker
	cleanup          func()
	lease            memLease
	metaRawMem       int64
}

func (lc *loadedCalendar) releaseMetaRaw() {
	if lc.metaRawMem > 0 {
		lc.cal.SealedMetadata = nil
		lc.lease.release(lc.metaRawMem)
		lc.metaRawMem = 0
	}
}

func (lc *loadedCalendar) closeStaged() {
	if lc.cleanup != nil {
		lc.cleanup()
		lc.cleanup = nil
		lc.staged = nil
	}
}

func (lc *loadedCalendar) releaseAll() {
	lc.closeStaged()
	lc.cal = sealedexport.Calendar{}
	lc.kc = nil
	lc.lease.releaseAll()
	lc.metaRawMem = 0
}

// loadAndVerifyCalendarStream stages and stream-decodes cc.File under MaxMemoryBytes, verifying
// calendar metadata and chains while validating any inline objects one at a time in O(1) memory.
func (a *archive) loadAndVerifyCalendarStream(root *os.Root, committedFiles map[string]sealedexport.CommittedFile, verifiedFiles map[string]bool, b *budget, exportedAt time.Time, cc sealedexport.CommittedCalendar) (*loadedCalendar, error) {
	r, cleanup, err := stageVerifiedCommittedFile(root, committedFiles, verifiedFiles, b, cc.File)
	if err != nil {
		return nil, err
	}

	lc := &loadedCalendar{
		staged:  r,
		cleanup: cleanup,
		lease:   memLease{b: b},
	}
	grantLease := memLease{b: b}
	keyLease := memLease{b: b}
	okReturn := false
	defer func() {
		grantLease.releaseAll()
		keyLease.releaseAll()
		if !okReturn {
			lc.releaseAll()
		}
	}()

	tr := newTokenBoundedReader(r, b)
	dec := json.NewDecoder(tr)
	dec.UseNumber()

	if err := expectStreamDelim(dec, tr, '{'); err != nil {
		return nil, fmt.Errorf("openexport: %s: %w", cc.File, err)
	}
	seen := map[string]bool{}
	for streamMore(dec, tr) {
		k, err := readStreamKey(dec, tr, seen)
		if err != nil {
			return nil, fmt.Errorf("openexport: %s: %w", cc.File, err)
		}
		switch k {
		case "id":
			lc.cal.ID, err = readStreamString(dec, tr, &lc.lease)
		case "name":
			lc.cal.Name, err = readStreamString(dec, tr, &lc.lease)
		case "description":
			lc.cal.Description, err = readStreamString(dec, tr, &lc.lease)
		case "owner_kind":
			lc.cal.OwnerKind, err = readStreamString(dec, tr, &lc.lease)
		case "owner_id":
			lc.cal.OwnerID, err = readStreamString(dec, tr, &lc.lease)
		case "sealed_metadata":
			before := lc.lease.used
			lc.cal.SealedMetadata, err = readStreamBase64(dec, tr, &lc.lease)
			lc.metaRawMem = lc.lease.used - before
		case "grant":
			lc.cal.Grant, err = readStreamBytesSlice(dec, tr, &grantLease)
		case "key":
			lc.cal.Key, err = readStreamBytesSlice(dec, tr, &keyLease)
		case "workers":
			tok, rerr := readStreamToken(dec, tr)
			if rerr != nil {
				err = rerr
				break
			}
			if tok != nil {
				if d, ok := tok.(json.Delim); !ok || d != '[' {
					err = errors.New("expected JSON array for workers")
					break
				}
				for streamMore(dec, tr) {
					w, werr := decodeWorkerStream(dec, tr, &lc.lease)
					if werr != nil {
						err = werr
						break
					}
					lc.cal.Workers = append(lc.cal.Workers, w)
				}
				if err == nil {
					err = expectStreamDelim(dec, tr, ']')
				}
			}
		case "objects":
			tok, rerr := readStreamToken(dec, tr)
			if rerr != nil {
				err = rerr
				break
			}
			if tok != nil {
				if d, ok := tok.(json.Delim); !ok || d != '[' {
					err = errors.New("expected JSON array for objects")
					break
				}
				for streamMore(dec, tr) {
					objLease := memLease{b: b}
					_, oerr := decodeObjectStream(dec, tr, &objLease)
					objLease.releaseAll()
					if oerr != nil {
						err = oerr
						break
					}
					lc.hasInlineObjects = true
				}
				if err == nil {
					err = expectStreamDelim(dec, tr, ']')
				}
			}
		case "object_files":
			lc.cal.ObjectFiles, err = readStreamStringSlice(dec, tr, &lc.lease, b.limits.MaxChunksPerCalendar, "calendar object_files")
		case "exported_at":
			var s string
			s, err = readStreamString(dec, tr, &lc.lease)
			if err == nil && s != "" {
				lc.cal.ExportedAt, err = time.Parse(time.RFC3339Nano, s)
			}
		default:
			err = fmt.Errorf("unexpected JSON key %q", k)
		}
		if err != nil {
			return nil, fmt.Errorf("openexport: %s: %w", cc.File, err)
		}
	}
	if err := expectStreamDelim(dec, tr, '}'); err != nil {
		return nil, fmt.Errorf("openexport: %s: %w", cc.File, err)
	}
	if err := verifyStreamEOF(dec, tr, cc.File); err != nil {
		return nil, err
	}

	if lc.cal.ID != cc.ID {
		return nil, fmt.Errorf("openexport: calendar file %s declares ID %q, expected %q", cc.File, lc.cal.ID, cc.ID)
	}
	if lc.cal.ExportedAt.IsZero() || !lc.cal.ExportedAt.Equal(exportedAt) {
		return nil, fmt.Errorf("openexport: calendar %s exported_at %s does not match commitment %s", lc.cal.ID, lc.cal.ExportedAt.UTC().Format(time.RFC3339Nano), exportedAt.UTC().Format(time.RFC3339Nano))
	}
	if !slices.Equal(lc.cal.ObjectFiles, cc.ObjectFiles) {
		return nil, fmt.Errorf("openexport: calendar %s object_files do not match signed commitment", lc.cal.ID)
	}
	if len(lc.cal.ObjectFiles) > b.limits.MaxChunksPerCalendar {
		return nil, fmt.Errorf("%w: calendar %s has %d object chunks (limit %d)", ErrLimitExceeded, lc.cal.ID, len(lc.cal.ObjectFiles), b.limits.MaxChunksPerCalendar)
	}

	owner := ""
	if lc.cal.OwnerKind == "user" {
		owner = lc.cal.OwnerID
	}
	gRecs, err := decodeRecords("grant "+lc.cal.ID, lc.cal.Grant)
	if err != nil {
		return nil, err
	}
	grants := ck.VerifyGrants(a.org, ck.Grants{Calendar: lc.cal.ID, Owner: owner, Dir: a.dir, Root: a.root, Rosters: a.rosters}, gRecs)
	lc.cal.Grant = nil
	grantLease.releaseAll()
	// The grants chain only lives until the key chain is verified against it.
	grantMem := grants.RetainedBytes()
	if err := lc.lease.add(grantMem); err != nil {
		return nil, err
	}
	if err := checkHeads("grant "+lc.cal.ID, grants.Heads, cc.GrantHeads); err != nil {
		return nil, err
	}
	kRecs, err := decodeRecords("calendar "+lc.cal.ID, lc.cal.Key)
	if err != nil {
		return nil, err
	}
	kc := ck.VerifyKeyChain(a.org, ck.KeyChainIn{Scope: "calendar", ID: lc.cal.ID, Owner: owner, Dir: a.dir, Authority: grants, Rosters: a.rosters}, kRecs)
	lc.cal.Key = nil
	keyLease.releaseAll()
	lc.lease.release(grantMem)
	if err := checkHeads("calendar "+lc.cal.ID, kc.Heads, cc.KeyHeads); err != nil {
		return nil, err
	}
	if err := lc.lease.add(keyChainMem(kc)); err != nil {
		return nil, err
	}
	lc.kc = kc
	okReturn = true
	return lc, nil
}

// streamCalendarInlineObjects rewinds an already-verified staged calendar file and streams its
// "objects" array one sealedexport.Object at a time under MaxMemoryBytes.
func streamCalendarInlineObjects(r io.ReadSeeker, file string, b *budget, fn func(*sealedexport.Object) error) error {
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("openexport: rewind %s: %w", file, err)
	}
	tr := newTokenBoundedReader(r, b)
	dec := json.NewDecoder(tr)
	dec.UseNumber()

	if err := expectStreamDelim(dec, tr, '{'); err != nil {
		return fmt.Errorf("openexport: %s: %w", file, err)
	}
	for streamMore(dec, tr) {
		k, err := readStreamKey(dec, tr, nil)
		if err != nil {
			return fmt.Errorf("openexport: %s: %w", file, err)
		}
		if k != "objects" {
			if err := skipStreamJSONValue(dec, tr, 0); err != nil {
				return fmt.Errorf("openexport: %s: %w", file, err)
			}
			continue
		}
		tok, err := readStreamToken(dec, tr)
		if err != nil {
			return fmt.Errorf("openexport: %s: %w", file, err)
		}
		if tok == nil {
			continue
		}
		if d, ok := tok.(json.Delim); !ok || d != '[' {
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
	return verifyStreamEOF(dec, tr, file)
}
