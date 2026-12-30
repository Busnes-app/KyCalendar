package store

import (
	"slices"
	"time"
)

// User represents an identity within the system.
type User struct {
	ID           string `json:"id"`
	OrgID        OrgID  `json:"-"` // set at creation, never changed; empty on insert means DefaultOrg
	OrgActive    bool   `json:"-"` // read with the row: its org is active and enabled (orgServes)
	OrgUnknown   bool   `json:"-"` // read with the row: its org's state is OrgUnknown; never with OrgActive
	OrgDeleted   bool   `json:"-"` // read with the row: its org's state is OrgDeleted; never with either
	Username     string `json:"username"`
	Email        string `json:"email"`
	DisplayName  string `json:"display_name"`
	PasswordHash string `json:"-"`            // Never serialized to JSON
	Role         string `json:"role"`         // "admin", "user", "manager"
	Status       string `json:"status"`       // "active", "inactive", AccountPaused
	SSOProvider  string `json:"sso_provider"` // "local", "kysignon", "oidc", "saml", "scim"
	SSOSubject   string `json:"sso_subject,omitempty"`
	// SSOIssuer is the sign-in binding ("<kind> <issuer>", setting signin_bound) the account was
	// provisioned under; "" for local accounts and SSO rows no binding has stamped. Set at
	// creation only: UpdateUser never writes it.
	SSOIssuer          string     `json:"-"`
	TOTPSecretEnc      string     `json:"-"` // AES-256-GCM encrypted
	TOTPEnabled        bool       `json:"-"`
	TOTPLastCounter    int64      `json:"-"` // last RFC 6238 counter accepted; refuses replay inside the skew window
	RecoveryCodesHash  string     `json:"-"` // JSON array of sha256 hashes
	PushDeviceID       string     `json:"push_device_id,omitempty"`
	MustChangePassword bool       `json:"must_change_password"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	LastLoginAt        *time.Time `json:"last_login_at,omitempty"`
}

// AccountPaused is the status of a person refused only because this app is off for their
// organisation or for everyone (ReasonOrgNotActive). They are refused wherever an inactive person
// is, but nothing of theirs is revoked, and the next active directory update lifts it.
const AccountPaused = "paused"

// ReasonOrgNotActive is KyIdentity's ky_reason when the organisation, not the person, is why access
// stopped.
const ReasonOrgNotActive = "org_not_active"

// Credentials is the sign-in state a session was earned against: the password hash.
type Credentials struct {
	PasswordHash string
	// Binding, when set, must still be the stored signin_bound and the account's sso_issuer:
	// checked under the local-admins lock the sign-in save holds (ErrBindingChanged).
	Binding string
}

// Credentials returns the sign-in state u was read with.
func (u *User) Credentials() Credentials {
	return Credentials{PasswordHash: u.PasswordHash}
}

// Session represents an active authenticated user session.
type Session struct {
	Handoff *CalendarHandoff `json:"-"` // callback input only, omitted from session reads
	// TokenIssuedAt is when the ID token of an SSO login was issued; input only, too. A login that doesn't
	// say counts as from before every removal (refuseRemoved).
	TokenIssuedAt time.Time `json:"-"`
	TokenHash     string    `json:"token_hash"`
	UserID        string    `json:"user_id"`
	UserAgent     string    `json:"user_agent"`
	IPAddress     string    `json:"ip_address"`
	// CreatedAt is when the credentials behind this session were verified; a session derived
	// by pairing carries its parent's time, never a fresh one.
	CreatedAt time.Time `json:"created_at"`
	// ExpiresAt is the current expiry deadline (sliding idle deadline when idle timeout is enabled).
	ExpiresAt time.Time `json:"expires_at"`
	// HardExpiresAt is the immutable absolute expiry ceiling that ExpiresAt can never slide past.
	HardExpiresAt time.Time `json:"-"`
	// SSOSID is the identity provider's sid for an SSO login; empty for a local sign-in.
	SSOSID string `json:"-"`
	// Unproven: an SSO login whose ID token had no auth_time. CreatedAt is then the token's
	// issue time, which says nothing about when credentials were given: no step-up.
	Unproven bool `json:"-"`
	// ExportOnly: a session from a KyIdentity export_only token, held to the export routes.
	ExportOnly bool `json:"-"`
	// Native: a bearer session minted by the native Android exchange (C-1), with its own caps
	// (NativeSessionTTL, NativeSessionIdleTTL) and a tombstone when it is deleted.
	Native bool `json:"-"`
	// MFAAt is when the sign-in behind a native session met KyIdentity's fresh-MFA contract
	// (sso.IdentityClaims.FreshMFA); nil when it did not.
	MFAAt *time.Time `json:"-"`
	// DeviceID is the verified device a native session is bound to (BindNativeSessionDevice);
	// "" until the phone enrolls.
	DeviceID string `json:"-"`
}

// DevicePairing represents a 90-second ephemeral session to link mobile/PWA wrappers.
type DevicePairing struct {
	// No route serves pairings (R27); the table stays for existing migrations. Secret and
	// PushToken never serialise, so a handler that must return one needs its own type.
	Secret     string    `json:"-"` // Ephemeral secret for exchange
	UserID     string    `json:"user_id,omitempty"`
	DeviceName string    `json:"device_name,omitempty"`
	Platform   string    `json:"platform,omitempty"` // "android", "ios", "pwa", "desktop"
	PushToken  string    `json:"-"`
	Status     string    `json:"status"` // "pending", "approved", "consumed", "expired"
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	// AuthenticatedAt is the initiating session's credential time, inherited by the paired session.
	AuthenticatedAt time.Time `json:"-"`
}

// Group represents a SCIM/RBAC user group.
type Group struct {
	ID          string `json:"id"`
	OrgID       OrgID  `json:"-"` // empty on insert means DefaultOrg
	DisplayName string `json:"display_name"`
	ExternalID  string `json:"external_id,omitempty"`
	// Source owns the group: GroupSourceLocal (the admin screens) or GroupSourceSCIM. Only the
	// owner writes it. Empty on insert means local.
	Source    string    `json:"source"`
	Members   []string  `json:"members,omitempty"` // User IDs
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Group owners.
const (
	GroupSourceLocal = "local"
	GroupSourceSCIM  = "scim"
	// GroupSourceSuite holds a KyIdentity suite group's members (ExternalID is its KyIdentity
	// ID); only ReconcileSuiteGroup writes it.
	GroupSourceSuite = "suite"
)

// AuditRecord logs security and operational events with tamper-evident structure.
type AuditRecord struct {
	ID        int64     `json:"id"`
	UserID    string    `json:"user_id"`
	Action    string    `json:"action"` // e.g. "auth.login", "scim.user_created"
	Resource  string    `json:"resource"`
	Details   string    `json:"details,omitempty"`
	IPAddress string    `json:"ip_address"`
	CreatedAt time.Time `json:"created_at"`
}

// Setting represents a durable server-wide key-value configuration entry.
type Setting struct {
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Calendar struct {
	ID, OwnerKind, OwnerID, Slug, Name, Color, Description string
	OrgID                                                  OrgID // read only: a calendar takes its owner's org at creation
	Seq                                                    int64
	CreatedAt                                              time.Time
	Subscribed                                             bool     // mirrors an ICS link; its events are read-only
	Archived                                               bool     // an archived suite group's calendar; its events are read-only
	Components                                             []string // VEVENT, VTODO or both, fixed at creation
	// SealedMetadata is the sealed calendar-level name/description part in E2EE v2 (EE3).
	SealedMetadata []byte
	// RotateRequired marks a calendar whose key must rotate before new content writes (EE9(2)).
	RotateRequired bool
}

// CalendarAccountGrant is a direct account grant on a personal or group calendar (EE6, EE21).
type CalendarAccountGrant struct {
	CalendarID string
	UserID     string
	Role       string
}

// Holds reports whether objects of component type comp (VEVENT, VTODO) belong in c.
func (c *Calendar) Holds(comp string) bool { return slices.Contains(c.Components, comp) }

// Subscription is the ICS link a subscribed calendar mirrors. The link is a bearer secret:
// URLSealed is encrypted and URLHost is the only part ever shown.
type Subscription struct {
	CalendarID, OwnerID, URLSealed, URLHost string
	OrgID                                   OrgID  // the calendar's
	ETag, LastModified                      string // validators from the last 200
	RefreshedAt, CheckedAt                  *time.Time
	NextCheckAt                             time.Time
	Failures                                int
	Error                                   string // short message for the last failure; "" after a success
	FeedMark                                string // keyed fingerprint of the content a hosted refresh stored last; "" for none
	// ClaimedUntil makes a new subscription a claimed one (ClaimDueSubscription). Reads leave it nil.
	ClaimedUntil *time.Time
	// Claim is the caller's claim: a write for the subscription is refused once it isn't the stored one.
	// Reads leave it empty.
	Claim Claim
}

// Claim is a subscription's claimed_until as the database stored it, exact and written the same way in every
// session, which tells one claim from the next: never a time of this process, which can be finer than the
// stored one. "" is no claim.
type Claim string

// WorkerWrap is one worker run's AES key wrapped to a calendar key version's public key
// (E2EE EE4(3)): only that version's holders open it.
type WorkerWrap struct {
	ID      string // 32 lowercase hex characters
	Version uint64
	Wrapped []byte
}

// SealedFeed is the whole content a hosted refresh gives a subscribed calendar. Only new and changed
// entries come as Objects.
type SealedFeed struct {
	Objects []*CalendarObject
	// Marks is a keyed fingerprint of every entry's content, by object name. One without an object in
	// Objects stays as it is stored.
	Marks  map[string]string
	Worker WorkerWrap    // every part of Objects is under it
	Mark   string        // the subscription's FeedMark
	Claim  Claim         // as in ReplaceSubscriptionObjects
	Link   *Subscription // as in ReplaceSubscriptionObjects
}

type CalendarObject struct {
	// WriterID is the authenticated writer, never read from calendar content.
	WriterID string
	// DeliveryID is an internal pending outbox row consumed atomically with this write.
	DeliveryID, DeliveryRecipient string
	// FoldInboxID is the writer's scheduling-inbox item this write files (E2EE P5, EE8): it is
	// deleted atomically with the write, and a new invitation copy stays the sender's charge.
	FoldInboxID string
	// Meeting, when set, turns the object's video meeting on or off in the write's transaction.
	Meeting *MeetingSwitch
	// WorkerKey, when set, is the wrap of the worker key a server-written part of Sealed is
	// under (E2EE EE15, a meeting's room link): it is stored with the write.
	WorkerKey *WorkerWrap
	// InvitationSender/Attendee are server-owned sponsorship, retained until an answer.
	InvitationSender, InvitationAttendee, InvitationRecipient string
	CalendarID, Name, UID, ETag                               string
	Component                                                 string // VEVENT or VTODO
	Data                                                      []byte
	// Sealed is the row's format v2 KCP2 sealed parts (EE4), nil for a plaintext or
	// skeleton-only row.
	Sealed       []byte
	PartsVersion int64
	// SkeletonOnly marks an explicitly allowed no-sealed-part hosted write (EE1, EE8, EE23:
	// server-side PARTSTAT answer, out-of-office event, or skeleton-only envelope); Data must still
	// pass skeleton.ValidateV2.
	SkeletonOnly bool
	// RefuseGuests refuses the write (ErrEventHasGuests) when the new or the stored event is a
	// meeting or the mark of one (itip.Shared): only PutGuestObject changes those.
	RefuseGuests bool
	// Writer, for a client's own write, decides again in the write's transaction (WriterCheck).
	Writer *WriterCheck
	// PreValidatedV2 is an optional transient parse cache produced before opening the DB
	// transaction (NewPreValidatedV2) so sealV2ForWrite avoids re-parsing inside the write lock.
	PreValidatedV2 *PreValidatedV2
	FirstStart     int64
	LastEnd        *int64
	ModifiedAt     time.Time
}

// UserField names a user column a list may filter on.
type UserField int

const (
	UserFieldNone UserField = iota
	UserFieldUsername
	UserFieldEmail
	UserFieldDisplayName
	// UserFieldSearch is a case-insensitive substring of username, email or display name, for
	// the admin People list. SCIM filters never map to it.
	UserFieldSearch
	// UserFieldSSOSubject is an exact, case-sensitive sso_subject: SCIM's externalId lookup.
	UserFieldSSOSubject
)

// UserFilter is an exact, case-insensitive match on one field, except UserFieldSearch, which is a
// substring match across username, email and display name; UserFieldNone lists everyone.
// SCIM, when set, leaves every account outside that scope out of the rows and the total.
type UserFilter struct {
	Field UserField
	Value string
	SCIM  *SCIMScope
	Org   OrgID // when set, only this org's accounts (the staff People list, tenancy spec Admin surface)
}

// SCIMScope is the accounts SCIM may reach: non-local rows of Providers bound to Issuer, the
// rows a SCIM create under that binding would make or adopt. No provider reaches nothing.
type SCIMScope struct {
	Issuer    string
	Providers []string
}

// Contains reports whether u is in the scope; the store's SCIM writes check the same in SQL.
func (s SCIMScope) Contains(u *User) bool {
	return u.SSOProvider != "local" && u.SSOIssuer == s.Issuer && slices.Contains(s.Providers, u.SSOProvider)
}

// OwnerLimits caps one owner's calendar objects, and MaxTotalBytes every owner's together;
// MaxBytes includes pending messages and reserved cancellation capacity; zero means no limit.
type OwnerLimits struct {
	MaxObjects    int
	MaxBytes      int64
	MaxTotalBytes int64
}

type CalendarChange struct {
	Seq     int64
	Name    string
	Deleted bool
}

// CalendarGrant gives one group a role ("reader", "editor" or "manager") on one group
// calendar. GroupName is filled on reads and ignored on writes.
type CalendarGrant struct {
	CalendarID, GroupID, GroupName, Role string
}

func (u *User) setOrgState(st OrgState) {
	u.OrgActive, u.OrgUnknown, u.OrgDeleted = st == OrgServing, st == OrgUnknown, st == OrgDeleted
}
