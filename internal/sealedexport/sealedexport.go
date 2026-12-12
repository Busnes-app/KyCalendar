// Package sealedexport is the on-disk shape of `kycalendar export-org` for sealed calendars
// (E2EE spec, Org lifecycle; build plan P8). It holds data only: skeletons, sealed parts, wraps and
// signed records exactly as the server stores them. Nothing here opens anything, so the server
// links it; `kycalendar-open-export` (internal/openexport) is the client that reads it.
package sealedexport

import (
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// Format is manifest.json's format field.
const Format = "kycalendar-sealed-export/1"

// Conservative default archive limits shared by exporter compatibility checks and the offline
// opener (openexport.DefaultLimits). Large calendars are split across bounded object chunk files
// so no single file exceeds MaxFileBytes.
const (
	MaxFileBytes                int64 = 64 << 20  // 64 MiB per archive file
	MaxTotalBytes               int64 = 512 << 20 // 512 MiB cumulative raw archive bytes
	MaxArchiveFiles                   = 10_000
	MaxMembers                        = 1_000
	MaxCalendars                      = 2_000
	MaxChunksPerCalendar              = 256
	MaxTotalChunks                    = 4_096
	MaxObjectsPerCalendar             = 100_000
	MaxTotalObjects                   = 250_000
	MaxDecodedOutputBytes       int64 = 256 << 20 // 256 MiB archive-wide cumulative decoded iCalendar output
	MaxMemberDecodedOutputBytes int64 = 256 << 20 // 256 MiB per-member decoded iCalendar output
	MaxMemoryBytes              int64 = 256 << 20 // 256 MiB archive-wide live decoded memory budget
	MaxObjectNameBytes                = 1024      // CalDAV/stored object names are short identifiers
	MaxObjectUIDBytes                 = 1024      // RFC 5545 UIDs are short identifiers

	// The opener keeps at most MaxDiagnosticsPerHolder problem and unopened-calendar strings per
	// member across the whole archive, each cut to MaxProblemBytes, then one "... and N more"
	// line. The exporter's memory estimate charges the same constants.
	MaxDiagnosticsPerHolder = 256
	MaxProblemBytes         = 1024
	DiagnosticOverheadBytes = 64  // allocation overhead charged with every retained string
	CalendarResultBytes     = 64  // a retained Calendar result, beside its ID
	DiagnosticSummaryBytes  = 128 // one "... and N more" line, overhead included
)

// Notice is written into every manifest that lists a sealed calendar, so the archive says what it
// is instead of looking complete.
const Notice = "Sealed calendars in this archive are ciphertext. The server cannot read them and " +
	"this export did not open them. Each member opens their own calendars on their own device " +
	"with `kycalendar-open-export` and their recovery code. Without it, only the readable " +
	"skeleton (times, recurrence, status and attendee addresses) can be read."

// File names, relative to the export directory.
const (
	CommitmentFile = "commitment.json"
	ManifestFile   = "manifest.json"
	DirectoryFile  = "directory.json"
	MembersDir     = "sealed/members"
	CalendarsDir   = "sealed/calendars"
)

// Manifest is the part of manifest.json the sealed path adds to the plaintext export's fields.
type Manifest struct {
	Format  string   `json:"format"`
	Notice  string   `json:"notice"`
	Members []string `json:"members"` // user IDs with a sealed member file, in order
}

// Directory is directory.json: the signed chains every client verifies a calendar against.
type Directory struct {
	OrgID    string                   `json:"org_id"`
	OrgRoot  [][]byte                 `json:"org_root,omitempty"`
	Accounts map[string]AccountChains `json:"accounts"`
	Groups   map[string]GroupChains   `json:"groups,omitempty"`
}

// AccountChains are one account's served chains, as encoded records.
type AccountChains struct {
	Bundle [][]byte `json:"bundle"`
	Device [][]byte `json:"device"`
	Slot   [][]byte `json:"slot"`
}

// GroupChains are one group's roster chain and key-version chain.
type GroupChains struct {
	Roster [][]byte `json:"roster,omitempty"`
	Key    [][]byte `json:"key,omitempty"`
}

// Member is members/<id>.json: what one account's recovery code opens, and nothing readable.
type Member struct {
	UserID        string        `json:"user_id"`
	Username      string        `json:"username"`
	Email         string        `json:"email"`
	Slots         []Slot        `json:"slots"`
	PreviousKeys  []PreviousKey `json:"previous_keys,omitempty"`
	CalendarWraps []Wrap        `json:"calendar_wraps,omitempty"`
	GroupWraps    []Wrap        `json:"group_wraps,omitempty"`
	ViaGroupWraps []Wrap        `json:"calendar_group_wraps,omitempty"`
}

// Slot is one key slot row.
type Slot struct {
	ID                string `json:"id"`
	Kind              string `json:"kind"`
	Wrapped           []byte `json:"wrapped"`
	PublicKey         []byte `json:"public_key"`
	AccountWrap       []byte `json:"account_wrap"`
	AccountKeyVersion uint64 `json:"account_key_version"`
	AccountWrapRecord []byte `json:"account_wrap_record"`
}

// PreviousKey is one account_previous_keys row: an older account key sealed to a newer one.
type PreviousKey struct {
	KeyVersion uint64 `json:"key_version"`
	Sealed     []byte `json:"sealed"`
	Record     []byte `json:"record"`
}

// Wrap is a seed wrapped to this member (calendar_wraps, group_wraps) or to a group they belong
// to (calendar_group_wraps; Holder is then the group's ID).
type Wrap struct {
	ScopeID string `json:"scope_id"` // calendar ID, or group ID for group_wraps
	Holder  string `json:"holder,omitempty"`
	Version uint64 `json:"version"`
	Sealed  []byte `json:"sealed"`
	Record  []byte `json:"record"`
}

// Calendar is calendars/<id>.json.
type Calendar struct {
	ID             string    `json:"id"`
	Name           string    `json:"name,omitempty"`
	Description    string    `json:"description,omitempty"`
	OwnerKind      string    `json:"owner_kind"`
	OwnerID        string    `json:"owner_id"`
	SealedMetadata []byte    `json:"sealed_metadata,omitempty"`
	Grant          [][]byte  `json:"grant,omitempty"`
	Key            [][]byte  `json:"key"`
	Workers        []Worker  `json:"workers,omitempty"`
	Objects        []Object  `json:"objects"`
	ObjectFiles    []string  `json:"object_files,omitempty"`
	ExportedAt     time.Time `json:"exported_at"`
}

// ObjectChunk is one bounded object chunk file named in Calendar.ObjectFiles.
type ObjectChunk struct {
	Objects []Object `json:"objects"`
}

// Worker is a worker key wrapped to a calendar key version, named by sealed parts.
type Worker struct {
	ID      string `json:"id"`
	Version uint64 `json:"version"`
	Wrapped []byte `json:"wrapped"`
}

// Object is one stored object: its readable skeleton and its sealed parts (nil for a
// skeleton-only write).
type Object struct {
	Name     string `json:"name"`
	UID      string `json:"uid"`
	Skeleton []byte `json:"skeleton"`
	Sealed   []byte `json:"sealed,omitempty"`
}

// CalendarFile is the path of calendar id's file: a hash of the ID, so a long client-chosen ID
// never exceeds a filesystem name limit. The opener finds files through the signed commitment.
func CalendarFile(id string) string {
	h := sha256.Sum256([]byte(id))
	return CalendarsDir + "/" + hex.EncodeToString(h[:16]) + ".json"
}

// MemberFile is the path of user id's member file: a hash of the ID, so no two IDs share one and
// the opener finds it from the ID alone.
func MemberFile(id string) string {
	h := sha256.Sum256([]byte(id))
	return MembersDir + "/" + hex.EncodeToString(h[:16]) + ".json"
}
