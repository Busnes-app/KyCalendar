package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/google/uuid"
)

// E2EEMaxPageSize caps paged sync and chain reads (EE13).
const E2EEMaxPageSize = 500

// E2EEOutboxTTL is the 24-hour retention cap for pending sealed outbox payloads (EE10).
const E2EEOutboxTTL = 24 * time.Hour

// ChainRecord is one signed format v2 chain record stored in org_root_records,
// calendar_chain_records, group_chain_records or account_chain_records.
type ChainRecord struct {
	Seq               uint64
	Hash              []byte
	Record            []byte
	Sealed            []byte // pins chain only
	AccountKeyVersion uint64 // pins chain only
	CreatedAt         time.Time
}

// E2EEKeySlot is one stored key_slots row for /api/e2ee/v1/.
type E2EEKeySlot struct {
	UserID            string
	SlotID            string
	Kind              string
	Wrapped           []byte
	Params            string
	PublicKey         []byte
	AccountWrap       []byte
	AccountKeyVersion uint64
	AccountWrapRecord []byte
	CreatedAt         time.Time
	LastUsedAt        *time.Time
}

// E2EEPreviousKey is one stored account_previous_keys row.
type E2EEPreviousKey struct {
	UserID     string
	KeyVersion uint64
	SealedSeed []byte
	Record     []byte
}

// E2EECalendarWrap is one calendar_key_holders row.
type E2EECalendarWrap struct {
	CalendarID    string
	Version       uint64
	UserID        string
	WrappedSeed   []byte
	WrapperID     string
	WrapperDevice string
	WrapRecord    []byte
	Former        bool
}

// E2EECalendarGroupWrap is one calendar_group_key_holders row.
type E2EECalendarGroupWrap struct {
	CalendarID    string
	Version       uint64
	GroupID       string
	WrappedSeed   []byte
	WrapperID     string
	WrapperDevice string
	WrapRecord    []byte
	Former        bool
}

// E2EEGroupWrap is one group_key_holders row.
type E2EEGroupWrap struct {
	GroupID       string
	Version       uint64
	UserID        string
	WrappedSeed   []byte
	WrapperID     string
	WrapperDevice string
	WrapRecord    []byte
	Former        bool
}

// E2EEWraps bundles the wraps served to an account.
type E2EEWraps struct {
	Calendar      []E2EECalendarWrap
	Group         []E2EEGroupWrap
	CalendarGroup []E2EECalendarGroupWrap
}

// E2EEPendingShare is one pending share row.
type E2EEPendingShare struct {
	CalendarID string
	GroupID    string
	UserID     string
	Version    uint64
	QueuedAt   time.Time
}

// E2EEPendingShares groups the three pending share shapes (EE4, EE21).
type E2EEPendingShares struct {
	CalendarAccount []E2EEPendingShare
	GroupMember     []E2EEPendingShare
	CalendarGroup   []E2EEPendingShare
}

// SchedulingInboxItem is one scheduling_inbox row (EE8, EE23).
type SchedulingInboxItem struct {
	ID             string
	UserID         string
	SenderID       string
	Method         string
	UID            string
	RecurrenceID   string
	MessageID      string
	Skeleton       []byte
	EnvelopeRecord []byte
	Sealed         []byte // nil for skeleton-only envelopes
	Provenance     string
	CreatedAt      time.Time
	// MailFrom and InboxKeyVersion are a mailed invitation's (provenance "mail", no envelope
	// record): its sender, as far as Proof says KyPost checked it, and the inbox key KyPost sealed it to.
	MailFrom        string
	InboxKeyVersion uint64
	InboxKeyHash    string
	Proof           string
	// Signed is KyPost's signature over it and its arrival, as JSON (key_version, arrived_at, signature), "" for none.
	Signed string
}

// InboxCursor is where a page of the inbox ended.
type InboxCursor struct {
	CreatedAt time.Time
	ID        string
}

// KyPostExpirySlack is how far past E2EEOutboxTTL a KyPost payload's bound expiry may be: KyPost's
// contract allows a client clock 5 minutes ahead.
const KyPostExpirySlack = 5 * time.Minute

// MaxSchedulingInbox bounds one account's scheduling inbox: a full inbox refuses new messages
// (they fail visibly at the sender) rather than grow without bound.
const MaxSchedulingInbox = 2000

// MaxInboxMail and MaxInboxMailBytes bound the part of an inbox that mail (rows with no sending
// account: sealed mail from KyPost, skeleton-only answers) may use, so outside senders can't
// fill the room colleagues' envelopes need. Mail rows count toward no account's quota.
const (
	MaxInboxMail      = 1000
	MaxInboxMailBytes = 64 << 20
)

// E2EEPinsUpdate is an atomic pins-chain append piggybacked on a device chain append (EE13) or
// identity reset (EE18).
type E2EEPinsUpdate struct {
	UserID            string
	Record            []byte
	Sealed            []byte
	AccountKeyVersion uint64
}

// E2EEKeyVersion is a calendar_keys or group_keys row committed beside a key-version chain record.
type E2EEKeyVersion struct {
	ScopeID   string
	Version   uint64
	PublicKey []byte
}

// AppendChainRequest describes one compare-and-set chain record append (Chain core items 2 & 4).
type AppendChainRequest struct {
	ChainKind string // org-root, calendar, grant, group, roster, bundle, device, slot, pins
	ScopeID   string
	Record    []byte
	// Pins payload fields (when ChainKind == "pins").
	Sealed            []byte
	AccountKeyVersion uint64
	// Optional atomic pins update committed with a device chain append (EE13).
	PinsUpdate *E2EEPinsUpdate
	// Optional key material committed atomically with the chain record.
	AccountKey  *E2EEKeyVersion // updates account_keys (user_id, key_version, public_key)
	CalendarKey *E2EEKeyVersion
	// SealedMetadata (only beside a CalendarKey that replaces another) is the calendar's name sealed
	// again under it, stored with it: a name under a replaced key doesn't count.
	SealedMetadata     []byte
	GroupKey           *E2EEKeyVersion
	CalendarWraps      []E2EECalendarWrap
	CalendarGroupWraps []E2EECalendarGroupWrap
	GroupWraps         []E2EEGroupWrap
	SlotUpserts        []E2EEKeySlot
	PreviousKey        *E2EEPreviousKey
	MarkCalendarRotate bool
	MarkGroupRotate    bool
	// ActorUserID / ActorDeviceID identify the authenticated caller when invoked from an HTTP
	// handler; validated against uploaded wraps and recorded in sharing/rotation audit logs.
	ActorUserID   string
	ActorDeviceID string
	// Writer decides again in the append's transaction (WriterCheck); nil for a chain no grant decides.
	Writer *WriterCheck
	// Narrowed is true when a grant or roster record was verified as narrowed (EE6/EE17):
	// the record is appended for audit/history, but its addition side effects are not applied.
	Narrowed bool
	// SharingClosed refuses a roster addition (ErrSharingClosed) to a group that a personal calendar
	// is granted to: its new member would get that calendar.
	SharingClosed bool
	// RevokedDevices (device chain only) are devices this append leaves inactive without naming
	// them in a revoke, such as ones a re-anchor drops. They are recorded in revoked_devices in
	// the append's own transaction, so a refused append marks nothing.
	RevokedDevices []string
}

// IdentityResetRequest commits an identity-changing bundle with its device and slot records as
// one compare-and-set (EE18).
type IdentityResetRequest struct {
	BundleRecord  []byte
	DeviceRecords [][]byte
	SlotRecords   [][]byte
	RevokedIDs    []string // device IDs to also record in revoked_devices
	AccountKey    *E2EEKeyVersion
	SlotUpserts   []E2EEKeySlot
	PreviousKey   *E2EEPreviousKey
	PinsUpdate    *E2EEPinsUpdate
}

// E2EEStore provides org-scoped, cell-checked persistence for format v2 sync, chains and keys.
type E2EEStore interface {
	EnrollWebAccount(ctx context.Context, org OrgID, userID, sessionID, serverSecret string, batch *contentkey.WebEnrollment, commitment contentkey.EnrollmentCommitment, maxCalendars int) error
	ReplaceKeyringCopy(ctx context.Context, org OrgID, c KeyringCopy) error
	HasKeyringEnrollment(ctx context.Context, org OrgID, userID string) (bool, error)
	CreateSealedCalendar(ctx context.Context, org OrgID, cal *Calendar, sealedMetadata, chainRec, wrapRec, wrappedSeed []byte, maxPerOwner int) error
	UpdateSealedCalendarMetadata(ctx context.Context, org OrgID, calendarID string, sealedMetadata []byte, writer *WriterCheck) error
	SetCalendarRotateRequired(ctx context.Context, org OrgID, calendarID string, required bool) error
	SetGroupRotateRequired(ctx context.Context, org OrgID, groupID string, required bool) error

	ListSealedObjectNames(ctx context.Context, org OrgID, calendarID, after string, limit int) ([]string, bool, error)
	ChangesSincePaged(ctx context.Context, org OrgID, calendarID string, sinceSeq int64, limit int) (changes []CalendarChange, nextSeq int64, hasMore bool, err error)
	GetSealedObject(ctx context.Context, org OrgID, calendarID, name string) (*CalendarObject, error)
	PutSealedObject(ctx context.Context, org OrgID, o *CalendarObject, ifMatch string, ifNoneMatch bool, expectPartsVersion *int64, lim OwnerLimits) (created bool, err error)
	DeleteSealedObject(ctx context.Context, org OrgID, calendarID, name, ifMatch string, expectPartsVersion *int64, writer *WriterCheck) error
	// PutPhoneObject and DeletePhoneObject are the two above for a request a phone writer signed: only in
	// the account's own calendars that were never shared, and only entries of one person (ErrPhoneWriterScope).
	// The writer's role is asked as for any other write.
	PutPhoneObject(ctx context.Context, org OrgID, by PhoneWriteAuth, o *CalendarObject, base PhoneBase, lim OwnerLimits) (created bool, err error)
	DeletePhoneObject(ctx context.Context, org OrgID, by PhoneWriteAuth, calendarID, name string, base PhoneBase, writer *WriterCheck) error
	RegisterPhoneWriter(ctx context.Context, org OrgID, by PhoneWriteAuth, publicKey []byte) error
	PhoneWriterOf(ctx context.Context, sessionID string) (*PhoneWriter, error)
	PutGuestObject(ctx context.Context, org OrgID, o *CalendarObject, ifMatch string, expectPartsVersion *int64, messages []*OutboxMessage, lim OwnerLimits) (created bool, err error)
	GuestObjectStored(ctx context.Context, org OrgID, o *CalendarObject, messages []*OutboxMessage) (bool, error)
	OutboxStates(ctx context.Context, senderID string, messageIDs []string) ([]OutboxState, error)

	ChainHead(ctx context.Context, org OrgID, kind, scopeID string) (uint64, []byte, error)
	ListChainRecords(ctx context.Context, org OrgID, kind, scopeID string, afterSeq uint64, limit int) ([]ChainRecord, error)
	AppendChainRecord(ctx context.Context, org OrgID, req AppendChainRequest) error
	CommitIdentityReset(ctx context.Context, org OrgID, userID string, req IdentityResetRequest) error

	MarkDeviceRevoked(ctx context.Context, org OrgID, userID, deviceID string) error
	IsDeviceRevoked(ctx context.Context, org OrgID, userID, deviceID string) (bool, error)

	ListAccountKeySlots(ctx context.Context, org OrgID, userID string) ([]E2EEKeySlot, error)
	CreateAccountKeySlot(ctx context.Context, org OrgID, slot E2EEKeySlot) error
	UpsertAccountKeySlot(ctx context.Context, org OrgID, slot E2EEKeySlot) error
	ListAccountPreviousKeys(ctx context.Context, org OrgID, userID string) ([]E2EEPreviousKey, error)
	PutAccountPreviousKey(ctx context.Context, org OrgID, pk E2EEPreviousKey) error
	ListAccountWraps(ctx context.Context, org OrgID, userID string, includeFormerHandover bool) (E2EEWraps, error)
	ListPendingShares(ctx context.Context, org OrgID, userID string) (E2EEPendingShares, error)

	// ListSchedulingInbox is a page of the inbox, oldest first: what follows the item after, or the
	// start for nil. after may be gone by now.
	ListSchedulingInbox(ctx context.Context, org OrgID, userID string, after *InboxCursor, limit int) ([]SchedulingInboxItem, error)
	// InboxMethod is the method of userID's inbox item id, ErrPreconditionFailed when it isn't there.
	InboxMethod(ctx context.Context, userID, id string) (string, error)
	PutSchedulingInbox(ctx context.Context, org OrgID, item *SchedulingInboxItem) error
	// InboxUIDs and InboxSkeletons are what free/busy reads of an account's scheduling inbox.
	InboxUIDs(ctx context.Context, userID string) ([]string, error)
	InboxSkeletons(ctx context.Context, userID string, maxSkeleton int, each func(SchedulingInboxItem) bool) error
	DeleteSchedulingInbox(ctx context.Context, org OrgID, userID, id string) error
	SubmitSealedOutbox(ctx context.Context, org OrgID, msg *OutboxMessage, lim OwnerLimits) error

	ListOrgNonPersonalCalendars(ctx context.Context, org OrgID) ([]*Calendar, error)
	ListOrgGroups(ctx context.Context, org OrgID) ([]*Group, error)
	IsPersonalCalendar(ctx context.Context, org OrgID, calendarID string) (bool, error)

	BootstrapGroupGrant(ctx context.Context, org OrgID, calID, groupID string, rosterRaw, grantRaw []byte, actorID string, requireEmptyLocal bool, writer *WriterCheck) error
	UserAccountGrants(ctx context.Context, org OrgID, userID string) ([]CalendarAccountGrant, error)
	ListCalendarAccountGrants(ctx context.Context, org OrgID, calendarID string) ([]CalendarAccountGrant, error)
	HasPersonalCalendarGrantForGroup(ctx context.Context, org OrgID, ownerID, groupID string) (bool, error)
	CountPersonalGroupGrants(ctx context.Context, org OrgID) (int, error)
	ListCalendarSharingAudit(ctx context.Context, org OrgID, calendarID string, limit int) ([]AuditRecord, error)
	// AccountAuthState loads org-serving gate, user membership, keyring enrollment, pre-commit
	// device revocation (EE9(1)), and bundle/device chain heads in a single DB query.
	AccountAuthState(ctx context.Context, org OrgID, userID, deviceID string) (AccountAuthState, error)
}

// AccountAuthState is the atomic single-query snapshot used by E2EE request authentication.
type AccountAuthState struct {
	OrgActive       bool
	UserInOrg       bool
	KeyringEnrolled bool
	DeviceRevoked   bool
	BundleSeq       uint64
	BundleHash      []byte
	DeviceSeq       uint64
	DeviceHash      []byte
}

type e2eeStore struct {
	store *SQLStore
	// export is the read-only view `export-org` uses: an org leaving (deletion_scheduled) is
	// readable, which the serving gate refuses (E2EEExport).
	export bool
	// tx pins every read of an export snapshot to one read-only transaction (Snapshot).
	tx dbConn
}

func (e *e2eeStore) db() dbConn {
	if e.tx != nil {
		return e.tx
	}
	return e.store.db
}

// E2EEExportReader is the read-only view `export-org` uses. It reads an org that is no longer
// served, since an export is how a leaving org gets its data, and Snapshot pins every read to a
// single consistent database snapshot so concurrent rotations cannot split chains from objects.
type E2EEExportReader interface {
	Snapshot(ctx context.Context, fn func(E2EEExportReader) error) error
	OrgExists(ctx context.Context, org OrgID) (bool, error)
	ListOrgCalendars(ctx context.Context, org OrgID) ([]*Calendar, error)
	ListOrgUsers(ctx context.Context, org OrgID) ([]*User, error)
	ListCalendarObjects(ctx context.Context, org OrgID, calendarID string) ([]*CalendarObject, error)
	WorkerWraps(ctx context.Context, org OrgID, calendarID string, ids []string) (map[string]WorkerWrap, error)
	ListChainRecords(ctx context.Context, org OrgID, kind, scopeID string, afterSeq uint64, limit int) ([]ChainRecord, error)
	ListAccountKeySlots(ctx context.Context, org OrgID, userID string) ([]E2EEKeySlot, error)
	ListAccountPreviousKeys(ctx context.Context, org OrgID, userID string) ([]E2EEPreviousKey, error)
	ListAccountWraps(ctx context.Context, org OrgID, userID string, includeFormerHandover bool) (E2EEWraps, error)
	ListOrgGroups(ctx context.Context, org OrgID) ([]*Group, error)
}

// E2EEExport returns the export view: the same reads as E2EE(), gated on the org existing, not on
// it being served. It has no write.
func (s *SQLStore) E2EEExport() E2EEExportReader { return &e2eeStore{store: s, export: true} }

// Snapshot runs fn against one read-only transaction (REPEATABLE READ on PostgreSQL, WAL read
// snapshot on SQLite) pinned immediately so concurrent writes cannot skew chains against objects.
func (e *e2eeStore) Snapshot(ctx context.Context, fn func(E2EEExportReader) error) error {
	if e.tx != nil {
		return fn(e)
	}
	opts := &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}
	if e.store.driver != "postgres" {
		opts.Isolation = sql.LevelDefault
	}
	tx, err := e.store.beginTxOpts(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Pin the transaction's snapshot before fn starts (both PostgreSQL REPEATABLE READ and SQLite
	// WAL acquire their snapshot on the first table read).
	var zero int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM orgs WHERE 1 = 0`).Scan(&zero); err != nil {
		return err
	}
	return fn(&e2eeStore{store: e.store, export: true, tx: tx})
}

func (e *e2eeStore) OrgExists(ctx context.Context, org OrgID) (bool, error) {
	if org == "" {
		return false, nil
	}
	var ok bool
	if err := e.db().QueryRowContext(ctx, e.q(`SELECT EXISTS (SELECT 1 FROM orgs WHERE orgs.id = ?)`), org).Scan(&ok); err != nil {
		return false, err
	}
	return ok, nil
}

func (e *e2eeStore) ListOrgCalendars(ctx context.Context, org OrgID) ([]*Calendar, error) {
	if err := e.checkOrgActive(ctx, e.db(), org); err != nil {
		return nil, err
	}
	return e.store.calendars.queryCalendarsOn(ctx, e.db(), `SELECT `+calendarCols+` FROM calendars WHERE org_id = ? ORDER BY owner_kind, owner_id, created_at, id`, org)
}

func (e *e2eeStore) ListOrgUsers(ctx context.Context, org OrgID) ([]*User, error) {
	if err := e.checkOrgActive(ctx, e.db(), org); err != nil {
		return nil, err
	}
	rows, err := e.db().QueryContext(ctx, e.q(`SELECT id, username, email, org_id FROM users WHERE org_id = ? ORDER BY id`), org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.Email, &u.OrgID); err != nil {
			return nil, err
		}
		out = append(out, &u)
	}
	return out, rows.Err()
}

func (e *e2eeStore) ListCalendarObjects(ctx context.Context, org OrgID, calendarID string) ([]*CalendarObject, error) {
	if err := e.checkCalendarOrg(ctx, e.db(), org, calendarID); err != nil {
		return nil, err
	}
	return e.store.calendars.queryObjectsOn(ctx, e.db(), `SELECT `+readCols+` FROM calendar_objects WHERE calendar_id = ? ORDER BY name`, calendarID)
}

func (e *e2eeStore) WorkerWraps(ctx context.Context, org OrgID, calendarID string, ids []string) (map[string]WorkerWrap, error) {
	if err := e.checkCalendarOrg(ctx, e.db(), org, calendarID); err != nil {
		return nil, err
	}
	return e.store.calendars.workerWrapsOn(ctx, e.db(), calendarID, ids)
}

func (e *e2eeStore) q(query string) string { return e.store.rebind(query) }

// v2SizeState is the server-managed metadata stored in calendar_objects.content_sizes for v2
// rows: the newest base's part sequence and the override RECURRENCE-IDs already present when
// that base was written (EE16, council F11). Never accepted from a client declaration.
type v2SizeState struct {
	V2            bool     `json:"v2"`
	BaseSeq       uint64   `json:"base_seq"`
	BaseOverrides []string `json:"base_overrides,omitempty"`
}

func parseV2SizeState(s string) (v2SizeState, bool) {
	var st v2SizeState
	if json.Unmarshal([]byte(s), &st) != nil || !st.V2 {
		return v2SizeState{}, false
	}
	return st, true
}

func partBoundsV2(parts []contentkey.PartV2) []skeleton.PartBoundV2 {
	out := make([]skeleton.PartBoundV2, len(parts))
	for i, p := range parts {
		out[i] = skeleton.PartBoundV2{
			Base:       p.Kind == contentkey.PartBase,
			KeepAlarms: p.KeepAlarms,
			Seq:        p.Seq,
			SealedLen:  int64(len(p.Sealed)),
		}
	}
	return out
}

// PreValidatedV2 caches the decoded KCP2 parts and validated skeleton overrides produced before
// opening a write transaction so sealV2ForWrite avoids repeating iCal/KCP2 parses under DB locks.
type PreValidatedV2 struct {
	data      []byte
	sealed    []byte
	overrides []string
	parts     []contentkey.PartV2
}

// NewPreValidatedV2 constructs a transient parse cache for an already-validated v2 skeleton and
// decoded KCP2 part list.
func NewPreValidatedV2(data, sealed []byte, overrides []string, parts []contentkey.PartV2) *PreValidatedV2 {
	return &PreValidatedV2{
		data:      data,
		sealed:    sealed,
		overrides: overrides,
		parts:     parts,
	}
}

func sameSlice(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	return &a[0] == &b[0]
}

func (p *PreValidatedV2) matches(data, sealed []byte) bool {
	return p != nil && sameSlice(p.data, data) && sameSlice(p.sealed, sealed)
}

// preValidateV2BestEffort decodes KCP2 parts and validates the skeleton before opening a DB
// transaction; if parsing fails it leaves PreValidatedV2 nil so in-transaction checks preserve
// exact error precedence (org/calendar existence, preconditions, read-only before payload errors).
func preValidateV2BestEffort(o *CalendarObject) {
	if o == nil || o.PreValidatedV2.matches(o.Data, o.Sealed) {
		return
	}
	if len(o.Sealed) == 0 || !contentkey.IsPartsV2(o.Sealed) {
		return
	}
	parts, err := contentkey.DecodePartsV2(o.Sealed)
	if err != nil || len(parts) == 0 {
		return
	}
	_, overrides, err := skeleton.ParseAndValidateV2(o.Data)
	if err != nil {
		return
	}
	o.PreValidatedV2 = NewPreValidatedV2(o.Data, o.Sealed, overrides, parts)
}

// sealV2ForWrite validates and prepares a format v2 (or hosted skeleton-only) object write inside
// a caller's transaction (used by ReplaceSubscriptionObjects).
func (c *calendarStore) sealV2ForWrite(ctx context.Context, tx *sql.Tx, o *CalendarObject) (sealedWrite, error) {
	var prev existingObjectRow
	err := tx.QueryRowContext(ctx, c.q(`SELECT parts_version, content_sizes, sealed FROM calendar_objects WHERE calendar_id = ? AND name = ?`),
		o.CalendarID, o.Name).Scan(&prev.partsVersion, &prev.contentSizes, &prev.sealed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return sealedWrite{}, err
	}
	var rotReq bool
	var maxKeyVer int64
	if len(o.Sealed) > 0 {
		if err := tx.QueryRowContext(ctx, c.q(`SELECT rotate_required, COALESCE((SELECT MAX(version) FROM calendar_keys WHERE calendar_id = ?), 0) FROM calendars WHERE id = ?`),
			o.CalendarID, o.CalendarID).Scan(&rotReq, &maxKeyVer); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return sealedWrite{}, ErrNotFound
			}
			return sealedWrite{}, err
		}
	}
	return c.sealV2ForWriteFromRow(ctx, tx, o, prev, rotReq, maxKeyVer, true)
}

// sealV2ForWriteFromRow validates and prepares a format v2 (or hosted skeleton-only) object write
// inside putObjectPlanned's transaction (EE1, EE3, EE4, EE9(2), EE16), reusing the already-loaded
// previous object row, calendar rotation metadata, and any pre-transaction parse cache.
// serverParts says that the server itself brings the parts, not a client (see storedOrOwnParts).
func (c *calendarStore) sealV2ForWriteFromRow(ctx context.Context, tx *sql.Tx, o *CalendarObject, prev existingObjectRow, rotReq bool, maxKeyVer int64, serverParts bool) (sealedWrite, error) {
	prevVersion := prev.partsVersion
	prevSizes := prev.contentSizes
	prevSealed := prev.sealed
	if len(o.Sealed) == 0 {
		if !o.SkeletonOnly {
			return sealedWrite{}, ErrPlaintextRefused
		}
		_, curOverrides, err := skeleton.ParseAndValidateV2(o.Data)
		if err != nil {
			return sealedWrite{}, ErrInvalidSkeleton
		}
		if int64(len(o.Data)) > calendar.MaxObjectSize {
			return sealedWrite{}, ErrObjectTooLarge
		}
		if len(prevSealed) > 0 {
			// Preserve existing KCP2 sealed parts and EE16 override baseline on a
			// skeleton-only update (e.g., server-side PARTSTAT answer, EE8), and
			// re-check the EE16 merged-size bound in case the skeleton added overrides.
			parts, perr := contentkey.DecodePartsV2(prevSealed)
			if perr != nil || len(parts) == 0 {
				return sealedWrite{}, ErrInvalidParts
			}
			baseOverrides := curOverrides
			if st, ok := parseV2SizeState(prevSizes); ok {
				baseOverrides = st.BaseOverrides
			}
			bound, berr := skeleton.BoundV2Parsed(int64(len(o.Data)), curOverrides, baseOverrides, partBoundsV2(parts))
			if berr != nil || bound > calendar.MaxObjectSize {
				return sealedWrite{}, ErrObjectTooLarge
			}
			return sealedWrite{
				data:      o.Data,
				sealed:    prevSealed,
				version:   prevVersion,
				plainSize: sql.NullInt64{Int64: int64(len(o.Data) + len(prevSealed)), Valid: true},
				rawSizes:  prevSizes,
			}, nil
		}
		return sealedWrite{data: o.Data, version: prevVersion}, nil
	}
	if !contentkey.IsPartsV2(o.Sealed) {
		return sealedWrite{}, ErrInvalidParts
	}
	var parts []contentkey.PartV2
	var curOverrides []string
	if o.PreValidatedV2.matches(o.Data, o.Sealed) {
		parts = o.PreValidatedV2.parts
		curOverrides = o.PreValidatedV2.overrides
	} else {
		var err error
		parts, err = contentkey.DecodePartsV2(o.Sealed)
		if err != nil || len(parts) == 0 {
			return sealedWrite{}, ErrInvalidParts
		}
		_, curOverrides, err = skeleton.ParseAndValidateV2(o.Data)
		if err != nil {
			return sealedWrite{}, ErrInvalidSkeleton
		}
	}
	var newestBaseSeq uint64
	var hasBase bool
	for _, p := range parts {
		if p.Kind == contentkey.PartBase && (!hasBase || p.Seq > newestBaseSeq) {
			newestBaseSeq = p.Seq
			hasBase = true
		}
	}
	if !hasBase {
		return sealedWrite{}, ErrInvalidParts
	}
	var stored []contentkey.PartV2
	if len(prevSealed) > 0 {
		stored, _ = contentkey.DecodePartsV2(prevSealed)
	}
	if err := newestKeyOnly(parts, stored, rotReq, maxKeyVer); err != nil {
		return sealedWrite{}, err
	}
	if !serverParts && !storedOrOwnParts(parts, stored, o.WorkerKey) {
		return sealedWrite{}, ErrInvalidParts
	}

	baseOverrides := curOverrides
	if st, ok := parseV2SizeState(prevSizes); ok && st.BaseSeq == newestBaseSeq {
		baseOverrides = st.BaseOverrides
	}
	bound, err := skeleton.BoundV2Parsed(int64(len(o.Data)), curOverrides, baseOverrides, partBoundsV2(parts))
	if err != nil || bound > calendar.MaxObjectSize {
		return sealedWrite{}, ErrObjectTooLarge
	}
	stateJSON, _ := json.Marshal(v2SizeState{V2: true, BaseSeq: newestBaseSeq, BaseOverrides: baseOverrides})
	storedBytes := int64(len(o.Data) + len(o.Sealed))
	return sealedWrite{
		data:      o.Data,
		sealed:    o.Sealed,
		version:   prevVersion + 1,
		plainSize: sql.NullInt64{Int64: storedBytes, Valid: true},
		rawSizes:  string(stateJSON),
	}, nil
}

// newestKeyOnly refuses a write with a part under a calendar key that is not the calendar's newest
// (EE9(2)): somebody whose access ended may still hold an older one. A part the object already holds,
// byte for byte, may stay under its key. While the newest key is due to be replaced nothing under a
// calendar key is taken at all.
func newestKeyOnly(parts, stored []contentkey.PartV2, due bool, newest int64) error {
	for _, p := range parts {
		if p.Ref != contentkey.RefCalendar {
			continue
		}
		if due {
			return ErrRotateRequired
		}
		if p.KeyVersion == uint64(newest) || holdsPart(stored, p) {
			continue
		}
		if p.KeyVersion > uint64(newest) {
			return ErrInvalidParts // a key the calendar doesn't have
		}
		return ErrRotateRequired
	}
	return nil
}

// storedOrOwnParts reports whether every part under a worker or inbox key is one the object already
// holds, byte for byte, or one under own, the worker key this write stores with it. Only the server
// makes such parts, so a client may keep or drop one, but never bring or change one.
func storedOrOwnParts(parts, stored []contentkey.PartV2, own *WorkerWrap) bool {
	for _, p := range parts {
		if p.Ref == contentkey.RefCalendar || holdsPart(stored, p) {
			continue
		}
		if own == nil || p.Ref != contentkey.RefWorker || p.WorkerKey != own.ID || p.KeyVersion != own.Version {
			return false
		}
	}
	return true
}

func holdsPart(stored []contentkey.PartV2, p contentkey.PartV2) bool {
	return slices.ContainsFunc(stored, func(q contentkey.PartV2) bool { return reflect.DeepEqual(p, q) })
}

// rowQuerier is the common subset of *sql.DB and *sql.Tx used by E2EE lookup helpers.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type exportOnlyKey struct{}

var errExportOnlyWrite = errors.New("store: an export-only session writes nothing")

// ForExportOnly marks ctx as a request of an export-only session: E2EE() reads for it while its org
// is exportable (OrgExportable), when it answers nobody else, and starts no transaction that could write.
func ForExportOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, exportOnlyKey{}, true)
}

func exportOnly(ctx context.Context) bool { return ctx.Value(exportOnlyKey{}) != nil }

// exec runs one write outside a transaction. Every write of this view goes through it or beginTx.
func (e *e2eeStore) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if exportOnly(ctx) {
		return nil, errExportOnlyWrite
	}
	return e.store.db.ExecContext(ctx, query, args...)
}

// gate is the SQL condition on the org (its one parameter) under which this view answers.
func (e *e2eeStore) gate(ctx context.Context) string {
	switch {
	case e.export:
		return "EXISTS (SELECT 1 FROM orgs WHERE orgs.id = ?)"
	case exportOnly(ctx):
		return e.store.orgExportable("?", e.store.fresh())
	}
	return e.store.orgServes("?")
}

// checkOrgActive verifies org is active, enabled and inside this deployment's served KY_CELLS.
func (e *e2eeStore) checkOrgActive(ctx context.Context, q rowQuerier, org OrgID) error {
	if org == "" {
		return ErrNotFound
	}
	var ok bool
	gate := e.gate(ctx)
	if err := q.QueryRowContext(ctx, e.q(`SELECT `+gate), org).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	return nil
}

func (e *e2eeStore) checkCalendarOrg(ctx context.Context, q rowQuerier, org OrgID, calendarID string) error {
	if err := e.checkOrgActive(ctx, q, org); err != nil {
		return err
	}
	var n int
	if err := q.QueryRowContext(ctx, e.q(`SELECT COUNT(*) FROM calendars WHERE id = ? AND org_id = ?`), calendarID, org).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (e *e2eeStore) checkGroupOrg(ctx context.Context, q rowQuerier, org OrgID, groupID string) error {
	if err := e.checkOrgActive(ctx, q, org); err != nil {
		return err
	}
	var n int
	if err := q.QueryRowContext(ctx, e.q(`SELECT COUNT(*) FROM groups WHERE id = ? AND org_id = ?`), groupID, org).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// checkActiveGroupOrg requires groupID to belong to org and not be tombstoned (deleted_at IS NULL).
func (e *e2eeStore) checkActiveGroupOrg(ctx context.Context, q rowQuerier, org OrgID, groupID string) error {
	if err := e.checkOrgActive(ctx, q, org); err != nil {
		return err
	}
	var n int
	if err := q.QueryRowContext(ctx, e.q(`SELECT COUNT(*) FROM groups WHERE id = ? AND org_id = ? AND deleted_at IS NULL`), groupID, org).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (e *e2eeStore) checkUserOrg(ctx context.Context, q rowQuerier, org OrgID, userID string) error {
	if err := e.checkOrgActive(ctx, q, org); err != nil {
		return err
	}
	var n int
	if err := q.QueryRowContext(ctx, e.q(`SELECT COUNT(*) FROM users WHERE id = ? AND org_id = ?`), userID, org).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func clampLimit(limit int) int {
	if limit <= 0 || limit > E2EEMaxPageSize {
		return E2EEMaxPageSize
	}
	return limit
}

// CreateSealedCalendar atomically creates a calendar with empty plaintext name/description,
// sealed_metadata (EE3), initial calendar key-version chain record #1, calendar_keys v1 and the
// owner's wrap (EE1, EE13, EE17).
func (e *e2eeStore) CreateSealedCalendar(ctx context.Context, org OrgID, cal *Calendar, sealedMetadata, chainRec, wrapRec, wrappedSeed []byte, maxPerOwner int) error {
	tx, err := e.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := e.checkOrgActive(ctx, tx, org); err != nil {
		return err
	}
	if err := e.store.lockKey(ctx, tx, orgLockKey(org)); err != nil {
		return err
	}
	if err := e.createSealedCalendarTx(ctx, tx, org, cal, sealedMetadata, chainRec, wrapRec, wrappedSeed, maxPerOwner); err != nil {
		return err
	}
	return tx.Commit()
}

// ValidCalendarID bounds the ID a client picks for a new calendar: URLs and export files are built
// from it, also by everybody it is shared with. 64 bytes is what PostgreSQL's calendars.id holds;
// generated IDs are 40. Older rows may break the rule, so both ways to create one check it first.
func ValidCalendarID(id string) bool {
	return id != "" && len(id) <= 64 && id != "." && id != ".." && strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-") == ""
}

// RandomCalendarID reports whether id is a random UUID as the web page makes it, or with the
// server's own "cal_" before it. IDs are shared by all organizations, so on a hosted server a chosen
// one could occupy, or by a refusal find, another's; a random one can't be guessed.
func RandomCalendarID(id string) bool {
	u, err := uuid.Parse(strings.TrimPrefix(id, "cal_"))
	return err == nil && u.Version() == 4 && u.String() == strings.TrimPrefix(id, "cal_")
}

// createSealedCalendarTx uses the caller's org lock and transaction for the
// collection and its key records. The enrollment caller commits both collections together.
func (e *e2eeStore) createSealedCalendarTx(ctx context.Context, tx *sql.Tx, org OrgID, cal *Calendar, sealedMetadata, chainRec, wrapRec, wrappedSeed []byte, maxPerOwner int) error {
	if cal.Name != "" || cal.Description != "" {
		return ErrPlaintextRefused
	}
	if len(sealedMetadata) == 0 || len(chainRec) == 0 || len(wrapRec) == 0 || len(wrappedSeed) == 0 {
		return ErrInvalidParts
	}
	// EE3: the name and description arrive only as a calendar-level part under version 1.
	if v, ok := contentkey.CalendarMetaVersion(sealedMetadata); !ok || v != 1 {
		return ErrPlaintextRefused
	}
	if err := errors.Join(keySize(chainRec), wrapSize(wrappedSeed, wrapRec)); err != nil {
		return err
	}
	cr, err := contentkey.DecodeRecord(chainRec)
	if err != nil || cr.Type != contentkey.TypeChain || cr.Scope != string(org) ||
		string(cr.Field("scope")) != "calendar" || string(cr.Field("scope ID")) != cal.ID ||
		cr.FieldInt("chain sequence") != 1 || cr.FieldInt("version") != 1 {
		return ErrChainConflict
	}
	wr, err := contentkey.DecodeRecord(wrapRec)
	if err != nil || wr.Type != contentkey.TypeWrap || wr.Scope != string(org) ||
		string(wr.Field("scope")) != "calendar" || string(wr.Field("scope ID")) != cal.ID ||
		wr.FieldInt("version") != 1 {
		return ErrInvalidParts
	}

	cal.CreatedAt = time.Now().UTC()
	if len(cal.Components) == 0 {
		cal.Components = []string{"VEVENT"}
	}
	if cal.OwnerKind == "user" {
		if err := e.checkUserOrg(ctx, tx, org, cal.OwnerID); err != nil {
			return err
		}
	}
	if maxPerOwner > 0 {
		if err := e.store.calendars.lockOwner(ctx, tx, cal.OwnerKind, cal.OwnerID); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(*) FROM calendars WHERE owner_kind = ? AND owner_id = ?`), cal.OwnerKind, cal.OwnerID).Scan(&n); err != nil {
			return err
		}
		if n >= maxPerOwner {
			return countQuota(QuotaCalendarCap, "calendars", maxPerOwner, n, 1)
		}
	}
	if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO calendars (id, owner_kind, owner_id, slug, name, color, description, components, created_at, org_id, sealed_metadata, rotate_required)
VALUES (?, ?, ?, ?, '', ?, '', ?, ?, ?, ?, FALSE)`),
		cal.ID, cal.OwnerKind, cal.OwnerID, cal.Slug, cal.Color, strings.Join(cal.Components, ","), cal.CreatedAt, org, sealedMetadata); err != nil {
		if isUniqueViolation(err) {
			return ErrAlreadyExists
		}
		return err
	}
	cal.OrgID = org
	cal.SealedMetadata = slices.Clone(sealedMetadata)
	ch := cr.Hash()
	if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO calendar_chain_records (calendar_id, chain, seq, hash, record, created_at, signer) VALUES (?, 'calendar', 1, ?, ?, ?, ?)`),
		cal.ID, ch[:], chainRec, cal.CreatedAt, recordSigner(cr)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO calendar_keys (calendar_id, version, public_key, exposed) VALUES (?, 1, ?, FALSE)`),
		cal.ID, cr.Field("public key")); err != nil {
		return err
	}
	wrapperID, wrapperDevice := "", ""
	if len(wr.Sigs) > 0 {
		wrapperID = wr.Sigs[0].Signer.ID
		wrapperDevice = wr.Sigs[0].Signer.Version
	}
	if string(wr.Field("target kind")) == "account" {
		targetID := string(wr.Field("target ID"))
		if err := e.checkUserOrg(ctx, tx, org, targetID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO calendar_key_holders (calendar_id, version, user_id, wrapped_seed, former, wrapper_id, wrapper_device, wrap_record)
VALUES (?, 1, ?, ?, FALSE, ?, ?, ?)`), cal.ID, targetID, wrappedSeed, wrapperID, wrapperDevice, wrapRec); err != nil {
			return err
		}
	} else if string(wr.Field("target kind")) == "group" {
		targetID := string(wr.Field("target ID"))
		if err := e.checkGroupOrg(ctx, tx, org, targetID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO calendar_group_key_holders (calendar_id, version, group_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record, former)
VALUES (?, 1, ?, ?, ?, ?, ?, FALSE)`), cal.ID, targetID, wrappedSeed, wrapperID, wrapperDevice, wrapRec); err != nil {
			return err
		}
		if err := e.exposeToFormerTx(ctx, tx, cal.ID, 1, targetID, wrapRec); err != nil {
			return err
		}
	} else {
		return ErrInvalidParts
	}
	return e.keyRoom(ctx, tx, "calendar", cal.ID, "", usesMore, keyRows{})
}

func (e *e2eeStore) UpdateSealedCalendarMetadata(ctx context.Context, org OrgID, calendarID string, sealedMetadata []byte, writer *WriterCheck) error {
	// EE3: a calendar-level part, under the calendar's newest key as every part is (newestKeyOnly).
	v, ok := contentkey.CalendarMetaVersion(sealedMetadata)
	if !ok {
		return ErrPlaintextRefused
	}
	tx, err := e.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := e.checkCalendarOrg(ctx, tx, org, calendarID); err != nil {
		return err
	}
	// The org before the row, the order of every write.
	if err := e.store.lockKeyShared(ctx, tx, orgLockKey(org)); err != nil {
		return err
	}
	if err := writer.ask(ctx, e.store, tx, org); err != nil {
		return err
	}
	// The row next: a change of the key takes it too, so the version read below is the newest one.
	if err := e.store.lockCalendarRow(ctx, tx, calendarID); err != nil {
		return err
	}
	var due bool
	var newest int64
	if err := tx.QueryRowContext(ctx, e.q(`SELECT rotate_required, COALESCE((SELECT MAX(version) FROM calendar_keys WHERE calendar_id = calendars.id), 0) FROM calendars WHERE id = ?`), calendarID).Scan(&due, &newest); err != nil {
		return err
	}
	if v > uint64(newest) {
		return ErrInvalidParts // a key the calendar doesn't have
	}
	if due || v < uint64(newest) {
		return ErrRotateRequired
	}
	if _, err := tx.ExecContext(ctx, e.q(`UPDATE calendars SET sealed_metadata = ? WHERE id = ?`), sealedMetadata, calendarID); err != nil {
		return err
	}
	return tx.Commit()
}

func (e *e2eeStore) SetCalendarRotateRequired(ctx context.Context, org OrgID, calendarID string, required bool) error {
	if err := e.checkCalendarOrg(ctx, e.store.db, org, calendarID); err != nil {
		return err
	}
	_, err := e.exec(ctx, e.q(`UPDATE calendars SET rotate_required = ? WHERE id = ? AND org_id = ?`), required, calendarID, org)
	return err
}

func (e *e2eeStore) SetGroupRotateRequired(ctx context.Context, org OrgID, groupID string, required bool) error {
	if err := e.checkGroupOrg(ctx, e.store.db, org, groupID); err != nil {
		return err
	}
	_, err := e.exec(ctx, e.q(`UPDATE groups SET rotate_required = ? WHERE id = ? AND org_id = ?`), required, groupID, org)
	return err
}

// ListSealedObjectNames enumerates current objects independently of the retained change log.
func (e *e2eeStore) ListSealedObjectNames(ctx context.Context, org OrgID, calendarID, after string, limit int) ([]string, bool, error) {
	if err := e.checkCalendarOrg(ctx, e.store.db, org, calendarID); err != nil {
		return nil, false, err
	}
	limit = clampLimit(limit)
	rows, err := e.store.db.QueryContext(ctx, e.q(`SELECT name FROM calendar_objects WHERE org_id=? AND calendar_id=? AND name>? ORDER BY name LIMIT ?`), org, calendarID, after, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	names := make([]string, 0, limit)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, false, err
		}
		if len(names) == limit {
			return names, true, nil
		}
		names = append(names, name)
	}
	return names, false, rows.Err()
}

func (e *e2eeStore) ChangesSincePaged(ctx context.Context, org OrgID, calendarID string, sinceSeq int64, limit int) ([]CalendarChange, int64, bool, error) {
	if err := e.checkCalendarOrg(ctx, e.store.db, org, calendarID); err != nil {
		return nil, 0, false, err
	}
	limit = clampLimit(limit)
	var curSeq, minSeq int64
	if err := e.store.db.QueryRowContext(ctx, e.q(`SELECT seq, min_sync_seq FROM calendars WHERE id = ? AND org_id = ?`), calendarID, org).Scan(&curSeq, &minSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, false, ErrNotFound
		}
		return nil, 0, false, err
	}
	if sinceSeq > 0 && sinceSeq < minSeq {
		return nil, 0, false, ErrSyncTokenExpired
	}
	rows, err := e.store.db.QueryContext(ctx, e.q(`SELECT seq, name, deleted FROM calendar_changes WHERE calendar_id = ? AND seq > ? ORDER BY seq ASC LIMIT ?`),
		calendarID, sinceSeq, limit+1)
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()
	var out []CalendarChange
	for rows.Next() {
		var ch CalendarChange
		if err := rows.Scan(&ch.Seq, &ch.Name, &ch.Deleted); err != nil {
			return nil, 0, false, err
		}
		out = append(out, ch)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	hasMore := len(out) > limit
	if hasMore {
		// The next page starts after the last change delivered, never at the calendar's head:
		// a token at curSeq would skip every change past this page.
		out = out[:limit]
		return out, out[limit-1].Seq, true, nil
	}
	return out, curSeq, false, nil
}

// GetSealedObject returns the raw skeleton, raw sealed KCP2 parts, ETag and parts_version without
// attempting server-side decryption (EE13).
func (e *e2eeStore) GetSealedObject(ctx context.Context, org OrgID, calendarID, name string) (*CalendarObject, error) {
	if err := e.checkCalendarOrg(ctx, e.store.db, org, calendarID); err != nil {
		return nil, err
	}
	o, err := scanObject(e.store.db.QueryRowContext(ctx, e.q(`SELECT `+readCols+` FROM calendar_objects WHERE calendar_id = ? AND name = ? AND org_id = ?`),
		calendarID, name, org))
	if err != nil {
		return nil, err
	}
	return o, nil
}

// PutSealedObject performs a conditional sealed object write with both ETag (If-Match /
// If-None-Match) and optional parts_version CAS (EE13), enforcing EE1, EE3, EE9(2) and EE16.
func (e *e2eeStore) PutSealedObject(ctx context.Context, org OrgID, o *CalendarObject, ifMatch string, ifNoneMatch bool, expectPartsVersion *int64, lim OwnerLimits) (bool, error) {
	return e.putSealedObject(ctx, org, o, ifMatch, ifNoneMatch, lim, putOpts{expectPartsVersion: expectPartsVersion})
}

func (e *e2eeStore) putSealedObject(ctx context.Context, org OrgID, o *CalendarObject, ifMatch string, ifNoneMatch bool, lim OwnerLimits, opts putOpts) (bool, error) {
	if org == "" {
		return false, ErrNotFound
	}
	if o.RefuseGuests && sharedEvent(o.Data) {
		return false, ErrEventHasGuests
	}
	// Pre-parse KCP2 parts and skeleton once before opening the DB transaction.
	preValidateV2BestEffort(o)
	uid := o.UID
	opts.forceV2, opts.expectOrg, opts.writer = true, org, o.Writer
	return retryObjectWrite(func(exclusiveOrg bool) (bool, error) {
		o.UID = uid
		opts.exclusiveOrg = exclusiveOrg
		return e.store.calendars.putObjectPlanned(ctx, o, ifMatch, ifNoneMatch, lim, nil, nil, opts)
	})
}

func (e *e2eeStore) DeleteSealedObject(ctx context.Context, org OrgID, calendarID, name, ifMatch string, expectPartsVersion *int64, writer *WriterCheck) error {
	return e.deleteSealedObject(ctx, org, calendarID, name, ifMatch, putOpts{expectPartsVersion: expectPartsVersion, writer: writer})
}

func (e *e2eeStore) deleteSealedObject(ctx context.Context, org OrgID, calendarID, name, ifMatch string, opts putOpts) error {
	if org == "" {
		return ErrNotFound
	}
	opts.expectOrg = org
	opts.refuseGuests = e.store.requireSealed.Load() // only a client's own delete comes here
	_, err := retryObjectWrite(func(exclusiveOrg bool) (struct{}, error) {
		opts.exclusiveOrg = exclusiveOrg
		return struct{}{}, e.store.calendars.deleteObjectPlanned(ctx, calendarID, name, ifMatch, OwnerLimits{}, nil, nil, opts)
	})
	return err
}

// chainTable maps a Chain core kind to its storage table, parent column and record type.
func chainTable(kind string) (table, parentCol, recType string, ok bool) {
	switch kind {
	case "org-root":
		return "org_root_records", "org_id", contentkey.TypeOrgRoot, true
	case "calendar":
		return "calendar_chain_records", "calendar_id", contentkey.TypeChain, true
	case "grant":
		return "calendar_chain_records", "calendar_id", contentkey.TypeGrant, true
	case "group":
		return "group_chain_records", "group_id", contentkey.TypeChain, true
	case "roster":
		return "group_chain_records", "group_id", contentkey.TypeRoster, true
	case "bundle":
		return "account_chain_records", "user_id", contentkey.TypeBundle, true
	case "device":
		return "account_chain_records", "user_id", contentkey.TypeDevice, true
	case "slot":
		return "account_chain_records", "user_id", contentkey.TypeSlot, true
	case "pins":
		return "account_chain_records", "user_id", contentkey.TypePins, true
	default:
		return "", "", "", false
	}
}

func recordSeq(r contentkey.Record) uint64 {
	switch r.Type {
	case contentkey.TypeBundle:
		return r.FieldInt("bundle version")
	case contentkey.TypeDevice:
		return r.FieldInt("device sequence")
	case contentkey.TypeOrgRoot:
		return r.FieldInt("root sequence")
	case contentkey.TypeGrant:
		return r.FieldInt("grant sequence")
	case contentkey.TypeRoster:
		return r.FieldInt("roster sequence")
	case contentkey.TypeChain:
		return r.FieldInt("chain sequence")
	case contentkey.TypeSlot:
		return r.FieldInt("descriptor sequence")
	case contentkey.TypePins:
		return r.FieldInt("pin sequence")
	default:
		return 0
	}
}

func recordCutoffsField(r contentkey.Record) []byte {
	switch r.Type {
	case contentkey.TypeBundle, contentkey.TypeDevice, contentkey.TypeOrgRoot, contentkey.TypeGrant, contentkey.TypeRoster:
		return r.Field("cutoffs")
	default:
		return nil
	}
}

func recordScopeMatch(kind, scopeID string, r contentkey.Record) bool {
	switch kind {
	case "org-root":
		return r.Scope == scopeID
	case "calendar":
		return string(r.Field("scope")) == "calendar" && string(r.Field("scope ID")) == scopeID
	case "grant":
		return string(r.Field("calendar ID")) == scopeID
	case "group":
		return string(r.Field("scope")) == "group" && string(r.Field("scope ID")) == scopeID
	case "roster":
		return string(r.Field("group ID")) == scopeID
	case "bundle", "device", "slot", "pins":
		return string(r.Field("account ID")) == scopeID
	default:
		return false
	}
}

func (e *e2eeStore) checkScopeOrgTx(ctx context.Context, q rowQuerier, org OrgID, kind, scopeID string) error {
	switch kind {
	case "org-root":
		if scopeID != string(org) {
			return ErrNotFound
		}
		return e.checkOrgActive(ctx, q, org)
	case "calendar", "grant":
		return e.checkCalendarOrg(ctx, q, org, scopeID)
	case "group", "roster":
		return e.checkGroupOrg(ctx, q, org, scopeID)
	case "bundle", "device", "slot", "pins":
		return e.checkUserOrg(ctx, q, org, scopeID)
	default:
		return ErrNotFound
	}
}

func (e *e2eeStore) chainHeadTx(ctx context.Context, q rowQuerier, kind, scopeID string) (uint64, []byte, error) {
	table, col, _, ok := chainTable(kind)
	if !ok {
		return 0, nil, ErrNotFound
	}
	var seq uint64
	var hash []byte
	err := q.QueryRowContext(ctx, e.q(`SELECT seq, hash FROM `+table+` WHERE `+col+` = ? AND chain = ? ORDER BY seq DESC LIMIT 1`),
		scopeID, kind).Scan(&seq, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, nil
	}
	return seq, hash, err
}

// checkCutoffsTx enforces Chain core item 4's server-side compare-and-set: every cutoff with
// current == yes must name a chain in org whose current head hash equals cutoff.Head.
func (e *e2eeStore) checkCutoffsTx(ctx context.Context, tx *sql.Tx, org OrgID, r contentkey.Record) error {
	raw := recordCutoffsField(r)
	if len(raw) == 0 {
		return nil
	}
	cutoffs, err := contentkey.DecodeCutoffs(raw)
	if err != nil {
		return ErrCutoffStale
	}
	for _, c := range cutoffs {
		if !c.Current {
			continue
		}
		kind, scopeID, err := contentkey.DecodeChainID(c.ChainID)
		if err != nil {
			return ErrCutoffStale
		}
		if err := e.checkScopeOrgTx(ctx, tx, org, kind, scopeID); err != nil {
			return ErrCutoffStale
		}
		seq, head, err := e.chainHeadTx(ctx, tx, kind, scopeID)
		if err != nil {
			return err
		}
		if seq == 0 || !bytes.Equal(head, c.Head[:]) {
			return ErrCutoffStale
		}
	}
	return nil
}

func (e *e2eeStore) ChainHead(ctx context.Context, org OrgID, kind, scopeID string) (uint64, []byte, error) {
	if err := e.checkScopeOrgTx(ctx, e.store.db, org, kind, scopeID); err != nil {
		return 0, nil, err
	}
	return e.chainHeadTx(ctx, e.store.db, kind, scopeID)
}

func (e *e2eeStore) ListChainRecords(ctx context.Context, org OrgID, kind, scopeID string, afterSeq uint64, limit int) ([]ChainRecord, error) {
	table, col, _, ok := chainTable(kind)
	if !ok {
		return nil, ErrNotFound
	}
	q := e.db()
	if err := e.checkScopeOrgTx(ctx, q, org, kind, scopeID); err != nil {
		return nil, err
	}
	limit = clampLimit(limit)
	cols := `seq, hash, record, created_at`
	if kind == "pins" {
		cols = `seq, hash, record, sealed, account_key_version, created_at`
	}
	rows, err := q.QueryContext(ctx, e.q(`SELECT `+cols+` FROM `+table+` WHERE `+col+` = ? AND chain = ? AND seq > ? ORDER BY seq ASC LIMIT ?`),
		scopeID, kind, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChainRecord
	for rows.Next() {
		var rec ChainRecord
		if kind == "pins" {
			var akv sql.NullInt64
			if err := rows.Scan(&rec.Seq, &rec.Hash, &rec.Record, &rec.Sealed, &akv, &rec.CreatedAt); err != nil {
				return nil, err
			}
			if akv.Valid && akv.Int64 > 0 {
				rec.AccountKeyVersion = uint64(akv.Int64)
			}
		} else {
			if err := rows.Scan(&rec.Seq, &rec.Hash, &rec.Record, &rec.CreatedAt); err != nil {
				return nil, err
			}
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (e *e2eeStore) insertChainRecordTx(ctx context.Context, tx *sql.Tx, org OrgID, kind, scopeID string, raw, sealed []byte, akv uint64, use keyUse, now time.Time) (contentkey.Record, error) {
	table, col, wantType, ok := chainTable(kind)
	if !ok {
		return contentkey.Record{}, ErrNotFound
	}
	if err := keySize(raw, sealed); err != nil {
		return contentkey.Record{}, err
	}
	rec, err := contentkey.DecodeRecord(raw)
	if err != nil || rec.Type != wantType || rec.Scope != string(org) || !recordScopeMatch(kind, scopeID, rec) {
		return contentkey.Record{}, ErrChainConflict
	}
	if err := e.checkScopeOrgTx(ctx, tx, org, kind, scopeID); err != nil {
		return contentkey.Record{}, err
	}
	curSeq, curHead, err := e.chainHeadTx(ctx, tx, kind, scopeID)
	if err != nil {
		return contentkey.Record{}, err
	}
	seq := recordSeq(rec)
	if seq != curSeq+1 {
		return contentkey.Record{}, ErrChainConflict
	}
	if curSeq > 0 && len(curHead) == 32 {
		prevs := rec.PreviousHashes()
		matched := false
		for _, p := range prevs {
			if bytes.Equal(p[:], curHead) {
				matched = true
				break
			}
		}
		if !matched {
			return contentkey.Record{}, ErrChainConflict
		}
	}
	if err := e.chainRoom(rec.Type, use, seq); err != nil {
		return contentkey.Record{}, err
	}
	if kind == "bundle" {
		if err := e.checkBundleAddressTx(ctx, tx, scopeID, string(rec.Field("email"))); err != nil {
			return contentkey.Record{}, err
		}
	}
	h := rec.Hash()
	if kind == "pins" {
		if len(sealed) == 0 || akv == 0 {
			return contentkey.Record{}, ErrInvalidParts
		}
		if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO account_chain_records (user_id, chain, seq, hash, record, sealed, account_key_version, created_at)
VALUES (?, 'pins', ?, ?, ?, ?, ?, ?)`), scopeID, seq, h[:], raw, sealed, akv, now); err != nil {
			if isUniqueViolation(err) {
				return contentkey.Record{}, ErrChainConflict
			}
			return contentkey.Record{}, err
		}
		return rec, nil
	}
	cols, marks, args := "", "", []any{scopeID, kind, seq, h[:], raw, now}
	if table == groupKeyTables.chains || table == calendarKeyTables.chains {
		cols, marks, args = ", signer", ", ?", append(args, recordSigner(rec))
	}
	if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO `+table+` (`+col+`, chain, seq, hash, record, created_at`+cols+`) VALUES (?, ?, ?, ?, ?, ?`+marks+`)`), args...); err != nil {
		if isUniqueViolation(err) {
			return contentkey.Record{}, ErrChainConflict
		}
		return contentkey.Record{}, err
	}
	return rec, nil
}

// checkBundleAddressTx refuses, in multi-tenant mode, a bundle that names another address than its account has.
// It takes no lock on the account: an address that changes just after is one that changed after the bundle.
func (e *e2eeStore) checkBundleAddressTx(ctx context.Context, tx *sql.Tx, userID, email string) error {
	var mode, address string
	if err := tx.QueryRowContext(ctx, e.q(`SELECT COALESCE((SELECT value FROM server_settings WHERE key = ?), ''), email FROM users WHERE id = ?`),
		TenancySetting, userID).Scan(&mode, &address); err != nil {
		return err
	}
	if mode != "single" && !strings.EqualFold(email, address) {
		return ErrAddressChanged
	}
	return nil
}

// validateSlotWrite is shared by insert-only setup and all slot/chain upserts.
func (e *e2eeStore) validateSlotWrite(ctx context.Context, tx *sql.Tx, org OrgID, slot E2EEKeySlot) error {
	if err := e.checkUserOrg(ctx, tx, org, slot.UserID); err != nil {
		return err
	}
	if err := keySize([]byte(slot.SlotID), slot.Wrapped, []byte(slot.Params), slot.PublicKey, slot.AccountWrap, slot.AccountWrapRecord); err != nil {
		return err
	}
	var mode string
	if err := tx.QueryRowContext(ctx, e.q(`SELECT COALESCE((SELECT value FROM server_settings WHERE key = ?), '')`), TenancySetting).Scan(&mode); err != nil {
		return err
	}
	if mode == "multi" {
		if (slot.Kind == "keyring" && slot.SlotID == "keyring") || (slot.Kind == "device" && slot.SlotID != "keyring") {
			return nil
		}
		return ErrInvalidParts
	}
	if mode != "single" || slot.Kind == "keyring" {
		return ErrInvalidParts
	}
	switch slot.Kind {
	case "passphrase", "password", "apppass", "mcp", "session", "transition":
		if e.store.requireSealed.Load() {
			return ErrPlaintextRefused
		}
	}
	return nil
}

func (e *e2eeStore) upsertSlotTx(ctx context.Context, tx *sql.Tx, org OrgID, s E2EEKeySlot, now time.Time) (added int, err error) {
	if err := e.validateSlotWrite(ctx, tx, org, s); err != nil {
		return 0, err
	}
	if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(*) FROM key_slots WHERE user_id = ? AND slot_id = ?`), s.UserID, s.SlotID).Scan(&added); err != nil {
		return 0, err
	}
	added = 1 - added
	if s.CreatedAt.IsZero() {
		s.CreatedAt = now
	}
	if s.Wrapped == nil {
		s.Wrapped = []byte{}
	}
	_, err = tx.ExecContext(ctx, e.q(`INSERT INTO key_slots (user_id, slot_id, kind, wrapped, params, created_at, last_used_at, public_key, account_wrap, account_key_version, account_wrap_record)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id, slot_id) DO UPDATE SET kind = excluded.kind, wrapped = excluded.wrapped, params = excluded.params,
public_key = excluded.public_key, account_wrap = excluded.account_wrap, account_key_version = excluded.account_key_version,
account_wrap_record = excluded.account_wrap_record`),
		s.UserID, s.SlotID, s.Kind, s.Wrapped, s.Params, s.CreatedAt, utcPtr(s.LastUsedAt), s.PublicKey, s.AccountWrap, s.AccountKeyVersion, s.AccountWrapRecord)
	return added, err
}

func (e *e2eeStore) upsertAccountKeyTx(ctx context.Context, tx *sql.Tx, org OrgID, ak *E2EEKeyVersion, now time.Time) error {
	if ak == nil {
		return nil
	}
	if err := e.checkUserOrg(ctx, tx, org, ak.ScopeID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, e.q(`INSERT INTO account_keys (user_id, public_key, created_at, key_version) VALUES (?, ?, ?, ?)
ON CONFLICT (user_id) DO UPDATE SET public_key = excluded.public_key, key_version = excluded.key_version`),
		ak.ScopeID, ak.PublicKey, now, ak.Version)
	return err
}

func (e *e2eeStore) putPreviousKeyTx(ctx context.Context, tx *sql.Tx, org OrgID, pk *E2EEPreviousKey) (added int, err error) {
	if pk == nil {
		return 0, nil
	}
	if err := e.checkUserOrg(ctx, tx, org, pk.UserID); err != nil {
		return 0, err
	}
	if err := wrapSize(pk.SealedSeed, pk.Record); err != nil {
		return 0, err
	}
	// Single-tenant installs retain the legacy replacement semantics. A hosted
	// history row belongs to the first committed write for this key version.
	result, err := tx.ExecContext(ctx, e.q(`INSERT INTO account_previous_keys (user_id, key_version, sealed_seed, record) VALUES (?, ?, ?, ?)
ON CONFLICT (user_id, key_version) DO UPDATE SET sealed_seed = excluded.sealed_seed, record = excluded.record
WHERE EXISTS (SELECT 1 FROM server_settings WHERE key = ? AND value = 'single')`),
		pk.UserID, pk.KeyVersion, pk.SealedSeed, pk.Record, TenancySetting)
	if err != nil {
		return 0, err
	}
	writes, err := result.RowsAffected()
	if err != nil || writes != 0 {
		return 1, err // on a hosted server, the only one that counts, a write is a new row
	}
	var seed, record []byte
	if err := tx.QueryRowContext(ctx, e.q(`SELECT sealed_seed, record FROM account_previous_keys WHERE user_id = ? AND key_version = ?`),
		pk.UserID, pk.KeyVersion).Scan(&seed, &record); err != nil {
		return 0, err
	}
	if !bytes.Equal(seed, pk.SealedSeed) || !bytes.Equal(record, pk.Record) {
		return 0, ErrChainConflict
	}
	return 0, nil
}

func (e *e2eeStore) AppendChainRecord(ctx context.Context, org OrgID, req AppendChainRequest) error {
	tx, err := e.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := e.checkOrgActive(ctx, tx, org); err != nil {
		return err
	}
	if err := e.store.lockKey(ctx, tx, orgLockKey(org)); err != nil {
		return err
	}
	if err := req.Writer.ask(ctx, e.store, tx, org); err != nil {
		return err
	}
	rec, err := contentkey.DecodeRecord(req.Record)
	if err != nil {
		return ErrChainConflict
	}
	if err := e.checkCutoffsTx(ctx, tx, org, rec); err != nil {
		return err
	}
	// EE22 (round 14 Opus N5, round 15 Neon M2): refuse an org-root genesis, policy or re-root
	// moving to admin-signed while any personal calendar in the org is granted to a group.
	// Checked atomically under orgLockKey(org); returns only the count, never the graph.
	if req.ChainKind == "org-root" && rec.Type == contentkey.TypeOrgRoot {
		action := string(rec.Field("action"))
		if (action == "genesis" || action == "policy" || action == "re-root") && string(rec.Field("share policy")) == "admin-signed" {
			var n int
			if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(DISTINCT cg.calendar_id) FROM calendar_grants cg JOIN calendars c ON c.id = cg.calendar_id WHERE c.org_id = ? AND c.owner_kind = 'user'`), org).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return &PersonalGroupGrantsError{Count: n}
			}
		}
	}
	isAccountChain := req.ChainKind == "bundle" || req.ChainKind == "device" || req.ChainKind == "slot" || req.ChainKind == "pins"
	// Bind every piggybacked key, wrap, slot, previous-key and pins update to req.ChainKind and
	// req.ScopeID so one chain record can never modify another account's, calendar's or group's
	// key material or clear another scope's rotate_required flag.
	if req.PinsUpdate != nil {
		if req.ChainKind != "device" || req.PinsUpdate.UserID != req.ScopeID {
			return ErrChainConflict
		}
	}
	if req.AccountKey != nil {
		if !isAccountChain || req.AccountKey.ScopeID != req.ScopeID {
			return ErrChainConflict
		}
	}
	for _, s := range req.SlotUpserts {
		if !isAccountChain || s.UserID != req.ScopeID {
			return ErrChainConflict
		}
	}
	if req.PreviousKey != nil {
		if !isAccountChain || req.PreviousKey.UserID != req.ScopeID {
			return ErrChainConflict
		}
	}
	if req.CalendarKey != nil {
		if req.ChainKind != "calendar" || req.CalendarKey.ScopeID != req.ScopeID ||
			req.CalendarKey.Version != rec.FieldInt("version") ||
			!bytes.Equal(req.CalendarKey.PublicKey, rec.Field("public key")) {
			return ErrChainConflict
		}
	}
	replaces := false
	if rec.Type == contentkey.TypeChain {
		reason := string(rec.Field("reason"))
		replaces = reason == "rotate" || reason == "reset" || reason == "resolve"
	}
	if len(req.SealedMetadata) != 0 {
		v, ok := contentkey.CalendarMetaVersion(req.SealedMetadata)
		if !ok {
			return ErrPlaintextRefused
		}
		if req.CalendarKey == nil || !replaces || v != req.CalendarKey.Version {
			return ErrInvalidParts
		}
	}
	if req.GroupKey != nil {
		if req.ChainKind != "group" || req.GroupKey.ScopeID != req.ScopeID ||
			req.GroupKey.Version != rec.FieldInt("version") ||
			!bytes.Equal(req.GroupKey.PublicKey, rec.Field("public key")) {
			return ErrChainConflict
		}
	}
	for _, w := range req.CalendarWraps {
		if req.ChainKind != "calendar" || w.CalendarID != req.ScopeID {
			return ErrChainConflict
		}
	}
	for _, w := range req.CalendarGroupWraps {
		if req.ChainKind != "calendar" || w.CalendarID != req.ScopeID {
			return ErrChainConflict
		}
	}
	for _, w := range req.GroupWraps {
		if req.ChainKind != "group" || w.GroupID != req.ScopeID {
			return ErrChainConflict
		}
	}

	now := time.Now().UTC()
	use := useOf(rec)
	if use == usesLess {
		if err := removalSize(req.Record, rec, maxRemoval); err != nil {
			return err
		}
	}
	if other, err := e.byOther(ctx, tx, req.ChainKind, req.ScopeID, req.ActorUserID); err != nil {
		return err
	} else if other {
		use = usesOther
	} else if use == usesSame {
		if due, err := e.afterRemoval(ctx, tx, req); err != nil {
			return err
		} else if due {
			use = usesLess
		}
	}
	if _, err := e.insertChainRecordTx(ctx, tx, org, req.ChainKind, req.ScopeID, req.Record, req.Sealed, req.AccountKeyVersion, use, now); err != nil {
		return err
	}
	if req.PinsUpdate != nil {
		if _, err := e.insertChainRecordTx(ctx, tx, org, "pins", req.ScopeID, req.PinsUpdate.Record, req.PinsUpdate.Sealed, req.PinsUpdate.AccountKeyVersion, max(use, usesSame), now); err != nil {
			return err
		}
	}
	if err := e.upsertAccountKeyTx(ctx, tx, org, req.AccountKey, now); err != nil {
		return err
	}
	if req.CalendarKey != nil {
		if err := e.checkCalendarOrg(ctx, tx, org, req.ScopeID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO calendar_keys (calendar_id, version, public_key, exposed) VALUES (?, ?, ?, FALSE)
ON CONFLICT (calendar_id, version) DO NOTHING`), req.ScopeID, req.CalendarKey.Version, req.CalendarKey.PublicKey); err != nil {
			return err
		}
		if replaces {
			if _, err := tx.ExecContext(ctx, e.q(`UPDATE calendars SET rotate_required = FALSE WHERE id = ? AND org_id = ?`), req.ScopeID, org); err != nil {
				return err
			}
		}
		if len(req.SealedMetadata) != 0 {
			if _, err := tx.ExecContext(ctx, e.q(`UPDATE calendars SET sealed_metadata = ? WHERE id = ? AND org_id = ?`), req.SealedMetadata, req.ScopeID, org); err != nil {
				return err
			}
		}
	}
	if req.GroupKey != nil {
		if err := e.checkActiveGroupOrg(ctx, tx, org, req.ScopeID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO group_keys (group_id, version, public_key) VALUES (?, ?, ?)
ON CONFLICT (group_id, version) DO NOTHING`), req.ScopeID, req.GroupKey.Version, req.GroupKey.PublicKey); err != nil {
			return err
		}
		if replaces {
			if _, err := tx.ExecContext(ctx, e.q(`UPDATE groups SET rotate_required = FALSE WHERE id = ? AND org_id = ?`), req.ScopeID, org); err != nil {
				return err
			}
		}
	}
	if err := e.validateAndCommitWrapsTx(ctx, tx, org, req, rec, now); err != nil {
		return err
	}
	if req.ChainKind == "grant" {
		if err := e.applyGrantSideEffectsTx(ctx, tx, org, req.ScopeID, req.ActorUserID, rec, req.Narrowed, now); err != nil {
			return err
		}
	}
	if req.ChainKind == "roster" {
		if req.SharingClosed && string(rec.Field("action")) == "add" {
			var n int
			if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(1) FROM calendar_grants cg JOIN calendars c ON c.id = cg.calendar_id
WHERE cg.group_id = ? AND c.org_id = ? AND c.owner_kind = 'user'`), req.ScopeID, org).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return ErrSharingClosed
			}
		}
		if err := e.applyRosterSideEffectsTx(ctx, tx, org, req.ScopeID, req.ActorUserID, rec, req.Narrowed, now); err != nil {
			return err
		}
	}
	added, err := e.putKeyRowsTx(ctx, tx, org, req.SlotUpserts, req.PreviousKey, now)
	if err != nil {
		return err
	}
	if req.MarkCalendarRotate && (req.ChainKind == "grant" || req.ChainKind == "calendar") {
		if _, err := tx.ExecContext(ctx, e.q(`UPDATE calendars SET rotate_required = TRUE WHERE id = ? AND org_id = ?`), req.ScopeID, org); err != nil {
			return err
		}
	}
	if req.MarkGroupRotate && (req.ChainKind == "roster" || req.ChainKind == "group") {
		if _, err := tx.ExecContext(ctx, e.q(`UPDATE groups SET rotate_required = TRUE WHERE id = ? AND org_id = ?`), req.ScopeID, org); err != nil {
			return err
		}
	}
	if req.ChainKind == "device" {
		for _, devID := range req.RevokedDevices {
			if devID == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO revoked_devices (user_id, device_id, revoked_at) VALUES (?, ?, ?) ON CONFLICT (user_id, device_id) DO NOTHING`),
				req.ScopeID, devID, now); err != nil {
				return err
			}
		}
	}
	if use == usesLess && req.PinsUpdate != nil && len(req.PinsUpdate.Record)+len(req.PinsUpdate.Sealed) > maxRemoval {
		use = usesSame // the room kept for removals is not for large pins that come along
	}
	if err := e.keyRoom(ctx, tx, req.ChainKind, req.ScopeID, req.ActorUserID, use, added); err != nil {
		return err
	}
	return tx.Commit()
}

// putKeyRowsTx writes the slots and the previous key that come with a chain record.
func (e *e2eeStore) putKeyRowsTx(ctx context.Context, tx *sql.Tx, org OrgID, slots []E2EEKeySlot, pk *E2EEPreviousKey, now time.Time) (added keyRows, err error) {
	for _, s := range slots {
		n, err := e.upsertSlotTx(ctx, tx, org, s, now)
		if err != nil {
			return added, err
		}
		added.slots += n
	}
	added.previous, err = e.putPreviousKeyTx(ctx, tx, org, pk)
	return added, err
}

// insertResetRecordTx writes a device or slot record of a new identity. All of them may use the room kept
// for taking access away, so all are held to its size.
func (e *e2eeStore) insertResetRecordTx(ctx context.Context, tx *sql.Tx, org OrgID, kind, userID string, raw []byte, now time.Time) (contentkey.Record, error) {
	rec, err := e.insertChainRecordTx(ctx, tx, org, kind, userID, raw, nil, 0, usesLess, now)
	if err == nil {
		err = removalSize(raw, rec, maxRemoval)
	}
	return rec, err
}

// CommitIdentityReset commits an identity-changing bundle together with its device revokes/add
// and slot removes/adds as one compare-and-set (EE18).
func (e *e2eeStore) CommitIdentityReset(ctx context.Context, org OrgID, userID string, req IdentityResetRequest) error {
	tx, err := e.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := e.checkUserOrg(ctx, tx, org, userID); err != nil {
		return err
	}
	if err := e.store.lockKey(ctx, tx, orgLockKey(org)); err != nil {
		return err
	}
	bundleRec, err := contentkey.DecodeRecord(req.BundleRecord)
	if err != nil || bundleRec.Type != contentkey.TypeBundle || bundleRec.Scope != string(org) || string(bundleRec.Field("account ID")) != userID {
		return ErrChainConflict
	}
	// Check the bundle's and every device record's cutoffs against the PRE-RESET heads first (EE18).
	if err := e.checkCutoffsTx(ctx, tx, org, bundleRec); err != nil {
		return err
	}
	for _, raw := range req.DeviceRecords {
		devRec, err := contentkey.DecodeRecord(raw)
		if err != nil || devRec.Type != contentkey.TypeDevice || devRec.Scope != string(org) || !recordScopeMatch("device", userID, devRec) {
			return ErrChainConflict
		}
		if err := e.checkCutoffsTx(ctx, tx, org, devRec); err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	var lastDevHash, lastSlotHash []byte
	for _, raw := range req.DeviceRecords {
		r, err := e.insertResetRecordTx(ctx, tx, org, "device", userID, raw, now)
		if err != nil {
			return err
		}
		h := r.Hash()
		lastDevHash = h[:]
	}
	for _, raw := range req.SlotRecords {
		r, err := e.insertResetRecordTx(ctx, tx, org, "slot", userID, raw, now)
		if err != nil {
			return err
		}
		h := r.Hash()
		lastSlotHash = h[:]
	}
	// Verify the bundle's post-reset device/slot head hashes match what was just committed.
	if dh := bundleRec.Field("device chain head hash"); len(dh) > 0 && len(lastDevHash) > 0 && !bytes.Equal(dh, lastDevHash) {
		return ErrChainConflict
	}
	if sh := bundleRec.Field("slot chain head hash"); len(sh) > 0 && len(lastSlotHash) > 0 && !bytes.Equal(sh, lastSlotHash) {
		return ErrChainConflict
	}
	if req.AccountKey != nil && req.AccountKey.ScopeID != userID {
		return ErrChainConflict
	}
	for _, s := range req.SlotUpserts {
		if s.UserID != userID {
			return ErrChainConflict
		}
	}
	if req.PreviousKey != nil && req.PreviousKey.UserID != userID {
		return ErrChainConflict
	}
	if req.PinsUpdate != nil && req.PinsUpdate.UserID != userID {
		return ErrChainConflict
	}
	if err := removalSize(req.BundleRecord, bundleRec, maxResetBundle); err != nil {
		return err
	}
	if _, err := e.insertChainRecordTx(ctx, tx, org, "bundle", userID, req.BundleRecord, nil, 0, usesLess, now); err != nil {
		return err
	}
	if err := e.upsertAccountKeyTx(ctx, tx, org, req.AccountKey, now); err != nil {
		return err
	}
	added, err := e.putKeyRowsTx(ctx, tx, org, req.SlotUpserts, req.PreviousKey, now)
	if err != nil {
		return err
	}
	if req.PinsUpdate != nil {
		if _, err := e.insertChainRecordTx(ctx, tx, org, "pins", userID, req.PinsUpdate.Record, req.PinsUpdate.Sealed, req.PinsUpdate.AccountKeyVersion, usesLess, now); err != nil {
			return err
		}
	}
	for _, devID := range req.RevokedIDs {
		if devID == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO revoked_devices (user_id, device_id, revoked_at) VALUES (?, ?, ?) ON CONFLICT (user_id, device_id) DO NOTHING`),
			userID, devID, now); err != nil {
			return err
		}
	}
	if req.PreviousKey == nil {
		if err := e.queueResetPendingSharesTx(ctx, tx, userID, now); err != nil {
			return err
		}
	}
	if err := e.keyRoom(ctx, tx, "bundle", userID, userID, usesLess, added); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkDeviceRevoked durably records a device as revoked in its own transaction before a revoke
// record's cutoff CAS runs, so the server stops accepting the revoked device immediately (EE9(1)).
// The org lock puts it before or after every phone's write the device vouches for (checkPhoneSigner).
func (e *e2eeStore) MarkDeviceRevoked(ctx context.Context, org OrgID, userID, deviceID string) error {
	if deviceID == "" {
		return ErrNotFound
	}
	tx, err := e.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := e.store.lockKey(ctx, tx, orgLockKey(org)); err != nil {
		return err
	}
	if err := e.checkUserOrg(ctx, tx, org, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO revoked_devices (user_id, device_id, revoked_at) VALUES (?, ?, ?) ON CONFLICT (user_id, device_id) DO NOTHING`),
		userID, deviceID, time.Now().UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

// IsDeviceRevoked runs on every bound native request, so the org gate, the membership check
// and the revocation lookup share one round trip with checkUserOrg's semantics.
func (e *e2eeStore) IsDeviceRevoked(ctx context.Context, org OrgID, userID, deviceID string) (bool, error) {
	if org == "" {
		return false, ErrNotFound
	}
	gate := e.gate(ctx)
	var active, member, revoked bool
	if err := e.store.db.QueryRowContext(ctx, e.q(`SELECT `+gate+`,
EXISTS (SELECT 1 FROM users WHERE id = ? AND org_id = ?),
EXISTS (SELECT 1 FROM revoked_devices WHERE user_id = ? AND device_id = ?)`),
		org, userID, org, userID, deviceID).Scan(&active, &member, &revoked); err != nil {
		return false, err
	}
	if !active || !member {
		return false, ErrNotFound
	}
	return revoked, nil
}

// HasKeyringEnrollment checks the two durable markers of a committed hosted bootstrap
// in one snapshot. A legacy device or a partially populated account cannot unlock writes.
func (e *e2eeStore) HasKeyringEnrollment(ctx context.Context, org OrgID, userID string) (bool, error) {
	var enrolled bool
	err := e.store.db.QueryRowContext(ctx, e.q(`SELECT EXISTS (
SELECT 1 FROM users u JOIN key_slots s ON s.user_id = u.id
WHERE u.org_id = ? AND u.id = ? AND s.slot_id = 'keyring' AND s.kind = 'keyring'
AND EXISTS (SELECT 1 FROM account_chain_records b WHERE b.user_id = u.id AND b.chain = 'bundle'))`), org, userID).Scan(&enrolled)
	return enrolled, err
}

// AccountAuthState collapses orgServes, user org membership, HasKeyringEnrollment,
// IsDeviceRevoked (EE9(1)), and bundle/device ChainHead lookups into one database round-trip.
func (e *e2eeStore) AccountAuthState(ctx context.Context, org OrgID, userID, deviceID string) (AccountAuthState, error) {
	if org == "" {
		return AccountAuthState{}, nil
	}
	gate := e.gate(ctx)
	var st AccountAuthState
	var bSeq, dSeq int64
	err := e.store.db.QueryRowContext(ctx, e.q(`SELECT `+gate+`,
EXISTS (SELECT 1 FROM users WHERE id = ? AND org_id = ?),
EXISTS (SELECT 1 FROM key_slots s WHERE s.user_id = ? AND s.slot_id = 'keyring' AND s.kind = 'keyring'
        AND EXISTS (SELECT 1 FROM account_chain_records b WHERE b.user_id = ? AND b.chain = 'bundle')),
CASE WHEN ? <> '' THEN EXISTS (SELECT 1 FROM revoked_devices WHERE user_id = ? AND device_id = ?) ELSE FALSE END,
COALESCE((SELECT seq FROM account_chain_records WHERE user_id = ? AND chain = 'bundle' ORDER BY seq DESC LIMIT 1), 0),
(SELECT hash FROM account_chain_records WHERE user_id = ? AND chain = 'bundle' ORDER BY seq DESC LIMIT 1),
COALESCE((SELECT seq FROM account_chain_records WHERE user_id = ? AND chain = 'device' ORDER BY seq DESC LIMIT 1), 0),
(SELECT hash FROM account_chain_records WHERE user_id = ? AND chain = 'device' ORDER BY seq DESC LIMIT 1)`),
		org,
		userID, org,
		userID, userID,
		deviceID, userID, deviceID,
		userID, userID,
		userID, userID,
	).Scan(&st.OrgActive, &st.UserInOrg, &st.KeyringEnrolled, &st.DeviceRevoked, &bSeq, &st.BundleHash, &dSeq, &st.DeviceHash)
	if err != nil {
		return AccountAuthState{}, err
	}
	st.BundleSeq = uint64(bSeq)
	st.DeviceSeq = uint64(dSeq)
	return st, nil
}

func (e *e2eeStore) ListAccountKeySlots(ctx context.Context, org OrgID, userID string) ([]E2EEKeySlot, error) {
	q := e.db()
	if err := e.checkUserOrg(ctx, q, org, userID); err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, e.q(`SELECT user_id, slot_id, kind, wrapped, params, created_at, last_used_at, public_key, account_wrap, account_key_version, account_wrap_record
FROM key_slots WHERE user_id = ? ORDER BY created_at, slot_id`), userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []E2EEKeySlot
	for rows.Next() {
		var s E2EEKeySlot
		var last sql.NullTime
		var akv sql.NullInt64
		if err := rows.Scan(&s.UserID, &s.SlotID, &s.Kind, &s.Wrapped, &s.Params, &s.CreatedAt, &last, &s.PublicKey, &s.AccountWrap, &akv, &s.AccountWrapRecord); err != nil {
			return nil, err
		}
		if last.Valid {
			t := last.Time
			s.LastUsedAt = &t
		}
		if akv.Valid && akv.Int64 > 0 {
			s.AccountKeyVersion = uint64(akv.Int64)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (e *e2eeStore) CreateAccountKeySlot(ctx context.Context, org OrgID, slot E2EEKeySlot) error {
	tx, err := e.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := e.store.lockKey(ctx, tx, orgLockKey(org)); err != nil { // keyRoom counts
		return err
	}
	if err := e.validateSlotWrite(ctx, tx, org, slot); err != nil {
		return err
	}
	if slot.CreatedAt.IsZero() {
		slot.CreatedAt = time.Now().UTC()
	}
	if slot.Wrapped == nil {
		slot.Wrapped = []byte{}
	}
	if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO key_slots (user_id, slot_id, kind, wrapped, params, created_at, last_used_at, public_key, account_wrap, account_key_version, account_wrap_record)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		slot.UserID, slot.SlotID, slot.Kind, slot.Wrapped, slot.Params, slot.CreatedAt, utcPtr(slot.LastUsedAt), slot.PublicKey, slot.AccountWrap, slot.AccountKeyVersion, slot.AccountWrapRecord); err != nil {
		if isUniqueViolation(err) {
			return ErrAlreadyExists
		}
		return err
	}
	if err := e.keyRoom(ctx, tx, "slot", slot.UserID, slot.UserID, usesMore, keyRows{slots: 1}); err != nil {
		return err
	}
	return tx.Commit()
}

func (e *e2eeStore) UpsertAccountKeySlot(ctx context.Context, org OrgID, slot E2EEKeySlot) error {
	tx, err := e.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := e.store.lockKey(ctx, tx, orgLockKey(org)); err != nil { // keyRoom counts
		return err
	}
	added, err := e.upsertSlotTx(ctx, tx, org, slot, time.Now().UTC())
	if err != nil {
		return err
	}
	use := usesMore
	if added == 0 {
		use = usesSame
	}
	if err := e.keyRoom(ctx, tx, "slot", slot.UserID, slot.UserID, use, keyRows{slots: added}); err != nil {
		return err
	}
	return tx.Commit()
}

func (e *e2eeStore) ListAccountPreviousKeys(ctx context.Context, org OrgID, userID string) ([]E2EEPreviousKey, error) {
	q := e.db()
	if err := e.checkUserOrg(ctx, q, org, userID); err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, e.q(`SELECT user_id, key_version, sealed_seed, record FROM account_previous_keys WHERE user_id = ? ORDER BY key_version ASC`), userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []E2EEPreviousKey
	for rows.Next() {
		var pk E2EEPreviousKey
		if err := rows.Scan(&pk.UserID, &pk.KeyVersion, &pk.SealedSeed, &pk.Record); err != nil {
			return nil, err
		}
		out = append(out, pk)
	}
	return out, rows.Err()
}

func (e *e2eeStore) PutAccountPreviousKey(ctx context.Context, org OrgID, pk E2EEPreviousKey) error {
	tx, err := e.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := e.store.lockKey(ctx, tx, orgLockKey(org)); err != nil { // keyRoom counts
		return err
	}
	added, err := e.putPreviousKeyTx(ctx, tx, org, &pk)
	if err != nil {
		return err
	}
	if err := e.keyRoom(ctx, tx, "slot", pk.UserID, pk.UserID, usesSame, keyRows{previous: added}); err != nil {
		return err
	}
	return tx.Commit()
}

// ListAccountWraps returns wraps addressed to userID (and to groups userID currently belongs to),
// excluding former custody wraps unless includeFormerHandover is set (Chain core item 4, EE6).
// When includeFormerHandover is true, former calendar-group wraps (and the corresponding former
// group wraps) are served ONLY for non-personal calendars that currently have no active key holders.
func (e *e2eeStore) ListAccountWraps(ctx context.Context, org OrgID, userID string, includeFormerHandover bool) (E2EEWraps, error) {
	var out E2EEWraps
	q := e.db()
	if err := e.checkUserOrg(ctx, q, org, userID); err != nil {
		return out, err
	}
	rows, err := q.QueryContext(ctx, e.q(`SELECT h.calendar_id, h.version, h.user_id, h.wrapped_seed, COALESCE(h.wrapper_id, ''), COALESCE(h.wrapper_device, ''), h.wrap_record, h.former
FROM calendar_key_holders h JOIN calendars c ON c.id = h.calendar_id
WHERE h.user_id = ? AND c.org_id = ? AND h.former = FALSE
  AND (c.owner_id = ? OR EXISTS (SELECT 1 FROM calendar_account_grants ag WHERE ag.calendar_id = c.id AND ag.user_id = ?))
ORDER BY h.calendar_id, h.version`), userID, org, userID, userID)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var w E2EECalendarWrap
		if err := rows.Scan(&w.CalendarID, &w.Version, &w.UserID, &w.WrappedSeed, &w.WrapperID, &w.WrapperDevice, &w.WrapRecord, &w.Former); err != nil {
			rows.Close()
			return out, err
		}
		out.Calendar = append(out.Calendar, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}

	grows, err := q.QueryContext(ctx, e.q(`SELECT h.group_id, h.version, h.user_id, h.wrapped_seed, h.wrapper_id, h.wrapper_device, h.wrap_record, h.former
FROM group_key_holders h JOIN groups g ON g.id = h.group_id
WHERE h.user_id = ? AND g.org_id = ? AND h.former = FALSE
  AND (
    (g.deleted_at IS NULL AND EXISTS (SELECT 1 FROM group_members gm WHERE gm.group_id = h.group_id AND gm.user_id = ? AND gm.org_id = ?))
    OR (?
      AND (g.deleted_at IS NOT NULL OR EXISTS (SELECT 1 FROM group_members gm WHERE gm.group_id = h.group_id AND gm.user_id = ? AND gm.org_id = ?))
      AND EXISTS (
        SELECT 1 FROM calendar_group_key_holders cg
        JOIN calendars c ON c.id = cg.calendar_id
        WHERE cg.group_id = h.group_id AND cg.former = TRUE
          AND c.org_id = ? AND c.owner_kind <> 'user'
          AND NOT EXISTS (SELECT 1 FROM calendar_key_holders ch WHERE ch.calendar_id = c.id AND ch.former = FALSE)
          AND NOT EXISTS (SELECT 1 FROM calendar_group_key_holders cgh JOIN calendar_grants g2 ON g2.calendar_id = cgh.calendar_id AND g2.group_id = cgh.group_id WHERE cgh.calendar_id = c.id AND cgh.former = FALSE)
      ))
  )
ORDER BY h.group_id, h.version`), userID, org, userID, org, includeFormerHandover, userID, org, org)
	if err != nil {
		return out, err
	}
	for grows.Next() {
		var w E2EEGroupWrap
		if err := grows.Scan(&w.GroupID, &w.Version, &w.UserID, &w.WrappedSeed, &w.WrapperID, &w.WrapperDevice, &w.WrapRecord, &w.Former); err != nil {
			grows.Close()
			return out, err
		}
		out.Group = append(out.Group, w)
	}
	grows.Close()
	if err := grows.Err(); err != nil {
		return out, err
	}

	cgrows, err := q.QueryContext(ctx, e.q(`SELECT h.calendar_id, h.version, h.group_id, h.wrapped_seed, h.wrapper_id, h.wrapper_device, h.wrap_record, h.former
FROM calendar_group_key_holders h
JOIN calendars c ON c.id = h.calendar_id
JOIN groups g ON g.id = h.group_id
WHERE c.org_id = ? AND g.org_id = ?
  AND (
    (h.former = FALSE AND g.deleted_at IS NULL
      AND EXISTS (SELECT 1 FROM group_members gm WHERE gm.group_id = h.group_id AND gm.user_id = ? AND gm.org_id = ?)
      AND EXISTS (SELECT 1 FROM calendar_grants cg WHERE cg.calendar_id = h.calendar_id AND cg.group_id = h.group_id))
    OR (? AND h.former = TRUE AND c.owner_kind <> 'user'
      AND (g.deleted_at IS NOT NULL OR EXISTS (SELECT 1 FROM group_members gm WHERE gm.group_id = h.group_id AND gm.user_id = ? AND gm.org_id = ?))
      AND EXISTS (SELECT 1 FROM group_key_holders gh WHERE gh.group_id = h.group_id AND gh.user_id = ? AND gh.former = FALSE)
      AND NOT EXISTS (SELECT 1 FROM calendar_key_holders ch WHERE ch.calendar_id = c.id AND ch.former = FALSE)
      AND NOT EXISTS (SELECT 1 FROM calendar_group_key_holders cgh JOIN calendar_grants g2 ON g2.calendar_id = cgh.calendar_id AND g2.group_id = cgh.group_id WHERE cgh.calendar_id = c.id AND cgh.former = FALSE))
  )
ORDER BY h.calendar_id, h.version, h.group_id`), org, org, userID, org, includeFormerHandover, userID, org, userID)
	if err != nil {
		return out, err
	}
	for cgrows.Next() {
		var w E2EECalendarGroupWrap
		if err := cgrows.Scan(&w.CalendarID, &w.Version, &w.GroupID, &w.WrappedSeed, &w.WrapperID, &w.WrapperDevice, &w.WrapRecord, &w.Former); err != nil {
			cgrows.Close()
			return out, err
		}
		out.CalendarGroup = append(out.CalendarGroup, w)
	}
	cgrows.Close()
	return out, cgrows.Err()
}

// ListPendingShares returns pending share work items visible to userID:
//   - CalendarAccount / CalendarGroup: ONLY to write-authorized holders (owner, editor, manager —
//     never readers, EE21) or former-group handover holders on holderless non-personal calendars (EE6).
//   - GroupMember: to active members who hold a non-former wrap of that group key version.
func (e *e2eeStore) ListPendingShares(ctx context.Context, org OrgID, userID string) (E2EEPendingShares, error) {
	var out E2EEPendingShares
	if err := e.checkUserOrg(ctx, e.store.db, org, userID); err != nil {
		return out, err
	}
	const calShareAuth = `(
  (c.owner_kind = 'user' AND c.owner_id = ?)
  OR EXISTS (SELECT 1 FROM calendar_account_grants ag WHERE ag.calendar_id = c.id AND ag.user_id = ? AND ag.role IN ('editor', 'manager'))
  OR EXISTS (
    SELECT 1 FROM calendar_grants cg
    JOIN groups g ON g.id = cg.group_id
    JOIN group_members gm ON gm.group_id = cg.group_id AND gm.user_id = ? AND gm.org_id = ?
    WHERE cg.calendar_id = c.id AND g.deleted_at IS NULL AND cg.role IN ('editor', 'manager')
  )
  OR (c.owner_kind <> 'user'
    AND NOT EXISTS (SELECT 1 FROM calendar_key_holders ch WHERE ch.calendar_id = c.id AND ch.former = FALSE)
    AND NOT EXISTS (SELECT 1 FROM calendar_group_key_holders cgh JOIN calendar_grants g2 ON g2.calendar_id = cgh.calendar_id AND g2.group_id = cgh.group_id WHERE cgh.calendar_id = c.id AND cgh.former = FALSE)
    AND EXISTS (
      SELECT 1 FROM calendar_group_key_holders fcg
      JOIN groups fg ON fg.id = fcg.group_id
      JOIN group_key_holders fgh ON fgh.group_id = fcg.group_id AND fgh.user_id = ? AND fgh.former = FALSE
      WHERE fcg.calendar_id = c.id AND fcg.former = TRUE
        AND (fg.deleted_at IS NOT NULL OR EXISTS (SELECT 1 FROM group_members fgm WHERE fgm.group_id = fg.id AND fgm.user_id = ? AND fgm.org_id = ?))
    )
  )
)`
	rows, err := e.store.db.QueryContext(ctx, e.q(`SELECT p.calendar_id, p.user_id, p.version, p.queued_at
FROM pending_calendar_account_shares p JOIN calendars c ON c.id = p.calendar_id
WHERE c.org_id = ? AND `+calShareAuth+`
ORDER BY p.queued_at, p.calendar_id, p.user_id, p.version`), org, userID, userID, userID, org, userID, userID, org)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var s E2EEPendingShare
		if err := rows.Scan(&s.CalendarID, &s.UserID, &s.Version, &s.QueuedAt); err != nil {
			rows.Close()
			return out, err
		}
		out.CalendarAccount = append(out.CalendarAccount, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	// Also include any legacy version-less pending_key_shares rows (e.g., SQL-injected in tests).
	lrows, err := e.store.db.QueryContext(ctx, e.q(`SELECT p.calendar_id, p.user_id, p.queued_at
FROM pending_key_shares p JOIN calendars c ON c.id = p.calendar_id
WHERE c.org_id = ? AND `+calShareAuth+`
ORDER BY p.queued_at, p.calendar_id, p.user_id`), org, userID, userID, userID, org, userID, userID, org)
	if err != nil {
		return out, err
	}
	for lrows.Next() {
		var s E2EEPendingShare
		if err := lrows.Scan(&s.CalendarID, &s.UserID, &s.QueuedAt); err != nil {
			lrows.Close()
			return out, err
		}
		out.CalendarAccount = append(out.CalendarAccount, s)
	}
	lrows.Close()
	if err := lrows.Err(); err != nil {
		return out, err
	}

	grows, err := e.store.db.QueryContext(ctx, e.q(`SELECT p.group_id, p.user_id, p.version, p.queued_at
FROM pending_group_member_shares p JOIN groups g ON g.id = p.group_id
WHERE g.org_id = ? AND g.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM group_members gm WHERE gm.group_id = p.group_id AND gm.user_id = ? AND gm.org_id = ?)
  AND EXISTS (SELECT 1 FROM group_key_holders h WHERE h.group_id = p.group_id AND h.version = p.version AND h.user_id = ? AND h.former = FALSE)
ORDER BY p.queued_at, p.group_id, p.user_id, p.version`), org, userID, org, userID)
	if err != nil {
		return out, err
	}
	for grows.Next() {
		var s E2EEPendingShare
		if err := grows.Scan(&s.GroupID, &s.UserID, &s.Version, &s.QueuedAt); err != nil {
			grows.Close()
			return out, err
		}
		out.GroupMember = append(out.GroupMember, s)
	}
	grows.Close()
	if err := grows.Err(); err != nil {
		return out, err
	}

	cgrows, err := e.store.db.QueryContext(ctx, e.q(`SELECT p.calendar_id, p.group_id, p.version, p.queued_at
FROM pending_calendar_group_shares p JOIN calendars c ON c.id = p.calendar_id
WHERE c.org_id = ? AND `+calShareAuth+`
ORDER BY p.queued_at, p.calendar_id, p.group_id, p.version`), org, userID, userID, userID, org, userID, userID, org)
	if err != nil {
		return out, err
	}
	for cgrows.Next() {
		var s E2EEPendingShare
		if err := cgrows.Scan(&s.CalendarID, &s.GroupID, &s.Version, &s.QueuedAt); err != nil {
			cgrows.Close()
			return out, err
		}
		out.CalendarGroup = append(out.CalendarGroup, s)
	}
	cgrows.Close()
	return out, cgrows.Err()
}

func (e *e2eeStore) ListSchedulingInbox(ctx context.Context, org OrgID, userID string, after *InboxCursor, limit int) ([]SchedulingInboxItem, error) {
	if err := e.checkUserOrg(ctx, e.store.db, org, userID); err != nil {
		return nil, err
	}
	limit = clampLimit(limit)
	return e.listInbox(ctx, userID, after, limit)
}

func (e *e2eeStore) InboxMethod(ctx context.Context, userID, id string) (method string, err error) {
	err = e.store.db.QueryRowContext(ctx, e.q(`SELECT method FROM scheduling_inbox WHERE id = ? AND user_id = ?`), id, userID).Scan(&method)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrPreconditionFailed
	}
	return method, err
}

func (e *e2eeStore) listInbox(ctx context.Context, userID string, after *InboxCursor, limit int) ([]SchedulingInboxItem, error) {
	from, args := "", []any{userID}
	if after != nil {
		from, args = ` AND (created_at > ? OR (created_at = ? AND id > ?))`, append(args, after.CreatedAt.UTC(), after.CreatedAt.UTC(), after.ID)
	}
	rows, err := e.store.db.QueryContext(ctx, e.q(`SELECT id, user_id, sender_id, method, uid, recurrence_id, message_id, skeleton, envelope_record, sealed, provenance, created_at, mail_from, inbox_key_version, inbox_key_hash, proof, signed
FROM scheduling_inbox WHERE user_id = ?`+from+` ORDER BY created_at ASC, id ASC LIMIT ?`), append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SchedulingInboxItem
	for rows.Next() {
		var it SchedulingInboxItem
		var iv int64
		if err := rows.Scan(&it.ID, &it.UserID, &it.SenderID, &it.Method, &it.UID, &it.RecurrenceID, &it.MessageID,
			&it.Skeleton, &it.EnvelopeRecord, &it.Sealed, &it.Provenance, &it.CreatedAt, &it.MailFrom, &iv, &it.InboxKeyHash, &it.Proof, &it.Signed); err != nil {
			return nil, err
		}
		it.InboxKeyVersion = uint64(iv)
		out = append(out, it)
	}
	return out, rows.Err()
}

// InboxUIDs is the UIDs of the REQUESTs and CANCELs in userID's inbox that InboxSkeletons may read (at most
// MaxSchedulingInbox), for free/busy to find which of them the account holds before it reads any skeleton.
func (e *e2eeStore) InboxUIDs(ctx context.Context, userID string) ([]string, error) {
	rows, err := e.store.db.QueryContext(ctx, e.q(`SELECT DISTINCT uid FROM scheduling_inbox
WHERE user_id = ? AND mail_from = '' AND method IN ('REQUEST', 'CANCEL') LIMIT ?`), userID, MaxSchedulingInbox)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		out = append(out, uid)
	}
	return out, rows.Err()
}

// InboxSkeletons gives each what free/busy reads of userID's scheduling inbox, newest first, at most
// MaxSchedulingInbox, until it returns false (it must not use the store): colleagues' REQUEST and CANCEL
// items with a skeleton of at most maxSkeleton bytes, and never a record or ciphertext. Mail counts for
// nothing until the account's client files it: only the client can judge its proof, and nobody outside may
// change when somebody is free.
func (e *e2eeStore) InboxSkeletons(ctx context.Context, userID string, maxSkeleton int, each func(SchedulingInboxItem) bool) error {
	rows, err := e.store.db.QueryContext(ctx, e.q(`SELECT id, user_id, sender_id, method, uid, recurrence_id, message_id, skeleton, provenance, created_at
FROM scheduling_inbox WHERE user_id = ? AND mail_from = '' AND method IN ('REQUEST', 'CANCEL') AND LENGTH(skeleton) <= ?
ORDER BY created_at DESC, id DESC LIMIT ?`), userID, maxSkeleton, MaxSchedulingInbox)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var it SchedulingInboxItem
		if err := rows.Scan(&it.ID, &it.UserID, &it.SenderID, &it.Method, &it.UID, &it.RecurrenceID, &it.MessageID,
			&it.Skeleton, &it.Provenance, &it.CreatedAt); err != nil {
			return err
		}
		if !each(it) {
			return nil
		}
	}
	return rows.Err()
}

// PutSchedulingInbox files one message in an account's scheduling inbox. A client message carries
// its envelope or reply record; a mailed invitation (provenance "mail") carries none, but names
// its sender and the inbox key version it is sealed to. A repeated message ID is a no-op; a full
// inbox is ErrQuotaExceeded, an account that isn't active ErrNotFound.
func (e *e2eeStore) PutSchedulingInbox(ctx context.Context, org OrgID, item *SchedulingInboxItem) error {
	if err := skeleton.ValidateV2(item.Skeleton); err != nil {
		return ErrInvalidSkeleton
	}
	if item.Provenance == "mail" && len(item.EnvelopeRecord) == 0 {
		// Mail carries no record: a mailed invitation KyPost sealed at its edge, or a
		// skeleton-only answer from mail or out-of-office (a REPLY with nothing sealed).
		sealedMail := item.MailFrom != "" && item.InboxKeyVersion != 0 && item.InboxKeyHash != "" && item.Proof != "" && len(item.Sealed) > 0
		answer := item.Method == "REPLY" && item.MailFrom == "" && item.InboxKeyVersion == 0 && len(item.Sealed) == 0
		if !sealedMail && !answer {
			return ErrInvalidParts
		}
	} else if _, err := contentkey.DecodeRecord(item.EnvelopeRecord); err != nil {
		return ErrInvalidParts
	}
	keyVersion := item.InboxKeyVersion
	if keyVersion > math.MaxInt32 {
		return ErrInvalidParts // a version is a small counter; the column is signed
	}
	dbKeyVersion := int64(keyVersion)
	size := len(item.Skeleton) + len(item.EnvelopeRecord) + len(item.Sealed) + len(item.Signed) // inboxBytes
	if item.MessageID == "" || size > calendar.MaxObjectSize {
		return ErrInvalidParts // nothing larger than an object it would be filed as
	}
	if item.EnvelopeRecord == nil {
		item.EnvelopeRecord = []byte{}
	}
	if item.CreatedAt.IsZero() {
		item.CreatedAt = time.Now().UTC()
	}
	_, err := retryDeadlock(func() (struct{}, error) {
		tx, err := e.store.beginTx(ctx)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := e.checkUserOrg(ctx, tx, org, item.UserID); err != nil {
			return struct{}{}, err
		}
		// Their row until the commit, before the owner lock as in deleteUser: nothing arrives after an
		// erasure cleared the inbox.
		q := `SELECT 1 FROM users WHERE id = ? AND status = 'active' AND role <> 'admin'`
		if e.store.driver == "postgres" {
			q += ` FOR SHARE`
		}
		var active int
		if err := tx.QueryRowContext(ctx, e.q(q), item.UserID).Scan(&active); errors.Is(err, sql.ErrNoRows) {
			return struct{}{}, ErrNotFound
		} else if err != nil {
			return struct{}{}, err
		}
		if err := e.store.calendars.lockOwner(ctx, tx, "user", item.UserID); err != nil {
			return struct{}{}, err
		}
		var dup int
		switch err := tx.QueryRowContext(ctx, e.q(`SELECT 1 FROM scheduling_inbox WHERE user_id = ? AND message_id = ?`),
			item.UserID, item.MessageID).Scan(&dup); {
		case err == nil:
			return struct{}{}, nil // a redelivery of a filed message is a no-op, even into a full inbox
		case !errors.Is(err, sql.ErrNoRows):
			return struct{}{}, err
		}
		var n, mail, mailBytes int64
		if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(*),
 COALESCE(SUM(CASE WHEN sender_id = '' THEN 1 ELSE 0 END), 0),
 COALESCE(SUM(CASE WHEN sender_id = '' THEN `+inboxBytes+` ELSE 0 END), 0)
FROM scheduling_inbox WHERE user_id = ?`), item.UserID).Scan(&n, &mail, &mailBytes); err != nil {
			return struct{}{}, err
		}
		if n >= MaxSchedulingInbox || (item.SenderID == "" && (mail >= MaxInboxMail || mailBytes+int64(size) > MaxInboxMailBytes)) {
			return struct{}{}, ErrQuotaExceeded
		}
		if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO scheduling_inbox (id, user_id, sender_id, method, uid, recurrence_id, message_id, skeleton, envelope_record, sealed, provenance, created_at, mail_from, inbox_key_version, inbox_key_hash, proof, signed)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (user_id, message_id) DO NOTHING`),
			item.ID, item.UserID, item.SenderID, item.Method, item.UID, item.RecurrenceID, item.MessageID,
			item.Skeleton, item.EnvelopeRecord, item.Sealed, item.Provenance, item.CreatedAt, item.MailFrom, dbKeyVersion, item.InboxKeyHash, item.Proof, item.Signed); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

func (e *e2eeStore) DeleteSchedulingInbox(ctx context.Context, org OrgID, userID, id string) error {
	if err := e.checkUserOrg(ctx, e.store.db, org, userID); err != nil {
		return err
	}
	res, err := e.exec(ctx, e.q(`DELETE FROM scheduling_inbox WHERE id = ? AND user_id = ?`), id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SubmitSealedOutbox queues a format v2 sealed outbox message (internal envelope or KyPost
// external ciphertext, EE8, EE10, EE13), enforcing EE1/EE3 skeleton validation, 24h TTL and
// sender/org byte quotas.
func (e *e2eeStore) SubmitSealedOutbox(ctx context.Context, org OrgID, msg *OutboxMessage, lim OwnerLimits) error {
	if msg.ID == "" || msg.DedupeKey == "" || msg.SenderID == "" || msg.Recipient == "" || msg.Method == "" {
		return ErrInvalidParts
	}
	if err := validateHostedOutbox(msg); err != nil {
		return err
	}
	if len(msg.EnvelopeRecord) > 0 {
		if _, err := contentkey.DecodeRecord(msg.EnvelopeRecord); err != nil {
			return ErrInvalidParts
		}
	}
	now := time.Now().UTC()
	maxExp := now.Add(E2EEOutboxTTL)
	if msg.Kind == OutboxKyPost {
		// The client bound this expiry into KyPost's AAD: keep it exactly, or refuse it.
		if msg.ExpiresAt == nil || !msg.ExpiresAt.After(now) || msg.ExpiresAt.After(maxExp.Add(KyPostExpirySlack)) ||
			len(msg.Sealed) == 0 || len(msg.Body) != 0 || len(msg.EnvelopeRecord) != 0 || msg.KeyVersion == 0 || msg.Cell == "" || msg.Class == "" {
			return ErrInvalidParts
		}
	} else if msg.ExpiresAt == nil || msg.ExpiresAt.After(maxExp) {
		msg.ExpiresAt = &maxExp
	}
	tx, err := e.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := e.checkUserOrg(ctx, tx, org, msg.SenderID); err != nil {
		return err
	}
	if err := e.store.lockKey(ctx, tx, orgLockKey(org)); err != nil {
		return err
	}
	if err := e.store.calendars.lockOwner(ctx, tx, "user", msg.SenderID); err != nil {
		return err
	}
	lim, guard, err := e.store.calendars.orgLimitsForOrg(ctx, tx, org, lim)
	if err != nil {
		return err
	}
	// Check sender and org byte limits against pending outbox (including sealed + envelope_record) + stored bytes.
	sz := int64(len(msg.Body) + len(msg.Sealed) + len(msg.EnvelopeRecord))
	senderMax, err := e.store.calendars.senderByteLimit(ctx, tx, msg.SenderID, lim.MaxBytes)
	if err != nil {
		return err
	}
	if senderMax > 0 {
		_, used, err := e.store.calendars.ownerUsage(ctx, tx, "user", msg.SenderID, "", "")
		if err != nil {
			return err
		}
		if used+sz > senderMax {
			return byteQuota(QuotaUserCap, senderMax, used, sz)
		}
	}
	if err := e.store.calendars.queue(ctx, tx, []*OutboxMessage{msg}, lim, msg.SenderID); err != nil {
		return err
	}
	if err := guard.check(ctx, e.store.calendars, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ListOrgNonPersonalCalendars lists only non-personal (group) calendars in org, for org-admin
// cutoff reads (EE13, round 11 Gemini L1 narrowed in round 14). Never returns personal calendars.
func (e *e2eeStore) ListOrgNonPersonalCalendars(ctx context.Context, org OrgID) ([]*Calendar, error) {
	if err := e.checkOrgActive(ctx, e.store.db, org); err != nil {
		return nil, err
	}
	return e.store.calendars.queryCalendars(ctx, `SELECT `+calendarCols+` FROM calendars WHERE org_id = ? AND owner_kind <> 'user' ORDER BY id`, org)
}

func (e *e2eeStore) ListOrgGroups(ctx context.Context, org OrgID) ([]*Group, error) {
	q := e.db()
	if err := e.checkOrgActive(ctx, q, org); err != nil {
		return nil, err
	}
	// Serving reads hide tombstoned groups; export-org includes them so holderless calendars whose
	// group was deleted still carry that group's roster and key chains for EE6 handover recovery.
	where := `WHERE org_id = ? AND deleted_at IS NULL`
	if e.export {
		where = `WHERE org_id = ?`
	}
	rows, err := q.QueryContext(ctx, e.q(`SELECT id, display_name, external_id, source, created_at, updated_at, org_id FROM groups `+where+` ORDER BY id`), org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Group
	for rows.Next() {
		var g Group
		if err := rows.Scan(&g.ID, &g.DisplayName, &g.ExternalID, &g.Source, &g.CreatedAt, &g.UpdatedAt, &g.OrgID); err != nil {
			return nil, err
		}
		out = append(out, &g)
	}
	return out, rows.Err()
}

func (e *e2eeStore) IsPersonalCalendar(ctx context.Context, org OrgID, calendarID string) (bool, error) {
	if err := e.checkOrgActive(ctx, e.store.db, org); err != nil {
		return false, err
	}
	var kind string
	err := e.store.db.QueryRowContext(ctx, e.q(`SELECT owner_kind FROM calendars WHERE id = ? AND org_id = ?`), calendarID, org).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}
	return kind == "user", nil
}
