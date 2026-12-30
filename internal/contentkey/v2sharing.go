package contentkey

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
)

// Client-side sharing, group keys, rotation, handover, share policy, and verified "Shared with"
// planners (E2EE spec P4 / CE5: EE6, EE7, EE9, EE17, EE21, EE22). Pure functions with no store
// or network dependencies; builds and tests natively and as WebAssembly (EE5).

var (
	// ErrChainForked is returned when a chain has more than one head and writes or normal
	// extensions must halt until a resolve or re-anchor merges every fork head (EE17).
	ErrChainForked = errors.New("contentkey: chain is forked; resolve or re-anchor required")
	// ErrRotationRequired is returned when a client attempts to write or share under a key
	// version that EE9(2)'s due check marks due for rotation (never trusting rotate_required).
	ErrRotationRequired = errors.New("contentkey: key-version chain is due for rotation")
	// ErrPersonalGroupGrants is returned when moving an org to admin-signed while personal
	// calendars still hold group grants (EE22, round 14 Opus N5 / round 15 Neon M2).
	ErrPersonalGroupGrants = errors.New("contentkey: personal calendars still have group grants")
	// ErrAdminSignedPaused is returned when a member client pauses org-root-dependent grant and
	// roster signing because the org moved to admin-signed while a personal calendar has a live
	// group grant (EE22, round 14 Opus N5 / round 15 Neon M2).
	ErrAdminSignedPaused = errors.New("contentkey: org-root-dependent signing paused while personal group grants remain")
	// ErrBootstrapUnconfirmed is returned when granting a calendar to a group without confirming
	// the group's members and record-#1 signer (EE21, round 6/7).
	ErrBootstrapUnconfirmed = errors.New("contentkey: group roster bootstrap not confirmed")
	// ErrComparisonRequired is returned when marking a roster add compared=yes without an exact
	// per-member identity safety-number match (EE7).
	ErrComparisonRequired = errors.New("contentkey: safety-number comparison required for compared=yes")
	// ErrHandoverNotAllowed is returned when a handover is attempted outside EE6's conditions.
	ErrHandoverNotAllowed = errors.New("contentkey: handover outside EE6 conditions")
)

// SignedWrap pairs a signed wrap record (EE20) with its HPKE ciphertext (SealSeedV2).
type SignedWrap struct {
	TargetKind string
	TargetID   string
	Version    uint64
	Record     Record
	Ciphertext []byte
}

// ChainPlan is the signed key-version chain record, optional new key, and signed wraps a client
// uploads to /api/e2ee/v1/ for create, share, rotate, handover or resolve.
type ChainPlan struct {
	Record      Record
	GroupKey    *KeyPair     // non-nil on group create/rotate/resolve
	CalendarKey *CalendarKey // non-nil on calendar create/rotate/resolve
	Wraps       []SignedWrap
	Pending     []PendingTarget
	MarkRotate  bool
}

// OrgRootPauseState reports whether a member client must pause org-root-dependent grant and
// roster signing because the org is admin-signed while one or more personal calendars still have
// live group grants (EE22, round 14 Opus N5, round 15 Neon M2). A personal owner's own revoke of
// that grant stays allowed and clears the pause once none remain.
type OrgRootPauseState struct {
	Paused                 bool
	PersonalGroupCalendars []string
}

// CheckAdminSignedPause inspects a verified org root and the member's verified personal calendar
// grant chains. If the org policy is admin-signed and any personal calendar still has a live
// group grant, org-root-dependent grant and roster signing pauses until those grants are revoked.
func CheckAdminSignedPause(root *OrgRoot, personalCalendars map[string]*AuthChain) OrgRootPauseState {
	if root == nil || root.Policy() != "admin-signed" {
		return OrgRootPauseState{}
	}
	var cals []string
	for calID, gc := range personalCalendars {
		if gc == nil {
			continue
		}
		st, ok := gc.State()
		if !ok {
			continue
		}
		for k := range st {
			if kind, _ := splitGrantKey(k); kind == "group" {
				cals = append(cals, calID)
				break
			}
		}
	}
	slices.Sort(cals)
	return OrgRootPauseState{Paused: len(cals) > 0, PersonalGroupCalendars: cals}
}

func orgRootBlocked(pins *PinState, org string) bool {
	return pins != nil && pins.Org(org).Blocked
}

func nextChainSeq(heads [][32]byte, accepted map[[32]byte]Record) uint64 {
	var top uint64
	for _, h := range heads {
		if r, ok := accepted[h]; ok {
			top = max(top, r.FieldInt(sequenceField[r.Type]))
		}
	}
	return top + 1
}

// ---- Org-root planners (EE7, EE22) ----

// PlanOrgRootGenesis signs the first org-root record (seq 1). Moving to admin-signed is refused
// while personalGroupGrantsCount > 0 (EE22, round 14 Opus N5).
func PlanOrgRootGenesis(dev *VerifiedDevice, devBundles *BundleChain, policy string, personalGroupGrantsCount int, cutoffs []Cutoff) (Record, error) {
	if !dev.canSignSharedRecords() || !slices.Contains(enumPolicy, policy) {
		return Record{}, ErrLifecycle
	}
	if policy == "admin-signed" && personalGroupGrantsCount > 0 {
		return Record{}, ErrPersonalGroupGrants
	}
	b, ok := devBundles.Head()
	if !ok || string(b.Field("account ID")) != dev.Account {
		return Record{}, ErrLifecycle
	}
	return makeOrgRootGenesis(dev.Org, dev.Account, b.Hash(), policy, cutoffs, dev.devRef(), dev.DeviceSign)
}

// PlanOrgRootPolicy signs an org-root policy change (EE7, EE22). Moving from confirm to
// admin-signed is refused while personalGroupGrantsCount > 0.
func PlanOrgRootPolicy(dev *VerifiedDevice, root *OrgRoot, policy string, personalGroupGrantsCount int, cutoffs []Cutoff) (Record, error) {
	if !dev.valid() || root == nil || !slices.Contains(enumPolicy, policy) || len(cutoffs) == 0 {
		return Record{}, ErrLifecycle
	}
	if len(root.Heads) > 1 {
		return Record{}, ErrChainForked
	}
	head, ok := root.Head()
	if !ok {
		return Record{}, ErrChain
	}
	st, ok := root.State()
	if !ok || st[dev.Account] == "" {
		return Record{}, ErrSigner
	}
	if policy == "admin-signed" && root.Policy() != "admin-signed" && personalGroupGrantsCount > 0 {
		return Record{}, ErrPersonalGroupGrants
	}
	ph, err := EncodeHashes(head)
	if err != nil {
		return Record{}, err
	}
	cs, err := EncodeCutoffs(cutoffs...)
	if err != nil {
		return Record{}, err
	}
	r, err := NewRecord(TypeOrgRoot, dev.Org, encInt(nextChainSeq(root.Heads, root.Accepted)), ph,
		s2b("policy"), nil, nil, emptyList, s2b(policy), cs, emptyList)
	if err != nil {
		return Record{}, err
	}
	return dev.signDevice(r)
}

// PlanOrgRootDomains signs the org's verified email domain list as a `domains` record on a
// single-headed org root (EE22, EE23). The caller signs only after showing the list to the
// admin, who confirms it; the list replaces the previous one, and members' clients alert on
// every domain it drops (EE22).
func PlanOrgRootDomains(dev *VerifiedDevice, root *OrgRoot, domains []string) (Record, error) {
	if !dev.valid() || root == nil {
		return Record{}, ErrLifecycle
	}
	if len(root.Heads) > 1 {
		return Record{}, ErrChainForked
	}
	head, ok := root.Head()
	if !ok {
		return Record{}, ErrChain
	}
	if st, ok := root.State(); !ok || st[dev.Account] == "" {
		return Record{}, ErrSigner
	}
	ph, err := EncodeHashes(head)
	if err != nil {
		return Record{}, err
	}
	norm := make([]string, len(domains))
	for i, d := range domains {
		norm[i] = NormalizeDomain(d)
	}
	ds := make([][]byte, 0, len(domains))
	for _, d := range slices.Sorted(slices.Values(norm)) {
		if d == "" || (len(ds) > 0 && string(ds[len(ds)-1]) == d) {
			return Record{}, ErrLifecycle
		}
		ds = append(ds, s2b(d))
	}
	list, err := encList(ds)
	if err != nil {
		return Record{}, err
	}
	r, err := NewRecord(TypeOrgRoot, dev.Org, encInt(nextChainSeq(root.Heads, root.Accepted)), ph,
		s2b("domains"), nil, nil, list, nil, emptyList, emptyList)
	if err != nil {
		return Record{}, err
	}
	return dev.signDevice(r)
}

// PlanOrgRootAddAdmin signs an add-admin record on a single-headed org root (EE22).
func PlanOrgRootAddAdmin(dev *VerifiedDevice, root *OrgRoot, adminAccount string, adminBundleHash [32]byte, cutoffs []Cutoff) (Record, error) {
	if !dev.valid() || root == nil || adminAccount == "" {
		return Record{}, ErrLifecycle
	}
	if len(root.Heads) > 1 {
		return Record{}, ErrChainForked
	}
	head, ok := root.Head()
	if !ok {
		return Record{}, ErrChain
	}
	st, ok := root.State()
	if !ok || st[dev.Account] == "" {
		return Record{}, ErrSigner
	}
	_, replacing := st[adminAccount]
	if replacing != (len(cutoffs) > 0) {
		return Record{}, ErrChain
	}
	ph, err := EncodeHashes(head)
	if err != nil {
		return Record{}, err
	}
	cs, err := EncodeCutoffs(cutoffs...)
	if err != nil {
		return Record{}, err
	}
	r, err := NewRecord(TypeOrgRoot, dev.Org, encInt(nextChainSeq(root.Heads, root.Accepted)), ph,
		s2b("add-admin"), s2b(adminAccount), adminBundleHash[:], emptyList, nil, cs, emptyList)
	if err != nil {
		return Record{}, err
	}
	return dev.signDevice(r)
}

// PlanOrgRootRemoveAdmin signs a remove-admin record with cutoffs (EE22).
func PlanOrgRootRemoveAdmin(dev *VerifiedDevice, root *OrgRoot, adminAccount string, cutoffs []Cutoff) (Record, error) {
	if !dev.valid() || root == nil || adminAccount == "" || len(cutoffs) == 0 {
		return Record{}, ErrLifecycle
	}
	if len(root.Heads) > 1 {
		return Record{}, ErrChainForked
	}
	head, ok := root.Head()
	if !ok {
		return Record{}, ErrChain
	}
	st, ok := root.State()
	if !ok || st[dev.Account] == "" || st[adminAccount] == "" {
		return Record{}, ErrSigner
	}
	ph, err := EncodeHashes(head)
	if err != nil {
		return Record{}, err
	}
	cs, err := EncodeCutoffs(cutoffs...)
	if err != nil {
		return Record{}, err
	}
	r, err := NewRecord(TypeOrgRoot, dev.Org, encInt(nextChainSeq(root.Heads, root.Accepted)), ph,
		s2b("remove-admin"), s2b(adminAccount), nil, emptyList, nil, cs, emptyList)
	if err != nil {
		return Record{}, err
	}
	return dev.signDevice(r)
}

// PlanOrgRootReRoot signs a re-root record naming every previous org-root head (EE22). Moving to
// admin-signed is refused while personalGroupGrantsCount > 0.
func PlanOrgRootReRoot(dev *VerifiedDevice, devBundles *BundleChain, root *OrgRoot, policy string, personalGroupGrantsCount int, domains []string, cutoffs []Cutoff) (Record, error) {
	if !dev.valid() || root == nil || len(root.Heads) == 0 || !slices.Contains(enumPolicy, policy) || len(cutoffs) == 0 {
		return Record{}, ErrLifecycle
	}
	if policy == "admin-signed" && personalGroupGrantsCount > 0 {
		return Record{}, ErrPersonalGroupGrants
	}
	b, ok := devBundles.Head()
	if !ok || string(b.Field("account ID")) != dev.Account {
		return Record{}, ErrLifecycle
	}
	ph, err := EncodeHashes(root.Heads...)
	if err != nil {
		return Record{}, err
	}
	cs, err := EncodeCutoffs(cutoffs...)
	if err != nil {
		return Record{}, err
	}
	domList := emptyList
	if len(root.Heads) > 1 && len(domains) > 0 {
		ds := make([][]byte, len(domains))
		for i, d := range domains {
			ds[i] = s2b(d)
		}
		domList, err = encList(ds)
		if err != nil {
			return Record{}, err
		}
	}
	bh := b.Hash()
	r, err := NewRecord(TypeOrgRoot, dev.Org, encInt(nextChainSeq(root.Heads, root.Accepted)), ph,
		s2b("re-root"), s2b(dev.Account), bh[:], domList, s2b(policy), cs, emptyList)
	if err != nil {
		return Record{}, err
	}
	return dev.signDevice(r)
}

// ---- Roster planners (EE6, EE7, EE21) ----

// RosterAddIn holds the verified inputs for planning a signed roster add record.
type RosterAddIn struct {
	Dev                  *VerifiedDevice
	GroupID              string
	Roster               *AuthChain // nil or empty for record #1
	Root                 *OrgRoot   // nil when org has no root (confirm)
	Dir                  Directory
	Pins                 *PinState
	Pause                OrgRootPauseState
	MemberAccount        string
	MemberBundle         Record
	Compared             bool          // true only when per-member safety-number comparison succeeded
	ComparedSafetyNumber *SafetyNumber // required when Compared == true; must match MemberBundle's identity
	Cutoffs              []Cutoff      // required iff replacing an existing member entry
}

// PlanRosterAdd builds and signs a roster add record (EE7, EE21). Under admin-signed, only an
// admin signs; under confirm, a current member signs (record #1 by any non-self account, and an
// emptied roster reopens only by an admin under every policy). Setting compared=yes requires an
// exact match against the member's identity safety number; batch approval sets compared=no.
func PlanRosterAdd(in RosterAddIn) (Record, error) {
	if !in.Dev.canSignSharedRecords() || in.GroupID == "" || in.MemberAccount == "" {
		return Record{}, ErrLifecycle
	}
	if in.Pause.Paused {
		return Record{}, ErrAdminSignedPaused
	}
	if orgRootBlocked(in.Pins, in.Dev.Org) {
		return Record{}, ErrPolicy
	}
	if in.MemberBundle.Type != TypeBundle || in.MemberBundle.Scope != in.Dev.Org || string(in.MemberBundle.Field("account ID")) != in.MemberAccount {
		return Record{}, ErrRecord
	}
	bh := in.MemberBundle.Hash()
	if !in.Dir.hasBundle(in.MemberAccount, bh[:]) {
		return Record{}, ErrChain
	}
	// EE7: compared=yes requires an exact per-member identity safety-number match.
	comparedStr := "no"
	if in.Compared {
		if in.ComparedSafetyNumber == nil {
			return Record{}, ErrComparisonRequired
		}
		wantSN, err := IdentitySafetyNumber(in.Dev.Org, in.MemberAccount, in.MemberBundle.FieldInt("identity key version"), in.MemberBundle.Field("identity public key"))
		if err != nil || wantSN != *in.ComparedSafetyNumber {
			return Record{}, ErrComparisonRequired
		}
		comparedStr = "yes"
	}
	policy := "confirm"
	isAdmin := false
	if in.Root != nil {
		policy = in.Root.Policy()
		if ast, ok := in.Root.State(); ok && ast[in.Dev.Account] != "" {
			isAdmin = true
		}
	}
	var seq uint64 = 1
	var prev [][32]byte
	replacing := false
	if in.Roster != nil && len(in.Roster.Accepted) > 0 {
		if len(in.Roster.Heads) > 1 {
			return Record{}, ErrChainForked
		}
		head, ok := in.Roster.Head()
		if !ok {
			return Record{}, ErrChain
		}
		prev = [][32]byte{head}
		seq = nextChainSeq(in.Roster.Heads, in.Roster.Accepted)
		st := in.Roster.states[head]
		switch {
		case st.had && len(st.m) == 0:
			// EE21: an emptied roster is closed; only an admin under the pinned org root reopens it.
			if !isAdmin {
				return Record{}, ErrSigner
			}
		case policy == "admin-signed":
			if !isAdmin {
				return Record{}, ErrSigner
			}
		default:
			if st.m[in.Dev.Account] == "" {
				return Record{}, ErrSigner
			}
		}
		if cur, exists := st.m[in.MemberAccount]; exists {
			if cur == memberVal(bh[:], comparedStr) {
				return Record{}, ErrChain
			}
			replacing = true
		}
	} else {
		// Record #1: under admin-signed, admin only; under confirm, never self-signed (EE21).
		if policy == "admin-signed" {
			if !isAdmin {
				return Record{}, ErrSigner
			}
		} else if in.Dev.Account == in.MemberAccount {
			return Record{}, ErrSigner
		}
	}
	if replacing != (len(in.Cutoffs) > 0) {
		return Record{}, ErrChain
	}
	ph, err := EncodeHashes(prev...)
	if err != nil {
		return Record{}, err
	}
	cs, err := EncodeCutoffs(in.Cutoffs...)
	if err != nil {
		return Record{}, err
	}
	r, err := NewRecord(TypeRoster, in.Dev.Org, s2b(in.GroupID), encInt(seq), ph, s2b("add"),
		s2b(in.MemberAccount), bh[:], s2b(comparedStr), cs, emptyList)
	if err != nil {
		return Record{}, err
	}
	return in.Dev.signDevice(r)
}

// RosterRemoveIn holds the verified inputs for planning a signed roster remove record.
type RosterRemoveIn struct {
	Dev           *VerifiedDevice
	GroupID       string
	Roster        *AuthChain
	Root          *OrgRoot
	Pins          *PinState
	Pause         OrgRootPauseState
	MemberAccount string
	Cutoffs       []Cutoff // EE21: group key chain + affected calendars' key (and under confirm, grant) heads
}

// PlanRosterRemove builds and signs a roster remove record with cutoffs (EE6, EE21).
func PlanRosterRemove(in RosterRemoveIn) (Record, error) {
	if !in.Dev.canSignSharedRecords() || in.GroupID == "" || in.Roster == nil || in.MemberAccount == "" || len(in.Cutoffs) == 0 {
		return Record{}, ErrLifecycle
	}
	if in.Pause.Paused {
		return Record{}, ErrAdminSignedPaused
	}
	if orgRootBlocked(in.Pins, in.Dev.Org) {
		return Record{}, ErrPolicy
	}
	if len(in.Roster.Heads) > 1 {
		return Record{}, ErrChainForked
	}
	head, ok := in.Roster.Head()
	if !ok {
		return Record{}, ErrChain
	}
	st, ok := in.Roster.State()
	if !ok || st[in.MemberAccount] == "" {
		return Record{}, ErrChain
	}
	policy := "confirm"
	isAdmin := false
	if in.Root != nil {
		policy = in.Root.Policy()
		if ast, ok := in.Root.State(); ok && ast[in.Dev.Account] != "" {
			isAdmin = true
		}
	}
	if policy == "admin-signed" {
		if !isAdmin {
			return Record{}, ErrSigner
		}
	} else if st[in.Dev.Account] == "" {
		return Record{}, ErrSigner
	}
	ph, err := EncodeHashes(head)
	if err != nil {
		return Record{}, err
	}
	cs, err := EncodeCutoffs(in.Cutoffs...)
	if err != nil {
		return Record{}, err
	}
	r, err := NewRecord(TypeRoster, in.Dev.Org, s2b(in.GroupID), encInt(nextChainSeq(in.Roster.Heads, in.Roster.Accepted)),
		ph, s2b("remove"), s2b(in.MemberAccount), nil, nil, cs, emptyList)
	if err != nil {
		return Record{}, err
	}
	return in.Dev.signDevice(r)
}

// CalendarCutoffHeads holds the current heads of one calendar affected by a group roster removal
// (EE21: calendar key-version head, and under confirm also the grant head).
type CalendarCutoffHeads struct {
	CalendarHead [32]byte
	HasCalHead   bool
	GrantHead    [32]byte
	HasGrantHead bool
}

// RequiredRosterRemoveCutoffs builds the EE21 cutoff list for removing a member from groupID:
// the group key-version head (when present) and every affected calendar's key-version head (plus
// its grant head under confirm).
func RequiredRosterRemoveCutoffs(groupID string, groupChain *KeyChain, policy string, affected map[string]CalendarCutoffHeads) ([]Cutoff, error) {
	var out []Cutoff
	if groupChain != nil {
		if len(groupChain.Heads) > 1 {
			return nil, ErrChainForked
		}
		if len(groupChain.Heads) == 1 {
			out = append(out, Cutoff{ChainID: ChainID("group", groupID), Head: groupChain.Heads[0], Current: true})
		}
	}
	calIDs := make([]string, 0, len(affected))
	for id := range affected {
		calIDs = append(calIDs, id)
	}
	slices.Sort(calIDs)
	for _, cid := range calIDs {
		h := affected[cid]
		if h.HasCalHead {
			out = append(out, Cutoff{ChainID: ChainID("calendar", cid), Head: h.CalendarHead, Current: true})
		}
		if policy != "admin-signed" && h.HasGrantHead {
			out = append(out, Cutoff{ChainID: ChainID("grant", cid), Head: h.GrantHead, Current: true})
		}
	}
	return out, nil
}

// ---- Grant planners (EE6, EE7, EE21) ----

// GrantIn holds the verified inputs for planning a signed calendar grant record.
type GrantIn struct {
	Dev                *VerifiedDevice
	CalendarID         string
	Owner              string // personal calendar owner, or empty for non-personal calendar
	Grants             *AuthChain
	Root               *OrgRoot
	Rosters            map[string]*AuthChain
	Pins               *PinState
	Pause              OrgRootPauseState
	TargetKind         string // "account" or "group"
	TargetID           string
	Role               string   // "reader", "editor", "manager"
	ConfirmedBootstrap bool     // required for group targets (EE21 round 6/7)
	Cutoffs            []Cutoff // required iff lowering role or changing group roster head
}

func checkGrantAuthority(dev *VerifiedDevice, owner string, grants *AuthChain, root *OrgRoot, rosters map[string]*AuthChain, action, targetKind string) error {
	policy := "confirm"
	isAdmin := false
	if root != nil {
		policy = root.Policy()
		if ast, ok := root.State(); ok && ast[dev.Account] != "" {
			isAdmin = true
		}
	}
	if owner != "" {
		if dev.Account != owner {
			return ErrSigner
		}
		if action == "grant" && targetKind == "group" && policy == "admin-signed" {
			return ErrPolicy
		}
		return nil
	}
	if grants == nil || len(grants.Accepted) == 0 {
		// First grant of a non-personal calendar: admin only (no candidate authorises itself, EE21).
		if !isAdmin {
			return ErrSigner
		}
		return nil
	}
	head, ok := grants.Head()
	if !ok {
		return ErrChainForked
	}
	st := grants.states[head]
	if !st.had {
		if !isAdmin {
			return ErrSigner
		}
		return nil
	}
	if policy == "admin-signed" {
		if !isAdmin {
			return ErrSigner
		}
		return nil
	}
	// Under confirm: manager holder (or editor holder when no manager grant exists), OR former-group
	// manager/editor member for handover when the last grant was revoked (EE6, EE21).
	if len(st.m) == 0 && st.last != "" {
		if action != "grant" {
			return ErrSigner
		}
		parts := fields(st.last, 3)
		if roleRank[parts[1]] >= roleRank["editor"] && len(parts[2]) == 32 {
			rc := rosters[parts[0]]
			rh := [32]byte([]byte(parts[2]))
			if rc != nil && !GroupGrantPendingForCalendar("", rh, rc) {
				if rst, ok := rc.State(); ok && rst[dev.Account] != "" {
					return nil
				}
			}
		}
		return ErrSigner
	}
	need := "editor"
	for _, v := range st.m {
		if r, _ := splitGrantVal(v); r == "manager" {
			need = "manager"
		}
	}
	for k, v := range st.m {
		role, rh := splitGrantVal(v)
		if roleRank[role] < roleRank[need] {
			continue
		}
		kind, id := splitGrantKey(k)
		if kind == "account" && id == dev.Account {
			return nil
		}
		if kind == "group" && len(rh) == 32 {
			rc := rosters[id]
			if rc != nil && !GroupGrantPendingForCalendar(owner, [32]byte([]byte(rh)), rc) {
				if rst, ok := rc.State(); ok && rst[dev.Account] != "" {
					return nil
				}
			}
		}
	}
	return ErrSigner
}

// PlanGrant builds and signs a calendar grant record (EE6, EE7, EE21). Enforces owner-only
// personal grants, refuses personal->group grants under admin-signed (round 13 Gemini M3.1),
// refuses empty group roster heads under every policy (round 16 Neon F2), requires bootstrap
// confirmation for group targets, and honors org-root admin-signed pause (round 14 Opus N5).
func PlanGrant(in GrantIn) (Record, error) {
	if !in.Dev.canSignSharedRecords() || in.CalendarID == "" || !slices.Contains(enumTargetKind, in.TargetKind) || in.TargetID == "" || !slices.Contains(enumRole, in.Role) {
		return Record{}, ErrLifecycle
	}
	// Personal account grants are owner-controlled; org-root-dependent grants pause under Pause.
	if in.Pause.Paused && (in.Owner == "" || in.TargetKind == "group") {
		return Record{}, ErrAdminSignedPaused
	}
	if orgRootBlocked(in.Pins, in.Dev.Org) && in.Owner == "" {
		return Record{}, ErrPolicy
	}
	if in.Grants != nil && len(in.Grants.Heads) > 1 {
		return Record{}, ErrChainForked
	}
	if err := checkGrantAuthority(in.Dev, in.Owner, in.Grants, in.Root, in.Rosters, "grant", in.TargetKind); err != nil {
		return Record{}, err
	}
	var rh []byte
	if in.TargetKind == "group" {
		if !in.ConfirmedBootstrap {
			return Record{}, ErrBootstrapUnconfirmed
		}
		rc := in.Rosters[in.TargetID]
		if rc == nil {
			return Record{}, ErrChain
		}
		if len(rc.Heads) > 1 {
			return Record{}, ErrChainForked
		}
		head, ok := rc.Head()
		if !ok {
			return Record{}, ErrChain // empty roster refused under every policy (round 16 Neon F2)
		}
		if rst, ok := rc.State(); !ok || len(rst) == 0 {
			return Record{}, ErrChain // emptied roster has no active member
		}
		rh = head[:]
	}
	var seq uint64 = 1
	var prev [][32]byte
	needCutoffs := false
	if in.Grants != nil && len(in.Grants.Accepted) > 0 {
		head, ok := in.Grants.Head()
		if !ok {
			return Record{}, ErrChain
		}
		prev = [][32]byte{head}
		seq = nextChainSeq(in.Grants.Heads, in.Grants.Accepted)
		st := in.Grants.states[head]
		key := grantKey(in.TargetKind, in.TargetID)
		if old, exists := st.m[key]; exists {
			oldRole, oldRH := splitGrantVal(old)
			val := grantVal(in.Role, rh)
			if old == val {
				return Record{}, ErrChain
			}
			changed := oldRH != string(rh)
			lowered := !changed && roleRank[in.Role] < roleRank[oldRole]
			needCutoffs = changed || lowered
		}
	}
	if needCutoffs != (len(in.Cutoffs) > 0) {
		return Record{}, ErrChain
	}
	ph, err := EncodeHashes(prev...)
	if err != nil {
		return Record{}, err
	}
	cs, err := EncodeCutoffs(in.Cutoffs...)
	if err != nil {
		return Record{}, err
	}
	r, err := NewRecord(TypeGrant, in.Dev.Org, s2b(in.CalendarID), encInt(seq), ph, s2b("grant"),
		s2b(in.TargetKind), s2b(in.TargetID), s2b(in.Role), rh, cs, emptyList)
	if err != nil {
		return Record{}, err
	}
	return in.Dev.signDevice(r)
}

// GrantRevokeIn holds the verified inputs for planning a signed calendar grant revoke record.
type GrantRevokeIn struct {
	Dev        *VerifiedDevice
	CalendarID string
	Owner      string
	Grants     *AuthChain
	Root       *OrgRoot
	Rosters    map[string]*AuthChain
	Pins       *PinState
	Pause      OrgRootPauseState
	TargetKind string
	TargetID   string
	Cutoffs    []Cutoff
}

// PlanGrantRevoke builds and signs a calendar grant revoke record (EE6, EE21). A personal
// calendar's owner is ALWAYS allowed to revoke its own grant even while Pause.Paused is true
// (round 14 Opus N5 / round 15 Neon M2), so revoking the personal group grant clears the pause.
func PlanGrantRevoke(in GrantRevokeIn) (Record, error) {
	if !in.Dev.canSignSharedRecords() || in.CalendarID == "" || in.Grants == nil || !slices.Contains(enumTargetKind, in.TargetKind) || in.TargetID == "" || len(in.Cutoffs) == 0 {
		return Record{}, ErrLifecycle
	}
	// Personal owner's own revoke is NEVER paused (EE22, round 14 Opus N5, round 15 Neon M2).
	if in.Pause.Paused && !(in.Owner != "" && in.Dev.Account == in.Owner) {
		return Record{}, ErrAdminSignedPaused
	}
	if orgRootBlocked(in.Pins, in.Dev.Org) && in.Owner == "" {
		return Record{}, ErrPolicy
	}
	if len(in.Grants.Heads) > 1 {
		return Record{}, ErrChainForked
	}
	head, ok := in.Grants.Head()
	if !ok {
		return Record{}, ErrChain
	}
	if err := checkGrantAuthority(in.Dev, in.Owner, in.Grants, in.Root, in.Rosters, "revoke", in.TargetKind); err != nil {
		return Record{}, err
	}
	st, ok := in.Grants.State()
	if !ok || st[grantKey(in.TargetKind, in.TargetID)] == "" {
		return Record{}, ErrChain
	}
	ph, err := EncodeHashes(head)
	if err != nil {
		return Record{}, err
	}
	cs, err := EncodeCutoffs(in.Cutoffs...)
	if err != nil {
		return Record{}, err
	}
	r, err := NewRecord(TypeGrant, in.Dev.Org, s2b(in.CalendarID), encInt(nextChainSeq(in.Grants.Heads, in.Grants.Accepted)),
		ph, s2b("revoke"), s2b(in.TargetKind), s2b(in.TargetID), nil, nil, cs, emptyList)
	if err != nil {
		return Record{}, err
	}
	return in.Dev.signDevice(r)
}

// BootstrapGroupGrantIn holds the verified inputs for signing a group's first roster add and a
// calendar's grant naming that roster head in one batch (EE21, round 5, round 16 Neon F2).
type BootstrapGroupGrantIn struct {
	Dev                  *VerifiedDevice
	CalendarID           string
	Owner                string
	Grants               *AuthChain
	Root                 *OrgRoot
	Rosters              map[string]*AuthChain // existing rosters for calendar authority check
	Dir                  Directory
	Pins                 *PinState
	Pause                OrgRootPauseState
	GroupID              string
	FirstMember          string
	FirstMemberBundle    Record
	Compared             bool
	ComparedSafetyNumber *SafetyNumber
	Role                 string
}

// PlanBootstrapGroupGrant signs group G's first roster add (record #1) and calendar C's grant
// to G naming that record's hash in one atomic batch (EE21, round 5, round 16 Neon F2).
func PlanBootstrapGroupGrant(in BootstrapGroupGrantIn) (rosterRec Record, grantRec Record, err error) {
	if in.Rosters != nil && in.Rosters[in.GroupID] != nil && len(in.Rosters[in.GroupID].Accepted) > 0 {
		return Record{}, Record{}, ErrChain // group already has a roster; use PlanGrant directly
	}
	if err := checkGrantAuthority(in.Dev, in.Owner, in.Grants, in.Root, in.Rosters, "grant", "group"); err != nil {
		return Record{}, Record{}, err
	}
	rosterRec, err = PlanRosterAdd(RosterAddIn{
		Dev:                  in.Dev,
		GroupID:              in.GroupID,
		Root:                 in.Root,
		Dir:                  in.Dir,
		Pins:                 in.Pins,
		Pause:                in.Pause,
		MemberAccount:        in.FirstMember,
		MemberBundle:         in.FirstMemberBundle,
		Compared:             in.Compared,
		ComparedSafetyNumber: in.ComparedSafetyNumber,
	})
	if err != nil {
		return Record{}, Record{}, err
	}
	// Verify the freshly signed roster #1 locally and pass it to PlanGrant.
	rc := VerifyRoster(in.Dev.Org, in.GroupID, in.Dir, in.Root, []Record{rosterRec})
	if _, ok := rc.Head(); !ok {
		return Record{}, Record{}, ErrChain
	}
	rosters := map[string]*AuthChain{in.GroupID: rc}
	for k, v := range in.Rosters {
		rosters[k] = v
	}
	grantRec, err = PlanGrant(GrantIn{
		Dev:                in.Dev,
		CalendarID:         in.CalendarID,
		Owner:              in.Owner,
		Grants:             in.Grants,
		Root:               in.Root,
		Rosters:            rosters,
		Pins:               in.Pins,
		Pause:              in.Pause,
		TargetKind:         "group",
		TargetID:           in.GroupID,
		Role:               in.Role,
		ConfirmedBootstrap: true,
	})
	if err != nil {
		return Record{}, Record{}, err
	}
	return rosterRec, grantRec, nil
}

// MoveCalendarGroupIn holds the verified inputs for moving a calendar from OldGroupID to
// NewGroupID. EE6 orders the move as grant-before-revoke so a current holder shares the key with
// no handover.
type MoveCalendarGroupIn struct {
	Dev                *VerifiedDevice
	CalendarID         string
	Owner              string
	Grants             *AuthChain
	Root               *OrgRoot
	Rosters            map[string]*AuthChain
	Dir                Directory
	Pins               *PinState
	Pause              OrgRootPauseState
	OldGroupID         string
	NewGroupID         string
	NewRole            string
	ConfirmedBootstrap bool
	RevokeCutoffs      []Cutoff
}

// PlanMoveCalendarGroup moves a calendar from OldGroupID to NewGroupID by signing grant(NewGroup)
// first and revoke(OldGroup) second (EE6), never emptying the grant set and requiring no handover.
func PlanMoveCalendarGroup(in MoveCalendarGroupIn) (grantNew Record, revokeOld Record, err error) {
	if in.OldGroupID == "" || in.NewGroupID == "" || in.OldGroupID == in.NewGroupID || in.Grants == nil || len(in.RevokeCutoffs) == 0 {
		return Record{}, Record{}, ErrLifecycle
	}
	grantNew, err = PlanGrant(GrantIn{
		Dev:                in.Dev,
		CalendarID:         in.CalendarID,
		Owner:              in.Owner,
		Grants:             in.Grants,
		Root:               in.Root,
		Rosters:            in.Rosters,
		Pins:               in.Pins,
		Pause:              in.Pause,
		TargetKind:         "group",
		TargetID:           in.NewGroupID,
		Role:               in.NewRole,
		ConfirmedBootstrap: in.ConfirmedBootstrap,
	})
	if err != nil {
		return Record{}, Record{}, err
	}
	// Verify grant chain including grantNew, then plan revokeOld on top of grantNew.
	recs := make([]Record, 0, len(in.Grants.Accepted)+1)
	for _, r := range in.Grants.Accepted {
		recs = append(recs, r)
	}
	recs = append(recs, grantNew)
	afterGrant := VerifyGrants(in.Dev.Org, Grants{
		Calendar: in.CalendarID, Owner: in.Owner, Dir: in.Dir, Root: in.Root, Rosters: in.Rosters,
	}, recs)
	if afterGrant.Refused[grantNew.Hash()] != nil {
		return Record{}, Record{}, afterGrant.Refused[grantNew.Hash()]
	}
	revokeOld, err = PlanGrantRevoke(GrantRevokeIn{
		Dev:        in.Dev,
		CalendarID: in.CalendarID,
		Owner:      in.Owner,
		Grants:     afterGrant,
		Root:       in.Root,
		Rosters:    in.Rosters,
		Pins:       in.Pins,
		Pause:      in.Pause,
		TargetKind: "group",
		TargetID:   in.OldGroupID,
		Cutoffs:    in.RevokeCutoffs,
	})
	if err != nil {
		return Record{}, Record{}, err
	}
	return grantNew, revokeOld, nil
}

// ---- Target resolution & reachability (EE7, EE19, Sharing step 3, round 15 Neon M3, round 16 Opus N4) ----

// ResolveAccountWrapTarget resolves targetID's current account key by the bundle-successor rule
// (EE19). Under admin-signed (when anchorBundleHash is non-nil from an admin-signed roster entry),
// it trusts the identity in that anchor bundle unless pins has a key-change block on targetID;
// otherwise it requires pins.Contact(targetID).SealTo().
func ResolveAccountWrapTarget(selfAccount, targetID string, anchorBundleHash *[32]byte, dir Directory, pins *PinState) (WrapTarget, bool) {
	a := dir[targetID]
	if a == nil || a.Bundles == nil {
		return WrapTarget{}, false
	}
	if targetID == selfAccount {
		b, ok := a.Bundles.Head()
		if !ok {
			return WrapTarget{}, false
		}
		return WrapTarget{
			Kind:       "account",
			ID:         targetID,
			KeyVersion: b.FieldInt("account key version"),
			PublicKey:  b.Field("account public key"),
			HeadHash:   b.Hash(),
		}, true
	}
	if pins != nil {
		ct := pins.Contact(targetID)
		if ct.Blocked || ct.Fork {
			return WrapTarget{}, false
		}
		if anchorBundleHash == nil {
			cand, ok := ct.SealTo()
			if !ok {
				return WrapTarget{}, false
			}
			b, err := a.Bundles.SealTarget(fmt.Sprint(cand.Version), cand.Key)
			if err != nil {
				return WrapTarget{}, false
			}
			return WrapTarget{
				Kind:       "account",
				ID:         targetID,
				KeyVersion: b.FieldInt("account key version"),
				PublicKey:  b.Field("account public key"),
				HeadHash:   b.Hash(),
			}, true
		}
		// Admin-signed roster anchor: refuse if pins already resolved a conflicting identity.
		if cand, ok := ct.SealTo(); ok {
			if ab, exists := a.Bundles.Accepted[*anchorBundleHash]; exists {
				if ab.FieldInt("identity key version") != cand.Version || !bytes.Equal(ab.Field("identity public key"), cand.Key) {
					return WrapTarget{}, false
				}
			}
		}
	}
	if anchorBundleHash == nil {
		return WrapTarget{}, false
	}
	ab, ok := a.Bundles.Accepted[*anchorBundleHash]
	if !ok {
		return WrapTarget{}, false
	}
	b, err := a.Bundles.SealTarget(fmt.Sprint(ab.FieldInt("identity key version")), ab.Field("identity public key"))
	if err != nil {
		return WrapTarget{}, false
	}
	return WrapTarget{
		Kind:       "account",
		ID:         targetID,
		KeyVersion: b.FieldInt("account key version"),
		PublicKey:  b.Field("account public key"),
		HeadHash:   b.Hash(),
	}, true
}

// HeldWrap is one stored wrap row (with its signed record and ciphertext) inspected for
// reachability or opened on the client.
type HeldWrap struct {
	Version    uint64
	Record     Record
	Ciphertext []byte
}

// PreviousKeyRow is one stored account_previous_keys row inspected for reachability (Sharing step 3).
type PreviousKeyRow struct {
	Record     Record
	Ciphertext []byte
}

// ReachableAccountVersions returns the set of account key versions reachable from acct's current
// bundle head through verified signed account_previous_keys rows (Sharing step 3, round 16 Opus N4).
// After an EE9(3) reset, pre-reset account key versions have no previous-key link to the new
// account key and are NOT reachable.
func ReachableAccountVersions(acct *Account, prevKeys []PreviousKeyRow) map[uint64]bool {
	out := map[uint64]bool{}
	if acct == nil || acct.Bundles == nil {
		return out
	}
	head, ok := acct.Bundles.Head()
	if !ok {
		return out
	}
	out[head.FieldInt("account key version")] = true
	// Collect verified edges newer -> older.
	edges := map[uint64][]uint64{}
	for _, pk := range prevKeys {
		if err := VerifyPreviousKey(pk.Record, pk.Ciphertext, acct, nil); err != nil {
			continue
		}
		older := pk.Record.FieldInt("older version")
		newer := pk.Record.FieldInt("newer version")
		if older > 0 && newer > older {
			edges[newer] = append(edges[newer], older)
		}
	}
	queue := []uint64{head.FieldInt("account key version")}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, older := range edges[cur] {
			if !out[older] {
				out[older] = true
				queue = append(queue, older)
			}
		}
	}
	return out
}

// AccountLacksVersions returns the sorted key versions in kc that targetAccount lacks (Sharing
// step 3, round 16 Opus N4): every version in kc.Versions for which targetAccount has no verified
// wrap to an account key version reachable from its current bundle.
func AccountLacksVersions(kc *KeyChain, targetAccount string, acct *Account, prevKeys []PreviousKeyRow, targetWraps []HeldWrap, dir Directory) []uint64 {
	if kc == nil || len(kc.Versions) == 0 {
		return nil
	}
	reach := ReachableAccountVersions(acct, prevKeys)
	has := map[uint64]bool{}
	for _, hw := range targetWraps {
		if hw.Record.Type != TypeWrap || string(hw.Record.Field("target kind")) != "account" || string(hw.Record.Field("target ID")) != targetAccount {
			continue
		}
		if _, err := VerifyWrap(hw.Record, hw.Ciphertext, kc, dir); err != nil {
			continue
		}
		tkv := hw.Record.FieldInt("target key version")
		if reach[tkv] {
			has[hw.Record.FieldInt("version")] = true
		}
	}
	var lacks []uint64
	for v := range kc.Versions {
		if !has[v] {
			lacks = append(lacks, v)
		}
	}
	slices.Sort(lacks)
	return lacks
}

// UnwrappedVersions returns the sorted versions no accepted record wraps to account's current
// account key, from the signed chain alone: what a sharer that never sees the account's own wrap
// rows still has to give it.
func (kc *KeyChain) UnwrappedVersions(account string, bundles *BundleChain) []uint64 {
	head, ok := bundles.Head()
	if !ok {
		return nil
	}
	has := map[uint64]bool{}
	for _, r := range kc.Accepted {
		// A record's holder entry names the bundle its own wraps were made for.
		current := slices.ContainsFunc(holderEntries(r), func(h holderEntry) bool {
			if h.kind != "account" || h.id != account || h.pending || len(h.head) != 32 {
				return false
			}
			b, ok := bundles.Accepted[[32]byte(h.head)]
			return ok && b.FieldInt("account key version") == head.FieldInt("account key version") &&
				bytes.Equal(b.Field("account public key"), head.Field("account public key"))
		})
		if !current {
			continue
		}
		wraps, _ := decList(r.Field("wrap list"))
		for _, w := range wraps {
			t, err := unbind(w, 4)
			if err != nil || len(t[3]) != 32 {
				continue
			}
			for _, b := range kc.Wraps[[32]byte(t[3])] {
				if b.TargetKind == "account" && b.TargetID == account {
					has[b.Version] = true
				}
			}
		}
	}
	var lacks []uint64
	for v := range kc.Versions {
		if !has[v] {
			lacks = append(lacks, v)
		}
	}
	slices.Sort(lacks)
	return lacks
}

// GroupLacksVersions returns the sorted calendar key versions in calChain that groupID lacks
// (Sharing step 3, round 16 Opus N4): a group lacks a calendar key version unless it holds a
// verified calendar-group wrap to a group key version for which at least one current member
// holds a reachable wrap.
func GroupLacksVersions(calChain *KeyChain, groupID string, groupChain *KeyChain, currentMembers []string, dir Directory, memberPrevKeys map[string][]PreviousKeyRow, memberGroupWraps map[string][]HeldWrap, calGroupWraps []HeldWrap) []uint64 {
	if calChain == nil || len(calChain.Versions) == 0 {
		return nil
	}
	// Which group key versions are reachable by at least one current member?
	reachableGroupVers := map[uint64]bool{}
	if groupChain != nil {
		for _, m := range currentMembers {
			reachAcct := ReachableAccountVersions(dir[m], memberPrevKeys[m])
			for _, gw := range memberGroupWraps[m] {
				if gw.Record.Type != TypeWrap || string(gw.Record.Field("target kind")) != "account" || string(gw.Record.Field("target ID")) != m {
					continue
				}
				if _, err := VerifyWrap(gw.Record, gw.Ciphertext, groupChain, dir); err != nil {
					continue
				}
				if reachAcct[gw.Record.FieldInt("target key version")] {
					reachableGroupVers[gw.Record.FieldInt("version")] = true
				}
			}
		}
	}
	has := map[uint64]bool{}
	for _, cw := range calGroupWraps {
		if cw.Record.Type != TypeWrap || string(cw.Record.Field("target kind")) != "group" || string(cw.Record.Field("target ID")) != groupID {
			continue
		}
		if _, err := VerifyWrap(cw.Record, cw.Ciphertext, calChain, dir); err != nil {
			continue
		}
		if reachableGroupVers[cw.Record.FieldInt("target key version")] {
			has[cw.Record.FieldInt("version")] = true
		}
	}
	var lacks []uint64
	for v := range calChain.Versions {
		if !has[v] {
			lacks = append(lacks, v)
		}
	}
	slices.Sort(lacks)
	return lacks
}

// ---- Key-version chain builders & planners (EE6, EE9, EE17) ----

// CanWriteCalendar enforces the client write gate (EE9(2), EE17): halts writes on a forked
// chain (ErrChainForked) and refuses writes under any key version ChainDueV2 finds due
// (ErrRotationRequired), independent of the server's rotate_required flag.
func CanWriteCalendar(in ChainDueIn) (uint64, error) {
	if in.Chain == nil || len(in.Chain.Heads) == 0 {
		return 0, ErrChain
	}
	if len(in.Chain.Heads) > 1 {
		return 0, ErrChainForked
	}
	if ChainDueV2(in) {
		return 0, ErrRotationRequired
	}
	return in.Chain.Accepted[in.Chain.Heads[0]].FieldInt("version"), nil
}

func makeSeedWrap(dev *VerifiedDevice, scope, scopeID string, version uint64, target WrapTarget, seed []byte) (SignedWrap, error) {
	ct, err := SealSeedV2(dev.Org, scope, scopeID, version, target.Kind, target.ID, target.KeyVersion, target.PublicKey, seed)
	if err != nil {
		return SignedWrap{}, err
	}
	wRec, err := NewRecord(TypeWrap, dev.Org, s2b(scope), s2b(scopeID), encInt(version),
		s2b(target.Kind), s2b(target.ID), encInt(target.KeyVersion), target.HeadHash[:], sum(ct))
	if err != nil {
		return SignedWrap{}, err
	}
	if err := wRec.Sign(dev.devRef(), dev.DeviceSign); err != nil {
		return SignedWrap{}, err
	}
	return SignedWrap{
		TargetKind: target.Kind, TargetID: target.ID, Version: version,
		Record: wRec, Ciphertext: ct,
	}, nil
}

func encodeHolderList(entries []holderEntry) ([]byte, error) {
	items := make([][]byte, 0, len(entries))
	for _, e := range entries {
		flag := "no"
		hh := e.head
		if e.pending {
			flag = "yes"
			hh = nil
		}
		items = append(items, bindB(s2b(e.kind), s2b(e.id), hh, s2b(flag)))
	}
	return encList(items)
}

func encodeWrapList(wraps []SignedWrap) ([]byte, error) {
	items := make([][]byte, 0, len(wraps))
	for _, w := range wraps {
		items = append(items, bindB(encInt(w.Version), s2b(w.TargetKind), s2b(w.TargetID), sum(w.Ciphertext)))
	}
	return encList(items)
}

func resolveRosterTargets(selfAccount string, roster *AuthChain, root *OrgRoot, dir Directory, pins *PinState) (wrapTo []WrapTarget, pending []PendingTarget, err error) {
	if roster == nil {
		return nil, nil, ErrChain
	}
	if len(roster.Heads) > 1 {
		return nil, nil, ErrChainForked
	}
	st, ok := roster.State()
	if !ok || len(st) == 0 {
		return nil, nil, ErrChain
	}
	adminSigned := root != nil && root.Policy() == "admin-signed"
	members := make([]string, 0, len(st))
	for m := range st {
		members = append(members, m)
	}
	slices.Sort(members)
	for _, m := range members {
		var anchor *[32]byte
		if adminSigned {
			f := fields(st[m], 2)
			if len(f[0]) == 32 {
				h := [32]byte([]byte(f[0]))
				anchor = &h
			}
		}
		if wt, ok := ResolveAccountWrapTarget(selfAccount, m, anchor, dir, pins); ok {
			wrapTo = append(wrapTo, wt)
		} else {
			pending = append(pending, PendingTarget{Kind: "account", ID: m})
		}
	}
	return wrapTo, pending, nil
}

func resolveCalendarTargets(selfAccount, owner string, grants *AuthChain, rosters map[string]*AuthChain, groupChains map[string]*KeyChain, dir Directory, pins *PinState) (wrapTo []WrapTarget, pending []PendingTarget, err error) {
	acctSet := map[string]bool{}
	groupGrants := map[string][32]byte{}
	if owner != "" {
		acctSet[owner] = true
	}
	if grants != nil && len(grants.Accepted) > 0 {
		if len(grants.Heads) > 1 {
			return nil, nil, ErrChainForked
		}
		st, ok := grants.State()
		if !ok {
			return nil, nil, ErrChain
		}
		for k, v := range st {
			kind, id := splitGrantKey(k)
			if kind == "account" {
				acctSet[id] = true
			} else if kind == "group" {
				_, rh := splitGrantVal(v)
				if len(rh) == 32 {
					groupGrants[id] = [32]byte([]byte(rh))
				}
			}
		}
	}
	accts := make([]string, 0, len(acctSet))
	for id := range acctSet {
		accts = append(accts, id)
	}
	slices.Sort(accts)
	for _, id := range accts {
		if wt, ok := ResolveAccountWrapTarget(selfAccount, id, nil, dir, pins); ok {
			wrapTo = append(wrapTo, wt)
		} else {
			pending = append(pending, PendingTarget{Kind: "account", ID: id})
		}
	}
	gids := make([]string, 0, len(groupGrants))
	for gid := range groupGrants {
		gids = append(gids, gid)
	}
	slices.Sort(gids)
	for _, gid := range gids {
		rh := groupGrants[gid]
		rc := rosters[gid]
		g := groupChains[gid]
		if GroupGrantPendingForCalendar(owner, rh, rc) || g == nil || len(g.Heads) != 1 ||
			ChainDueV2(ChainDueIn{Chain: g, Dir: dir, Pins: pins, SelfAccount: selfAccount}) {
			pending = append(pending, PendingTarget{Kind: "group", ID: gid})
			continue
		}
		gh := g.Heads[0]
		gRec := g.Accepted[gh]
		wrapTo = append(wrapTo, WrapTarget{
			Kind:       "group",
			ID:         gid,
			KeyVersion: gRec.FieldInt("version"),
			PublicKey:  gRec.Field("public key"),
			HeadHash:   gh,
		})
	}
	return wrapTo, pending, nil
}

// ---- Group key-version chain planners ----

// PlanGroupCreate generates group key v1 and builds record #1 (create) wrapping to every
// resolvable member in roster (listing blocked/unenrolled members pending, EE6, EE17).
func PlanGroupCreate(dev *VerifiedDevice, groupID string, roster *AuthChain, root *OrgRoot, dir Directory, pins *PinState) (*ChainPlan, error) {
	if !dev.canSignSharedRecords() || groupID == "" || roster == nil {
		return nil, ErrLifecycle
	}
	if len(roster.Heads) > 1 {
		return nil, ErrChainForked
	}
	rHead, ok := roster.Head()
	if !ok {
		return nil, ErrChain
	}
	st, ok := roster.State()
	if !ok || st[dev.Account] == "" {
		return nil, ErrSigner
	}
	wrapTo, pending, err := resolveRosterTargets(dev.Account, roster, root, dir, pins)
	if err != nil {
		return nil, err
	}
	kp, err := NewKeyPair()
	if err != nil {
		return nil, err
	}
	return buildGroupChainVersion(dev, groupID, 1, 1, nil, "create", kp, rHead, wrapTo, pending)
}

// GroupShareIn holds the verified inputs for sharing held group key versions to covered members
// that lack them (Sharing step 3, round 15 Neon M3 split custody).
type GroupShareIn struct {
	Dev            *VerifiedDevice
	GroupID        string
	Chain          *KeyChain
	Roster         *AuthChain
	Root           *OrgRoot
	Dir            Directory
	Pins           *PinState
	HeldKeys       map[uint64]*KeyPair // group key versions this wrapper holds
	TargetVersions map[string][]uint64 // target account -> versions target lacks
}

// PlanGroupShare wraps every group key version in HeldKeys that each covered target lacks,
// refusing if the group chain is forked or due for rotation (EE6, EE9(2), Sharing step 3).
func PlanGroupShare(in GroupShareIn) (*ChainPlan, error) {
	if !in.Dev.canSignSharedRecords() || in.GroupID == "" || in.Chain == nil || in.Roster == nil {
		return nil, ErrLifecycle
	}
	if len(in.Chain.Heads) > 1 || len(in.Roster.Heads) > 1 {
		return nil, ErrChainForked
	}
	if len(in.Chain.Heads) != 1 {
		return nil, ErrChain
	}
	if ChainDueV2(ChainDueIn{Chain: in.Chain, Dir: in.Dir, Pins: in.Pins, SelfAccount: in.Dev.Account}) {
		return nil, ErrRotationRequired
	}
	rHead, ok := in.Roster.Head()
	if !ok {
		return nil, ErrChain
	}
	rst, ok := in.Roster.State()
	if !ok || rst[in.Dev.Account] == "" {
		return nil, ErrSigner
	}
	wrapTo, pending, err := resolveRosterTargets(in.Dev.Account, in.Roster, in.Root, in.Dir, in.Pins)
	if err != nil {
		return nil, err
	}
	targetMap := map[string]WrapTarget{}
	for _, wt := range wrapTo {
		targetMap[wt.ID] = wt
	}
	headHash := in.Chain.Heads[0]
	headRec := in.Chain.Accepted[headHash]
	headVer := headRec.FieldInt("version")
	headPub := headRec.Field("public key")

	holderMap := map[string]holderEntry{}
	for _, he := range holderEntries(headRec) {
		holderMap[he.kind+":"+he.id] = he
	}
	var wraps []SignedWrap
	targets := make([]string, 0, len(in.TargetVersions))
	for id := range in.TargetVersions {
		targets = append(targets, id)
	}
	slices.Sort(targets)
	for _, tid := range targets {
		if rst[tid] == "" {
			continue // never wrap to a non-member or removed member (EE21)
		}
		wt, ok := targetMap[tid]
		if !ok {
			continue // blocked or unenrolled target waits (EE9(2))
		}
		vers := slices.Clone(in.TargetVersions[tid])
		slices.Sort(vers)
		vers = slices.Compact(vers)
		for _, v := range vers {
			kp := in.HeldKeys[v]
			if kp == nil || in.Chain.Versions[v] == nil {
				continue // split custody: wrap only versions this client actually holds
			}
			sw, err := makeSeedWrap(in.Dev, "group", in.GroupID, v, wt, kp.Seed())
			if err != nil {
				return nil, err
			}
			wraps = append(wraps, sw)
			if v == headVer {
				holderMap["account:"+tid] = holderEntry{kind: "account", id: tid, head: wt.HeadHash[:], pending: false}
			}
		}
	}
	if len(wraps) == 0 {
		return nil, nil
	}
	holders := make([]holderEntry, 0, len(holderMap))
	for _, he := range holderMap {
		holders = append(holders, he)
	}
	ph, err := EncodeHashes(headHash)
	if err != nil {
		return nil, err
	}
	hl, err := encodeHolderList(holders)
	if err != nil {
		return nil, err
	}
	wl, err := encodeWrapList(wraps)
	if err != nil {
		return nil, err
	}
	cRec, err := NewRecord(TypeChain, in.Dev.Org, s2b("group"), s2b(in.GroupID),
		encInt(nextChainSeq(in.Chain.Heads, in.Chain.Accepted)), encInt(headVer), ph,
		s2b("share"), headPub, hl, wl, nil, rHead[:])
	if err != nil {
		return nil, err
	}
	if err := cRec.Sign(in.Dev.devRef(), in.Dev.DeviceSign); err != nil {
		return nil, err
	}
	return &ChainPlan{Record: cRec, Wraps: wraps, Pending: pending}, nil
}

// PlanGroupRotate rotates a single-headed group key-version chain to maxVer+1 (EE6, EE9, EE17).
// Blocked/unenrolled members are listed pending so rotation never stalls.
func PlanGroupRotate(dev *VerifiedDevice, groupID string, chain *KeyChain, roster *AuthChain, root *OrgRoot, dir Directory, pins *PinState) (*ChainPlan, error) {
	return planGroupNewVersion(dev, groupID, chain, roster, root, dir, pins, "rotate")
}

// PlanGroupResolve resolves a forked group key-version chain naming every fork head as parents
// and creating version maxVer+1 (EE17).
func PlanGroupResolve(dev *VerifiedDevice, groupID string, chain *KeyChain, roster *AuthChain, root *OrgRoot, dir Directory, pins *PinState) (*ChainPlan, error) {
	return planGroupNewVersion(dev, groupID, chain, roster, root, dir, pins, "resolve")
}

func planGroupNewVersion(dev *VerifiedDevice, groupID string, chain *KeyChain, roster *AuthChain, root *OrgRoot, dir Directory, pins *PinState, reason string) (*ChainPlan, error) {
	if !dev.canSignSharedRecords() || (dev.ClientKind == ClientWebKeyring && reason != "rotate") || groupID == "" || chain == nil || roster == nil {
		return nil, ErrLifecycle
	}
	if len(roster.Heads) > 1 {
		return nil, ErrChainForked
	}
	if reason == "rotate" && len(chain.Heads) != 1 {
		if len(chain.Heads) > 1 {
			return nil, ErrChainForked
		}
		return nil, ErrChain
	}
	if reason == "resolve" && len(chain.Heads) < 2 {
		return nil, ErrChain
	}
	rHead, ok := roster.Head()
	if !ok {
		return nil, ErrChain
	}
	st, ok := roster.State()
	if !ok || st[dev.Account] == "" {
		return nil, ErrSigner
	}
	wrapTo, pending, err := resolveRosterTargets(dev.Account, roster, root, dir, pins)
	if err != nil {
		return nil, err
	}
	var maxVer uint64
	for _, h := range chain.Heads {
		maxVer = max(maxVer, chain.Accepted[h].FieldInt("version"))
	}
	kp, err := NewKeyPair()
	if err != nil {
		return nil, err
	}
	return buildGroupChainVersion(dev, groupID, nextChainSeq(chain.Heads, chain.Accepted), maxVer+1, chain.Heads, reason, kp, rHead, wrapTo, pending)
}

func buildGroupChainVersion(dev *VerifiedDevice, groupID string, seq, version uint64, prev [][32]byte, reason string, kp *KeyPair, rHead [32]byte, wrapTo []WrapTarget, pending []PendingTarget) (*ChainPlan, error) {
	var wraps []SignedWrap
	var holders []holderEntry
	for _, wt := range wrapTo {
		sw, err := makeSeedWrap(dev, "group", groupID, version, wt, kp.Seed())
		if err != nil {
			return nil, err
		}
		wraps = append(wraps, sw)
		holders = append(holders, holderEntry{kind: wt.Kind, id: wt.ID, head: wt.HeadHash[:], pending: false})
	}
	for _, p := range pending {
		holders = append(holders, holderEntry{kind: p.Kind, id: p.ID, pending: true})
	}
	ph, err := EncodeHashes(prev...)
	if err != nil {
		return nil, err
	}
	hl, err := encodeHolderList(holders)
	if err != nil {
		return nil, err
	}
	wl, err := encodeWrapList(wraps)
	if err != nil {
		return nil, err
	}
	cRec, err := NewRecord(TypeChain, dev.Org, s2b("group"), s2b(groupID),
		encInt(seq), encInt(version), ph, s2b(reason), kp.PublicKey(), hl, wl, nil, rHead[:])
	if err != nil {
		return nil, err
	}
	if err := cRec.Sign(dev.devRef(), dev.DeviceSign); err != nil {
		return nil, err
	}
	return &ChainPlan{Record: cRec, GroupKey: kp, Wraps: wraps, Pending: pending}, nil
}

// ---- Calendar key-version chain planners ----

func calendarCanExtend(devAccount, owner string, grants *AuthChain, rosters map[string]*AuthChain, minRole int) bool {
	if owner != "" && devAccount == owner {
		return true
	}
	if grants == nil {
		return false
	}
	st, ok := grants.State()
	if !ok {
		return false
	}
	for k, v := range st {
		role, rh := splitGrantVal(v)
		if roleRank[role] < minRole {
			continue
		}
		kind, id := splitGrantKey(k)
		if kind == "account" && id == devAccount {
			return true
		}
		if kind == "group" && len(rh) == 32 {
			rc := rosters[id]
			if rc != nil && !GroupGrantPendingForCalendar(owner, [32]byte([]byte(rh)), rc) {
				if rst, ok := rc.State(); ok && rst[devAccount] != "" {
					return true
				}
			}
		}
	}
	return false
}

// CalendarChainIn holds the verified inputs for creating, rotating or resolving a calendar's
// key-version chain.
type CalendarChainIn struct {
	Dev         *VerifiedDevice
	CalendarID  string
	Owner       string
	Chain       *KeyChain // nil for PlanCalendarCreate
	Grants      *AuthChain
	Rosters     map[string]*AuthChain
	GroupChains map[string]*KeyChain
	Dir         Directory
	Pins        *PinState
}

// PlanCalendarCreate creates calendar key v1 and builds record #1 (create) (EE17).
func PlanCalendarCreate(in CalendarChainIn) (*ChainPlan, error) {
	if !in.Dev.canSignSharedRecords() || in.CalendarID == "" {
		return nil, ErrLifecycle
	}
	if !calendarCanExtend(in.Dev.Account, in.Owner, in.Grants, in.Rosters, roleRank["reader"]) {
		return nil, ErrSigner
	}
	var grantHead []byte
	if in.Grants != nil && len(in.Grants.Accepted) > 0 {
		if len(in.Grants.Heads) > 1 {
			return nil, ErrChainForked
		}
		gh, ok := in.Grants.Head()
		if !ok {
			return nil, ErrChain
		}
		grantHead = gh[:]
	}
	wrapTo, pending, err := resolveCalendarTargets(in.Dev.Account, in.Owner, in.Grants, in.Rosters, in.GroupChains, in.Dir, in.Pins)
	if err != nil {
		return nil, err
	}
	ck, err := NewCalendarKey(in.CalendarID, 1)
	if err != nil {
		return nil, err
	}
	return buildCalendarChainVersion(in.Dev, in.CalendarID, 1, 1, nil, "create", ck, grantHead, wrapTo, pending)
}

// CalendarShareIn holds the verified inputs for sharing held calendar key versions to covered
// account and group targets that lack them (Sharing step 3, EE6, EE9(2), EE17).
type CalendarShareIn struct {
	Dev            *VerifiedDevice
	CalendarID     string
	Owner          string
	Chain          *KeyChain
	Grants         *AuthChain
	Rosters        map[string]*AuthChain
	GroupChains    map[string]*KeyChain
	Dir            Directory
	Pins           *PinState
	HeldKeys       map[uint64]*CalendarKey // versions this wrapper holds (split custody)
	AccountTargets map[string][]uint64     // account ID -> versions lacked
	GroupTargets   map[string][]uint64     // group ID -> versions lacked
}

// PlanCalendarShare wraps every held calendar key version that covered targets lack (Sharing
// step 3). Refuses readers (ErrSigner), forked chains (ErrChainForked), and due chains
// (ErrRotationRequired); skips blocked accounts, due groups, and pending/unbootstrapped/reopened
// groups (round 16 Neon F2, round 17 Opus M-3).
func PlanCalendarShare(in CalendarShareIn) (*ChainPlan, error) {
	if !in.Dev.canSignSharedRecords() || in.CalendarID == "" || in.Chain == nil {
		return nil, ErrLifecycle
	}
	if len(in.Chain.Heads) > 1 || (in.Grants != nil && len(in.Grants.Heads) > 1) {
		return nil, ErrChainForked
	}
	if len(in.Chain.Heads) != 1 {
		return nil, ErrChain
	}
	// EE17: only manager, editor or personal owner may extend a calendar chain; readers NEVER do.
	if !calendarCanExtend(in.Dev.Account, in.Owner, in.Grants, in.Rosters, roleRank["editor"]) {
		return nil, ErrSigner
	}
	if ChainDueV2(ChainDueIn{
		Chain: in.Chain, Dir: in.Dir, Pins: in.Pins, GroupChains: in.GroupChains,
		SelfAccount: in.Dev.Account, Owner: in.Owner, Authority: in.Grants, Rosters: in.Rosters,
	}) {
		return nil, ErrRotationRequired
	}
	var grantHead []byte
	if in.Grants != nil && len(in.Grants.Accepted) > 0 {
		gh, ok := in.Grants.Head()
		if !ok {
			return nil, ErrChain
		}
		grantHead = gh[:]
	}
	wrapTo, pending, err := resolveCalendarTargets(in.Dev.Account, in.Owner, in.Grants, in.Rosters, in.GroupChains, in.Dir, in.Pins)
	if err != nil {
		return nil, err
	}
	targetMap := map[string]WrapTarget{}
	for _, wt := range wrapTo {
		targetMap[wt.Kind+":"+wt.ID] = wt
	}
	headHash := in.Chain.Heads[0]
	headRec := in.Chain.Accepted[headHash]
	headVer := headRec.FieldInt("version")
	headPub := headRec.Field("public key")

	holderMap := map[string]holderEntry{}
	for _, he := range holderEntries(headRec) {
		holderMap[he.kind+":"+he.id] = he
	}
	var wraps []SignedWrap
	addWraps := func(kind string, m map[string][]uint64) error {
		ids := make([]string, 0, len(m))
		for id := range m {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			wt, ok := targetMap[kind+":"+id]
			if !ok {
				continue // not covered by verified grants, blocked, due group, or pending group
			}
			vers := slices.Clone(m[id])
			slices.Sort(vers)
			vers = slices.Compact(vers)
			for _, v := range vers {
				ck := in.HeldKeys[v]
				if ck == nil || in.Chain.Versions[v] == nil {
					continue // split custody: wrap only held versions
				}
				sw, err := makeSeedWrap(in.Dev, "calendar", in.CalendarID, v, wt, ck.seed[:])
				if err != nil {
					return err
				}
				wraps = append(wraps, sw)
				if v == headVer {
					holderMap[kind+":"+id] = holderEntry{kind: kind, id: id, head: wt.HeadHash[:], pending: false}
				}
			}
		}
		return nil
	}
	if err := addWraps("account", in.AccountTargets); err != nil {
		return nil, err
	}
	if err := addWraps("group", in.GroupTargets); err != nil {
		return nil, err
	}
	if len(wraps) == 0 {
		return nil, nil
	}
	holders := make([]holderEntry, 0, len(holderMap))
	for _, he := range holderMap {
		holders = append(holders, he)
	}
	ph, err := EncodeHashes(headHash)
	if err != nil {
		return nil, err
	}
	hl, err := encodeHolderList(holders)
	if err != nil {
		return nil, err
	}
	wl, err := encodeWrapList(wraps)
	if err != nil {
		return nil, err
	}
	cRec, err := NewRecord(TypeChain, in.Dev.Org, s2b("calendar"), s2b(in.CalendarID),
		encInt(nextChainSeq(in.Chain.Heads, in.Chain.Accepted)), encInt(headVer), ph,
		s2b("share"), headPub, hl, wl, grantHead, nil)
	if err != nil {
		return nil, err
	}
	if err := cRec.Sign(in.Dev.devRef(), in.Dev.DeviceSign); err != nil {
		return nil, err
	}
	return &ChainPlan{Record: cRec, Wraps: wraps, Pending: pending}, nil
}

// PlanCalendarRotate rotates a single-headed calendar key-version chain to maxVer+1 (EE9, EE17).
// Refuses readers and forked chains; lists blocked accounts and due/pending groups as pending.
func PlanCalendarRotate(in CalendarChainIn) (*ChainPlan, error) {
	return planCalendarNewVersion(in, "rotate")
}

// PlanCalendarResolve resolves a forked calendar key-version chain naming every fork head as
// parents and creating version maxVer+1 (EE17).
func PlanCalendarResolve(in CalendarChainIn) (*ChainPlan, error) {
	return planCalendarNewVersion(in, "resolve")
}

func planCalendarNewVersion(in CalendarChainIn, reason string) (*ChainPlan, error) {
	if !in.Dev.canSignSharedRecords() || (in.Dev.ClientKind == ClientWebKeyring && reason != "rotate") || in.CalendarID == "" || in.Chain == nil {
		return nil, ErrLifecycle
	}
	if in.Grants != nil && len(in.Grants.Heads) > 1 {
		return nil, ErrChainForked
	}
	if reason == "rotate" && len(in.Chain.Heads) != 1 {
		if len(in.Chain.Heads) > 1 {
			return nil, ErrChainForked
		}
		return nil, ErrChain
	}
	if reason == "resolve" && len(in.Chain.Heads) < 2 {
		return nil, ErrChain
	}
	if !calendarCanExtend(in.Dev.Account, in.Owner, in.Grants, in.Rosters, roleRank["editor"]) {
		return nil, ErrSigner
	}
	var grantHead []byte
	if in.Grants != nil && len(in.Grants.Accepted) > 0 {
		gh, ok := in.Grants.Head()
		if !ok {
			return nil, ErrChain
		}
		grantHead = gh[:]
	}
	wrapTo, pending, err := resolveCalendarTargets(in.Dev.Account, in.Owner, in.Grants, in.Rosters, in.GroupChains, in.Dir, in.Pins)
	if err != nil {
		return nil, err
	}
	var maxVer uint64
	for _, h := range in.Chain.Heads {
		maxVer = max(maxVer, in.Chain.Accepted[h].FieldInt("version"))
	}
	if maxVer >= math.MaxUint32 {
		return nil, ErrChain
	}
	ck, err := NewCalendarKey(in.CalendarID, uint32(maxVer+1))
	if err != nil {
		return nil, err
	}
	return buildCalendarChainVersion(in.Dev, in.CalendarID, nextChainSeq(in.Chain.Heads, in.Chain.Accepted), maxVer+1, in.Chain.Heads, reason, ck, grantHead, wrapTo, pending)
}

func buildCalendarChainVersion(dev *VerifiedDevice, calID string, seq, version uint64, prev [][32]byte, reason string, ck *CalendarKey, grantHead []byte, wrapTo []WrapTarget, pending []PendingTarget) (*ChainPlan, error) {
	var wraps []SignedWrap
	var holders []holderEntry
	for _, wt := range wrapTo {
		sw, err := makeSeedWrap(dev, "calendar", calID, version, wt, ck.seed[:])
		if err != nil {
			return nil, err
		}
		wraps = append(wraps, sw)
		holders = append(holders, holderEntry{kind: wt.Kind, id: wt.ID, head: wt.HeadHash[:], pending: false})
	}
	for _, p := range pending {
		holders = append(holders, holderEntry{kind: p.Kind, id: p.ID, pending: true})
	}
	ph, err := EncodeHashes(prev...)
	if err != nil {
		return nil, err
	}
	hl, err := encodeHolderList(holders)
	if err != nil {
		return nil, err
	}
	wl, err := encodeWrapList(wraps)
	if err != nil {
		return nil, err
	}
	cRec, err := NewRecord(TypeChain, dev.Org, s2b("calendar"), s2b(calID),
		encInt(seq), encInt(version), ph, s2b(reason), ck.PublicKey(), hl, wl, grantHead, nil)
	if err != nil {
		return nil, err
	}
	if err := cRec.Sign(dev.devRef(), dev.DeviceSign); err != nil {
		return nil, err
	}
	return &ChainPlan{Record: cRec, CalendarKey: ck, Wraps: wraps, Pending: pending}, nil
}

// CalendarHandoverIn holds the verified inputs for planning an EE6 former-group handover record.
type CalendarHandoverIn struct {
	Dev         *VerifiedDevice
	CalendarID  string
	Owner       string // must be empty (personal calendars never hand over)
	Chain       *KeyChain
	Grants      *AuthChain
	Rosters     map[string]*AuthChain
	GroupChains map[string]*KeyChain
	Dir         Directory
	Pins        *PinState
	HeldKeys    map[uint64]*CalendarKey
}

// PlanCalendarHandover builds and signs an EE6 handover record: allowed ONLY on a non-personal
// calendar when the latest signed grants revoked the former group and granted to someone new,
// the chain head has no current holder, and Dev belongs to the former group with manager/editor
// role. Wraps every held version to exactly the targets of the latest signed grants and creates
// no new version (EE6, EE9(2)).
func PlanCalendarHandover(in CalendarHandoverIn) (*ChainPlan, error) {
	if !in.Dev.valid() || in.CalendarID == "" || in.Chain == nil || in.Grants == nil {
		return nil, ErrLifecycle
	}
	if in.Owner != "" {
		return nil, ErrHandoverNotAllowed
	}
	if len(in.Chain.Heads) > 1 || len(in.Grants.Heads) > 1 {
		return nil, ErrChainForked
	}
	if len(in.Chain.Heads) != 1 || len(in.Grants.Heads) != 1 {
		return nil, ErrHandoverNotAllowed
	}
	gHead := in.Grants.Heads[0]
	gst := in.Grants.states[gHead]
	if len(gst.m) == 0 || gst.handover == "" {
		return nil, ErrHandoverNotAllowed
	}
	headHash := in.Chain.Heads[0]
	headRec := in.Chain.Accepted[headHash]
	for h := range in.Chain.current {
		if gst.m[grantKey(h.kind, h.id)] != "" {
			return nil, ErrHandoverNotAllowed // chain head already has a current holder
		}
	}
	former := fields(gst.handover, 3)
	if roleRank[former[1]] < roleRank["editor"] || len(former[2]) != 32 {
		return nil, ErrHandoverNotAllowed
	}
	rc := in.Rosters[former[0]]
	rh := [32]byte([]byte(former[2]))
	if rc == nil || !rc.heldOnBranch(rh, memberRoute(former[0], in.Dev.Account, rc.states[rh].m[in.Dev.Account])) {
		// Check whether Dev was a member at any state on rh's line (whose route is still in Ever).
		okMem := false
		if rc != nil {
			for route := range rc.Ever {
				if f := fields(route, 4); f[0] == "member" && f[1] == former[0] && f[2] == in.Dev.Account && rc.heldOnBranch(rh, route) {
					okMem = true
					break
				}
			}
		}
		if !okMem {
			return nil, ErrHandoverNotAllowed
		}
	}
	wrapTo, pending, err := resolveCalendarTargets(in.Dev.Account, "", in.Grants, in.Rosters, in.GroupChains, in.Dir, in.Pins)
	if err != nil {
		return nil, err
	}
	headVer := headRec.FieldInt("version")
	headPub := headRec.Field("public key")

	vers := make([]uint64, 0, len(in.HeldKeys))
	for v := range in.HeldKeys {
		if in.Chain.Versions[v] != nil {
			vers = append(vers, v)
		}
	}
	slices.Sort(vers)
	var wraps []SignedWrap
	var holders []holderEntry
	for _, wt := range wrapTo {
		hasHead := false
		for _, v := range vers {
			ck := in.HeldKeys[v]
			sw, err := makeSeedWrap(in.Dev, "calendar", in.CalendarID, v, wt, ck.seed[:])
			if err != nil {
				return nil, err
			}
			wraps = append(wraps, sw)
			if v == headVer {
				hasHead = true
			}
		}
		if hasHead {
			holders = append(holders, holderEntry{kind: wt.Kind, id: wt.ID, head: wt.HeadHash[:], pending: false})
		} else {
			holders = append(holders, holderEntry{kind: wt.Kind, id: wt.ID, pending: true})
		}
	}
	for _, p := range pending {
		holders = append(holders, holderEntry{kind: p.Kind, id: p.ID, pending: true})
	}
	if len(wraps) == 0 {
		return nil, ErrHandoverNotAllowed
	}
	ph, err := EncodeHashes(headHash)
	if err != nil {
		return nil, err
	}
	hl, err := encodeHolderList(holders)
	if err != nil {
		return nil, err
	}
	wl, err := encodeWrapList(wraps)
	if err != nil {
		return nil, err
	}
	cRec, err := NewRecord(TypeChain, in.Dev.Org, s2b("calendar"), s2b(in.CalendarID),
		encInt(nextChainSeq(in.Chain.Heads, in.Chain.Accepted)), encInt(headVer), ph,
		s2b("handover"), headPub, hl, wl, gHead[:], nil)
	if err != nil {
		return nil, err
	}
	if err := cRec.Sign(in.Dev.devRef(), in.Dev.DeviceSign); err != nil {
		return nil, err
	}
	return &ChainPlan{Record: cRec, Wraps: wraps, Pending: pending}, nil
}

// ---- Client-side wrap unwrappers (client-only; server binaries link none of these) ----

// OpenGroupKeyV2 verifies a group key wrap against the verified group key-version chain, opens
// it with the matching account key version, and verifies the opened public key matches the chain.
func OpenGroupKeyV2(org, groupID string, kc *KeyChain, dir Directory, acctKeys map[uint64]*KeyPair, w Record, ct []byte) (*KeyPair, bool, error) {
	if kc == nil || kc.Scope != "group" || kc.ID != groupID {
		return nil, false, ErrOpen
	}
	untrusted, err := VerifyWrap(w, ct, kc, dir)
	if err != nil {
		return nil, false, err
	}
	if string(w.Field("target kind")) != "account" {
		return nil, false, ErrWrap
	}
	ver := w.FieldInt("version")
	tkv := w.FieldInt("target key version")
	ak := acctKeys[tkv]
	if ak == nil {
		return nil, false, ErrOpen
	}
	seed, err := OpenSeedV2(org, "group", groupID, ver, "account", string(w.Field("target ID")), tkv, ak, ct)
	if err != nil {
		return nil, false, ErrOpen
	}
	kp, err := KeyPairFromSeed(seed)
	if err != nil || !bytes.Equal(kp.PublicKey(), kc.Versions[ver]) {
		return nil, false, ErrOpen
	}
	return kp, untrusted, nil
}

// OpenCalendarKeyDirectV2 verifies a direct calendar key wrap against the verified calendar
// key-version chain, opens it with the matching account key version, and verifies the opened
// calendar public key matches the chain (catching any replaced calendar_keys.public_key).
func OpenCalendarKeyDirectV2(org, calID string, kc *KeyChain, dir Directory, acctKeys map[uint64]*KeyPair, w Record, ct []byte) (*CalendarKey, bool, error) {
	if kc == nil || kc.Scope != "calendar" || kc.ID != calID {
		return nil, false, ErrOpen
	}
	untrusted, err := VerifyWrap(w, ct, kc, dir)
	if err != nil {
		return nil, false, err
	}
	if string(w.Field("target kind")) != "account" {
		return nil, false, ErrWrap
	}
	ver := w.FieldInt("version")
	if ver == 0 || ver > math.MaxUint32 {
		return nil, false, ErrOpen
	}
	tkv := w.FieldInt("target key version")
	ak := acctKeys[tkv]
	if ak == nil {
		return nil, false, ErrOpen
	}
	seed, err := OpenSeedV2(org, "calendar", calID, ver, "account", string(w.Field("target ID")), tkv, ak, ct)
	if err != nil {
		return nil, false, ErrOpen
	}
	ck, err := CalendarKeyFromSeed(calID, uint32(ver), seed)
	if err != nil || !ck.Matches(kc.Versions[ver]) {
		return nil, false, ErrOpen
	}
	return ck, untrusted, nil
}

// OpenCalendarKeyViaGroupV2 verifies a calendar-group key wrap against the verified calendar
// key-version chain, opens it with the matching group key version, and verifies the opened
// calendar public key matches the chain.
func OpenCalendarKeyViaGroupV2(org, calID string, kc *KeyChain, groupKeys map[uint64]*KeyPair, dir Directory, w Record, ct []byte) (*CalendarKey, bool, error) {
	if kc == nil || kc.Scope != "calendar" || kc.ID != calID {
		return nil, false, ErrOpen
	}
	untrusted, err := VerifyWrap(w, ct, kc, dir)
	if err != nil {
		return nil, false, err
	}
	if string(w.Field("target kind")) != "group" {
		return nil, false, ErrWrap
	}
	ver := w.FieldInt("version")
	if ver == 0 || ver > math.MaxUint32 {
		return nil, false, ErrOpen
	}
	tkv := w.FieldInt("target key version")
	gk := groupKeys[tkv]
	if gk == nil {
		return nil, false, ErrOpen
	}
	seed, err := OpenSeedV2(org, "calendar", calID, ver, "group", string(w.Field("target ID")), tkv, gk, ct)
	if err != nil {
		return nil, false, ErrOpen
	}
	ck, err := CalendarKeyFromSeed(calID, uint32(ver), seed)
	if err != nil || !ck.Matches(kc.Versions[ver]) {
		return nil, false, ErrOpen
	}
	return ck, untrusted, nil
}

// ---- Verified "Shared with" & Roster views (EE7) ----

// RosterMemberView is one member's verified status from a group's signed roster chain (EE7).
// Under admin-signed, Compared is true ONLY when the admin performed a per-member safety-number
// comparison; batch-approved members have Compared=false and Unverified=true.
type RosterMemberView struct {
	AccountID  string
	BundleHash [32]byte
	Compared   bool
	Unverified bool
	Blocked    bool
	Pending    bool
}

// SharedWithEntry is one holder's verified status from a calendar's signed grant, roster and
// key-version chains (EE7: "Shared with" comes from signed records, never server tables).
type SharedWithEntry struct {
	Kind         string // "account" or "group"
	ID           string
	Role         string // "owner", "manager", "editor", "reader"
	Pending      bool
	Blocked      bool
	GroupPending bool // group roster unbootstrapped, forked, or reopened after personal grant
	Unverified   bool
	BundleHash   [32]byte
	Members      []RosterMemberView // populated for Kind == "group"
}

// GroupRosterView derives a group's verified member list from its signed roster and group
// key-version chains (EE7).
func GroupRosterView(roster *AuthChain, groupChain *KeyChain, pins *PinState, selfAccount string) ([]RosterMemberView, error) {
	if roster == nil {
		return nil, nil
	}
	if len(roster.Heads) > 1 {
		return nil, ErrChainForked
	}
	st, ok := roster.State()
	if !ok {
		return nil, nil
	}
	pendingMap := map[string]bool{}
	heldMap := map[string]bool{}
	if groupChain != nil && len(groupChain.Heads) == 1 {
		for _, he := range holderEntries(groupChain.Accepted[groupChain.Heads[0]]) {
			if he.kind == "account" {
				if he.pending {
					pendingMap[he.id] = true
				} else {
					heldMap[he.id] = true
				}
			}
		}
	}
	ids := make([]string, 0, len(st))
	for id := range st {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]RosterMemberView, 0, len(ids))
	for _, id := range ids {
		f := fields(st[id], 2)
		var bh [32]byte
		if len(f[0]) == 32 {
			copy(bh[:], f[0])
		}
		compared := f[1] == "yes"
		blocked := false
		if pins != nil && id != selfAccount {
			ct := pins.Contact(id)
			blocked = ct.Blocked || ct.Fork
		}
		out = append(out, RosterMemberView{
			AccountID:  id,
			BundleHash: bh,
			Compared:   compared,
			Unverified: !compared,
			Blocked:    blocked,
			Pending:    pendingMap[id] || !heldMap[id],
		})
	}
	return out, nil
}

// CalendarSharedWith derives a calendar's "Shared with" list strictly from verified signed grant,
// roster and key-version chains (EE7), never trusting server tables.
func CalendarSharedWith(owner string, grants *AuthChain, kc *KeyChain, rosters map[string]*AuthChain, groupChains map[string]*KeyChain, pins *PinState, selfAccount string) ([]SharedWithEntry, error) {
	if grants != nil && len(grants.Heads) > 1 {
		return nil, ErrChainForked
	}
	if kc != nil && len(kc.Heads) > 1 {
		return nil, ErrChainForked
	}
	heldHead := map[string][32]byte{}
	pendingMap := map[string]bool{}
	if kc != nil && len(kc.Heads) == 1 {
		for _, he := range holderEntries(kc.Accepted[kc.Heads[0]]) {
			k := he.kind + ":" + he.id
			if he.pending {
				pendingMap[k] = true
			} else if len(he.head) == 32 {
				heldHead[k] = [32]byte(he.head)
			}
		}
	}
	var out []SharedWithEntry
	if owner != "" {
		bh := heldHead["account:"+owner]
		out = append(out, SharedWithEntry{
			Kind:       "account",
			ID:         owner,
			Role:       "owner",
			Pending:    pendingMap["account:"+owner] || bh == ([32]byte{}),
			BundleHash: bh,
		})
	}
	if grants == nil {
		return out, nil
	}
	st, ok := grants.State()
	if !ok {
		return out, nil
	}
	keys := make([]string, 0, len(st))
	for k := range st {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		kind, id := splitGrantKey(k)
		if kind == "account" && id == owner {
			continue
		}
		role, rh := splitGrantVal(st[k])
		entry := SharedWithEntry{
			Kind:    kind,
			ID:      id,
			Role:    role,
			Pending: pendingMap[kind+":"+id] || heldHead[kind+":"+id] == ([32]byte{}),
		}
		if bh, ok := heldHead[kind+":"+id]; ok {
			entry.BundleHash = bh
		}
		if kind == "account" && pins != nil && id != selfAccount {
			ct := pins.Contact(id)
			entry.Blocked = ct.Blocked || ct.Fork
			entry.Unverified = !ct.Verified
		}
		if kind == "group" {
			rc := rosters[id]
			if len(rh) != 32 || GroupGrantPendingForCalendar(owner, [32]byte([]byte(rh)), rc) {
				entry.GroupPending = true
				entry.Pending = true
			}
			if rc != nil && len(rc.Heads) == 1 {
				members, err := GroupRosterView(rc, groupChains[id], pins, selfAccount)
				if err == nil {
					entry.Members = members
					for _, m := range members {
						if m.Unverified {
							entry.Unverified = true
						}
					}
				}
			}
		}
		out = append(out, entry)
	}
	return out, nil
}
