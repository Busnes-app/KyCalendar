package store

import (
	"context"
	"errors"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
)

var (
	ErrNotFound       = errors.New("record not found")
	ErrOutOfOrder     = errors.New("directory update out of order")
	ErrAlreadyExists  = errors.New("record already exists")
	ErrAddressTaken   = errors.New("address belongs to another account")
	ErrSessionExpired = errors.New("session expired")
	ErrPairingExpired = errors.New("pairing session expired")
	// ErrSSOSessionEnded: the identity provider already ended the login being signed in.
	ErrSSOSessionEnded = errors.New("SSO session already ended")

	ErrPreconditionFailed = errors.New("precondition failed")
	ErrUIDConflict        = errors.New("uid already used in calendar")
	ErrSyncTokenExpired   = errors.New("sync token expired")
	ErrQuotaExceeded      = errors.New("owner quota exceeded")
	// ErrReadOnly is an event write to a subscribed calendar; only its refresh writes there.
	ErrReadOnly = errors.New("calendar is read-only")
	// ErrLastAdmin refuses a change that would leave no active local administrator.
	ErrLastAdmin = errors.New("last active local administrator")
	// ErrActorRevoked refuses an administrator's write once they are no longer an active
	// administrator or their session is gone.
	ErrActorRevoked = errors.New("acting administrator revoked")
	// ErrAlreadyBound: ReattachSSOUser found the account already bound to the target binding and
	// wrote nothing; its status is the identity provider's.
	ErrAlreadyBound = errors.New("account already bound to this sign-in")
	// ErrAccessChanged: UpdateSCIMUser would grant access to an account whose access changed since
	// SCIM read it; the caller retries from a fresh read.
	ErrAccessChanged = errors.New("account access changed since it was read")
	// ErrInvalidMember: a SCIM group write named a member outside the SCIM scope.
	ErrInvalidMember = errors.New("member outside the SCIM scope")
	// ErrBindingChanged: the stored sign-in binding is no longer the one a sign-in started under
	// (a save on another server); nothing was written.
	ErrBindingChanged = errors.New("sign-in binding changed")
	// ErrPlaintextRefused: plaintext write refused (hosted mode, or overwriting an existing sealed object).
	ErrPlaintextRefused = errors.New("store: plaintext write refused")
	// ErrInvalidSkeleton: a v2 skeleton carried a property, parameter or component outside EE3's allowlist.
	ErrInvalidSkeleton = errors.New("store: v2 skeleton failed EE3 allowlist validation")
	// ErrInvalidParts: a v2 sealed payload is not a valid KCP2 part list.
	ErrInvalidParts = errors.New("store: invalid v2 sealed part list")
	// ErrObjectTooLarge: the EE16 server size bound exceeds calendar.MaxObjectSize.
	ErrObjectTooLarge = errors.New("store: sealed object exceeds size bound")
	// ErrForbidden: the writer's role, read in the write's own transaction, doesn't allow it (WriterCheck).
	ErrForbidden = errors.New("store: the role doesn't allow this")
	// ErrRotateRequired: the calendar requires a key rotation before new content writes (EE9(2)).
	ErrRotateRequired = errors.New("store: calendar key rotation required")
	// ErrOwnerPaused: the calendar's owner is not active (paused, disabled or removed) or their org
	// doesn't serve, so nothing is fetched or stored for them until they are back.
	ErrOwnerPaused = errors.New("store: calendar owner is not active")
	// ErrSubscriptionTooLarge: a hosted refresh would store more than MaxSealedSubscription.
	ErrSubscriptionTooLarge = errors.New("store: subscribed calendar exceeds its size limit")
	// ErrSubscriptionChanged: an entry a hosted refresh would keep isn't stored as the refresh read it, or
	// isn't under the newest key. The refresh seals every entry again.
	ErrSubscriptionChanged = errors.New("store: a kept entry of the subscribed calendar changed")
	// ErrClaimLost: the caller's claim of a subscription ended and somebody else has or had it since, so
	// what the caller loaded is out of date.
	ErrClaimLost = errors.New("store: another check took the subscription over")
	// ErrChainConflict: a chain record's sequence did not match the current head + 1 (Chain core item 2).
	ErrChainConflict = errors.New("store: chain sequence conflict")
	// ErrCutoffStale: a cutoff entry marked current=yes named a head that is no longer current (Chain core item 4).
	ErrCutoffStale = errors.New("store: cutoff head is no longer current")
	// ErrDeviceRevoked: a device has been revoked (EE9(1)).
	ErrDeviceRevoked = errors.New("store: device revoked")
	// ErrPersonalGroupGrantsExist: an org-root record moving to admin-signed is refused while
	// any personal calendar in the org is granted to a group (EE22, round 14 Opus N5).
	ErrPersonalGroupGrantsExist = errors.New("store: personal calendars have active group grants")
	// ErrShareRefused: a key share wrap failed Sharing step 4 server acceptance checks (wrapper
	// does not hold version, target lacks current grant/membership or is unenrolled, or wrap is
	// unbound/invalid).
	ErrShareRefused = errors.New("store: key share refused")
	// ErrEventHasGuests refuses a write that says nothing about who was told of an event with
	// guests, or of the mark one left.
	ErrEventHasGuests = errors.New("store: the event has guests")
	// ErrMessageIDUsed refuses a write whose message ID its sender has used before: the message
	// would be taken for the earlier one and never sent.
	ErrMessageIDUsed = errors.New("store: message ID already used")
	// ErrSharingClosed: the roster addition would give someone a personal calendar while the operator
	// hasn't opened sharing (AppendChainRequest.SharingClosed).
	ErrSharingClosed = errors.New("store: sharing personal calendars is closed")
	// ErrUnclosedMeetings refuses an org purge while any video meeting of the org is not closed.
	ErrUnclosedMeetings = errors.New("org still has unclosed video meetings")
)

// PersonalGroupGrantsError carries the count of personal calendars in an org that currently hold
// group grants (never the calendar IDs or sharing graph, EE13/EE22).
type PersonalGroupGrantsError struct {
	Count int
}

func (e *PersonalGroupGrantsError) Error() string { return ErrPersonalGroupGrantsExist.Error() }
func (e *PersonalGroupGrantsError) Unwrap() error { return ErrPersonalGroupGrantsExist }

// Actor is who makes an access write. An administrator is rechecked inside the write's
// transaction; System (the CLI) is not. The zero Actor is refused.
type Actor struct {
	userID, sessionHash string
	system              bool
	binding             bool // a sign-in creating its own account (CreateSSOUser)
}

// System is the operator at the console.
var System = Actor{system: true}

// AdminActor is an administrator acting through the session with token hash sessionHash.
func AdminActor(userID, sessionHash string) Actor {
	return Actor{userID: userID, sessionHash: sessionHash}
}

// Store defines the unified storage contract implemented across SQLite, PostgreSQL, and MySQL.
type Store interface {
	ApplyInstaller(context.Context, applysetup.Common, bool) (applysetup.Report, error)
	InstallerIdentity(context.Context, string, string) (bool, bool, error)
	InstallerUserAllowed(context.Context, *User) (bool, error)
	ApplyInstallerDirectory(context.Context, string, string, string, string, string, bool, bool, string, time.Time) error

	Users() UserStore
	Sessions() SessionStore
	Devices() DeviceStore
	Groups() GroupStore
	Calendars() CalendarStore
	Bookings() BookingStore
	Resources() ResourceStore
	Tasks() TaskStore
	TaskGoals() TaskGoalStore
	// E2EE is client-side E2EE format v2's org-scoped sync, chains, wraps and inbox store (e2ee.go).
	E2EE() E2EEStore
	// E2EEExport is E2EE's read-only view for `export-org`, which reads an org that is leaving.
	E2EEExport() E2EEExportReader
	// RequireSealed turns on hosted E2EE-only write enforcement (EE1): non-sealed objects, v1 KCP1
	// rows, non-sealed outbox rows and non-sealed booking holds are refused.
	RequireSealed(on bool)
	Audit() AuditStore
	Settings() SettingsStore
	Coordination() CoordinationStore
	// Wake is a topic's signal for waiting jobs; ListenWakes relays other replicas' (wakes.go).
	Wake(topic string) <-chan struct{}
	ListenWakes(ctx context.Context)
	// Org reaches one org's rows (orgs.go). Bind it only to an authenticated principal's org.
	Org(id OrgID) OrgStore
	// Tenancy is the install's recorded mode and, in multi-tenant mode, its staff org.
	Tenancy(ctx context.Context) (Tenancy, error)
	// OrgCell is org id's home region (its cell) from the mirror, "" when unknown (orgs.go).
	OrgCell(ctx context.Context, id OrgID) (string, error)
	// OrgQuotas reads org id's quotas from the mirror (org_quotas.go).
	OrgQuotas(ctx context.Context, id OrgID) (OrgQuotas, error)
	// Storage reporting owns its immutable snapshot and monotonic sequence in the shared DB.
	// The transport is a later phase; it must retry frozen reports and fence stale answers.
	BeginStorageReport(ctx context.Context, org OrgID, want int64) (StorageReport, error)
	ApplyStorageGrant(ctx context.Context, org OrgID, seq, ceiling, ttl int64) error
	// BeginStorageReports and ApplyStorageGrants are the same for many orgs, a chunk of them
	// to a transaction: the reporter's batch path.
	BeginStorageReports(ctx context.Context, due []StorageDemand) ([]StorageBegun, error)
	ApplyStorageGrants(ctx context.Context, grants []StorageGrant) error
	StaleStorageReport(ctx context.Context, org OrgID, seq, remoteSeq int64) error
	ForgetStorageGrant(ctx context.Context, org OrgID, seq int64) error
	StorageReportOrgs(ctx context.Context, early bool) ([]StorageDemand, error)
	MarkStorageRefresh(ctx context.Context, org OrgID) error
	AdvanceStorageSequence(ctx context.Context, org OrgID, past int64) error
	AdvanceAllStorageSequences(ctx context.Context) (int, error)
	// RaiseRestoreMark, RestoreRefused and RestoreRefusal belong to a store from OpenGuarded
	// (restore_mark.go); another one has no mark and is never refused.
	RaiseRestoreMark(ctx context.Context) error
	RestoreRefused() <-chan struct{}
	RestoreRefusal() error
	// OrgServes reports whether org id is mirrored, active and enabled.
	OrgServes(ctx context.Context, id OrgID) (bool, error)
	// OrgState is OrgServing, OrgStopped, OrgUnknown (an answer too old, or a restore) or OrgDeleted.
	OrgState(ctx context.Context, id OrgID) (OrgState, error)
	// OrgsSyncLate reports that no server has finished a mirror poll for five minutes, or none ever has.
	OrgsSyncLate(ctx context.Context) (bool, error)
	// OrgExportable is OrgServing while org id is mirrored as leaving, or as suspended with the export allowed.
	OrgExportable(ctx context.Context, id OrgID) (OrgState, error)
	// OrgLeaving reports whether org id is mirrored as due for deletion.
	OrgLeaving(ctx context.Context, id OrgID) (bool, error)
	// ServingOrgs lists the orgs that are active and enabled now.
	ServingOrgs(ctx context.Context) ([]OrgID, error)
	// RecordTenancy records a multi-tenant first start's mode, staff org and storage cell, and
	// refuses a start that names others (tenancy spec D1, Cells). The caller holds the bootstrap
	// lock. See orgs.go.
	RecordTenancy(ctx context.Context, multi bool, staff OrgID, cells []string) error
	// ServeCells limits every org but the staff org to these home regions (tenancy spec,
	// Cells). Call once, before serving; nil (single-tenant) checks none.
	ServeCells(cells []string) error
	// ListMirroredOrgs is the org mirror for staff (GET /api/admin/orgs), by ID.
	ListMirroredOrgs(ctx context.Context) ([]MirroredOrgView, error)
	// ApplyOrgs writes one /api/suite/orgs poll in portions, each with the cursor after it (orgs.go).
	ApplyOrgs(ctx context.Context, staff OrgID, orgs []MirroredOrg, next int64) error
	// OrgsToPurge, PurgeOrg and TombstoneOrg delete a deleted org's data, and PurgedPhonesErase says
	// what its phones hear afterwards (org_purge.go).
	OrgsToPurge(ctx context.Context) ([]OrgToPurge, error)
	PurgeOrg(ctx context.Context, staff, org OrgID) error
	TombstoneOrg(ctx context.Context, staff, org OrgID) error
	// ListGroupCalendars lists every calendar made for a KyIdentity group, by organization.
	ListGroupCalendars(ctx context.Context, staff OrgID) ([]GroupCalendar, error)
	// DeleteEmptyGroupCalendar deletes such a calendar if it is still Removable in the transaction that
	// deletes it, and reports whether it did.
	DeleteEmptyGroupCalendar(ctx context.Context, staff OrgID, id string) (bool, error)
	PurgedPhonesErase(ctx context.Context, org OrgID) (bool, error)

	// SnapshotToSQLite writes a verified SQLite copy of this PostgreSQL database to path
	// (snapshot.go). SQLite stores refuse: VACUUM INTO is their snapshot.
	SnapshotToSQLite(ctx context.Context, path string) error

	// ResetAfterRestore ends every session, MFA challenge and app password and writes a new
	// sync epoch, in one transaction, so nothing issued after the backup is believed. In
	// multi-tenant mode every customer org also turns stale until a full poll answers.
	ResetAfterRestore(ctx context.Context) error

	Driver() string
	Ping(ctx context.Context) error
	Close() error
}

// BoundUsers are the writes a directory message makes to an account it found.
type BoundUsers interface {
	// RevokeSSOUser deletes a non-local account's sessions, MFA challenges, device pairings and
	// app passwords in one transaction, after setting it inactive when deactivate is true (rows
	// first). It never sets an account active, nor does ResumeSSOUser one that it set inactive. Local
	// or missing: ErrNotFound.
	RevokeSSOUser(ctx context.Context, userID string, deactivate bool) error
	// EndSSOSignIns is RevokeSSOUser without deactivate for what was made up to until, when KyIdentity
	// reset the person's second factor: a late delivery leaves a newer sign-in alone. Zero: everything.
	EndSSOSignIns(ctx context.Context, userID string, until time.Time) error
	// RevokeErasedSSOUser is RevokeSSOUser with deactivate for an erased person: it also sets the username
	// to "removed:" and the account's ID, so that the name is free for the next account, and removes the
	// display name, the address, the outgoing messages from and to them and their inbox.
	RevokeErasedSSOUser(ctx context.Context, userID string) error
	// EndSSOUser is RevokeSSOUser with deactivate for a removal by the directory: a later ResumeSSOUser
	// may give the account back, and its native sign-ins count as expired then. It applies whatever its
	// order, unless the account is active by an update with a higher revision that was not signed in an
	// earlier second. What RevokeSSOUser ended before stays ended for good. With at.Deleted it applies
	// always and for good, and frees the username (as RevokeErasedSSOUser), which an empty display name
	// takes first. With at.Final it ends the account for good too, frees nothing, and no app counts as expired;
	// and a sign-in whose ID token was issued no later than at was signed makes no session any more
	// (CreateSession: ErrSSOSessionEnded), whatever makes the account active. The same goes for PauseSSOUser and
	// EndUnknownSubject.
	EndSSOUser(ctx context.Context, userID string, at DirectoryOrder) error
	// PauseSSOUser makes an active non-local account AccountPaused and revokes nothing; any other
	// status stays. ResumeSSOUser makes one active that is paused or that EndSSOUser ended, and changes no other. Both record the
	// order they came with; one older than what was applied since changes nothing and is ErrNotFound,
	// as is a missing account. A resume that is after what was applied by its revision or by the second
	// it was signed in, but not by both, changes nothing and is ErrOutOfOrder: it may be sent again, signed
	// anew. An account that is neither takes one with a lower revision that was signed later; with at.Final
	// only an active one does, and only a pause.
	PauseSSOUser(ctx context.Context, userID string, at DirectoryOrder) error
	ResumeSSOUser(ctx context.Context, userID string, at DirectoryOrder) error
	// UpdateKySignOnProfile sets a kysignon account's display name and email and nothing else.
	// revision is the directory event's number. Any other provider or missing, a deleted person's (its username is
	// "removed:" and the ID), or a number below the recorded one: ErrNotFound.
	UpdateKySignOnProfile(ctx context.Context, userID, displayName, email string, revision int64) error
}

// UserStore defines repository operations for accounts.
type UserStore interface {
	CreateUser(ctx context.Context, u *User) error
	// CreateSSOUser is CreateUser for a sign-in's new account: under the local-admins lock the
	// sign-in save holds, and only while the stored signin_bound is u.SSOIssuer
	// (ErrBindingChanged otherwise).
	CreateSSOUser(ctx context.Context, u *User) error
	// CreateDirectoryUser is CreateUser for the directory: an active account takes back an end kept for its
	// subject, unless that is final (ErrSubjectEnded). With at it does so as ReviveUnknownSubject does, but
	// answers ErrOutOfOrder whenever the end stands, and checks the binding as CreateSSOUser does; without
	// at, whatever the end's order.
	CreateDirectoryUser(ctx context.Context, u *User, at *DirectoryOrder) error
	// CreateUserAs is CreateUser by actor: ErrActorRevoked unless actor is still an active
	// administrator with a live session, checked under the local-admins lock.
	CreateUserAs(ctx context.Context, actor Actor, u *User) error
	GetUserByID(ctx context.Context, id string) (*User, error)
	GetUserByUsername(ctx context.Context, username string) (*User, error)
	GetUserByEmail(ctx context.Context, email string) (*User, error)
	// EmailOwner is the one active everyday user whose email is email, ignoring case;
	// ErrNotFound when there is none or more than one.
	EmailOwner(ctx context.Context, email string) (*User, error)
	// StoredBytes is each of ids' stored calendar object bytes, across their own calendars.
	StoredBytes(ctx context.Context, ids []string) (map[string]int64, error)
	// CalendarUser is EmailOwner as a scheduling peer of an account in org: who gets internal
	// delivery, free/busy and the local out-of-office text. In multi-tenant mode only an account
	// in org counts; one in any other org is ErrNotFound, like a stranger (tenancy spec, D5).
	CalendarUser(ctx context.Context, org OrgID, email string) (*User, error)
	GetUserBySSO(ctx context.Context, provider, subject string) (*User, error)
	// OutOfOffice is the out-of-office state KyPost last set for userID; ErrNotFound when none.
	OutOfOffice(ctx context.Context, userID string) (*OutOfOffice, error)
	// SetOutOfOffice stores o unless a newer revision is stored; false then. The same revision
	// again is stored again, so a retry after a failed apply applies.
	SetOutOfOffice(ctx context.Context, o *OutOfOffice) (bool, error)
	// ClearOutOfOfficeComments empties every stored comment: hosted mode keeps none. It returns
	// the rows changed, and a rerun changes none.
	ClearOutOfOfficeComments(ctx context.Context) (int64, error)
	UpdateUser(ctx context.Context, u *User) error
	// ResetAdminPassword is ResetPassword for init-admin: it also reactivates the account and
	// makes it an administrator.
	ResetAdminPassword(ctx context.Context, userID, newHash string) error
	// ResetPassword is the operator reset for any local account: new hash, forced change,
	// grants revoked. Role and status are untouched. Not local or missing: ErrNotFound.
	// An actor no longer an active administrator with a live session: ErrActorRevoked.
	ResetPassword(ctx context.Context, actor Actor, userID, newHash string) error
	// RenameUser changes only a local account's username and audits it as actor in one
	// transaction. Not local or missing: ErrNotFound; name taken: ErrAlreadyExists.
	RenameUser(ctx context.Context, actor, userID, newName string) error
	// UpdateProfile sets a local account's display name and email and nothing else. Not local
	// or missing: ErrNotFound.
	UpdateProfile(ctx context.Context, userID, displayName, email string) error
	// SetRole and SetStatus change a local account's role or status and, in the same
	// transaction, delete its sessions, MFA challenges, device pairings and app passwords. A
	// change that would leave no active local administrator is ErrLastAdmin. Not local or
	// missing: ErrNotFound. An actor no longer an active administrator with a live session:
	// ErrActorRevoked, checked in the same transaction before the write.
	SetRole(ctx context.Context, actor Actor, userID, role string) error
	SetStatus(ctx context.Context, actor Actor, userID, status string) error
	// EnableKyIdentityUser: a person the directory deleted is ErrSubjectEnded, as in ReattachSSOUser.
	EnableKyIdentityUser(ctx context.Context, actor Actor, userID, binding string) error
	// SetSSORole sets the role of an active SSO account and nothing else, so a login never writes
	// back a status it read before a concurrent deactivation, and in the same transaction (row
	// first) deletes its sessions, MFA challenges, device pairings and app passwords. Inactive,
	// local or missing: ErrNotFound. A non-empty binding (a PostgreSQL sign-in) is rechecked as in
	// CreateSSOUser, and the row must still carry it: ErrBindingChanged otherwise.
	SetSSORole(ctx context.Context, userID, role, binding string) error
	// UpdateSCIMUser writes the username, email and display name of an account in scope and only
	// the access the request changes relative to what SCIM read (expectedRole, expectedStatus). A
	// removal (deactivation, demotion) always lands first, with the revocation of every grant, in
	// its own row-first transaction. A grant (activation, promotion) lands only together with the
	// profile write and only if the stored value still equals what SCIM read, else
	// ErrAccessChanged and nothing more is written. Outside scope or missing: ErrNotFound; a
	// username another row holds exactly: ErrAlreadyExists. The account of a person the directory deleted
	// never changes: ErrSubjectEnded, or nil if u is inactive.
	UpdateSCIMUser(ctx context.Context, scope SCIMScope, u *User, expectedRole, expectedStatus string) error
	// DeleteSCIMUser is DeleteUser for an account in scope; outside scope or missing: ErrNotFound.
	DeleteSCIMUser(ctx context.Context, scope SCIMScope, id string) error
	// RevokeSCIMUser deactivates an account in scope, revokes its grants, and marks its open
	// video meetings closing in one row-first transaction; outside scope, installer-owned or
	// missing: ErrNotFound.
	RevokeSCIMUser(ctx context.Context, scope SCIMScope, id string) error
	// BoundTo is the same writes for a message of issuer's directory, whatever happened since its account was
	// read: each checks, under the lock BindSignIn and ReattachSSOUser hold, that issuer is still the stored
	// sign-in binding (ErrBindingChanged) and the account's (ErrNotFound).
	BoundTo(issuer string) BoundUsers
	BoundUsers
	// EndUnknownSubject and ReviveUnknownSubject are EndSSOUser and ResumeSSOUser for somebody who has no
	// account here yet: while an end stands, CreateUser and its siblings answer ErrSubjectEnded for an
	// active account with that issuer and subject, and for any account once the end is final. All of them
	// answer ErrSubjectExists (an ErrAlreadyExists) for somebody who has an account by now. A new account goes
	// on from the end's order, and what was kept is deleted with its creation.
	EndUnknownSubject(ctx context.Context, issuer, subject string, org OrgID, final bool, at DirectoryOrder) error
	// An end is taken back only for the org it was kept for.
	ReviveUnknownSubject(ctx context.Context, issuer, subject string, org OrgID, at DirectoryOrder) error
	// UpdateHostedProfile sets a multi-tenant kysignon account's username, display name and calendar address, each
	// kept where it is "". What another account has is never taken over, and the rest is set. An address then stays,
	// and the answer is ErrAddressTaken. A username (or a reserved one) doesn't, as people would go on seeing it: it
	// becomes "member-" and the ID, and the answer is ErrAlreadyExists. Both can be true of one answer. tokenAt: when
	// the ID token that names them was issued, in Unix seconds, 0 for the directory; a token no newer than the
	// directory's last event only fills an empty address. revision: the directory event's number, 0 without one;
	// one below the recorded number changes nothing. It returns the address the account has afterwards.
	// ErrNotFound as UpdateKySignOnProfile, and for such an older event.
	UpdateHostedProfile(ctx context.Context, userID, username, displayName, address string, tokenAt, revision int64) (string, error)
	// BindSignIn is one transaction under the local-admins lock: ErrActorRevoked unless actor is
	// System or still an active administrator with a live session; then every active account
	// whose sso_provider is in b.Disable becomes inactive (local accounts never, whatever the list)
	// and the sessions, MFA challenges, device pairings and app passwords of every account of
	// those providers are deleted; then b.Stamp, when set, becomes the sso_issuer of every
	// unstamped account of b.StampProviders; then settings are written, an empty value deleting
	// its key. A new signin_bound also deletes what EndUnknownSubject kept for any other issuer. It returns
	// how many accounts it deactivated. Any failure writes nothing.
	BindSignIn(ctx context.Context, actor Actor, b SignInBinding, settings map[string]string) (int, error)
	// ReattachSSOUser is the admin's one write on an SSO account, under the local-admins lock:
	// ErrActorRevoked unless actor is still an active administrator with a live session; then the
	// account's sso_issuer becomes binding and its status active, and its sessions, MFA challenges,
	// device pairings and app passwords are deleted. The role is untouched. It returns the previous
	// sso_issuer. Local or missing: ErrNotFound. Already bound to binding: ErrAlreadyBound, and
	// nothing is written or revoked.
	ReattachSSOUser(ctx context.Context, actor Actor, userID, binding string) (string, error)
	// CountSSOAccounts counts the active accounts BindSignIn would deactivate.
	CountSSOAccounts(ctx context.Context, providers []string) (int, error)
	CompletePasswordChange(ctx context.Context, userID, oldHash, newHash, ip string) error
	// SetOIDCEmail writes the email of a generic OIDC account (sso_provider oidc); ErrNotFound
	// for any other row. binding is rechecked as in SetSSORole.
	SetOIDCEmail(ctx context.Context, userID, email, binding string) error
	DeleteUser(ctx context.Context, id string) error
	ListUsers(ctx context.Context, offset, limit int, filter UserFilter) ([]*User, int, error)
	// SCIMUserIDs returns those of ids that name an account in scope, in any order.
	SCIMUserIDs(ctx context.Context, scope SCIMScope, ids []string) ([]string, error)
	CountUsers(ctx context.Context) (int, error)
}

// SessionStore defines repository operations for active login sessions.
type SessionStore interface {
	ClaimCalendarHandoff(ctx context.Context, org OrgID, userID, sessionID string, now time.Time) (*CalendarHandoff, string, error)
	// CreateSession inserts s only while the user still has the expected credentials and is
	// active; ErrNotFound otherwise.
	CreateSession(ctx context.Context, s *Session, expected Credentials) error
	GetSession(ctx context.Context, tokenHash string) (*Session, error)
	// TouchSession advances a live session's sliding idle deadline to newExpires, never past
	// hard_expires_at and never moving expires_at backward.
	TouchSession(ctx context.Context, tokenHash string, now, newExpires time.Time) error
	// DeleteExpiredSession deletes tokenHash only if it is expired at now (idle or hard cap)
	// and reports whether a row was deleted.
	DeleteExpiredSession(ctx context.Context, tokenHash string, now time.Time) (bool, error)
	// DeleteSession deletes every named session in one transaction: all of them end, or none.
	DeleteSession(ctx context.Context, tokenHashes ...string) error
	DeleteUserSessions(ctx context.Context, userID string) error
	// EndSSOSubject ends the sessions of the accounts issuer signs in as subject whose
	// credentials were verified before cutoff, and fences that subject's earlier logins until
	// fenceUntil. how is what their native tokens are told. EndByHand also tells those of sign-ins that ended
	// before, in org only if it is not "": the caller checks the org of live sessions.
	EndSSOSubject(ctx context.Context, issuer, subject string, org OrgID, cutoff, fenceUntil time.Time, how LoginEnd) error
	// EndSSOSession ends every session of an SSO login and fences its sid until fenceUntil;
	// org and how are EndSSOSubject's.
	EndSSOSession(ctx context.Context, sid string, org OrgID, fenceUntil time.Time, how LoginEnd) error
	// EndExportSignIns expires and fences only the export-only sign-ins of the login sid or, if sid is
	// "", those EndSSOSubject would end. Ordinary ones, also under way, go on.
	EndExportSignIns(ctx context.Context, sid, issuer, subject string, cutoff, fenceUntil time.Time) error
	// SSOSessionUser is the account that a session of the SSO login sid belongs to, or "". It also finds the
	// ones that are over and still stored, as the logout does that asks: what it may end, it must check.
	SSOSessionUser(ctx context.Context, sid string) (string, error)
	// SignInRestored reports that a web session ended only because the provider was restored (EndRestored),
	// so its browser may keep its calendar key. False once anything else ended that login or account, once
	// the org is deleted, and after the session's last deadline.
	SignInRestored(ctx context.Context, tokenHash string, now time.Time) (bool, error)
	// CleanExpiredSessions deletes what is over. A web session that is only idle stays, unusable, until its
	// last deadline: a restore of the provider may still say that its browser keeps the key (EndRestored).
	CleanExpiredSessions(ctx context.Context) error
	// CreateNativeFlow stores a pending native sign-in under per-prefix quotas
	// (ErrNativeFlowQuota); ConsumeNativeFlow deletes and returns a live one (ErrNotFound).
	CreateNativeFlow(ctx context.Context, f *NativeFlow, now time.Time, prefer func() []string, underFair bool) (evicted string, err error)
	ConsumeNativeFlow(ctx context.Context, stateHash string, now time.Time) (*NativeFlow, error)
	// NativeSessionEnded says whether a native token's session was revoked, expired or signed out by hand,
	// or its account ended.
	NativeSessionEnded(ctx context.Context, tokenHash string, now time.Time) (NativeSessionEnd, error)
	// BindNativeSessionDevice binds a native session to deviceID, once: ErrNotFound when the
	// session isn't native, or is already bound.
	BindNativeSessionDevice(ctx context.Context, tokenHash, deviceID string) error
}

// DeviceStore handles 90s ephemeral QR pairing sessions and paired push clients.
type DeviceStore interface {
	CreatePairing(ctx context.Context, p *DevicePairing) error
	GetPairingBySecret(ctx context.Context, secret string) (*DevicePairing, error)
	ConsumePairing(ctx context.Context, secret, deviceName, platform, pushToken string) error
	CleanExpiredPairings(ctx context.Context) error
}

// GroupStore defines repository operations for SCIM and RBAC groups.
type GroupStore interface {
	// CreateGroup and UpdateGroup refuse (ErrAlreadyExists) a name another group holds in any case.
	CreateGroup(ctx context.Context, g *Group) error
	GetGroupByName(ctx context.Context, name string) (*Group, error)
	// GroupsByExternalID lists the groups of source whose external ID is exactly externalID.
	GroupsByExternalID(ctx context.Context, externalID, source string) ([]*Group, error)
	UpdateGroup(ctx context.Context, g *Group) error
	// CreateSCIMGroup inserts g as a SCIM group with g.Members in one transaction under the
	// group-names lock: a taken name is ErrAlreadyExists, a member outside scope
	// ErrInvalidMember, and either writes nothing.
	CreateSCIMGroup(ctx context.Context, scope SCIMScope, g *Group) error
	// UpdateSCIMGroup reads SCIM group id with Members its in-scope members, lets change edit the
	// name, external ID and Members, and writes the result, in one transaction under the
	// group-names lock and the group row. Only the in-scope membership difference is written;
	// other memberships stay. change must not use the store. Missing or local: ErrNotFound; a
	// member outside scope: ErrInvalidMember; a taken name: ErrAlreadyExists; any error, or
	// change's, writes nothing.
	UpdateSCIMGroup(ctx context.Context, scope SCIMScope, id string, change func(*Group) error) (*Group, error)
	DeleteGroup(ctx context.Context, id string) error
	// ListGroups pages groups by name; source "" lists every owner.
	ListGroups(ctx context.Context, offset, limit int, source string) ([]*Group, int, error)
	RemoveGroupMember(ctx context.Context, groupID, userID string) error
	GetUserGroups(ctx context.Context, userID string) ([]*Group, error)
}

// AuditStore logs security events.
type AuditStore interface {
	LogAudit(ctx context.Context, r *AuditRecord) error
	ListAuditRecords(ctx context.Context, offset, limit int) ([]*AuditRecord, int, error)
	// ListOrgAuditRecords is one org's rows, or with org "" the platform rows (org_id NULL).
	ListOrgAuditRecords(ctx context.Context, org OrgID, offset, limit int) ([]*AuditRecord, int, error)
	// LogPlatformAudit writes a platform row (org_id NULL) that names a user: a staff read.
	LogPlatformAudit(ctx context.Context, r *AuditRecord) error
	// PruneAudit deletes records created before before, in short transactions.
	PruneAudit(ctx context.Context, before time.Time) error
}

// SignInBinding is what BindSignIn applies to SSO accounts.
type SignInBinding struct {
	Disable        []string // providers whose accounts are deactivated
	Stamp          string   // the binding stamped on unstamped accounts; "" stamps nothing
	StampProviders []string // providers whose unstamped accounts get Stamp
}

// SettingsStore handles persistent key-value configuration.
type SettingsStore interface {
	GetSetting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, val string) error
	DeleteSetting(ctx context.Context, key string) error
	GetAllSettings(ctx context.Context) (map[string]string, error)
	// GetSettings reads keys in one statement, so related rows come from one snapshot;
	// a key never written is absent from the map.
	GetSettings(ctx context.Context, keys ...string) (map[string]string, error)
	// SetSettingIfAbsent writes key only if it has no row and returns the stored value,
	// which is val unless another writer was first: a write-once row enforced by the database.
	SetSettingIfAbsent(ctx context.Context, key, val string) (string, error)
	// SetSettingAudited writes key and the audit record in one transaction.
	SetSettingAudited(ctx context.Context, key, val string, rec *AuditRecord) error
}

// CalendarStore persists calendars, their objects and the per-calendar change log.
type CalendarStore interface {
	// CreateCalendar refuses with ErrQuotaExceeded when the owner already has maxPerOwner calendars (0 = no limit).
	CreateCalendar(ctx context.Context, c *Calendar, maxPerOwner int) error
	GetCalendarBySlug(ctx context.Context, ownerKind, ownerID, slug string) (*Calendar, error)
	ListCalendarsByOwner(ctx context.Context, ownerKind, ownerID string) ([]*Calendar, error)
	GetCalendarByID(ctx context.Context, id string) (*Calendar, error)
	ListCalendarsByKind(ctx context.Context, ownerKind string) ([]*Calendar, error)
	// DeleteCalendar removes a calendar with its objects, changes and grants.
	DeleteCalendar(ctx context.Context, id string) error
	// DeleteOwnedCalendar is DeleteCalendar for ownerID's own calendar: ErrNotFound once it is somebody else's.
	DeleteOwnedCalendar(ctx context.Context, ownerID, id string) error
	// DeleteSubscribedCalendar undoes a CreateSubscribedCalendar whose events couldn't be stored. ErrClaimLost, and
	// the calendar stays, once claim isn't the stored one: another server loads it, or did.
	DeleteSubscribedCalendar(ctx context.Context, ownerID, id string, claim Claim) error
	ListGrants(ctx context.Context, calendarID string) ([]CalendarGrant, error)
	DeleteGrant(ctx context.Context, calendarID, groupID string) error // absent is not an error
	// UserGrants lists every grant that reaches userID through group membership.
	UserGrants(ctx context.Context, userID string) ([]CalendarGrant, error)
	UpdateCalendar(ctx context.Context, id string, name, description, color *string) error
	GetObject(ctx context.Context, calendarID, name string) (*CalendarObject, error)
	GetObjectByUID(ctx context.Context, calendarID, uid string) (*CalendarObject, error)
	// HeldSkeletons is the UID and data of each VEVENT object in calendarIDs whose UID is one of
	// uids, whatever its time: free/busy's view of the meetings an account holds.
	HeldSkeletons(ctx context.Context, calendarIDs, uids []string) ([]*CalendarObject, error)
	ListObjects(ctx context.Context, calendarID string) ([]*CalendarObject, error)
	// SponsoredCancellationCopies finds trusted sender-funded copies for an already validated
	// pending internal CANCEL, independently of current grants.
	SponsoredCancellationCopies(ctx context.Context, deliveryID, recipientID, uid string) ([]*CalendarObject, error)
	// ApplyInternalCancellation exchanges the pending CANCEL body and all prepared copy
	// mutations atomically. Sender-funded snapshots require the trusted delivery tuple;
	// paid/legacy snapshots are supplied only through normal permission-checked lookup.
	ApplyInternalCancellation(ctx context.Context, deliveryID, recipientID string, changes []CancellationChange, lim OwnerLimits) error
	ListObjectsInRange(ctx context.Context, calendarID, component string, start, end int64) ([]*CalendarObject, error)
	// PutObject enforces lim across every calendar of the target calendar's owner, atomically with the write.
	PutObject(ctx context.Context, o *CalendarObject, ifMatch string, ifNoneMatch bool, lim OwnerLimits) (created bool, err error)
	// PutObjectPlanned is PutObject with plan run inside its transaction (see Planner).
	PutObjectPlanned(ctx context.Context, o *CalendarObject, ifMatch string, ifNoneMatch bool, lim OwnerLimits, plan Planner) (created bool, err error)
	DeleteObject(ctx context.Context, calendarID, name, ifMatch string) error
	// DeleteObjectPlanned is DeleteObject with plan run inside its transaction (see Planner);
	// lim bounds the messages it queues.
	DeleteObjectPlanned(ctx context.Context, calendarID, name, ifMatch string, lim OwnerLimits, plan Planner) error
	// DueOutbox lists up to limit pending messages whose next attempt is at or before now, oldest first.
	DueOutbox(ctx context.Context, now time.Time, limit int) ([]*OutboxMessage, error)
	// MailOutbox lists up to limit messages that KyPost has and that are due to be asked about.
	MailOutbox(ctx context.Context, now time.Time, limit int) ([]*OutboxMessage, error)
	// FinishOutbox records one delivery attempt: status delivered, failed, OutboxWithMail (ask at next) or pending (retry at
	// next). A finished message's body is cleared.
	FinishOutbox(ctx context.Context, id, status string, next time.Time, lastError string) error
	// ExpireOutbox wipes pending payloads whose expiry has passed, whatever their org's state.
	ExpireOutbox(ctx context.Context, now time.Time) (int64, error)
	// PruneOutbox deletes finished messages created before before.
	PruneOutbox(ctx context.Context, before time.Time) error
	// PruneInboxMail deletes what arrived by mail before before and was never filed.
	PruneInboxMail(ctx context.Context, before time.Time) error
	// MeetingGuests lists a meeting's guests by email.
	MeetingGuests(ctx context.Context, meetingID string) ([]MeetingGuest, error)
	// SetMeetingGuests replaces them and records guestsError and the next refresh (nil: none).
	SetMeetingGuests(ctx context.Context, meetingID string, guests []MeetingGuest, guestsError string, refreshAt *time.Time) error
	// RefreshPresence adds a push row for every everyday member without one and makes rows
	// whose refresh time has come due again; DuePresence lists due rows, oldest attempt first.
	RefreshPresence(ctx context.Context, now time.Time) error
	DuePresence(ctx context.Context, now time.Time, limit int) ([]PresencePush, error)
	// PushedPresence records rev as sent and the next refresh; RetryPresence backs off.
	PushedPresence(ctx context.Context, userID string, rev int64, refresh time.Time) error
	RetryPresence(ctx context.Context, userID string, next time.Time) error
	// RefreshMeetings makes open meetings whose refresh time has come due again.
	RefreshMeetings(ctx context.Context, now time.Time) error
	// GuestLink is email's sealed guest link on senderID's open meeting for uid (ErrNotFound:
	// none); pending reports a change KyMessages has not answered yet.
	GuestLink(ctx context.Context, senderID, uid, email string) (sealed string, pending bool, err error)
	// OpenMeeting is the object's open video meeting (ErrNotFound when none).
	OpenMeeting(ctx context.Context, calendarID, name string) (*VideoMeeting, error)
	// OpenMeetings maps object names in calendarID to their open video meeting.
	OpenMeetings(ctx context.Context, calendarID string) (map[string]*VideoMeeting, error)
	// DueMeetings lists up to limit meetings owed a sync whose next attempt is due, oldest first.
	// Open rows require a serving org; closing rows are returned regardless of org serving state.
	DueMeetings(ctx context.Context, now time.Time, limit int) ([]*VideoMeeting, error)
	// SyncedMeeting records a PUT KyMessages accepted for rev; a later write keeps it due.
	SyncedMeeting(ctx context.Context, id string, rev int64, synced, memberURL string) error
	// ClosedMeeting records a close KyMessages accepted: the ID is never used again.
	ClosedMeeting(ctx context.Context, id string) error
	// RetryMeeting records a failed attempt to retry at next.
	RetryMeeting(ctx context.Context, id string, next time.Time, lastError string) error
	// FailedMeeting records a PUT refusal for rev on an open meeting; the next write makes it due again.
	FailedMeeting(ctx context.Context, id string, rev int64, lastError string) error
	// CloseUserMeetings marks every open video meeting created by userID as closing.
	CloseUserMeetings(ctx context.Context, userID string) error
	// UnclosedMeetings lists every non-closed video meeting created by userID, oldest first.
	UnclosedMeetings(ctx context.Context, userID string) ([]*VideoMeeting, error)
	// CloseOrgMeetings marks every open video meeting of a deleted org as closing, leaving
	// already-closing meetings' retry/backoff state intact. Refuses staff, DefaultOrg, or any
	// non-deleted org with ErrNotPurgeable; returns ErrNotFound if missing.
	CloseOrgMeetings(ctx context.Context, staff, org OrgID) error
	// UnclosedOrgMeetings lists every non-closed video meeting owned by a user of org, oldest first.
	UnclosedOrgMeetings(ctx context.Context, org OrgID) ([]*VideoMeeting, error)
	// DeferOrgMeetings postpones currently-due or freshly-closing meetings of org to next during
	// a peer outage without incrementing attempts or shortening longer backoffs.
	DeferOrgMeetings(ctx context.Context, org OrgID, now, next time.Time, lastError string) error
	ChangesSince(ctx context.Context, calendarID string, seq int64) ([]CalendarChange, error)
	PruneChanges(ctx context.Context, before time.Time) error
	SyncEpoch(ctx context.Context) (string, error)

	// CreateSubscribedCalendar creates c with its subscription. ErrQuotaExceeded when the owner
	// has maxCalendars calendars or maxSubscriptions subscriptions (0 = no limit).
	CreateSubscribedCalendar(ctx context.Context, c *Calendar, sub *Subscription, maxCalendars, maxSubscriptions int) error
	GetSubscription(ctx context.Context, calendarID string) (*Subscription, error)
	// DueSubscriptions lists up to limit subscriptions whose next check is at or before now. It
	// leaves out those whose org doesn't serve or whose owner isn't active; they wait for the return. And
	// those a server checks now. Orgs take turns on a hosted server, owners on any other.
	DueSubscriptions(ctx context.Context, now time.Time, limit int) ([]*Subscription, error)
	// SubscriptionPaused reports whether DueSubscriptions leaves the calendar out.
	SubscriptionPaused(ctx context.Context, calendarID string) (bool, error)
	// Every write of a subscription below names the owner it is for, the person who asks or the one a
	// refresh read, and is ErrNotFound, and stores nothing, once the calendar is somebody else's.

	// ClaimDueSubscription keeps a subscription that is due at now for its caller, on any server, until the
	// check is recorded or released, SubscriptionClaim at most. "" if it is not due or somebody else's. The
	// check must end within that time: after it another server may claim the subscription, and then every
	// write that names the older claim changes nothing.
	ClaimDueSubscription(ctx context.Context, calendarID string, now time.Time) (Claim, error)
	// ClaimSubscriptionCheck is ClaimDueSubscription for a check somebody asks for: due or not, but only
	// when the last check is older than notAfter (or there was none). It sets checked_at to now.
	ClaimSubscriptionCheck(ctx context.Context, calendarID string, now, notAfter time.Time) (Claim, error)
	// ClaimSubscription is ClaimDueSubscription for a change of the link: due or not.
	ClaimSubscription(ctx context.Context, calendarID string, now time.Time) (Claim, error)
	// ReleaseSubscription ends claim, whose check recorded nothing. A later one stays.
	ReleaseSubscription(ctx context.Context, calendarID string, claim Claim) error
	// RecordSubscriptionCheck stores the outcome of one fetch for sub.OwnerID: validators, times, failures, error.
	// It ends sub.Claim, and is ErrClaimLost, and stores nothing, if that isn't the stored claim, none included.
	// ErrOwnerPaused, and nothing stored, if the owner was stopped meanwhile.
	RecordSubscriptionCheck(ctx context.Context, sub *Subscription) error
	// ReplaceSubscriptionObjects makes objs the calendar's whole content in one transaction, with
	// one change row per object added, changed or removed. lim applies as in PutObject. link, unless
	// nil, is the subscription they were loaded for: the same transaction stores its link and host and
	// what RecordSubscriptionCheck does, so a calendar never has one link and another's objects.
	// ErrOwnerPaused if the owner isn't active, ErrClaimLost if claim isn't the stored one.
	ReplaceSubscriptionObjects(ctx context.Context, ownerID, calendarID string, objs []*CalendarObject, lim OwnerLimits, claim Claim, link *Subscription) error

	// Hosted subscriptions ("Outside calendars", EE15). AttachSubscription subscribes a calendar
	// the owner created through the sync API (sealed name, no objects yet): ErrNotFound unless
	// it is ownerID's personal calendar in org with sealed metadata and no subscription. Like
	// CreateSubscribedCalendar it sets sub.Claim.
	AttachSubscription(ctx context.Context, org OrgID, ownerID, calendarID string, sub *Subscription, maxSubscriptions int) error
	// DetachSubscription undoes an attach whose first refresh failed; the calendar stays. So does the
	// subscription once claim isn't the stored one: another server loads it.
	DetachSubscription(ctx context.Context, ownerID, calendarID string, claim Claim) error
	// SubscriptionSealTarget is the calendar's org and its newest key version with that
	// version's public key, which a hosted refresh seals to (EE9(5)).
	SubscriptionSealTarget(ctx context.Context, calendarID string) (org OrgID, version uint64, publicKey []byte, err error)
	// SubscriptionMarks are the marks a hosted refresh stored with calendarID's entries, by object name.
	SubscriptionMarks(ctx context.Context, calendarID string) (map[string]string, error)
	// ReplaceSealedSubscription is ReplaceSubscriptionObjects for a hosted refresh. An entry f keeps isn't
	// written: no change row, the same ETag. The worker keys no entry names any more go in the same
	// transaction. ErrRotateRequired when the worker key's version is no longer the calendar's newest,
	// ErrSubscriptionChanged when a kept entry isn't as f says. ErrSubscriptionTooLarge, and nothing
	// changed, when the entries, kept ones too, count more than MaxSealedSubscription.
	ReplaceSealedSubscription(ctx context.Context, ownerID, calendarID string, f SealedFeed, lim OwnerLimits) error
	// WorkerWraps are calendarID's worker key wraps by ID, for the IDs that exist.
	WorkerWraps(ctx context.Context, calendarID string, ids []string) (map[string]WorkerWrap, error)
}
